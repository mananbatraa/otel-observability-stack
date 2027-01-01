package deadman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry/telemetrytest"
)

const (
	timeout = 3 * time.Minute
	repeat  = time.Hour
	hookURL = "https://hooks.example/services/s3cret"
)

// sink records the notifications a switch sends, failing while err or
// status says so.
type sink struct {
	mu     sync.Mutex
	got    []Notification
	tries  int
	err    error
	status int
}

func (s *sink) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tries++
	if s.err != nil {
		return nil, s.err
	}
	code := s.status
	if code == 0 {
		code = http.StatusOK
	}
	if code == http.StatusOK {
		var n Notification
		if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
			return nil, err
		}
		s.got = append(s.got, n)
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

// answer sets how the webhook answers from now on.
func (s *sink) answer(err error, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err, s.status = err, status
}

func (s *sink) attempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tries
}

func (s *sink) delivered() []Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

func (s *sink) statuses() string {
	var out []string
	for _, n := range s.delivered() {
		out = append(out, n.Status)
	}
	return strings.Join(out, ",")
}

func newSwitch(t *testing.T, s *sink) (*Switch, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	sw, err := New(Settings{Timeout: timeout, RepeatInterval: repeat, NotifyURL: hookURL},
		slog.New(slog.NewJSONHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	sw.client.Transport = s
	return sw, &logs
}

// start runs the switch until the test ends.
func start(t *testing.T, sw *Switch) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sw.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func watchdog(evaluated time.Time) string {
	return fmt.Sprintf(`{"version":"4","status":"firing","alerts":[{"status":"firing",
		"labels":{"alertname":"Watchdog","severity":"none"},
		"annotations":{"evaluated_at":"%d"}}]}`, evaluated.Unix())
}

func post(sw *Switch, body string) int {
	w := httptest.NewRecorder()
	sw.handleHeartbeat(w, httptest.NewRequest(http.MethodPost, "/heartbeat", strings.NewReader(body)))
	return w.Code
}

// beat delivers a heartbeat every 30s for d; evaluated gives each one's
// evaluation time.
func beat(t *testing.T, sw *Switch, d time.Duration, evaluated func() time.Time) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(30 * time.Second) {
		if code := post(sw, watchdog(evaluated())); code != http.StatusNoContent {
			t.Fatalf("heartbeat answered %d", code)
		}
	}
}

func TestSteadyHeartbeatsStayQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &sink{}
		sw, _ := newSwitch(t, s)
		if got := sw.Status().State; got != StateWaiting {
			t.Fatalf("state before the first heartbeat = %s", got)
		}
		start(t, sw)
		// Prometheus resends an alert once a minute, so evaluations are up
		// to ~75s old when they arrive.
		beat(t, sw, 6*time.Hour, func() time.Time { return time.Now().Add(-75 * time.Second) })
		if st := sw.Status(); st.State != StateHealthy || s.attempts() != 0 {
			t.Fatalf("status = %+v, notifications = %d", st, s.attempts())
		}
	})
}

func TestSilenceNotifiesRepeatsAndResolves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &sink{}
		sw, _ := newSwitch(t, s)
		start(t, sw)
		beat(t, sw, 10*time.Minute, time.Now)

		time.Sleep(timeout - time.Minute)
		synctest.Wait()
		if s.statuses() != "" {
			t.Fatalf("notified before the timeout: %+v", s.delivered())
		}
		time.Sleep(time.Minute + 10*time.Second)
		synctest.Wait()
		if s.statuses() != "firing" || !strings.Contains(s.delivered()[0].Reason, "heartbeats stopped arriving") {
			t.Fatalf("after the timeout: %+v", s.delivered())
		}
		time.Sleep(repeat - time.Minute)
		synctest.Wait()
		if s.statuses() != "firing" {
			t.Fatalf("repeated before the repeat interval: %s", s.statuses())
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if s.statuses() != "firing,firing" {
			t.Fatalf("after the repeat interval: %s", s.statuses())
		}
		beat(t, sw, 5*time.Minute, time.Now)
		if s.statuses() != "firing,firing,resolved" {
			t.Fatalf("after recovery: %s", s.statuses())
		}
	})
}

// Alertmanager goes on delivering the last Watchdog for minutes after
// Prometheus dies. Those webhooks must not count as life.
func TestStaleEvaluationsAreNotHeartbeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &sink{}
		sw, _ := newSwitch(t, s)
		start(t, sw)
		beat(t, sw, 5*time.Minute, time.Now)
		died := time.Now()
		beat(t, sw, timeout+30*time.Second, func() time.Time { return died })
		if s.statuses() != "firing" || !strings.Contains(s.delivered()[0].Reason, "Prometheus has stopped evaluating") {
			t.Fatalf("notifications = %+v", s.delivered())
		}
	})
}

// A heartbeat is delivered some time after it was evaluated, so the last one
// before Alertmanager dies is younger than its evaluation. That must not
// pass for an Alertmanager that still delivers.
func TestLateLastDeliveryBlamesAlertmanager(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sw, _ := newSwitch(t, &sink{})
		if code := post(sw, watchdog(time.Now().Add(-75*time.Second))); code != http.StatusNoContent {
			t.Fatalf("heartbeat: %d", code)
		}
		time.Sleep(sw.cfg.Timeout - 75*time.Second)
		st := sw.Status()
		if st.State != StateSilent || !strings.Contains(st.Reason, "heartbeats stopped arriving") {
			t.Errorf("status = %s (%s), want silent because heartbeats stopped arriving", st.State, st.Reason)
		}
	})
}

func TestNeverReceivingAHeartbeatNotifies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &sink{}
		sw, _ := newSwitch(t, s)
		start(t, sw)
		time.Sleep(timeout + 10*time.Second)
		synctest.Wait()
		if s.statuses() != "firing" || !strings.Contains(s.delivered()[0].Reason, "since startup") {
			t.Fatalf("notifications = %+v", s.delivered())
		}
	})
}

func TestFailedNotificationsAreRetriedWithoutLeakingTheURL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &sink{err: errors.New("connection refused")}
		sw, logs := newSwitch(t, s)
		start(t, sw)
		time.Sleep(timeout + 30*time.Second)
		synctest.Wait()
		s.answer(nil, http.StatusBadGateway)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if s.attempts() < 4 || len(s.delivered()) != 0 {
			t.Fatalf("tries = %d, delivered = %d", s.attempts(), len(s.delivered()))
		}
		s.answer(nil, http.StatusOK)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if s.statuses() != "firing" {
			t.Fatalf("after the webhook recovered: %s", s.statuses())
		}
		for _, want := range []string{"connection refused", "webhook answered 502"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs lack %q", want)
			}
		}
		if strings.Contains(logs.String(), "s3cret") {
			t.Error("the webhook URL's secret was logged")
		}
	})
}

// If nobody was told about the silence, there is nothing to resolve.
func TestUndeliveredSilenceSendsNoResolve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &sink{err: errors.New("down")}
		sw, _ := newSwitch(t, s)
		start(t, sw)
		time.Sleep(timeout + 30*time.Second)
		synctest.Wait()
		post(sw, watchdog(time.Now()))
		s.answer(nil, http.StatusOK)
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(s.delivered()) != 0 {
			t.Fatalf("notifications = %+v", s.delivered())
		}
	})
}

func TestHeartbeatPayloads(t *testing.T) {
	alert := func(name, status, annotations string) string {
		return fmt.Sprintf(`{"alerts":[{"status":%q,"labels":{"alertname":%q},"annotations":%s}]}`, status, name, annotations)
	}
	for name, tc := range map[string]struct {
		body  string
		code  int
		state State
	}{
		"without evaluated_at": {alert("Watchdog", "firing", `{}`), 204, StateHealthy},
		"from a fast clock":    {alert("Watchdog", "firing", `{"evaluated_at":"99999999999"}`), 204, StateHealthy},
		"old evaluation":       {alert("Watchdog", "firing", `{"evaluated_at":"1000"}`), 204, StateSilent},
		"resolved":             {alert("Watchdog", "resolved", `{}`), 422, StateWaiting},
		"another alert":        {alert("CatalogStockLow", "firing", `{}`), 422, StateWaiting},
		"no alerts":            {`{"alerts":[]}`, 422, StateWaiting},
		"bad evaluated_at":     {alert("Watchdog", "firing", `{"evaluated_at":"now"}`), 400, StateWaiting},
		"NaN evaluated_at":     {alert("Watchdog", "firing", `{"evaluated_at":"NaN"}`), 400, StateWaiting},
		"not JSON":             {`watchdog`, 400, StateWaiting},
	} {
		t.Run(name, func(t *testing.T) {
			sw, _ := newSwitch(t, &sink{})
			if code := post(sw, tc.body); code != tc.code {
				t.Errorf("code = %d, want %d", code, tc.code)
			}
			if st := sw.Status(); st.State != tc.state {
				t.Errorf("state = %s, want %s", st.State, tc.state)
			}
		})
	}
}

// A heartbeat from a clock that runs ahead must not postpone the timeout.
func TestFutureEvaluationIsClamped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sw, _ := newSwitch(t, &sink{})
		post(sw, watchdog(time.Now().Add(24*time.Hour)))
		time.Sleep(timeout)
		if st := sw.Status(); st.State != StateSilent {
			t.Fatalf("status = %+v", st)
		}
	})
}

func TestStatusRoute(t *testing.T) {
	h := telemetrytest.New(t, "deadman", nil)
	srv := httpserver.New("deadman", h.Telemetry)
	sw, _ := newSwitch(t, &sink{})
	sw.Register(srv)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/heartbeat", "application/json", strings.NewReader(watchdog(time.Now())))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = http.Get(ts.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st Status
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	if st.State != StateHealthy || st.LastHeartbeat == nil || st.LastEvaluation == nil || st.TimeoutSeconds != 180 {
		t.Fatalf("status = %+v", st)
	}
}

func TestNewRejectsBadSettings(t *testing.T) {
	good := Settings{Timeout: timeout, RepeatInterval: repeat}
	if _, err := New(good, slog.Default()); err != nil {
		t.Fatalf("without a notify URL: %v", err)
	}
	for name, change := range map[string]func(*Settings){
		"zero timeout":    func(s *Settings) { s.Timeout = 0 },
		"zero repeat":     func(s *Settings) { s.RepeatInterval = 0 },
		"relative URL":    func(s *Settings) { s.NotifyURL = "/hook" },
		"other scheme":    func(s *Settings) { s.NotifyURL = "ftp://hooks.example/s3cret" },
		"unparseable URL": func(s *Settings) { s.NotifyURL = "http://s3cret\x7f/" },
	} {
		cfg := good
		change(&cfg)
		if _, err := New(cfg, slog.Default()); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

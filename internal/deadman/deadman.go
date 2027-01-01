// Package deadman is a dead man's switch for the alerting pipeline.
//
// Prometheus evaluates an alert that always fires (Watchdog) and
// Alertmanager delivers it here every 30 seconds or so. While those
// heartbeats are fresh, rules are being evaluated and notifications are
// being delivered. When they go stale, no other alert can be trusted to
// arrive, so the switch notifies someone itself, without going through
// Prometheus or Alertmanager.
//
// Freshness is judged by when Prometheus last evaluated the rule, not by
// when the webhook arrived: Alertmanager keeps an alert active for about 4
// minutes after Prometheus last sent it, and goes on delivering it for that
// long after Prometheus has died.
package deadman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
)

// The contract with deploy/prometheus/rules/alerts.rules.yml
// (tools/configcheck checks both sides).
const (
	// WatchdogAlert is the name of the always-firing alert.
	WatchdogAlert = "Watchdog"
	// EvaluatedAtAnnotation holds the Unix time, in seconds, at which
	// Prometheus evaluated the rule. A Watchdog without it (such as the one
	// kube-prometheus-stack ships) still counts, dated by its arrival.
	EvaluatedAtAnnotation = "evaluated_at"
)

// State is the switch's verdict on the alerting pipeline.
type State string

// The states of a switch.
const (
	// StateWaiting means no heartbeat has arrived yet and the timeout since
	// startup has not passed.
	StateWaiting State = "waiting"
	// StateHealthy means the last heartbeat is fresh.
	StateHealthy State = "healthy"
	// StateSilent means there was no fresh heartbeat for the timeout.
	StateSilent State = "silent"
)

// Settings configure a Switch.
type Settings struct {
	// Timeout is how old the newest heartbeat may get.
	Timeout time.Duration
	// NotifyURL receives a JSON POST when the heartbeats stop and when they
	// return. Empty means the switch only logs and reports its state.
	NotifyURL string
	// RepeatInterval is how often a silence that lasts is notified again.
	RepeatInterval time.Duration
}

// Status is the JSON served at GET /status.
type Status struct {
	State State `json:"state"`
	// Reason says which hop looks broken; set while silent.
	Reason string `json:"reason,omitempty"`
	// LastHeartbeat is when the last valid Watchdog webhook arrived.
	LastHeartbeat *time.Time `json:"last_heartbeat,omitempty"`
	// LastEvaluation is when Prometheus evaluated the newest Watchdog seen.
	LastEvaluation *time.Time `json:"last_evaluation,omitempty"`
	// AgeSeconds is how old that evaluation is, or the time since startup
	// if there was none.
	AgeSeconds     float64 `json:"age_seconds"`
	TimeoutSeconds float64 `json:"timeout_seconds"`
}

// Notification is the JSON posted to Settings.NotifyURL. Slack-compatible
// webhooks show Text; anything else can read the structured fields.
type Notification struct {
	Text   string `json:"text"`
	Status string `json:"status"` // "firing" or "resolved"
	Reason string `json:"reason,omitempty"`
}

// Switch tracks heartbeats and notifies when they stop.
type Switch struct {
	cfg    Settings
	logger *slog.Logger
	client *http.Client

	mu       sync.Mutex
	started  time.Time
	received time.Time // arrival of the last heartbeat
	fresh    time.Time // newest evaluation time seen

	// Used only by the Run goroutine.
	silent     bool
	notified   bool      // a firing notification was delivered and not yet resolved
	lastNotify time.Time // when it was last delivered
}

// New returns a switch that counts its first timeout from now, so a
// pipeline that never delivers a heartbeat is noticed too.
func New(cfg Settings, logger *slog.Logger) (*Switch, error) {
	if cfg.Timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	if cfg.RepeatInterval <= 0 {
		return nil, errors.New("repeat interval must be positive")
	}
	if cfg.NotifyURL != "" {
		u, err := url.Parse(cfg.NotifyURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, errors.New("notify URL must be an absolute http(s) URL")
		}
	}
	return &Switch{
		cfg:    cfg,
		logger: logger,
		// A plain client, not httpserver.NewClient: webhook URLs usually
		// embed a secret, and client spans record the full URL.
		client:  &http.Client{Timeout: 10 * time.Second},
		started: time.Now(),
	}, nil
}

// Register adds the switch's routes to srv.
func (s *Switch) Register(srv *httpserver.Server) {
	srv.Handle("POST /heartbeat", s.handleHeartbeat)
	srv.Handle("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		httpserver.WriteJSON(w, http.StatusOK, s.Status())
	})
}

// webhook is the part of Alertmanager's webhook payload the switch reads.
type webhook struct {
	Alerts []struct {
		Status      string            `json:"status"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"alerts"`
}

func (s *Switch) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	var hook webhook
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&hook); err != nil {
		httpserver.WriteError(w, r, http.StatusBadRequest, fmt.Errorf("invalid Alertmanager webhook: %w", err))
		return
	}
	now := time.Now()
	var newest time.Time
	for _, a := range hook.Alerts {
		// A resolved Watchdog is the opposite of a heartbeat: Alertmanager
		// sends it once Prometheus has stopped refreshing the alert.
		if a.Labels["alertname"] != WatchdogAlert || a.Status != "firing" {
			continue
		}
		at, err := evaluatedAt(a.Annotations, now)
		if err != nil {
			httpserver.WriteError(w, r, http.StatusBadRequest, err)
			return
		}
		if at.After(newest) {
			newest = at
		}
	}
	if newest.IsZero() {
		httpserver.WriteError(w, r, http.StatusUnprocessableEntity,
			fmt.Errorf("no firing %s alert in the payload", WatchdogAlert))
		return
	}

	s.mu.Lock()
	s.received = now
	if newest.After(s.fresh) {
		s.fresh = newest
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// evaluatedAt reads the evaluation time from the annotations. A time in the
// future (clock skew) is clamped to now, so it cannot hide a later silence.
func evaluatedAt(annotations map[string]string, now time.Time) (time.Time, error) {
	v, ok := annotations[EvaluatedAtAnnotation]
	if !ok {
		return now, nil
	}
	sec, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(sec) || sec <= 0 {
		return time.Time{}, fmt.Errorf("annotation %s: %q is not a Unix time", EvaluatedAtAnnotation, v)
	}
	if sec >= float64(now.UnixNano())/1e9 {
		return now, nil
	}
	return time.UnixMilli(int64(sec * 1000)), nil
}

// Status reports the current state.
func (s *Switch) Status() Status {
	s.mu.Lock()
	started, received, fresh := s.started, s.received, s.fresh
	s.mu.Unlock()

	now := time.Now()
	since := started
	st := Status{State: StateWaiting, TimeoutSeconds: s.cfg.Timeout.Seconds()}
	if !received.IsZero() {
		since = fresh
		st.State = StateHealthy
		st.LastHeartbeat, st.LastEvaluation = &received, &fresh
	}
	age := now.Sub(since)
	st.AgeSeconds = age.Seconds()
	if age < s.cfg.Timeout {
		return st
	}
	st.State = StateSilent
	switch {
	case received.IsZero():
		st.Reason = "no heartbeat has arrived since startup: check the Watchdog rule and Alertmanager's route to this service"
	// Not the whole timeout: the last Watchdog Alertmanager delivered before
	// it died was evaluated up to 75s earlier, so when the evaluation runs
	// out the delivery has not. Half of it still spans several deliveries.
	case now.Sub(received) < s.cfg.Timeout/2:
		st.Reason = "Alertmanager still delivers, but Prometheus has stopped evaluating rules or cannot reach Alertmanager"
	default:
		st.Reason = "heartbeats stopped arriving: Alertmanager is down or cannot deliver, or Prometheus has been gone for several minutes"
	}
	return st
}

// Run checks the heartbeats until ctx is cancelled.
func (s *Switch) Run(ctx context.Context) {
	t := time.NewTicker(min(10*time.Second, max(s.cfg.Timeout/12, 100*time.Millisecond)))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.check(ctx)
		}
	}
}

// check logs state changes and sends whatever notification is due. One that
// fails is still due at the next check.
func (s *Switch) check(ctx context.Context) {
	st := s.Status()
	silent := st.State == StateSilent
	if silent != s.silent {
		s.silent = silent
		if silent {
			s.logger.ErrorContext(ctx, "alerting pipeline is silent", "reason", st.Reason, "age_seconds", st.AgeSeconds)
		} else {
			s.logger.InfoContext(ctx, "alerting pipeline recovered")
		}
	}
	if s.cfg.NotifyURL == "" {
		return
	}

	var n Notification
	switch {
	case silent && (!s.notified || time.Since(s.lastNotify) >= s.cfg.RepeatInterval):
		n = Notification{
			Status: "firing",
			Reason: st.Reason,
			Text: fmt.Sprintf("Alerting is down: no fresh %s heartbeat for %s. Other alerts may not arrive. Likely cause: %s.",
				WatchdogAlert, time.Duration(st.AgeSeconds*float64(time.Second)).Round(time.Second), st.Reason),
		}
	case !silent && s.notified:
		n = Notification{Status: "resolved", Text: "Alerting is back: " + WatchdogAlert + " heartbeats are arriving again."}
	default:
		return
	}
	if err := s.notify(ctx, n); err != nil {
		s.logger.ErrorContext(ctx, "dead man's switch notification failed; will retry", "status", n.Status, "error", err)
		return
	}
	s.notified = silent
	s.lastNotify = time.Now()
	s.logger.InfoContext(ctx, "dead man's switch notification delivered", "status", n.Status)
}

func (s *Switch) notify(ctx context.Context, n Notification) error {
	body, err := json.Marshal(n)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.NotifyURL, bytes.NewReader(body))
	if err != nil {
		return errors.New("building the request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		// url.Error spells out the URL, which may hold a secret.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("webhook answered %d", resp.StatusCode)
	}
	return nil
}

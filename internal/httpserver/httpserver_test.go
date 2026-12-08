package httpserver_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	otellog "go.opentelemetry.io/otel/log"

	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry/telemetrytest"
)

func TestProbesAreNotTracedAndRoutesAreNamed(t *testing.T) {
	h := telemetrytest.New(t, "svc", nil)
	s := httpserver.New("svc", h.Telemetry)
	s.Handle("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	for _, p := range []string{"/healthz", "/readyz", "/items/42"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	spans := h.Spans.Ended()
	if len(spans) != 1 || spans[0].Name() != "GET /items/{id}" {
		var names []string
		for _, s := range spans {
			names = append(names, s.Name())
		}
		t.Fatalf("spans = %v, want only GET /items/{id}", names)
	}
}

func TestPanicBecomes500WithTraceID(t *testing.T) {
	h := telemetrytest.New(t, "svc", nil)
	s := httpserver.New("svc", h.Telemetry)
	s.Handle("GET /boom", func(http.ResponseWriter, *http.Request) { panic("kaboom") })
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/boom")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || resp.Header.Get("Trace-Id") == "" {
		t.Fatalf("status %d trace %q", resp.StatusCode, resp.Header.Get("Trace-Id"))
	}
	time.Sleep(10 * time.Millisecond)
	spans := h.Spans.Ended()
	if len(spans) != 1 || spans[0].Status().Code != codes.Error {
		t.Fatalf("panic span not marked error: %v", spans)
	}
	// The service's own logger records it (so it reaches Loki as this
	// service), at ERROR, with the message the ShopHandlerPanic alert
	// matches and the request's trace ID.
	var found bool
	for _, r := range h.Logs.Records() {
		if r.Body().AsString() != httpserver.PanicLogMessage {
			continue
		}
		found = true
		if r.Severity() != otellog.SeverityError {
			t.Errorf("panic log severity = %v, want ERROR", r.Severity())
		}
		if got := r.TraceID().String(); got != resp.Header.Get("Trace-Id") {
			t.Errorf("panic log trace_id = %s, want %s", got, resp.Header.Get("Trace-Id"))
		}
	}
	if !found {
		t.Fatalf("no %q log record via the service logger", httpserver.PanicLogMessage)
	}
}

func TestSpanName(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	if got := httpserver.SpanName("", r); got != "GET" {
		t.Fatalf("unmatched = %q", got)
	}
	r.Pattern = "/x"
	if got := httpserver.SpanName("", r); got != "GET /x" {
		t.Fatalf("pattern without method = %q", got)
	}
	r.Pattern = "POST /x"
	if got := httpserver.SpanName("", r); got != "POST /x" {
		t.Fatalf("pattern with method = %q", got)
	}
}

func TestDecodeJSONRejectsUnknownFields(t *testing.T) {
	var v struct{ A int }
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"A":1,"B":2}`))
	if err := httpserver.DecodeJSON(rec, r, &v); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestServeShutsDownGracefully(t *testing.T) {
	h := telemetrytest.New(t, "svc", nil)
	s := httpserver.New("svc", h.Telemetry)
	release := make(chan struct{})
	s.Handle("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- httpserver.Serve(ctx, s, ln, 5*time.Second, 50*time.Millisecond) }()
	base := "http://" + ln.Addr().String()

	slow := make(chan int, 1)
	go func() {
		resp, err := http.Get(base + "/slow")
		if err != nil {
			slow <- -1
			return
		}
		_ = resp.Body.Close()
		slow <- resp.StatusCode
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	time.Sleep(10 * time.Millisecond)
	// During the drain delay readiness reports 503 while requests still work.
	resp, err := http.Get(base + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("readyz during drain = %d", resp.StatusCode)
	}
	close(release)
	if code := <-slow; code != 200 {
		t.Fatalf("in-flight request got %d", code)
	}
	if err := <-done; err != nil {
		t.Fatalf("serve returned %v", err)
	}
}

func TestRunReportsListenError(t *testing.T) {
	h := telemetrytest.New(t, "svc", nil)
	err := httpserver.Run(context.Background(), httpserver.New("svc", h.Telemetry), "256.0.0.1:99999", time.Second, 0)
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("err = %v", err)
	}
}

func TestForceSampleBaggageMarksServerSpan(t *testing.T) {
	h := telemetrytest.New(t, "svc", nil)
	s := httpserver.New("svc", h.Telemetry)
	s.Handle("GET /x", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	cases := []struct {
		baggage string
		want    bool
	}{
		{"debug.force_sample=true", true},
		{"customer.tier=premium,debug.force_sample=true", true},
		{"debug.force_sample=false", false},
		{"", false},
		{"not a valid baggage header", false},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/x", nil)
		if c.baggage != "" {
			req.Header.Set("Baggage", c.baggage)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	time.Sleep(10 * time.Millisecond)
	spans := h.Spans.Ended()
	if len(spans) != len(cases) {
		t.Fatalf("got %d spans, want %d", len(spans), len(cases))
	}
	for i, c := range cases {
		got := false
		for _, kv := range spans[i].Attributes() {
			if string(kv.Key) == "debug.force_sample" && kv.Value.AsBool() {
				got = true
			}
		}
		if got != c.want {
			t.Errorf("baggage %q: debug.force_sample attribute = %v, want %v", c.baggage, got, c.want)
		}
	}
}

// Package httpserver holds the HTTP plumbing shared by the services:
// OpenTelemetry server/client instrumentation, JSON helpers, panic recovery,
// health endpoints and graceful shutdown.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

// Server is an instrumented HTTP mux.
type Server struct {
	name  string
	mux   *http.ServeMux
	tel   *telemetry.Telemetry
	ready atomic.Bool
}

// New returns a server whose spans and metrics are produced by tel.
// /healthz and /readyz are registered and excluded from telemetry.
func New(name string, tel *telemetry.Telemetry) *Server {
	s := &Server{name: name, mux: http.NewServeMux(), tel: tel}
	s.ready.Store(true)
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "shutting down"})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	return s
}

// Handle registers h for a Go 1.22 mux pattern such as "GET /orders/{id}".
func (s *Server) Handle(pattern string, h http.HandlerFunc) {
	s.mux.Handle(pattern, h)
}

// SetReady flips the readiness probe; set false at the start of shutdown so
// load balancers stop sending traffic before the listener closes.
func (s *Server) SetReady(ready bool) { s.ready.Store(ready) }

// Handler returns the instrumented root handler.
func (s *Server) Handler() http.Handler {
	inner := otelhttp.RouteMiddleware(forceSample(s.recoverer(s.mux)))
	return otelhttp.NewHandler(inner, s.name,
		otelhttp.WithRouteTracking(),
		otelhttp.WithTracerProvider(s.tel.TracerProvider),
		otelhttp.WithMeterProvider(s.tel.MeterProvider),
		otelhttp.WithPropagators(s.tel.Propagator),
		otelhttp.WithSpanNameFormatter(SpanName),
		otelhttp.WithFilter(func(r *http.Request) bool { return !IsProbe(r.URL.Path) }),
	)
}

// SpanName names server spans after the matched route ("GET /orders/{id}")
// so span names stay low-cardinality; unmatched requests use the method.
func SpanName(_ string, r *http.Request) string {
	if r.Pattern != "" {
		if strings.Contains(r.Pattern, " ") {
			return r.Pattern
		}
		return r.Method + " " + r.Pattern
	}
	return r.Method
}

// forceSample copies the W3C baggage member debug.force_sample=true onto
// the server span as a boolean attribute. Baggage travels with the request
// through every service, so each service's span carries the flag and the
// collector's tail sampler keeps the whole trace (policy "force-sample").
// Send `baggage: debug.force_sample=true` to trace one request on demand.
func forceSample(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if telemetry.ForceSampled(r.Context()) {
			trace.SpanFromContext(r.Context()).SetAttributes(attribute.Bool(telemetry.ForceSampleKey, true))
		}
		next.ServeHTTP(w, r)
	})
}

// IsProbe reports whether path is a health/readiness probe.
func IsProbe(path string) bool {
	return path == "/healthz" || path == "/readyz"
}

// PanicLogMessage is the message of the ERROR record logged for a recovered
// panic. The Loki alert ShopHandlerPanic matches on it, so keep them in
// step (tools/configcheck checks).
const PanicLogMessage = "handler panic"

// recoverer turns a handler panic into a 500 with the trace ID, marks the
// server span as an error and logs PanicLogMessage through the service's
// logger, so the record reaches Loki with the trace and service identity.
func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
					panic(v)
				}
				err := fmt.Errorf("panic: %v", v)
				s.tel.Logger.ErrorContext(r.Context(), PanicLogMessage, "error", err, "path", r.URL.Path)
				WriteError(w, r, http.StatusInternalServerError, err)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// NewClient returns an HTTP client whose requests create client spans,
// carry trace context and baggage, and record http.client.* metrics.
func NewClient(tel *telemetry.Telemetry, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: otelhttp.NewTransport(http.DefaultTransport,
			otelhttp.WithTracerProvider(tel.TracerProvider),
			otelhttp.WithMeterProvider(tel.MeterProvider),
			otelhttp.WithPropagators(tel.Propagator),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
				return r.Method
			}),
		),
	}
}

// ErrorBody is the JSON error envelope.
type ErrorBody struct {
	Error   string `json:"error"`
	TraceID string `json:"trace_id,omitempty"`
}

// WriteJSON writes v as JSON with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes a JSON error that includes the trace ID, so a user
// reporting a failure hands support a direct link into Tempo. 5xx errors
// are recorded on the span.
func WriteError(w http.ResponseWriter, r *http.Request, status int, err error) {
	span := trace.SpanFromContext(r.Context())
	if status >= http.StatusInternalServerError {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	body := ErrorBody{Error: err.Error()}
	if sc := span.SpanContext(); sc.IsValid() {
		body.TraceID = sc.TraceID().String()
		w.Header().Set("Trace-Id", body.TraceID)
	}
	WriteJSON(w, status, body)
}

// DecodeJSON decodes a size-limited JSON body, rejecting unknown fields.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

// Run serves h on addr until ctx is cancelled, then marks the server not
// ready, waits drainDelay for load balancers to notice, and shuts down
// within timeout.
func Run(ctx context.Context, s *Server, addr string, timeout, drainDelay time.Duration) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	return Serve(ctx, s, ln, timeout, drainDelay)
}

// Serve is Run on an existing listener (tests use port 0).
func Serve(ctx context.Context, s *Server, ln net.Listener, timeout, drainDelay time.Duration) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	slog.Info("listening", "addr", ln.Addr().String())

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	s.SetReady(false)
	if drainDelay > 0 {
		time.Sleep(drainDelay)
	}
	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

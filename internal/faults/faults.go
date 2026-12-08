// Package faults injects errors, latency and panics into a service at runtime
// so the alerting pipeline (SLO burn-rate alerts, log-based alerts) can be
// demonstrated on demand.
package faults

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ErrInjected is returned when a request is chosen to fail.
var ErrInjected = errors.New("injected fault")

// Settings are the current fault parameters.
type Settings struct {
	// ErrorRate is the probability in [0, 1] that a request fails.
	ErrorRate float64 `json:"error_rate"`
	// Latency is added to every request.
	Latency time.Duration `json:"-"`
	// LatencyMS mirrors Latency for JSON.
	LatencyMS int64 `json:"latency_ms"`
	// PanicRate is the probability in [0, 1] that a request panics. The
	// HTTP server's recoverer turns the panic into a 500 and logs it.
	PanicRate float64 `json:"panic_rate"`
}

// Validate checks the settings are in range.
func (s Settings) Validate() error {
	if s.ErrorRate < 0 || s.ErrorRate > 1 {
		return fmt.Errorf("error_rate %v not in [0, 1]", s.ErrorRate)
	}
	if s.PanicRate < 0 || s.PanicRate > 1 {
		return fmt.Errorf("panic_rate %v not in [0, 1]", s.PanicRate)
	}
	if s.Latency < 0 || s.Latency > time.Minute {
		return fmt.Errorf("latency %v not in [0, 1m]", s.Latency)
	}
	return nil
}

// Injector holds fault settings and applies them. It is safe for concurrent use.
type Injector struct {
	mu   sync.RWMutex
	s    Settings
	rand func() float64
}

// New returns an injector with the given initial settings.
func New(s Settings) (*Injector, error) {
	s.LatencyMS = s.Latency.Milliseconds()
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &Injector{s: s, rand: rand.Float64}, nil
}

// WithRand replaces the random source (tests).
func (i *Injector) WithRand(f func() float64) *Injector {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.rand = f
	return i
}

// Get returns the current settings.
func (i *Injector) Get() Settings {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.s
}

// Set replaces the settings after validating them.
func (i *Injector) Set(s Settings) error {
	s.LatencyMS = s.Latency.Milliseconds()
	if err := s.Validate(); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.s = s
	return nil
}

// Apply sleeps for the configured latency (or until ctx ends), panics with
// the configured panic probability, and otherwise returns ErrInjected with
// the configured error probability. Injected faults are recorded as an event
// on the current span so they are visible in traces. Apply must only be
// called on a request goroutine, where the server recovers panics.
func (i *Injector) Apply(ctx context.Context, op string) error {
	i.mu.RLock()
	s, r := i.s, i.rand
	i.mu.RUnlock()

	span := trace.SpanFromContext(ctx)
	if s.Latency > 0 {
		span.AddEvent("fault.latency", trace.WithAttributes(
			attribute.String("fault.operation", op),
			attribute.Int64("fault.latency_ms", s.Latency.Milliseconds()),
		))
		t := time.NewTimer(s.Latency)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	if s.PanicRate > 0 && r() < s.PanicRate {
		span.AddEvent("fault.panic", trace.WithAttributes(attribute.String("fault.operation", op)))
		panic(fmt.Sprintf("injected panic in %s", op))
	}
	if s.ErrorRate > 0 && r() < s.ErrorRate {
		span.AddEvent("fault.error", trace.WithAttributes(attribute.String("fault.operation", op)))
		return fmt.Errorf("%s: %w", op, ErrInjected)
	}
	return nil
}

// Handler serves GET (current settings) and PUT (replace settings) for the
// admin endpoint. The PUT body is
// {"error_rate": 0.2, "latency_ms": 150, "panic_rate": 0}; omitted fields
// are reset to zero.
func (i *Injector) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
		case http.MethodPut, http.MethodPost:
			var in Settings
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
				return
			}
			in.Latency = time.Duration(in.LatencyMS) * time.Millisecond
			if err := i.Set(in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		default:
			w.Header().Set("Allow", "GET, PUT, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(i.Get())
	})
}

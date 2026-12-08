package faults

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestApplyErrorRate(t *testing.T) {
	inj, err := New(Settings{ErrorRate: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	inj.WithRand(func() float64 { return 0.49 })
	if err := inj.Apply(context.Background(), "op"); !errors.Is(err, ErrInjected) {
		t.Fatalf("0.49 < 0.5 should fail, got %v", err)
	}
	inj.WithRand(func() float64 { return 0.5 })
	if err := inj.Apply(context.Background(), "op"); err != nil {
		t.Fatalf("0.5 >= 0.5 should pass, got %v", err)
	}
}

func TestApplyPanicRate(t *testing.T) {
	inj, err := New(Settings{PanicRate: 0.5, ErrorRate: 1})
	if err != nil {
		t.Fatal(err)
	}
	inj.WithRand(func() float64 { return 0.49 })
	func() {
		defer func() {
			v := recover()
			if v == nil || !strings.Contains(fmt.Sprint(v), "injected panic in catalog.list") {
				t.Fatalf("recovered %v, want injected panic naming the operation", v)
			}
		}()
		_ = inj.Apply(context.Background(), "catalog.list")
		t.Fatal("0.49 < 0.5 should panic")
	}()
	// No panic drawn: the error rate still applies.
	inj.WithRand(func() float64 { return 0.5 })
	if err := inj.Apply(context.Background(), "op"); !errors.Is(err, ErrInjected) {
		t.Fatalf("err = %v, want ErrInjected", err)
	}
}

func TestApplyLatencyHonoursContext(t *testing.T) {
	inj, err := New(Settings{Latency: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := inj.Apply(ctx, "op"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("latency did not stop at context deadline")
	}

	_ = inj.Set(Settings{Latency: 20 * time.Millisecond})
	start = time.Now()
	if err := inj.Apply(context.Background(), "op"); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 20*time.Millisecond {
		t.Fatal("latency not applied")
	}
}

func TestValidate(t *testing.T) {
	for _, s := range []Settings{{ErrorRate: -0.1}, {ErrorRate: 1.1}, {Latency: -1}, {Latency: 2 * time.Minute}, {PanicRate: -0.1}, {PanicRate: 1.5}} {
		if _, err := New(s); err == nil {
			t.Errorf("New(%+v) should fail", s)
		}
	}
}

func TestHandler(t *testing.T) {
	inj, _ := New(Settings{})
	h := inj.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(`{"error_rate":0.25,"latency_ms":40}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"latency_ms":40`) {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	if got := inj.Get(); got.ErrorRate != 0.25 || got.Latency != 40*time.Millisecond {
		t.Fatalf("settings = %+v", got)
	}

	for body, want := range map[string]int{
		`{"error_rate":3}`: http.StatusBadRequest,
		`{"panic_rate":2}`: http.StatusBadRequest,
		`{"nope":1}`:       http.StatusBadRequest,
		`not json`:         http.StatusBadRequest,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(body)))
		if rec.Code != want {
			t.Errorf("PUT %s: %d, want %d", body, rec.Code, want)
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/admin/faults", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE: %d", rec.Code)
	}
	if got := inj.Get(); got.ErrorRate != 0.25 {
		t.Fatalf("rejected PUTs changed settings: %+v", got)
	}
}

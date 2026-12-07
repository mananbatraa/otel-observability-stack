package loadgen

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/shop"
)

func cfg(url string) Config {
	return Config{TargetURL: url, RPS: 200, CheckoutRatio: 0.3, Customers: 50, MaxInFlight: 50, Seed: 7}
}

func TestValidate(t *testing.T) {
	err := Config{CheckoutRatio: 2}.Validate()
	for _, want := range []string{"target", "rps", "checkout ratio", "customers", "in-flight"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not mention %q", err, want)
		}
	}
}

func TestNextMixIsValidAndReproducible(t *testing.T) {
	g1, _ := New(cfg("http://x"), http.DefaultClient)
	g2, _ := New(cfg("http://x"), http.DefaultClient)
	checkouts := 0
	const n = 5000
	for range n {
		r1, r2 := g1.Next(), g2.Next()
		if r1.Op != r2.Op || r1.Order.CustomerID != r2.Order.CustomerID {
			t.Fatal("same seed produced different requests")
		}
		if r1.Op == "checkout" {
			checkouts++
			if err := r1.Order.Validate(); err != nil {
				t.Fatalf("invalid generated order: %v", err)
			}
		}
	}
	if ratio := float64(checkouts) / n; ratio < 0.27 || ratio > 0.33 {
		t.Fatalf("checkout ratio %.3f, want ~0.3", ratio)
	}
}

func TestRunAgainstServer(t *testing.T) {
	var browse, checkout atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/products":
			browse.Add(1)
			_, _ = w.Write([]byte(`[]`))
		case "/api/checkout":
			var req shop.OrderRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Validate() != nil {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			if checkout.Add(1)%2 == 0 {
				http.Error(w, `{"error":"boom"}`, http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	c := cfg(srv.URL)
	c.Duration = 300 * time.Millisecond
	g, err := New(c, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	sum := g.Run(context.Background())
	if sum.Total < 30 || int64(sum.Total) != browse.Load()+checkout.Load() {
		t.Fatalf("total %d, server saw %d+%d", sum.Total, browse.Load(), checkout.Load())
	}
	if sum.Counts["checkout 502"] == 0 || sum.Errors != sum.Counts["checkout 502"] || sum.Counts["checkout 400"] != 0 {
		t.Fatalf("counts = %v errors = %d", sum.Counts, sum.Errors)
	}
	if sum.P99["browse"] <= 0 || !strings.Contains(sum.String(), "requests=") {
		t.Fatalf("summary = %s", sum)
	}
}

func TestRunDropsWhenSaturated(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { <-block }))
	defer srv.Close()
	c := cfg(srv.URL)
	c.MaxInFlight, c.Duration, c.CheckoutRatio = 2, 100*time.Millisecond, 0
	g, _ := New(c, srv.Client())
	go func() { time.Sleep(200 * time.Millisecond); close(block) }()
	sum := g.Run(context.Background())
	if sum.Dropped == 0 || sum.Total > 2 {
		t.Fatalf("dropped %d total %d", sum.Dropped, sum.Total)
	}
}

func TestPercentile(t *testing.T) {
	var ds []time.Duration
	for i := 1; i <= 100; i++ {
		ds = append(ds, time.Duration(i))
	}
	if Percentile(ds, 0.5) != 50 || Percentile(ds, 0.99) != 99 || Percentile(ds, 1) != 100 || Percentile(nil, 0.5) != 0 {
		t.Fatal("percentile wrong")
	}
}

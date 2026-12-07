package orders

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/shop"
)

func TestSimulatedGateway(t *testing.T) {
	g := SimulatedGateway{DeclineRate: 0.5, Rand: func() float64 { return 0.4 }}
	if err := g.Charge(context.Background(), "c", 1); !errors.Is(err, ErrPaymentDeclined) {
		t.Fatalf("err = %v", err)
	}
	g.Rand = func() float64 { return 0.6 }
	if err := g.Charge(context.Background(), "c", 1); err != nil {
		t.Fatalf("err = %v", err)
	}
	g = SimulatedGateway{MinLatency: time.Hour, MaxLatency: 2 * time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := g.Charge(ctx, "c", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestRepo(t *testing.T) {
	r := NewRepo()
	if _, ok := r.Get("x"); ok {
		t.Fatal("empty repo returned an order")
	}
	r.Put(shopOrder("x"))
	if o, ok := r.Get("x"); !ok || o.ID != "x" || r.Len() != 1 {
		t.Fatal("put/get failed")
	}
}

func shopOrder(id string) shop.Order { return shop.Order{ID: id} }

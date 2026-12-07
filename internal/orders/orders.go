// Package orders is the order service: it reserves stock in the catalog,
// charges payment, and releases the reservation if payment is declined.
package orders

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/mananbatraa/otel-observability-stack/internal/faults"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/shop"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

// ErrPaymentDeclined is returned by a PaymentGateway that refuses a charge.
var ErrPaymentDeclined = errors.New("payment declined")

// PaymentGateway charges a customer.
type PaymentGateway interface {
	Charge(ctx context.Context, customerID string, cents int64) error
}

// SimulatedGateway is a fake payment provider with latency and a decline
// rate, standing in for a third-party API.
type SimulatedGateway struct {
	DeclineRate float64
	MinLatency  time.Duration
	MaxLatency  time.Duration
	Rand        func() float64
}

// Charge implements PaymentGateway.
func (g SimulatedGateway) Charge(ctx context.Context, _ string, _ int64) error {
	r := g.Rand
	if r == nil {
		r = rand.Float64
	}
	if g.MaxLatency > 0 {
		d := g.MinLatency + time.Duration(r()*float64(g.MaxLatency-g.MinLatency))
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	if g.DeclineRate > 0 && r() < g.DeclineRate {
		return ErrPaymentDeclined
	}
	return nil
}

// Repo is the in-memory order repository.
type Repo struct {
	mu     sync.RWMutex
	orders map[string]shop.Order
}

// NewRepo returns an empty repository.
func NewRepo() *Repo { return &Repo{orders: make(map[string]shop.Order)} }

// Put stores an order.
func (r *Repo) Put(o shop.Order) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orders[o.ID] = o
}

// Get returns an order by ID.
func (r *Repo) Get(id string) (shop.Order, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	o, ok := r.orders[id]
	return o, ok
}

// Len returns the number of stored orders.
func (r *Repo) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.orders)
}

// Service is the orders HTTP service.
type Service struct {
	repo    *Repo
	catalog *shop.Client
	payment PaymentGateway
	faults  *faults.Injector
	tracer  trace.Tracer
	log     *slog.Logger

	created metric.Int64Counter
	value   metric.Float64Histogram
	payDur  metric.Float64Histogram
}

// New builds the service and registers its metrics.
func New(repo *Repo, catalog *shop.Client, pay PaymentGateway, inj *faults.Injector, tel *telemetry.Telemetry) (*Service, error) {
	s := &Service{repo: repo, catalog: catalog, payment: pay, faults: inj, tracer: tel.Tracer, log: tel.Logger}
	var err error
	if s.created, err = tel.Meter.Int64Counter("shop.orders",
		metric.WithDescription("Orders processed by outcome."),
		metric.WithUnit("{order}")); err != nil {
		return nil, err
	}
	if s.value, err = tel.Meter.Float64Histogram("shop.order.value",
		metric.WithDescription("Value of placed orders."),
		metric.WithUnit("{USD}"),
		metric.WithExplicitBucketBoundaries(10, 25, 50, 100, 250, 500, 1000, 2500)); err != nil {
		return nil, err
	}
	if s.payDur, err = tel.Meter.Float64Histogram("shop.payment.duration",
		metric.WithDescription("Payment gateway call duration."),
		metric.WithUnit("s")); err != nil {
		return nil, err
	}
	return s, nil
}

// Register adds the routes to srv.
func (s *Service) Register(srv *httpserver.Server) {
	srv.Handle("POST /orders", s.create)
	srv.Handle("GET /orders/{id}", s.get)
	srv.Handle("/admin/faults", s.faults.Handler().ServeHTTP)
}

// Outcome labels for shop.orders.
const (
	OutcomePlaced   = "placed"
	OutcomeDeclined = "payment_declined"
	OutcomeNoStock  = "out_of_stock"
	OutcomeInvalid  = "invalid"
	OutcomeFailed   = "failed"
)

func (s *Service) create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tier := baggage.FromContext(ctx).Member("customer.tier").Value()
	if tier == "" {
		tier = "standard"
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("customer.tier", tier))

	var req shop.OrderRequest
	if err := httpserver.DecodeJSON(w, r, &req); err != nil {
		s.count(ctx, OutcomeInvalid, tier)
		httpserver.WriteError(w, r, http.StatusBadRequest, err)
		return
	}
	if err := req.Validate(); err != nil {
		s.count(ctx, OutcomeInvalid, tier)
		httpserver.WriteError(w, r, http.StatusBadRequest, err)
		return
	}
	if err := s.faults.Apply(ctx, "orders.create"); err != nil {
		s.count(ctx, OutcomeFailed, tier)
		httpserver.WriteError(w, r, http.StatusInternalServerError, err)
		return
	}

	order, status, err := s.place(ctx, req, tier)
	if err != nil {
		httpserver.WriteError(w, r, status, err)
		return
	}
	httpserver.WriteJSON(w, status, order)
}

// place runs the order workflow and returns the order, the HTTP status to
// answer with, and an error for non-2xx outcomes.
func (s *Service) place(ctx context.Context, req shop.OrderRequest, tier string) (shop.Order, int, error) {
	ctx, span := s.tracer.Start(ctx, "orders.place")
	defer span.End()

	order := shop.Order{ID: newID("ord"), CustomerID: req.CustomerID}
	if sc := span.SpanContext(); sc.IsValid() {
		order.TraceID = sc.TraceID().String()
	}
	span.SetAttributes(attribute.String("order.id", order.ID), attribute.Int("order.items", len(req.Items)))

	var res shop.Reservation
	err := s.catalog.Do(ctx, http.MethodPost, "/reservations",
		shop.ReservationRequest{OrderID: order.ID, Items: req.Items}, &res)
	if err != nil {
		switch st := shop.StatusOf(err); st {
		case http.StatusConflict:
			s.count(ctx, OutcomeNoStock, tier)
			span.AddEvent("out_of_stock")
			return order, http.StatusConflict, err
		case http.StatusNotFound, http.StatusBadRequest:
			s.count(ctx, OutcomeInvalid, tier)
			return order, st, err
		default:
			s.count(ctx, OutcomeFailed, tier)
			s.log.ErrorContext(ctx, "reserve stock failed", "order_id", order.ID, "error", err)
			span.RecordError(err)
			span.SetStatus(codes.Error, "reserve stock")
			return order, http.StatusBadGateway, fmt.Errorf("reserve stock: %w", err)
		}
	}
	order.Lines, order.TotalCents, order.ReservationID = res.Lines, res.TotalCents, res.ID

	if err := s.charge(ctx, order); err != nil {
		// Compensate: give the stock back. Use a context that survives the
		// caller hanging up, so a cancelled request never leaks stock.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if rerr := s.catalog.Do(rctx, http.MethodDelete, "/reservations/"+res.ID, nil, nil); rerr != nil {
			span.RecordError(rerr, trace.WithAttributes(attribute.String("compensation", "release_reservation")))
			s.log.ErrorContext(ctx, "release reservation failed", "order_id", order.ID,
				"reservation_id", res.ID, "error", rerr)
		}
		if errors.Is(err, ErrPaymentDeclined) {
			order.Status = shop.StatusPaymentDeclined
			s.repo.Put(order)
			s.count(ctx, OutcomeDeclined, tier)
			s.log.WarnContext(ctx, "payment declined", "order_id", order.ID, "customer_id", order.CustomerID,
				"total_cents", order.TotalCents)
			return order, http.StatusPaymentRequired, err
		}
		s.count(ctx, OutcomeFailed, tier)
		s.log.ErrorContext(ctx, "charge payment failed", "order_id", order.ID, "error", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, "charge payment")
		return order, http.StatusBadGateway, fmt.Errorf("charge payment: %w", err)
	}

	order.Status = shop.StatusPlaced
	s.repo.Put(order)
	s.count(ctx, OutcomePlaced, tier)
	s.log.InfoContext(ctx, "order placed", "order_id", order.ID, "customer_id", order.CustomerID,
		"customer_tier", tier, "total_cents", order.TotalCents)
	s.value.Record(ctx, float64(order.TotalCents)/100, metric.WithAttributes(attribute.String("customer.tier", tier)))
	span.SetAttributes(attribute.Int64("order.total_cents", order.TotalCents))
	return order, http.StatusCreated, nil
}

func (s *Service) charge(ctx context.Context, o shop.Order) error {
	ctx, span := s.tracer.Start(ctx, "payment.charge", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("payment.provider", "simulated"),
			attribute.Int64("payment.amount_cents", o.TotalCents)))
	defer span.End()
	start := time.Now()
	err := s.payment.Charge(ctx, o.CustomerID, o.TotalCents)
	result := "approved"
	switch {
	case errors.Is(err, ErrPaymentDeclined):
		result = "declined"
		span.AddEvent("payment.declined")
	case err != nil:
		result = "error"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.SetAttributes(attribute.String("payment.result", result))
	s.payDur.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("payment.result", result)))
	return err
}

func (s *Service) get(w http.ResponseWriter, r *http.Request) {
	o, ok := s.repo.Get(r.PathValue("id"))
	if !ok {
		httpserver.WriteError(w, r, http.StatusNotFound, fmt.Errorf("order %q not found", r.PathValue("id")))
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, o)
}

func (s *Service) count(ctx context.Context, outcome, tier string) {
	s.created.Add(ctx, 1, metric.WithAttributes(
		attribute.String("outcome", outcome),
		attribute.String("customer.tier", tier),
	))
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = crand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

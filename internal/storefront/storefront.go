// Package storefront is the public-facing API gateway. It proxies catalog
// reads and turns checkouts into orders, putting the customer's tier into
// W3C baggage so every downstream service can see it.
package storefront

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/mananbatraa/otel-observability-stack/internal/faults"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/shop"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

// Service is the storefront HTTP service.
type Service struct {
	catalog *shop.Client
	orders  *shop.Client
	faults  *faults.Injector
	log     *slog.Logger

	checkoutDur metric.Float64Histogram
}

// New builds the service.
func New(catalog, orders *shop.Client, inj *faults.Injector, tel *telemetry.Telemetry) (*Service, error) {
	s := &Service{catalog: catalog, orders: orders, faults: inj, log: tel.Logger}
	var err error
	if s.checkoutDur, err = tel.Meter.Float64Histogram("shop.checkout.duration",
		metric.WithDescription("End-to-end checkout duration seen by the storefront."),
		metric.WithUnit("s")); err != nil {
		return nil, err
	}
	return s, nil
}

// Register adds the routes to srv.
func (s *Service) Register(srv *httpserver.Server) {
	srv.Handle("GET /api/products", s.products)
	srv.Handle("GET /api/products/{id}", s.product)
	srv.Handle("POST /api/checkout", s.checkout)
	srv.Handle("GET /api/orders/{id}", s.order)
	srv.Handle("/admin/faults", s.faults.Handler().ServeHTTP)
}

// TierFor assigns a customer tier deterministically (about 1 in 5
// customers is premium). In a real shop this would come from the session.
func TierFor(customerID string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(customerID))
	if h.Sum32()%5 == 0 {
		return "premium"
	}
	return "standard"
}

// WithTier returns ctx with customer.tier added to its baggage.
func WithTier(ctx context.Context, tier string) context.Context {
	m, err := baggage.NewMember("customer.tier", tier)
	if err != nil {
		return ctx
	}
	b, err := baggage.FromContext(ctx).SetMember(m)
	if err != nil {
		return ctx
	}
	return baggage.ContextWithBaggage(ctx, b)
}

func (s *Service) products(w http.ResponseWriter, r *http.Request) {
	if err := s.faults.Apply(r.Context(), "storefront.products"); err != nil {
		httpserver.WriteError(w, r, http.StatusInternalServerError, err)
		return
	}
	var out []shop.Product
	if err := s.catalog.Do(r.Context(), http.MethodGet, "/products", nil, &out); err != nil {
		s.upstreamError(w, r, err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, out)
}

func (s *Service) product(w http.ResponseWriter, r *http.Request) {
	var out shop.Product
	if err := s.catalog.Do(r.Context(), http.MethodGet, "/products/"+r.PathValue("id"), nil, &out); err != nil {
		s.upstreamError(w, r, err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, out)
}

func (s *Service) order(w http.ResponseWriter, r *http.Request) {
	var out shop.Order
	if err := s.orders.Do(r.Context(), http.MethodGet, "/orders/"+r.PathValue("id"), nil, &out); err != nil {
		s.upstreamError(w, r, err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, out)
}

func (s *Service) checkout(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	outcome := "error"
	defer func() {
		s.checkoutDur.Record(r.Context(), time.Since(start).Seconds(),
			metric.WithAttributes(attribute.String("outcome", outcome)))
	}()

	var req shop.OrderRequest
	if err := httpserver.DecodeJSON(w, r, &req); err != nil {
		outcome = "invalid"
		httpserver.WriteError(w, r, http.StatusBadRequest, err)
		return
	}
	if err := req.Validate(); err != nil {
		outcome = "invalid"
		httpserver.WriteError(w, r, http.StatusBadRequest, err)
		return
	}
	tier := TierFor(req.CustomerID)
	ctx := WithTier(r.Context(), tier)
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("customer.id", req.CustomerID),
		attribute.String("customer.tier", tier),
	)
	if err := s.faults.Apply(ctx, "storefront.checkout"); err != nil {
		s.log.ErrorContext(ctx, "checkout failed", "error", err)
		httpserver.WriteError(w, r, http.StatusInternalServerError, err)
		return
	}

	var order shop.Order
	if err := s.orders.Do(ctx, http.MethodPost, "/orders", req, &order); err != nil {
		switch shop.StatusOf(err) {
		case http.StatusConflict:
			outcome = "out_of_stock"
		case http.StatusPaymentRequired:
			outcome = "payment_declined"
		case http.StatusBadRequest, http.StatusNotFound:
			outcome = "invalid"
		}
		s.upstreamError(w, r, err)
		return
	}
	outcome = "placed"
	httpserver.WriteJSON(w, http.StatusCreated, order)
}

// upstreamError maps a downstream failure onto the storefront's response:
// client errors pass through, everything else is a 502.
func (s *Service) upstreamError(w http.ResponseWriter, r *http.Request, err error) {
	st := shop.StatusOf(err)
	switch {
	case st >= 400 && st < 500:
		httpserver.WriteError(w, r, st, err)
	default:
		s.log.ErrorContext(r.Context(), "upstream call failed", "route", r.Pattern, "error", err)
		httpserver.WriteError(w, r, http.StatusBadGateway, fmt.Errorf("upstream: %w", err))
	}
}

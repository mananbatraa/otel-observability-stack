// Package catalog is the product catalog service: it lists products and
// reserves stock for orders, all-or-nothing.
package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/mananbatraa/otel-observability-stack/internal/faults"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/shop"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

// Errors returned by Store.
var (
	ErrNotFound   = errors.New("not found")
	ErrOutOfStock = errors.New("out of stock")
)

// DefaultProducts is the demo catalog.
func DefaultProducts() []shop.Product {
	return []shop.Product{
		{ID: "sku-espresso", Name: "Espresso beans 1kg", PriceCents: 2400, Stock: 500},
		{ID: "sku-grinder", Name: "Burr grinder", PriceCents: 12900, Stock: 120},
		{ID: "sku-kettle", Name: "Gooseneck kettle", PriceCents: 6900, Stock: 200},
		{ID: "sku-filter", Name: "Paper filters x100", PriceCents: 600, Stock: 1000},
		{ID: "sku-scale", Name: "Brew scale", PriceCents: 3900, Stock: 150},
		{ID: "sku-mug", Name: "Ceramic mug", PriceCents: 1500, Stock: 300},
	}
}

// Store is the in-memory product and reservation store.
type Store struct {
	mu           sync.Mutex
	products     map[string]*shop.Product
	initial      map[string]int
	reservations map[string]shop.Reservation
}

// NewStore returns a store seeded with products.
func NewStore(products []shop.Product) *Store {
	s := &Store{
		products:     make(map[string]*shop.Product, len(products)),
		initial:      make(map[string]int, len(products)),
		reservations: make(map[string]shop.Reservation),
	}
	for _, p := range products {
		p := p
		s.products[p.ID] = &p
		s.initial[p.ID] = p.Stock
	}
	return s
}

// List returns products sorted by ID.
func (s *Store) List() []shop.Product {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]shop.Product, 0, len(s.products))
	for _, p := range s.products {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get returns one product.
func (s *Store) Get(id string) (shop.Product, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.products[id]
	if !ok {
		return shop.Product{}, fmt.Errorf("product %q: %w", id, ErrNotFound)
	}
	return *p, nil
}

// Reserve holds stock for every item or for none of them.
func (s *Store) Reserve(id, orderID string, items []shop.Item) (shop.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := shop.Reservation{ID: id, OrderID: orderID, Lines: make([]shop.Line, 0, len(items))}
	for _, it := range items {
		p, ok := s.products[it.ProductID]
		if !ok {
			return shop.Reservation{}, fmt.Errorf("product %q: %w", it.ProductID, ErrNotFound)
		}
		if p.Stock < it.Quantity {
			return shop.Reservation{}, fmt.Errorf("product %q has %d left, want %d: %w",
				it.ProductID, p.Stock, it.Quantity, ErrOutOfStock)
		}
		res.Lines = append(res.Lines, shop.Line{Item: it, UnitPriceCents: p.PriceCents})
		res.TotalCents += p.PriceCents * int64(it.Quantity)
	}
	for _, it := range items {
		s.products[it.ProductID].Stock -= it.Quantity
	}
	s.reservations[id] = res
	return res, nil
}

// Release returns a reservation's stock. Releasing twice is a no-op that
// reports ErrNotFound, so callers can retry safely.
func (s *Store) Release(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.reservations[id]
	if !ok {
		return fmt.Errorf("reservation %q: %w", id, ErrNotFound)
	}
	for _, l := range res.Lines {
		if p, ok := s.products[l.ProductID]; ok {
			p.Stock += l.Quantity
		}
	}
	delete(s.reservations, id)
	return nil
}

// Restock tops every product back up to its initial stock and returns how
// many products were restocked. The demo calls it periodically so load
// generation can run forever.
func (s *Store) Restock() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, p := range s.products {
		if p.Stock < s.initial[id] {
			p.Stock = s.initial[id]
			n++
		}
	}
	return n
}

// Service exposes the store over HTTP.
type Service struct {
	store  *Store
	faults *faults.Injector
	tracer trace.Tracer

	reservations metric.Int64Counter
}

// New builds the service and registers its metrics on tel.Meter.
func New(store *Store, inj *faults.Injector, tel *telemetry.Telemetry) (*Service, error) {
	s := &Service{store: store, faults: inj, tracer: tel.Tracer}
	var err error
	s.reservations, err = tel.Meter.Int64Counter("shop.catalog.reservations",
		metric.WithDescription("Stock reservation attempts by result."),
		metric.WithUnit("{reservation}"))
	if err != nil {
		return nil, err
	}
	_, err = tel.Meter.Int64ObservableGauge("shop.catalog.stock",
		metric.WithDescription("Units in stock per product."),
		metric.WithUnit("{unit}"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			for _, p := range store.List() {
				o.Observe(int64(p.Stock), metric.WithAttributes(attribute.String("product.id", p.ID)))
			}
			return nil
		}))
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Register adds the service's routes to srv.
func (s *Service) Register(srv *httpserver.Server) {
	srv.Handle("GET /products", s.list)
	srv.Handle("GET /products/{id}", s.get)
	srv.Handle("POST /reservations", s.reserve)
	srv.Handle("DELETE /reservations/{id}", s.release)
	srv.Handle("/admin/faults", s.faults.Handler().ServeHTTP)
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	if err := s.faults.Apply(r.Context(), "catalog.list"); err != nil {
		httpserver.WriteError(w, r, http.StatusInternalServerError, err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, s.store.List())
}

func (s *Service) get(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.Get(r.PathValue("id"))
	if err != nil {
		httpserver.WriteError(w, r, http.StatusNotFound, err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, p)
}

func (s *Service) reserve(w http.ResponseWriter, r *http.Request) {
	var req shop.ReservationRequest
	if err := httpserver.DecodeJSON(w, r, &req); err != nil {
		httpserver.WriteError(w, r, http.StatusBadRequest, err)
		return
	}
	if err := shop.ValidateItems(req.Items); err != nil {
		httpserver.WriteError(w, r, http.StatusBadRequest, err)
		return
	}

	ctx, span := s.tracer.Start(r.Context(), "catalog.reserve", trace.WithAttributes(
		attribute.String("order.id", req.OrderID),
		attribute.Int("reservation.items", len(req.Items)),
	))
	defer span.End()

	if err := s.faults.Apply(ctx, "catalog.reserve"); err != nil {
		s.count(ctx, "error")
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		httpserver.WriteError(w, r, http.StatusInternalServerError, err)
		return
	}
	res, err := s.store.Reserve(newID("res"), req.OrderID, req.Items)
	switch {
	case errors.Is(err, ErrNotFound):
		s.count(ctx, "unknown_product")
		httpserver.WriteError(w, r, http.StatusNotFound, err)
		return
	case errors.Is(err, ErrOutOfStock):
		s.count(ctx, "out_of_stock")
		span.AddEvent("out_of_stock")
		httpserver.WriteError(w, r, http.StatusConflict, err)
		return
	case err != nil:
		s.count(ctx, "error")
		httpserver.WriteError(w, r, http.StatusInternalServerError, err)
		return
	}
	s.count(ctx, "ok")
	span.SetAttributes(
		attribute.String("reservation.id", res.ID),
		attribute.Int64("reservation.total_cents", res.TotalCents),
	)
	httpserver.WriteJSON(w, http.StatusCreated, res)
}

func (s *Service) release(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Release(r.PathValue("id")); err != nil {
		httpserver.WriteError(w, r, http.StatusNotFound, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) count(ctx context.Context, result string) {
	s.reservations.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// RestockLoop calls Restock every interval until ctx ends.
func (s *Service) RestockLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n := s.store.Restock(); n > 0 {
				_, span := s.tracer.Start(ctx, "catalog.restock", trace.WithNewRoot(),
					trace.WithAttributes(attribute.Int("restock.products", n)))
				span.End()
			}
		}
	}
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

// Package loadgen drives realistic traffic at the storefront: an open-loop
// arrival rate (requests are started on schedule whether or not earlier ones
// finished, so latency spikes are not hidden by coordinated omission) with a
// configurable browse/checkout mix.
package loadgen

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/shop"
)

// Config controls a load run.
type Config struct {
	// TargetURL is the storefront base URL.
	TargetURL string
	// RPS is the arrival rate in requests per second.
	RPS float64
	// Duration of the run; 0 runs until the context is cancelled.
	Duration time.Duration
	// CheckoutRatio is the fraction of requests that are checkouts (0..1).
	CheckoutRatio float64
	// Customers is the size of the simulated customer pool.
	Customers int
	// MaxInFlight caps concurrent requests; arrivals beyond it are dropped
	// and counted, so an overloaded target shows up instead of being hidden.
	MaxInFlight int
	// Seed makes the request mix reproducible (0 = random).
	Seed uint64
}

// Validate checks the config.
func (c Config) Validate() error {
	var errs []error
	if c.TargetURL == "" {
		errs = append(errs, errors.New("target URL is required"))
	}
	if c.RPS <= 0 {
		errs = append(errs, errors.New("rps must be > 0"))
	}
	if c.CheckoutRatio < 0 || c.CheckoutRatio > 1 {
		errs = append(errs, errors.New("checkout ratio must be in [0, 1]"))
	}
	if c.Customers <= 0 {
		errs = append(errs, errors.New("customers must be > 0"))
	}
	if c.MaxInFlight <= 0 {
		errs = append(errs, errors.New("max in-flight must be > 0"))
	}
	return errors.Join(errs...)
}

// Products is the SKU list the generator buys from.
var Products = []string{"sku-espresso", "sku-grinder", "sku-kettle", "sku-filter", "sku-scale", "sku-mug"}

// Result is one finished request.
type Result struct {
	Op      string
	Status  int // 0 when the request failed before a response
	Latency time.Duration
}

// Stats aggregates results. Safe for concurrent use.
type Stats struct {
	mu        sync.Mutex
	byKey     map[string]int
	latencies map[string][]time.Duration
	dropped   int
}

// NewStats returns empty stats.
func NewStats() *Stats {
	return &Stats{byKey: map[string]int{}, latencies: map[string][]time.Duration{}}
}

// Add records a result.
func (s *Stats) Add(r Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byKey[fmt.Sprintf("%s %d", r.Op, r.Status)]++
	s.latencies[r.Op] = append(s.latencies[r.Op], r.Latency)
}

// Drop records an arrival that was skipped because MaxInFlight was reached.
func (s *Stats) Drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropped++
}

// Summary is a snapshot of Stats.
type Summary struct {
	Counts  map[string]int // "op status" -> count
	Total   int
	Errors  int // status 0 or >= 500
	Dropped int
	P50     map[string]time.Duration
	P99     map[string]time.Duration
}

// Summary computes counts and latency percentiles.
func (s *Stats) Summary() Summary {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Summary{Counts: map[string]int{}, Dropped: s.dropped, P50: map[string]time.Duration{}, P99: map[string]time.Duration{}}
	for k, v := range s.byKey {
		out.Counts[k] = v
		out.Total += v
		var op string
		var st int
		if _, err := fmt.Sscanf(k, "%s %d", &op, &st); err == nil && (st == 0 || st >= 500) {
			out.Errors += v
		}
	}
	for op, ls := range s.latencies {
		sorted := append([]time.Duration(nil), ls...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		out.P50[op] = Percentile(sorted, 0.50)
		out.P99[op] = Percentile(sorted, 0.99)
	}
	return out
}

// String renders the summary as a small table.
func (s Summary) String() string {
	var b strings.Builder
	keys := make([]string, 0, len(s.Counts))
	for k := range s.Counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(&b, "requests=%d errors=%d dropped=%d\n", s.Total, s.Errors, s.Dropped)
	for _, k := range keys {
		fmt.Fprintf(&b, "  %-22s %d\n", k, s.Counts[k])
	}
	ops := make([]string, 0, len(s.P50))
	for op := range s.P50 {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	for _, op := range ops {
		fmt.Fprintf(&b, "  %-10s p50=%v p99=%v\n", op, s.P50[op].Round(time.Microsecond), s.P99[op].Round(time.Microsecond))
	}
	return b.String()
}

// Percentile returns the q-quantile (nearest rank) of sorted durations.
func Percentile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(q*float64(len(sorted))+0.999999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// Generator issues requests.
type Generator struct {
	cfg    Config
	client *shop.Client
	rng    *rand.Rand
	rngMu  sync.Mutex
	Stats  *Stats
}

// New returns a generator that sends requests with httpClient.
func New(cfg Config, httpClient *http.Client) (*Generator, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	seed := cfg.Seed
	if seed == 0 {
		seed = rand.Uint64()
	}
	return &Generator{
		cfg:    cfg,
		client: &shop.Client{Service: "storefront", BaseURL: cfg.TargetURL, HTTP: httpClient},
		rng:    rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		Stats:  NewStats(),
	}, nil
}

// Request is one planned request.
type Request struct {
	Op    string // "browse" or "checkout"
	Order shop.OrderRequest
}

// Next plans the next request from the mix.
func (g *Generator) Next() Request {
	g.rngMu.Lock()
	defer g.rngMu.Unlock()
	if g.rng.Float64() >= g.cfg.CheckoutRatio {
		return Request{Op: "browse"}
	}
	n := 1 + g.rng.IntN(3)
	perm := g.rng.Perm(len(Products))
	items := make([]shop.Item, n)
	for i := range n {
		items[i] = shop.Item{ProductID: Products[perm[i]], Quantity: 1 + g.rng.IntN(2)}
	}
	return Request{Op: "checkout", Order: shop.OrderRequest{
		CustomerID: fmt.Sprintf("cust-%04d", g.rng.IntN(g.cfg.Customers)),
		Items:      items,
	}}
}

// Do sends one request and records the result.
func (g *Generator) Do(ctx context.Context, req Request) Result {
	start := time.Now()
	var err error
	switch req.Op {
	case "checkout":
		err = g.client.Do(ctx, http.MethodPost, "/api/checkout", req.Order, nil)
	default:
		err = g.client.Do(ctx, http.MethodGet, "/api/products", nil, nil)
	}
	res := Result{Op: req.Op, Latency: time.Since(start), Status: http.StatusOK}
	if req.Op == "checkout" {
		res.Status = http.StatusCreated
	}
	if err != nil {
		res.Status = shop.StatusOf(err) // 0 for transport errors
	}
	g.Stats.Add(res)
	return res
}

// Run issues requests at cfg.RPS until the duration elapses or ctx is
// cancelled, then waits for in-flight requests and returns the summary.
func (g *Generator) Run(ctx context.Context) Summary {
	if g.cfg.Duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, g.cfg.Duration)
		defer cancel()
	}
	interval := time.Duration(float64(time.Second) / g.cfg.RPS)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	sem := make(chan struct{}, g.cfg.MaxInFlight)
	var wg sync.WaitGroup
	reqCtx := context.WithoutCancel(ctx)
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-ticker.C:
			select {
			case sem <- struct{}{}:
			default:
				g.Stats.Drop()
				continue
			}
			wg.Add(1)
			go func(req Request) {
				defer wg.Done()
				defer func() { <-sem }()
				rctx, cancel := context.WithTimeout(reqCtx, 15*time.Second)
				defer cancel()
				g.Do(rctx, req)
			}(g.Next())
		}
	}
	wg.Wait()
	return g.Stats.Summary()
}

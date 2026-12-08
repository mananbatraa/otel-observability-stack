// Package e2e_test boots storefront, orders and catalog in-process, wired
// together over real HTTP with in-memory telemetry, and checks that one
// checkout produces one connected trace, correct metrics and correlated logs.
package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/mananbatraa/otel-observability-stack/internal/catalog"
	"github.com/mananbatraa/otel-observability-stack/internal/faults"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/orders"
	"github.com/mananbatraa/otel-observability-stack/internal/shop"
	"github.com/mananbatraa/otel-observability-stack/internal/storefront"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry/telemetrytest"
)

type stack struct {
	spans                           *tracetest.SpanRecorder
	front, ord, cat                 *telemetrytest.Harness
	frontURL, ordersURL, catalogURL string
	store                           *catalog.Store
	gateway                         *fakeGateway
}

type fakeGateway struct{ decline bool }

func (g *fakeGateway) Charge(ctx context.Context, _ string, _ int64) error {
	if g.decline {
		return orders.ErrPaymentDeclined
	}
	return nil
}

func newStack(t *testing.T) *stack {
	t.Helper()
	s := &stack{spans: tracetest.NewSpanRecorder(), gateway: &fakeGateway{}}
	s.front = telemetrytest.New(t, "storefront", s.spans)
	s.ord = telemetrytest.New(t, "orders", s.spans)
	s.cat = telemetrytest.New(t, "catalog", s.spans)
	s.frontURL, s.ordersURL, s.catalogURL, s.store = startServices(t, s.front.Telemetry, s.ord.Telemetry, s.cat.Telemetry, s.gateway)
	return s
}

// startServices runs catalog, orders and storefront on loopback HTTP, each
// with its own telemetry, and returns their base URLs and the stock store.
func startServices(tb testing.TB, front, ord, cat *telemetry.Telemetry, gw orders.PaymentGateway) (frontURL, ordersURL, catalogURL string, store *catalog.Store) {
	tb.Helper()
	noFaults := func() *faults.Injector {
		inj, err := faults.New(faults.Settings{})
		if err != nil {
			tb.Fatal(err)
		}
		return inj
	}

	store = catalog.NewStore([]shop.Product{
		{ID: "a", Name: "A", PriceCents: 1000, Stock: 10},
		{ID: "b", Name: "B", PriceCents: 250, Stock: 1},
		{ID: "bench", Name: "Benchmark", PriceCents: 100, Stock: 1 << 40},
	})
	catSrv := httpserver.New("catalog", cat)
	catSvc, err := catalog.New(store, noFaults(), cat)
	if err != nil {
		tb.Fatal(err)
	}
	catSvc.Register(catSrv)
	cts := httptest.NewServer(catSrv.Handler())
	tb.Cleanup(cts.Close)

	ordSrv := httpserver.New("orders", ord)
	ordSvc, err := orders.New(orders.NewRepo(),
		&shop.Client{Service: "catalog", BaseURL: cts.URL, HTTP: httpserver.NewClient(ord, 5*time.Second)},
		gw, noFaults(), ord)
	if err != nil {
		tb.Fatal(err)
	}
	ordSvc.Register(ordSrv)
	ots := httptest.NewServer(ordSrv.Handler())
	tb.Cleanup(ots.Close)

	frontSrv := httpserver.New("storefront", front)
	client := httpserver.NewClient(front, 5*time.Second)
	frontSvc, err := storefront.New(
		&shop.Client{Service: "catalog", BaseURL: cts.URL, HTTP: client},
		&shop.Client{Service: "orders", BaseURL: ots.URL, HTTP: client},
		noFaults(), front)
	if err != nil {
		tb.Fatal(err)
	}
	frontSvc.Register(frontSrv)
	fts := httptest.NewServer(frontSrv.Handler())
	tb.Cleanup(fts.Close)
	return fts.URL, ots.URL, cts.URL, store
}

func post(t *testing.T, url string, body any) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func checkout(t *testing.T, s *stack, items ...shop.Item) (*http.Response, []byte) {
	t.Helper()
	return post(t, s.frontURL+"/api/checkout", shop.OrderRequest{CustomerID: "cust-0001", Items: items})
}

// waitSpans waits until the recorder holds at least n ended spans: server
// spans end just after the response is written.
func waitSpans(t *testing.T, r *tracetest.SpanRecorder, n int) []sdktrace.ReadOnlySpan {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		ended := r.Ended()
		if len(ended) >= n || time.Now().After(deadline) {
			return ended
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func service(s sdktrace.ReadOnlySpan) string {
	for _, kv := range s.Resource().Attributes() {
		if kv.Key == "service.name" {
			return kv.Value.AsString()
		}
	}
	return ""
}

func attr(s sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func findSpan(t *testing.T, spans []sdktrace.ReadOnlySpan, svc, name string, kind trace.SpanKind) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, s := range spans {
		if service(s) == svc && s.Name() == name && s.SpanKind() == kind {
			return s
		}
	}
	var have []string
	for _, s := range spans {
		have = append(have, service(s)+":"+s.Name()+":"+s.SpanKind().String())
	}
	t.Fatalf("no %s span %q (%s); have %v", svc, name, kind, have)
	return nil
}

func TestCheckoutProducesOneConnectedTrace(t *testing.T) {
	s := newStack(t)
	resp, body := checkout(t, s, shop.Item{ProductID: "a", Quantity: 2})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var order shop.Order
	if err := json.Unmarshal(body, &order); err != nil {
		t.Fatal(err)
	}
	if order.Status != shop.StatusPlaced || order.TotalCents != 2000 {
		t.Fatalf("order = %+v", order)
	}

	spans := waitSpans(t, s.spans, 7)
	front := findSpan(t, spans, "storefront", "POST /api/checkout", trace.SpanKindServer)
	frontClient := findSpan(t, spans, "storefront", "POST", trace.SpanKindClient)
	ordServer := findSpan(t, spans, "orders", "POST /orders", trace.SpanKindServer)
	place := findSpan(t, spans, "orders", "orders.place", trace.SpanKindInternal)
	pay := findSpan(t, spans, "orders", "payment.charge", trace.SpanKindClient)
	ordClient := findSpan(t, spans, "orders", "POST", trace.SpanKindClient)
	catServer := findSpan(t, spans, "catalog", "POST /reservations", trace.SpanKindServer)
	reserve := findSpan(t, spans, "catalog", "catalog.reserve", trace.SpanKindInternal)

	traceID := front.SpanContext().TraceID()
	if order.TraceID != traceID.String() {
		t.Errorf("order.trace_id = %s, want %s", order.TraceID, traceID)
	}
	for _, sp := range []sdktrace.ReadOnlySpan{frontClient, ordServer, place, pay, ordClient, catServer, reserve} {
		if sp.SpanContext().TraceID() != traceID {
			t.Errorf("%s/%s in trace %s, want %s", service(sp), sp.Name(), sp.SpanContext().TraceID(), traceID)
		}
	}
	// Parent chain: storefront server -> client -> orders server -> place
	// -> {payment, client -> catalog server -> reserve}.
	parentOf := map[string][2]sdktrace.ReadOnlySpan{
		"storefront client": {frontClient, front},
		"orders server":     {ordServer, frontClient},
		"orders.place":      {place, ordServer},
		"payment.charge":    {pay, place},
		"orders client":     {ordClient, place},
		"catalog server":    {catServer, ordClient},
		"catalog.reserve":   {reserve, catServer},
	}
	for name, pc := range parentOf {
		if got, want := pc[0].Parent().SpanID(), pc[1].SpanContext().SpanID(); got != want {
			t.Errorf("%s parent = %s, want %s", name, got, want)
		}
	}
	if !ordServer.Parent().IsRemote() || !catServer.Parent().IsRemote() {
		t.Error("server spans should have remote parents (context propagated over HTTP)")
	}
	if v, ok := attr(front, "http.route"); !ok || v.AsString() != "/api/checkout" {
		t.Errorf("storefront http.route = %v (%v)", v.AsString(), ok)
	}
}

func TestBaggageCarriesCustomerTierDownstream(t *testing.T) {
	s := newStack(t)
	resp, body := checkout(t, s, shop.Item{ProductID: "a", Quantity: 1})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	spans := waitSpans(t, s.spans, 7)
	ordServer := findSpan(t, spans, "orders", "POST /orders", trace.SpanKindServer)
	v, ok := attr(ordServer, "customer.tier")
	if want := storefront.TierFor("cust-0001"); !ok || v.AsString() != want {
		t.Fatalf("orders span customer.tier = %q (%v), want %q", v.AsString(), ok, want)
	}
}

// TestForceSampleBaggageReachesEveryService: a client that sends baggage
// debug.force_sample=true gets the flag on every service's server span, so
// the collector's tail sampler keeps the whole trace.
func TestForceSampleBaggageReachesEveryService(t *testing.T) {
	s := newStack(t)
	b, _ := json.Marshal(shop.OrderRequest{CustomerID: "cust-0001", Items: []shop.Item{{ProductID: "a", Quantity: 1}}})
	req, _ := http.NewRequest(http.MethodPost, s.frontURL+"/api/checkout", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Baggage", "debug.force_sample=true")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status %d", resp.StatusCode)
	}
	spans := waitSpans(t, s.spans, 7)
	for _, sp := range []sdktrace.ReadOnlySpan{
		findSpan(t, spans, "storefront", "POST /api/checkout", trace.SpanKindServer),
		findSpan(t, spans, "orders", "POST /orders", trace.SpanKindServer),
		findSpan(t, spans, "catalog", "POST /reservations", trace.SpanKindServer),
	} {
		if v, ok := attr(sp, "debug.force_sample"); !ok || !v.AsBool() {
			t.Errorf("%s %s: debug.force_sample = %v (%v), want true", service(sp), sp.Name(), v.AsBool(), ok)
		}
	}
}

func TestPaymentDeclineReleasesReservedStock(t *testing.T) {
	s := newStack(t)
	s.gateway.decline = true
	resp, body := checkout(t, s, shop.Item{ProductID: "a", Quantity: 3})
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	p, err := s.store.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	if p.Stock != 10 {
		t.Fatalf("stock after declined payment = %d, want 10 (reservation released)", p.Stock)
	}
	spans := waitSpans(t, s.spans, 9)
	findSpan(t, spans, "catalog", "DELETE /reservations/{id}", trace.SpanKindServer)

	rm := s.ord.Collect(t)
	if got := counterValue(t, rm, "shop.orders", "outcome", orders.OutcomeDeclined); got != 1 {
		t.Fatalf("shop.orders{outcome=payment_declined} = %d, want 1", got)
	}
	// A declined payment is a business outcome, not a server error: the
	// storefront span must not be marked as failed.
	front := findSpan(t, spans, "storefront", "POST /api/checkout", trace.SpanKindServer)
	if front.Status().Code == codes.Error {
		t.Fatal("declined payment marked storefront span as error")
	}
}

func TestOutOfStockIsAClientError(t *testing.T) {
	s := newStack(t)
	resp, body := checkout(t, s, shop.Item{ProductID: "b", Quantity: 2})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	rm := s.ord.Collect(t)
	if got := counterValue(t, rm, "shop.orders", "outcome", orders.OutcomeNoStock); got != 1 {
		t.Fatalf("shop.orders{outcome=out_of_stock} = %d, want 1", got)
	}
}

func TestInjectedCatalogFaultSurfacesAs502WithTraceID(t *testing.T) {
	s := newStack(t)
	req, _ := http.NewRequest(http.MethodPut, s.catalogURL+"/admin/faults", strings.NewReader(`{"error_rate":1}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set faults: %d", resp.StatusCode)
	}

	resp, body := checkout(t, s, shop.Item{ProductID: "a", Quantity: 1})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var eb httpserver.ErrorBody
	if err := json.Unmarshal(body, &eb); err != nil {
		t.Fatal(err)
	}
	spans := waitSpans(t, s.spans, 8)
	front := findSpan(t, spans, "storefront", "POST /api/checkout", trace.SpanKindServer)
	if eb.TraceID != front.SpanContext().TraceID().String() || resp.Header.Get("Trace-Id") != eb.TraceID {
		t.Fatalf("error trace_id %q / header %q, want %s", eb.TraceID, resp.Header.Get("Trace-Id"), front.SpanContext().TraceID())
	}
	for _, sp := range []sdktrace.ReadOnlySpan{
		front,
		findSpan(t, spans, "orders", "orders.place", trace.SpanKindInternal),
		findSpan(t, spans, "catalog", "catalog.reserve", trace.SpanKindInternal),
	} {
		if sp.Status().Code != codes.Error {
			t.Errorf("%s/%s status = %v, want Error", service(sp), sp.Name(), sp.Status())
		}
	}
	reserve := findSpan(t, spans, "catalog", "catalog.reserve", trace.SpanKindInternal)
	var sawFault bool
	for _, ev := range reserve.Events() {
		sawFault = sawFault || ev.Name == "fault.error"
	}
	if !sawFault {
		t.Error("catalog.reserve span has no fault.error event")
	}
	// The failure is logged with the same trace ID, both on stdout and OTLP.
	if !strings.Contains(s.front.Stdout.String(), `"trace_id":"`+eb.TraceID+`"`) {
		t.Errorf("storefront stdout log lacks trace_id %s:\n%s", eb.TraceID, s.front.Stdout.String())
	}
	var otlpCorrelated bool
	for _, r := range s.ord.Logs.Records() {
		otlpCorrelated = otlpCorrelated || r.TraceID().String() == eb.TraceID
	}
	if !otlpCorrelated {
		t.Error("orders OTLP log records do not carry the failing trace ID")
	}
}

func TestInjectedCatalogPanicIsRecoveredAndLogged(t *testing.T) {
	s := newStack(t)
	req, _ := http.NewRequest(http.MethodPut, s.catalogURL+"/admin/faults", strings.NewReader(`{"panic_rate":1}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set faults: %d", resp.StatusCode)
	}

	// The catalog panics while reserving stock; its recoverer answers 500,
	// which the storefront reports as a bad gateway. The process survives.
	resp, body := checkout(t, s, shop.Item{ProductID: "a", Quantity: 1})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	traceID := resp.Header.Get("Trace-Id")
	var logged bool
	for _, r := range s.cat.Logs.Records() {
		logged = logged || (r.Body().AsString() == httpserver.PanicLogMessage && r.TraceID().String() == traceID)
	}
	if !logged {
		t.Fatalf("catalog did not log %q with trace %s", httpserver.PanicLogMessage, traceID)
	}
	if p, err := s.store.Get("a"); err != nil || p.Stock != 10 {
		t.Errorf("stock after panicked reserve = %d (%v), want 10 (untouched)", p.Stock, err)
	}
	if resp, _ := http.Get(s.catalogURL + "/healthz"); resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatal("catalog not healthy after a recovered panic")
	} else {
		_ = resp.Body.Close()
	}
}

func TestServerMetricsAreLabelledByRoute(t *testing.T) {
	s := newStack(t)
	for range 3 {
		if resp, body := checkout(t, s, shop.Item{ProductID: "a", Quantity: 1}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("status %d: %s", resp.StatusCode, body)
		}
	}
	// Probes must not count towards the SLO.
	if resp, err := http.Get(s.frontURL + "/healthz"); err == nil {
		_ = resp.Body.Close()
	}
	waitSpans(t, s.spans, 21)
	rm := s.front.Collect(t)
	m, ok := telemetrytest.Find(rm, "http.server.request.duration")
	if !ok {
		t.Fatal("no http.server.request.duration metric")
	}
	h, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("data is %T", m.Data)
	}
	routes := map[string]uint64{}
	for _, dp := range h.DataPoints {
		r, _ := dp.Attributes.Value("http.route")
		routes[r.AsString()] += dp.Count
		if len(dp.Bounds) == 0 || !contains(dp.Bounds, 0.3) {
			t.Errorf("bounds %v do not include the 0.3s SLO threshold", dp.Bounds)
		}
	}
	if routes["/api/checkout"] != 3 {
		t.Fatalf("checkout count by route = %v, want 3 on /api/checkout", routes)
	}
	if _, probe := routes["/healthz"]; probe {
		t.Fatalf("probe requests were recorded: %v", routes)
	}
	if _, ok := telemetrytest.Find(rm, "shop.checkout.duration"); !ok {
		t.Fatal("no shop.checkout.duration metric")
	}
	if _, ok := telemetrytest.Find(s.cat.Collect(t), "shop.catalog.stock"); !ok {
		t.Fatal("no shop.catalog.stock gauge")
	}
}

func contains(xs []float64, x float64) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func counterValue(t *testing.T, rm metricdata.ResourceMetrics, name, key, val string) int64 {
	t.Helper()
	m, ok := telemetrytest.Find(rm, name)
	if !ok {
		t.Fatalf("metric %s not found", name)
	}
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s is %T", name, m.Data)
	}
	var total int64
	for _, dp := range sum.DataPoints {
		if v, ok := dp.Attributes.Value(attribute.Key(key)); ok && v.AsString() == val {
			total += dp.Value
		}
	}
	return total
}

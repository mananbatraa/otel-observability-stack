package e2e_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/mananbatraa/otel-observability-stack/internal/shop"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry/telemetrytest"
)

// BenchmarkInstrumentationOverhead measures what OpenTelemetry costs a
// request through the real services over loopback HTTP:
//
//   - noop: no-op providers (the uninstrumented baseline; JSON logs only)
//   - sdk:  the production SDK pipeline (batch spans, periodic metrics,
//     batch OTLP logs, route-labelled HTTP metrics, context propagation)
//     with exporters that discard, so the network is not measured
//
// A checkout is 3 server spans, 2 client spans, 3 internal spans, ~15
// metric recordings and a few log records across the three services.
//
//	go test ./internal/e2e -run '^$' -bench InstrumentationOverhead -benchmem
func BenchmarkInstrumentationOverhead(b *testing.B) {
	modes := []struct {
		name string
		tel  func(b *testing.B, svc string) *telemetry.Telemetry
	}{
		{"noop", func(_ *testing.B, svc string) *telemetry.Telemetry {
			return telemetry.Noop(svc, io.Discard, slog.LevelInfo)
		}},
		{"sdk", func(b *testing.B, svc string) *telemetry.Telemetry {
			return telemetrytest.NewDiscarding(b, svc, io.Discard)
		}},
	}
	body, _ := json.Marshal(shop.OrderRequest{CustomerID: "cust-0001", Items: []shop.Item{{ProductID: "bench", Quantity: 1}}})
	for _, m := range modes {
		b.Run("checkout/"+m.name, func(b *testing.B) {
			frontURL, _, _, _ := startServices(b, m.tel(b, "storefront"), m.tel(b, "orders"), m.tel(b, "catalog"), &fakeGateway{})
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				resp, err := http.Post(frontURL+"/api/checkout", "application/json", bytes.NewReader(body))
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusCreated {
					b.Fatalf("status %d", resp.StatusCode)
				}
			}
		})
		b.Run("products/"+m.name, func(b *testing.B) {
			frontURL, _, _, _ := startServices(b, m.tel(b, "storefront"), m.tel(b, "orders"), m.tel(b, "catalog"), &fakeGateway{})
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				resp, err := http.Get(frontURL + "/api/products")
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					b.Fatalf("status %d", resp.StatusCode)
				}
			}
		})
	}
}

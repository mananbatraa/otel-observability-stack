package telemetry

import (
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// LatencyBuckets are the histogram boundaries (seconds) for every duration
// histogram in the stack. The SLO latency threshold (SLOLatencyThreshold)
// must be one of them, otherwise the "fast requests" SLI in the Prometheus
// rules cannot be computed exactly from a bucket.
var LatencyBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.2, 0.25, 0.3, 0.4, 0.5, 0.75, 1, 1.5, 2.5, 5, 10,
}

// SLOLatencyThreshold is the latency objective boundary in seconds. It is
// mirrored in deploy/prometheus/rules/slo.rules.yml (le="0.3").
const SLOLatencyThreshold = 0.3

// Views returns the metric views applied to every service.
func Views() []sdkmetric.View {
	agg := sdkmetric.AggregationExplicitBucketHistogram{Boundaries: LatencyBuckets}
	return []sdkmetric.View{
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "http.server.request.duration"},
			sdkmetric.Stream{Aggregation: agg},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "http.client.request.duration"},
			sdkmetric.Stream{Aggregation: agg},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "shop.*.duration"},
			sdkmetric.Stream{Aggregation: agg},
		),
	}
}

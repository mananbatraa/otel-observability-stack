package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/baggage"
)

// ForceSampleKey is both the W3C baggage member and the span attribute that
// ask the collector's tail sampler to keep a trace regardless of the
// probabilistic baseline (see deploy/otel-collector/config.yaml).
const ForceSampleKey = "debug.force_sample"

// ForceSampled reports whether ctx carries baggage debug.force_sample=true.
func ForceSampled(ctx context.Context) bool {
	return baggage.FromContext(ctx).Member(ForceSampleKey).Value() == "true"
}

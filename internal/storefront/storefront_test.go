package storefront

import (
	"context"
	"fmt"
	"testing"

	"go.opentelemetry.io/otel/baggage"
)

func TestTierForIsDeterministicAndMixed(t *testing.T) {
	counts := map[string]int{}
	for i := range 1000 {
		id := fmt.Sprintf("cust-%04d", i)
		tier := TierFor(id)
		if again := TierFor(id); again != tier {
			t.Fatalf("TierFor(%s) = %s then %s", id, tier, again)
		}
		counts[tier]++
	}
	if counts["premium"] < 120 || counts["premium"] > 280 || counts["standard"]+counts["premium"] != 1000 {
		t.Fatalf("tier mix = %v", counts)
	}
}

func TestWithTierSetsBaggage(t *testing.T) {
	ctx := WithTier(context.Background(), "premium")
	if v := baggage.FromContext(ctx).Member("customer.tier").Value(); v != "premium" {
		t.Fatalf("baggage tier = %q", v)
	}
	// Invalid values leave the context unchanged instead of failing.
	if v := baggage.FromContext(WithTier(context.Background(), "bad value;=")).Member("customer.tier").Value(); v != "" {
		t.Fatalf("invalid tier set baggage %q", v)
	}
}

package management

import "testing"

func TestNormalizeRoutingStrategyWeightedRoundRobin(t *testing.T) {
	for _, input := range []string{"weighted-round-robin", "weightedroundrobin", "wrr"} {
		got, ok := normalizeRoutingStrategy(input)
		if !ok || got != "weighted-round-robin" {
			t.Fatalf("normalizeRoutingStrategy(%q) = %q, %v; want weighted-round-robin, true", input, got, ok)
		}
	}
}

func TestNormalizeRoutingStrategyLeavesResetFirstToV8Config(t *testing.T) {
	if got, ok := normalizeRoutingStrategy("reset-first"); ok || got != "" {
		t.Fatalf("normalizeRoutingStrategy(reset-first) = %q, %v; want empty, false", got, ok)
	}
}

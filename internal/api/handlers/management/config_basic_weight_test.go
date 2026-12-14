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

func TestResetStrategyManagement(t *testing.T) {
	if strategy, ok := normalizeRoutingStrategy(" Earliest-Reset "); !ok || strategy != "earliest-reset" {
		t.Fatalf("strategy %q, ok %v", strategy, ok)
	}
}

package backend

import (
	"math"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

func TestRepriceDiffGroupsChangedEventsByRuleTransition(t *testing.T) {
	cost := func(value model.NanoUSD) *model.NanoUSD { return &value }
	var diff RepriceDiff
	old := model.Event{Provider: "claude", Model: "m", PriceRuleID: "old", KnownCost: cost(100)}
	diff.Observe(old, old, aggregate.PriceResult{RuleID: "old", KnownCost: cost(100)})
	diff.Observe(old, old, aggregate.PriceResult{RuleID: "new", KnownCost: cost(40)})
	diff.Observe(old, old, aggregate.PriceResult{RuleID: "new", KnownCost: cost(60)})
	unpriced := model.Event{Provider: "codex", Model: "x", UnpricedTokens: 7}
	diff.Observe(unpriced, unpriced, aggregate.PriceResult{RuleID: "catalog", KnownCost: cost(1_000)})

	changes := diff.Changes()
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	if first := changes[0]; first.Model != "x" || first.AfterCost != 1_000 || first.BeforeUnpricedTokens != 7 {
		t.Fatalf("largest delta should sort first: %+v", first)
	}
	if second := changes[1]; second.Events != 2 || second.BeforeCost != 200 || second.AfterCost != 100 ||
		second.BeforeRuleID != "old" || second.AfterRuleID != "new" {
		t.Fatalf("grouped change = %+v", second)
	}
}

func TestRepriceDiffRejectsOverflowingTotals(t *testing.T) {
	var diff RepriceDiff
	huge := RepriceChange{Provider: "p", Model: "m", Events: 1, BeforeCost: math.MaxInt64}
	if err := diff.Add(huge); err != nil {
		t.Fatal(err)
	}
	if err := diff.Add(huge); err == nil {
		t.Fatal("summing two MaxInt64 costs must fail instead of wrapping negative")
	}
	if changes := diff.Changes(); len(changes) != 1 || changes[0].BeforeCost != math.MaxInt64 || changes[0].Events != 1 {
		t.Fatalf("a failed merge must leave the group unchanged: %+v", changes)
	}
	if got := changeMagnitude(RepriceChange{BeforeCost: math.MinInt64}); got != math.MaxInt64 {
		t.Fatalf("magnitude of an out-of-range delta = %d", got)
	}
}

func TestRepriceDiffGroupsModelAliasTransitions(t *testing.T) {
	cost := func(value model.NanoUSD) *model.NanoUSD { return &value }
	var diff RepriceDiff
	original := "flash-eco"
	before := model.Event{Provider: "p", Model: "flash-eco", PriceRuleID: "rule", KnownCost: cost(10)}
	after := model.Event{Provider: "p", Model: "flash", ModelOriginal: &original}
	priced := aggregate.PriceResult{RuleID: "rule", KnownCost: cost(10)}
	for range 3 {
		if err := diff.Observe(before, after, priced); err != nil {
			t.Fatal(err)
		}
	}
	// Same price, same rule, same model: nothing to report.
	unchanged := model.Event{Provider: "p", Model: "flash", ModelOriginal: &original, PriceRuleID: "rule", KnownCost: cost(10)}
	if err := diff.Observe(unchanged, unchanged, priced); err != nil {
		t.Fatal(err)
	}
	changes := diff.Changes()
	if len(changes) != 1 || changes[0].Model != "flash" || changes[0].BeforeModel != "flash-eco" || changes[0].Events != 3 ||
		changes[0].BeforeCost != 30 || changes[0].AfterCost != 30 {
		t.Fatalf("model transition = %+v", changes)
	}
}

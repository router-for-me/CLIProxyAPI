package backend

import (
	"cmp"
	"fmt"
	"math"
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

// RepriceChange summarizes events whose stored model or price differs from the
// current price book, grouped by provider, model transition, and rule
// transition. Model is the model after reprocessing; BeforeModel is set only
// when a model alias changes it. Costs are sums over the group's events;
// unpriced events contribute zero cost and their tokens to the unpriced totals.
type RepriceChange struct {
	Provider             string        `json:"provider"`
	Model                string        `json:"model"`
	BeforeModel          string        `json:"before_model,omitempty"`
	BeforeRuleID         string        `json:"before_rule_id,omitempty"`
	AfterRuleID          string        `json:"after_rule_id,omitempty"`
	Events               int64         `json:"events"`
	BeforeCost           model.NanoUSD `json:"before_cost_usd"`
	AfterCost            model.NanoUSD `json:"after_cost_usd"`
	BeforeUnpricedTokens int64         `json:"before_unpriced_tokens"`
	AfterUnpricedTokens  int64         `json:"after_unpriced_tokens"`
}

type repriceChangeKey struct {
	provider, model, beforeModel, beforeRuleID, afterRuleID string
}

// RepriceDiff accumulates RepriceChange groups. Stores observe each event in a
// chunk before overwriting it; the reprice operation merges chunk results.
type RepriceDiff struct {
	groups map[repriceChangeKey]*RepriceChange
}

// Observe records a stored event whose reprocessed form (after, priced) would
// change its model, cost, rule, or unpriced tokens. Unchanged events are
// ignored. Stores that do not alias models pass the same event twice.
func (d *RepriceDiff) Observe(event, after model.Event, priced aggregate.PriceResult) error {
	if event.Model == after.Model && equalString(event.ModelOriginal, after.ModelOriginal) &&
		event.PriceRuleID == priced.RuleID && event.UnpricedTokens == priced.UnpricedTokens &&
		equalNanoUSD(event.KnownCost, priced.KnownCost) {
		return nil
	}
	change := RepriceChange{
		Provider: event.Provider, Model: after.Model,
		BeforeRuleID: event.PriceRuleID, AfterRuleID: priced.RuleID, Events: 1,
		BeforeUnpricedTokens: event.UnpricedTokens, AfterUnpricedTokens: priced.UnpricedTokens,
	}
	if event.KnownCost != nil {
		change.BeforeCost = *event.KnownCost
	}
	if priced.KnownCost != nil {
		change.AfterCost = *priced.KnownCost
	}
	if event.Model != after.Model {
		change.BeforeModel = event.Model
	}
	return d.Add(change)
}

// Add merges one change group into the diff. Sums that leave the int64 range
// fail like event pricing does, instead of wrapping into a wrong report.
func (d *RepriceDiff) Add(change RepriceChange) error {
	if d.groups == nil {
		d.groups = make(map[repriceChangeKey]*RepriceChange)
	}
	key := repriceChangeKey{change.Provider, change.Model, change.BeforeModel, change.BeforeRuleID, change.AfterRuleID}
	current, ok := d.groups[key]
	if !ok {
		copied := change
		d.groups[key] = &copied
		return nil
	}
	merged := *current
	var err error
	if merged.Events, err = addInt64(merged.Events, change.Events); err != nil {
		return err
	}
	if merged.BeforeCost, err = AddNanoUSD(merged.BeforeCost, change.BeforeCost); err != nil {
		return err
	}
	if merged.AfterCost, err = AddNanoUSD(merged.AfterCost, change.AfterCost); err != nil {
		return err
	}
	if merged.BeforeUnpricedTokens, err = addInt64(merged.BeforeUnpricedTokens, change.BeforeUnpricedTokens); err != nil {
		return err
	}
	if merged.AfterUnpricedTokens, err = addInt64(merged.AfterUnpricedTokens, change.AfterUnpricedTokens); err != nil {
		return err
	}
	*current = merged
	return nil
}

// AddNanoUSD adds two amounts, failing instead of wrapping outside the int64 range.
func AddNanoUSD(left, right model.NanoUSD) (model.NanoUSD, error) {
	sum, err := addInt64(int64(left), int64(right))
	return model.NanoUSD(sum), err
}

func addInt64(left, right int64) (int64, error) {
	if (right > 0 && left > math.MaxInt64-right) || (right < 0 && left < math.MinInt64-right) {
		return 0, fmt.Errorf("reprice report total overflow")
	}
	return left + right, nil
}

// Changes returns every group ordered by absolute cost delta, then event count.
func (d *RepriceDiff) Changes() []RepriceChange {
	changes := make([]RepriceChange, 0, len(d.groups))
	for _, change := range d.groups {
		changes = append(changes, *change)
	}
	slices.SortFunc(changes, func(left, right RepriceChange) int {
		if order := cmp.Compare(changeMagnitude(right), changeMagnitude(left)); order != 0 {
			return order
		}
		if order := cmp.Compare(right.Events, left.Events); order != 0 {
			return order
		}
		return cmp.Compare(left.Provider+"\x00"+left.Model+"\x00"+left.BeforeModel+"\x00"+left.BeforeRuleID+"\x00"+left.AfterRuleID,
			right.Provider+"\x00"+right.Model+"\x00"+right.BeforeModel+"\x00"+right.BeforeRuleID+"\x00"+right.AfterRuleID)
	})
	return changes
}

func equalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func equalNanoUSD(left, right *model.NanoUSD) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

// changeMagnitude is the absolute cost change, saturating where the
// difference itself would leave the int64 range.
func changeMagnitude(change RepriceChange) model.NanoUSD {
	delta, err := addInt64(int64(change.AfterCost), -int64(change.BeforeCost))
	if err != nil || change.BeforeCost == math.MinInt64 {
		return math.MaxInt64
	}
	return absNanoUSD(model.NanoUSD(delta))
}

// absNanoUSD orders change groups; the minimum int64 saturates instead of wrapping.
func absNanoUSD(value model.NanoUSD) model.NanoUSD {
	if value == math.MinInt64 {
		return math.MaxInt64
	}
	if value < 0 {
		return -value
	}
	return value
}

// RollupModelChange reports retained rollup rows whose model a model alias
// merges into Target. Attempts counts the upstream attempts those rows hold.
type RollupModelChange struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Target   string `json:"target"`
	Buckets  int64  `json:"buckets"`
	Attempts int64  `json:"attempts"`
}

// RollupModelMergeResult describes a retained-history model merge. Merged is
// false for dry runs and when nothing matched.
type RollupModelMergeResult struct {
	Changes []RollupModelChange
	Buckets int64
	Merged  bool
}

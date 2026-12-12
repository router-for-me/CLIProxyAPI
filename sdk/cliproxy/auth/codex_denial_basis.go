package auth

import (
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func sameCodexDenialBasis(a, b *RoutingQuotaSnapshot) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !a.ObservedAt.Equal(b.ObservedAt) || len(a.Windows) != len(b.Windows) {
		return false
	}
	for i, w := range a.Windows {
		v := b.Windows[i]
		if !slices.EqualFunc(w.evidenceHistory, v.evidenceHistory, util.QuotaWindowEvidence.Equal) || !w.resetObservedAt.Equal(v.resetObservedAt) || !w.windowStartedAt.Equal(v.windowStartedAt) {
			return false
		}
		if w.nativeWindow != v.nativeWindow || w.healthyStatus != v.healthyStatus || w.Name != v.Name || w.PeriodSeconds != v.PeriodSeconds || !w.ResetAt.Equal(v.ResetAt) || !w.observedAt.Equal(v.observedAt) ||
			(w.RemainingFraction == nil) != (v.RemainingFraction == nil) {
			return false
		}
		if w.RemainingFraction != nil && *w.RemainingFraction != *v.RemainingFraction {
			return false
		}
	}
	return true
}

// Capture denial recovery windows independently of later usage on that component.
// Late pre-denial observations can complete the basis in either merge order.
func (q *QuotaState) retainCodexDenialBasis(prefix string, resetAt time.Time, sources ...QuotaState) bool {
	current := codexRoutingSnapshot(&Auth{Provider: "codex", Quota: *q}, prefix)
	previous := q.codexDenialBasis
	if current == nil || !current.Denied || !resetAt.IsZero() && !current.deniedAt.After(resetAt) {
		q.codexDenialBasis = nil
		return previous != nil
	}
	at := current.deniedAt
	var observations []RoutingQuotaWindow
	collect := func(windows []RoutingQuotaWindow, fallback time.Time) {
		for _, w := range windows {
			w.observedAt = routingWindowUsageAt(w, fallback)
			observations = append(observations, w)
		}
	}
	for _, source := range append(sources, *q) {
		if basis := source.codexDenialBasis; basis != nil && basis.ObservedAt.Equal(at) {
			collect(basis.Windows, basis.ObservedAt)
		}
		if observation := codexRoutingSnapshot(&Auth{Provider: "codex", Quota: source}, prefix); observation != nil {
			collect(observation.Windows, observation.ObservedAt)
		}
	}
	basis := &RoutingQuotaSnapshot{ObservedAt: at}
	for _, name := range []string{"Primary", "Secondary"} {
		var histories [][]util.QuotaWindowEvidence
		latest := at
		var known, unknown *RoutingQuotaWindow
		retain := func(w RoutingQuotaWindow) {
			observed := w.observedAt
			if observed.IsZero() || observed.After(at) || !resetAt.IsZero() && !observed.After(resetAt) || at.Sub(observed) >= routingQuotaMaxAge {
				return
			}
			w.nativeWindow = true
			target := &unknown
			if w.RemainingFraction != nil || w.healthyStatus {
				target = &known
			}
			if *target == nil || observed.After((*target).observedAt) || observed.Equal((*target).observedAt) && (*target).PeriodSeconds == 0 && w.PeriodSeconds > 0 {
				*target = &w
			}
		}
		for _, w := range observations {
			if w.Name != name {
				continue
			}
			retain(w)
			history := routingHistoryAfter(routingWindowHistory(w), resetAt)
			if received := routingWindowMetadataAt(w); received.After(latest) {
				latest = received
			}
			histories = append(histories, history)
		}
		history := util.MergeQuotaWindowHistory(latest, 2*routingQuotaMaxAge, histories...)
		var applicable []util.QuotaWindowEvidence
		for _, event := range history {
			candidate := RoutingQuotaWindow{Name: name, PeriodSeconds: event.PeriodSeconds, observedAt: event.ObservedAt, healthyStatus: event.HealthyStatus}
			if event.HasUsage {
				remaining := event.RemainingFraction
				candidate.RemainingFraction = &remaining
			}
			retain(candidate)
			if !(event.HasUsage || event.HealthyStatus) || !event.ObservedAt.After(at) {
				applicable = append(applicable, event)
			}
		}
		// The newest receipt of each kind dominates earlier ones: a reset that has
		// already elapsed for it has also elapsed for every earlier receipt. Replay
		// only these two candidates, never the entire history for every counter.
		var winner *RoutingQuotaWindow
		for _, candidate := range []*RoutingQuotaWindow{known, unknown} {
			if candidate == nil {
				continue
			}
			w := replayRoutingDenialWindow(*candidate, replayRoutingWindowHistory(applicable, candidate.observedAt))
			if w.ResetAt.IsZero() || w.ResetAt.After(at) {
				winner = &w
				break
			}
		}
		if winner != nil {
			basis.Windows = append(basis.Windows, *winner)
		}
	}
	q.codexDenialBasis = basis
	return !sameCodexDenialBasis(previous, basis)
}

func codexDenialBasisAfterVerify(basis *RoutingQuotaSnapshot, at time.Time) *RoutingQuotaSnapshot {
	if basis == nil {
		return nil
	}
	if !basis.ObservedAt.After(at) {
		return nil
	}
	out := basis.Clone()
	for i, w := range out.Windows {
		history := routingHistoryAfter(routingWindowHistory(w), at)
		if !w.observedAt.After(at) {
			w.RemainingFraction, w.healthyStatus = nil, false
		}
		out.Windows[i] = replayRoutingDenialWindow(w, replayRoutingWindowHistory(history, w.observedAt))
	}
	return out
}

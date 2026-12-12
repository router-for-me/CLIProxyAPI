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
		if w.healthyStatus != v.healthyStatus || w.Name != v.Name || w.PeriodSeconds != v.PeriodSeconds || !w.ResetAt.Equal(v.ResetAt) || !w.observedAt.Equal(v.observedAt) ||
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
		var candidates []RoutingQuotaWindow
		latest := at
		for _, w := range observations {
			if w.Name != name {
				continue
			}
			candidates = append(candidates, w)
			history := routingHistoryAfter(routingWindowHistory(w), resetAt)
			for _, event := range history {
				if event.ObservedAt.After(latest) {
					latest = event.ObservedAt
				}
				candidate := RoutingQuotaWindow{Name: name, PeriodSeconds: event.PeriodSeconds, observedAt: event.ObservedAt, healthyStatus: event.HealthyStatus}
				if event.HasUsage {
					remaining := event.RemainingFraction
					candidate.RemainingFraction = &remaining
				}
				candidates = append(candidates, candidate)
			}
			histories = append(histories, history)
		}
		history := util.MergeQuotaWindowHistory(latest, 2*routingQuotaMaxAge, histories...)
		var applicable []util.QuotaWindowEvidence
		for _, frame := range history {
			if !(frame.HasUsage || frame.HealthyStatus) || !frame.ObservedAt.After(at) {
				applicable = append(applicable, frame)
			}
		}
		var winner *RoutingQuotaWindow
		for _, w := range candidates {
			observed := w.observedAt
			if observed.IsZero() || observed.After(at) || !resetAt.IsZero() && !observed.After(resetAt) || at.Sub(observed) >= routingQuotaMaxAge {
				continue
			}
			w = replayCodexDenialWindow(w, replayRoutingWindowHistory(applicable, observed))
			if !w.ResetAt.IsZero() && !w.ResetAt.After(at) {
				continue
			}
			known := w.RemainingFraction != nil || w.healthyStatus
			if winner == nil || known && winner.RemainingFraction == nil && !winner.healthyStatus || known == (winner.RemainingFraction != nil || winner.healthyStatus) && observed.After(winner.observedAt) {
				winner = &w
			}
		}
		if winner != nil {
			basis.Windows = append(basis.Windows, *winner)
		}
	}
	q.codexDenialBasis = basis
	return !sameCodexDenialBasis(previous, basis)
}

// Later periods cannot extend a refusal. Retain the original usage and its first
// recovery deadline, while keeping history available for late corrections.
func replayCodexDenialWindow(w RoutingQuotaWindow, replayed routingWindowChoice) RoutingQuotaWindow {
	w.ResetAt, w.resetObservedAt, w.evidenceHistory = replayed.resetAt, replayed.resetObservedAt, replayed.evidenceHistory
	if !replayed.windowStartedAt.IsZero() {
		w.ResetAt = replayed.windowStartedAt
	}
	w.windowStartedAt = time.Time{}
	return w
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
		out.Windows[i] = replayCodexDenialWindow(w, replayRoutingWindowHistory(history, w.observedAt))
	}
	return out
}

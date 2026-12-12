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
		if !slices.EqualFunc(w.resetHistory, v.resetHistory, util.QuotaResetObservation.Equal) || !w.resetObservedAt.Equal(v.resetObservedAt) || !w.resetProofAt.Equal(v.resetProofAt) || !w.windowStartedAt.Equal(v.windowStartedAt) || !w.boundaryObservedAt.Equal(v.boundaryObservedAt) {
			return false
		}
		if w.Name != v.Name || w.PeriodSeconds != v.PeriodSeconds || !w.ResetAt.Equal(v.ResetAt) || !w.observedAt.Equal(v.observedAt) ||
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
	candidates := make(map[string]RoutingQuotaWindow)
	collect := func(windows []RoutingQuotaWindow, fallback time.Time) {
		for _, w := range windows {
			observed := routingWindowUsageAt(w, fallback)
			if observed.IsZero() || observed.After(at) || !resetAt.IsZero() && !observed.After(resetAt) || at.Sub(observed) >= routingQuotaMaxAge ||
				!w.ResetAt.IsZero() && !w.ResetAt.After(at) {
				continue
			}
			w.observedAt = observed
			existing, ok := candidates[w.Name]
			if !ok || observed.After(existing.observedAt) {
				candidates[w.Name] = w
				continue
			}
			// Only supplement the original observation. Later usage is not evidence
			// about the windows that caused this denial.
			if observed.Equal(existing.observedAt) {
				if !w.ResetAt.IsZero() && (existing.ResetAt.IsZero() || routingWindowResetReceipt(w).After(routingWindowResetReceipt(existing))) &&
					routingEvidenceWithinWindow(existing.observedAt, existing.ResetAt, routingWindowResetProof(w)) {
					existing.ResetAt = w.ResetAt
					existing.resetObservedAt = w.resetObservedAt
					existing.resetProofAt = w.resetProofAt
					existing.resetHistory = w.resetHistory
				}
				if existing.PeriodSeconds == 0 {
					existing.PeriodSeconds = w.PeriodSeconds
				}
				candidates[w.Name] = existing
			}
		}
	}
	for _, source := range append(sources, *q) {
		if basis := source.codexDenialBasis; basis != nil && basis.ObservedAt.Equal(at) {
			collect(basis.Windows, basis.ObservedAt)
		}
		observation := codexRoutingSnapshot(&Auth{Provider: "codex", Quota: source}, prefix)
		if observation != nil {
			collect(observation.Windows, observation.ObservedAt)
		}
	}
	basis := &RoutingQuotaSnapshot{ObservedAt: at}
	for _, name := range []string{"Primary", "Secondary"} {
		if w, ok := candidates[name]; ok {
			basis.Windows = append(basis.Windows, w)
		}
	}
	q.codexDenialBasis = basis
	return !sameCodexDenialBasis(previous, basis)
}

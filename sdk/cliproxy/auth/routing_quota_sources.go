package auth

import "time"

func routingWindowUsageAt(w RoutingQuotaWindow, fallback time.Time) time.Time {
	if w.observedAt.IsZero() {
		return fallback
	}
	return w.observedAt
}

func routingWindowEvidenceAt(w RoutingQuotaWindow, fallback time.Time) time.Time {
	at := routingWindowUsageAt(w, fallback)
	if w.deniedAt.After(at) {
		at = w.deniedAt
	}
	return at
}

// Reconcile only unambiguous corresponding windows. Independent periods and
// multiple buckets of the same period retain their own exhaustion evidence.
func reconcileRoutingSources(a, b *RoutingQuotaSnapshot, models ...string) *RoutingQuotaSnapshot {
	a, b = materializeRoutingDenials(a, models...), materializeRoutingDenials(b, models...)
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := &RoutingQuotaSnapshot{ObservedAt: a.ObservedAt}
	if b.ObservedAt.After(out.ObservedAt) {
		out.ObservedAt = b.ObservedAt
	}
	aWindows, bWindows := sourceRoutingWindows(a, models...), sourceRoutingWindows(b, models...)
	countsA, countsB := map[int64]int{}, map[int64]int{}
	for _, w := range aWindows {
		countsA[w.PeriodSeconds]++
	}
	for _, w := range bWindows {
		countsB[w.PeriodSeconds]++
	}
	out.Windows = append(out.Windows, aWindows...)
	for _, w := range bWindows {
		match := -1
		if w.PeriodSeconds > 0 && countsA[w.PeriodSeconds] == 1 && countsB[w.PeriodSeconds] == 1 {
			for i, previous := range out.Windows {
				if previous.PeriodSeconds == w.PeriodSeconds {
					match = i
					break
				}
			}
		}
		if match < 0 {
			out.Windows = append(out.Windows, w)
			continue
		}
		winner, loser := mergeRoutingWindowEvidence(w, out.Windows[match])
		if winner.deniedAt.IsZero() && !loser.deniedAt.IsZero() && winner.RemainingFraction == nil && !winner.healthyStatus {
			// Metadata refines the refused window; it does not prove recovery or
			// advance that window's usage/denial lifetime.
			replayed := replayRoutingWindowHistory(winner.evidenceHistory, loser.observedAt)
			if replayed.windowStartedAt.IsZero() {
				winner = replayRoutingDenialWindow(winner, replayed)
				winner.observedAt, winner.deniedAt = loser.observedAt, loser.deniedAt
			}
			// A crossed boundary retires the refusal while the new calendar remains
			// available for ranking the current period.
			loser.deniedAt = time.Time{}
		}
		if !winner.deniedAt.IsZero() && winner.windowStartedAt.After(winner.deniedAt) {
			winner.deniedAt = time.Time{}
		}
		winnerAt := winner.observedAt
		out.Windows[match] = winner
		if !loser.deniedAt.IsZero() && !loser.deniedAt.Before(winnerAt) {
			// Denial receipt does not make old usage newer. Preserve a newer
			// denial independently, with its original observation/reset TTL.
			loser.RemainingFraction = nil
			out.Windows = append(out.Windows, loser)
		}
	}
	return out
}

// Convert blanket refusals to independent blockers before any source is merged
// or pruned. Each blocker keeps the original usage/reset and denial receipts.
func materializeRoutingDenials(s *RoutingQuotaSnapshot, models ...string) *RoutingQuotaSnapshot {
	if s == nil || !s.Denied {
		return s
	}
	out := *s
	out.Windows = nil
	out.Denied, out.denialBasis = false, nil
	at := s.deniedAt
	if at.IsZero() {
		at = s.ObservedAt
	}
	for _, w := range s.Windows {
		if w.ResetAt.IsZero() || w.ResetAt.After(at) {
			out.Windows = append(out.Windows, w)
		}
	}
	basis := *s
	basis.Windows = routingDenialBasisWindows(s, models...)
	if s.denialBasis != nil && s.denialBasis.ObservedAt.Equal(at) {
		basis.Windows = s.denialBasis.Windows
	}
	blockers := routingBlockingWindows(&basis, models...)
	if len(blockers) == 0 {
		out.Windows = append(out.Windows, RoutingQuotaWindow{Name: "denial", observedAt: at, deniedAt: at})
	}
	if s.denialBasis == nil {
		for i, w := range out.Windows {
			for _, blocked := range blockers {
				if w.Name == blocked.Name && w.PeriodSeconds == blocked.PeriodSeconds && w.ResetAt.Equal(blocked.ResetAt) && w.RemainingFraction == blocked.RemainingFraction {
					out.Windows[i].deniedAt = at
					break
				}
			}
		}
		return &out
	}
	for _, w := range blockers {
		out.Windows = append(out.Windows, RoutingQuotaWindow{Name: "denial", ResetAt: w.ResetAt, observedAt: routingWindowUsageAt(w, s.ObservedAt), deniedAt: at, Models: w.Models})
	}
	return &out
}

func sourceRoutingWindows(s *RoutingQuotaSnapshot, models ...string) []RoutingQuotaWindow {
	windows := append([]RoutingQuotaWindow(nil), applicableRoutingWindows(s, models...)...)
	for i := range windows {
		windows[i].observedAt = routingWindowUsageAt(windows[i], s.ObservedAt)
	}
	return windows
}

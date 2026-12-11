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
		previous := out.Windows[match]
		if w.RemainingFraction == nil && !w.healthyStatus && (previous.RemainingFraction != nil || previous.healthyStatus) {
			// A partial denial has its own freshness deadline. Retain the known
			// usage and its original reset/receipt rather than replacing it or
			// refreshing its age with the partial observation.
			if !w.deniedAt.IsZero() && !w.deniedAt.Before(routingWindowUsageAt(previous, a.ObservedAt)) {
				out.Windows = append(out.Windows, w)
			}
			continue
		}
		if (w.RemainingFraction != nil || w.healthyStatus) && previous.RemainingFraction == nil && !previous.healthyStatus {
			// The same completeness rule applies regardless of source order.
			out.Windows[match] = w
			if !previous.deniedAt.IsZero() && !previous.deniedAt.Before(routingWindowUsageAt(w, b.ObservedAt)) {
				out.Windows = append(out.Windows, previous)
			}
			continue
		}
		winner, loser := previous, w
		winnerAt := routingWindowUsageAt(previous, a.ObservedAt)
		if !routingWindowUsageAt(w, b.ObservedAt).Before(winnerAt) {
			winner, loser = w, previous
			winnerAt = routingWindowUsageAt(w, b.ObservedAt)
		}
		out.Windows[match] = winner
		if !loser.deniedAt.IsZero() && !loser.deniedAt.Before(winnerAt) {
			// Denial receipt does not make old usage newer. Preserve a newer
			// denial independently, with its original observation/reset TTL.
			loser.RemainingFraction = nil
			out.Windows = append(out.Windows, loser)
		}
	}
	for _, source := range []*RoutingQuotaSnapshot{a, b} {
		if source.Denied && len(routingBlockingWindows(source, models...)) == 0 {
			at := source.deniedAt
			if at.IsZero() {
				at = source.ObservedAt
			}
			// A refusal without an identified window is independent of the other
			// source's windows and expires on its own observation deadline.
			out.Windows = append(out.Windows, RoutingQuotaWindow{Name: "denial", observedAt: at, deniedAt: at})
		}
	}
	return out
}

func sourceRoutingWindows(s *RoutingQuotaSnapshot, models ...string) []RoutingQuotaWindow {
	windows := append([]RoutingQuotaWindow(nil), applicableRoutingWindows(s, models...)...)
	blockers := routingBlockingWindows(s, models...)
	for i := range windows {
		if windows[i].observedAt.IsZero() {
			windows[i].observedAt = s.ObservedAt
		}
		if !s.Denied {
			continue
		}
		for _, blocked := range blockers {
			if blocked.Name == windows[i].Name && blocked.PeriodSeconds == windows[i].PeriodSeconds && blocked.ResetAt.Equal(windows[i].ResetAt) && blocked.RemainingFraction == windows[i].RemainingFraction {
				windows[i].deniedAt = s.deniedAt
				if windows[i].deniedAt.IsZero() {
					windows[i].deniedAt = s.ObservedAt
				}
				break
			}
		}
	}
	return windows
}

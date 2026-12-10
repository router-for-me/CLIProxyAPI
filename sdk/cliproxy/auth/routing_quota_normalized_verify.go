package auth

import "time"

func normalizedWindowVerifiedAt(s *RoutingQuotaSnapshot, w RoutingQuotaWindow) time.Time {
	var latest time.Time
	for model, at := range s.verifiedModels {
		applies := len(w.Models) == 0
		for _, allowed := range w.Models {
			applies = applies || sameCanonicalModelKey(allowed, model)
		}
		if applies && at.After(latest) {
			latest = at
		}
	}
	return latest
}

// Verification masks only evidence for the proved model/pool. The stored frame
// receipt remains the vendor receipt, so another scope's newer probe is accepted.
func verifiedNormalizedRoutingSnapshot(s *RoutingQuotaSnapshot, now time.Time, models ...string) *RoutingQuotaSnapshot {
	fresh := freshRoutingSnapshotWindows(s, now, models...)
	if fresh == nil || len(s.verifiedModels) == 0 {
		return fresh
	}
	out := *fresh
	out.Windows = nil
	blockers := routingBlockingWindows(fresh, models...)
	if out.Denied && len(blockers) > 0 {
		out.Denied = false
	}
	for _, w := range sourceRoutingWindows(fresh, models...) {
		if !routingWindowEvidenceAt(w, fresh.ObservedAt).After(normalizedWindowVerifiedAt(s, w)) {
			continue
		}
		out.Windows = append(out.Windows, w)
	}
	if out.Denied && len(models) > 0 {
		at := out.deniedAt
		if at.IsZero() {
			at = out.ObservedAt
		}
		if !at.After(s.verifiedModels[canonicalModelLookupKey(models[0])]) {
			out.Denied = false
		}
	}
	return &out
}

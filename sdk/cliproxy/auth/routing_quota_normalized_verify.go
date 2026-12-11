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
	return routingSnapshotWindows(normalizedRoutingSnapshotAfterVerify(s, models...), now, routingQuotaMaxAge, models...)
}

func normalizedRoutingSnapshotAfterVerify(s *RoutingQuotaSnapshot, models ...string) *RoutingQuotaSnapshot {
	if s == nil || len(s.verifiedModels) == 0 {
		return s
	}
	prepared := materializeRoutingDenials(s, models...)
	out := *prepared
	out.Windows = nil
	windowless := s.Denied && len(routingDenialBasisWindows(s, models...)) == 0
	for _, w := range sourceRoutingWindows(prepared, models...) {
		verified := normalizedWindowVerifiedAt(s, w)
		if windowless && w.Name == "denial" {
			verified = time.Time{}
			if len(models) > 0 {
				verified = s.verifiedModels[canonicalModelLookupKey(models[0])]
			}
		}
		if routingWindowEvidenceAt(w, s.ObservedAt).After(verified) {
			out.Windows = append(out.Windows, w)
		}
	}
	return &out
}

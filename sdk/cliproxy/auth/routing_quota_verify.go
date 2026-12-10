package auth

import (
	"context"
	"time"
)

type routingQuotaVerifyStartKey struct{}

func withRoutingQuotaVerifyStart(ctx context.Context) context.Context {
	return context.WithValue(ctx, routingQuotaVerifyStartKey{}, time.Now())
}

func routingQuotaVerifyStartedAt(ctx context.Context, fallback time.Time) time.Time {
	if at, ok := ctx.Value(routingQuotaVerifyStartKey{}).(time.Time); ok && !at.IsZero() {
		return at
	}
	return fallback
}

// A result dispatched before newer exhausted evidence cannot confirm recovery
// from that evidence, just as it cannot release a newer recorded cooldown.
func newerRoutingQuotaBlocksVerify(auth *Auth, model string, started, now time.Time) bool {
	snapshot := routingSnapshotForAuth(auth, now, model)
	if !routingSnapshotExhausted(snapshot, now, model) {
		return false
	}
	if snapshot.Denied {
		at := snapshot.deniedAt
		if at.IsZero() {
			at = snapshot.ObservedAt
		}
		if at.After(started) {
			return true
		}
	}
	for _, w := range routingBlockingWindows(snapshot, model) {
		at := routingWindowEvidenceAt(w, snapshot.ObservedAt)
		if at.After(started) {
			return true
		}
	}
	return false
}

// Inference success proves availability, not remaining credits. Retire the old
// applicable windows rather than inventing a positive balance. Other pools keep
// their original timestamps, and a fresh probe may establish exhaustion again.
func supersedeVerifiedRoutingQuota(auth *Auth, model string, started, now time.Time) bool {
	if !routingSnapshotExhausted(routingSnapshotForAuth(auth, now, model), now, model) || newerRoutingQuotaBlocksVerify(auth, model, started, now) {
		return false
	}
	nativeChanged := markNativeQuotaVerified(auth, model, started)
	original := auth.Quota.Routing
	if !routingSnapshotExhausted(freshRoutingSnapshotWindows(original, now, model), now, model) {
		if nativeChanged && (original == nil || started.After(original.ObservedAt)) {
			// Native verification also invalidates older in-flight normalized probes.
			// Preserve independent normalized windows and their original ages.
			next := original.Clone()
			if next == nil {
				next = &RoutingQuotaSnapshot{}
			} else {
				for i := range next.Windows {
					if next.Windows[i].observedAt.IsZero() {
						next.Windows[i].observedAt = original.ObservedAt
					}
				}
				if next.Denied && next.deniedAt.IsZero() {
					next.deniedAt = original.ObservedAt
				}
			}
			next.ObservedAt = started
			auth.Quota.Routing = next
		}
		return nativeChanged
	}
	next := original.Clone()
	next.Windows = nil
	changed := false
	for _, w := range original.Windows {
		if w.observedAt.IsZero() {
			w.observedAt = original.ObservedAt
		}
		applies := len(w.Models) == 0
		for _, allowed := range w.Models {
			applies = applies || sameCanonicalModelKey(allowed, model)
		}
		if applies && !w.observedAt.After(started) {
			changed = true
			continue
		}
		next.Windows = append(next.Windows, w)
	}
	if next.Denied {
		at := next.deniedAt
		if at.IsZero() {
			at = original.ObservedAt
		}
		if !at.After(started) {
			next.Denied = false
			changed = true
		}
	}
	if !changed {
		return nativeChanged
	}
	// This watermark rejects probes begun before verification without suppressing
	// observations begun after dispatch while the verification was in flight.
	if started.After(next.ObservedAt) {
		next.ObservedAt = started
	}
	auth.Quota.Routing = next
	return true
}

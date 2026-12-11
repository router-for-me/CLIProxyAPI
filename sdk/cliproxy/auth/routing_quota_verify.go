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
		if !w.ResetAt.IsZero() && !w.ResetAt.After(now) {
			continue
		}
		at := routingWindowEvidenceAt(w, snapshot.ObservedAt)
		if at.After(started) {
			return true
		}
	}
	return false
}

// Inference success proves availability, not remaining credits. Retire only old
// evidence for the verified model/pool, preserving vendor receipt times and the
// independent windows carried by a pre-verification in-flight probe.
func supersedeVerifiedRoutingQuota(auth *Auth, model string, started, now time.Time) bool {
	if !routingSnapshotExhausted(routingSnapshotForAuth(auth, now, model), now, model) || newerRoutingQuotaBlocksVerify(auth, model, started, now) {
		return false
	}
	changed := markNativeQuotaVerified(auth, model, started)
	next := auth.Quota.Routing.Clone()
	if next == nil {
		next = &RoutingQuotaSnapshot{}
	}
	key := canonicalModelLookupKey(model)
	if started.After(next.verifiedModels[key]) {
		if next.verifiedModels == nil {
			next.verifiedModels = make(map[string]time.Time)
		}
		next.verifiedModels[key] = started
		changed = true
	}
	trimQuotaVerificationWatermarks(next.verifiedModels)
	auth.Quota.Routing = next
	return changed
}

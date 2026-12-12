package auth

import (
	"context"
	"time"
)

type routingQuotaSelectionViewsKey struct{}
type routingQuotaSelectionViewKey struct {
	auth  *Auth
	model string
}

// A fresh scope belongs to one pick over immutable scheduler observations.
// Reusing the caller's context across picks must not retain old quota views.
func withRoutingQuotaSelectionViews(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, routingQuotaSelectionViewsKey{}, make(map[routingQuotaSelectionViewKey]*RoutingQuotaSnapshot))
}

func routingSnapshotForSelection(ctx context.Context, auth *Auth, now time.Time, model string) *RoutingQuotaSnapshot {
	if ctx != nil {
		if views, ok := ctx.Value(routingQuotaSelectionViewsKey{}).(map[routingQuotaSelectionViewKey]*RoutingQuotaSnapshot); ok {
			key := routingQuotaSelectionViewKey{auth, model}
			if snapshot, exists := views[key]; exists {
				// Age and reset eligibility can change while a pick is in progress.
				return routingSnapshotWindows(snapshot, now, routingQuotaMaxAge, model)
			}
			snapshot := routingSnapshotForAuth(auth, now, model)
			views[key] = snapshot
			return snapshot
		}
	}
	return routingSnapshotForAuth(auth, now, model)
}

func routingResetForSelection(ctx context.Context, auth *Auth, now time.Time, model string) routingResetChoice {
	return routingResetForSnapshot(routingSnapshotForSelection(ctx, auth, now, model), now, model)
}

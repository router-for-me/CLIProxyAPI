package auth

import "context"

type routingQuotaDispatchKey struct{}
type routingQuotaDispatch struct{ authID, model string }

// Capture the selected upstream before execution. An alias-only reload can keep
// the credential version unchanged while moving its public route to another pool.
// This context value is internal accounting metadata; it never enters a payload.
func withDispatchedRoutingQuotaModel(ctx context.Context, auth *Auth, model string) context.Context {
	if auth == nil || model == "" {
		return ctx
	}
	return context.WithValue(ctx, routingQuotaDispatchKey{}, routingQuotaDispatch{authID: auth.ID, model: model})
}

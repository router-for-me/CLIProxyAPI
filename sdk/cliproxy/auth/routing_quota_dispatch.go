package auth

import "context"

type routingQuotaDispatchKey struct{}
type routingQuotaDispatch struct {
	authID, model     string
	credentialVersion uint64
}

// Capture the selected upstream before execution. An alias-only reload can keep
// the credential version unchanged while moving its public route to another pool.
// This context value is internal accounting metadata; it never enters a payload.
func withDispatchedRoutingQuotaModel(ctx context.Context, auth *Auth, model string) context.Context {
	if auth == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, routingQuotaDispatchKey{}, routingQuotaDispatch{authID: auth.ID, model: model, credentialVersion: auth.CredentialVersion})
}

func routingQuotaFromOldOwner(ctx context.Context, result Result, auth *Auth) bool {
	version := result.CredentialVersion
	if dispatched, ok := ctx.Value(routingQuotaDispatchKey{}).(routingQuotaDispatch); ok && dispatched.authID == auth.ID {
		version = dispatched.credentialVersion
	}
	return version > 0 && version < auth.quotaOwnerVersion
}

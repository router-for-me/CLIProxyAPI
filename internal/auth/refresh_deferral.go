package auth

import (
	"context"
	"errors"
)

// ErrRefreshDeferred indicates token renewal should be deferred and retried later.
var ErrRefreshDeferred = errors.New("refresh deferred")

type skipRefreshReadinessContextKey struct{}

// WithSkipRefreshReadiness marks ctx to bypass platform standby readiness deferral
// checks for explicit user-initiated forced refreshes.
func WithSkipRefreshReadiness(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, skipRefreshReadinessContextKey{}, true)
}

// ShouldSkipRefreshReadiness reports whether ctx bypasses platform standby readiness deferral checks.
func ShouldSkipRefreshReadiness(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	skip, ok := ctx.Value(skipRefreshReadinessContextKey{}).(bool)
	return ok && skip
}

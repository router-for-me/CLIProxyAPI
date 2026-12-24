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

type requestRefreshReadinessContextKey struct{}

// WithRequestRefreshReadiness marks ctx as an inbound client request that needs
// credential renewal. Platform standby gates may treat that request as evidence
// the host is awake even when no successful upstream round trip is possible.
func WithRequestRefreshReadiness(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestRefreshReadinessContextKey{}, true)
}

// HasRequestRefreshReadiness reports whether ctx carries an inbound request refresh marker.
func HasRequestRefreshReadiness(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	request, ok := ctx.Value(requestRefreshReadinessContextKey{}).(bool)
	return ok && request
}

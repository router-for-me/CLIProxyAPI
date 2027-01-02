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

type inboundRequestRefreshContextKey struct{}

// WithInboundRequestRefresh marks ctx as a renewal that a client request is
// waiting on. The Windows standby gate accepts it as evidence the host is awake.
func WithInboundRequestRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, inboundRequestRefreshContextKey{}, true)
}

// IsInboundRequestRefresh reports whether a client request is waiting on this renewal.
func IsInboundRequestRefresh(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	inbound, ok := ctx.Value(inboundRequestRefreshContextKey{}).(bool)
	return ok && inbound
}

package auth

import (
	"context"
	"net/http"
	"strings"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

type homeAntigravityContinuationKey struct{}

type homeAntigravityContinuation struct {
	owner string
	err   error
}

// withAntigravityContinuationAuth pins recognized continuations before normal
// selection. When Home has not yet resolved the provider, a binding miss or
// lookup failure blocks only a dispatch that actually resolves to Antigravity.
func (m *Manager) withAntigravityContinuationAuth(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (context.Context, cliproxyexecutor.Options, error) {
	homeMode := m.HomeEnabled()
	knownAntigravity := hasAntigravityProvider(providers) || (homeMode && opts.SourceFormat == sdktranslator.FormatAntigravity)
	if !homeMode && !knownAntigravity {
		return ctx, opts, nil
	}
	token := cliproxysession.ExtractAntigravityContinuationTokenFromRequest(req.Payload)
	if token == "" {
		token = cliproxysession.ExtractAntigravityContinuationTokenFromRequest(opts.OriginalRequest)
	}
	if token == "" {
		return ctx, opts, nil
	}
	callerScope := cliproxysession.AntigravityContinuationCallerScope(coreusage.APIKeyFromContext(ctx), opts.Metadata, req.Metadata)
	owner, found, errOwner := cliproxysession.AntigravityContinuationAuth(ctx, callerScope, token)
	if errOwner != nil && ctx != nil && ctx.Err() != nil {
		return ctx, opts, ctx.Err()
	}
	if !found || !isRealHomeBoundAuthID(owner) || errOwner != nil {
		err := &Error{
			Code:       "continuation_auth_not_found",
			Message:    "no issuing credential binding was found for this Antigravity continuationToken; start a new request",
			HTTPStatus: http.StatusNotFound,
		}
		if errOwner != nil {
			err = &Error{
				Code:       "continuation_auth_unavailable",
				Message:    "Antigravity continuation credential binding is temporarily unavailable",
				Retryable:  true,
				HTTPStatus: http.StatusServiceUnavailable,
			}
		}
		if knownAntigravity {
			if errOwner != nil {
				log.WithError(errOwner).Warn("Antigravity continuation credential binding lookup failed")
			}
			return ctx, opts, err
		}
		ctx = context.WithValue(ctx, homeAntigravityContinuationKey{}, homeAntigravityContinuation{err: err})
		return ctx, opts, nil
	}
	if pinned := pinnedAuthIDFromMetadata(opts.Metadata); pinned != "" && pinned != owner {
		return ctx, opts, &Error{
			Code:       "continuation_auth_conflict",
			Message:    "the pinned credential does not own this Antigravity continuationToken",
			HTTPStatus: http.StatusConflict,
		}
	}
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any)
	}
	opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = owner
	if homeMode {
		ctx = context.WithValue(ctx, homeAntigravityContinuationKey{}, homeAntigravityContinuation{owner: owner})
	}
	return ctx, opts, nil
}

func checkHomeAntigravityContinuation(ctx context.Context, provider, authID string) error {
	state, ok := ctx.Value(homeAntigravityContinuationKey{}).(homeAntigravityContinuation)
	if !ok {
		return nil
	}
	isAntigravity := canonicalSchedulingProvider(provider) == "antigravity"
	if state.err != nil {
		if isAntigravity {
			return wrapRequestStopError(state.err)
		}
		return nil
	}
	if !isAntigravity || strings.TrimSpace(authID) != state.owner {
		return wrapRequestStopError(&Error{
			Code:       "continuation_auth_conflict",
			Message:    "Home did not return the issuing Antigravity credential for this continuationToken",
			HTTPStatus: http.StatusConflict,
		})
	}
	return nil
}

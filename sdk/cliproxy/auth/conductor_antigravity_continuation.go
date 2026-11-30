package auth

import (
	"context"
	"net/http"
	"strings"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

func mayRouteAntigravityContinuation(providers []string) bool {
	for _, p := range providers {
		trimmed := strings.TrimSpace(p)
		if strings.EqualFold(trimmed, "home") || canonicalSchedulingProvider(trimmed) == "antigravity" {
			return true
		}
	}
	return false
}

// withAntigravityContinuationAuth pins incoming Antigravity or Home continuation
// requests carrying a continuationToken to the issuing credential before ordinary
// selection, even when session affinity is disabled.
func withAntigravityContinuationAuth(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Options, bool, error) {
	if !mayRouteAntigravityContinuation(providers) {
		return opts, false, nil
	}
	token := cliproxysession.ExtractAntigravityContinuationTokenFromRequest(req.Payload)
	if token == "" {
		token = cliproxysession.ExtractAntigravityContinuationTokenFromRequest(opts.OriginalRequest)
	}
	if token == "" {
		return opts, false, nil
	}
	callerScope := cliproxysession.AntigravityContinuationCallerScope(coreusage.APIKeyFromContext(ctx), opts.Metadata, req.Metadata)
	owner, found, errOwner := cliproxysession.AntigravityContinuationAuth(ctx, callerScope, token)
	if errOwner != nil {
		if ctx != nil && ctx.Err() != nil {
			return opts, false, ctx.Err()
		}
		log.WithError(errOwner).Warn("Antigravity continuation credential binding lookup failed")
		return opts, false, &Error{
			Code:       "continuation_auth_unavailable",
			Message:    "Antigravity continuation credential binding is temporarily unavailable",
			Retryable:  true,
			HTTPStatus: http.StatusServiceUnavailable,
		}
	}
	if !found {
		return opts, false, &Error{
			Code:       "continuation_auth_not_found",
			Message:    "no issuing credential binding was found for this Antigravity continuationToken; start a new request",
			HTTPStatus: http.StatusNotFound,
		}
	}
	if pinned := pinnedAuthIDFromMetadata(opts.Metadata); pinned != "" && pinned != owner {
		return opts, false, &Error{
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
	return opts, true, nil
}

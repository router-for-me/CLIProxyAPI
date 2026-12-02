package auth

import (
	"context"
	"net/http"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

// observeStreamQuota publishes watermarks when received, independently of stream completion.
// The response-end stamp follows requestCtx, not the attempt ctx that completes with its stream.
func (m *Manager) observeStreamQuota(ctx, requestCtx context.Context, auth *Auth, optsHeaders http.Header) context.Context {
	return m.observeAttemptHeaders(ctx, requestCtx, auth, optsHeaders)
}

// streamRequestCtx enables live subscription quota and the stream response-end stamp.
func (m *Manager) observeAttemptHeaders(ctx, streamRequestCtx context.Context, auth *Auth, optsHeaders http.Header) context.Context {
	if m.HomeEnabled() || auth == nil {
		return ctx
	}
	observesQuota := ProviderSupportsQuotaObservation(auth.Provider)
	if !observesQuota && !isConfiguredModelRoutingAuth(auth) {
		return ctx
	}
	stamp := Result{AuthID: auth.ID, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, AccessToken: authAccessTokenForRequest(ctx, auth, optsHeaders)}
	var responseEndOnce sync.Once
	return logging.WithResponseHeadersReceiptObserver(ctx, func(receipt logging.ResponseHeadersReceipt) {
		release := m.lockAuthMutation(auth.ID)
		m.mu.Lock()
		current := m.auths[auth.ID]
		changed := false
		recorded := false
		if current != nil && !isStaleExecutionResult(stamp, current) {
			recorded = observesQuota && streamRequestCtx != nil && !receipt.IsRawOnly()
			if current.CredentialVersion == stamp.CredentialVersion && sameRateLimitCredential(current, auth) {
				changed = current.observeRateLimitHeaders(receipt)
			}
			if recorded && current.Quota.ObserveResponseHeadersForProvider(auth.Provider, receipt.Headers, receipt.ReceivedAt) {
				changed = true
			}
		}
		m.mu.Unlock()
		release()
		if recorded {
			responseEndOnce.Do(func() {
				// AfterFunc registers no cancellation callback when Done is nil, so Background callers receive no response-end stamp.
				context.AfterFunc(streamRequestCtx, func() { m.markResponseEnded(auth.ID) })
			})
		}
		if changed {
			m.quotaListeners.notify()
		}
	})
}

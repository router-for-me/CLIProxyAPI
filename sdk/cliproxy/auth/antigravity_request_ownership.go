package auth

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/MoeForge/moego/ojson"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// antigravityOAuthLineage is runtime evidence, never deserialized from auth data.
type antigravityOAuthLineage struct{ origin, grant string }

func antigravityOAuthTokenBinding(auth *Auth) string {
	return OAuthGrantFingerprint(AntigravityAccessToken(auth), AntigravityRefreshGrant(auth), "", "")
}

// RecordAntigravityOAuthRefresh links the result of a verified OAuth refresh to its input.
func RecordAntigravityOAuthRefresh(before, after *Auth) {
	if before == nil || after == nil || before.ID != after.ID {
		return
	}
	oldGrant, newGrant := antigravityOAuthTokenBinding(before), antigravityOAuthTokenBinding(after)
	if oldGrant == "" || newGrant == "" || oldGrant == newGrant {
		return
	}
	origin := before.antigravityOAuthLineage.origin
	if origin == "" || before.antigravityOAuthLineage.grant != oldGrant {
		origin = oldGrant
	}
	after.antigravityOAuthLineage = antigravityOAuthLineage{origin: origin, grant: newGrant}
}

func antigravityOAuthOrigin(auth *Auth) string {
	grant := antigravityOAuthTokenBinding(auth)
	if lineage := auth.antigravityOAuthLineage; grant != "" && lineage.grant == grant {
		return lineage.origin
	}
	return grant
}

func sameAntigravityRequestCredential(before, after *Auth, ordinary bool) bool {
	if before.ID != after.ID || before.RegistrationEpoch != after.RegistrationEpoch || before.ProxyURL != after.ProxyURL {
		return false
	}
	for _, key := range []string{"base_url", "baseUrl", "base_urls", "baseUrls", "auth_mode", "authMode", "account_id", "email", "scope", "aicode_scope_granted", AntigravityModelEnumHomeScopeAttribute} {
		if before.Attributes[key] != after.Attributes[key] || !reflect.DeepEqual(before.Metadata[key], after.Metadata[key]) {
			return false
		}
	}
	project := authMetadataString(before, "project_id")
	if project != "" && project != authMetadataString(after, "project_id") {
		return false
	}
	grant := AntigravityAuthGrantFingerprint(before)
	origin := antigravityOAuthOrigin(before)
	return grant == AntigravityAuthGrantFingerprint(after) && (grant != "" || ordinary) ||
		origin != "" && origin == antigravityOAuthOrigin(after)
}

func withAntigravityRequestCredentialTracking(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) context.Context {
	if requestAttemptedAuthsFromContext(ctx) != nil {
		return ctx
	}
	ctx = withRequestAttemptedAuths(ctx)
	attempts := requestAttemptedAuthsFromContext(ctx)
	attempts.antigravityKeepalive = cliproxysession.IsAntigravityPromptCacheKeepalivePayload(req.Payload) ||
		cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest)
	attempts.allowOrdinaryFailover = !hasAntigravityBoundRequestMaterial(req.Payload) && !hasAntigravityBoundRequestMaterial(opts.OriginalRequest)
	return ctx
}

func hasAntigravityBoundRequestMaterial(payload []byte) bool {
	if cliproxysession.IsAntigravityPromptCacheKeepalivePayload(payload) {
		return true
	}
	var scan func(ojson.Result) bool
	scan = func(node ojson.Result) bool {
		found := false
		node.ForEach(func(key, value ojson.Result) bool {
			if node.IsArray() {
				found = scan(value)
				return !found
			}
			switch key.Str {
			case "thoughtSignature", "thought_signature", "signature", "encrypted_content", "continuationToken", "continuation_token":
				s := strings.TrimSpace(value.String())
				found = s != "" && !internalsignature.IsGeminiThoughtSignatureBypass(internalsignature.SignaturePayloadWithoutProviderPrefix(s))
			case "request", "contents", "parts", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
				found = scan(value)
			}
			return !found
		})
		return found
	}
	return scan(ojson.ParseBytes(payload))
}

func lockAntigravityRequestAfterUnauthorized(ctx context.Context, provider string, err error) {
	if canonicalSchedulingProvider(provider) == "antigravity" && statusCodeFromError(err) == http.StatusUnauthorized {
		LockAntigravityRequestCredential(ctx)
	}
}

// LockAntigravityRequestCredential allows same-account renewal but disables rotation after a 401.
func LockAntigravityRequestCredential(ctx context.Context) {
	if attempts := requestAttemptedAuthsFromContext(ctx); attempts != nil {
		attempts.mu.Lock()
		attempts.allowOrdinaryFailover = false
		attempts.credentialLocked = true
		attempts.mu.Unlock()
	}
}

// finalizeAntigravityRequestCredentialAttempt releases a pre-attempt credential
// commitment when Antigravity rejects a late target variant locally before any
// upstream call, and locks the committed credential otherwise.
func finalizeAntigravityRequestCredentialAttempt(ctx context.Context, provider string, auth *Auth, err error) {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil || auth == nil {
		return
	}
	provider = canonicalSchedulingProvider(provider)
	if provider != "antigravity" {
		return
	}
	_, targetRejected := errors.AsType[antigravityTargetRejectedError](err)
	unattemptedLocalReject := err != nil && targetRejected && !hasUpstreamExecutionAttempt(err)
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	if unattemptedLocalReject && !attempts.credentialLocked && !attempts.antigravityKeepalive &&
		attempts.provider == provider && attempts.credential != nil && attempts.credential.ID == auth.ID {
		attempts.provider = ""
		attempts.credential = nil
		delete(attempts.antigravityCredentials, auth.ID)
		return
	}
	if attempts.credential != nil {
		attempts.credentialLocked = true
	}
}

func antigravityCredentialReplayError() error {
	return wrapRequestStopError(NewRequestScopedError("Antigravity request cannot be replayed with a different or unverified credential", http.StatusServiceUnavailable))
}

package auth

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type antigravityQuotaFailover uint8

const (
	antigravityQuotaFailoverDisabled antigravityQuotaFailover = iota
	antigravityQuotaFailoverEligible
	antigravityQuotaFailoverActive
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
	for _, key := range []string{"base_url", "baseUrl", "base_urls", "baseUrls", "auth_mode", "authMode", "account_id", AntigravityModelEnumHomeScopeAttribute} {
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
	sameGrant := grant != "" && grant == AntigravityAuthGrantFingerprint(after)
	sameLineage := origin != "" && origin == antigravityOAuthOrigin(after)
	verifiedGrant := sameGrant || sameLineage
	if !verifiedGrant && !(grant == "" && AntigravityAuthGrantFingerprint(after) == "" && ordinary) {
		return false
	}
	allowBackfill := verifiedGrant ||
		authMetadataString(before, "account_id") != "" ||
		strings.TrimSpace(before.Attributes["account_id"]) != ""
	if !sameAntigravityOAuthScope(before, after) {
		return false
	}
	if !sameAntigravityCredentialEmail(before, after, allowBackfill) {
		return false
	}
	return sameAntigravityAICodeScopeGranted(before, after, allowBackfill)
}

func parseOptionalMetadataString(meta map[string]any, key string) (string, bool) {
	if meta == nil {
		return "", true
	}
	raw, exists := meta[key]
	if !exists || raw == nil {
		return "", true
	}
	s, ok := raw.(string)
	return s, ok
}

func sameOAuthScopeSet(beforeScope, afterScope string) bool {
	beforeFields := strings.Fields(beforeScope)
	afterFields := strings.Fields(afterScope)
	if len(beforeFields) == 0 && len(afterFields) == 0 {
		return true
	}
	beforeSet := make(map[string]struct{}, len(beforeFields))
	for _, token := range beforeFields {
		beforeSet[token] = struct{}{}
	}
	afterSet := make(map[string]struct{}, len(afterFields))
	for _, token := range afterFields {
		afterSet[token] = struct{}{}
	}
	if len(beforeSet) != len(afterSet) {
		return false
	}
	for token := range beforeSet {
		if _, ok := afterSet[token]; !ok {
			return false
		}
	}
	return true
}

func sameAntigravityOAuthScope(before, after *Auth) bool {
	if !sameOAuthScopeSet(before.Attributes["scope"], after.Attributes["scope"]) {
		return false
	}
	beforeScope, beforeOK := parseOptionalMetadataString(before.Metadata, "scope")
	afterScope, afterOK := parseOptionalMetadataString(after.Metadata, "scope")
	if !beforeOK || !afterOK {
		return reflect.DeepEqual(before.Metadata["scope"], after.Metadata["scope"])
	}
	return sameOAuthScopeSet(beforeScope, afterScope)
}

func sameAntigravityCredentialEmail(before, after *Auth, allowBackfill bool) bool {
	beforeMetaRaw, beforeOK := parseOptionalMetadataString(before.Metadata, "email")
	afterMetaRaw, afterOK := parseOptionalMetadataString(after.Metadata, "email")
	if !beforeOK || !afterOK {
		return before.Attributes["email"] == after.Attributes["email"] && reflect.DeepEqual(before.Metadata["email"], after.Metadata["email"])
	}
	beforeMeta := strings.ToLower(strings.TrimSpace(beforeMetaRaw))
	afterMeta := strings.ToLower(strings.TrimSpace(afterMetaRaw))
	beforeAttr := strings.ToLower(strings.TrimSpace(before.Attributes["email"]))
	afterAttr := strings.ToLower(strings.TrimSpace(after.Attributes["email"]))
	if (beforeMeta != "" && beforeAttr != "" && beforeMeta != beforeAttr) ||
		(afterMeta != "" && afterAttr != "" && afterMeta != afterAttr) {
		return before.Attributes["email"] == after.Attributes["email"] && reflect.DeepEqual(before.Metadata["email"], after.Metadata["email"])
	}
	if beforeMeta != "" && afterMeta != beforeMeta {
		return false
	}
	if beforeAttr != "" && afterAttr != beforeAttr {
		return false
	}
	if beforeMeta == "" && afterMeta != "" {
		if beforeAttr != "" {
			if afterMeta != beforeAttr {
				return false
			}
		} else if !allowBackfill {
			return false
		}
	}
	if beforeAttr == "" && afterAttr != "" {
		if beforeMeta != "" {
			if afterAttr != beforeMeta {
				return false
			}
		} else if !allowBackfill {
			return false
		}
	}
	return true
}

func parseOptionalMetadataBool(meta map[string]any, key string) (val bool, set bool, valid bool) {
	if meta == nil {
		return false, false, true
	}
	raw, exists := meta[key]
	if !exists || raw == nil {
		return false, false, true
	}
	b, ok := raw.(bool)
	if !ok {
		return false, true, false
	}
	return b, true, true
}

func parseOptionalAttrBool(attrs map[string]string, key string) (val bool, set bool, valid bool) {
	if attrs == nil {
		return false, false, true
	}
	raw := strings.TrimSpace(attrs[key])
	if raw == "" {
		return false, false, true
	}
	switch strings.ToLower(raw) {
	case "true":
		return true, true, true
	case "false":
		return false, true, true
	default:
		return false, true, false
	}
}

func sameAntigravityAICodeScopeGranted(before, after *Auth, allowBackfill bool) bool {
	beforeMeta, beforeMetaSet, beforeMetaValid := parseOptionalMetadataBool(before.Metadata, "aicode_scope_granted")
	afterMeta, afterMetaSet, afterMetaValid := parseOptionalMetadataBool(after.Metadata, "aicode_scope_granted")
	beforeAttr, beforeAttrSet, beforeAttrValid := parseOptionalAttrBool(before.Attributes, "aicode_scope_granted")
	afterAttr, afterAttrSet, afterAttrValid := parseOptionalAttrBool(after.Attributes, "aicode_scope_granted")
	if !beforeMetaValid || !afterMetaValid || !beforeAttrValid || !afterAttrValid {
		return before.Attributes["aicode_scope_granted"] == after.Attributes["aicode_scope_granted"] &&
			reflect.DeepEqual(before.Metadata["aicode_scope_granted"], after.Metadata["aicode_scope_granted"])
	}
	if (beforeMetaSet && beforeAttrSet && beforeMeta != beforeAttr) ||
		(afterMetaSet && afterAttrSet && afterMeta != afterAttr) {
		return before.Attributes["aicode_scope_granted"] == after.Attributes["aicode_scope_granted"] &&
			reflect.DeepEqual(before.Metadata["aicode_scope_granted"], after.Metadata["aicode_scope_granted"])
	}
	if beforeMetaSet && (!afterMetaSet || afterMeta != beforeMeta) {
		return false
	}
	if beforeAttrSet && (!afterAttrSet || afterAttr != beforeAttr) {
		return false
	}
	if !beforeMetaSet && afterMetaSet && beforeAttrSet && afterMeta != beforeAttr {
		return false
	}
	if !beforeAttrSet && afterAttrSet && beforeMetaSet && afterAttr != beforeMeta {
		return false
	}
	beforeAnySet := beforeMetaSet || beforeAttrSet
	afterAnySet := afterMetaSet || afterAttrSet
	if (!beforeAnySet && afterAnySet) || (!beforeMetaSet && afterMetaSet) {
		if !beforeAnySet && !allowBackfill {
			return false
		}
		backfilled := afterMeta
		if !afterMetaSet {
			backfilled = afterAttr
		}
		beforeScope := authMetadataString(before, "scope")
		if beforeScope == "" {
			beforeScope = strings.TrimSpace(before.Attributes["scope"])
		}
		if beforeScope != "" && antigravity.HasAICodeScope(beforeScope) != backfilled {
			return false
		}
	}
	return true
}

func withAntigravityRequestCredentialTracking(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) context.Context {
	if requestAttemptedAuthsFromContext(ctx) != nil {
		return ctx
	}
	ctx = withRequestAttemptedAuths(ctx)
	bound := hasAntigravityBoundRequestMaterial(req.Payload) || hasAntigravityBoundRequestMaterial(opts.OriginalRequest)
	attempts := requestAttemptedAuthsFromContext(ctx)
	attempts.boundRequestMaterial = bound
	attempts.allowOrdinaryFailover = !bound
	if bound && (opts.SourceFormat == sdktranslator.FormatGemini || opts.SourceFormat == sdktranslator.FormatAntigravity) &&
		!antigravityRequestRequiresSameCredential(req.Payload, true) &&
		!antigravityRequestRequiresSameCredential(opts.OriginalRequest, true) {
		attempts.quotaFailover = antigravityQuotaFailoverEligible
	}
	return ctx
}

func hasAntigravityBoundRequestMaterial(payload []byte) bool {
	return antigravityRequestRequiresSameCredential(payload, false)
}

func antigravityRequestRequiresSameCredential(payload []byte, allowThoughtSignatures bool) bool {
	if cliproxysession.IsAntigravityPromptCacheKeepalivePayload(payload) {
		return true
	}
	type location uint8
	const (
		root location = iota
		request
		contents
		parts
		other
	)
	var scan func(ojson.Result, location) bool
	scan = func(node ojson.Result, scope location) bool {
		if !node.IsObject() && !node.IsArray() {
			return false
		}
		found := false
		node.ForEach(func(key, value ojson.Result) bool {
			if node.IsArray() {
				found = scan(value, scope)
				return !found
			}
			switch key.Str {
			case "thoughtSignature", "thought_signature":
				// The cross-account scrubber handles signatures in Gemini content parts.
				if allowThoughtSignatures && scope == parts {
					return true
				}
				fallthrough
			case "signature", "encrypted_content", "continuationToken", "continuation_token":
				if value.Type == ojson.String {
					s := strings.TrimSpace(value.String())
					found = s != "" && !internalsignature.IsGeminiThoughtSignatureBypass(internalsignature.SignaturePayloadWithoutProviderPrefix(s))
				}
			case "request":
				childScope := other
				if scope == root {
					childScope = request
				}
				found = scan(value, childScope)
			case "contents":
				childScope := other
				if scope == root || scope == request {
					childScope = contents
				}
				found = scan(value, childScope)
			case "parts":
				childScope := other
				if scope == contents {
					childScope = parts
				}
				found = scan(value, childScope)
			case "aicode", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
				found = scan(value, other)
			}
			return !found
		})
		return found
	}
	return scan(ojson.ParseBytes(payload), root)
}

// Allow the executor's cross-account signature cleanup after quota rejection.
// The request must have returned before any response was handed to the caller.
func allowAntigravitySignatureQuotaFailover(ctx context.Context, provider string, auth *Auth, err error) {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil || auth == nil || !isAntigravityProvider(provider) ||
		statusCodeFromError(err) != http.StatusTooManyRequests || isRequestStopError(err) ||
		isRequestTerminatedError(err) || isCredentialTerminatedError(err) ||
		!isAntigravityCreditsQuota429(err, retryAfterFromError(err)) {
		return
	}
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	if attempts.quotaFailover == antigravityQuotaFailoverDisabled ||
		attempts.provider != "antigravity" || attempts.credential == nil || attempts.credential.ID != auth.ID {
		return
	}
	attempts.quotaFailover = antigravityQuotaFailoverActive
	recordRequestRefusedAuth(ctx, auth.ID)
}

func antigravitySignatureQuotaFailoverActive(ctx context.Context) bool {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil {
		return false
	}
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	return attempts.quotaFailover == antigravityQuotaFailoverActive
}

func protectAntigravityQuotaFailoverAfterRewrite(ctx context.Context, body []byte) error {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil {
		return nil
	}
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	if attempts.quotaFailover == antigravityQuotaFailoverDisabled || !antigravityRequestRequiresSameCredential(body, true) {
		return nil
	}
	if attempts.quotaFailover == antigravityQuotaFailoverActive {
		return antigravityCredentialReplayError()
	}
	attempts.quotaFailover = antigravityQuotaFailoverDisabled
	return nil
}

func isAntigravityRevokedGrantError(err error) bool {
	if err == nil {
		return false
	}
	_, terminalGrant := errors.AsType[antigravity.TerminalOAuthGrantError](err)
	return terminalGrant
}

func allowAntigravityUnboundFailoverOnRevokedGrant(ctx context.Context) {
	if attempts := requestAttemptedAuthsFromContext(ctx); attempts != nil {
		attempts.mu.Lock()
		if !attempts.boundRequestMaterial {
			attempts.allowOrdinaryFailover = true
		}
		attempts.mu.Unlock()
	}
}

func lockAntigravityRequestAfterUnauthorized(ctx context.Context, provider string, err error) {
	if canonicalSchedulingProvider(provider) == "antigravity" && statusCodeFromError(err) == http.StatusUnauthorized {
		if isAntigravityRevokedGrantError(err) {
			allowAntigravityUnboundFailoverOnRevokedGrant(ctx)
			return
		}
		LockAntigravityRequestCredential(ctx)
	}
}

// LockAntigravityRequestCredential allows same-account renewal but disables rotation after a 401.
func LockAntigravityRequestCredential(ctx context.Context) {
	if attempts := requestAttemptedAuthsFromContext(ctx); attempts != nil {
		attempts.mu.Lock()
		attempts.allowOrdinaryFailover = false
		attempts.quotaFailover = antigravityQuotaFailoverDisabled
		attempts.mu.Unlock()
	}
}

type antigravityCredentialReplayErr struct {
	error
}

func (e antigravityCredentialReplayErr) Unwrap() error {
	return e.error
}

func antigravityCredentialReplayError() error {
	return wrapRequestStopError(antigravityCredentialReplayErr{
		error: NewRequestScopedError("Antigravity request cannot be replayed with a different or unverified credential", http.StatusServiceUnavailable),
	})
}

func isAntigravityCredentialReplayError(err error) bool {
	_, ok := errors.AsType[antigravityCredentialReplayErr](err)
	return ok
}

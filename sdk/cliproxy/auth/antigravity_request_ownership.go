package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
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

// AntigravitySignatureScrubbingExecutor is an optional capability interface
// implemented by executors that scrub foreign Antigravity thought signatures
// and validate post-finalize signature ownership before sending upstream.
type AntigravitySignatureScrubbingExecutor interface {
	SupportsAntigravityCrossAccountSignatureScrubbing() bool
}

// AntigravityBusinessAttemptReporter is an optional capability interface
// implemented by executors that explicitly report when an attempt crosses the
// business upstream request send boundary (after token acquisition, translation,
// cooldown checks, and signature validation have all succeeded).
type AntigravityBusinessAttemptReporter interface {
	ReportsAntigravityBusinessAttempt() bool
}

// RecordAntigravityBusinessExecutionAttempt records that an Antigravity attempt
// crossed the business upstream send boundary for authID.
func RecordAntigravityBusinessExecutionAttempt(ctx context.Context, authID string) {
	recordRequestExecutedAuth(ctx, authID)
}

func executorSupportsAntigravitySignatureScrubbing(executor ProviderExecutor) bool {
	if executor == nil {
		return false
	}
	scrubber, ok := executor.(AntigravitySignatureScrubbingExecutor)
	return ok && scrubber.SupportsAntigravityCrossAccountSignatureScrubbing()
}

func executorReportsAntigravityBusinessAttempt(executor ProviderExecutor) bool {
	if executor == nil {
		return false
	}
	reporter, ok := executor.(AntigravityBusinessAttemptReporter)
	return ok && reporter.ReportsAntigravityBusinessAttempt()
}

const maxAntigravityScrubbableNestedPartsDepth = 8

func isAntigravityTranslatedClientFormat(format sdktranslator.Format) bool {
	switch format {
	case sdktranslator.FormatOpenAI,
		sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatClaude,
		sdktranslator.FormatInteractions:
		return true
	default:
		return false
	}
}

func isNonBypassAntigravitySignatureValue(value ojson.Result) bool {
	if value.Type != ojson.String {
		return false
	}
	s := strings.TrimSpace(value.String())
	return s != "" && !internalsignature.IsGeminiThoughtSignatureBypass(internalsignature.SignaturePayloadWithoutProviderPrefix(s))
}

// withRequestCredentialTrackingForProviders initializes request attempted-auth
// tracking and skips Antigravity payload classification when the request cannot
// route to Antigravity (standalone routes without "antigravity" in normalized
// providers). Home-mode requests still classify eagerly because the control
// plane resolves target providers at dispatch time. If a reused context had
// previously skipped Antigravity classification and later enters a route that
// can reach Antigravity, withAntigravityRequestCredentialTracking upgrades it
// in place without dropping prior attempt state.
func (m *Manager) withRequestCredentialTrackingForProviders(ctx context.Context, normalized []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) context.Context {
	if (m != nil && m.HomeEnabled()) || hasAntigravityProvider(normalized) {
		return withAntigravityRequestCredentialTracking(ctx, req, opts)
	}
	if requestAttemptedAuthsFromContext(ctx) != nil {
		return ctx
	}
	ctx = withRequestAttemptedAuths(ctx)
	attempts := requestAttemptedAuthsFromContext(ctx)
	attempts.allowOrdinaryFailover = true
	attempts.skipAntigravityMaterial = true
	return ctx
}

func withAntigravityRequestCredentialTracking(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) context.Context {
	attempts := requestAttemptedAuthsFromContext(ctx)
	upgrading := false
	if attempts != nil {
		attempts.mu.Lock()
		upgrading = attempts.skipAntigravityMaterial
		attempts.mu.Unlock()
		if !upgrading {
			return ctx
		}
	} else {
		ctx = withRequestAttemptedAuths(ctx)
		attempts = requestAttemptedAuthsFromContext(ctx)
	}
	bound, signed := classifyAntigravityRequestMaterialForFormat(opts.SourceFormat, req.Payload)
	if len(opts.OriginalRequest) > 0 && !bytes.Equal(opts.OriginalRequest, req.Payload) {
		origBound, origSigned := classifyAntigravityRequestMaterialForFormat(opts.SourceFormat, opts.OriginalRequest)
		bound = bound || origBound
		signed = signed || origSigned
	}
	if upgrading {
		attempts.mu.Lock()
		attempts.skipAntigravityMaterial = false
		if bound {
			attempts.boundRequestMaterial = true
			attempts.allowOrdinaryFailover = false
		}
		if signed {
			attempts.signedRequestMaterial = true
		}
		attempts.mu.Unlock()
		return ctx
	}
	attempts.boundRequestMaterial = bound
	attempts.signedRequestMaterial = signed
	attempts.antigravityKeepalive = cliproxysession.IsAntigravityPromptCacheKeepalivePayload(req.Payload) ||
		cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest)
	attempts.allowOrdinaryFailover = !bound
	return ctx
}

// tightenAntigravityRequestMaterial monotonically re-evaluates request ownership
// after an interceptor rewrites the payload so newly introduced bound or signed
// material can only tighten existing restrictions and never relax them.
func tightenAntigravityRequestMaterial(ctx context.Context, sourceFormat sdktranslator.Format, payload []byte) {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil || len(payload) == 0 {
		return
	}
	attempts.mu.Lock()
	skip := attempts.skipAntigravityMaterial
	attempts.mu.Unlock()
	if skip {
		return
	}
	bound, signed := classifyAntigravityRequestMaterialForFormat(sourceFormat, payload)
	if !bound && !signed {
		return
	}
	attempts.mu.Lock()
	if bound {
		attempts.boundRequestMaterial = true
		attempts.allowOrdinaryFailover = false
	}
	if signed {
		attempts.signedRequestMaterial = true
	}
	attempts.mu.Unlock()
}

// classifyAntigravityRequestMaterialForFormat distinguishes non-transferable
// bound material (keepalive payloads, continuation tokens, AICode-container
// signatures, and any signature structure not guaranteed to be scrubbed and
// ownership-verified by AntigravityExecutor) from scrubbable historical
// signatures that may fail over across scrubbing-capable Antigravity credentials.
func classifyAntigravityRequestMaterialForFormat(sourceFormat sdktranslator.Format, payload []byte) (bound, signed bool) {
	if len(payload) == 0 {
		return false, false
	}
	if cliproxysession.IsAntigravityPromptCacheKeepalivePayload(payload) {
		bound = true
	}
	// Read-only traversal: root and its child results never escape this function
	// and payload is never mutated, so zero-copy parsing avoids cloning the body.
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.IsObject() && !root.IsArray() {
		return bound, signed
	}
	translatedClient := isAntigravityTranslatedClientFormat(sourceFormat)

	var scanBound func(ojson.Result)
	scanBound = func(node ojson.Result) {
		if bound || (!node.IsObject() && !node.IsArray()) {
			return
		}
		node.ForEach(func(key, value ojson.Result) bool {
			if node.IsArray() {
				scanBound(value)
				return !bound
			}
			switch key.Str {
			case "continuationToken", "continuation_token":
				if value.Type == ojson.String && strings.TrimSpace(value.String()) != "" {
					bound = true
				}
			case "thoughtSignature", "thought_signature", "signature", "encrypted_content":
				if isNonBypassAntigravitySignatureValue(value) {
					bound = true
				}
			case "request", "aicode", "contents", "parts", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
				scanBound(value)
			}
			return !bound
		})
	}

	// scanTranslatedClient walks only the exact translated client message/item
	// containers whose signature fields are translated into Antigravity
	// contents[].parts[].thoughtSignature (and therefore scrubbed and verified).
	// Nested tool payloads such as Claude tool_use.input, nested tool_result.content[],
	// toolResponse, functionCall, or raw aicode/request objects fall through to
	// scanBound so unscrubbed signatures remain strictly fail-closed.
	var scanTranslatedClient func(ojson.Result, bool)
	scanTranslatedClient = func(node ojson.Result, inContent bool) {
		if (bound && signed) || (!node.IsObject() && !node.IsArray()) {
			return
		}
		node.ForEach(func(key, value ojson.Result) bool {
			if node.IsArray() {
				scanTranslatedClient(value, inContent)
				return !(bound && signed)
			}
			switch key.Str {
			case "continuationToken", "continuation_token":
				if value.Type == ojson.String && strings.TrimSpace(value.String()) != "" {
					bound = true
				}
			case "thoughtSignature", "thought_signature", "signature", "encrypted_content":
				if isNonBypassAntigravitySignatureValue(value) {
					signed = true
				}
			case "content":
				if !inContent {
					scanTranslatedClient(value, true)
				} else {
					scanBound(value)
				}
			case "reasoning", "reasoning_details", "tool_calls", "extraContent", "extra_content", "google":
				scanTranslatedClient(value, inContent)
			case "aicode", "request", "contents", "parts", "systemInstruction", "system_instruction", "messages", "input", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response":
				scanBound(value)
			}
			return !(bound && signed)
		})
	}

	// scanPart mirrors helps.collectAntigravityPartThoughtSignaturesDepth so only
	// signature locations scrubbed and ownership-verified by AntigravityExecutor
	// are classified as transferable signed material.
	var scanPart func(ojson.Result, int)
	scanPart = func(part ojson.Result, depth int) {
		if (bound && signed) || !part.IsObject() {
			return
		}
		if depth > maxAntigravityScrubbableNestedPartsDepth {
			scanBound(part)
			return
		}
		part.ForEach(func(key, value ojson.Result) bool {
			switch key.Str {
			case "continuationToken", "continuation_token":
				if value.Type == ojson.String && strings.TrimSpace(value.String()) != "" {
					bound = true
				}
			case "thoughtSignature", "thought_signature":
				if isNonBypassAntigravitySignatureValue(value) {
					signed = true
				}
			case "signature", "encrypted_content":
				if isNonBypassAntigravitySignatureValue(value) {
					bound = true
				}
			case "functionCall", "function_call", "functionResponse", "function_response", "toolCall", "tool_call", "toolResponse", "tool_response":
				if !value.IsObject() {
					return true
				}
				isFuncResp := key.Str == "functionResponse" || key.Str == "function_response"
				value.ForEach(func(childKey, childVal ojson.Result) bool {
					switch childKey.Str {
					case "continuationToken", "continuation_token":
						if childVal.Type == ojson.String && strings.TrimSpace(childVal.String()) != "" {
							bound = true
						}
					case "thoughtSignature", "thought_signature":
						if isNonBypassAntigravitySignatureValue(childVal) {
							signed = true
						}
					case "signature", "encrypted_content":
						if isNonBypassAntigravitySignatureValue(childVal) {
							bound = true
						}
					case "parts":
						if isFuncResp && childVal.IsArray() {
							childVal.ForEach(func(_, nestedPart ojson.Result) bool {
								scanPart(nestedPart, depth+1)
								return !(bound && signed)
							})
						} else {
							scanBound(childVal)
						}
					case "request", "aicode", "contents", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
						scanBound(childVal)
					}
					return !(bound && signed)
				})
			case "extraContent", "extra_content":
				if !value.IsObject() {
					return true
				}
				value.ForEach(func(ecKey, ecVal ojson.Result) bool {
					switch ecKey.Str {
					case "google":
						if !ecVal.IsObject() {
							return true
						}
						ecVal.ForEach(func(gKey, gVal ojson.Result) bool {
							switch gKey.Str {
							case "continuationToken", "continuation_token":
								if gVal.Type == ojson.String && strings.TrimSpace(gVal.String()) != "" {
									bound = true
								}
							case "thoughtSignature", "thought_signature":
								if isNonBypassAntigravitySignatureValue(gVal) {
									signed = true
								}
							case "signature", "encrypted_content":
								if isNonBypassAntigravitySignatureValue(gVal) {
									bound = true
								}
							case "request", "aicode", "contents", "parts", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
								scanBound(gVal)
							}
							return !(bound && signed)
						})
					case "continuationToken", "continuation_token":
						if ecVal.Type == ojson.String && strings.TrimSpace(ecVal.String()) != "" {
							bound = true
						}
					case "thoughtSignature", "thought_signature", "signature", "encrypted_content":
						if isNonBypassAntigravitySignatureValue(ecVal) {
							bound = true
						}
					case "request", "aicode", "contents", "parts", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content":
						scanBound(ecVal)
					}
					return !(bound && signed)
				})
			case "request", "aicode", "contents", "parts", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "google":
				scanBound(value)
			}
			return !(bound && signed)
		})
	}

	scanContentObj := func(content ojson.Result) {
		if (bound && signed) || !content.IsObject() {
			return
		}
		content.ForEach(func(key, value ojson.Result) bool {
			switch key.Str {
			case "parts":
				if value.IsArray() {
					value.ForEach(func(_, part ojson.Result) bool {
						scanPart(part, 0)
						return !(bound && signed)
					})
				} else {
					scanBound(value)
				}
			case "continuationToken", "continuation_token":
				if value.Type == ojson.String && strings.TrimSpace(value.String()) != "" {
					bound = true
				}
			case "thoughtSignature", "thought_signature", "signature", "encrypted_content":
				if isNonBypassAntigravitySignatureValue(value) {
					bound = true
				}
			case "request", "aicode", "contents", "systemInstruction", "system_instruction", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
				scanBound(value)
			}
			return !(bound && signed)
		})
	}

	scanContainer := func(container ojson.Result, allowRequest, allowClientMessages bool) {
		if (bound && signed) || !container.IsObject() {
			return
		}
		container.ForEach(func(key, value ojson.Result) bool {
			switch key.Str {
			case "continuationToken", "continuation_token":
				if value.Type == ojson.String && strings.TrimSpace(value.String()) != "" {
					bound = true
				}
			case "thoughtSignature", "thought_signature", "signature", "encrypted_content":
				if isNonBypassAntigravitySignatureValue(value) {
					bound = true
				}
			case "contents":
				if value.IsArray() {
					value.ForEach(func(_, content ojson.Result) bool {
						scanContentObj(content)
						return !(bound && signed)
					})
				} else {
					scanBound(value)
				}
			case "systemInstruction", "system_instruction":
				scanContentObj(value)
			case "messages", "input":
				if allowClientMessages && translatedClient {
					scanTranslatedClient(value, false)
				} else {
					scanBound(value)
				}
			case "request":
				if allowRequest && value.IsObject() {
					// Nested request objects follow Antigravity v1internal layout.
					// Only contents/systemInstruction thoughtSignature fields are
					// scrubbed; request.aicode and request.messages remain bound.
					value.ForEach(func(rk, rv ojson.Result) bool {
						switch rk.Str {
						case "continuationToken", "continuation_token":
							if rv.Type == ojson.String && strings.TrimSpace(rv.String()) != "" {
								bound = true
							}
						case "thoughtSignature", "thought_signature", "signature", "encrypted_content":
							if isNonBypassAntigravitySignatureValue(rv) {
								bound = true
							}
						case "contents":
							if rv.IsArray() {
								rv.ForEach(func(_, content ojson.Result) bool {
									scanContentObj(content)
									return !(bound && signed)
								})
							} else {
								scanBound(rv)
							}
						case "systemInstruction", "system_instruction":
							scanContentObj(rv)
						case "request", "aicode", "parts", "messages", "content", "input", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
							scanBound(rv)
						}
						return !(bound && signed)
					})
				} else {
					scanBound(value)
				}
			case "aicode", "parts", "content", "reasoning", "reasoning_details", "tool_calls", "toolCall", "tool_call", "toolResponse", "tool_response", "functionCall", "function_call", "functionResponse", "function_response", "extraContent", "extra_content", "google":
				scanBound(value)
			}
			return !(bound && signed)
		})
	}

	if root.IsObject() {
		scanContainer(root, true, true)
	} else {
		scanBound(root)
	}
	return bound, signed
}

func hasAntigravityBoundRequestMaterial(payload []byte) bool {
	bound, _ := classifyAntigravityRequestMaterialForFormat("", payload)
	return bound
}

func hasAntigravitySignedRequestMaterial(payload []byte) bool {
	_, signed := classifyAntigravityRequestMaterialForFormat("", payload)
	return signed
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
		if !attempts.boundRequestMaterial && !attempts.signedRequestMaterial {
			attempts.allowOrdinaryFailover = true
		} else {
			attempts.allowOrdinaryFailover = false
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

// lockAntigravityRequestAfterUnauthorizedForAuth applies the unauthorized lock
// policy and, when failover is disallowed before a credential has been committed
// (for example, during proactive PrepareRequestAuth refresh), pins the request
// to auth so neither local pickNext nor Home redispatch can fail over to a sibling.
func lockAntigravityRequestAfterUnauthorizedForAuth(ctx context.Context, provider string, auth *Auth, err error) {
	lockAntigravityRequestAfterUnauthorized(ctx, provider, err)
	if canonicalSchedulingProvider(provider) != "antigravity" || statusCodeFromError(err) != http.StatusUnauthorized || auth == nil {
		return
	}
	if attempts := requestAttemptedAuthsFromContext(ctx); attempts != nil {
		attempts.mu.Lock()
		if !attempts.allowOrdinaryFailover && attempts.credential == nil {
			attempts.provider = "antigravity"
			attempts.credential = auth.Clone()
			if attempts.antigravityCredentials == nil {
				attempts.antigravityCredentials = make(map[string]*Auth)
			}
			attempts.antigravityCredentials[auth.ID] = attempts.credential
		}
		attempts.mu.Unlock()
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

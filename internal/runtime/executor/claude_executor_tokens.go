package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (e *ClaudeExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	// Only Anthropic's first-party origin has the measured native count_tokens
	// contract. Every custom/third-party base URL keeps local estimation,
	// regardless of whether the credential is OAuth or an API key.
	if shouldUseClaudeUpstreamTokenCount(apiKey, baseURL) {
		return e.countTokensUpstream(ctx, auth, req, opts)
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	upstreamModel := e.upstreamModel(baseModel)
	from := opts.SourceFormat
	ctx, req, opts = e.applyNativeToolSearchFallback(ctx, auth, from, upstreamModel, req, opts)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	// Local estimation sends nothing upstream, so in-place system turns gain no
	// cache benefit; keep the top-level shape its request validation accepts.
	if from == sdktranslator.FormatOpenAIResponse || from == sdktranslator.FormatOpenAI {
		ctx = translatorcommon.WithClaudeTopLevelSystemItems(ctx, true)
	}

	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	webSearchSessionKey, webSearchTTL, _ := e.claudeWebSearchResultCacheScope(ctx, auth, from, req, opts, originalPayload)
	ctx = helps.WithClaudeWebSearchResultRestore(ctx, webSearchSessionKey, webSearchTTL)

	// Use streaming translation to preserve function calling, except for claude.
	stream := from != to
	body, err := helps.TranslateRequestReturningError(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	originalTranslatedForPayload := append([]byte(nil), body...)
	if len(opts.OriginalRequest) > 0 {
		originalTranslatedForPayload = helps.TranslateRequestWithAPIKeyModelCompatibility(ctx, opts.Headers, e.cfg, from, to, baseModel, opts.OriginalRequest, stream, helps.APIKeyModelIsCompat(req))
	}
	doc := ojson.NewDoc(body)
	helps.SetStringIfDifferentDoc(doc, "model", upstreamModel)
	helps.NormalizeClaudeToolChoiceDoc(e.upstreamRequestLogProvider(), upstreamModel, doc)
	if errThinking := helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier()); errThinking != nil {
		return cliproxyexecutor.Response{}, errThinking
	}
	helps.RestoreClaudeWebSearchResultsContextDoc(ctx, doc, webSearchSessionKey, webSearchTTL)
	if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		rebuildMidSystemMessagesToTopLevelDoc(doc)
	}
	helps.NormalizeClaudeToolPropertyNamesDoc(doc)
	sanitizeClaudeMessagesForClaudeUpstreamWithDebugDoc(ctx, doc, baseModel, helps.APIKeyModelIsCompat(req))
	applyClaudePreservedThinkingBindingDoc(doc)
	stripPromptCacheOptionsDoc(doc)
	finalize := helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslatedForPayload, req, opts)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	helps.FinalizePayloadDoc(ctx, doc)
	body = doc.Bytes()
	allowSystemRole := !isAnthropicUpstreamBase(baseURL)
	if errValidate := validateClaudeTokenCountRequest(body, allowSystemRole); errValidate != nil {
		return cliproxyexecutor.Response{}, errValidate
	}

	// Custom API-key gateways without a native count_tokens contract continue to
	// use the local estimator without injecting generation-only CLI instructions.
	count, err := helps.CountClaudeInputTokens(body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("claude executor: token counting failed: %w", err)
	}

	usageJSON := []byte(fmt.Sprintf(`{"input_tokens":%d}`, count))
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, usageJSON)
	return cliproxyexecutor.Response{Payload: out}, nil
}

type claudeTokenCountValidationError struct {
	statusErr
}

func (claudeTokenCountValidationError) IsRequestScoped() bool {
	return true
}

func newClaudeTokenCountValidationError(message string) error {
	return claudeTokenCountValidationError{statusErr{code: http.StatusBadRequest, msg: message}}
}

func validateClaudeTokenCountRequest(body []byte, allowSystemRole bool) error {
	if !ojson.ValidBytes(body) {
		return newClaudeTokenCountValidationError("invalid Claude token count request JSON")
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if !root.IsObject() {
		return newClaudeTokenCountValidationError("Claude token count request must be a JSON object")
	}
	messages := root.Get("messages")
	if !messages.IsArray() || len(messages.Array()) == 0 {
		return newClaudeTokenCountValidationError("Claude token count request messages must be a non-empty array")
	}
	for _, message := range messages.Array() {
		if !message.IsObject() {
			return newClaudeTokenCountValidationError("Claude token count request messages must contain objects")
		}
		role := message.Get("role").String()
		if role != "user" && role != "assistant" && (!allowSystemRole || role != "system") {
			if allowSystemRole {
				return newClaudeTokenCountValidationError("Claude token count request message role must be user, assistant, or system")
			}
			return newClaudeTokenCountValidationError("Claude token count request message role must be user or assistant")
		}
		content := message.Get("content")
		if content.Type == ojson.String {
			continue
		}
		if !content.IsArray() {
			return newClaudeTokenCountValidationError("Claude token count request message content must be a string or array")
		}
		for _, block := range content.Array() {
			if !block.IsObject() || block.Get("type").Type != ojson.String || block.Get("type").String() == "" {
				return newClaudeTokenCountValidationError("Claude token count request content blocks must be typed objects")
			}
		}
	}
	return nil
}

func shouldUseClaudeUpstreamTokenCount(apiKey, baseURL string) bool {
	return strings.TrimSpace(apiKey) != "" && isAnthropicUpstreamBase(baseURL)
}

// countTokensUpstream preserves Anthropic's native token-counting contract.
func (e *ClaudeExecutor) countTokensUpstream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	upstreamModel := e.upstreamModel(baseModel)

	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	url := fmt.Sprintf("%s/v1/messages/count_tokens?beta=true", baseURL)
	fp := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)

	from := opts.SourceFormat
	ctx, req, opts = e.applyNativeToolSearchFallback(ctx, auth, from, upstreamModel, req, opts)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	incomingHeaders, claudeCodeDetection := detectIncomingClaudeCodeRequest(ctx, opts.Headers, originalPayload, true, e.cfg)
	initialPolicy, initialSettings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, claudeCodeDetection.Confirmed)
	confirmedClaudeCode := isEffectiveConfirmedClaudeCode(claudeCodeDetection, initialPolicy)
	ctx = e.pinResponsesSystemItemPlacement(ctx, auth, from, upstreamModel, initialPolicy, initialSettings)
	claudeSessionID := ""
	if fp.ProfileClaudeCodeCLI {
		claudeSessionID = helps.ClaudeAgentSessionUUIDForRequestWithCredential(incomingHeaders, originalPayload, req.Payload, confirmedClaudeCode, auth, apiKey, opts.Metadata, req.Metadata)
	}
	webSearchSessionKey, webSearchTTL, _ := e.claudeWebSearchResultCacheScope(ctx, auth, from, req, opts, originalPayload)
	ctx = helps.WithClaudeWebSearchResultRestore(ctx, webSearchSessionKey, webSearchTTL)
	// Use streaming translation to preserve function calling, except for claude.
	stream := from != to
	body, err := helps.TranslateRequestReturningError(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	originalTranslatedForPayload := append([]byte(nil), body...)
	if len(opts.OriginalRequest) > 0 {
		originalTranslatedForPayload = helps.TranslateRequestWithAPIKeyModelCompatibility(ctx, opts.Headers, e.cfg, from, to, baseModel, opts.OriginalRequest, stream, helps.APIKeyModelIsCompat(req))
	}
	doc := ojson.NewDoc(body)
	helps.SetStringIfDifferentDoc(doc, "model", upstreamModel)
	helps.NormalizeClaudeToolChoiceDoc(e.upstreamRequestLogProvider(), upstreamModel, doc)
	if errThinking := helps.ApplyRequestThinkingDocContext(ctx, doc, req, opts, from.String(), to.String(), e.Identifier()); errThinking != nil {
		return cliproxyexecutor.Response{}, errThinking
	}
	helps.RestoreClaudeWebSearchResultsContextDoc(ctx, doc, webSearchSessionKey, webSearchTTL)
	if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		rebuildMidSystemMessagesToTopLevelDoc(doc)
	}
	_ = e.stripForeignClaudeAdvisorBlocksDoc(ctx, auth, apiKey, doc)

	directAnthropic := isAnthropicUpstreamBase(baseURL)
	// Claude Code's count_tokens carries only model, messages and tools, so the
	// full Messages cloaking must not run here for any origin. Apply the parts
	// that still have to hold: relocate the caller's system prompt into messages
	// so its tokens stay counted, and obfuscate sensitive words exactly like the
	// Messages path. Kimi opt-in uses the same contract.
	policy, settings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode)
	cloaked := policy.Cloak
	explicitCacheMode := isExplicitPromptCacheModeDoc(doc, originalPayload, req.Payload)
	if cloaked {
		if !settings.strictMode {
			if errSystem := validateClaudeCallerSystemBlocks(doc.Get("system")); errSystem != nil {
				return cliproxyexecutor.Response{}, errSystem
			}
		}
		matcher := settings.buildSensitiveWordMatcher()
		keepClassifierShape := claudeKeepsClassifierShapeDoc(doc, settings.strictMode, matcher)
		if keepClassifierShape {
			// The Messages path sends the classifier through normal cloaking
			// when a system-prompt prefix is configured, so count it that way
			// too. A prefix that fails to resolve fails the Messages request, so
			// it is not counted in the classifier shape either.
			prefixBlocks, errPrefix := helps.ResolveClaudeCloakSystemPromptPrefix(settings.systemPromptPrefix, settings.systemPromptPrefixFile)
			keepClassifierShape = errPrefix == nil && len(prefixBlocks) == 0
		}
		if keepClassifierShape {
			// Count the classifier in the shape the Messages path sends it.
			_ = doc.SetRawBytes("system", []byte("["+strings.Join(claudeClassifierSystemBlocks(doc.Get("system")), ",")+"]"))
			// count_tokens sends no extended-cache-ttl or prompt-caching-scope
			// beta, and neither a ttl nor a scope changes the count.
			stripClaudeCacheControlTTLDoc(doc)
			stripClaudeCacheControlScopeDoc(doc)
		} else {
			relocateClaudeSystemPromptForCountTokensWithPolicyDoc(doc, settings.strictMode, explicitCacheMode, !policy.OAuth, settings.callerSystemAsReminder)
		}
		if matcher != nil {
			helps.ObfuscateSensitiveWordsDoc(doc, matcher)
		}
	} else if policy.Uncloak {
		uncloakClaudeCodePayloadDoc(doc, confirmedClaudeCode)
	}

	// Keep count_tokens requests compatible with Anthropic cache-control constraints too.
	enforceCacheControlLimitDoc(doc, 4)
	if !explicitCacheMode {
		normalizeCacheControlTTLDoc(doc)
	}
	normalizeCacheControlScopeDoc(doc)

	if fp.MCPAlias && cloaked {
		mcpAliases := resolveClaudeMCPAliasOptions(ctx, opts.Metadata, req.Metadata)
		prepareClaudeOAuthToolNamesForUpstreamDoc(doc, mcpAliases)
	}
	helps.NormalizeClaudeToolPropertyNamesDoc(doc)
	sanitizeClaudeMessagesForClaudeUpstreamWithDebugDoc(ctx, doc, baseModel, helps.APIKeyModelIsCompat(req))
	applyClaudePreservedThinkingBindingDoc(doc)
	// Two different reasons converge on the same deletions, and they must stay
	// separable.
	//
	// api.anthropic.com rejects these fields on count_tokens outright ("metadata:
	// Extra inputs are not permitted"), so they have to go for every credential
	// that lands there, opted in or not. That is upstream compatibility, not
	// fingerprinting.
	//
	// Elsewhere (Kimi, delegated Anthropic Messages providers) the caller owns its
	// body by default: a caller that deliberately sends context_management expects
	// the token count to reflect it, so CPA must not silently rewrite the request.
	// Only an explicit claude-code-cli profile aligns the shape, and then it aligns
	// to the measured one: Claude Code 2.1.220 count_tokens carries exactly model,
	// messages and tools, never a system block.
	alignCLICountTokensShape := fp.ProfileClaudeCodeCLI
	if directAnthropic || alignCLICountTokensShape {
		_ = doc.Delete("metadata")
		_ = doc.Delete("context_management")
		_ = doc.Delete("diagnostics")
	}
	if alignCLICountTokensShape {
		stripClaudeCodeAttributionSystemDoc(doc)
	}
	stripEmptyAnthropicTextBlocksDoc(doc, baseURL)
	stripPromptCacheOptionsDoc(doc)
	// Runs on the finished body: payload rules can rewrite model and messages
	// long after translation, so an earlier check would not describe the request
	// that is about to be sent.
	finalize := helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslatedForPayload, req, opts)
	ctx = helps.WithPayloadFinalizer(ctx, finalize)
	helps.FinalizePayloadDoc(ctx, doc)
	// Convert final configured betas to headers without changing business semantics.
	extraBetas, _ := extractAndRemoveBetasDoc(doc)
	// Claude Code 2.1.220's beta.messages.countTokens() always appends this beta.
	extraBetas = append(extraBetas, claudeTokenCountingBeta)
	body = doc.Bytes()
	if errMidSystem := validateClaudeMidSystemMessageModel(body, confirmedClaudeCode, directAnthropic); errMidSystem != nil {
		return cliproxyexecutor.Response{}, errMidSystem
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if errHeaders := applyClaudeHeaders(httpReq, auth, apiKey, false, extraBetas, body, e.cfg, incomingHeaders, confirmedClaudeCode && !cloaked, claudeSessionID); errHeaders != nil {
		return cliproxyexecutor.Response{}, errHeaders
	}
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.upstreamRequestLogProvider(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	resp, err := doClaudeUpstreamRequest(httpClient, httpReq, body, e.cfg)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Decompress error responses — pass the Content-Encoding value (may be empty)
		// and let decodeResponseBody handle both header-declared and magic-byte-detected
		// compression.  This keeps error-path behaviour consistent with the success path.
		errBody, decErr := decodeResponseBody(resp.Body, claudeResponseContentEncoding(resp.Header))
		if decErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, decErr)
			msg := fmt.Sprintf("failed to decode error response body: %v", decErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			return cliproxyexecutor.Response{}, classifyClaudeUpstreamErrorWithCooling(resp.StatusCode, resp.Header, []byte(msg), e.modelLevelCooling())
		}
		b, readErr := io.ReadAll(errBody)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			msg := fmt.Sprintf("failed to read error response body: %v", readErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			if len(b) == 0 {
				b = []byte(msg)
			}
		}
		if errClose := errBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return cliproxyexecutor.Response{}, classifyClaudeUpstreamErrorWithCooling(resp.StatusCode, resp.Header, b, e.modelLevelCooling())
	}
	decodedBody, err := decodeResponseBody(resp.Body, claudeResponseContentEncoding(resp.Header))
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return cliproxyexecutor.Response{}, err
	}
	defer func() {
		if errClose := decodedBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()
	data, err := io.ReadAll(decodedBody)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	count := ojson.GetBytesNoCopy(data, "input_tokens").Int()
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, data)
	return cliproxyexecutor.Response{Payload: out, Headers: resp.Header.Clone()}, nil
}

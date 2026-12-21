package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type codexReasoningReplayScope struct {
	persistent         *helps.CodexPersistentTurn
	modelName          string
	sessionKey         string
	requestFingerprint string
}

func (s codexReasoningReplayScope) valid() bool {
	return strings.TrimSpace(s.modelName) != "" && strings.TrimSpace(s.sessionKey) != ""
}

func applyCodexReasoningReplayCache(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) ([]byte, codexReasoningReplayScope) {
	updated, scope, _ := applyCodexReasoningReplayCacheRequired(ctx, from, req, opts, body)
	return updated, scope
}

func applyCodexReasoningReplayCacheRequired(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) ([]byte, codexReasoningReplayScope, error) {
	doc := ojson.NewDoc(body)
	scope, changed, errReplay := applyCodexReasoningReplayCacheRequiredDoc(ctx, from, req, opts, doc)
	if errReplay != nil || !changed {
		return body, scope, errReplay
	}
	return doc.Bytes(), scope, nil
}

func applyCodexReasoningReplayCacheRequiredDoc(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) (codexReasoningReplayScope, bool, error) {
	return applyCodexReasoningReplayCacheRequiredDocWithItems(ctx, from, req, opts, doc, nil)
}

func applyCodexReasoningReplayCacheRequiredDocWithItems(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc, inputItems []ojson.Result) (codexReasoningReplayScope, bool, error) {
	scope := codexReasoningReplayScopeFromRequestDocWithItems(ctx, from, req, opts, doc, inputItems)
	if !scope.valid() {
		return scope, false, nil
	}
	items, ok, errReplay := internalcache.GetCodexReasoningReplayItemsRequired(ctx, scope.modelName, scope.sessionKey)
	if errReplay != nil || !ok {
		return scope, false, errReplay
	}
	changed := insertCodexReasoningReplayTurnsDoc(doc, items)
	return scope, changed, nil
}

func codexReasoningReplayScopeFromRequest(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) codexReasoningReplayScope {
	if !codexReasoningReplayEnabledForSource(from) {
		return codexReasoningReplayScope{}
	}
	modelName := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(body, "model").String()))
	if modelName == "" {
		modelName = thinking.ParseSuffix(req.Model).ModelName
	}
	inputItems := ojson.GetBytesNoCopy(body, "input").Array()
	return codexReasoningReplayScope{
		modelName:          modelName,
		sessionKey:         codexReasoningReplaySessionKey(ctx, from, req, opts, body),
		requestFingerprint: codexReplayInputPrefixFingerprint(inputItems, len(inputItems)),
	}
}

func codexReasoningReplayScopeFromRequestDoc(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) codexReasoningReplayScope {
	return codexReasoningReplayScopeFromRequestDocWithItems(ctx, from, req, opts, doc, nil)
}

func codexReasoningReplayScopeFromRequestDocWithItems(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc, inputItems []ojson.Result) codexReasoningReplayScope {
	if !codexReasoningReplayEnabledForSource(from) || doc == nil {
		return codexReasoningReplayScope{}
	}
	modelName := strings.Clone(strings.TrimSpace(doc.Get("model").String()))
	if modelName == "" {
		modelName = thinking.ParseSuffix(req.Model).ModelName
	}
	if inputItems == nil {
		inputItems = doc.Get("input").Array()
	}
	return codexReasoningReplayScope{
		modelName:          modelName,
		sessionKey:         codexReasoningReplaySessionKeyDoc(ctx, from, req, opts, doc),
		requestFingerprint: codexReplayInputPrefixFingerprint(inputItems, len(inputItems)),
	}
}

func codexReasoningReplayEnabledForSource(from sdktranslator.Format) bool {
	return sourceFormatEqual(from, sdktranslator.FormatClaude)
}

func sourceFormatEqual(from, want sdktranslator.Format) bool {
	return strings.EqualFold(strings.TrimSpace(from.String()), want.String())
}

func codexClaudeCodeReplaySessionKey(ctx context.Context, payload []byte, headers http.Header) string {
	sessionKey, _ := helps.ClaudeCodeExecutionScope(ctx, payload, headers)
	return sessionKey
}

func codexReasoningReplaySessionKey(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		if sessionKey := codexClaudeCodeReplaySessionKey(ctx, req.Payload, opts.Headers); sessionKey != "" {
			return sessionKey
		}
	}
	if value := metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := metadataString(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := codexReasoningReplaySessionKeyFromPayload(body); value != "" {
		return value
	}
	if value := codexReasoningReplaySessionKeyFromPayload(req.Payload); value != "" {
		return value
	}
	if value := codexReasoningReplaySessionKeyFromHeaders(opts.Headers); value != "" {
		return value
	}
	if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		if value := codexReasoningReplaySessionKeyFromHeaders(ginCtx.Request.Header); value != "" {
			return value
		}
	}
	if sourceFormatEqual(from, sdktranslator.FormatOpenAI) {
		if apiKey := strings.TrimSpace(helps.APIKeyFromContext(ctx)); apiKey != "" {
			return "prompt-cache:" + uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey)).String()
		}
	}
	return ""
}

func codexReasoningReplaySessionKeyDoc(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if sourceFormatEqual(from, sdktranslator.FormatClaude) {
		if sessionKey := codexClaudeCodeReplaySessionKey(ctx, req.Payload, opts.Headers); sessionKey != "" {
			return sessionKey
		}
	}
	if value := metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := metadataString(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := codexReasoningReplaySessionKeyFromDoc(doc); value != "" {
		return value
	}
	if value := codexReasoningReplaySessionKeyFromPayload(req.Payload); value != "" {
		return value
	}
	if value := codexReasoningReplaySessionKeyFromHeaders(opts.Headers); value != "" {
		return value
	}
	if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		if value := codexReasoningReplaySessionKeyFromHeaders(ginCtx.Request.Header); value != "" {
			return value
		}
	}
	if sourceFormatEqual(from, sdktranslator.FormatOpenAI) {
		if apiKey := strings.TrimSpace(helps.APIKeyFromContext(ctx)); apiKey != "" {
			return "prompt-cache:" + uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey)).String()
		}
	}
	return ""
}

func codexReasoningReplaySessionKeyFromDoc(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	if promptCacheKey := strings.TrimSpace(doc.Get("prompt_cache_key").String()); promptCacheKey != "" {
		return "prompt-cache:" + promptCacheKey
	}
	if windowID := strings.TrimSpace(doc.Get("client_metadata.x-codex-window-id").String()); windowID != "" {
		return "window:" + windowID
	}
	if turnMetadata := strings.TrimSpace(doc.Get("client_metadata.x-codex-turn-metadata").String()); turnMetadata != "" {
		return codexReasoningReplaySessionKeyFromTurnMetadata(turnMetadata)
	}
	return ""
}

func metadataString(metadata map[string]any, key string) string {
	if len(metadata) == 0 {
		return ""
	}
	raw, ok := metadata[key]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return ""
	}
}

func codexReasoningReplaySessionKeyFromPayload(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	if promptCacheKey := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "prompt_cache_key").String()); promptCacheKey != "" {
		return "prompt-cache:" + promptCacheKey
	}
	if windowID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "client_metadata.x-codex-window-id").String()); windowID != "" {
		return "window:" + windowID
	}
	if turnMetadata := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "client_metadata.x-codex-turn-metadata").String()); turnMetadata != "" {
		return codexReasoningReplaySessionKeyFromTurnMetadata(turnMetadata)
	}
	return ""
}

func codexReasoningReplaySessionKeyFromHeaders(headers http.Header) string {
	if headers == nil {
		return ""
	}
	if turnMetadata := strings.TrimSpace(headers.Get("X-Codex-Turn-Metadata")); turnMetadata != "" {
		if key := codexReasoningReplaySessionKeyFromTurnMetadata(turnMetadata); key != "" {
			return key
		}
	}
	if windowID := strings.TrimSpace(headerValueCaseInsensitive(headers, "X-Codex-Window-Id")); windowID != "" {
		return "window:" + windowID
	}
	for _, headerName := range []string{"Session_id", "session_id", "Session-Id"} {
		if value := strings.TrimSpace(headerValueCaseInsensitive(headers, headerName)); value != "" {
			return "session-id:" + value
		}
	}
	if conversationID := strings.TrimSpace(headerValueCaseInsensitive(headers, "Conversation_id")); conversationID != "" {
		return "conversation_id:" + conversationID
	}
	return ""
}

func codexReasoningReplaySessionKeyFromTurnMetadata(turnMetadata string) string {
	if promptCacheKey := strings.TrimSpace(ojson.Get(turnMetadata, "prompt_cache_key").String()); promptCacheKey != "" {
		return "prompt-cache:" + promptCacheKey
	}
	if windowID := strings.TrimSpace(ojson.Get(turnMetadata, "window_id").String()); windowID != "" {
		return "window:" + windowID
	}
	return ""
}

func codexInputHasValidReasoningEncryptedContent(body []byte) bool {
	return codexInputResultHasValidReasoningEncryptedContent(ojson.GetBytesNoCopy(body, "input"))
}

func codexInputResultHasValidReasoningEncryptedContent(input ojson.Result) bool {
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		if strings.TrimSpace(item.Get("type").String()) != "reasoning" {
			continue
		}
		encryptedContent := item.Get("encrypted_content")
		if encryptedContent.Type != ojson.String {
			continue
		}
		rawSig := signature.SignaturePayloadWithoutProviderPrefix(encryptedContent.String())
		if signature.IsValidGPTReasoningSignature(rawSig) || signature.IsValidMetaReasoningSignature(rawSig) || signature.IsValidGrokEncryptedContent(rawSig) {
			return true
		}
	}
	return false
}

type codexReasoningReplayTurn struct {
	marked               bool
	assistantFingerprint string
	requestFingerprint   string
	callIDs              []string
	items                [][]byte
}

func insertCodexReasoningReplayTurns(body []byte, replayItems [][]byte) ([]byte, bool) {
	doc := ojson.NewDoc(body)
	if !insertCodexReasoningReplayTurnsDoc(doc, replayItems) {
		return body, false
	}
	return doc.Bytes(), true
}

func insertCodexReasoningReplayTurnsDoc(doc *ojson.Doc, replayItems [][]byte) bool {
	if doc == nil || len(replayItems) == 0 {
		return false
	}
	input := doc.Get("input")
	if !input.IsArray() {
		return false
	}
	inputItems := input.Array()
	turns := splitCodexReasoningReplayTurns(replayItems)
	insertions := make(map[int][][]byte)
	usedAnchorIndexes := make(map[int]bool)
	prefixFingerprints := newCodexReplayPrefixFingerprints(inputItems)
	fallbackAnchorEnd := len(inputItems) - 1
	inserted := false
	for turnIndex := len(turns) - 1; turnIndex >= 0; turnIndex-- {
		turn := turns[turnIndex]
		if len(turn.items) == 0 {
			continue
		}
		if !turn.marked {
			items := filterCodexReasoningReplayItemsForInputResult(input, turn.items)
			if len(items) == 0 {
				continue
			}
			index := codexReasoningReplayInsertIndex(inputItems, items)
			items = codexAlignReasoningReplayToolCallIDs(inputItems, items)
			insertions[index] = append(items, insertions[index]...)
			inserted = true
			continue
		}

		anchorIndex, matched := codexReasoningReplayTurnAnchorIndex(inputItems, turn, fallbackAnchorEnd, usedAnchorIndexes, prefixFingerprints)
		if !matched {
			continue
		}
		usedAnchorIndexes[anchorIndex] = true
		if turn.requestFingerprint == "" {
			fallbackAnchorEnd = anchorIndex - 1
		}
		items := filterCodexReasoningReplayTurnItems(inputItems, turn.items)
		if len(items) == 0 {
			continue
		}
		items = codexAlignReasoningReplayToolCallIDs(inputItems, items)
		insertions[anchorIndex] = append(items, insertions[anchorIndex]...)
		inserted = true
	}
	if !inserted {
		return false
	}

	items := make([]string, 0, len(inputItems)+len(replayItems))
	for index, inputItem := range inputItems {
		for _, replayItem := range insertions[index] {
			items = append(items, string(replayItem))
		}
		items = append(items, inputItem.Raw)
	}
	for _, replayItem := range insertions[len(inputItems)] {
		items = append(items, string(replayItem))
	}
	return doc.SetRawBytes("input", []byte("["+strings.Join(items, ",")+"]")) == nil
}

func splitCodexReasoningReplayTurns(items [][]byte) []codexReasoningReplayTurn {
	turns := make([]codexReasoningReplayTurn, 0)
	current := codexReasoningReplayTurn{}
	appendCurrent := func() {
		if len(current.items) > 0 {
			turns = append(turns, current)
		}
	}
	for _, item := range items {
		itemResult := util.ParseGJSONBytesNoCopy(item)
		if strings.TrimSpace(itemResult.Get("type").String()) == internalcache.CodexReasoningReplayTurnType {
			appendCurrent()
			current = codexReasoningReplayTurn{
				marked:               true,
				assistantFingerprint: strings.Clone(strings.TrimSpace(itemResult.Get("assistant_fingerprint").String())),
				requestFingerprint:   strings.Clone(strings.TrimSpace(itemResult.Get("request_fingerprint").String())),
			}
			if callIDs := itemResult.Get("call_ids"); callIDs.IsArray() {
				for _, callIDResult := range callIDs.Array() {
					if callID := strings.TrimSpace(callIDResult.String()); callID != "" {
						current.callIDs = append(current.callIDs, strings.Clone(callID))
					}
				}
			}
			continue
		}
		current.items = append(current.items, item)
	}
	appendCurrent()
	return turns
}

func codexReasoningReplayTurnAnchorIndex(inputItems []ojson.Result, turn codexReasoningReplayTurn, fallbackEnd int, used map[int]bool, prefixFingerprints *codexReplayPrefixFingerprints) (int, bool) {
	searchEnd := fallbackEnd
	if turn.requestFingerprint != "" {
		searchEnd = len(inputItems) - 1
	}
	if searchEnd >= len(inputItems) {
		searchEnd = len(inputItems) - 1
	}
	matchesRequestPrefix := func(index int) bool {
		return turn.requestFingerprint == "" || prefixFingerprints.at(index) == turn.requestFingerprint
	}
	if len(turn.callIDs) > 0 {
		callIDs := make(map[string]bool)
		for _, callID := range turn.callIDs {
			for _, candidate := range codexReplayComparableCallIDs(callID) {
				callIDs[candidate] = true
			}
		}
		for index := searchEnd; index >= 0; index-- {
			if used[index] || !matchesRequestPrefix(index) {
				continue
			}
			itemType := strings.TrimSpace(inputItems[index].Get("type").String())
			if itemType != "function_call" && itemType != "custom_tool_call" && itemType != "function_call_output" && itemType != "custom_tool_call_output" {
				continue
			}
			for _, candidate := range codexReplayComparableCallIDs(inputItems[index].Get("call_id").String()) {
				if callIDs[candidate] {
					return index, true
				}
			}
		}
	}
	if turn.assistantFingerprint != "" {
		for index := searchEnd; index >= 0; index-- {
			if used[index] || !matchesRequestPrefix(index) {
				continue
			}
			if codexReplayAssistantMessageFingerprint(inputItems[index]) == turn.assistantFingerprint {
				return index, true
			}
		}
	}
	if len(turn.callIDs) == 0 && turn.assistantFingerprint == "" {
		return codexReasoningReplayInsertIndex(inputItems, turn.items), true
	}
	return 0, false
}

func canonicalCodexReasoningReplaySignatureKey(rawSignature string) string {
	sig := signature.SignaturePayloadWithoutProviderPrefix(strings.TrimSpace(rawSignature))
	if gptInfo, err := signature.InspectGPTReasoningSignature(sig); err == nil && gptInfo.RouterSuffix != "" {
		return stripRouterSuffix(sig, gptInfo.RouterSuffix)
	}
	if metaInfo, err := signature.InspectMetaReasoningSignature(sig); err == nil && metaInfo.RouterSuffix != "" {
		return stripRouterSuffix(sig, metaInfo.RouterSuffix)
	}
	if grokInfo, err := signature.InspectGrokEncryptedContent(sig); err == nil && grokInfo.RouterSuffix != "" {
		return stripRouterSuffix(sig, grokInfo.RouterSuffix)
	}
	return sig
}

func filterCodexReasoningReplayTurnItems(inputItems []ojson.Result, items [][]byte) [][]byte {
	existingReasoning := make(map[string]bool)
	existingCalls := make(map[string]bool)
	existingOutputs := make(map[string]bool)
	for _, inputItem := range inputItems {
		itemType := strings.TrimSpace(inputItem.Get("type").String())
		switch itemType {
		case "reasoning":
			if encryptedContent := canonicalCodexReasoningReplaySignatureKey(inputItem.Get("encrypted_content").String()); encryptedContent != "" {
				existingReasoning[encryptedContent] = true
			}
		case "function_call_output", "custom_tool_call_output":
			for _, candidate := range codexReplayComparableCallIDs(inputItem.Get("call_id").String()) {
				existingOutputs[candidate] = true
			}
		}
		for _, key := range codexReplayToolCallKeys(inputItem) {
			existingCalls[key] = true
		}
	}

	filtered := make([][]byte, 0, len(items))
	for _, item := range items {
		itemResult := util.ParseGJSONBytesNoCopy(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "reasoning":
			if existingReasoning[canonicalCodexReasoningReplaySignatureKey(itemResult.Get("encrypted_content").String())] {
				continue
			}
		case "function_call", "custom_tool_call":
			keys := codexReplayToolCallKeys(itemResult)
			if len(keys) == 0 || codexReplayAnyToolCallKeyExists(existingCalls, keys) {
				continue
			}
			hasMatchingOutput := false
			for _, candidate := range codexReplayComparableCallIDs(itemResult.Get("call_id").String()) {
				if existingOutputs[candidate] {
					hasMatchingOutput = true
					break
				}
			}
			if !hasMatchingOutput {
				continue
			}
			for _, key := range keys {
				existingCalls[key] = true
			}
		default:
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func codexReplayAssistantMessageFingerprint(item ojson.Result) string {
	itemType := strings.TrimSpace(item.Get("type").String())
	if itemType != "" && itemType != "message" {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(item.Get("role").String()), "assistant") {
		return ""
	}
	content := item.Get("content")
	var builder strings.Builder
	if content.Type == ojson.String {
		builder.WriteString(content.String())
	} else if content.IsArray() {
		for _, part := range content.Array() {
			switch strings.TrimSpace(part.Get("type").String()) {
			case "input_text", "output_text":
				builder.WriteString(part.Get("text").String())
			case "refusal":
				builder.WriteString("\x00refusal\x00")
				builder.WriteString(part.Get("refusal").String())
			default:
				return ""
			}
		}
	} else {
		return ""
	}
	if builder.Len() == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(sum[:])
}

func codexReplayInputPrefixFingerprint(inputItems []ojson.Result, end int) string {
	if end < 0 || end > len(inputItems) {
		return ""
	}
	hasher := sha256.New()
	for index := 0; index < end; index++ {
		_, _ = hasher.Write([]byte("\x00item\x00"))
		_, _ = hasher.Write([]byte(inputItems[index].Raw))
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// codexReplayPrefixFingerprints answers codexReplayInputPrefixFingerprint queries
// from one incremental hashing pass. The anchor search probes many prefixes per
// turn; recomputing each prefix from scratch is O(n^2) hashing and stalled large
// long-context requests for minutes before anything was sent upstream.
type codexReplayPrefixFingerprints struct {
	items  []ojson.Result
	hasher hash.Hash
	// sums[end] is the fingerprint of items[0:end]; extended lazily.
	sums []string
}

func newCodexReplayPrefixFingerprints(items []ojson.Result) *codexReplayPrefixFingerprints {
	hasher := sha256.New()
	return &codexReplayPrefixFingerprints{
		items:  items,
		hasher: hasher,
		sums:   []string{hex.EncodeToString(hasher.Sum(nil))},
	}
}

func (f *codexReplayPrefixFingerprints) at(end int) string {
	if end < 0 || end > len(f.items) {
		return ""
	}
	// Sum copies the running digest state, so absorbing one item and
	// snapshotting per step reproduces every prefix fingerprint exactly.
	for len(f.sums) <= end {
		next := len(f.sums) - 1
		_, _ = f.hasher.Write([]byte("\x00item\x00"))
		_, _ = io.WriteString(f.hasher, f.items[next].Raw)
		f.sums = append(f.sums, hex.EncodeToString(f.hasher.Sum(nil)))
	}
	return f.sums[end]
}

func filterCodexReasoningReplayItemsForInput(body []byte, items [][]byte) [][]byte {
	return filterCodexReasoningReplayItemsForInputResult(ojson.GetBytesNoCopy(body, "input"), items)
}

func filterCodexReasoningReplayItemsForInputResult(input ojson.Result, items [][]byte) [][]byte {
	if !input.IsArray() {
		return nil
	}

	hasInputReasoning := codexInputResultHasValidReasoningEncryptedContent(input)
	existingCalls := make(map[string]bool)
	existingOutputs := make(map[string]bool)
	for _, inputItem := range input.Array() {
		itemType := strings.TrimSpace(inputItem.Get("type").String())
		if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
			callID := strings.TrimSpace(inputItem.Get("call_id").String())
			if callID != "" {
				for _, candidate := range codexReplayComparableCallIDs(callID) {
					existingOutputs[candidate] = true
				}
			}
		}
		for _, key := range codexReplayToolCallKeys(inputItem) {
			existingCalls[key] = true
		}
	}

	filtered := make([][]byte, 0, len(items))
	for _, item := range items {
		itemResult := util.ParseGJSONBytesNoCopy(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "reasoning":
			if hasInputReasoning {
				continue
			}
		case "function_call", "custom_tool_call":
			keys := codexReplayToolCallKeys(itemResult)
			if len(keys) == 0 || codexReplayAnyToolCallKeyExists(existingCalls, keys) {
				continue
			}
			// Only inject if there is a matching output in the request
			hasMatchingOutput := false
			callID := strings.TrimSpace(itemResult.Get("call_id").String())
			if callID != "" {
				for _, candidate := range codexReplayComparableCallIDs(callID) {
					if existingOutputs[candidate] {
						hasMatchingOutput = true
						break
					}
				}
			}
			if !hasMatchingOutput {
				continue
			}
			for _, key := range keys {
				existingCalls[key] = true
			}
		default:
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func insertCodexReasoningReplayItems(body []byte, replayItems [][]byte) ([]byte, bool) {
	doc := ojson.NewDoc(body)
	if !insertCodexReasoningReplayItemsDoc(doc, replayItems) {
		return body, false
	}
	return doc.Bytes(), true
}

func insertCodexReasoningReplayItemsDoc(doc *ojson.Doc, replayItems [][]byte) bool {
	if doc == nil {
		return false
	}
	input := doc.Get("input")
	if !input.IsArray() || len(replayItems) == 0 {
		return false
	}
	inputItems := input.Array()
	insertIndex := codexReasoningReplayInsertIndex(inputItems, replayItems)
	replayItems = codexAlignReasoningReplayToolCallIDs(inputItems, replayItems)
	items := make([]string, 0, len(inputItems)+len(replayItems))
	for i, inputItem := range inputItems {
		if i == insertIndex {
			for _, replayItem := range replayItems {
				items = append(items, string(replayItem))
			}
		}
		items = append(items, inputItem.Raw)
	}
	if insertIndex == len(inputItems) {
		for _, replayItem := range replayItems {
			items = append(items, string(replayItem))
		}
	}
	return doc.SetRawBytes("input", []byte("["+strings.Join(items, ",")+"]")) == nil
}

func codexReasoningReplayInsertIndex(inputItems []ojson.Result, replayItems [][]byte) int {
	replayCallIDs := make(map[string]bool)
	for _, replayItem := range replayItems {
		itemResult := util.ParseGJSONBytesNoCopy(replayItem)
		itemType := strings.TrimSpace(itemResult.Get("type").String())
		if itemType != "function_call" && itemType != "custom_tool_call" {
			continue
		}
		for _, callID := range codexReplayComparableCallIDs(itemResult.Get("call_id").String()) {
			replayCallIDs[callID] = true
		}
	}
	if len(replayCallIDs) > 0 {
		for index, inputItem := range inputItems {
			itemType := strings.TrimSpace(inputItem.Get("type").String())
			if itemType != "function_call_output" && itemType != "custom_tool_call_output" {
				continue
			}
			callID := strings.TrimSpace(inputItem.Get("call_id").String())
			if callID == "" || replayCallIDs[callID] {
				return index
			}
		}
	}
	for index := len(inputItems) - 1; index >= 0; index-- {
		inputItem := inputItems[index]
		if role, ok := codexReplayMessageRole(inputItem); ok && role == "assistant" {
			return index
		}
	}
	for index, inputItem := range inputItems {
		if shouldInsertCodexReasoningReplayBefore(inputItem) {
			return index
		}
	}
	return len(inputItems)
}

func codexAlignReasoningReplayToolCallIDs(inputItems []ojson.Result, replayItems [][]byte) [][]byte {
	outputCallIDs := codexReplayOutputCallIDs(inputItems)
	if len(outputCallIDs) == 0 {
		return replayItems
	}

	aligned := make([][]byte, 0, len(replayItems))
	for _, replayItem := range replayItems {
		itemResult := util.ParseGJSONBytesNoCopy(replayItem)
		itemType := strings.TrimSpace(itemResult.Get("type").String())
		if itemType != "function_call" && itemType != "custom_tool_call" {
			aligned = append(aligned, replayItem)
			continue
		}

		callID := strings.TrimSpace(itemResult.Get("call_id").String())
		outputCallID := ""
		for _, candidate := range codexReplayComparableCallIDs(callID) {
			if value := outputCallIDs[candidate]; value != "" {
				outputCallID = value
				break
			}
		}
		if outputCallID == "" || outputCallID == callID {
			aligned = append(aligned, replayItem)
			continue
		}

		updated, err := ojson.SetBytes(replayItem, "call_id", outputCallID)
		if err != nil {
			aligned = append(aligned, replayItem)
			continue
		}
		aligned = append(aligned, updated)
	}
	return aligned
}

func codexReplayOutputCallIDs(inputItems []ojson.Result) map[string]string {
	outputCallIDs := make(map[string]string)
	for _, inputItem := range inputItems {
		itemType := strings.TrimSpace(inputItem.Get("type").String())
		if itemType != "function_call_output" && itemType != "custom_tool_call_output" {
			continue
		}
		callID := strings.TrimSpace(inputItem.Get("call_id").String())
		if callID == "" {
			continue
		}
		for _, candidate := range codexReplayComparableCallIDs(callID) {
			outputCallIDs[candidate] = callID
		}
	}
	return outputCallIDs
}

func shouldInsertCodexReasoningReplayBefore(item ojson.Result) bool {
	role, ok := codexReplayMessageRole(item)
	if !ok {
		return true
	}
	switch role {
	case "developer", "system":
		return false
	default:
		return true
	}
}

func codexReplayMessageRole(item ojson.Result) (string, bool) {
	itemType := strings.TrimSpace(item.Get("type").String())
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
	if role == "" || (itemType != "" && itemType != "message") {
		return "", false
	}
	return role, true
}

func codexReplayToolCallKeys(item ojson.Result) []string {
	itemType := strings.TrimSpace(item.Get("type").String())
	if itemType != "function_call" && itemType != "custom_tool_call" {
		return nil
	}
	callIDs := codexReplayComparableCallIDs(item.Get("call_id").String())
	if len(callIDs) == 0 {
		return nil
	}
	keys := make([]string, 0, len(callIDs))
	for _, callID := range callIDs {
		keys = append(keys, itemType+":"+callID)
	}
	return keys
}

func codexReplayAnyToolCallKeyExists(existing map[string]bool, keys []string) bool {
	for _, key := range keys {
		if existing[key] {
			return true
		}
	}
	return false
}

func codexReplayComparableCallIDs(callID string) []string {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil
	}

	claudeVisibleCallID := shortenCodexReplayCallIDIfNeeded(util.SanitizeClaudeToolID(callID))
	if claudeVisibleCallID == "" || claudeVisibleCallID == callID {
		return []string{callID}
	}
	return []string{callID, claudeVisibleCallID}
}

func shortenCodexReplayCallIDIfNeeded(id string) string {
	const limit = 64
	if len(id) <= limit {
		return id
	}

	sum := sha256.Sum256([]byte(id))
	suffix := "_" + hex.EncodeToString(sum[:8])
	prefixLen := limit - len(suffix)
	if prefixLen <= 0 {
		return suffix[len(suffix)-limit:]
	}
	return id[:prefixLen] + suffix
}

func cacheCodexReasoningReplayFromCompleted(scope codexReasoningReplayScope, completedData []byte) {
	scope.persistent.RememberToolCall(completedData)
	if !scope.valid() {
		return
	}
	output := ojson.GetBytesNoCopy(completedData, "response.output")
	if !output.IsArray() {
		return
	}
	replayItems := make([][]byte, 0, len(output.Array()))
	callIDs := make([]string, 0)
	assistantFingerprint := ""
	for _, item := range output.Array() {
		switch strings.TrimSpace(item.Get("type").String()) {
		case "reasoning":
			replayItems = append(replayItems, []byte(item.Raw))
		case "function_call", "custom_tool_call":
			replayItems = append(replayItems, []byte(item.Raw))
			if callID := strings.TrimSpace(item.Get("call_id").String()); callID != "" {
				callIDs = append(callIDs, strings.Clone(callID))
			}
		case "message":
			if fingerprint := codexReplayAssistantMessageFingerprint(item); fingerprint != "" {
				assistantFingerprint = fingerprint
			}
		}
	}
	if len(replayItems) == 0 {
		return
	}

	hasher := sha256.New()
	_, _ = hasher.Write([]byte(scope.requestFingerprint))
	_, _ = hasher.Write([]byte("\x00assistant\x00" + assistantFingerprint))
	for _, callID := range callIDs {
		_, _ = hasher.Write([]byte("\x00call\x00" + callID))
	}
	for _, item := range replayItems {
		_, _ = hasher.Write([]byte("\x00item\x00"))
		_, _ = hasher.Write(item)
	}
	markerDoc := ojson.NewDoc([]byte(`{"type":"` + internalcache.CodexReasoningReplayTurnType + `"}`))
	_ = markerDoc.Set("id", hex.EncodeToString(hasher.Sum(nil)))
	if assistantFingerprint != "" {
		_ = markerDoc.Set("assistant_fingerprint", assistantFingerprint)
	}
	if scope.requestFingerprint != "" {
		_ = markerDoc.Set("request_fingerprint", scope.requestFingerprint)
	}
	for _, callID := range callIDs {
		_ = markerDoc.Set("call_ids.-1", callID)
	}
	items := make([][]byte, 0, len(replayItems)+1)
	items = append(items, markerDoc.Bytes())
	items = append(items, replayItems...)
	internalcache.AppendCodexReasoningReplayItemsBestEffort(context.Background(), scope.modelName, scope.sessionKey, items)
}

func clearCodexReasoningReplayOnInvalidSignature(ctx context.Context, scope codexReasoningReplayScope, statusCode int, body []byte) error {
	if !scope.valid() {
		return nil
	}
	code, _, ok := codexStatusErrorClassification(statusCode, body)
	if ok && code == "thinking_signature_invalid" {
		return internalcache.DeleteCodexReasoningReplayItemRequired(ctx, scope.modelName, scope.sessionKey)
	}
	return nil
}

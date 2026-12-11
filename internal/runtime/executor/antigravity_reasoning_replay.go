package executor

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// antigravityReplayLogKey returns a short, non-reversible tag for a replay
// identifier. Session keys and tool call IDs are never logged verbatim.
func antigravityReplayLogKey(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:8])
}

// antigravityCountClaudeToolProvenanceIDs reports how many reserved
// Claude-facing provenance IDs are still present in a Gemini-shaped payload.
func antigravityCountClaudeToolProvenanceIDs(payload []byte) int {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		contents = util.GetGJSONBytesNoCopy(payload, "contents")
	}
	return antigravityCountClaudeToolProvenanceIDsResult(contents)
}

func antigravityCountClaudeToolProvenanceIDsDoc(doc *ojson.Doc) int {
	if doc == nil {
		return 0
	}
	contents := doc.Get("request.contents")
	if !contents.IsArray() {
		contents = doc.Get("contents")
	}
	return antigravityCountClaudeToolProvenanceIDsResult(contents)
}

func antigravityCountClaudeToolProvenanceIDsResult(contents ojson.Result) int {
	count := 0
	if !contents.IsArray() {
		return 0
	}
	contents.ForEach(func(_, content ojson.Result) bool {
		parts := content.Get("parts")
		countPart := func(part ojson.Result) {
			for _, path := range []string{"functionCall.id", "functionResponse.id"} {
				if util.IsGeminiClaudeToolUseID(part.Get(path).String()) {
					count++
				}
			}
		}
		if parts.IsArray() {
			parts.ForEach(func(_, part ojson.Result) bool {
				countPart(part)
				return true
			})
		} else if parts.Type != ojson.Null {
			// Result.Array returns a non-array JSON value as one item.
			countPart(parts)
		}
		return true
	})
	return count
}

type antigravityReasoningReplayScope struct {
	modelName                   string
	sessionKey                  string
	cacheSnapshot               internalcache.AntigravityReasoningReplaySnapshot
	openAIChat                  bool
	recordCompactionContextHash bool
	agyRestored                 []antigravityAGYRestoredItem
	agyCapture                  bool
}

func (s antigravityReasoningReplayScope) valid() bool {
	return strings.TrimSpace(s.modelName) != "" && strings.TrimSpace(s.sessionKey) != ""
}

func antigravityFormatCarriesNativeThoughtSignatures(format sdktranslator.Format) bool {
	switch strings.ToLower(strings.TrimSpace(format.String())) {
	case sdktranslator.FormatGemini.String(),
		sdktranslator.FormatInteractions.String(),
		sdktranslator.FormatAntigravity.String():
		return true
	default:
		return false
	}
}

func antigravityRequestIsSymmetricForReasoningReplay(opts cliproxyexecutor.Options) bool {
	source := strings.TrimSpace(opts.SourceFormat.String())
	if source == "" {
		return false
	}
	if !antigravityFormatCarriesNativeThoughtSignatures(opts.SourceFormat) {
		return false
	}
	return antigravityFormatCarriesNativeThoughtSignatures(cliproxyexecutor.ResponseFormatOrSource(opts))
}

func antigravityReasoningReplayScopeFromPayload(modelName string, payload []byte) antigravityReasoningReplayScope {
	sessionID := antigravityReplaySessionIDFromPayload(payload)
	if sessionID == "" {
		sessionID = strings.TrimSpace(generateStableSessionID(payload))
	}
	if sessionID == "" {
		return antigravityReasoningReplayScope{}
	}
	return antigravityReasoningReplayScope{
		modelName:  strings.TrimSpace(modelName),
		sessionKey: "session:" + sessionID,
	}
}

func antigravityReasoningReplayScopeFromDoc(modelName string, doc *ojson.Doc) antigravityReasoningReplayScope {
	sessionID := antigravityReplaySessionIDFromDoc(doc)
	if sessionID == "" {
		sessionID = strings.TrimSpace(generateStableSessionIDDoc(doc))
	}
	if sessionID == "" {
		return antigravityReasoningReplayScope{}
	}
	return antigravityReasoningReplayScope{
		modelName:  strings.TrimSpace(modelName),
		sessionKey: "session:" + sessionID,
	}
}

func antigravityReasoningReplayScopeFromRequest(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, payload []byte) antigravityReasoningReplayScope {
	if antigravityRequestIsSymmetricForReasoningReplay(opts) && !antigravityPayloadHasClaudeToolProvenanceID(payload) {
		return antigravityReasoningReplayScope{}
	}
	// Prefer an explicit downstream session over a provider sessionId synthesized
	// from request text. This keeps identical prompts in separate client sessions
	// from sharing an opaque Gemini reasoning chain.
	scope := antigravityReasoningReplayScope{modelName: modelName}
	if sessionKey := antigravityPublicCompactionReplaySessionKeyFromContext(ctx); sessionKey != "" {
		scope.sessionKey = sessionKey
	} else if sessionKey := antigravityReasoningReplayClientSessionKey(ctx, req, opts); sessionKey != "" {
		scope.sessionKey = sessionKey
	} else if antigravityReplayHasForkIndicator(req, opts, payload, nil) {
		if sessionID := antigravityReplayExplicitPayloadSessionID(payload, req.Payload); sessionID != "" {
			scope.sessionKey = "session:" + sessionID
		}
	} else {
		scope = antigravityReasoningReplayScopeFromPayload(modelName, payload)
		if !scope.valid() {
			scope = antigravityReasoningReplayScopeFromPayload(modelName, req.Payload)
		}
	}
	return applyAntigravityReasoningReplayNamespaces(ctx, req, opts, scope)
}

func antigravityReasoningReplayScopeFromRequestDoc(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) antigravityReasoningReplayScope {
	if antigravityRequestIsSymmetricForReasoningReplay(opts) && !antigravityDocHasClaudeToolProvenanceID(doc) {
		return antigravityReasoningReplayScope{}
	}
	scope := antigravityReasoningReplayScope{modelName: modelName}
	if sessionKey := antigravityPublicCompactionReplaySessionKeyFromContext(ctx); sessionKey != "" {
		scope.sessionKey = sessionKey
	} else if sessionKey := antigravityReasoningReplayClientSessionKey(ctx, req, opts); sessionKey != "" {
		scope.sessionKey = sessionKey
	} else if antigravityReplayHasForkIndicator(req, opts, nil, doc) {
		if sessionID := antigravityReplayExplicitDocSessionID(doc, req.Payload); sessionID != "" {
			scope.sessionKey = "session:" + sessionID
		}
	} else {
		scope = antigravityReasoningReplayScopeFromDoc(modelName, doc)
		if !scope.valid() {
			scope = antigravityReasoningReplayScopeFromPayload(modelName, req.Payload)
		}
	}
	return applyAntigravityReasoningReplayNamespaces(ctx, req, opts, scope)
}

func applyAntigravityReasoningReplayNamespaces(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, scope antigravityReasoningReplayScope) antigravityReasoningReplayScope {
	scope.openAIChat = opts.SourceFormat.String() == "openai"
	if !scope.valid() {
		return scope
	}
	// Only trusted execution metadata can namespace the ledger. Never read a
	// caller identity from request JSON or downstream credential headers here.
	callerScope := metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if callerScope == "" {
		callerScope = metadataString(req.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	}
	if callerScope == "" {
		callerScope = session.CallerScope(helps.APIKeyFromContext(ctx))
	}
	if callerScope != "" {
		sum := sha256.Sum256([]byte(callerScope))
		scope.sessionKey = "caller:" + hex.EncodeToString(sum[:]) + ":" + scope.sessionKey
	}
	if sigScope, ok := internalcache.SignatureCacheScope(ctx); ok && sigScope != "" {
		sum := sha256.Sum256([]byte(sigScope))
		scope.sessionKey = "auth:" + hex.EncodeToString(sum[:]) + ":" + scope.sessionKey
	}
	return scope
}

func antigravitySessionHeaderValue(headers http.Header, names ...string) string {
	if headers == nil {
		return ""
	}
	for _, name := range names {
		if value := strings.TrimSpace(headers.Get(name)); value != "" {
			return value
		}
		for key, values := range headers {
			if strings.EqualFold(key, name) {
				for _, v := range values {
					if trimmed := strings.TrimSpace(v); trimmed != "" {
						return trimmed
					}
				}
			}
		}
	}
	return ""
}

func antigravityReasoningReplayClientSessionKey(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) string {
	payloads := antigravityReplayRawPayloads(opts.OriginalRequest, req.Payload)
	for _, raw := range payloads {
		if scope, ok := helps.ClaudeCodeExecutionScope(ctx, raw, opts.Headers); ok {
			if strings.HasSuffix(scope, ":agent:"+helps.ClaudeCodeMainAgentID) {
				if agentID := antigravityReplayClaudeBodyAgentID(raw); agentID != "" {
					scope = strings.TrimSuffix(scope, helps.ClaudeCodeMainAgentID) + agentID
				}
			}
			if lane := antigravityClaudeReplaySystemLane(raw); lane != "" {
				return scope + ":context:" + lane
			}
			return scope
		}
	}
	canonicalID := antigravityCanonicalSessionMetadata(opts.Metadata, req.Metadata)
	if value := antigravitySessionHeaderValue(opts.Headers, "Session-Id", "Session_id"); value != "" {
		if key := antigravityCodexQualifiedSessionKey(opts.Headers, payloads, canonicalID, value); key != "" {
			return key
		}
		return "responses:" + value
	}
	for _, raw := range payloads {
		if len(raw) == 0 {
			continue
		}
		for _, path := range []string{"session_id", "metadata.session_id"} {
			if value := strings.TrimSpace(ojson.GetBytesNoCopy(raw, path).String()); value != "" {
				effectiveID := canonicalID
				if effectiveID == "" || antigravityIsLowPriorityCanonicalSession(effectiveID) {
					if info, ok := antigravityExtractReplaySessionInfo(opts.Headers, payloads, nil, nil); ok {
						effectiveID = info.SessionID
					}
				}
				baseSessionID := session.BoundSessionIdentity("session:" + value)
				if effectiveID != "" && effectiveID != baseSessionID && !antigravityIsLowPriorityCanonicalSession(effectiveID) {
					if key := antigravityFormatCanonicalReplaySessionKey(effectiveID); key != "" {
						return key
					}
				}
				if agentID := antigravityReplayBodyAgentID(opts.Headers, raw); agentID != "" {
					return session.BoundSessionIdentity("session:" + strings.Clone(value) + ":agent:" + agentID)
				}
				return "responses:" + strings.Clone(value)
			}
		}
	}
	// Prefer reconciled canonical or ingress-extracted session identities (including
	// body subagent/task/thread/conversation and LCP identities), while keeping
	// ExecutionSessionMetadataKey ahead of prompt_cache_key and derived identities.
	resolvedID := canonicalID
	if resolvedID == "" {
		if info, ok := antigravityExtractReplaySessionInfo(opts.Headers, payloads, opts.Metadata, req.Metadata); ok {
			resolvedID = info.SessionID
		}
	}
	if resolvedID != "" && !antigravityIsLowPriorityCanonicalSession(resolvedID) {
		if key := antigravityFormatCanonicalReplaySessionKey(resolvedID); key != "" {
			return key
		}
	}
	if value := metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if value := metadataString(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey); value != "" {
		return "execution:" + value
	}
	if strings.HasPrefix(resolvedID, "execution:") || strings.HasPrefix(resolvedID, "pck:") {
		if key := antigravityFormatCanonicalReplaySessionKey(resolvedID); key != "" {
			return key
		}
	}
	for _, raw := range payloads {
		if len(raw) == 0 {
			continue
		}
		if value := strings.TrimSpace(ojson.GetBytesNoCopy(raw, "prompt_cache_key").String()); value != "" {
			return "prompt-cache:" + strings.Clone(value)
		}
	}
	if strings.HasPrefix(resolvedID, "derived:") {
		if key := antigravityFormatCanonicalReplaySessionKey(resolvedID); key != "" {
			return key
		}
	}
	if value := helps.DerivedSessionID(opts.Metadata, req.Metadata); value != "" {
		return "derived:" + value
	}
	return ""
}

func antigravityReplayRawPayloads(originalReq, reqPayload []byte) [][]byte {
	payloads := make([][]byte, 0, 2)
	if len(originalReq) > 0 {
		payloads = append(payloads, originalReq)
	}
	if len(reqPayload) > 0 && !antigravitySameByteSlice(originalReq, reqPayload) {
		payloads = append(payloads, reqPayload)
	}
	if len(payloads) == 0 {
		payloads = append(payloads, nil)
	}
	return payloads
}

func antigravityCanonicalSessionMetadata(metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if value := metadataString(metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey); value != "" {
			return value
		}
	}
	return ""
}

func antigravityIsLowPriorityCanonicalSession(id string) bool {
	return strings.HasPrefix(id, "pck:") ||
		strings.HasPrefix(id, "execution:") ||
		strings.HasPrefix(id, "user:") ||
		strings.HasPrefix(id, "derived:")
}

func antigravityFormatCanonicalReplaySessionKey(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "user:") {
		return ""
	}
	if value, ok := strings.CutPrefix(id, "session:"); ok {
		if value = strings.TrimSpace(value); value != "" {
			return "session:" + value
		}
		return ""
	}
	if value, ok := strings.CutPrefix(id, "pck:"); ok {
		if value = strings.TrimSpace(value); value != "" {
			return "prompt-cache:" + value
		}
		return ""
	}
	if value, ok := strings.CutPrefix(id, "execution:"); ok {
		if value = strings.TrimSpace(value); value != "" {
			return "execution:" + value
		}
		return ""
	}
	if value, ok := strings.CutPrefix(id, "derived:"); ok {
		if value = strings.TrimSpace(value); value != "" {
			return "derived:" + value
		}
		return ""
	}
	return "client:" + id
}

func antigravityReplayBodyAgentID(headers http.Header, raw []byte) string {
	if len(raw) > 0 {
		for _, path := range []string{"metadata.agent_id", "metadata.subagent_id"} {
			if agentID := session.NormalizeExplicitID(ojson.GetBytesNoCopy(raw, path).String()); agentID != "" && agentID != helps.ClaudeCodeMainAgentID {
				return agentID
			}
		}
	}
	if headers != nil {
		for _, name := range []string{"X-Claude-Code-Agent-Id", "x-agent-id"} {
			if agentID := session.NormalizeExplicitID(antigravitySessionHeaderValue(headers, name)); agentID != "" && agentID != helps.ClaudeCodeMainAgentID {
				return agentID
			}
		}
	}
	if len(raw) > 0 && ojson.GetBytesNoCopy(raw, "request").Exists() && !ojson.GetBytesNoCopy(raw, "contents").Exists() {
		for _, path := range []string{"request.metadata.agent_id", "request.metadata.subagent_id"} {
			if agentID := session.NormalizeExplicitID(ojson.GetBytesNoCopy(raw, path).String()); agentID != "" && agentID != helps.ClaudeCodeMainAgentID {
				return agentID
			}
		}
	}
	return ""
}

func antigravityReplayClaudeBodyAgentID(raw []byte) string {
	if agentID := antigravityReplayBodyAgentID(nil, raw); agentID != "" {
		return agentID
	}
	if _, _, agentID := session.ClaudeMetadataIdentities(raw); agentID != "" && agentID != helps.ClaudeCodeMainAgentID {
		return agentID
	}
	return ""
}

func antigravityCodexQualifiedSessionKey(headers http.Header, payloads [][]byte, canonicalID, sessionHeaderValue string) string {
	baseCodexID := session.BoundSessionIdentity("codex:" + sessionHeaderValue)
	if canonicalID != "" {
		if strings.HasPrefix(canonicalID, "codex:") && canonicalID != baseCodexID {
			return "client:" + canonicalID
		}
		return ""
	}
	if !antigravityHasCodexSessionQualifier(headers, payloads) {
		return ""
	}
	if info, ok := antigravityExtractReplaySessionInfo(headers, payloads, nil, nil); ok &&
		strings.HasPrefix(info.SessionID, "codex:") && info.SessionID != baseCodexID {
		return "client:" + info.SessionID
	}
	return ""
}

func antigravityHasCodexSessionQualifier(headers http.Header, payloads [][]byte) bool {
	if antigravitySessionHeaderValue(
		headers,
		"Thread-Id",
		"Thread_id",
		"X-Codex-Turn-Metadata",
		"X-Openai-Subagent",
		"X-Codex-Parent-Thread-Id",
	) != "" {
		return true
	}
	for _, raw := range payloads {
		if len(raw) == 0 {
			continue
		}
		for _, path := range []string{
			"thread_id", "threadId", "metadata.thread_id",
			"request.thread_id", "request.threadId", "request.metadata.thread_id",
			"forked_from_thread_id", "forked_from_id",
			"metadata.forked_from_thread_id", "metadata.forked_from_id",
			"extra_body.forked_from_thread_id", "extra_body.forked_from_id",
			"request.metadata.forked_from_thread_id", "request.metadata.forked_from_id",
			"request.extra_body.forked_from_thread_id", "request.extra_body.forked_from_id",
		} {
			if strings.TrimSpace(ojson.GetBytesNoCopy(raw, path).String()) != "" {
				return true
			}
		}
	}
	return false
}

func antigravityExtractReplaySessionInfo(headers http.Header, payloads [][]byte, optsMeta, reqMeta map[string]any) (session.SessionInfo, bool) {
	for _, raw := range payloads {
		if info, ok := session.ExtractSessionInfo(headers, raw, nil); ok && info.SessionID != "" {
			return info, true
		}
	}
	for _, meta := range []map[string]any{optsMeta, reqMeta} {
		if len(meta) == 0 {
			continue
		}
		if info, ok := session.ExtractSessionInfo(nil, nil, meta); ok && info.SessionID != "" {
			return info, true
		}
	}
	return session.SessionInfo{}, false
}

func antigravitySameByteSlice(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0] || bytes.Equal(a, b)
}

var antigravityReplayForkIndicatorPaths = []string{
	"forked_from_thread_id", "forked_from_id",
	"forkSource.sessionId", "fork_source.session_id",
	"previousSessionId", "previous_session_id",
	"metadata.forked_from_thread_id", "metadata.forked_from_id",
	"metadata.forkSource.sessionId", "metadata.fork_source.session_id",
	"metadata.previousSessionId", "metadata.previous_session_id",
	"extra_body.forked_from_thread_id", "extra_body.forked_from_id",
	"extra_body.forkSource.sessionId", "extra_body.fork_source.session_id",
	"extra_body.previousSessionId", "extra_body.previous_session_id",
}

func antigravityReplayHasForkIndicator(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, payload []byte, doc *ojson.Doc) bool {
	for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
		if metadata != nil {
			if isFork, _ := metadata[cliproxyexecutor.IsForkMetadataKey].(bool); isFork {
				return true
			}
		}
	}
	if doc != nil && antigravityDocHasForkIndicator(doc) {
		return true
	}
	for _, raw := range antigravityReplayRawPayloads(opts.OriginalRequest, req.Payload) {
		if antigravityBytesHasForkIndicator(raw) {
			return true
		}
	}
	if len(payload) > 0 && !antigravitySameByteSlice(payload, opts.OriginalRequest) && !antigravitySameByteSlice(payload, req.Payload) {
		if antigravityBytesHasForkIndicator(payload) {
			return true
		}
	}
	return false
}

func antigravityBytesHasForkIndicator(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	hasNestedReq := ojson.GetBytesNoCopy(raw, "request").Exists() && !ojson.GetBytesNoCopy(raw, "contents").Exists()
	for _, path := range antigravityReplayForkIndicatorPaths {
		if session.NormalizeExplicitID(ojson.GetBytesNoCopy(raw, path).String()) != "" {
			return true
		}
		if hasNestedReq && session.NormalizeExplicitID(ojson.GetBytesNoCopy(raw, "request."+path).String()) != "" {
			return true
		}
	}
	return false
}

func antigravityDocHasForkIndicator(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	hasNestedReq := doc.Get("request").Exists() && !doc.Get("contents").Exists()
	for _, path := range antigravityReplayForkIndicatorPaths {
		if session.NormalizeExplicitID(doc.Get(path).String()) != "" {
			return true
		}
		if hasNestedReq && session.NormalizeExplicitID(doc.Get("request."+path).String()) != "" {
			return true
		}
	}
	return false
}

func antigravityReplayExplicitPayloadSessionID(payload, reqPayload []byte) string {
	if sessionID := antigravityReplaySessionIDFromPayload(payload); sessionID != "" {
		return sessionID
	}
	return antigravityReplaySessionIDFromPayload(reqPayload)
}

func antigravityReplayExplicitDocSessionID(doc *ojson.Doc, reqPayload []byte) string {
	if sessionID := antigravityReplaySessionIDFromDoc(doc); sessionID != "" {
		return sessionID
	}
	return antigravityReplaySessionIDFromPayload(reqPayload)
}

func antigravityClaudeReplaySystemLane(payload []byte) string {
	system := util.GetGJSONBytesNoCopy(payload, "system")
	if !system.Exists() {
		return ""
	}
	var value any
	if errUnmarshal := json.Unmarshal([]byte(system.Raw), &value); errUnmarshal != nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		if util.IsClaudeCodeAttributionSystemText(typed) {
			return ""
		}
	case []any:
		filtered := make([]any, 0, len(typed))
		removed := false
		for _, child := range typed {
			if antigravityClaudeReplayIsAttributionBlock(child) {
				removed = true
				continue
			}
			filtered = append(filtered, antigravityClaudeReplayNormalizeSystem(child))
		}
		if removed && len(filtered) == 0 {
			return ""
		}
		value = filtered
	default:
		value = antigravityClaudeReplayNormalizeSystem(value)
	}
	normalized, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return ""
	}
	sum := sha256.Sum256(normalized)
	return fmt.Sprintf("%x", sum[:16])
}

func antigravityClaudeReplayIsAttributionBlock(value any) bool {
	block, ok := value.(map[string]any)
	if !ok {
		return false
	}
	blockType, okType := block["type"].(string)
	if !okType || blockType != "text" {
		return false
	}
	text, okText := block["text"].(string)
	return okText && util.IsClaudeCodeAttributionSystemText(text)
}

func antigravityClaudeReplayNormalizeSystem(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, child := range typed {
			if strings.EqualFold(strings.TrimSpace(key), "cache_control") {
				continue
			}
			normalized[key] = antigravityClaudeReplayNormalizeSystem(child)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = antigravityClaudeReplayNormalizeSystem(child)
		}
		return normalized
	default:
		return value
	}
}

func antigravityReplaySessionIDFromPayload(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	for _, path := range []string{"sessionId", "session_id", "request.sessionId", "request.session_id"} {
		if id := strings.TrimSpace(ojson.GetBytesNoCopy(payload, path).String()); id != "" {
			return strings.Clone(id)
		}
	}
	return ""
}

func antigravityReplaySessionIDFromDoc(doc *ojson.Doc) string {
	if doc == nil {
		return ""
	}
	for _, path := range []string{"sessionId", "session_id", "request.sessionId", "request.session_id"} {
		if id := strings.TrimSpace(doc.Get(path).String()); id != "" {
			return strings.Clone(id)
		}
	}
	return ""
}

func antigravityReasoningReplayResolveContentIndex(payload []byte, cached int) int {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return cached
	}
	arr := contents.Array()
	if cached >= 0 && cached < len(arr) {
		return cached
	}
	return -1
}

// logAntigravityReasoningReplayDegraded reports that a replay-state operation
// failed and the request continued without it. A Home that predates the CAS
// command fails every call, and the Home client already warns once about that,
// so those are logged at debug level to avoid one warning per request.
func logAntigravityReasoningReplayDegraded(scope antigravityReasoningReplayScope, stage string, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, homekv.ErrCompareAndSwapUnsupported) {
		log.Debugf("antigravity executor: reasoning replay %s unavailable on this Home (session=%s): %v",
			stage, antigravityReplayLogKey(scope.sessionKey), err)
		return
	}
	log.Warnf("antigravity executor: reasoning replay %s failed; continuing without replay (session=%s): %v",
		stage, antigravityReplayLogKey(scope.sessionKey), err)
}

func prepareAntigravityGeminiReasoningReplayPayload(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, payload []byte) ([]byte, antigravityReasoningReplayScope, error) {
	if !antigravityUsesReasoningReplayCache(modelName) {
		return payload, antigravityReasoningReplayScope{}, nil
	}
	doc := ojson.NewDoc(payload)
	scope, changed, err := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, modelName, req, opts, doc)
	if err != nil || !changed {
		return payload, scope, err
	}
	return doc.Bytes(), scope, nil
}

func antigravityJSONPayloadHasTerminalEvent(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	switch ojson.GetBytesNoCopy(payload, "type").String() {
	case "response.completed", "response.incomplete", "response.done", "message_stop":
		return true
	}
	if ojson.GetBytesNoCopy(payload, "event_type").String() == "interaction.completed" {
		return true
	}
	if helps.HasTerminalAntigravityFinishReason(payload) {
		return true
	}
	for _, path := range []string{
		"choices.0.finish_reason",
		"response.choices.0.finish_reason",
	} {
		if finishReason := ojson.GetBytesNoCopy(payload, path); finishReason.Exists() && helps.IsTerminalAntigravityFinishReason(finishReason.String()) {
			return true
		}
	}
	return false
}

// antigravityStreamChunksHaveTerminalCommitEvent reports whether translated SSE
// chunks carry a client-visible terminal completion/truncation event before
// which accumulated reasoning replay items must be committed to KV.
func antigravityStreamChunksHaveTerminalCommitEvent(chunks [][]byte) bool {
	for _, chunk := range chunks {
		if trimmedChunk := bytes.TrimSpace(chunk); len(trimmedChunk) > 0 && trimmedChunk[0] == '{' {
			if antigravityJSONPayloadHasTerminalEvent(trimmedChunk) {
				return true
			}
		}
		for _, line := range bytes.Split(chunk, []byte("\n")) {
			payload := helps.JSONPayload(line)
			if len(payload) == 0 {
				continue
			}
			if antigravityJSONPayloadHasTerminalEvent(payload) {
				return true
			}
		}
	}
	return false
}

func antigravityStreamChunksHaveTerminalDeliveryTailEvent(chunks [][]byte) bool {
	for _, chunk := range chunks {
		for _, cLine := range bytes.Split(chunk, []byte("\n")) {
			trimmed := bytes.TrimSpace(cLine)
			if bytes.Equal(trimmed, []byte("data: [DONE]")) || bytes.Equal(trimmed, []byte("[DONE]")) {
				return true
			}
			payload := helps.JSONPayload(cLine)
			if len(payload) == 0 {
				continue
			}
			if ojson.GetBytesNoCopy(payload, "type").String() == "message_delta" {
				if stopReason := ojson.GetBytesNoCopy(payload, "delta.stop_reason"); stopReason.Exists() && strings.TrimSpace(stopReason.String()) != "" {
					return true
				}
			}
		}
	}
	return false
}

func isGeminiCountTokensAction(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	if req.Metadata != nil {
		if action, _ := req.Metadata["action"].(string); strings.EqualFold(strings.TrimSpace(action), "countTokens") {
			return true
		}
	}
	if opts.Metadata != nil {
		if action, _ := opts.Metadata["action"].(string); strings.EqualFold(strings.TrimSpace(action), "countTokens") {
			return true
		}
	}
	return false
}

func prepareGeminiTopLevelReasoningReplayPayloadDoc(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) (antigravityReasoningReplayScope, []byte, bool, error) {
	return prepareGeminiTopLevelReasoningReplayPayloadDocWithMode(ctx, modelName, req, opts, doc, isGeminiCountTokensAction(req, opts))
}

func prepareGeminiTopLevelCountTokensReasoningReplayPayloadDoc(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) (bool, error) {
	_, _, changed, err := prepareGeminiTopLevelReasoningReplayPayloadDocWithMode(ctx, modelName, req, opts, doc, true)
	return changed, err
}

func prepareGeminiTopLevelReasoningReplayPayloadDocWithMode(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc, countTokens bool) (antigravityReasoningReplayScope, []byte, bool, error) {
	if doc == nil || !antigravityUsesReasoningReplayCache(modelName) {
		return antigravityReasoningReplayScope{}, nil, false, nil
	}
	reserveOnMiss := !countTokens
	if doc.Get("request.contents").Exists() {
		scope, changed, err := prepareAntigravityGeminiReasoningReplayPayloadDocWithOptions(ctx, modelName, req, opts, doc, true, countTokens)
		var replayRequestPayload []byte
		if reserveOnMiss && scope.valid() {
			replayRequestPayload, _ = antigravityReplayRequestEnvelopeFromDoc(doc)
		}
		return scope, replayRequestPayload, changed, err
	}
	if !doc.Get("contents").Exists() {
		return antigravityReasoningReplayScope{}, nil, false, nil
	}
	wrappedBytes, ok := antigravityReplayRequestEnvelopeFromDoc(doc)
	if !ok {
		return antigravityReasoningReplayScope{}, nil, false, nil
	}
	wrappedDoc := ojson.NewDoc(wrappedBytes)
	for _, key := range []string{"sessionId", "session_id"} {
		if val := doc.Get(key); val.Exists() {
			_ = wrappedDoc.SetRawBytes(key, []byte(val.Raw))
		}
	}
	scope, changed, err := prepareAntigravityGeminiReasoningReplayPayloadDocWithOptions(ctx, modelName, req, opts, wrappedDoc, false, countTokens)
	if err != nil {
		return scope, nil, false, err
	}
	if changed {
		if updatedContents := wrappedDoc.Get("request.contents"); updatedContents.Exists() {
			_ = doc.SetRawBytes("contents", []byte(updatedContents.Raw))
		}
	}
	var replayRequestPayload []byte
	if reserveOnMiss && scope.valid() {
		replayRequestPayload, _ = antigravityReplayRequestEnvelopeFromDoc(doc)
	}
	return scope, replayRequestPayload, changed, nil
}

func prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) (antigravityReasoningReplayScope, bool, error) {
	scope, changed, err := prepareAntigravityGeminiReasoningReplayPayloadDocWithMode(ctx, modelName, req, opts, doc, true, isGeminiCountTokensAction(req, opts), false, false)
	if opts.SourceFormat == sdktranslator.FormatOpenAIResponse {
		scope.recordCompactionContextHash = true
	}
	return scope, changed, err
}

func prepareAntigravityGeminiCountTokensReasoningReplayPayloadDoc(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) (bool, error) {
	_, changed, err := prepareAntigravityGeminiReasoningReplayPayloadDocWithMode(ctx, modelName, req, opts, doc, true, true, true, false)
	return changed, err
}

// prepareAntigravityGeminiCompactionReasoningReplayPayloadDoc performs a
// read-only replay lookup for compaction summary requests so historical tool
// signatures stay intact without reserving or mutating the session ledger.
func prepareAntigravityGeminiCompactionReasoningReplayPayloadDoc(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) (bool, error) {
	_, changed, err := prepareAntigravityGeminiReasoningReplayPayloadDocWithMode(ctx, modelName, req, opts, doc, true, false, true, true)
	return changed, err
}

func prepareAntigravityGeminiReasoningReplayPayloadDocWithOptions(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc, normalizeFunctionResponseRoles, countTokens bool) (antigravityReasoningReplayScope, bool, error) {
	return prepareAntigravityGeminiReasoningReplayPayloadDocWithMode(ctx, modelName, req, opts, doc, normalizeFunctionResponseRoles, countTokens, countTokens, false)
}

func prepareAntigravityGeminiReasoningReplayPayloadDocWithMode(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc, normalizeFunctionResponseRoles, countTokens, readOnly, compactionLookup bool) (antigravityReasoningReplayScope, bool, error) {
	reserveOnMiss := !countTokens && !readOnly
	if doc == nil || !antigravityUsesReasoningReplayCache(modelName) {
		return antigravityReasoningReplayScope{}, false, nil
	}
	originalContentsRaw := doc.Get("request.contents").Raw
	scope, replayApplied, errReplay := applyAntigravityReasoningReplayCacheDocWithOptions(ctx, modelName, req, opts, doc, reserveOnMiss, compactionLookup)
	changed := replayApplied
	if errReplay != nil {
		logAntigravityReasoningReplayDegraded(scope, "read", errReplay)
		if originalContentsRaw != "" && doc.Get("request.contents").Raw != originalContentsRaw {
			_ = doc.SetRawBytes("request.contents", []byte(originalContentsRaw))
		}
		changed = false
		replayApplied = false
	}
	if normalizeFunctionResponseRoles && normalizeAntigravityGeminiFunctionResponseRolesDoc(doc) {
		changed = true
	}
	if antigravityDocHasClaudeToolProvenanceID(doc) {
		contents := doc.Get("request.contents")
		if contents.IsArray() {
			wrapped := []byte(`{"request":{"contents":` + contents.Raw + `}}`)
			degradedPayload, degradedCount := degradeAntigravityClaudeToolProvenanceIDs(wrapped)
			log.Warnf("antigravity executor: replay state missing for %d tool ID(s); rewriting them to synthetic IDs and continuing without reasoning replay for those calls", degradedCount)
			updatedContents := util.GetGJSONBytesNoCopy(degradedPayload, "request.contents")
			if updatedContents.IsArray() && updatedContents.Raw != contents.Raw {
				if doc.SetRawBytes("request.contents", []byte(updatedContents.Raw)) == nil {
					changed = true
				}
			}
			if normalizeFunctionResponseRoles && normalizeAntigravityGeminiFunctionResponseRolesDoc(doc) {
				changed = true
			}
		}
	}
	if antigravityRepairUnsignedFirstFunctionCallsDoc(doc) {
		changed = true
	}
	// models.countTokens is a stateless tokenizer that accepts arbitrary Content
	// fragments (such as an isolated functionResponse turn for budget estimation)
	// without requiring paired multi-turn history. When nothing mutated contents,
	// skip wrapping and pairing validation altogether; when replay or normalization
	// mutated contents, still validate and restore original contents on mismatch.
	if countTokens && !changed {
		return scope, false, nil
	}
	currentContentsRaw := doc.Get("request.contents").Raw
	currentWrapped := []byte(`{}`)
	if currentContentsRaw != "" {
		currentWrapped = []byte(`{"request":{"contents":` + currentContentsRaw + `}}`)
	}
	if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(currentWrapped); errPairing != nil {
		if countTokens {
			if originalContentsRaw != "" && doc.Get("request.contents").Raw != originalContentsRaw {
				_ = doc.SetRawBytes("request.contents", []byte(originalContentsRaw))
			}
			return scope, false, nil
		}
		origWrapped := []byte(`{}`)
		if originalContentsRaw != "" {
			origWrapped = []byte(`{"request":{"contents":` + originalContentsRaw + `}}`)
		}
		originalPairingValid := internalsignature.ValidateGeminiFunctionCallPairing(origWrapped) == nil
		if replayApplied && originalPairingValid {
			if scope.valid() && reserveOnMiss {
				if nextSnapshot, deleted, errDelete := internalcache.DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(ctx, scope.modelName, scope.sessionKey, scope.cacheSnapshot); errDelete != nil {
					logAntigravityReasoningReplayDegraded(scope, "invalidate", errDelete)
				} else if deleted {
					scope.cacheSnapshot = nextSnapshot
				}
			}
			log.Warnf("antigravity executor: reasoning replay broke Gemini function call pairing (%v); degrading to original payload", errPairing)
			if originalContentsRaw != "" {
				_ = doc.SetRawBytes("request.contents", []byte(originalContentsRaw))
			}
			return scope, false, nil
		}
		if originalContentsRaw != "" && doc.Get("request.contents").Raw != originalContentsRaw {
			_ = doc.SetRawBytes("request.contents", []byte(originalContentsRaw))
		}
		return scope, false, statusErr{code: http.StatusBadRequest, msg: fmt.Sprintf("antigravity executor: invalid Gemini function call history: %v", errPairing)}
	}
	return scope, changed, nil
}

func clearAntigravityReasoningReplayOnInvalidSignature(ctx context.Context, scope antigravityReasoningReplayScope, statusCode int, body []byte) error {
	if !scope.valid() {
		return nil
	}
	if statusCode != http.StatusBadRequest {
		return nil
	}
	bodyText := strings.ToLower(string(body))
	if !strings.Contains(bodyText, "thoughtsignature") && !strings.Contains(bodyText, "thought_signature") && !strings.Contains(bodyText, "signature") {
		return nil
	}
	_, errDelete := internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(ctx, scope.modelName, scope.sessionKey, scope.cacheSnapshot)
	return errDelete
}

func applyAntigravityReasoningReplayCache(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, payload []byte) ([]byte, antigravityReasoningReplayScope, bool, error) {
	doc := ojson.NewDoc(payload)
	scope, changed, err := applyAntigravityReasoningReplayCacheDoc(ctx, modelName, req, opts, doc)
	if err != nil || !changed {
		return payload, scope, false, err
	}
	return doc.Bytes(), scope, true, nil
}

func applyAntigravityReasoningReplayCacheDoc(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) (antigravityReasoningReplayScope, bool, error) {
	return applyAntigravityReasoningReplayCacheDocWithMode(ctx, modelName, req, opts, doc, true)
}

func applyAntigravityReasoningReplayCacheDocWithMode(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc, reserveOnMiss bool) (antigravityReasoningReplayScope, bool, error) {
	return applyAntigravityReasoningReplayCacheDocWithOptions(ctx, modelName, req, opts, doc, reserveOnMiss, false)
}

func applyAntigravityReasoningReplayCacheDocWithOptions(ctx context.Context, modelName string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc, reserveOnMiss, compactionLookup bool) (antigravityReasoningReplayScope, bool, error) {
	if doc == nil {
		return antigravityReasoningReplayScope{}, false, nil
	}
	scope := antigravityReasoningReplayScopeFromRequestDoc(ctx, modelName, req, opts, doc)
	_, scope.agyCapture = ctx.Value(antigravityAGYAggregateReplayKey{}).(string)
	if !scope.valid() {
		return scope, false, nil
	}
	var (
		items    [][]byte
		snapshot internalcache.AntigravityReasoningReplaySnapshot
		ok       bool
		err      error
	)
	if reserveOnMiss {
		items, snapshot, ok, err = internalcache.GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, scope.modelName, scope.sessionKey)
	} else {
		items, snapshot, ok, err = internalcache.PeekAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, scope.modelName, scope.sessionKey)
	}
	scope.cacheSnapshot = snapshot
	reservedBefore := antigravityCountClaudeToolProvenanceIDsDoc(doc)
	if err != nil || !ok || len(items) == 0 {
		if reservedBefore > 0 {
			log.Debugf("antigravity replay: ledger miss with %d reserved tool provenance ID(s) present (session=%s found=%t)",
				reservedBefore, antigravityReplayLogKey(scope.sessionKey), ok)
		}
		return scope, false, err
	}
	var toolSchemas map[string]any
	if opts.SourceFormat.String() == "claude" {
		toolSchemas = antigravityReplayToolSchemasFromRequests(opts.OriginalRequest, req.Payload)
	}
	schemas := antigravityAGYReplaySchemas{}
	if opts.SourceFormat.String() == "claude" {
		schemas = antigravityAGYReplaySchemas{originalRequest: opts.OriginalRequest, translatedRequest: req.Payload}
	}
	projected, changed := applyAntigravityAGYReplayPassesDocWithSchemas(ctx, doc, items, toolSchemas, compactionLookup, schemas)
	scope.agyRestored = projected
	if reservedBefore > 0 {
		log.Debugf("antigravity replay: ledger items=%d reserved before=%d after=%d applied=%t (session=%s)",
			len(items), reservedBefore, antigravityCountClaudeToolProvenanceIDsDoc(doc), changed,
			antigravityReplayLogKey(scope.sessionKey))
	}
	return scope, changed || len(projected) != 0, nil
}

const antigravityAGYAggregateCall = internalcache.AntigravityAGYAggregateCallItem

type antigravityAGYAggregateReplayKey struct{}

type antigravityAGYRestoredItem struct {
	raw      []byte
	location antigravityReplayPartKey
}

// The strict ledger binds a call to its visible text and tool prefix within
// the assistant turn. Consecutive text fragments are one logical text run;
// hidden thoughts and detached carriers do not consume positions. This is
// independent of upstream frame boundaries and caller part indexes.
type antigravityAGYReplayLayout struct {
	prefix  [sha256.Size]byte
	text    hash.Hash
	invalid bool
	// projected says the calls this layout reads are already the caller's
	// downstream calls. The observe side reads upstream wrappers and projects
	// them once; the match side reads the caller's history, which is already
	// projected, and must not project again: a downstream tool that is itself
	// named call_mcp_tool would be unwrapped a second time, or declared invalid
	// when its own arguments have no capitalized ToolName.
	projected bool
}

func (l antigravityAGYReplayLayout) clone() antigravityAGYReplayLayout {
	if l.text == nil {
		return l
	}
	cloner, ok := l.text.(hash.Cloner)
	l.text = nil
	if !ok {
		l.invalid = true
		return l
	}
	cloned, err := cloner.Clone()
	if err != nil {
		l.invalid = true
		return l
	}
	l.text = cloned
	return l
}

func (l *antigravityAGYReplayLayout) observeNonCall(part ojson.Result) {
	if l.invalid {
		return
	}
	if antigravityPartHasFunctionResponse(part) || antigravityReplayPartHasNonTextOutput(part) {
		l.invalid = true
		return
	}
	if text := part.Get("text"); text.Type == ojson.String && !part.Get("thought").Bool() && text.String() != "" {
		if l.text == nil {
			l.text = sha256.New()
		}
		_, _ = io.WriteString(l.text, text.String())
	}
}

func (l *antigravityAGYReplayLayout) call(fc ojson.Result) string {
	if l.invalid {
		return ""
	}
	name, args := fc.Get("name").String(), fc.Get("args").Raw
	if name == "call_mcp_tool" && !l.projected {
		var ok bool
		name, args, ok = helps.AntigravityAGYReplayProjection(fc)
		if !ok {
			l.invalid = true
			return ""
		}
	} else if args == "" {
		args = "{}"
	}
	if name == "" || !ojson.Parse(args).IsObject() {
		l.invalid = true
		return ""
	}
	id := fc.Get("id").String()
	if !util.IsGeminiClaudeToolUseID(id) {
		id = util.GeminiClaudeToolUseID(id, name, args)
	}
	if id == "" {
		l.invalid = true
		return ""
	}
	if l.text != nil {
		l.extend('t', l.text.Sum(nil))
		l.text = nil
	}
	anchor := hex.EncodeToString(l.prefix[:])
	argHash := sha256.Sum256(antigravityCanonicalReplayJSON([]byte(args)))
	// id and name are written with a typed delimiter via fmt's quoted string
	// representation. Only the digest is retained in the scoped ledger.
	l.extend('c', []byte(fmt.Sprintf("%q:%q:%x", id, name, argHash)))
	return anchor
}

func (l *antigravityAGYReplayLayout) extend(kind byte, value []byte) {
	h := sha256.New()
	_, _ = h.Write(l.prefix[:])
	_, _ = h.Write([]byte{kind})
	_, _ = h.Write(value)
	h.Sum(l.prefix[:0])
}

func antigravityAGYReplayLayoutAnchors(index *antigravityReplayRequestIndex, contentIndex int) map[int]string {
	if contentIndex < 0 || contentIndex >= len(index.contents) {
		return nil
	}
	// This index is the caller's request, so its calls are already projected.
	layout := antigravityAGYReplayLayout{projected: true}
	anchors := make(map[int]string)
	for i, part := range index.contents[contentIndex].parts {
		if fc, ok := antigravityPartFunctionCall(part); ok {
			anchors[i] = layout.call(fc)
		} else {
			layout.observeNonCall(part)
		}
	}
	return anchors
}

// antigravityAGYReplaySchemas carries the caller's original request and the
// translated request the response translator cleaned tool arguments against.
// The strict match applies the same cleaning, so a follow-up is compared to
// what the caller actually saw.
type antigravityAGYReplaySchemas struct {
	originalRequest   []byte
	translatedRequest []byte
}

// cleanProjects returns the downstream arguments as the response translator
// showed them to the caller. For a non-Claude caller, or when the translator
// leaves the arguments alone, this is the projection unchanged.
func (s antigravityAGYReplaySchemas) cleanProjects(name, arguments string) string {
	if len(s.originalRequest) == 0 || len(s.translatedRequest) == 0 {
		return arguments
	}
	return util.CleanClaudeToolArgumentsWithTranslated(arguments, name, s.originalRequest, s.translatedRequest)
}

// applyAntigravityAGYReplayPassesDoc runs ordinary and aggregate replay to a
// bounded fixpoint. Each pass can restore an ID the other pass's context hash
// was recorded against (built-in then MCP, or MCP then a context-gated
// built-in); the union of aggregate restorations is retained for the
// accumulator, and a verified no-op does not force another pass.
func applyAntigravityAGYReplayPassesDoc(ctx context.Context, doc *ojson.Doc, items [][]byte, toolSchemas map[string]any, compactionLookup bool) ([]antigravityAGYRestoredItem, bool) {
	return applyAntigravityAGYReplayPassesDocWithSchemas(ctx, doc, items, toolSchemas, compactionLookup, antigravityAGYReplaySchemas{})
}

// applyAntigravityAGYReplayPassesDocWithSchemas is
// applyAntigravityAGYReplayPassesDoc with the request pair the response
// translator cleaned tool arguments against.
func applyAntigravityAGYReplayPassesDocWithSchemas(ctx context.Context, doc *ojson.Doc, items [][]byte, toolSchemas map[string]any, compactionLookup bool, schemas antigravityAGYReplaySchemas) ([]antigravityAGYRestoredItem, bool) {
	changed := false
	projected := make([]antigravityAGYRestoredItem, 0)
	seenRestored := make(map[antigravityReplayPartKey]struct{}, len(items))
	for pass := 0; pass < len(items)+2; pass++ {
		wrapped, ok := antigravityReplayRequestEnvelopeFromDoc(doc)
		if !ok {
			break
		}
		updated, ordinaryChanged := applyAntigravityReasoningReplayItemsWithOptions(wrapped, items, toolSchemas, compactionLookup)
		if ordinaryChanged {
			changed = true
			updatedContents := util.GetGJSONBytesNoCopy(updated, "request.contents")
			if updatedContents.Exists() {
				_ = doc.SetRawBytes("request.contents", []byte(updatedContents.Raw))
			}
		}
		passProjected, aggregateChanged := applyAntigravityAGYAggregateReplayWithSchemas(ctx, doc, items, schemas)
		for _, item := range passProjected {
			if _, exists := seenRestored[item.location]; exists {
				continue
			}
			seenRestored[item.location] = struct{}{}
			projected = append(projected, item)
		}
		if !ordinaryChanged && !aggregateChanged {
			break
		}
	}
	return projected, changed
}

// applyAntigravityAGYAggregateReplay restores only positively owned, exact
// pairs. Replay the prefix in history order so later entries see restored IDs.
func applyAntigravityAGYAggregateReplay(ctx context.Context, doc *ojson.Doc, items [][]byte) ([]antigravityAGYRestoredItem, bool) {
	return applyAntigravityAGYAggregateReplayWithSchemas(ctx, doc, items, antigravityAGYReplaySchemas{})
}

// applyAntigravityAGYAggregateReplayWithSchemas is
// applyAntigravityAGYAggregateReplay whose argument comparison uses the
// schema-normalized projection the caller saw. Only the comparison is
// normalized; the restored pair keeps the original signed wrapper.
func applyAntigravityAGYAggregateReplayWithSchemas(ctx context.Context, doc *ojson.Doc, items [][]byte, schemas antigravityAGYReplaySchemas) ([]antigravityAGYRestoredItem, bool) {
	server, enabled := ctx.Value(antigravityAGYAggregateReplayKey{}).(string)
	owner, scoped := internalcache.SignatureCacheScope(ctx)
	if !enabled || !scoped || owner == "" {
		return nil, false
	}
	for _, key := range []string{"requestType", "request_type"} {
		v := doc.Get(key)
		if v.Exists() && (v.Type != ojson.String || (strings.TrimSpace(v.String()) != "" && !isAntigravityAgentRequestType(v.String()))) {
			return nil, false
		}
	}
	type record struct {
		raw           []byte
		item          ojson.Result
		content, part int
	}
	var ledger []record
	locations := map[antigravityReplayPartKey]int{}
	nativeIDs := map[string]int{}
	for _, raw := range items {
		item := ojson.ParseBytes(raw)
		if item.Get("type").String() != antigravityAGYAggregateCall {
			continue
		}
		c, p := item.Get("contentIndex"), item.Get("partIndex")
		if c.Type != ojson.Number || p.Type != ojson.Number || c.Int() < 0 || p.Int() < 0 {
			continue
		}
		entry := record{raw: raw, item: item, content: int(c.Int()), part: int(p.Int())}
		ledger = append(ledger, entry)
		locations[antigravityReplayPartKey{entry.content, entry.part}]++
		nativeIDs[item.Get("call_id").String()]++
	}
	if len(ledger) == 0 {
		return nil, false
	}
	sort.SliceStable(ledger, func(i, j int) bool {
		return ledger[i].content < ledger[j].content || (ledger[i].content == ledger[j].content && ledger[i].part < ledger[j].part)
	})
	declared := map[string]bool{}
	for _, tool := range helps.AntigravityAGYExtractToolsDoc(doc) {
		declared[tool.Name] = true
	}
	index := newAntigravityReplayRequestIndexFromFields(doc.Get, nil, false)
	var retained []antigravityAGYRestoredItem
	mutated := false
	anchors := make(map[int]map[int]string)
	last := antigravityReplayPartKey{-1, -1}
	lastLocation := last
	anchorSignature := ""
	for _, entry := range ledger {
		item := entry.item
		if locations[antigravityReplayPartKey{entry.content, entry.part}] != 1 || item.Get("args.ServerName").String() != server {
			continue
		}
		callBytes, ok := antigravityNativeFunctionCallJSON(item, "")
		if !ok {
			continue
		}
		name, args, projected := helps.AntigravityAGYReplayProjection(ojson.ParseBytes(callBytes))
		id := item.Get("call_id").String()
		sig := item.Get("thoughtSignature").String()
		layoutAnchor := item.Get("agyLayoutAnchor").String()
		if !projected || !declared[name] || id == "" || nativeIDs[id] != 1 || util.IsGeminiClaudeToolUseID(id) || layoutAnchor == "" || item.Get("contextHash").String() == "" {
			continue
		}
		ownedSignature := sig
		if !antigravityHasNativeThoughtSignature(sig) {
			if sig != "" || entry.content != last.contentIndex || entry.part != last.partIndex+1 {
				continue
			}
			// An unsigned sibling may recover its exact correlation only when
			// the preceding adjacent group is anchored to an authorized call.
			ownedSignature = anchorSignature
		}
		if !internalcache.HasAntigravityCredentialSignatureContext(ctx, owner, ownedSignature) {
			continue
		}
		stable := util.GeminiClaudeToolUseID(id, name, args)
		key := id
		if stable != "" && stable != id && index.functionCallCountsByID[stable] > 0 {
			if index.functionCallCountsByID[id] != 0 || len(index.functionResponsePartsByID[id]) != 0 {
				continue
			}
			key = stable
		}
		loc, found := index.functionCallPartLocation(key)
		responses := index.functionResponsePartsByID[key]
		contentAnchors, initialized := anchors[entry.content]
		if !initialized {
			contentAnchors = antigravityAGYReplayLayoutAnchors(index, entry.content)
			anchors[entry.content] = contentAnchors
		}
		if !found || index.functionCallCountsByID[key] != 1 || len(responses) != 1 || responses[0].contentIndex <= loc.contentIndex ||
			loc.contentIndex != entry.content || contentAnchors[loc.partIndex] != layoutAnchor ||
			(loc.contentIndex == lastLocation.contentIndex && loc.partIndex <= lastLocation.partIndex) ||
			(sig == "" && (loc.contentIndex != lastLocation.contentIndex || loc.partIndex != lastLocation.partIndex+1)) ||
			!index.contextMatches(item, loc.contentIndex) || loc.functionCall.Get("name").String() != name ||
			!bytes.Equal(antigravityCanonicalReplayJSON([]byte(loc.functionCall.Get("args").Raw)), antigravityCanonicalReplayJSON([]byte(schemas.cleanProjects(name, args)))) {
			continue
		}
		if key == id && stable != id && len(index.functionResponsePartsByID[stable]) != 0 {
			continue
		}
		resultKey := responses[0]
		result := index.contents[resultKey.contentIndex].parts[resultKey.partIndex].Get("functionResponse")
		if result.Get("name").String() != name || !result.Get("response").IsObject() {
			continue
		}
		if existing := antigravityNativePartThoughtSignature(loc.part); antigravityHasNativeThoughtSignature(existing) && existing != sig {
			continue
		}
		callPath := fmt.Sprintf("request.contents.%d.parts.%d", loc.contentIndex, loc.partIndex)
		resultPath := fmt.Sprintf("request.contents.%d.parts.%d", resultKey.contentIndex, resultKey.partIndex)
		// The comparison above used the projection the caller saw. Restore the
		// wrapper the signature was issued for, but only when the caller sent a
		// different view of the arguments (for example the schema-normalized
		// one). The same arguments in another key order or spacing are left as
		// the caller wrote them, so an ordinary turn keeps its exact bytes and
		// its request stays cache-stable.
		restoreArgs := ""
		if !bytes.Equal(antigravityCanonicalReplayJSON([]byte(loc.functionCall.Get("args").Raw)), antigravityCanonicalReplayJSON([]byte(args))) {
			restoreArgs = args
		}
		changed, ok := helps.RestoreAntigravityAGYReplayPairDoc(doc, callPath, resultPath, id, sig, restoreArgs)
		if !ok {
			continue
		}
		mutated = mutated || changed
		last, anchorSignature = antigravityReplayPartKey{entry.content, entry.part}, ownedSignature
		lastLocation = antigravityReplayPartKey{loc.contentIndex, loc.partIndex}
		retained = append(retained, antigravityAGYRestoredItem{raw: entry.raw, location: lastLocation})
		if key != id {
			index = newAntigravityReplayRequestIndexFromFields(doc.Get, nil, false)
		}
	}
	return retained, mutated
}

func antigravityReplayRequestEnvelopeFromDoc(doc *ojson.Doc) ([]byte, bool) {
	if doc == nil {
		return nil, false
	}
	if requestNode := doc.Get("request"); requestNode.IsObject() {
		return []byte(`{"request":` + requestNode.Raw + `}`), true
	}
	prefix := "request."
	contents := doc.Get("request.contents")
	if !contents.Exists() {
		prefix = ""
		contents = doc.Get("contents")
		if !contents.Exists() {
			return nil, false
		}
	}
	var buf bytes.Buffer
	buf.WriteString(`{"request":{`)
	wrote := false
	for _, field := range []struct {
		key  string
		path string
	}{
		{key: "systemInstruction", path: prefix + "systemInstruction"},
		{key: "tools", path: prefix + "tools"},
		{key: "toolConfig", path: prefix + "toolConfig"},
		{key: "contents", path: prefix + "contents"},
	} {
		val := doc.Get(field.path)
		if !val.Exists() {
			continue
		}
		if wrote {
			buf.WriteByte(',')
		}
		buf.WriteByte('"')
		buf.WriteString(field.key)
		buf.WriteString(`":`)
		buf.WriteString(val.Raw)
		wrote = true
	}
	buf.WriteString(`}}`)
	return buf.Bytes(), true
}

func applyAntigravityReasoningReplayItems(payload []byte, items [][]byte, toolSchemas map[string]any) ([]byte, bool) {
	return applyAntigravityReasoningReplayItemsWithOptions(payload, items, toolSchemas, false)
}

func applyAntigravityReasoningReplayItemsWithOptions(payload []byte, items [][]byte, toolSchemas map[string]any, compactionLookup bool) ([]byte, bool) {
	updated := payload
	changed := false
	tracker := newAntigravityReplayContextHashLogTracker()
	defer tracker.log()
	index := newAntigravityReplayRequestIndexWithOptions(payload, tracker, compactionLookup)
	for len(items) > 0 {
		tracker.setPhase(antigravityReplayPhaseBatch)
		batch := newAntigravityReplayBatch(index)
		handled := 0
		contextHashStopped := false
		for handled < len(items) {
			rejectionsBefore := tracker.contextHashRejectionCount()
			if !batch.apply(items[handled], toolSchemas) {
				contextHashStopped = tracker.contextHashRejectionCount() > rejectionsBefore
				break
			}
			handled++
		}
		if handled > 0 {
			next, ok := batch.build(updated)
			if !ok {
				// A malformed or non-addressable part offset makes splicing unsafe.
				// Nothing has been committed yet, so retain the exact legacy behavior
				// for all remaining items.
				tracker.setPhase(antigravityReplayPhaseSequential)
				next, sequentialChanged := applyAntigravityReasoningReplayItemsSequential(index, updated, items, toolSchemas)
				return next, changed || sequentialChanged
			}
			updated = next
			changed = batch.applied || changed
			items = items[handled:]
			if len(items) == 0 {
				break
			}
			index = newAntigravityReplayRequestIndexWithOptions(updated, tracker, compactionLookup)
			// Retry only when this batch restored a stable ID. That changes the
			// context fingerprint, so the rejection may belong to the stale index.
			// A context-hash mismatch on an unchanged identity cannot be repaired
			// by rebuilding the same payload.
			if !(contextHashStopped && !batch.identityChanged) {
				continue
			}
		}

		// Apply one structural or context-dependent item with the original
		// sequential implementation, then start another safe batch. A rare
		// fallback therefore cannot make every preceding signature rewrite the
		// entire request again.
		tracker.setPhase(antigravityReplayPhaseSequential)
		next, itemChanged := applyAntigravityReasoningReplayItemsSequential(index, updated, items[:1], toolSchemas)
		updated = next
		changed = itemChanged || changed
		items = items[1:]
		if len(items) > 0 && itemChanged {
			index = newAntigravityReplayRequestIndexWithOptions(updated, tracker, compactionLookup)
		}
	}
	return updated, changed
}

func applyAntigravityReasoningReplayItemsSequential(index *antigravityReplayRequestIndex, payload []byte, items [][]byte, toolSchemas map[string]any) ([]byte, bool) {
	updated := payload
	changed := false
	for itemIndex, item := range items {
		eligible := filterAntigravityReasoningReplayItemsForRequestWithIndex(index, [][]byte{item}, toolSchemas)
		if len(eligible) != 1 {
			continue
		}
		next, applied := insertAntigravityReasoningReplayItemsWithSchemas(index, updated, eligible, toolSchemas)
		if !applied {
			continue
		}
		updated = next
		changed = true
		// Replay application is intentionally sequential. Rebuild only after a
		// mutation so later items observe exactly the same payload as before.
		// The final item has no successor, so its rebuild would never be read.
		if itemIndex+1 < len(items) {
			index = newAntigravityReplayRequestIndexWithOptions(updated, index.logTracker, index.compactionLookup)
		}
	}
	return updated, changed
}

type antigravityReplayPartKey struct {
	contentIndex int
	partIndex    int
}

// antigravityReplayBatch applies replay items to small part fragments
// and splices them into the full request once. Stable provenance IDs can be
// restored on this path because their identity does not depend on context. If
// that restore would make a later item depend on stale context, the current
// segment ends and the caller retries that item against the flushed payload.
type antigravityReplayBatch struct {
	index                     *antigravityReplayRequestIndex
	replacements              map[antigravityReplayPartKey][]byte
	functionResponsePartsByID map[string][]antigravityReplayPartKey
	applied                   bool
	identityChanged           bool
}

func newAntigravityReplayBatch(index *antigravityReplayRequestIndex) *antigravityReplayBatch {
	batch := &antigravityReplayBatch{
		index:                     index,
		replacements:              make(map[antigravityReplayPartKey][]byte),
		functionResponsePartsByID: make(map[string][]antigravityReplayPartKey),
	}
	if index != nil {
		for callID, keys := range index.functionResponsePartsByID {
			batch.functionResponsePartsByID[callID] = append([]antigravityReplayPartKey(nil), keys...)
		}
	}
	return batch
}

func applyAntigravityReplayItemsBatch(
	index *antigravityReplayRequestIndex,
	payload []byte,
	items [][]byte,
	toolSchemas map[string]any,
) ([]byte, bool, bool) {
	batch := newAntigravityReplayBatch(index)
	for _, item := range items {
		if !batch.apply(item, toolSchemas) {
			return nil, false, false
		}
	}
	updated, ok := batch.build(payload)
	if !ok {
		return nil, false, false
	}
	return updated, batch.applied, true
}

func (b *antigravityReplayBatch) apply(item []byte, toolSchemas map[string]any) bool {
	itemResult := util.ParseGJSONBytesNoCopy(item)
	switch strings.TrimSpace(itemResult.Get("type").String()) {
	case "thought_signature":
		return b.applyThoughtSignature(itemResult)
	case "function_call_part":
		return b.applyFunctionCallSignature(itemResult, toolSchemas)
	default:
		return true
	}
}

func (b *antigravityReplayBatch) part(key antigravityReplayPartKey) (ojson.Result, bool) {
	if b == nil || b.index == nil || key.contentIndex < 0 || key.contentIndex >= len(b.index.contents) {
		return ojson.Result{}, false
	}
	parts := b.index.contents[key.contentIndex].parts
	if key.partIndex < 0 || key.partIndex >= len(parts) {
		return ojson.Result{}, false
	}
	if replacement, ok := b.replacements[key]; ok {
		return util.ParseGJSONBytesNoCopy(replacement), true
	}
	return parts[key.partIndex], true
}

func (b *antigravityReplayBatch) setPart(key antigravityReplayPartKey, part []byte) bool {
	current, ok := b.part(key)
	changed := !ok || !bytes.Equal([]byte(current.Raw), part)
	b.replacements[key] = part
	return changed
}

func (b *antigravityReplayBatch) removeThoughtSignatureFromOtherParts(contentIndex int, signature string, keep antigravityReplayPartKey) bool {
	signature = strings.TrimSpace(signature)
	if signature == "" || b == nil || b.index == nil || contentIndex < 0 || contentIndex >= len(b.index.contents) {
		return false
	}
	changed := false
	for partIndex := range b.index.contents[contentIndex].parts {
		key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
		if key == keep {
			continue
		}
		part, ok := b.part(key)
		if !ok || antigravityNativePartThoughtSignature(part) != signature {
			continue
		}
		partDoc := ojson.NewDoc([]byte(part.Raw))
		partDoc = deleteAntigravityPartThoughtSignatureFieldsPartDoc(partDoc)
		changed = b.setPart(key, partDoc.Bytes()) || changed
	}
	return changed
}

func (b *antigravityReplayBatch) applyThoughtSignature(itemResult ojson.Result) bool {
	signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
	if signature == "" {
		return true
	}
	// Legacy positional items rely on the context fingerprint. Restoring a
	// stable function-call ID changes that fingerprint, while the immutable
	// batch index still describes the original payload.
	if b.identityChanged && strings.TrimSpace(itemResult.Get("targetHash").String()) == "" {
		return false
	}
	contentIndex, partIndex, ok := b.index.thoughtSignaturePartIndex(itemResult)
	if !ok {
		return true
	}
	key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
	part, ok := b.part(key)
	if !ok {
		return false
	}
	if antigravityPartHasNativeThoughtSignature(part) {
		return true
	}
	partDoc := ojson.NewDoc([]byte(part.Raw))
	partDoc = deleteAntigravityPartThoughtSignatureFieldsPartDoc(partDoc)
	if errSet := partDoc.Set("thoughtSignature", signature); errSet != nil {
		return false
	}
	b.removeThoughtSignatureFromOtherParts(contentIndex, signature, key)
	b.setPart(key, partDoc.Bytes())
	// The sequential thought-signature path treats any successful Set as an
	// applied replay, even when a later item restores the original bytes.
	b.applied = true
	return true
}

func (b *antigravityReplayBatch) applyFunctionCallSignature(itemResult ojson.Result, toolSchemas map[string]any) bool {
	location, found := b.index.functionCallPartLocationForReplayWithSchemas(itemResult, toolSchemas)
	if !found {
		location, found = b.index.functionCallProvenanceLocation(itemResult, toolSchemas)
		if !found {
			return false
		}
	}
	key := antigravityReplayPartKey{contentIndex: location.contentIndex, partIndex: location.partIndex}
	part, ok := b.part(key)
	if !ok {
		return false
	}
	functionCall := part.Get("functionCall")
	nativeID := strings.TrimSpace(itemResult.Get("call_id").String())
	name := strings.TrimSpace(itemResult.Get("name").String())
	currentID := strings.TrimSpace(functionCall.Get("id").String())
	nativeCall, okCall := antigravityNativeFunctionCallJSON(itemResult, nativeID)
	if !okCall {
		return false
	}
	sameNativeCall := currentID == nativeID && bytes.Equal(
		antigravityCanonicalReplayJSON([]byte(functionCall.Raw)),
		antigravityCanonicalReplayJSON(nativeCall),
	)
	stableID := util.GeminiClaudeToolUseID(nativeID, name, itemResult.Get("args").Raw)
	restoreStableID := currentID != nativeID && currentID == stableID
	if !sameNativeCall && !restoreStableID {
		return false
	}
	// The immutable lookup keeps the first location for an ID. If a malformed
	// history reuses a stable ID, sequential replay must rebuild after restoring
	// each occurrence so the next one becomes addressable.
	if restoreStableID && b.index.functionCallCountsByID[currentID] != 1 {
		return false
	}
	signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
	if sameNativeCall && (signature == "" || antigravityHasNativeThoughtSignature(part.Get("thoughtSignature").String())) {
		return true
	}
	// A native-ID item needs context to authorize a signature mutation. After
	// an earlier stable-ID restore that decision must be made against a rebuilt
	// index, so conservatively fall back to sequential replay.
	if b.identityChanged && currentID == nativeID {
		return false
	}
	if restoreStableID && !b.functionResponsesCanRestoreID(currentID, name) {
		return true
	}
	partDoc := ojson.NewDoc([]byte(part.Raw))
	if errSet := partDoc.SetRawBytes("functionCall", nativeCall); errSet != nil {
		return false
	}
	partDoc = deleteAntigravityPartThoughtSignatureFieldsPartDoc(partDoc)
	if signature != "" {
		if errSet := partDoc.Set("thoughtSignature", signature); errSet != nil {
			return false
		}
	}
	updated := partDoc.Bytes()

	// Stage every fragment before committing any of them. A function replay can
	// touch the call, matching responses, and duplicate signatures; a failed
	// staging attempt must not leak partial work into the preceding safe batch.
	pending := map[antigravityReplayPartKey][]byte{key: updated}
	if signature != "" {
		for partIndex := range b.index.contents[location.contentIndex].parts {
			otherKey := antigravityReplayPartKey{contentIndex: location.contentIndex, partIndex: partIndex}
			if otherKey == key {
				continue
			}
			otherPart, okPart := b.part(otherKey)
			if !okPart || antigravityNativePartThoughtSignature(otherPart) != signature {
				continue
			}
			otherDoc := ojson.NewDoc([]byte(otherPart.Raw))
			otherDoc = deleteAntigravityPartThoughtSignatureFieldsPartDoc(otherDoc)
			pending[otherKey] = otherDoc.Bytes()
		}
	}
	if restoreStableID {
		if !b.stageFunctionResponseIDRestores(pending, currentID, nativeID, name) {
			return false
		}
	}
	itemChanged := false
	for pendingKey, pendingPart := range pending {
		itemChanged = b.setPart(pendingKey, pendingPart) || itemChanged
	}
	if restoreStableID {
		keys := b.functionResponsePartsByID[currentID]
		if len(keys) > 0 {
			delete(b.functionResponsePartsByID, currentID)
			b.functionResponsePartsByID[nativeID] = append(b.functionResponsePartsByID[nativeID], keys...)
		}
		b.identityChanged = true
	}
	b.applied = itemChanged || b.applied
	return true
}

func (b *antigravityReplayBatch) functionResponsesCanRestoreID(currentID, nativeName string) bool {
	if currentID == "" {
		return true
	}
	for _, key := range b.functionResponsePartsByID[currentID] {
		part, ok := b.part(key)
		if !ok {
			return false
		}
		response := part.Get("functionResponse")
		if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
			return false
		}
		name := strings.TrimSpace(response.Get("name").String())
		if name != "" && name != "unknown" && name != nativeName {
			return false
		}
	}
	return true
}

func (b *antigravityReplayBatch) stageFunctionResponseIDRestores(
	pending map[antigravityReplayPartKey][]byte,
	currentID, nativeID, nativeName string,
) bool {
	if currentID == "" || nativeID == "" || nativeName == "" || currentID == nativeID {
		return true
	}
	for _, key := range b.functionResponsePartsByID[currentID] {
		part, ok := b.part(key)
		if replacement, exists := pending[key]; exists {
			part = util.ParseGJSONBytesNoCopy(replacement)
			ok = true
		}
		if !ok {
			return false
		}
		response := part.Get("functionResponse")
		if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
			return false
		}
		partDoc := ojson.NewDoc([]byte(part.Raw))
		if errSet := partDoc.Set("functionResponse.id", nativeID); errSet != nil {
			return false
		}
		if errSet := partDoc.Set("functionResponse.name", nativeName); errSet != nil {
			return false
		}
		pending[key] = partDoc.Bytes()
	}
	return true
}

func (b *antigravityReplayBatch) build(payload []byte) ([]byte, bool) {
	if b == nil || b.index == nil || len(b.replacements) == 0 {
		return payload, true
	}
	outputSize := len(payload)
	replacementCount := 0
	for key, replacement := range b.replacements {
		original, ok := b.indexedPart(key)
		if !ok {
			return nil, false
		}
		if bytes.Equal(replacement, []byte(original.Raw)) {
			continue
		}
		outputSize += len(replacement) - len(original.Raw)
		replacementCount++
	}
	if replacementCount == 0 || outputSize < 0 {
		return payload, true
	}
	out := make([]byte, 0, outputSize)
	last := 0
	applied := 0
	for contentIndex, content := range b.index.contents {
		for partIndex, part := range content.parts {
			key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
			replacement, ok := b.replacements[key]
			if !ok || bytes.Equal(replacement, []byte(part.Raw)) {
				continue
			}
			start := part.Index
			end := start + len(part.Raw)
			if start <= last || start < 0 || end < start || end > len(payload) {
				return nil, false
			}
			out = append(out, payload[last:start]...)
			out = append(out, replacement...)
			last = end
			applied++
		}
	}
	if applied != replacementCount {
		return nil, false
	}
	out = append(out, payload[last:]...)
	return out, true
}

func (b *antigravityReplayBatch) indexedPart(key antigravityReplayPartKey) (ojson.Result, bool) {
	if b == nil || b.index == nil || key.contentIndex < 0 || key.contentIndex >= len(b.index.contents) {
		return ojson.Result{}, false
	}
	parts := b.index.contents[key.contentIndex].parts
	if key.partIndex < 0 || key.partIndex >= len(parts) {
		return ojson.Result{}, false
	}
	return parts[key.partIndex], true
}

func filterAntigravityReasoningReplayItemsForRequestWithSchemas(payload []byte, items [][]byte, toolSchemas map[string]any) [][]byte {
	index := newAntigravityReplayRequestIndex(payload)
	return filterAntigravityReasoningReplayItemsForRequestWithIndex(index, items, toolSchemas)
}

func filterAntigravityReasoningReplayItemsForRequestWithIndex(
	index *antigravityReplayRequestIndex,
	items [][]byte,
	toolSchemas map[string]any,
) [][]byte {
	filtered := make([][]byte, 0, len(items))
	for _, item := range items {
		itemResult := util.ParseGJSONBytesNoCopy(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "function_call_part":
			signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
			if location, foundCall := index.functionCallPartLocationForReplayWithSchemas(itemResult, toolSchemas); foundCall {
				currentID := strings.TrimSpace(location.functionCall.Get("id").String())
				nativeID := strings.TrimSpace(itemResult.Get("call_id").String())
				needsNativeRestore := currentID != nativeID || !bytes.Equal(
					antigravityCanonicalReplayJSON([]byte(location.functionCall.Get("args").Raw)),
					antigravityCanonicalReplayJSON([]byte(itemResult.Get("args").Raw)),
				)
				if !needsNativeRestore && (signature == "" || antigravityHasNativeThoughtSignature(location.part.Get("thoughtSignature").String())) {
					continue
				}
				break
			}
			// Even without a context match, an exact opaque ID match can still
			// restore the native call identity.
			if _, foundProvenance := index.functionCallProvenanceLocation(itemResult, toolSchemas); foundProvenance {
				break
			}
			callID := strings.TrimSpace(itemResult.Get("call_id").String())
			if callID == "" {
				continue
			}
			responseIndex, _, foundResponse := index.functionResponseContentIndexForReplay(itemResult)
			if !foundResponse {
				continue
			}
			contextMatches := index.contextMatches(itemResult, responseIndex)
			if !contextMatches && responseIndex > 0 {
				previousRole := index.contents[responseIndex-1].content.Get("role").String()
				contextMatches = strings.EqualFold(strings.TrimSpace(previousRole), "model") && index.contextMatches(itemResult, responseIndex-1)
			}
			if !contextMatches {
				continue
			}
		case "thought_signature":
			if index.hasThoughtSignatureAt(itemResult) {
				continue
			}
		default:
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func antigravityExistingToolCallKeys(payload []byte) map[string]bool {
	existing := make(map[string]bool)
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return existing
	}
	for _, content := range contents.Array() {
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		for _, part := range parts.Array() {
			if fc := part.Get("functionCall"); fc.Exists() {
				for _, key := range antigravityReplayToolCallKeysFromPart(fc) {
					existing[key] = true
				}
			}
		}
	}
	return existing
}

func antigravityReplayToolCallKeys(itemResult ojson.Result) []string {
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = strings.TrimSpace(itemResult.Get("id").String())
	}
	name := strings.TrimSpace(itemResult.Get("name").String())
	if name == "" {
		return nil
	}
	args := itemResult.Get("args").Raw
	key := antigravityFunctionCallKey(name, args, callID)
	if key == "" {
		return nil
	}
	return []string{key}
}

func antigravityReplayToolCallKeysFromPart(fc ojson.Result) []string {
	return antigravityReplayToolCallKeys(ojson.Parse(fc.Raw))
}

func antigravityFunctionCallKey(name, argsRaw, callID string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if strings.TrimSpace(argsRaw) != "" {
		argsRaw = string(antigravityCanonicalReplayJSON([]byte(argsRaw)))
	}
	h := sha256.Sum256([]byte(strings.Join([]string{name, argsRaw, callID}, "\x00")))
	return fmt.Sprintf("fc:%x", h[:8])
}

func antigravityAnyKeyExists(existing map[string]bool, keys []string) bool {
	for _, key := range keys {
		if existing[key] {
			return true
		}
	}
	return false
}

func restoreAntigravityFunctionResponseReplayIdentity(payload []byte, currentID, nativeID, nativeName string) []byte {
	currentID = strings.TrimSpace(currentID)
	nativeID = strings.TrimSpace(nativeID)
	nativeName = strings.TrimSpace(nativeName)
	if currentID == "" || nativeID == "" || nativeName == "" || currentID == nativeID {
		return payload
	}
	var doc *ojson.Doc
	changed := false
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	contents.ForEach(func(contentKey, content ojson.Result) bool {
		content.Get("parts").ForEach(func(partKey, part ojson.Result) bool {
			response := part.Get("functionResponse")
			if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
				return true
			}
			if doc == nil {
				doc = ojson.NewDoc(payload)
			}
			responsePath := fmt.Sprintf("request.contents.%d.parts.%d.functionResponse", contentKey.Int(), partKey.Int())
			if doc.Set(responsePath+".id", nativeID) == nil {
				changed = true
			}
			if doc.Set(responsePath+".name", nativeName) == nil {
				changed = true
			}
			return true
		})
		return true
	})
	if !changed || doc == nil {
		return payload
	}
	return doc.Bytes()
}

func (i *antigravityReplayRequestIndex) functionResponseContentIndexForReplay(itemResult ojson.Result) (int, string, bool) {
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	candidateIDs := []string{callID}
	if stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw); stableID != "" && stableID != callID {
		candidateIDs = append(candidateIDs, stableID)
	}
	for _, candidateID := range candidateIDs {
		if contentIndex, ok := i.functionResponseContentIndex(candidateID); ok {
			return contentIndex, candidateID, true
		}
	}
	return -1, "", false
}

func (i *antigravityReplayRequestIndex) functionCallPartLocationForReplayWithSchemas(
	itemResult ojson.Result,
	toolSchemas map[string]any,
) (antigravityReplayIndexedPart, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	if name == "" || !args.Exists() {
		return antigravityReplayIndexedPart{}, false
	}
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = strings.TrimSpace(itemResult.Get("id").String())
	}
	stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw)
	candidateIDs := []string{callID}
	if stableID != "" && stableID != callID {
		candidateIDs = append(candidateIDs, stableID)
	}
	for _, candidateID := range candidateIDs {
		if candidateID == "" {
			continue
		}
		location, found := i.functionCallPartLocation(candidateID)
		if !found {
			continue
		}
		if i.contextMatches(itemResult, location.contentIndex) {
			if antigravityFunctionCallMatchesReplayItem(location.functionCall, itemResult, toolSchemas) {
				return location, true
			}
			log.Debugf("antigravity replay: located call %q at contents[%d].parts[%d] but name/args did not match ledger item (opaque_id=%t)",
				name, location.contentIndex, location.partIndex, util.IsGeminiClaudeToolUseID(candidateID))
			return antigravityReplayIndexedPart{}, false
		}
		// The candidate ID matched exactly, so callID+name+args are already proven
		// identical. Only the surrounding context drifted, which invalidates the
		// cached signature but not the tool identity.
		key := antigravityReplayPartKey{contentIndex: location.contentIndex, partIndex: location.partIndex}
		i.logTracker.recordRejection(antigravityReplayContextHashSample{
			name:         name,
			contentIndex: location.contentIndex,
			partIndex:    location.partIndex,
			opaqueID:     util.IsGeminiClaudeToolUseID(candidateID),
		}, key)
		return antigravityReplayIndexedPart{}, false
	}

	cachedContentIndex := int(itemResult.Get("contentIndex").Int())
	if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Exists() {
		if cachedContentIndex < 0 || cachedContentIndex >= len(i.contents) || !i.contextMatches(itemResult, cachedContentIndex) {
			return antigravityReplayIndexedPart{}, false
		}
		wantedOccurrence := int(targetOccurrence.Int())
		occurrence := 0
		for partIndex, part := range i.contents[cachedContentIndex].parts {
			functionCall := part.Get("functionCall")
			functionCallID := functionCall.Get("id").String()
			mismatchedOpaqueID := util.IsGeminiClaudeToolUseID(functionCallID) && functionCallID != stableID
			if !functionCall.Exists() || mismatchedOpaqueID ||
				!antigravityFunctionCallMatchesReplayItem(functionCall, itemResult, toolSchemas) {
				continue
			}
			if occurrence == wantedOccurrence {
				return antigravityReplayIndexedPart{
					contentIndex: cachedContentIndex,
					partIndex:    partIndex,
					part:         part,
					functionCall: functionCall,
				}, true
			}
			occurrence++
		}
		return antigravityReplayIndexedPart{}, false
	}

	matches := make([]antigravityReplayIndexedPart, 0, 1)
	for contentIndex, content := range i.contents {
		if !i.contextMatches(itemResult, contentIndex) {
			continue
		}
		for partIndex, part := range content.parts {
			functionCall := part.Get("functionCall")
			functionCallID := functionCall.Get("id").String()
			mismatchedOpaqueID := util.IsGeminiClaudeToolUseID(functionCallID) && functionCallID != stableID
			if !functionCall.Exists() || mismatchedOpaqueID {
				continue
			}
			if antigravityFunctionCallMatchesReplayItem(functionCall, itemResult, toolSchemas) {
				matches = append(matches, antigravityReplayIndexedPart{
					contentIndex: contentIndex,
					partIndex:    partIndex,
					part:         part,
					functionCall: functionCall,
				})
			}
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return antigravityReplayIndexedPart{}, false
}

func (i *antigravityReplayRequestIndex) functionCallProvenanceLocation(
	itemResult ojson.Result,
	toolSchemas map[string]any,
) (antigravityReplayIndexedPart, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if name == "" || !args.Exists() || callID == "" {
		return antigravityReplayIndexedPart{}, false
	}
	stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw)
	if stableID == "" || stableID == callID {
		return antigravityReplayIndexedPart{}, false
	}
	location, found := i.functionCallPartLocation(stableID)
	if !found || !antigravityFunctionCallMatchesReplayItem(location.functionCall, itemResult, toolSchemas) {
		return antigravityReplayIndexedPart{}, false
	}
	return location, true
}

// thoughtSignaturePartIndex resolves the part a thought_signature item belongs
// to. It is the single locator shared by the eligibility check and the write
// path, so the two can never disagree about the target part.
//
// A target hash pins the signature to a part whose own bytes are unchanged,
// which is all Gemini validates: the signature's own integrity, never its
// binding to the surrounding history. Drift elsewhere in the conversation
// therefore costs this signature nothing, so it is deliberately not gated on
// the context fingerprint. The positional fallback below has no such proof and
// stays gated.
func (i *antigravityReplayRequestIndex) thoughtSignaturePartIndex(itemResult ojson.Result) (contentIndex int, partIndex int, ok bool) {
	contentIndex = int(itemResult.Get("contentIndex").Int())
	if i == nil || contentIndex < 0 || contentIndex >= len(i.contents) {
		return -1, -1, false
	}
	content := i.contents[contentIndex]
	if !strings.EqualFold(strings.TrimSpace(content.content.Get("role").String()), "model") {
		return -1, -1, false
	}
	parts := content.parts
	targetKind := strings.TrimSpace(itemResult.Get("targetKind").String())
	targetHash := strings.TrimSpace(itemResult.Get("targetHash").String())
	partIndex = -1
	if targetHash != "" {
		if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Exists() {
			wantedOccurrence := int(targetOccurrence.Int())
			occurrence := 0
			for candidateIndex, part := range parts {
				kind, fingerprint := antigravityReplayPartFingerprint(part)
				if fingerprint != targetHash || (targetKind != "" && kind != targetKind) {
					continue
				}
				if occurrence == wantedOccurrence {
					partIndex = candidateIndex
					break
				}
				occurrence++
			}
		} else {
			candidateIndex := int(itemResult.Get("partIndex").Int())
			if candidateIndex >= 0 && candidateIndex < len(parts) {
				kind, fingerprint := antigravityReplayPartFingerprint(parts[candidateIndex])
				if fingerprint == targetHash && (targetKind == "" || kind == targetKind) {
					partIndex = candidateIndex
				}
			}
			if partIndex < 0 {
				for candidateIndex, part := range parts {
					kind, fingerprint := antigravityReplayPartFingerprint(part)
					if fingerprint == targetHash && (targetKind == "" || kind == targetKind) {
						partIndex = candidateIndex
						break
					}
				}
			}
		}
	} else {
		// No target hash: nothing proves which part this signature belongs to, so
		// only a matching context fingerprint makes the positional guess safe.
		if !i.contextMatches(itemResult, contentIndex) {
			return -1, -1, false
		}
		candidateIndex := int(itemResult.Get("partIndex").Int())
		if candidateIndex >= 0 && candidateIndex < len(parts) && parts[candidateIndex].Type != ojson.Null {
			if kind, _ := antigravityReplayPartFingerprint(parts[candidateIndex]); kind != "" {
				partIndex = candidateIndex
			}
		}
		// Legacy cache entries may point at a streamed signature-only part after
		// multiple text chunks. Attach them to the last semantic part in the same
		// model content, never to a different turn.
		if partIndex < 0 {
			for candidateIndex := len(parts) - 1; candidateIndex >= 0; candidateIndex-- {
				if kind, _ := antigravityReplayPartFingerprint(parts[candidateIndex]); kind != "" {
					partIndex = candidateIndex
					break
				}
			}
		}
	}
	if partIndex < 0 {
		return -1, -1, false
	}
	return contentIndex, partIndex, true
}

func (i *antigravityReplayRequestIndex) hasThoughtSignatureAt(itemResult ojson.Result) bool {
	contentIndex, partIndex, ok := i.thoughtSignaturePartIndex(itemResult)
	if !ok {
		return false
	}
	part := i.contents[contentIndex].parts[partIndex]
	return antigravityPartHasNativeThoughtSignature(part)
}

func (i *antigravityReplayRequestIndex) thoughtSignatureReplayPartPath(itemResult ojson.Result) (string, bool) {
	contentIndex, partIndex, ok := i.thoughtSignaturePartIndex(itemResult)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("request.contents.%d.parts.%d", contentIndex, partIndex), true
}

func insertAntigravityModelFunctionCallBeforeContent(payload []byte, beforeIndex int, name, callID, thoughtSig string, args ojson.Result) ([]byte, bool) {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return payload, false
	}
	arr := contents.Array()
	if beforeIndex < 0 || beforeIndex > len(arr) {
		return payload, false
	}
	fc := map[string]any{"name": name}
	if callID != "" {
		fc["id"] = callID
	}
	if args.Exists() {
		fc["args"] = args.Value()
	}
	part := map[string]any{"functionCall": fc}
	if thoughtSig == "" {
		thoughtSig = "skip_thought_signature_validator"
	}
	part["thoughtSignature"] = thoughtSig
	newContent := map[string]any{
		"role":  "model",
		"parts": []any{part},
	}
	newArr := make([]any, 0, len(arr)+1)
	for i := 0; i < beforeIndex; i++ {
		newArr = append(newArr, arr[i].Value())
	}
	newArr = append(newArr, newContent)
	for i := beforeIndex; i < len(arr); i++ {
		newArr = append(newArr, arr[i].Value())
	}
	updated, err := ojson.SetBytes(payload, "request.contents", newArr)
	if err != nil {
		return payload, false
	}
	return updated, true
}

func appendAntigravityFunctionCallToModelContent(payload []byte, contentIndex int, name, callID, thoughtSig string, args ojson.Result) ([]byte, bool) {
	contentPath := fmt.Sprintf("request.contents.%d", contentIndex)
	if !strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(payload, contentPath+".role").String()), "model") || !ojson.GetBytesNoCopy(payload, contentPath+".parts").IsArray() {
		return payload, false
	}
	fc := map[string]any{"name": name}
	if callID != "" {
		fc["id"] = callID
	}
	if args.Exists() {
		fc["args"] = args.Value()
	}
	part := map[string]any{"functionCall": fc}
	if thoughtSig == "" {
		hasFunctionCall := false
		ojson.GetBytesNoCopy(payload, contentPath+".parts").ForEach(func(_, existingPart ojson.Result) bool {
			hasFunctionCall = existingPart.Get("functionCall").Exists()
			return !hasFunctionCall
		})
		if !hasFunctionCall {
			thoughtSig = "skip_thought_signature_validator"
		}
	}
	if thoughtSig != "" {
		part["thoughtSignature"] = thoughtSig
	}
	updated, errSet := ojson.SetBytes(payload, contentPath+".parts.-1", part)
	if errSet != nil {
		return payload, false
	}
	return updated, true
}

func antigravityRemoveThoughtSignatureFromOtherParts(payload []byte, contentIndex int, signature, keepPartPath string) []byte {
	signature = strings.TrimSpace(signature)
	partsPath := fmt.Sprintf("request.contents.%d.parts", contentIndex)
	parts := ojson.GetBytesNoCopy(payload, partsPath)
	if signature == "" || !parts.IsArray() {
		return payload
	}
	var doc *ojson.Doc
	changed := false
	for partIndex, part := range parts.Array() {
		partPath := fmt.Sprintf("%s.%d", partsPath, partIndex)
		if partPath == keepPartPath || antigravityNativePartThoughtSignature(part) != signature {
			continue
		}
		if doc == nil {
			doc = ojson.NewDoc(payload)
		}
		if deleteAntigravityPartThoughtSignatureFieldsDoc(doc, partPath) {
			changed = true
		}
	}
	if !changed || doc == nil {
		return payload
	}
	return doc.Bytes()
}

func antigravityHasNativeThoughtSignature(signature string) bool {
	signature = strings.TrimSpace(signature)
	return signature != "" && !internalsignature.IsGeminiThoughtSignatureBypass(internalsignature.SignaturePayloadWithoutProviderPrefix(signature))
}

func antigravityPartHasNativeThoughtSignature(part ojson.Result) bool {
	return antigravityHasNativeThoughtSignature(part.Get("thoughtSignature").String()) ||
		antigravityHasNativeThoughtSignature(part.Get("thought_signature").String())
}

func antigravityPartFunctionCall(part ojson.Result) (ojson.Result, bool) {
	if !part.IsObject() {
		return ojson.Result{}, false
	}
	if fc := part.Get("functionCall"); fc.IsObject() {
		return fc, true
	}
	if fc := part.Get("function_call"); fc.IsObject() {
		return fc, true
	}
	return ojson.Result{}, false
}

func antigravityPartFunctionResponse(part ojson.Result) (ojson.Result, string, bool) {
	if !part.IsObject() {
		return ojson.Result{}, "", false
	}
	if fr := part.Get("functionResponse"); fr.IsObject() {
		return fr, "functionResponse", true
	}
	if fr := part.Get("function_response"); fr.IsObject() {
		return fr, "function_response", true
	}
	return ojson.Result{}, "", false
}

func antigravityPartHasFunctionResponse(part ojson.Result) bool {
	_, _, ok := antigravityPartFunctionResponse(part)
	return ok
}

func antigravityReplayPartFingerprint(part ojson.Result) (kind, fingerprint string) {
	if _, hasFC := antigravityPartFunctionCall(part); hasFC || antigravityPartHasFunctionResponse(part) {
		return "", ""
	}
	text := part.Get("text")
	if !text.Exists() {
		return "", ""
	}
	kind = "text"
	if part.Get("thought").Bool() {
		kind = "thought"
	}
	sum := sha256.Sum256([]byte(kind + "\x00" + text.String()))
	return kind, fmt.Sprintf("%x", sum[:])
}

func antigravityReplayPartOccurrence(parts []ojson.Result, targetPartIndex int, targetKind, targetHash string) int {
	occurrence := 0
	for partIndex := 0; partIndex < targetPartIndex && partIndex < len(parts); partIndex++ {
		kind, fingerprint := antigravityReplayPartFingerprint(parts[partIndex])
		if kind == targetKind && fingerprint == targetHash {
			occurrence++
		}
	}
	return occurrence
}

type antigravityReplayIndexedPart struct {
	contentIndex int
	partIndex    int
	part         ojson.Result
	functionCall ojson.Result
}

type antigravityReplayIndexedContent struct {
	content ojson.Result
	parts   []ojson.Result
}

// antigravityReplayRequestIndex is an immutable, request-scoped view over one
// exact revision of a replay payload. It retains no-copy GJSON results that
// alias the payload bytes and memoizes context fingerprints lazily, so it must
// be discarded and rebuilt as soon as the payload changes, and it must never be
// shared across goroutines.
type antigravityReplayPhase int

const (
	antigravityReplayPhaseBatch antigravityReplayPhase = iota
	antigravityReplayPhaseSequential
)

type antigravityReplayContextHashSample struct {
	name         string
	contentIndex int
	partIndex    int
	opaqueID     bool
}

type antigravityReplayContextHashGroupKey struct {
	toolName string
	opaqueID bool
}

type antigravityReplayContextHashGroup struct {
	key                  antigravityReplayContextHashGroupKey
	batchRejections      int
	sequentialRejections int
	loggedKeys           map[antigravityReplayPartKey]bool
	sampleContentIndex   int
	samplePartIndex      int
}

type antigravityReplayContextHashLogTracker struct {
	phase                      antigravityReplayPhase
	totalContextHashRejections int
	groups                     map[antigravityReplayContextHashGroupKey]*antigravityReplayContextHashGroup
	order                      []antigravityReplayContextHashGroupKey
}

func newAntigravityReplayContextHashLogTracker() *antigravityReplayContextHashLogTracker {
	return &antigravityReplayContextHashLogTracker{
		groups: make(map[antigravityReplayContextHashGroupKey]*antigravityReplayContextHashGroup),
	}
}

func (t *antigravityReplayContextHashLogTracker) setPhase(phase antigravityReplayPhase) {
	if t != nil {
		t.phase = phase
	}
}

func (t *antigravityReplayContextHashLogTracker) contextHashRejectionCount() int {
	if t == nil {
		return 0
	}
	return t.totalContextHashRejections
}

func (t *antigravityReplayContextHashLogTracker) recordRejection(sample antigravityReplayContextHashSample, key antigravityReplayPartKey) {
	if t == nil {
		return
	}
	t.totalContextHashRejections++
	groupKey := antigravityReplayContextHashGroupKey{
		toolName: sample.name,
		opaqueID: sample.opaqueID,
	}
	group, exists := t.groups[groupKey]
	if !exists {
		group = &antigravityReplayContextHashGroup{
			key:                groupKey,
			loggedKeys:         make(map[antigravityReplayPartKey]bool),
			sampleContentIndex: sample.contentIndex,
			samplePartIndex:    sample.partIndex,
		}
		t.groups[groupKey] = group
		t.order = append(t.order, groupKey)
	}
	if t.phase == antigravityReplayPhaseSequential {
		group.sequentialRejections++
	} else {
		group.batchRejections++
	}
	group.loggedKeys[key] = true
}

func (t *antigravityReplayContextHashLogTracker) log() {
	if t == nil || len(t.groups) == 0 {
		return
	}
	for _, groupKey := range t.order {
		group := t.groups[groupKey]
		if group == nil || (group.batchRejections == 0 && group.sequentialRejections == 0) {
			continue
		}
		partsCount := len(group.loggedKeys)
		partsNoun := "parts"
		if partsCount == 1 {
			partsNoun = "part"
		}
		log.Debugf("antigravity replay: context hash rejected %d %s (first=%q at contents[%d].parts[%d], opaque_id=%t, batch=%d, seq=%d)",
			partsCount, partsNoun, group.key.toolName, group.sampleContentIndex, group.samplePartIndex, group.key.opaqueID,
			group.batchRejections, group.sequentialRejections)
	}
}

const (
	antigravityOpenAIReplayContextPrefix     = "openai-chat-v1:"
	antigravityCompactionReplayContextPrefix = "antigravity-compaction-v1:"
)

type antigravityReplayRequestIndex struct {
	get                           func(string) ojson.Result
	compactionLookup              bool
	openAIChatContextFingerprints *antigravityReplayContextFingerprints
	compactionContextFingerprints *antigravityReplayContextFingerprints
	validContents                 bool
	contents                      []antigravityReplayIndexedContent
	functionCallsByID             map[string]antigravityReplayIndexedPart
	functionCallCountsByID        map[string]int
	functionResponseContentByID   map[string]int
	functionResponsePartsByID     map[string][]antigravityReplayPartKey
	contextFingerprints           *antigravityReplayContextFingerprints
	logTracker                    *antigravityReplayContextHashLogTracker
}

func newAntigravityReplayRequestIndex(payload []byte) *antigravityReplayRequestIndex {
	return newAntigravityReplayRequestIndexWithOptions(payload, nil, false)
}

func newAntigravityReplayRequestIndexWithTracker(payload []byte, tracker *antigravityReplayContextHashLogTracker) *antigravityReplayRequestIndex {
	return newAntigravityReplayRequestIndexWithOptions(payload, tracker, false)
}

func newAntigravityReplayRequestIndexWithOptions(payload []byte, tracker *antigravityReplayContextHashLogTracker, compactionLookup bool) *antigravityReplayRequestIndex {
	return newAntigravityReplayRequestIndexFromFields(func(path string) ojson.Result {
		return util.GetGJSONBytesNoCopy(payload, path)
	}, tracker, compactionLookup)
}

func newAntigravityReplayRequestIndexFromFields(get func(string) ojson.Result, tracker *antigravityReplayContextHashLogTracker, compactionLookup bool) *antigravityReplayRequestIndex {
	if tracker == nil {
		tracker = newAntigravityReplayContextHashLogTracker()
	}
	index := &antigravityReplayRequestIndex{
		get:                         get,
		compactionLookup:            compactionLookup,
		functionCallsByID:           make(map[string]antigravityReplayIndexedPart),
		functionCallCountsByID:      make(map[string]int),
		functionResponseContentByID: make(map[string]int),
		functionResponsePartsByID:   make(map[string][]antigravityReplayPartKey),
		logTracker:                  tracker,
	}
	contentsResult := get("request.contents")
	index.validContents = contentsResult.IsArray()
	if index.validContents {
		contents := contentsResult.Array()
		index.contents = make([]antigravityReplayIndexedContent, len(contents))
		for contentIndex, content := range contents {
			indexedContent := antigravityReplayIndexedContent{content: content}
			partsResult := content.Get("parts")
			if partsResult.IsArray() {
				indexedContent.parts = partsResult.Array()
			}
			index.contents[contentIndex] = indexedContent
			for partIndex, part := range indexedContent.parts {
				if functionCall := part.Get("functionCall"); functionCall.Exists() {
					callID := strings.TrimSpace(functionCall.Get("id").String())
					if callID != "" {
						index.functionCallCountsByID[callID]++
					}
					if _, exists := index.functionCallsByID[callID]; callID != "" && !exists {
						index.functionCallsByID[callID] = antigravityReplayIndexedPart{
							contentIndex: contentIndex,
							partIndex:    partIndex,
							part:         part,
							functionCall: functionCall,
						}
					}
				}
				if functionResponse := part.Get("functionResponse"); functionResponse.Exists() {
					callID := strings.TrimSpace(functionResponse.Get("id").String())
					if _, exists := index.functionResponseContentByID[callID]; callID != "" && !exists {
						index.functionResponseContentByID[callID] = contentIndex
					}
					if callID != "" {
						key := antigravityReplayPartKey{contentIndex: contentIndex, partIndex: partIndex}
						index.functionResponsePartsByID[callID] = append(index.functionResponsePartsByID[callID], key)
					}
				}
			}
		}
	}
	index.contextFingerprints = newAntigravityReplayContextFingerprintsFromFields(get, index.contents, index.validContents, antigravityReplayContextFingerprintOptions{
		includeTools:      true,
		includeToolConfig: true,
	})
	return index
}

func (i *antigravityReplayRequestIndex) functionCallPartLocation(callID string) (antigravityReplayIndexedPart, bool) {
	if i == nil {
		return antigravityReplayIndexedPart{}, false
	}
	location, ok := i.functionCallsByID[strings.TrimSpace(callID)]
	return location, ok
}

func (i *antigravityReplayRequestIndex) functionResponseContentIndex(callID string) (int, bool) {
	if i == nil {
		return -1, false
	}
	contentIndex, ok := i.functionResponseContentByID[strings.TrimSpace(callID)]
	return contentIndex, ok
}

func (i *antigravityReplayRequestIndex) contextFingerprint(beforeContentIndex int) string {
	if i == nil || i.contextFingerprints == nil {
		return ""
	}
	return i.contextFingerprints.at(beforeContentIndex)
}

// openAIChatContextFingerprint binds historical calls to system instructions and
// preceding contents, not the current turn's tool declarations or tool choice.
// The version tag leaves legacy and non-OpenAI ledger matching unchanged.
func (i *antigravityReplayRequestIndex) openAIChatContextFingerprint(contentIndex int) string {
	if i.openAIChatContextFingerprints == nil {
		i.openAIChatContextFingerprints = newAntigravityReplayContextFingerprintsFromFields(i.get, i.contents, i.validContents, antigravityReplayContextFingerprintOptions{})
	}
	return antigravityOpenAIReplayContextPrefix + i.openAIChatContextFingerprints.at(contentIndex)
}

// compactionContextFingerprint binds historical calls to system instructions,
// tool declarations, and non-thought preceding contents for Antigravity public
// compaction read-only lookups, where toolConfig transitions to NONE and
// private reasoning parts are stripped.
func (i *antigravityReplayRequestIndex) compactionContextFingerprint(contentIndex int) string {
	if i.compactionContextFingerprints == nil {
		i.compactionContextFingerprints = newAntigravityReplayContextFingerprintsFromFields(i.get, i.contents, i.validContents, antigravityReplayContextFingerprintOptions{
			includeTools:       true,
			ignoreThoughtParts: true,
		})
	}
	return antigravityCompactionReplayContextPrefix + i.compactionContextFingerprints.at(contentIndex)
}

func (i *antigravityReplayRequestIndex) contextMatches(itemResult ojson.Result, contentIndex int) bool {
	if i.compactionLookup {
		if compactExpected := strings.TrimSpace(itemResult.Get("compactionContextHash").String()); strings.HasPrefix(compactExpected, antigravityCompactionReplayContextPrefix) {
			return compactExpected == i.compactionContextFingerprint(contentIndex)
		}
	}
	expected := strings.TrimSpace(itemResult.Get("contextHash").String())
	if strings.HasPrefix(expected, antigravityOpenAIReplayContextPrefix) {
		return expected == i.openAIChatContextFingerprint(contentIndex)
	}
	return expected == "" || expected == i.contextFingerprint(contentIndex)
}

func (i *antigravityReplayRequestIndex) pendingModelContentIndex() (contentIndex int, basePartIndex int) {
	if i == nil || len(i.contents) == 0 {
		return 0, 0
	}
	lastIndex := len(i.contents) - 1
	last := i.contents[lastIndex]
	if strings.EqualFold(strings.TrimSpace(last.content.Get("role").String()), "model") {
		hasFunctionResponse := false
		for _, part := range last.parts {
			if part.Get("functionResponse").IsObject() || part.Get("function_response").IsObject() {
				hasFunctionResponse = true
				break
			}
		}
		if !hasFunctionResponse {
			return lastIndex, len(last.parts)
		}
	}
	return len(i.contents), 0
}

// antigravityReplayContextFingerprints hashes the replay context incrementally,
// snapshotting the running SHA-256 after every content boundary so that a
// prefix lookup is O(1). Prefix sums are appended in content order on first
// use, so at() mutates the running hasher and is not safe for concurrent use.
type antigravityReplayContextFingerprintOptions struct {
	includeTools       bool
	includeToolConfig  bool
	ignoreThoughtParts bool
}

type antigravityReplayContextFingerprints struct {
	valid              bool
	ignoreThoughtParts bool
	contents           []antigravityReplayIndexedContent
	hasher             hash.Hash
	sums               []string
	wroteBytes         bool
}

func newAntigravityReplayContextFingerprints(
	payload []byte,
	contents []antigravityReplayIndexedContent,
	valid bool,
	includeToolPolicy bool,
) *antigravityReplayContextFingerprints {
	return newAntigravityReplayContextFingerprintsWithOptions(payload, contents, valid, antigravityReplayContextFingerprintOptions{
		includeTools:      includeToolPolicy,
		includeToolConfig: includeToolPolicy,
	})
}

func newAntigravityReplayContextFingerprintsWithOptions(
	payload []byte,
	contents []antigravityReplayIndexedContent,
	valid bool,
	opts antigravityReplayContextFingerprintOptions,
) *antigravityReplayContextFingerprints {
	return newAntigravityReplayContextFingerprintsFromFields(func(path string) ojson.Result {
		return util.GetGJSONBytesNoCopy(payload, path)
	}, contents, valid, opts)
}

func newAntigravityReplayContextFingerprintsFromFields(
	get func(string) ojson.Result,
	contents []antigravityReplayIndexedContent,
	valid bool,
	opts antigravityReplayContextFingerprintOptions,
) *antigravityReplayContextFingerprints {
	fingerprints := &antigravityReplayContextFingerprints{
		valid:              valid,
		ignoreThoughtParts: opts.ignoreThoughtParts,
		contents:           contents,
		hasher:             sha256.New(),
	}
	if !valid {
		fingerprints.sums = []string{""}
		return fingerprints
	}
	paths := []string{"request.systemInstruction"}
	if opts.includeTools {
		paths = append(paths, "request.tools")
	}
	if opts.includeToolConfig {
		paths = append(paths, "request.toolConfig")
	}
	for _, path := range paths {
		if value := get(path); value.Exists() {
			fingerprints.writeString(path)
			fingerprints.writeByte(0)
			fingerprints.write(antigravityCanonicalReplayJSON([]byte(value.Raw)))
			fingerprints.writeByte(0)
		}
	}
	fingerprints.sums = []string{fingerprints.sum()}
	return fingerprints
}

func (f *antigravityReplayContextFingerprints) write(data []byte) {
	if len(data) == 0 {
		return
	}
	_, _ = f.hasher.Write(data)
	f.wroteBytes = true
}

func (f *antigravityReplayContextFingerprints) writeString(value string) {
	if value == "" {
		return
	}
	_, _ = io.WriteString(f.hasher, value)
	f.wroteBytes = true
}

func (f *antigravityReplayContextFingerprints) writeByte(value byte) {
	f.write([]byte{value})
}

// sum reports the empty fingerprint until at least one byte has been hashed,
// which keeps an all-empty context indistinguishable from a missing one.
func (f *antigravityReplayContextFingerprints) sum() string {
	if !f.wroteBytes {
		return ""
	}
	return hex.EncodeToString(f.hasher.Sum(nil))
}

func (f *antigravityReplayContextFingerprints) at(beforeContentIndex int) string {
	if f == nil || !f.valid || beforeContentIndex < 0 || beforeContentIndex > len(f.contents) {
		return ""
	}
	for len(f.sums) <= beforeContentIndex {
		contentIndex := len(f.sums) - 1
		content := f.contents[contentIndex]
		parts := content.parts
		if f.ignoreThoughtParts && len(parts) > 0 {
			hasNonThought := false
			for _, part := range parts {
				if !isAntigravityReasoningOnlyPart(part) {
					hasNonThought = true
					break
				}
			}
			if !hasNonThought {
				f.sums = append(f.sums, f.sum())
				continue
			}
		}
		f.writeString(strings.ToLower(strings.TrimSpace(content.content.Get("role").String())))
		f.writeByte(0)
		for _, part := range parts {
			if f.ignoreThoughtParts && isAntigravityReasoningOnlyPart(part) {
				continue
			}
			partDoc := ojson.NewDoc([]byte(part.Raw))
			for _, signaturePath := range []string{"thoughtSignature", "thought_signature", "extra_content.google.thought_signature"} {
				_ = partDoc.Delete(signaturePath)
			}
			f.write(antigravityCanonicalReplayJSON(partDoc.Bytes()))
			f.writeByte(0)
		}
		f.sums = append(f.sums, f.sum())
	}
	return f.sums[beforeContentIndex]
}

func isAntigravityReasoningOnlyPart(part ojson.Result) bool {
	if !part.IsObject() {
		return false
	}
	if part.Get("thought").Type == ojson.True {
		return true
	}
	hasSignature := false
	hasEmptyText := false
	onlyCarrierFields := true
	part.ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "text":
			if val.Type != ojson.String || val.Str != "" {
				onlyCarrierFields = false
				return false
			}
			hasEmptyText = true
		case "thoughtSignature", "thought_signature":
			hasSignature = true
		default:
			onlyCarrierFields = false
			return false
		}
		return true
	})
	return onlyCarrierFields && hasSignature && hasEmptyText
}

func antigravityReplayToolSchemasFromRequests(rawRequests ...[]byte) map[string]any {
	toolSchemas := make(map[string]any)
	for _, raw := range rawRequests {
		if len(raw) == 0 {
			continue
		}
		nameMap := util.SanitizedFunctionNameMap(raw)
		tools := util.GetGJSONBytesNoCopy(raw, "tools")
		if !tools.IsArray() {
			continue
		}
		for _, tool := range tools.Array() {
			candidates := []ojson.Result{tool}
			if function := tool.Get("function"); function.Exists() {
				candidates = append(candidates, function)
			}
			for _, candidate := range candidates {
				name := strings.TrimSpace(candidate.Get("name").String())
				if name == "" {
					continue
				}
				var schema ojson.Result
				for _, path := range []string{"input_schema", "parameters", "parametersJsonSchema"} {
					if value := candidate.Get(path); value.Exists() && value.IsObject() {
						schema = value
						break
					}
				}
				if !schema.Exists() {
					continue
				}
				var schemaValue any
				if json.Unmarshal([]byte(schema.Raw), &schemaValue) != nil {
					continue
				}
				for _, schemaName := range []string{name, util.MapSanitizedFunctionName(nameMap, name)} {
					if schemaName == "" {
						continue
					}
					if _, exists := toolSchemas[schemaName]; !exists {
						toolSchemas[schemaName] = schemaValue
					}
				}
			}
		}
	}
	return toolSchemas
}

func antigravityReplayJSONValue(result ojson.Result) (any, bool) {
	raw := result.Raw
	if result.Type == ojson.String {
		raw = result.String()
	}
	var value any
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &value) != nil {
		return nil, false
	}
	return value, true
}

func antigravityNormalizeReplayToolValue(value, schema any) any {
	schemaObject, _ := schema.(map[string]any)
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		properties, _ := schemaObject["properties"].(map[string]any)
		for key, child := range typed {
			childSchema := properties[key]
			normalizedChild := antigravityNormalizeReplayToolValue(child, childSchema)
			if propertySchema, ok := childSchema.(map[string]any); ok {
				if defaultValue, hasDefault := propertySchema["default"]; hasDefault && reflect.DeepEqual(normalizedChild, antigravityNormalizeReplayToolValue(defaultValue, childSchema)) {
					continue
				}
			}
			normalized[key] = normalizedChild
		}
		return normalized
	case []any:
		itemSchema := schemaObject["items"]
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = antigravityNormalizeReplayToolValue(child, itemSchema)
		}
		return normalized
	default:
		return value
	}
}

func antigravityFunctionCallMatchesReplayItem(functionCall, itemResult ojson.Result, toolSchemas map[string]any) bool {
	name := strings.TrimSpace(itemResult.Get("name").String())
	if name == "" || strings.TrimSpace(functionCall.Get("name").String()) != name {
		return false
	}
	currentArgs := functionCall.Get("args")
	nativeArgs := itemResult.Get("args")
	if !currentArgs.Exists() || !nativeArgs.Exists() {
		return false
	}
	if bytes.Equal(antigravityCanonicalReplayJSON([]byte(currentArgs.Raw)), antigravityCanonicalReplayJSON([]byte(nativeArgs.Raw))) {
		return true
	}
	schema, okSchema := toolSchemas[name]
	if !okSchema {
		return false
	}
	currentValue, okCurrent := antigravityReplayJSONValue(currentArgs)
	nativeValue, okNative := antigravityReplayJSONValue(nativeArgs)
	if !okCurrent || !okNative {
		return false
	}
	return reflect.DeepEqual(antigravityNormalizeReplayToolValue(currentValue, schema), antigravityNormalizeReplayToolValue(nativeValue, schema))
}

func antigravityPayloadHasClaudeToolProvenanceID(payload []byte) bool {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		contents = util.GetGJSONBytesNoCopy(payload, "contents")
	}
	return antigravityContentsHasClaudeToolProvenanceID(contents)
}

func antigravityDocHasClaudeToolProvenanceID(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	contents := doc.Get("request.contents")
	if !contents.IsArray() {
		contents = doc.Get("contents")
	}
	return antigravityContentsHasClaudeToolProvenanceID(contents)
}

func antigravityContentsHasClaudeToolProvenanceID(contents ojson.Result) bool {
	if !contents.IsArray() {
		return false
	}
	found := false
	contents.ForEach(func(_, content ojson.Result) bool {
		parts := content.Get("parts")
		hasReservedID := func(part ojson.Result) bool {
			for _, path := range []string{"functionCall.id", "functionResponse.id"} {
				if util.IsGeminiClaudeToolUseID(part.Get(path).String()) {
					return true
				}
			}
			return false
		}
		if parts.IsArray() {
			parts.ForEach(func(_, part ojson.Result) bool {
				found = hasReservedID(part)
				return !found
			})
		} else if parts.Type != ojson.Null {
			// Result.Array returns a non-array JSON value as one item.
			found = hasReservedID(parts)
		}
		return !found
	})
	return found
}

// antigravitySyntheticToolCallID derives a deterministic neutral call ID for a
// reserved Claude-facing provenance ID that could not be resolved back to its
// provider-native call. It is stable across turns and never lands in the reserved
// namespace, so call/response pairs stay consistent without impersonating a
// provider-issued ID.
func antigravitySyntheticToolCallID(reservedID string) string {
	sum := sha256.Sum256([]byte("antigravity-degraded-tool-call\x00" + reservedID))
	return fmt.Sprintf("call_%x", sum[:6])
}

// degradeAntigravityClaudeToolProvenanceIDs rewrites unresolved reserved tool
// provenance IDs to neutral synthetic IDs so a conversation survives a replay
// ledger miss instead of failing closed forever.
//
// The same reserved ID always maps to the same synthetic ID, so functionCall and
// functionResponse stay paired. Stale thought signatures on degraded calls are replaced
// with the bypass sentinel (GeminiSkipThoughtSignatureValidator) to prevent signature
// validation failures across accounts or synthetic IDs. Calls left with no signature at
// all get the leading bypass sentinel from antigravityRepairUnsignedFirstFunctionCalls.
// Every other part is left alone, preserving the native parallel-call shape.
func degradeAntigravityClaudeToolProvenanceIDs(payload []byte) ([]byte, int) {
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return payload, 0
	}
	type partReplacement struct {
		start int
		end   int
		data  []byte
	}
	replacements := make([]partReplacement, 0)
	for _, content := range contents.Array() {
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		seenFunctionCallInTurn := false
		for _, part := range parts.Array() {
			if fc := part.Get("functionCall"); fc.Exists() {
				isFirstFC := !seenFunctionCallInTurn
				seenFunctionCallInTurn = true
				id := strings.TrimSpace(fc.Get("id").String())
				if !util.IsGeminiClaudeToolUseID(id) {
					continue
				}
				partDoc := ojson.NewDoc([]byte(part.Raw))
				_ = partDoc.Set("functionCall.id", antigravitySyntheticToolCallID(id))
				if part.Get("thoughtSignature").Exists() && part.Get("thoughtSignature").String() != "" {
					if isFirstFC {
						_ = partDoc.Set("thoughtSignature", internalsignature.GeminiSkipThoughtSignatureValidator)
					} else {
						_ = partDoc.Delete("thoughtSignature")
					}
				}
				replacements = append(replacements, partReplacement{
					start: part.Index,
					end:   part.Index + len(part.Raw),
					data:  partDoc.Bytes(),
				})
				continue
			}
			if fr := part.Get("functionResponse"); fr.Exists() {
				id := strings.TrimSpace(fr.Get("id").String())
				if !util.IsGeminiClaudeToolUseID(id) {
					continue
				}
				updatedPart, _ := ojson.SetBytes([]byte(part.Raw), "functionResponse.id", antigravitySyntheticToolCallID(id))
				replacements = append(replacements, partReplacement{
					start: part.Index,
					end:   part.Index + len(part.Raw),
					data:  updatedPart,
				})
			}
		}
	}
	if len(replacements) == 0 {
		return payload, 0
	}

	// Mutate each small part independently, then copy the full request only once.
	outputSize := len(payload)
	for _, replacement := range replacements {
		outputSize += len(replacement.data) - (replacement.end - replacement.start)
	}
	out := make([]byte, 0, outputSize)
	last := 0
	for _, replacement := range replacements {
		if replacement.start <= last || replacement.end > len(payload) {
			return payload, 0
		}
		out = append(out, payload[last:replacement.start]...)
		out = append(out, replacement.data...)
		last = replacement.end
	}
	out = append(out, payload[last:]...)
	return out, len(replacements)
}

// antigravityRepairUnsignedFirstFunctionCalls restores Gemini's bypass sentinel on
// the first function call of any model turn that replay left completely unsigned.
//
// Gemini rejects a model turn whose leading functionCall carries no
// thoughtSignature. The request-level sanitizer enforces that invariant, but it
// runs before reasoning replay, and replay can legitimately drop a signature
// afterwards: a degraded call loses one, and an identity-only restore on drifted
// context deliberately declines to replay one. Only a missing signature is filled
// in here, so native signatures are never touched.
func antigravityRepairUnsignedFirstFunctionCalls(payload []byte) []byte {
	doc := ojson.NewDoc(payload)
	if !antigravityRepairUnsignedFirstFunctionCallsDoc(doc) {
		return payload
	}
	return doc.Bytes()
}

func antigravityRepairUnsignedFirstFunctionCallsDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	contents := doc.Get("request.contents")
	if !contents.IsArray() {
		return false
	}
	changed := false
	contents.ForEach(func(contentIndex, content ojson.Result) bool {
		if !strings.EqualFold(strings.TrimSpace(content.Get("role").String()), "model") {
			return true
		}
		parts := content.Get("parts")
		if !parts.IsArray() {
			return true
		}
		parts.ForEach(func(partIndex, part ojson.Result) bool {
			if !part.Get("functionCall").IsObject() && !part.Get("function_call").IsObject() {
				return true
			}
			if antigravityNativePartThoughtSignature(part) == "" {
				path := fmt.Sprintf(
					"request.contents.%d.parts.%d.thoughtSignature",
					contentIndex.Int(),
					partIndex.Int(),
				)
				if doc.Set(path, internalsignature.GeminiSkipThoughtSignatureValidator) == nil {
					changed = true
				}
			}
			// Only the first function call of a turn needs a signature; siblings stay
			// unsigned to preserve the native parallel-call shape.
			return false
		})
		return true
	})
	return changed
}

func antigravityCanonicalReplayJSON(raw []byte) []byte {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return bytes.TrimSpace(raw)
	}
	canonical, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return bytes.TrimSpace(raw)
	}
	return canonical
}

func antigravitySetReplayItemContextHashValue(item []byte, contextHash string) []byte {
	if contextHash != "" {
		item, _ = ojson.SetBytes(item, "contextHash", contextHash)
	}
	return item
}

func antigravitySetReplayItemCompactionContextHashValue(item []byte, compactionContextHash string) []byte {
	if compactionContextHash != "" {
		item, _ = ojson.SetBytes(item, "compactionContextHash", compactionContextHash)
	}
	return item
}

func antigravityExistingReplayPartPath(payload []byte, contentIndex int, partIndex int) (string, bool) {
	if contentIndex < 0 || partIndex < 0 {
		return "", false
	}
	partsPath := fmt.Sprintf("request.contents.%d.parts", contentIndex)
	parts := ojson.GetBytesNoCopy(payload, partsPath)
	if !parts.IsArray() {
		return "", false
	}
	arr := parts.Array()
	if partIndex >= len(arr) || arr[partIndex].Type == ojson.Null {
		return "", false
	}
	return fmt.Sprintf("%s.%d", partsPath, partIndex), true
}

func antigravityReplayPartWritePath(payload []byte, contentIndex int, partIndex int) string {
	if path, ok := antigravityExistingReplayPartPath(payload, contentIndex, partIndex); ok {
		return path
	}
	partsPath := fmt.Sprintf("request.contents.%d.parts", contentIndex)
	if ojson.GetBytesNoCopy(payload, partsPath).IsArray() {
		return partsPath + ".-1"
	}
	return partsPath + ".0"
}

// insertAntigravityReasoningReplayItemsWithSchemas applies items sequentially.
// index must describe payload on entry and is rebuilt after any mutation so each
// item observes exactly the payload the previous item produced.
func insertAntigravityReasoningReplayItemsWithSchemas(index *antigravityReplayRequestIndex, payload []byte, items [][]byte, toolSchemas map[string]any) ([]byte, bool) {
	out := payload
	changed := false
	// The index only exists to serve later items in this loop, so it is refreshed
	// after a mutation exclusively when a successor still has to read it. Callers
	// receive no index back and must rebuild their own if they keep using one.
	for itemIndex, item := range items {
		hasSuccessor := itemIndex+1 < len(items)
		itemResult := util.ParseGJSONBytesNoCopy(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "thought_signature":
			sig := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
			if sig == "" {
				continue
			}
			partPath, exists := index.thoughtSignatureReplayPartPath(itemResult)
			if !exists {
				continue
			}
			if antigravityPartHasNativeThoughtSignature(ojson.GetBytesNoCopy(out, partPath)) {
				continue
			}
			path := partPath + ".thoughtSignature"
			ci := int(itemResult.Get("contentIndex").Int())
			out = antigravityRemoveThoughtSignatureFromOtherParts(out, ci, sig, partPath)
			doc := ojson.NewDoc(out)
			deleteAntigravityPartThoughtSignatureFieldsDoc(doc, partPath)
			if errSet := doc.Set(path, sig); errSet != nil {
				// antigravityRemoveThoughtSignatureFromOtherParts may already have
				// rewritten out, so the index has to be refreshed regardless.
				if hasSuccessor {
					index = newAntigravityReplayRequestIndexWithOptions(out, index.logTracker, index.compactionLookup)
				}
				continue
			}
			out = doc.Bytes()
			changed = true
			if hasSuccessor {
				index = newAntigravityReplayRequestIndexWithOptions(out, index.logTracker, index.compactionLookup)
			}
		case "function_call_part":
			updated, ok := mergeAntigravityFunctionCallPartReplayWithSchemas(index, out, itemResult, toolSchemas)
			if ok {
				out = updated
				changed = true
				if hasSuccessor {
					index = newAntigravityReplayRequestIndexWithOptions(out, index.logTracker, index.compactionLookup)
				}
			}
		}
	}
	return out, changed
}

func antigravityNativeFunctionCallJSON(itemResult ojson.Result, fallbackID string) ([]byte, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	if name == "" || !args.Exists() {
		return nil, false
	}
	fcDoc := ojson.NewDoc([]byte(`{"name":""}`))
	_ = fcDoc.Set("name", name)
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = fallbackID
	}
	if callID != "" {
		_ = fcDoc.Set("id", callID)
	}
	if args.Type == ojson.String {
		if parsed := ojson.Parse(args.String()); parsed.Exists() {
			_ = fcDoc.SetRawBytes("args", []byte(parsed.Raw))
		} else {
			_ = fcDoc.Set("args", args.String())
		}
	} else {
		_ = fcDoc.SetRawBytes("args", []byte(args.Raw))
	}
	return fcDoc.Bytes(), true
}

func antigravityFunctionResponsesCanRestoreID(payload []byte, currentID, nativeName string) bool {
	if currentID == "" {
		return true
	}
	contents := util.GetGJSONBytesNoCopy(payload, "request.contents")
	if !contents.IsArray() {
		return false
	}
	valid := true
	contents.ForEach(func(_, content ojson.Result) bool {
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			response := part.Get("functionResponse")
			if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
				return true
			}
			name := strings.TrimSpace(response.Get("name").String())
			valid = name == "" || name == "unknown" || name == nativeName
			return valid
		})
		return valid
	})
	return valid
}

// restoreAntigravityNativeFunctionCallReplay rewrites one function call part back
// to its provider-native identity. allowSignature reports whether the cached
// thoughtSignature may be replayed as well; identity-only restores pass false
// because the surrounding context no longer matches the one the signature was
// issued for.
func restoreAntigravityNativeFunctionCallReplay(payload []byte, contentIndex, partIndex int, itemResult ojson.Result, allowLegacyIDRestore, allowSignature bool) ([]byte, bool) {
	partPath := fmt.Sprintf("request.contents.%d.parts.%d", contentIndex, partIndex)
	currentCall := ojson.GetBytesNoCopy(payload, partPath+".functionCall")
	if !currentCall.Exists() {
		return payload, false
	}
	currentID := strings.TrimSpace(currentCall.Get("id").String())
	nativeID := strings.TrimSpace(itemResult.Get("call_id").String())
	nativeName := strings.TrimSpace(itemResult.Get("name").String())
	restoreIdentity := currentID == nativeID || util.IsGeminiClaudeToolUseID(currentID) || allowLegacyIDRestore
	if !restoreIdentity {
		signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
		if !allowSignature || signature == "" || antigravityHasNativeThoughtSignature(ojson.GetBytesNoCopy(payload, partPath+".thoughtSignature").String()) {
			return payload, false
		}
		payload = antigravityRemoveThoughtSignatureFromOtherParts(payload, contentIndex, signature, partPath)
		doc := ojson.NewDoc(payload)
		deleteAntigravityPartThoughtSignatureFieldsDoc(doc, partPath)
		if errSet := doc.Set(partPath+".thoughtSignature", signature); errSet != nil {
			return payload, false
		}
		return doc.Bytes(), true
	}
	if currentID != nativeID && !antigravityFunctionResponsesCanRestoreID(payload, currentID, nativeName) {
		return payload, false
	}
	nativeCall, okCall := antigravityNativeFunctionCallJSON(itemResult, currentID)
	if !okCall {
		return payload, false
	}
	doc := ojson.NewDoc(payload)
	if errSet := doc.SetRawBytes(partPath+".functionCall", nativeCall); errSet != nil {
		return payload, false
	}
	deleteAntigravityPartThoughtSignatureFieldsDoc(doc, partPath)
	if signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String()); allowSignature && signature != "" {
		partsPath := fmt.Sprintf("request.contents.%d.parts", contentIndex)
		if parts := doc.Get(partsPath); parts.IsArray() {
			for idx, part := range parts.Array() {
				otherPath := fmt.Sprintf("%s.%d", partsPath, idx)
				if otherPath == partPath || antigravityNativePartThoughtSignature(part) != signature {
					continue
				}
				deleteAntigravityPartThoughtSignatureFieldsDoc(doc, otherPath)
			}
		}
		_ = doc.Set(partPath+".thoughtSignature", signature)
	}
	if currentID != "" && nativeID != "" && currentID != nativeID {
		contents := doc.Get("request.contents")
		contents.ForEach(func(contentKey, content ojson.Result) bool {
			content.Get("parts").ForEach(func(partKey, part ojson.Result) bool {
				response := part.Get("functionResponse")
				if !response.Exists() || strings.TrimSpace(response.Get("id").String()) != currentID {
					return true
				}
				responsePath := fmt.Sprintf("request.contents.%d.parts.%d.functionResponse", contentKey.Int(), partKey.Int())
				_ = doc.Set(responsePath+".id", nativeID)
				_ = doc.Set(responsePath+".name", nativeName)
				return true
			})
			return true
		})
	}
	out := doc.Bytes()
	return out, !bytes.Equal(out, payload)
}

// mergeAntigravityFunctionCallPartReplayWithSchemas locates the target call via
// index, which must describe exactly the payload passed alongside it. Every
// lookup happens before the first mutation, so one index is valid for the whole
// call.
func mergeAntigravityFunctionCallPartReplayWithSchemas(index *antigravityReplayRequestIndex, payload []byte, itemResult ojson.Result, toolSchemas map[string]any) ([]byte, bool) {
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	sig := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
	if name == "" || !args.Exists() {
		return payload, false
	}
	if location, exists := index.functionCallPartLocationForReplayWithSchemas(itemResult, toolSchemas); exists {
		_, allowLegacyIDRestore := toolSchemas[name]
		return restoreAntigravityNativeFunctionCallReplay(payload, location.contentIndex, location.partIndex, itemResult, allowLegacyIDRestore, true)
	}
	// The context drifted, but an exact opaque ID match still proves this call's
	// identity. Gemini validates a thought signature's own integrity and nothing
	// about the history around it, so the drift costs the signature nothing: restore
	// the native call and its signature rather than making the model re-reason.
	if location, exists := index.functionCallProvenanceLocation(itemResult, toolSchemas); exists {
		return restoreAntigravityNativeFunctionCallReplay(payload, location.contentIndex, location.partIndex, itemResult, false, true)
	}
	if callID != "" {
		stableID := util.GeminiClaudeToolUseID(callID, name, args.Raw)
		_, hasNativeID := index.functionCallPartLocation(callID)
		hasStableID := false
		if stableID != "" {
			_, hasStableID = index.functionCallPartLocation(stableID)
		}
		if hasNativeID || hasStableID {
			// The call is already in the history under its native or Claude-facing
			// ID, and neither lookup above accepted it, so the client changed it.
			// Never replay an opaque signature onto that changed call, and never
			// insert a second copy of it further down.
			return payload, false
		}
		if frIndex, currentResponseID, ok := index.functionResponseContentIndexForReplay(itemResult); ok {
			parallelModelIndex := frIndex - 1
			if parallelModelIndex >= 0 && strings.EqualFold(strings.TrimSpace(index.contents[parallelModelIndex].content.Get("role").String()), "model") && index.contextMatches(itemResult, parallelModelIndex) {
				if updated, appended := appendAntigravityFunctionCallToModelContent(payload, parallelModelIndex, name, callID, sig, args); appended {
					return restoreAntigravityFunctionResponseReplayIdentity(updated, currentResponseID, callID, name), true
				}
			}
			if index.contextMatches(itemResult, frIndex) {
				if updated, inserted := insertAntigravityModelFunctionCallBeforeContent(payload, frIndex, name, callID, sig, args); inserted {
					return restoreAntigravityFunctionResponseReplayIdentity(updated, currentResponseID, callID, name), true
				}
			}
		}
	} else {
		// Without a native call ID, only an exact semantic match is safe. Never
		// put an opaque signature on a different call at the old numeric slot.
		return payload, false
	}

	ci := antigravityReasoningReplayResolveContentIndex(payload, int(itemResult.Get("contentIndex").Int()))
	if ci < 0 || !index.contextMatches(itemResult, ci) {
		return payload, false
	}
	pi := int(itemResult.Get("partIndex").Int())
	out := payload
	changed := false

	partPath, exists := antigravityExistingReplayPartPath(out, ci, pi)
	if !exists {
		fc := map[string]any{"name": name}
		if callID != "" {
			fc["id"] = callID
		}
		if args.Type == ojson.String {
			fc["args"] = args.String()
		} else {
			var parsed any
			if json.Unmarshal([]byte(args.Raw), &parsed) == nil {
				fc["args"] = parsed
			}
		}
		part := map[string]any{"functionCall": fc}
		if sig != "" {
			part["thoughtSignature"] = sig
		}
		if updated, err := ojson.SetBytes(out, antigravityReplayPartWritePath(out, ci, pi), part); err == nil {
			return updated, true
		}
		return payload, false
	}

	pathSig := partPath + ".thoughtSignature"
	doc := ojson.NewDoc(out)
	if sig != "" && !antigravityHasNativeThoughtSignature(doc.Get(pathSig).String()) {
		partsPath := fmt.Sprintf("request.contents.%d.parts", ci)
		if parts := doc.Get(partsPath); parts.IsArray() {
			for idx, part := range parts.Array() {
				otherPath := fmt.Sprintf("%s.%d", partsPath, idx)
				if otherPath == partPath || antigravityNativePartThoughtSignature(part) != sig {
					continue
				}
				deleteAntigravityPartThoughtSignatureFieldsDoc(doc, otherPath)
			}
		}
		deleteAntigravityPartThoughtSignatureFieldsDoc(doc, partPath)
		if errSet := doc.Set(pathSig, sig); errSet == nil {
			changed = true
		}
	}
	pathFC := partPath + ".functionCall"
	if !doc.Get(pathFC).Exists() {
		fc := map[string]any{"name": name}
		if callID != "" {
			fc["id"] = callID
		}
		if args.Type == ojson.String {
			fc["args"] = args.String()
		} else {
			var parsed any
			if json.Unmarshal([]byte(args.Raw), &parsed) == nil {
				fc["args"] = parsed
			}
		}
		if errSet := doc.Set(pathFC, fc); errSet == nil {
			changed = true
		}
	}
	if changed {
		out = doc.Bytes()
	}
	return out, changed
}

type antigravityPendingThoughtSignature struct {
	signature  string
	targetKind string
}

type antigravityStreamingReplayToolCall struct {
	call      *translatorcommon.VertexStreamingToolCall
	partIndex int
	signature string
	rawChunks []string
}

type antigravityReasoningReplayAccumulator struct {
	scope                         antigravityReasoningReplayScope
	responseContextHash           string
	responseCompactionContextHash string
	items                         [][]byte
	seenFC                        map[string]bool
	seenSignatures                map[string]bool
	segmentOccurrences            map[string]int
	functionCallOccurrences       map[string]int
	contentIndex                  int
	nextPartIndex                 int
	visibleText                   strings.Builder
	thoughtText                   strings.Builder
	visiblePartIndex              int
	thoughtPartIndex              int
	lastResponseKind              string
	pendingSignatures             []antigravityPendingThoughtSignature
	pendingContinuationToks       []string
	activeStreamingFC             *antigravityStreamingReplayToolCall
	hasIncompleteFC               bool
	observedOutput                bool
	itemBytes                     int
	overflow                      bool
	terminal                      bool
	agyProjectedCalls             bool
	agyCallGroup                  antigravityReplayPartRange
	agyLayout                     antigravityAGYReplayLayout
}

// A strict detached carrier may bind only to a complete physical call run in
// this response, not to a gap left by a dropped/deduplicated response item.
type antigravityReplayPartRange struct {
	first, last int
	valid       bool
}

// contains reports whether a part index lies inside the range.
func (r antigravityReplayPartRange) contains(part int) bool {
	return r.valid && part >= r.first && part <= r.last
}

func (r *antigravityReplayPartRange) add(part int) {
	if !r.valid || r.last+1 != part {
		r.first = part
	}
	r.last, r.valid = part, true
}

func (c *antigravityStreamingReplayToolCall) Clone() *antigravityStreamingReplayToolCall {
	if c == nil {
		return nil
	}
	cloned := &antigravityStreamingReplayToolCall{
		partIndex: c.partIndex,
		signature: c.signature,
		rawChunks: append([]string(nil), c.rawChunks...),
	}
	if c.call != nil {
		call := translatorcommon.NewVertexStreamingToolCall(c.call.RawName, c.call.Name, c.call.UpstreamID, c.call.ID, c.call.Index)
		for _, raw := range c.rawChunks {
			_, _ = call.Assembler.PushFunctionCall(ojson.Parse(raw))
		}
		cloned.call = call
	}
	return cloned
}

func (a *antigravityReasoningReplayAccumulator) Clone() *antigravityReasoningReplayAccumulator {
	if a == nil {
		return nil
	}
	cloned := &antigravityReasoningReplayAccumulator{
		scope:                         a.scope,
		responseContextHash:           a.responseContextHash,
		responseCompactionContextHash: a.responseCompactionContextHash,
		seenFC:                        maps.Clone(a.seenFC),
		seenSignatures:                maps.Clone(a.seenSignatures),
		segmentOccurrences:            maps.Clone(a.segmentOccurrences),
		functionCallOccurrences:       maps.Clone(a.functionCallOccurrences),
		contentIndex:                  a.contentIndex,
		nextPartIndex:                 a.nextPartIndex,
		visiblePartIndex:              a.visiblePartIndex,
		thoughtPartIndex:              a.thoughtPartIndex,
		lastResponseKind:              a.lastResponseKind,
		pendingSignatures:             append([]antigravityPendingThoughtSignature(nil), a.pendingSignatures...),
		pendingContinuationToks:       append([]string(nil), a.pendingContinuationToks...),
		activeStreamingFC:             a.activeStreamingFC.Clone(),
		hasIncompleteFC:               a.hasIncompleteFC,
		observedOutput:                a.observedOutput,
		itemBytes:                     a.itemBytes,
		overflow:                      a.overflow,
		terminal:                      a.terminal,
		agyProjectedCalls:             a.agyProjectedCalls,
		agyCallGroup:                  a.agyCallGroup,
		agyLayout:                     a.agyLayout.clone(),
	}
	if a.items != nil {
		cloned.items = make([][]byte, len(a.items))
		for i, item := range a.items {
			cloned.items[i] = bytes.Clone(item)
		}
	}
	if a.visibleText.Len() > 0 {
		cloned.visibleText.WriteString(a.visibleText.String())
	}
	if a.thoughtText.Len() > 0 {
		cloned.thoughtText.WriteString(a.thoughtText.String())
	}
	return cloned
}

func (a *antigravityReasoningReplayAccumulator) recordPendingContinuationToken(token string) {
	if a == nil {
		return
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return
	}
	for _, existing := range a.pendingContinuationToks {
		if existing == token {
			return
		}
	}
	a.pendingContinuationToks = append(a.pendingContinuationToks, token)
}

func newAntigravityReasoningReplayAccumulator(scope antigravityReasoningReplayScope, requestPayload []byte) *antigravityReasoningReplayAccumulator {
	if !scope.valid() {
		return nil
	}
	index := newAntigravityReplayRequestIndex(requestPayload)
	contentIndex, basePartIndex := index.pendingModelContentIndex()
	items := index.reasoningReplayItemsFromRequest()
	// Keep the original raw record when the restored call appears in the
	// next snapshot, rather than making it eligible for generic replay.
	for _, restored := range scope.agyRestored {
		item := ojson.ParseBytes(restored.raw)
		for i, snapshot := range items {
			part := ojson.ParseBytes(snapshot)
			if part.Get("type").String() == "function_call_part" && part.Get("thoughtSignature").String() == item.Get("thoughtSignature").String() &&
				part.Get("call_id").String() == item.Get("call_id").String() &&
				part.Get("contentIndex").Int() == int64(restored.location.contentIndex) && part.Get("partIndex").Int() == int64(restored.location.partIndex) {
				items[i] = restored.raw
			}
		}
	}
	responseContextHash := index.contextFingerprint(contentIndex)
	responseCompactionContextHash := ""
	if scope.openAIChat {
		responseContextHash = index.openAIChatContextFingerprint(contentIndex)
		for itemIndex, item := range items {
			cachedContentIndex := int(ojson.GetBytesNoCopy(item, "contentIndex").Int())
			items[itemIndex] = antigravitySetReplayItemContextHashValue(item, index.openAIChatContextFingerprint(cachedContentIndex))
		}
	} else if scope.recordCompactionContextHash {
		responseCompactionContextHash = index.compactionContextFingerprint(contentIndex)
		for itemIndex, item := range items {
			cachedContentIndex := int(ojson.GetBytesNoCopy(item, "contentIndex").Int())
			items[itemIndex] = antigravitySetReplayItemCompactionContextHashValue(item, index.compactionContextFingerprint(cachedContentIndex))
		}
	}
	seenSignatures := make(map[string]bool, len(items))
	for _, item := range items {
		itemResult := util.ParseGJSONBytesNoCopy(item)
		if signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String()); signature != "" {
			seenSignatures[strings.Clone(signature)] = true
		}
	}
	itemBytes := 0
	for _, item := range items {
		itemBytes += len(item)
	}
	segmentOccurrences := make(map[string]int)
	functionCallOccurrences := make(map[string]int)
	var agyLayout antigravityAGYReplayLayout
	if contentIndex >= 0 && contentIndex < len(index.contents) {
		for _, part := range index.contents[contentIndex].parts {
			if fc, ok := antigravityPartFunctionCall(part); ok {
				if scope.agyCapture {
					agyLayout.call(fc)
				}
				key := antigravityFunctionCallKey(fc.Get("name").String(), fc.Get("args").Raw, "")
				if key != "" {
					functionCallOccurrences[key]++
				}
				continue
			}
			if scope.agyCapture {
				agyLayout.observeNonCall(part)
			}
			if kind, fingerprint := antigravityReplayPartFingerprint(part); fingerprint != "" {
				segmentOccurrences[kind+"\x00"+fingerprint]++
			}
		}
	}
	return &antigravityReasoningReplayAccumulator{
		scope:                         scope,
		responseContextHash:           responseContextHash,
		responseCompactionContextHash: responseCompactionContextHash,
		agyProjectedCalls:             scope.agyCapture,
		agyLayout:                     agyLayout,
		items:                         items,
		seenFC:                        make(map[string]bool),
		seenSignatures:                seenSignatures,
		segmentOccurrences:            segmentOccurrences,
		functionCallOccurrences:       functionCallOccurrences,
		contentIndex:                  contentIndex,
		nextPartIndex:                 basePartIndex,
		visiblePartIndex:              -1,
		thoughtPartIndex:              -1,
		itemBytes:                     itemBytes,
		overflow:                      len(items) > internalcache.AntigravityReasoningReplayCacheMaxItemsPerEntry || itemBytes > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry,
	}
}

func antigravityReasoningReplayItemsFromRequest(payload []byte) [][]byte {
	return newAntigravityReplayRequestIndex(payload).reasoningReplayItemsFromRequest()
}

func (i *antigravityReplayRequestIndex) reasoningReplayItemsFromRequest() [][]byte {
	// Invalid contents yield a nil slice while a valid but empty array yields an
	// empty non-nil slice, matching the pre-index behavior exactly.
	if i == nil || !i.validContents {
		return nil
	}
	items := make([][]byte, 0)
	for contentIndex, content := range i.contents {
		if !strings.EqualFold(strings.TrimSpace(content.content.Get("role").String()), "model") || len(content.parts) == 0 {
			continue
		}
		functionCallOccurrences := make(map[string]int)
		for partIndex, part := range content.parts {
			signature := antigravityNativePartThoughtSignature(part)
			if !antigravityHasNativeThoughtSignature(signature) {
				signature = ""
			}
			if functionCall, ok := antigravityPartFunctionCall(part); ok {
				key := antigravityFunctionCallKey(functionCall.Get("name").String(), functionCall.Get("args").Raw, "")
				occurrence := functionCallOccurrences[key]
				if key != "" {
					functionCallOccurrences[key] = occurrence + 1
				}
				if item := buildAntigravityFunctionCallPartItem(contentIndex, partIndex, occurrence, functionCall, signature); len(item) > 0 {
					items = append(items, antigravitySetReplayItemContextHashValue(item, i.contextFingerprint(contentIndex)))
				}
				continue
			}
			if antigravityPartHasFunctionResponse(part) || signature == "" {
				continue
			}
			targetPart := part
			targetPartIndex := partIndex
			kind, fingerprint := antigravityReplayPartFingerprint(targetPart)
			if fingerprint == "" && partIndex > 0 {
				targetPartIndex = partIndex - 1
				targetPart = content.parts[targetPartIndex]
				kind, fingerprint = antigravityReplayPartFingerprint(targetPart)
			}
			if fingerprint == "" {
				continue
			}
			item := buildAntigravityThoughtSignatureItem(contentIndex, targetPartIndex, signature, kind, fingerprint)
			item, _ = ojson.SetBytes(item, "targetOccurrence", antigravityReplayPartOccurrence(content.parts, targetPartIndex, kind, fingerprint))
			items = append(items, antigravitySetReplayItemContextHashValue(item, i.contextFingerprint(contentIndex)))
		}
	}
	return items
}

func (a *antigravityReasoningReplayAccumulator) appendItem(item []byte) {
	if a == nil || len(item) == 0 || a.overflow {
		return
	}
	if len(a.items)+1 > internalcache.AntigravityReasoningReplayCacheMaxItemsPerEntry || a.itemBytes+len(item) > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry {
		a.overflow = true
		return
	}
	a.items = append(a.items, item)
	a.itemBytes += len(item)
}

func (a *antigravityReasoningReplayAccumulator) attachDetachedSignatureToLastFunctionCall(signature string, carrierPartIndex int) bool {
	if a == nil || signature == "" {
		return false
	}
	if a.agyProjectedCalls {
		if a.attachAGYDetachedSignatureToLeadingCall(signature, carrierPartIndex) {
			return true
		}
		// A projected MCP group that fails its strict boundary must not fall
		// back onto an older call. The fallback is suppressed only when the call
		// the carrier directly follows belongs to the projected group. An earlier
		// MCP group separated from this carrier by text or a native built-in does
		// not suppress it, so a native built-in later in the same turn keeps its
		// detached signature.
		if a.agyCallGroup.valid && a.agyCallGroup.contains(carrierPartIndex-1) {
			return false
		}
	}
	if a.activeStreamingFC != nil {
		if a.activeStreamingFC.signature != "" {
			return false
		}
		if a.itemBytes+len(signature) > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry {
			a.overflow = true
			return false
		}
		a.activeStreamingFC.signature = signature
		return true
	}
	for itemIndex := len(a.items) - 1; itemIndex >= 0; itemIndex-- {
		item := util.ParseGJSONBytesNoCopy(a.items[itemIndex])
		if a.agyProjectedCalls && item.Get("contentIndex").Int() != int64(a.contentIndex) {
			continue
		}
		switch item.Get("type").String() {
		case "function_call_part", antigravityAGYAggregateCall:
		default:
			continue
		}
		return a.setDetachedFunctionCallSignature(itemIndex, signature)
	}
	return false
}

// Match only the contiguous, completely observed projected call group next
// to the carrier. Any gap, missing item or existing signature makes the
// carrier ambiguous rather than moving it onto a sibling or older turn.
func (a *antigravityReasoningReplayAccumulator) attachAGYDetachedSignatureToLeadingCall(signature string, carrierPartIndex int) bool {
	group := a.agyCallGroup
	if a.activeStreamingFC != nil || !group.valid || group.last+1 != carrierPartIndex {
		return false
	}
	for i, expected := len(a.items)-1, group.last; expected >= group.first; i, expected = i-1, expected-1 {
		if i < 0 {
			return false
		}
		item := ojson.ParseBytes(a.items[i])
		part := item.Get("partIndex")
		if item.Get("contentIndex").Int() != int64(a.contentIndex) || part.Type != ojson.Number || part.Int() != int64(expected) ||
			item.Get("type").String() != antigravityAGYAggregateCall || item.Get("thoughtSignature").String() != "" {
			return false
		}
		if expected == group.first {
			return a.setDetachedFunctionCallSignature(i, signature)
		}
	}
	return false
}

func (a *antigravityReasoningReplayAccumulator) setDetachedFunctionCallSignature(itemIndex int, signature string) bool {
	if strings.TrimSpace(ojson.GetBytes(a.items[itemIndex], "thoughtSignature").String()) != "" {
		return false
	}
	itemDoc := ojson.NewDoc(a.items[itemIndex])
	if errSet := itemDoc.Set("thoughtSignature", signature); errSet != nil {
		return false
	}
	updated := itemDoc.Bytes()
	delta := len(updated) - len(a.items[itemIndex])
	if a.itemBytes+delta > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry {
		a.overflow = true
		return false
	}
	a.items[itemIndex] = updated
	a.itemBytes += delta
	return true
}

func (a *antigravityReasoningReplayAccumulator) ObserveSSELine(line []byte) {
	if a == nil {
		return
	}
	payload := helps.JSONPayload(line)
	if payload == nil {
		return
	}
	a.observeResponsePayload(payload)
}

func (a *antigravityReasoningReplayAccumulator) claimPrecedingTurnThoughtSignature() string {
	if a == nil {
		return ""
	}
	for itemIndex := range a.items {
		item := util.ParseGJSONBytesNoCopy(a.items[itemIndex])
		if (item.Get("type").String() == "function_call_part" || item.Get("type").String() == antigravityAGYAggregateCall) &&
			int(item.Get("contentIndex").Int()) == a.contentIndex &&
			strings.TrimSpace(item.Get("thoughtSignature").String()) != "" {
			return ""
		}
	}
	for itemIndex := len(a.items) - 1; itemIndex >= 0; itemIndex-- {
		item := util.ParseGJSONBytesNoCopy(a.items[itemIndex])
		if item.Get("type").String() != "thought_signature" ||
			int(item.Get("contentIndex").Int()) != a.contentIndex ||
			item.Get("targetKind").String() != "thought" {
			continue
		}
		if sig := strings.TrimSpace(item.Get("thoughtSignature").String()); sig != "" {
			return strings.Clone(sig)
		}
	}
	return ""
}

func (a *antigravityReasoningReplayAccumulator) observeResponsePayload(payload []byte) {
	if helps.HasTerminalAntigravityFinishReason(payload) {
		a.terminal = true
	}
	parts := ojson.GetBytesNoCopy(payload, "response.candidates.0.content.parts")
	if !parts.IsArray() {
		parts = ojson.GetBytesNoCopy(payload, "candidates.0.content.parts")
	}
	if !parts.IsArray() {
		return
	}
	parts.ForEach(func(_, part ojson.Result) bool {
		pi := a.nextPartIndex
		a.nextPartIndex++
		signature := strings.Clone(antigravityNativePartThoughtSignature(part))
		if !antigravityHasNativeThoughtSignature(signature) {
			signature = ""
		}
		if fc, ok := antigravityPartFunctionCall(part); ok {
			if a.agyProjectedCalls {
				a.agyCallGroup.add(pi)
			}
			a.observeFunctionCallPart(pi, fc, signature)
			return true
		}
		if a.agyProjectedCalls {
			a.agyLayout.observeNonCall(part)
		}
		if antigravityPartHasFunctionResponse(part) {
			return true
		}
		if a.activeStreamingFC != nil {
			text := part.Get("text")
			hasSemanticText := text.Exists() && text.String() != ""
			if hasSemanticText {
				a.hasIncompleteFC = true
				a.activeStreamingFC = nil
			}
		}

		targetKind := ""
		if part.Get("thought").Bool() {
			targetKind = "thought"
		}
		text := part.Get("text")
		hasSemanticText := text.Exists() && text.String() != ""
		signatureOnly := signature != "" && !hasSemanticText
		if signatureOnly && a.lastResponseKind == "function_call" {
			if !a.seenSignatures[signature] && a.attachDetachedSignatureToLastFunctionCall(signature, pi) {
				a.seenSignatures[signature] = true
			}
			return true
		}
		if hasSemanticText {
			a.observedOutput = true
			if targetKind != "thought" {
				targetKind = "text"
			}
			if signature != "" {
				remainingPending := a.pendingSignatures[:0]
				for _, pending := range a.pendingSignatures {
					unboundPrefix := pending.targetKind == ""
					if pending.targetKind == targetKind {
						unboundPrefix = (targetKind == "text" && a.visibleText.Len() == 0) || (targetKind == "thought" && a.thoughtText.Len() == 0)
					}
					if unboundPrefix {
						if pending.signature == signature {
							delete(a.seenSignatures, signature)
						}
						continue
					}
					remainingPending = append(remainingPending, pending)
				}
				a.pendingSignatures = remainingPending
				for _, pending := range a.pendingSignatures {
					if pending.targetKind == targetKind && pending.signature != signature {
						a.flushPendingThoughtSignaturesForKind(targetKind)
						break
					}
				}
			}
			if a.lastResponseKind != "" && a.lastResponseKind != targetKind && (a.lastResponseKind == "text" || a.lastResponseKind == "thought") {
				a.flushPendingThoughtSignaturesForKind(a.lastResponseKind)
			}
			if targetKind == "thought" {
				if a.thoughtText.Len() == 0 {
					a.thoughtPartIndex = pi
				}
				a.thoughtText.WriteString(text.String())
			} else {
				if a.visibleText.Len() == 0 {
					a.visiblePartIndex = pi
				}
				a.visibleText.WriteString(text.String())
			}
			a.lastResponseKind = targetKind
		} else if antigravityReplayPartHasNonTextOutput(part) {
			a.observedOutput = true
		}
		acceptedSignature := false
		if signature != "" && !a.seenSignatures[signature] {
			if targetKind == "" {
				targetKind = a.lastResponseKind
			}
			unmatchedDetachedCarrier := signatureOnly && a.lastResponseKind == targetKind && ((targetKind == "text" && a.visibleText.Len() == 0) || (targetKind == "thought" && a.thoughtText.Len() == 0))
			if unmatchedDetachedCarrier {
				a.seenSignatures[signature] = true
			} else if len(a.pendingSignatures)+len(a.items)+1 > internalcache.AntigravityReasoningReplayCacheMaxItemsPerEntry || a.itemBytes+len(signature) > internalcache.AntigravityReasoningReplayCacheMaxBytesPerEntry {
				a.overflow = true
				a.seenSignatures[signature] = true
			} else {
				a.pendingSignatures = append(a.pendingSignatures, antigravityPendingThoughtSignature{signature: signature, targetKind: targetKind})
				a.seenSignatures[signature] = true
				acceptedSignature = true
			}
		}
		if acceptedSignature && (signatureOnly || hasSemanticText) {
			switch targetKind {
			case "text":
				if a.visibleText.Len() > 0 {
					a.flushPendingThoughtSignaturesForKind("text")
				}
			case "thought":
				if a.thoughtText.Len() > 0 {
					a.flushPendingThoughtSignaturesForKind("thought")
				}
			}
		}
		return true
	})
}

func buildAntigravityThoughtSignatureItem(contentIndex, partIndex int, signature, targetKind, targetHash string) []byte {
	item := []byte(fmt.Sprintf(`{"type":"thought_signature","thoughtSignature":%q,"contentIndex":%d,"partIndex":%d}`,
		signature, contentIndex, partIndex))
	if targetKind == "" && targetHash == "" {
		return item
	}
	itemDoc := ojson.NewDoc(item)
	if targetKind != "" {
		_ = itemDoc.Set("targetKind", targetKind)
	}
	if targetHash != "" {
		_ = itemDoc.Set("targetHash", targetHash)
	}
	return itemDoc.Bytes()
}

func buildAntigravityFunctionCallPartItem(contentIndex, partIndex, targetOccurrence int, fc ojson.Result, signature string) []byte {
	item := map[string]any{
		"type":             "function_call_part",
		"contentIndex":     contentIndex,
		"partIndex":        partIndex,
		"targetOccurrence": targetOccurrence,
		"name":             fc.Get("name").String(),
	}
	if id := strings.TrimSpace(fc.Get("id").String()); id != "" {
		item["call_id"] = id
	}
	if args := fc.Get("args"); args.Exists() {
		if args.Type == ojson.String {
			item["args"] = args.String()
		} else {
			item["args"] = json.RawMessage(args.Raw)
		}
	}
	if signature != "" {
		item["thoughtSignature"] = signature
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return nil
	}
	return raw
}

func (a *antigravityReasoningReplayAccumulator) flushPendingThoughtSignaturesForKind(targetKind string) {
	if a == nil || (targetKind != "text" && targetKind != "thought") {
		return
	}
	text := a.visibleText.String()
	partIndex := a.visiblePartIndex
	if targetKind == "thought" {
		text = a.thoughtText.String()
		partIndex = a.thoughtPartIndex
	}
	targetHash := ""
	targetOccurrence := 0
	if text != "" {
		sum := sha256.Sum256([]byte(targetKind + "\x00" + text))
		targetHash = fmt.Sprintf("%x", sum[:])
		occurrenceKey := targetKind + "\x00" + targetHash
		targetOccurrence = a.segmentOccurrences[occurrenceKey]
		a.segmentOccurrences[occurrenceKey] = targetOccurrence + 1
	}
	remaining := a.pendingSignatures[:0]
	for _, pending := range a.pendingSignatures {
		if pending.targetKind != targetKind || targetHash == "" {
			remaining = append(remaining, pending)
			continue
		}
		item := buildAntigravityThoughtSignatureItem(a.contentIndex, partIndex, pending.signature, targetKind, targetHash)
		item, _ = ojson.SetBytes(item, "targetOccurrence", targetOccurrence)
		item = antigravitySetReplayItemContextHashValue(item, a.responseContextHash)
		item = antigravitySetReplayItemCompactionContextHashValue(item, a.responseCompactionContextHash)
		a.appendItem(item)
	}
	a.pendingSignatures = remaining
	if targetKind == "thought" {
		a.thoughtText.Reset()
		a.thoughtPartIndex = -1
	} else {
		a.visibleText.Reset()
		a.visiblePartIndex = -1
	}
}

func (a *antigravityReasoningReplayAccumulator) appendPendingThoughtSignatures() {
	if a == nil {
		return
	}
	for index := range a.pendingSignatures {
		if a.pendingSignatures[index].targetKind != "" {
			continue
		}
		switch {
		case a.lastResponseKind == "text" && a.visibleText.Len() > 0:
			a.pendingSignatures[index].targetKind = "text"
		case a.lastResponseKind == "thought" && a.thoughtText.Len() > 0:
			a.pendingSignatures[index].targetKind = "thought"
		case a.visibleText.Len() > 0:
			a.pendingSignatures[index].targetKind = "text"
		case a.thoughtText.Len() > 0:
			a.pendingSignatures[index].targetKind = "thought"
		}
	}
	a.flushPendingThoughtSignaturesForKind("thought")
	a.flushPendingThoughtSignaturesForKind("text")
	a.pendingSignatures = nil
}

func (a *antigravityReasoningReplayAccumulator) resolveFunctionCallSignature(signature string) string {
	if a.lastResponseKind == "text" || a.lastResponseKind == "thought" {
		a.flushPendingThoughtSignaturesForKind(a.lastResponseKind)
	}
	if signature != "" {
		remainingPending := a.pendingSignatures[:0]
		for _, pending := range a.pendingSignatures {
			if pending.targetKind != "" {
				remainingPending = append(remainingPending, pending)
			}
		}
		a.pendingSignatures = remainingPending
	}
	if signature == "" {
		for pendingIndex := len(a.pendingSignatures) - 1; pendingIndex >= 0; pendingIndex-- {
			if a.pendingSignatures[pendingIndex].targetKind == "" {
				signature = a.pendingSignatures[pendingIndex].signature
				a.pendingSignatures = append(a.pendingSignatures[:pendingIndex], a.pendingSignatures[pendingIndex+1:]...)
				break
			}
		}
	}
	if signature == "" {
		signature = a.claimPrecedingTurnThoughtSignature()
	}
	return signature
}

func (a *antigravityReasoningReplayAccumulator) recordCompletedFunctionCall(pi int, fc ojson.Result, signature string) {
	layoutAnchor := ""
	if a.agyProjectedCalls {
		layoutAnchor = a.agyLayout.call(fc)
	}
	keys := antigravityReplayToolCallKeysFromPart(fc)
	for _, key := range keys {
		dedupeKey := key + "\x00" + signature
		if signature == "" {
			dedupeKey = fmt.Sprintf("%s\x00part:%d", key, pi)
		}
		if a.seenFC[dedupeKey] {
			return
		}
		a.seenFC[dedupeKey] = true
	}
	occurrenceKey := antigravityFunctionCallKey(fc.Get("name").String(), fc.Get("args").Raw, "")
	occurrence := a.functionCallOccurrences[occurrenceKey]
	if occurrenceKey != "" {
		a.functionCallOccurrences[occurrenceKey] = occurrence + 1
	}
	item := buildAntigravityFunctionCallPartItem(a.contentIndex, pi, occurrence, fc, signature)
	if len(item) > 0 {
		if a.agyProjectedCalls && fc.Get("id").String() != "" && a.responseContextHash != "" && layoutAnchor != "" {
			if _, _, projected := helps.AntigravityAGYReplayProjection(fc); projected {
				doc := ojson.NewDoc(item)
				_ = doc.Set("type", antigravityAGYAggregateCall)
				_ = doc.Set("agyLayoutAnchor", layoutAnchor)
				item = doc.Bytes()
			}
		} else if a.agyProjectedCalls {
			if name, args, projected := helps.AntigravityAGYReplayProjection(fc); projected {
				projectedFC := ojson.NewDocString("{}")
				_ = projectedFC.Set("name", name)
				_ = projectedFC.SetRaw("args", args)
				item = buildAntigravityFunctionCallPartItem(a.contentIndex, pi, occurrence, ojson.ParseBytes(projectedFC.Bytes()), signature)
			}
		}
		item = antigravitySetReplayItemContextHashValue(item, a.responseContextHash)
		item = antigravitySetReplayItemCompactionContextHashValue(item, a.responseCompactionContextHash)
		a.appendItem(item)
		if signature != "" {
			a.seenSignatures[signature] = true
		}
	}
	a.observedOutput = true
	a.lastResponseKind = "function_call"
}

func (a *antigravityReasoningReplayAccumulator) flushCompletedStreamingFunctionCall(active *antigravityStreamingReplayToolCall) {
	if a == nil || active == nil || active.call == nil || active.call.Assembler == nil {
		return
	}
	if active.call.Assembler.Err() != nil {
		a.hasIncompleteFC = true
		return
	}
	argsRaw := strings.TrimSpace(active.call.Assembler.FullArguments())
	if argsRaw == "" {
		argsRaw = "{}"
	}
	if !ojson.Valid(argsRaw) {
		a.hasIncompleteFC = true
		return
	}
	fcDoc := ojson.NewDocString(`{"name":""}`)
	_ = fcDoc.Set("name", active.call.RawName)
	if active.call.UpstreamID != "" {
		_ = fcDoc.Set("id", active.call.UpstreamID)
	}
	_ = fcDoc.SetRaw("args", argsRaw)
	a.recordCompletedFunctionCall(active.partIndex, ojson.ParseBytes(fcDoc.Bytes()), active.signature)
}

func (a *antigravityReasoningReplayAccumulator) observeFunctionCallPart(pi int, fc ojson.Result, signature string) {
	if a == nil {
		return
	}
	if active := a.activeStreamingFC; active != nil && active.call != nil && active.call.CanContinueWith(fc) {
		if signature != "" && active.signature == "" {
			active.signature = signature
		}
		if upstreamID := strings.TrimSpace(fc.Get("id").String()); upstreamID != "" && active.call.UpstreamID == "" {
			active.call.UpstreamID = strings.Clone(upstreamID)
		}
		_, done := active.call.Assembler.PushFunctionCall(fc)
		active.rawChunks = append(active.rawChunks, strings.Clone(fc.Raw))
		if active.call.Assembler.Err() != nil {
			a.hasIncompleteFC = true
			a.activeStreamingFC = nil
			return
		}
		if done {
			a.activeStreamingFC = nil
			a.flushCompletedStreamingFunctionCall(active)
		}
		a.lastResponseKind = "function_call"
		return
	}
	if translatorcommon.IsVertexStreamingFunctionCall(fc) {
		if a.activeStreamingFC != nil {
			a.hasIncompleteFC = true
			a.activeStreamingFC = nil
		}
		rawName := strings.Clone(strings.TrimSpace(fc.Get("name").String()))
		if rawName == "" {
			a.hasIncompleteFC = true
			return
		}
		upstreamID := strings.Clone(strings.TrimSpace(fc.Get("id").String()))
		resolvedSig := a.resolveFunctionCallSignature(signature)
		call := translatorcommon.NewVertexStreamingToolCall(rawName, rawName, upstreamID, upstreamID, 0)
		_, done := call.Assembler.PushFunctionCall(fc)
		if call.Assembler.Err() != nil {
			a.hasIncompleteFC = true
			return
		}
		active := &antigravityStreamingReplayToolCall{
			call:      call,
			partIndex: pi,
			signature: resolvedSig,
			rawChunks: []string{strings.Clone(fc.Raw)},
		}
		if done {
			a.flushCompletedStreamingFunctionCall(active)
		} else {
			a.activeStreamingFC = active
		}
		a.lastResponseKind = "function_call"
		return
	}
	if a.activeStreamingFC != nil {
		a.hasIncompleteFC = true
		a.activeStreamingFC = nil
	}
	rawName := strings.TrimSpace(fc.Get("name").String())
	if rawName == "" && !fc.Get("args").Exists() {
		return
	}
	resolvedSig := a.resolveFunctionCallSignature(signature)
	a.recordCompletedFunctionCall(pi, fc, resolvedSig)
}

func antigravityReplayPartHasNonTextOutput(part ojson.Result) bool {
	for _, key := range []string{"inlineData", "inline_data"} {
		if d := part.Get(key); d.IsObject() && strings.TrimSpace(d.Get("data").String()) != "" {
			return true
		}
	}
	for _, key := range []string{"fileData", "file_data"} {
		if fd := part.Get(key); fd.IsObject() && (strings.TrimSpace(fd.Get("fileUri").String()) != "" || strings.TrimSpace(fd.Get("file_uri").String()) != "") {
			return true
		}
	}
	for _, key := range []string{"executableCode", "executable_code"} {
		if ec := part.Get(key); ec.IsObject() && strings.TrimSpace(ec.Get("code").String()) != "" {
			return true
		}
	}
	for _, key := range []string{"codeExecutionResult", "code_execution_result"} {
		if cer := part.Get(key); cer.IsObject() && (strings.TrimSpace(cer.Get("output").String()) != "" || strings.TrimSpace(cer.Get("outcome").String()) != "") {
			return true
		}
	}
	for _, key := range []string{"audioTranscription", "audio_transcription"} {
		if at := part.Get(key); at.IsObject() && at.Get("text").Type == ojson.String && strings.TrimSpace(at.Get("text").String()) != "" {
			return true
		}
	}
	return false
}

// MarkCleanEOF marks an accumulator as terminal when an upstream stream ends
// cleanly without a finishReason after delivering candidate output.
func (a *antigravityReasoningReplayAccumulator) MarkCleanEOF() {
	if a == nil || a.terminal || !a.observedOutput || a.activeStreamingFC != nil || a.hasIncompleteFC {
		return
	}
	a.terminal = true
}

func (a *antigravityReasoningReplayAccumulator) Commit(ctx context.Context) bool {
	if a == nil || !a.scope.valid() {
		return false
	}
	log.Debugf("antigravity replay: accumulator commit terminal=%t overflow=%t items=%d (session=%s)",
		a.terminal, a.overflow, len(a.items), antigravityReplayLogKey(a.scope.sessionKey))
	if !a.terminal || a.activeStreamingFC != nil || a.hasIncompleteFC {
		// No terminal finishReason (or an unclosed/corrupted streaming tool call)
		// means the stream never completed cleanly, so this turn contributes
		// nothing to the ledger and its tool IDs become unresolvable.
		return false
	}
	// Detach caller cancellation so a client disconnect after terminal
	// completion cannot abort KV persistence.
	commitCtx := context.Background()
	if ctx != nil {
		commitCtx = context.WithoutCancel(ctx)
	}
	if a.overflow {
		_, _ = internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(commitCtx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot)
		return true
	}
	a.appendPendingThoughtSignatures()
	if a.overflow {
		_, _ = internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(commitCtx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot)
		return true
	}
	if len(a.items) == 0 {
		_, _ = internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(commitCtx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot)
		return true
	}
	if _, errReplace := internalcache.ReplaceAntigravityReasoningReplayItemsIfUnchanged(commitCtx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot, a.items); errReplace != nil {
		_, _ = internalcache.DeleteAntigravityReasoningReplayItemsIfUnchanged(commitCtx, a.scope.modelName, a.scope.sessionKey, a.scope.cacheSnapshot)
		return false
	}
	return true
}

func antigravityResponseHasNonTerminalFinishReason(payload []byte) bool {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return false
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	for _, prefix := range []string{"response.candidates.0", "candidates.0"} {
		cand := root.Get(prefix)
		if !cand.IsObject() {
			continue
		}
		if fr := strings.TrimSpace(cand.Get("finishReason").String()); fr != "" {
			return helps.IsNonTerminalAntigravityFinishReason(fr)
		}
		if fr := strings.TrimSpace(cand.Get("finish_reason").String()); fr != "" {
			return helps.IsNonTerminalAntigravityFinishReason(fr)
		}
	}
	return false
}

func cacheAntigravityReasoningReplayFromResponse(ctx context.Context, scope antigravityReasoningReplayScope, requestPayload, body []byte) {
	if !scope.valid() || len(body) == 0 {
		return
	}
	acc := newAntigravityReasoningReplayAccumulator(scope, requestPayload)
	if acc == nil {
		return
	}
	acc.observeResponsePayload(body)
	if _, isCont := helps.ExtractAntigravityContinuationToken(body); !isCont && !acc.terminal && !antigravityResponseHasNonTerminalFinishReason(body) && (ojson.GetBytesNoCopy(body, "response.candidates.0").IsObject() || ojson.GetBytesNoCopy(body, "candidates.0").IsObject()) {
		acc.terminal = true
	}
	acc.Commit(ctx)
}

func applyAntigravityNativeSignatureReplayIfNeeded(modelName string, payload []byte) []byte {
	if antigravityUsesReasoningReplayCache(modelName) {
		return payload
	}
	// Native per-part signature replay is not on upstream/dev; Gemini uses HOME replay only.
	return payload
}

func applyAntigravityNativeSignatureReplayIfNeededDoc(modelName string, doc *ojson.Doc) {
	if doc == nil || antigravityUsesReasoningReplayCache(modelName) {
		return
	}
	// Native per-part signature replay is not on upstream/dev; Gemini uses HOME replay only.
}

const (
	antigravityPendingContinuationReplayLimit = 256
	antigravityPendingContinuationReplayTTL   = 30 * time.Minute
)

type antigravityPendingContinuationReplayEntry struct {
	key       string
	acc       *antigravityReasoningReplayAccumulator
	expiresAt time.Time
}

var antigravityPendingContinuationReplays = struct {
	sync.Mutex
	entries map[string]*list.Element
	order   *list.List
}{
	entries: make(map[string]*list.Element),
	order:   list.New(),
}

func storeAntigravityPendingContinuationReplay(authScope, continuationToken string, acc *antigravityReasoningReplayAccumulator) {
	if acc == nil || !acc.scope.valid() {
		return
	}
	key := helps.AntigravityPendingContinuationReplayKey(authScope, continuationToken)
	if key == "" {
		return
	}
	snapshot := acc.Clone()
	now := time.Now()
	val := antigravityPendingContinuationReplayEntry{
		key:       key,
		acc:       snapshot,
		expiresAt: now.Add(antigravityPendingContinuationReplayTTL),
	}
	antigravityPendingContinuationReplays.Lock()
	defer antigravityPendingContinuationReplays.Unlock()
	if elem, exists := antigravityPendingContinuationReplays.entries[key]; exists {
		elem.Value = val
		antigravityPendingContinuationReplays.order.MoveToFront(elem)
		return
	}
	elem := antigravityPendingContinuationReplays.order.PushFront(val)
	antigravityPendingContinuationReplays.entries[key] = elem
	for antigravityPendingContinuationReplays.order.Len() > antigravityPendingContinuationReplayLimit {
		oldest := antigravityPendingContinuationReplays.order.Back()
		if oldest == nil {
			break
		}
		evict := oldest.Value.(antigravityPendingContinuationReplayEntry)
		delete(antigravityPendingContinuationReplays.entries, evict.key)
		antigravityPendingContinuationReplays.order.Remove(oldest)
	}
}

func peekAntigravityPendingContinuationReplay(authScope, continuationToken string) *antigravityReasoningReplayAccumulator {
	key := helps.AntigravityPendingContinuationReplayKey(authScope, continuationToken)
	if key == "" {
		return nil
	}
	now := time.Now()
	antigravityPendingContinuationReplays.Lock()
	defer antigravityPendingContinuationReplays.Unlock()
	elem, found := antigravityPendingContinuationReplays.entries[key]
	if !found {
		return nil
	}
	entry := elem.Value.(antigravityPendingContinuationReplayEntry)
	if now.After(entry.expiresAt) {
		delete(antigravityPendingContinuationReplays.entries, key)
		antigravityPendingContinuationReplays.order.Remove(elem)
		return nil
	}
	antigravityPendingContinuationReplays.order.MoveToFront(elem)
	cloned := entry.acc.Clone()
	cloned.recordPendingContinuationToken(continuationToken)
	return cloned
}

func deleteAntigravityPendingContinuationReplayLocked(authScope, continuationToken string) {
	key := helps.AntigravityPendingContinuationReplayKey(authScope, continuationToken)
	if key == "" {
		return
	}
	elem, found := antigravityPendingContinuationReplays.entries[key]
	if !found {
		return
	}
	delete(antigravityPendingContinuationReplays.entries, key)
	antigravityPendingContinuationReplays.order.Remove(elem)
}

func clearAntigravityPendingContinuationReplays(authScope string, acc *antigravityReasoningReplayAccumulator, tokens ...string) {
	antigravityPendingContinuationReplays.Lock()
	defer antigravityPendingContinuationReplays.Unlock()
	for _, token := range tokens {
		deleteAntigravityPendingContinuationReplayLocked(authScope, token)
	}
	if acc != nil {
		for _, token := range acc.pendingContinuationToks {
			deleteAntigravityPendingContinuationReplayLocked(authScope, token)
		}
	}
}

// settleAntigravityUnaryContinuationReplay shares the pending continuation replay
// handoff mechanism with native streaming: non-terminal CONTINUATION legs save a
// cloned snapshot for the next leg, and terminal legs commit the accumulated state
// and clean up pending tokens only after successful commit.
func settleAntigravityUnaryContinuationReplay(ctx context.Context, authScope, incomingContToken string, isNativePassthrough, sawCont bool, responseContToken string, scope antigravityReasoningReplayScope, requestPayload, rawResponseBody []byte) {
	if len(rawResponseBody) == 0 {
		return
	}
	var acc *antigravityReasoningReplayAccumulator
	if incomingContToken != "" {
		acc = peekAntigravityPendingContinuationReplay(authScope, incomingContToken)
	}
	if acc == nil {
		acc = newAntigravityReasoningReplayAccumulator(scope, requestPayload)
	}
	if acc == nil {
		return
	}
	acc.observeResponsePayload(rawResponseBody)
	if isNativePassthrough && sawCont {
		if responseContToken != "" {
			storeAntigravityPendingContinuationReplay(authScope, responseContToken, acc)
		}
		return
	}
	if !sawCont && !acc.terminal && !antigravityResponseHasNonTerminalFinishReason(rawResponseBody) && (ojson.GetBytesNoCopy(rawResponseBody, "response.candidates.0").IsObject() || ojson.GetBytesNoCopy(rawResponseBody, "candidates.0").IsObject()) {
		acc.terminal = true
	}
	if acc.Commit(ctx) {
		clearAntigravityPendingContinuationReplays(authScope, acc, incomingContToken, responseContToken)
	}
}

func antigravityUsesReasoningReplayCache(modelName string) bool {
	if helps.IsAntigravityAnthropicModel(modelName) {
		return false
	}
	modelName = strings.ToLower(modelName)
	return strings.Contains(modelName, "gemini") || strings.Contains(modelName, "flash") || strings.Contains(modelName, "agent")
}

func antigravityNativePartThoughtSignature(part ojson.Result) string {
	for _, path := range []string{"thoughtSignature", "thought_signature"} {
		if signature := strings.TrimSpace(part.Get(path).String()); signature != "" {
			return strings.Clone(signature)
		}
	}
	if signature, exists := internalsignature.ExtraContentGoogleThoughtSignature(part); exists {
		if trimmed := strings.TrimSpace(signature); trimmed != "" {
			return strings.Clone(trimmed)
		}
	}
	return ""
}

func deleteAntigravityPartThoughtSignatureFieldsDoc(doc *ojson.Doc, partPath string) bool {
	if doc == nil || partPath == "" {
		return false
	}
	prefix := partPath + "."
	changed := false
	for _, field := range []string{"thoughtSignature", "thought_signature"} {
		path := prefix + field
		for doc.Get(path).Exists() {
			beforeLen := doc.Len()
			if errDelete := doc.Delete(path); errDelete != nil || doc.Len() >= beforeLen {
				break
			}
			changed = true
		}
	}
	if internalsignature.StripExtraContentGoogleThoughtSignatureDoc(doc, partPath) {
		changed = true
	}
	return changed
}

func deleteAntigravityPartThoughtSignatureFieldsPartDoc(doc *ojson.Doc) *ojson.Doc {
	if doc == nil {
		return nil
	}
	for _, field := range []string{"thoughtSignature", "thought_signature"} {
		for doc.Get(field).Exists() {
			beforeLen := doc.Len()
			if errDelete := doc.Delete(field); errDelete != nil || doc.Len() >= beforeLen {
				break
			}
		}
	}
	if updated, changed := internalsignature.StripExtraContentGoogleThoughtSignaturePartDoc(doc); changed {
		return updated
	}
	return doc
}

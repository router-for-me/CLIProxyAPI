// Package session derives stable conversation identities from protocol request roots.
package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	identityVersion      = "cpa-session-root-v1"
	identityPrefix       = "ctx:v1:"
	instructionRuneLimit = 50
)

var legacyClaudeSessionPattern = regexp.MustCompile(`_session_([a-f0-9-]+)$`)

type canonicalPart struct {
	Kind  string `json:"kind"`
	MIME  string `json:"mime,omitempty"`
	Value string `json:"value"`
}

var canonicalUUIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// CandidateSessionPrefixes lists recognized protocol-specific session prefixes used in affinity lookup and routing.
var CandidateSessionPrefixes = []string{
	"lcp:v1:", "lcp:",
	"codex:", "claude:", "header:", "session:",
	"affinity:", "slot:", "task:", "conv:",
	"thread:", "clientreq:", "geminicache:",
	"pck:", "user:", "execution:", "agy:", "derived:",
}

// knownSessionPrefixes tracks legacy protocol-specific session prefixes that need to be
// unwrapped before projecting to canonical UUIDv8.
// Deprecated: This transitional table and string-stripping mechanism are scheduled to be
// removed once session extraction directly produces canonical UUIDv8s at ingress.
var knownSessionPrefixes = []string{
	"lcp:v1:", "lcp:",
	"ctx:v1:", "ctx:",
	"codex:", "claude:", "header:", "session:",
	"affinity:", "slot:", "task:", "conv:",
	"thread:", "clientreq:", "geminicache:",
	"pck:", "user:", "execution:", "agy:", "derived:",
}

// NormalizeToCanonicalUUID deterministically normalizes any session identifier to a
// canonical 36-character lowercase UUID (RFC 4122 / RFC 9562 compliant):
//  1. If rawID (or rawID without known protocol prefix) is already a standard UUID (e.g. Codex UUIDv7,
//     Claude UUIDv4, Header UUID), it strips the prefix and returns the lowercase UUID.
//  2. If rawID has known protocol prefixes, they are stripped iteratively (supporting chained
//     wrappers such as "derived:ctx:v1:"). If no identifier remains after stripping, it returns empty.
//  3. If rawID is not a standard UUID (e.g. LCP 64-hex hash, subagent hierarchy, or custom string),
//     it deterministically projects it to an RFC 9562 UUIDv8 using SHA-256 with domain separation.
//  4. Idempotent: NormalizeToCanonicalUUID(NormalizeToCanonicalUUID(x)) == NormalizeToCanonicalUUID(x).
func NormalizeToCanonicalUUID(rawID string) string {
	clean := strings.TrimSpace(rawID)
	if clean == "" {
		return ""
	}

	// 1. Direct UUID match (already clean UUID)
	if canonicalUUIDPattern.MatchString(clean) {
		return strings.ToLower(clean)
	}

	// 2. Strip known protocol prefixes iteratively to unwrap layered prefixes (e.g., "derived:ctx:v1:...").
	// TODO: Deprecate and remove this legacy prefix stripping once all session extractors
	// natively emit canonical UUIDv8 at the protocol ingress boundary.
	for {
		stripped := false
		for _, p := range knownSessionPrefixes {
			if strings.HasPrefix(clean, p) {
				clean = strings.TrimPrefix(clean, p)
				clean = strings.TrimSpace(clean)
				stripped = true
				break
			}
		}
		if !stripped {
			break
		}
	}
	// If only prefix was provided without an identifier body (e.g. "slot:", "task:"), return empty
	// rather than projecting empty string into a shared ghost UUIDv8.
	if clean == "" {
		return ""
	}
	if canonicalUUIDPattern.MatchString(clean) {
		return strings.ToLower(clean)
	}

	// 3. Check if any generic prefix "prefix:<uuid>" exists
	if idx := strings.Index(clean, ":"); idx > 0 {
		candidate := strings.TrimSpace(clean[idx+1:])
		if canonicalUUIDPattern.MatchString(candidate) {
			return strings.ToLower(candidate)
		}
	}

	// 4. Deterministic projection to RFC 9562 UUIDv8 for LCP hashes and arbitrary non-UUID strings
	sum := sha256.Sum256([]byte("cpa:canonical-uuid:v1\x00" + clean))
	u := [16]byte(sum[:16])
	u[6] = (u[6] & 0x0f) | 0x80 // RFC 9562 Version 8
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 / RFC 9562 Variant

	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// NormalizeExplicitID validates an explicit client-provided session identifier.
// It preserves opaque printable values while rejecting oversized or control-bearing IDs.
func NormalizeExplicitID(raw string) string {
	for _, r := range raw {
		if unicode.IsControl(r) {
			return ""
		}
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 256 {
		return ""
	}
	return strings.Clone(raw)
}

// ClaudeMetadataIdentities extracts session_id, parent_session_id, and agent_id from Claude user_id metadata.
func ClaudeMetadataIdentities(payload []byte) (sessionID, parentSessionID, agentID string) {
	if len(payload) == 0 {
		return "", "", ""
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.IsObject() {
		return "", "", ""
	}
	var (
		metaObj, reqObj, contentsVal ojson.Result
		gotMeta, gotReq, gotContents bool
	)
	root.ForEach(func(k, v ojson.Result) bool {
		switch k.Str {
		case "metadata":
			if !gotMeta {
				metaObj = v
				gotMeta = true
			}
		case "request":
			if !gotReq {
				reqObj = v
				gotReq = true
			}
		case "contents":
			if !gotContents {
				contentsVal = v
				gotContents = true
			}
		}
		return !(gotMeta && gotReq && gotContents)
	})
	userID := strings.TrimSpace(getFirstWinsObjectField(metaObj, "user_id").String())
	if userID == "" && gotReq && !contentsVal.Exists() {
		userID = strings.TrimSpace(getFirstWinsJSONPath(reqObj, "metadata", "user_id").String())
	}
	return parseClaudeMetadataIdentities(userID, metaObj)
}

func parseClaudeMetadataIdentities(userID string, metaObj ojson.Result) (sessionID, parentSessionID, agentID string) {
	if userID == "" {
		return "", "", ""
	}
	if strings.HasPrefix(userID, "{") {
		parsed := ojson.Parse(userID)
		sessionID = NormalizeExplicitID(getFirstWinsObjectField(parsed, "session_id").String())
		parentSessionID = NormalizeExplicitID(getFirstWinsObjectField(parsed, "parent_session_id").String())
		if parentSessionID == "" {
			parentSessionID = NormalizeExplicitID(getFirstWinsObjectField(parsed, "parent_agent_id").String())
		}
		if parentSessionID == "" {
			parentSessionID = NormalizeExplicitID(getFirstWinsObjectField(parsed, "parent_id").String())
		}
		agentID = NormalizeExplicitID(getFirstWinsObjectField(parsed, "agent_id").String())
		if agentID == "" {
			agentID = NormalizeExplicitID(getFirstWinsObjectField(parsed, "subagent_id").String())
		}
		return sessionID, parentSessionID, agentID
	}
	if matches := legacyClaudeSessionPattern.FindStringSubmatch(userID); len(matches) >= 2 {
		sid := NormalizeExplicitID(matches[1])
		pAgent := NormalizeExplicitID(getFirstWinsObjectField(metaObj, "parent_agent_id").String())
		if pAgent == "" {
			pAgent = NormalizeExplicitID(getFirstWinsObjectField(metaObj, "parent_session_id").String())
		}
		if pAgent == "" {
			pAgent = NormalizeExplicitID(getFirstWinsObjectField(metaObj, "parent_id").String())
		}
		ag := NormalizeExplicitID(getFirstWinsObjectField(metaObj, "agent_id").String())
		if ag == "" {
			ag = NormalizeExplicitID(getFirstWinsObjectField(metaObj, "subagent_id").String())
		}
		return sid, pAgent, ag
	}
	return "", "", ""
}

// ClaudeMetadataSessionID extracts the explicit Claude Code session from
// current JSON metadata or the legacy user_id suffix before bounding the
// surrounding metadata container.
func ClaudeMetadataSessionID(payload []byte) string {
	sessionID, _, _ := ClaudeMetadataIdentities(payload)
	return sessionID
}

// ClaudeMetadataParentSessionID extracts parent_session_id from Claude user_id metadata if present.
func ClaudeMetadataParentSessionID(payload []byte) string {
	_, parentSessionID, _ := ClaudeMetadataIdentities(payload)
	return parentSessionID
}

// CallerScope returns an irreversible namespace for a downstream caller credential.
func CallerScope(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + value))
	return hex.EncodeToString(sum[:])
}

// DerivedID returns a derived session identity stored in execution metadata.
func DerivedID(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	value, _ := metadata[cliproxyexecutor.DerivedSessionIDMetadataKey].(string)
	return strings.TrimSpace(value)
}

// Enrich derives a session identity once and places it in both request and option metadata.
// When opts.OriginalRequest is unset, it shares req.Payload as the read-only original request
// baseline to avoid multi-megabyte allocations on large payloads. Callers that mutate req.Payload
// in-place after Enrich must explicitly provide an independent opts.OriginalRequest.
func Enrich(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	payload := opts.OriginalRequest
	if len(payload) == 0 && len(req.Payload) > 0 {
		opts.OriginalRequest = req.Payload
		payload = opts.OriginalRequest
	}
	executionID := firstNormalizedMetadataID(cliproxyexecutor.ExecutionSessionMetadataKey, opts.Metadata, req.Metadata)

	if hasExplicitSession(opts.Headers, payload) {
		req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
		opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
		if executionID != "" {
			req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey, executionID)
			opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey, executionID)
		} else {
			req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
			opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
		}
		if info, ok := ExtractSessionInfo(opts.Headers, payload, opts.Metadata); ok && info.SessionID != "" {
			canonicalSessionID := BoundSessionIdentity(info.SessionID)
			req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalSessionID)
			opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalSessionID)
			if info.ParentSessionID != "" && info.ParentSessionID != info.SessionID {
				parentSessionID := BoundSessionIdentity(info.ParentSessionID)
				req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey, parentSessionID)
				opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey, parentSessionID)
			} else {
				req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
				opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			}
		}
		return req, opts
	}

	// Metadata-provided canonical or LCP session (e.g. embeddable SDK callers or pre-routed stages)
	if canonicalID := firstNormalizedMetadataID(cliproxyexecutor.CanonicalSessionIDMetadataKey, opts.Metadata, req.Metadata); canonicalID != "" {
		req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
		opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
		if executionID != "" {
			req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey, executionID)
			opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey, executionID)
		} else {
			req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
			opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
		}
		canonicalSessionID := BoundSessionIdentity(canonicalID)
		req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalSessionID)
		opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalSessionID)
		if parentID := firstNormalizedMetadataID(cliproxyexecutor.ParentSessionIDMetadataKey, opts.Metadata, req.Metadata); parentID != "" && parentID != canonicalID {
			boundedParent := BoundSessionIdentity(parentID)
			req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey, boundedParent)
			opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey, boundedParent)
		} else {
			req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
		}
		return req, opts
	}

	if lcpID := firstNormalizedMetadataID(cliproxyexecutor.LCPAffinitySessionIDMetadataKey, opts.Metadata, req.Metadata); lcpID != "" {
		req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
		opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
		if executionID != "" {
			req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey, executionID)
			opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey, executionID)
		} else {
			req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
			opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
		}
		canonicalLCP := BoundSessionIdentity(lcpID)
		req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalLCP)
		opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalLCP)
		if parentID := firstNormalizedMetadataID(cliproxyexecutor.ParentSessionIDMetadataKey, opts.Metadata, req.Metadata); parentID != "" && parentID != lcpID {
			boundedParent := BoundSessionIdentity(parentID)
			req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey, boundedParent)
			opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey, boundedParent)
		} else {
			req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
		}
		return req, opts
	}

	if executionID != "" {
		canonicalExecutionID := BoundSessionIdentity("execution:" + executionID)
		req.Metadata = metadataWithValue(metadataWithValue(metadataWithoutKey(metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey), cliproxyexecutor.ParentSessionIDMetadataKey), cliproxyexecutor.ExecutionSessionMetadataKey, executionID), cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalExecutionID)
		opts.Metadata = metadataWithValue(metadataWithValue(metadataWithoutKey(metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey), cliproxyexecutor.ParentSessionIDMetadataKey), cliproxyexecutor.ExecutionSessionMetadataKey, executionID), cliproxyexecutor.CanonicalSessionIDMetadataKey, canonicalExecutionID)
		return req, opts
	}

	req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
	opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
	req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
	opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)

	derivedID := firstNormalizedMetadataID(cliproxyexecutor.DerivedSessionIDMetadataKey, opts.Metadata, req.Metadata)
	req.Metadata = metadataWithoutKey(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
	opts.Metadata = metadataWithoutKey(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey)
	if derivedID == "" {
		callerScope := metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
		if callerScope == "" {
			callerScope = metadataString(req.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
		}
		derivedID = DeriveID(opts.SourceFormat, payload, callerScope)
	}
	if derivedID == "" {
		return req, opts
	}
	req.Metadata = metadataWithValue(req.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey, derivedID)
	opts.Metadata = metadataWithValue(opts.Metadata, cliproxyexecutor.DerivedSessionIDMetadataKey, derivedID)
	return req, opts
}

func hasExplicitSession(headers map[string][]string, payload []byte) bool {
	for _, header := range []string{
		"X-Claude-Code-Session-Id",
		"X-Claude-Code-Agent-Id",
		"X-Claude-Code-Parent-Agent-Id",
		"Session-Id",
		"Session_id",
		"x-codex-parent-thread-id",
		"X-Codex-Parent-Thread-Id",
		"X-Codex-Turn-Metadata",
		"X-Openai-Subagent",
		"X-Http-Session-Id",
		"X-Session-ID",
		"X-Session-Affinity",
		"X-Parent-Session-ID",
		"X-Parent-Session-Id",
		"X-Parent-Session-Affinity",
		"X-Parent-ID",
		"X-Parent-Id",
		"X-Slot-Session-Id",
		"X-Parent-Slot-Session-Id",
		"X-Task-ID",
		"X-Task-Id",
		"X-Parent-Task-ID",
		"X-Parent-Task-Id",
		"X-Conversation-Id",
		"X-Conversation-ID",
		"X-Parent-Conversation-Id",
		"X-Parent-Conversation-ID",
		"X-Thread-Id",
		"X-Thread-ID",
		"X-Parent-Thread-Id",
		"X-Parent-Thread-ID",
		"Thread-Id",
		"X-Client-Request-Id",
	} {
		if NormalizeExplicitID(headerValue(headers, header)) != "" {
			return true
		}
	}
	if len(payload) == 0 {
		return false
	}
	// Parsing without copying matters here: this runs on every request and the
	// payload can be multiple megabytes.
	root := newSessionObject(util.ParseGJSONBytesNoCopy(payload))
	reqRoot := root
	req := root.Get("request")
	hasNestedReq := req.Exists() && !root.Get("contents").Exists()
	if hasNestedReq {
		reqRoot = newSessionObject(req)
	}
	for _, path := range []string{
		"session_id",
		"sessionId",
		"sessionID",
		"child_session_id",
		"childSessionId",
		"task_id",
		"taskId",
		"taskID",
		"action_id",
		"actionId",
		"cachedContent",
		"cached_content",
		"thread_id",
		"threadId",
		"conversation_id",
		"conversationId",
		"chat_id",
		"chatId",
		"prompt_cache_key",
		"promptCacheKey",
		"parent_session_id",
		"parentSessionId",
		"parent_thread_id",
		"parentThreadId",
		"parent_id",
		"parentId",
		"parentID",
		"parent_task_id",
		"parentTaskId",
		"parent_action_id",
		"parentActionId",
		"parent_session",
		"parentSession",
		"parent_subagent_id",
		"forkSource.sessionId",
		"previousSessionId",
		"forked_from_thread_id",
		"forked_from_id",
		"metadata.session_id",
		"metadata.sessionId",
		"metadata.task_id",
		"metadata.taskId",
		"metadata.thread_id",
		"metadata.conversation_id",
		"metadata.parent_id",
		"metadata.parent_task_id",
		"metadata.parent_agent_id",
		"extra_body.session_id",
		"extra_body.task_id",
		"extra_body.parent_id",
		"extra_body.parent_task_id",
		"labels.cascade_id",
		"labels.conversation_id",
	} {
		if NormalizeExplicitID(root.Get(path).String()) != "" {
			return true
		}
		if hasNestedReq && NormalizeExplicitID(reqRoot.Get(path).String()) != "" {
			return true
		}
	}
	if ClaudeMetadataSessionID(payload) != "" {
		return true
	}
	if antigravitySystemInstructionSessionIDFromObjects(root, reqRoot, hasNestedReq) != "" {
		return true
	}
	userID := strings.TrimSpace(root.Get("metadata.user_id").String())
	if userID == "" && hasNestedReq {
		userID = strings.TrimSpace(reqRoot.Get("metadata.user_id").String())
	}
	if NormalizeExplicitID(userID) != "" {
		return true
	}
	conversation := root.Get("conversation")
	if !conversation.Exists() && hasNestedReq {
		conversation = reqRoot.Get("conversation")
	}
	if NormalizeExplicitID(conversation.Get("id").String()) != "" {
		return true
	}
	return conversation.Type == ojson.String && NormalizeExplicitID(conversation.String()) != ""
}

func headerValue(headers map[string][]string, name string) string {
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if normalized := NormalizeExplicitID(value); normalized != "" {
				return normalized
			}
		}
	}
	return ""
}

// DeriveID builds a stable identity from leading instructions and the first complete user input.
func DeriveID(format sdktranslator.Format, payload []byte, callerScope string) string {
	id, _ := deriveIDWithMetrics(format, payload, callerScope)
	return id
}

func deriveIDWithMetrics(format sdktranslator.Format, payload []byte, callerScope string) (string, int64) {
	if len(payload) == 0 || !json.Valid(payload) {
		return "", 0
	}
	rootStart := skipJSONWhitespace(payload, 0)
	if rootStart >= len(payload) || payload[rootStart] != '{' {
		return "", 0
	}
	if hasJSONNumberOverflow(payload) {
		return "", 0
	}

	rootEnd := len(payload)
	for rootEnd > rootStart && isJSONWhitespace(payload[rootEnd-1]) {
		rootEnd--
	}
	scanner := rawJSONScanner{data: payload}
	body := rawJSONVal{kind: rawJSONObject, start: rootStart, end: rootEnd}

	hasher := rootHasher{
		version:     identityVersion,
		format:      format.String(),
		callerScope: strings.TrimSpace(callerScope),
	}

	switch {
	case sourceFormatEqual(format, sdktranslator.FormatGemini), sourceFormatEqual(format, sdktranslator.FormatAntigravity):
		deriveGeminiRoot(&scanner, body, &hasher)
	case sourceFormatEqual(format, sdktranslator.FormatInteractions):
		deriveInteractionsRoot(&scanner, body, &hasher)
	case sourceFormatEqual(format, sdktranslator.FormatOpenAIResponse), sourceFormatEqual(format, sdktranslator.FormatCodex):
		deriveResponsesRoot(&scanner, body, &hasher)
	case sourceFormatEqual(format, sdktranslator.FormatClaude):
		deriveMessagesRoot(&scanner, body, true, &hasher)
	default:
		deriveMessagesRoot(&scanner, body, false, &hasher)
	}
	return hasher.finish(), scanner.scannedBytes
}

type rawJSONKind uint8

const (
	rawJSONMissing rawJSONKind = iota
	rawJSONNull
	rawJSONBool
	rawJSONNumber
	rawJSONString
	rawJSONArray
	rawJSONObject
)

type rawJSONVal struct {
	kind  rawJSONKind
	start int
	end   int
}

func (v rawJSONVal) exists() bool {
	return v.kind != rawJSONMissing
}

const rawJSONMemoThreshold = 4096

// rawJSONScanner navigates a pre-validated JSON payload via byte offsets without
// decoding strings or allocating DOM maps, memoizing large container/string end
// offsets so deeply nested payloads stay linear-time.
type rawJSONScanner struct {
	data         []byte
	endPos       map[int]int
	scannedBytes int64
}

func isJSONWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func skipJSONWhitespace(data []byte, pos int) int {
	for pos < len(data) && isJSONWhitespace(data[pos]) {
		pos++
	}
	return pos
}

func isJSONNumberByte(b byte) bool {
	return (b >= '0' && b <= '9') || b == '-' || b == '+' || b == '.' || b == 'e' || b == 'E'
}

func scanJSONStringEnd(data []byte, pos int) int {
	i := pos + 1
	for i < len(data) {
		idx := bytes.IndexByte(data[i:], '"')
		if idx < 0 {
			return len(data)
		}
		quotePos := i + idx
		bs := 0
		for k := quotePos - 1; k >= pos+1 && data[k] == '\\'; k-- {
			bs++
		}
		if bs%2 == 0 {
			return quotePos + 1
		}
		i = quotePos + 1
	}
	return len(data)
}

// hasJSONNumberOverflow checks whether any JSON number token in a syntactically
// valid JSON document overflows float64, matching json.Unmarshal into map[string]any.
func hasJSONNumberOverflow(data []byte) bool {
	i := 0
	for i < len(data) {
		switch data[i] {
		case '"':
			i = scanJSONStringEnd(data, i)
		case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			start := i
			hasExp := false
			for i < len(data) {
				c := data[i]
				if c == 'e' || c == 'E' {
					hasExp = true
					i++
					continue
				}
				if (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' {
					i++
					continue
				}
				break
			}
			if hasExp || i-start > 300 {
				f, errParse := strconv.ParseFloat(bytesToReadOnlyString(data[start:i]), 64)
				if errParse != nil && math.IsInf(f, 0) {
					return true
				}
			}
		default:
			i++
		}
	}
	return false
}

func (s *rawJSONScanner) rememberEnd(start, end int) {
	if end-start < rawJSONMemoThreshold {
		return
	}
	if s.endPos == nil {
		s.endPos = make(map[int]int)
	}
	s.endPos[start] = end
}

func (s *rawJSONScanner) rawBytes(v rawJSONVal) []byte {
	if !v.exists() || v.start < 0 || v.end > len(s.data) || v.start > v.end {
		return nil
	}
	return s.data[v.start:v.end]
}

func (s *rawJSONScanner) rawStringInner(v rawJSONVal) []byte {
	if v.kind != rawJSONString || v.end-v.start < 2 {
		return nil
	}
	return s.data[v.start+1 : v.end-1]
}

func (s *rawJSONScanner) skipString(pos int) int {
	if end, ok := s.endPos[pos]; ok {
		return end
	}
	end := scanJSONStringEnd(s.data, pos)
	s.scannedBytes += int64(end - pos)
	s.rememberEnd(pos, end)
	return end
}

func (s *rawJSONScanner) skipValue(pos int) int {
	if end, ok := s.endPos[pos]; ok {
		return end
	}
	switch s.data[pos] {
	case '"':
		return s.skipString(pos)
	case '{', '[':
		var stackBuf [64]int
		stack := append(stackBuf[:0], pos)
		i := pos + 1
		s.scannedBytes++
		for len(stack) > 0 && i < len(s.data) {
			switch s.data[i] {
			case '"':
				i = s.skipString(i)
			case '{', '[':
				if end, ok := s.endPos[i]; ok {
					i = end
				} else {
					stack = append(stack, i)
					i++
					s.scannedBytes++
				}
			case '}', ']':
				openPos := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				i++
				s.scannedBytes++
				s.rememberEnd(openPos, i)
			default:
				i++
				s.scannedBytes++
			}
		}
		return i
	case 't':
		s.scannedBytes += 4
		return pos + 4
	case 'f':
		s.scannedBytes += 5
		return pos + 5
	case 'n':
		s.scannedBytes += 4
		return pos + 4
	default:
		i := pos
		for i < len(s.data) && isJSONNumberByte(s.data[i]) {
			i++
		}
		s.scannedBytes += int64(i - pos)
		return i
	}
}

func (s *rawJSONScanner) parseValAt(pos int) rawJSONVal {
	pos = skipJSONWhitespace(s.data, pos)
	if pos >= len(s.data) {
		return rawJSONVal{}
	}
	var kind rawJSONKind
	switch s.data[pos] {
	case '{':
		kind = rawJSONObject
	case '[':
		kind = rawJSONArray
	case '"':
		kind = rawJSONString
	case 't', 'f':
		kind = rawJSONBool
	case 'n':
		kind = rawJSONNull
	default:
		kind = rawJSONNumber
	}
	end := s.skipValue(pos)
	return rawJSONVal{kind: kind, start: pos, end: end}
}

func (s *rawJSONScanner) forEachObject(obj rawJSONVal, fn func(key string, val rawJSONVal) bool) {
	if obj.kind != rawJSONObject {
		return
	}
	var keyBuf [64]byte
	i := skipJSONWhitespace(s.data, obj.start+1)
	for i < obj.end && s.data[i] != '}' {
		keyEnd := s.skipString(i)
		keyStr := decodeRawJSONStringToBuf(s.data[i+1:keyEnd-1], keyBuf[:0])
		i = skipJSONWhitespace(s.data, keyEnd)
		if i < obj.end && s.data[i] == ':' {
			i = skipJSONWhitespace(s.data, i+1)
		}
		val := s.parseValAt(i)
		if !fn(keyStr, val) {
			return
		}
		i = skipJSONWhitespace(s.data, val.end)
		if i < obj.end && s.data[i] == ',' {
			i = skipJSONWhitespace(s.data, i+1)
		}
	}
}

func (s *rawJSONScanner) forEachArray(arr rawJSONVal, fn func(elem rawJSONVal) bool) {
	if arr.kind != rawJSONArray {
		return
	}
	i := skipJSONWhitespace(s.data, arr.start+1)
	for i < arr.end && s.data[i] != ']' {
		elem := s.parseValAt(i)
		if !fn(elem) {
			return
		}
		i = skipJSONWhitespace(s.data, elem.end)
		if i < arr.end && s.data[i] == ',' {
			i = skipJSONWhitespace(s.data, i+1)
		}
	}
}

func parseHex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var v rune
	for i := 0; i < 4; i++ {
		c := b[i]
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			v |= rune(c - 'A' + 10)
		default:
			return 0, false
		}
	}
	return v, true
}

// decodeJSONEscape decodes one JSON escape sequence starting at raw[0] == '\'
// using Go encoding/json and moego/json surrogate semantics: an unpaired high
// surrogate yields U+FFFD without consuming a following non-low-surrogate \uXXXX.
func decodeJSONEscape(raw []byte) (rune, int) {
	if len(raw) < 2 {
		return utf8.RuneError, len(raw)
	}
	switch raw[1] {
	case '"':
		return '"', 2
	case '\\':
		return '\\', 2
	case '/':
		return '/', 2
	case 'b':
		return '\b', 2
	case 'f':
		return '\f', 2
	case 'n':
		return '\n', 2
	case 'r':
		return '\r', 2
	case 't':
		return '\t', 2
	case 'u':
		if len(raw) < 6 {
			return utf8.RuneError, len(raw)
		}
		r1, ok1 := parseHex4(raw[2:6])
		if !ok1 {
			return utf8.RuneError, 6
		}
		if utf16.IsSurrogate(r1) {
			if r1 <= 0xDBFF && len(raw) >= 12 && raw[6] == '\\' && raw[7] == 'u' {
				if r2, ok2 := parseHex4(raw[8:12]); ok2 && r2 >= 0xDC00 && r2 <= 0xDFFF {
					return utf16.DecodeRune(r1, r2), 12
				}
			}
			return utf8.RuneError, 6
		}
		return r1, 6
	default:
		return utf8.RuneError, 2
	}
}

func decodeNextRawJSONRune(rawInner []byte, pos int) (rune, int) {
	b := rawInner[pos]
	if b == '\\' {
		rn, n := decodeJSONEscape(rawInner[pos:])
		return rn, pos + n
	}
	if b < utf8.RuneSelf {
		return rune(b), pos + 1
	}
	rn, size := utf8.DecodeRune(rawInner[pos:])
	return rn, pos + size
}

func decodeRawJSONStringToBuf(rawInner []byte, buf []byte) string {
	if bytes.IndexByte(rawInner, '\\') < 0 {
		return bytesToReadOnlyString(rawInner)
	}
	out := buf[:0]
	for i := 0; i < len(rawInner); {
		rn, next := decodeNextRawJSONRune(rawInner, i)
		i = next
		out = utf8.AppendRune(out, rn)
	}
	return bytesToReadOnlyString(out)
}

func decodeRawJSONString(rawInner []byte) string {
	if len(rawInner) == 0 {
		return ""
	}
	if bytes.IndexByte(rawInner, '\\') < 0 && utf8.Valid(rawInner) {
		return bytesToReadOnlyString(rawInner)
	}
	var b strings.Builder
	b.Grow(len(rawInner))
	for i := 0; i < len(rawInner); {
		rn, next := decodeNextRawJSONRune(rawInner, i)
		i = next
		b.WriteRune(rn)
	}
	return b.String()
}

// trimRawJSONStringBounds returns the trimmed sub-slice of rawInner corresponding
// to strings.TrimSpace on the decoded JSON string without allocating.
func trimRawJSONStringBounds(rawInner []byte) []byte {
	if len(rawInner) == 0 {
		return nil
	}
	if bytes.IndexByte(rawInner, '\\') < 0 {
		start := 0
		for start < len(rawInner) {
			rn, size := utf8.DecodeRune(rawInner[start:])
			if !unicode.IsSpace(rn) {
				break
			}
			start += size
		}
		if start >= len(rawInner) {
			return nil
		}
		end := len(rawInner)
		for end > start {
			rn, size := utf8.DecodeLastRune(rawInner[start:end])
			if !unicode.IsSpace(rn) {
				break
			}
			end -= size
		}
		return rawInner[start:end]
	}
	first := -1
	lastEnd := 0
	for i := 0; i < len(rawInner); {
		rn, next := decodeNextRawJSONRune(rawInner, i)
		if !unicode.IsSpace(rn) {
			if first < 0 {
				first = i
			}
			lastEnd = next
		}
		i = next
	}
	if first < 0 {
		return nil
	}
	return rawInner[first:lastEnd]
}

type rawCanonicalPart struct {
	kind         string
	mimeRaw      []byte
	mimeLiteral  string
	valueRaw     []byte
	valueLiteral string
	hasRawValue  bool
}

func deriveMessagesRoot(s *rawJSONScanner, body rawJSONVal, includeTopLevelSystem bool, hasher *rootHasher) {
	var systemVal, messagesVal rawJSONVal
	s.forEachObject(body, func(k string, v rawJSONVal) bool {
		switch k {
		case "system":
			if includeTopLevelSystem {
				systemVal = v
			}
		case "messages":
			messagesVal = v
		}
		return true
	})
	if includeTopLevelSystem && systemVal.exists() {
		hasher.instructions = appendInstructionFromRawJSON(s, hasher.instructions, systemVal, "")
	}
	if messagesVal.kind != rawJSONArray {
		return
	}
	s.forEachArray(messagesVal, func(rawMessage rawJSONVal) bool {
		if rawMessage.kind != rawJSONObject {
			return true
		}
		var roleVal, contentVal rawJSONVal
		s.forEachObject(rawMessage, func(k string, v rawJSONVal) bool {
			switch k {
			case "role":
				roleVal = v
			case "content":
				contentVal = v
			}
			return true
		})
		switch normalizedRawString(s, roleVal) {
		case "system", "developer":
			hasher.instructions = appendInstructionFromRawJSON(s, hasher.instructions, contentVal, "")
		case "user":
			visitRawCanonicalParts(s, contentVal, "", false, nil, hasher.writePart)
			if hasher.started {
				return false
			}
		}
		return true
	})
}

func deriveResponsesRoot(s *rawJSONScanner, body rawJSONVal, hasher *rootHasher) {
	var instructionsVal, inputVal rawJSONVal
	s.forEachObject(body, func(k string, v rawJSONVal) bool {
		switch k {
		case "instructions":
			instructionsVal = v
		case "input":
			inputVal = v
		}
		return true
	})
	if instructionsVal.exists() {
		hasher.instructions = appendInstructionFromRawJSON(s, hasher.instructions, instructionsVal, "")
	}
	if !inputVal.exists() {
		return
	}
	if inputVal.kind == rawJSONString {
		visitRawCanonicalParts(s, inputVal, "", false, nil, hasher.writePart)
		return
	}
	if inputVal.kind != rawJSONArray {
		return
	}
	s.forEachArray(inputVal, func(rawItem rawJSONVal) bool {
		if rawItem.kind != rawJSONObject {
			return true
		}
		var roleVal, contentVal rawJSONVal
		s.forEachObject(rawItem, func(k string, v rawJSONVal) bool {
			switch k {
			case "role":
				roleVal = v
			case "content":
				contentVal = v
			}
			return true
		})
		switch normalizedRawString(s, roleVal) {
		case "system", "developer":
			hasher.instructions = appendInstructionFromRawJSON(s, hasher.instructions, contentVal, "")
		case "user":
			visitRawCanonicalParts(s, contentVal, "", false, nil, hasher.writePart)
			if hasher.started {
				return false
			}
		}
		return true
	})
}

func deriveGeminiRoot(s *rawJSONScanner, body rawJSONVal, hasher *rootHasher) {
	reqBody := body
	var nestedReq rawJSONVal
	s.forEachObject(body, func(k string, v rawJSONVal) bool {
		if k == "request" {
			nestedReq = v
		}
		return true
	})
	if nestedReq.kind == rawJSONObject {
		reqBody = nestedReq
	}

	var cachedCamel, cachedSnake, sysCamel, sysSnake, contentsVal rawJSONVal
	s.forEachObject(reqBody, func(k string, v rawJSONVal) bool {
		switch k {
		case "cachedContent":
			cachedCamel = v
		case "cached_content":
			cachedSnake = v
		case "systemInstruction":
			sysCamel = v
		case "system_instruction":
			sysSnake = v
		case "contents":
			contentsVal = v
		}
		return true
	})
	hasher.resourceRaw = firstTrimmedRawString(s, cachedCamel, cachedSnake)
	if sysVal, ok := firstNonNullRawVal(sysCamel, sysSnake); ok {
		hasher.instructions = appendInstructionFromRawJSON(s, hasher.instructions, rawContentValue(s, sysVal), "")
	}
	if contentsVal.kind != rawJSONArray {
		return
	}
	s.forEachArray(contentsVal, func(rawContent rawJSONVal) bool {
		if rawContent.kind != rawJSONObject {
			return true
		}
		var roleVal, contentVal, partsVal, textVal rawJSONVal
		s.forEachObject(rawContent, func(k string, v rawJSONVal) bool {
			switch k {
			case "role":
				roleVal = v
			case "content":
				contentVal = v
			case "parts":
				partsVal = v
			case "text":
				textVal = v
			}
			return true
		})
		if !isGeminiUserRoleRaw(s, roleVal) {
			return true
		}
		turnContent, _ := selectRawContentField(rawContent, contentVal, partsVal, textVal)
		visitRawCanonicalParts(s, turnContent, "", false, nil, hasher.writePart)
		return !hasher.started
	})
}

func isGeminiUserRoleRaw(s *rawJSONScanner, roleVal rawJSONVal) bool {
	if !roleVal.exists() || roleVal.kind == rawJSONNull {
		return true
	}
	if roleVal.kind != rawJSONString {
		return false
	}
	trimmed := normalizedRawString(s, roleVal)
	return trimmed == "" || trimmed == "user"
}

func deriveInteractionsRoot(s *rawJSONScanner, body rawJSONVal, hasher *rootHasher) {
	var sysSnake, sysCamel, inputVal rawJSONVal
	s.forEachObject(body, func(k string, v rawJSONVal) bool {
		switch k {
		case "system_instruction":
			sysSnake = v
		case "systemInstruction":
			sysCamel = v
		case "input":
			inputVal = v
		}
		return true
	})
	if sysVal, ok := firstNonNullRawVal(sysSnake, sysCamel); ok {
		hasher.instructions = appendInstructionFromRawJSON(s, hasher.instructions, rawContentValue(s, sysVal), "")
	}
	if !inputVal.exists() {
		return
	}
	if inputVal.kind == rawJSONString {
		visitRawCanonicalParts(s, inputVal, "", false, nil, hasher.writePart)
		return
	}

	var visitEntry func(current rawJSONVal, inheritedRole string) bool
	visitEntry = func(current rawJSONVal, inheritedRole string) bool {
		if current.kind == rawJSONArray {
			stopped := false
			s.forEachArray(current, func(child rawJSONVal) bool {
				if visitEntry(child, inheritedRole) {
					stopped = true
					return false
				}
				return true
			})
			return stopped
		}
		if current.kind == rawJSONString {
			visitRawCanonicalParts(s, current, "", false, nil, hasher.writePart)
			return true
		}
		if current.kind != rawJSONObject {
			return false
		}

		var roleVal, typeVal, stepsVal, contentVal, partsVal, textVal rawJSONVal
		s.forEachObject(current, func(k string, v rawJSONVal) bool {
			switch k {
			case "role":
				roleVal = v
			case "type":
				typeVal = v
			case "steps":
				stepsVal = v
			case "content":
				contentVal = v
			case "parts":
				partsVal = v
			case "text":
				textVal = v
			}
			return true
		})

		ownRole := normalizedRawString(s, roleVal)
		role := ownRole
		if role == "" {
			role = inheritedRole
		}
		if stepsVal.kind == rawJSONArray {
			stopped := false
			s.forEachArray(stepsVal, func(child rawJSONVal) bool {
				if visitEntry(child, role) {
					stopped = true
					return false
				}
				return true
			})
			return stopped
		}

		stepContent, isSelf := selectRawContentField(current, contentVal, partsVal, textVal)
		stepInheritedRole := ""
		if isSelf && role != "" && ownRole == "" {
			stepInheritedRole = role
		}

		stepType := normalizedRawString(s, typeVal)
		if role == "system" || role == "developer" || stepType == "system_instruction" || stepType == "developer_instruction" {
			hasher.instructions = appendInstructionFromRawJSON(s, hasher.instructions, stepContent, stepInheritedRole)
			return false
		}
		if role == "user" || stepType == "user_input" || ((stepType == "message" || stepType == "") && role == "") {
			visitRawCanonicalParts(s, stepContent, stepInheritedRole, false, nil, hasher.writePart)
			return true
		}
		return false
	}
	visitEntry(inputVal, "")
}

func appendInstructionFromRawJSON(s *rawJSONScanner, instructions []string, value rawJSONVal, inheritedRole string) []string {
	var builder strings.Builder
	runeCount := 0
	stop := func() bool {
		return runeCount >= instructionRuneLimit
	}
	visitRawCanonicalParts(s, value, inheritedRole, true, stop, func(part rawCanonicalPart) {
		if part.kind != "text" || runeCount >= instructionRuneLimit {
			return
		}
		if part.hasRawValue {
			if len(part.valueRaw) == 0 {
				return
			}
			if runeCount > 0 {
				builder.WriteByte('\n')
				runeCount++
				if runeCount >= instructionRuneLimit {
					return
				}
			}
			for i := 0; i < len(part.valueRaw) && runeCount < instructionRuneLimit; {
				rn, next := decodeNextRawJSONRune(part.valueRaw, i)
				i = next
				builder.WriteRune(rn)
				runeCount++
			}
			return
		}
		if part.valueLiteral == "" {
			return
		}
		if runeCount > 0 {
			builder.WriteByte('\n')
			runeCount++
			if runeCount >= instructionRuneLimit {
				return
			}
		}
		for _, rn := range part.valueLiteral {
			builder.WriteRune(rn)
			runeCount++
			if runeCount >= instructionRuneLimit {
				return
			}
		}
	})
	if runeCount == 0 {
		return instructions
	}
	return append(instructions, builder.String())
}

func visitRawCanonicalParts(s *rawJSONScanner, value rawJSONVal, inheritedRole string, textOnly bool, stop func() bool, emit func(rawCanonicalPart)) {
	if !value.exists() || value.kind == rawJSONNull {
		return
	}
	if stop != nil && stop() {
		return
	}
	switch value.kind {
	case rawJSONString:
		if inner := s.rawStringInner(value); len(inner) > 0 {
			emit(rawCanonicalPart{kind: "text", valueRaw: inner, hasRawValue: true})
		}
	case rawJSONArray:
		s.forEachArray(value, func(child rawJSONVal) bool {
			visitRawCanonicalParts(s, child, "", textOnly, stop, emit)
			return stop == nil || !stop()
		})
	case rawJSONObject:
		var (
			textVal, contentVal, partsVal, imageURLVal rawJSONVal
			inlineDataVal, inlineDataSnakeVal          rawJSONVal
			fileDataVal, fileDataSnakeVal              rawJSONVal
			sourceVal, typeVal, mediaTypeVal           rawJSONVal
		)
		s.forEachObject(value, func(k string, v rawJSONVal) bool {
			switch k {
			case "text":
				textVal = v
			case "content":
				contentVal = v
			case "parts":
				partsVal = v
			case "image_url":
				imageURLVal = v
			case "inlineData":
				inlineDataVal = v
			case "inline_data":
				inlineDataSnakeVal = v
			case "fileData":
				fileDataVal = v
			case "file_data":
				fileDataSnakeVal = v
			case "source":
				sourceVal = v
			case "type":
				typeVal = v
			case "media_type":
				mediaTypeVal = v
			}
			return true
		})
		if textVal.kind == rawJSONString {
			if inner := s.rawStringInner(textVal); len(inner) > 0 {
				emit(rawCanonicalPart{kind: "text", valueRaw: inner, hasRawValue: true})
			}
			return
		}
		if contentVal.exists() && contentVal.kind != rawJSONNull {
			visitRawCanonicalParts(s, contentVal, "", textOnly, stop, emit)
			return
		}
		if partsVal.exists() && partsVal.kind != rawJSONNull {
			visitRawCanonicalParts(s, partsVal, "", textOnly, stop, emit)
			return
		}
		if imageURLVal.exists() && imageURLVal.kind != rawJSONNull {
			visitRawMediaPart(s, "image", imageURLVal, "", textOnly, stop, emit)
			return
		}
		if inlineData, ok := firstNonNullRawVal(inlineDataVal, inlineDataSnakeVal); ok {
			visitRawMediaPart(s, "inline_data", inlineData, "", textOnly, stop, emit)
			return
		}
		if fileData, ok := firstNonNullRawVal(fileDataVal, fileDataSnakeVal); ok {
			visitRawMediaPart(s, "file", fileData, "", textOnly, stop, emit)
			return
		}
		if sourceVal.exists() && sourceVal.kind != rawJSONNull {
			visitRawMediaPart(s, normalizedRawString(s, typeVal), sourceVal, normalizedRawString(s, mediaTypeVal), textOnly, stop, emit)
			return
		}
		if contentVal.exists() || partsVal.exists() || imageURLVal.exists() || inlineDataVal.exists() || inlineDataSnakeVal.exists() || fileDataVal.exists() || fileDataSnakeVal.exists() || sourceVal.exists() {
			return
		}
		if textOnly {
			return
		}
		var decoded any
		if errUnmarshal := json.UnmarshalNoCopy(s.rawBytes(value), &decoded); errUnmarshal == nil {
			if inheritedRole != "" {
				if objMap, okMap := decoded.(map[string]any); okMap && normalizedString(objMap["role"]) == "" {
					objMap["role"] = inheritedRole
				}
			}
			normalized := normalizeJSONValue(decoded)
			if encoded, errMarshal := json.Marshal(normalized); errMarshal == nil && len(encoded) > 0 {
				emit(rawCanonicalPart{kind: "json", valueLiteral: string(encoded)})
			}
		}
	case rawJSONBool:
		if !textOnly {
			if s.data[value.start] == 't' {
				emit(rawCanonicalPart{kind: "json", valueLiteral: "true"})
			} else {
				emit(rawCanonicalPart{kind: "json", valueLiteral: "false"})
			}
		}
	default:
		if textOnly {
			return
		}
		var decoded any
		if errUnmarshal := json.UnmarshalNoCopy(s.rawBytes(value), &decoded); errUnmarshal == nil {
			if encoded, errMarshal := json.Marshal(decoded); errMarshal == nil && len(encoded) > 0 {
				emit(rawCanonicalPart{kind: "json", valueLiteral: string(encoded)})
			}
		}
	}
}

func visitRawMediaPart(s *rawJSONScanner, kind string, value rawJSONVal, fallbackMIME string, textOnly bool, stop func() bool, emit func(rawCanonicalPart)) {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "media"
	}
	switch value.kind {
	case rawJSONString:
		if inner := s.rawStringInner(value); len(inner) > 0 {
			emit(rawCanonicalPart{kind: kind, mimeLiteral: fallbackMIME, valueRaw: inner, hasRawValue: true})
		}
	case rawJSONObject:
		if textOnly && kind != "text" {
			return
		}
		var (
			mimeCamel, mimeSnake, mediaTypeVal         rawJSONVal
			urlVal, uriVal, fileURICamel, fileURISnake rawJSONVal
			dataVal                                    rawJSONVal
		)
		s.forEachObject(value, func(k string, v rawJSONVal) bool {
			switch k {
			case "mimeType":
				mimeCamel = v
			case "mime_type":
				mimeSnake = v
			case "media_type":
				mediaTypeVal = v
			case "url":
				urlVal = v
			case "uri":
				uriVal = v
			case "fileUri":
				fileURICamel = v
			case "file_uri":
				fileURISnake = v
			case "data":
				dataVal = v
			}
			return true
		})
		mimeRaw := firstTrimmedRawString(s, mimeCamel, mimeSnake, mediaTypeVal)
		mimeLiteral := ""
		if len(mimeRaw) == 0 {
			mimeLiteral = fallbackMIME
		}
		mediaRaw := firstTrimmedRawString(s, urlVal, uriVal, fileURICamel, fileURISnake, dataVal)
		if len(mediaRaw) > 0 {
			emit(rawCanonicalPart{
				kind:        kind,
				mimeRaw:     mimeRaw,
				mimeLiteral: mimeLiteral,
				valueRaw:    mediaRaw,
				hasRawValue: true,
			})
		}
	default:
		visitRawCanonicalParts(s, value, "", textOnly, stop, emit)
	}
}

func rawContentValue(s *rawJSONScanner, value rawJSONVal) rawJSONVal {
	if value.kind != rawJSONObject {
		return value
	}
	var contentVal, partsVal, textVal rawJSONVal
	s.forEachObject(value, func(k string, v rawJSONVal) bool {
		switch k {
		case "content":
			contentVal = v
		case "parts":
			partsVal = v
		case "text":
			textVal = v
		}
		return true
	})
	selected, _ := selectRawContentField(value, contentVal, partsVal, textVal)
	return selected
}

func selectRawContentField(obj, contentVal, partsVal, textVal rawJSONVal) (rawJSONVal, bool) {
	if contentVal.exists() && contentVal.kind != rawJSONNull {
		return contentVal, false
	}
	if partsVal.exists() && partsVal.kind != rawJSONNull {
		return partsVal, false
	}
	if textVal.exists() && textVal.kind != rawJSONNull {
		return textVal, false
	}
	if contentVal.exists() || partsVal.exists() || textVal.exists() {
		return rawJSONVal{}, false
	}
	return obj, true
}

func normalizeJSONValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, child := range typed {
			if strings.EqualFold(strings.TrimSpace(key), "cache_control") {
				continue
			}
			normalized[key] = normalizeJSONValue(child)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = normalizeJSONValue(child)
		}
		return normalized
	default:
		return value
	}
}

// rootHasher streams the canonical root JSON representation directly into SHA-256
// without materializing a root-sized marshaled buffer or full unescaped media strings.
type rootHasher struct {
	h            hash.Hash
	version      string
	format       string
	callerScope  string
	instructions []string
	resourceRaw  []byte
	started      bool
	scratch      [4096]byte
}

func (r *rootHasher) writeByte(b byte) {
	r.scratch[0] = b
	_, _ = r.h.Write(r.scratch[:1])
}

func (r *rootHasher) writeRawString(s string) {
	if sw, ok := r.h.(io.StringWriter); ok {
		_, _ = sw.WriteString(s)
		return
	}
	for len(s) > 0 {
		n := copy(r.scratch[:], s)
		_, _ = r.h.Write(r.scratch[:n])
		s = s[n:]
	}
}

func isSafeJSONASCII(b byte) bool {
	return b >= 0x20 && b < 0x7f && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&'
}

func (r *rootHasher) writeMarshaledSegment(seg []byte) {
	encoded, errMarshal := json.Marshal(bytesToReadOnlyString(seg))
	if errMarshal == nil && len(encoded) >= 2 {
		_, _ = r.h.Write(encoded[1 : len(encoded)-1])
	}
}

func (r *rootHasher) writeJSONString(s string) {
	r.writeByte('"')
	i := 0
	for i < len(s) {
		start := i
		for i < len(s) && isSafeJSONASCII(s[i]) {
			i++
		}
		if i > start {
			r.writeRawString(s[start:i])
			if i >= len(s) {
				break
			}
		}
		segStart := i
		const maxSegBytes = 4096
		for i < len(s) && !isSafeJSONASCII(s[i]) {
			if s[i] < utf8.RuneSelf {
				i++
			} else {
				_, size := utf8.DecodeRuneInString(s[i:])
				i += size
			}
			if i-segStart >= maxSegBytes {
				break
			}
		}
		if i > segStart {
			encoded, errMarshal := json.Marshal(s[segStart:i])
			if errMarshal == nil && len(encoded) >= 2 {
				_, _ = r.h.Write(encoded[1 : len(encoded)-1])
			}
		}
	}
	r.writeByte('"')
}

// writeRawJSONString streams a raw JSON string inner byte slice (from a validated
// JSON document) directly into the SHA-256 hash using exact moego/json unescape
// and canonical re-escape semantics with bounded stack memory.
func (r *rootHasher) writeRawJSONString(rawInner []byte) {
	r.writeByte('"')
	i := 0
	for i < len(rawInner) {
		start := i
		for i < len(rawInner) && isSafeJSONASCII(rawInner[i]) {
			i++
		}
		if i > start {
			_, _ = r.h.Write(rawInner[start:i])
			if i >= len(rawInner) {
				break
			}
		}

		var buf [512]byte
		n := 0
		for i < len(rawInner) && !isSafeJSONASCII(rawInner[i]) && n <= len(buf)-utf8.UTFMax {
			rn, next := decodeNextRawJSONRune(rawInner, i)
			i = next
			if rn < utf8.RuneSelf && isSafeJSONASCII(byte(rn)) {
				if n > 0 {
					r.writeMarshaledSegment(buf[:n])
					n = 0
				}
				r.writeByte(byte(rn))
				continue
			}
			n += utf8.EncodeRune(buf[n:], rn)
		}
		if n > 0 {
			r.writeMarshaledSegment(buf[:n])
		}
	}
	r.writeByte('"')
}

func (r *rootHasher) writePart(part rawCanonicalPart) {
	if !r.started {
		r.started = true
		r.h = sha256.New()
		r.writeRawString(`{"version":`)
		r.writeJSONString(r.version)
		r.writeRawString(`,"format":`)
		r.writeJSONString(r.format)
		r.writeRawString(`,"caller_scope":`)
		r.writeJSONString(r.callerScope)
		if len(r.instructions) > 0 {
			r.writeRawString(`,"instructions":[`)
			for idx, inst := range r.instructions {
				if idx > 0 {
					r.writeByte(',')
				}
				r.writeJSONString(inst)
			}
			r.writeByte(']')
		}
		r.writeRawString(`,"user":[`)
	} else {
		r.writeByte(',')
	}
	r.writeRawString(`{"kind":`)
	r.writeJSONString(part.kind)
	if len(part.mimeRaw) > 0 {
		r.writeRawString(`,"mime":`)
		r.writeRawJSONString(part.mimeRaw)
	} else if part.mimeLiteral != "" {
		r.writeRawString(`,"mime":`)
		r.writeJSONString(part.mimeLiteral)
	}
	r.writeRawString(`,"value":`)
	if part.hasRawValue {
		r.writeRawJSONString(part.valueRaw)
	} else {
		r.writeJSONString(part.valueLiteral)
	}
	r.writeByte('}')
}

func (r *rootHasher) finish() string {
	if !r.started {
		return ""
	}
	r.writeByte(']')
	if len(r.resourceRaw) > 0 {
		r.writeRawString(`,"resource":`)
		r.writeRawJSONString(r.resourceRaw)
	}
	r.writeByte('}')
	var sum [sha256.Size]byte
	r.h.Sum(sum[:0])
	return identityPrefix + hex.EncodeToString(sum[:])
}

func metadataWithValue(metadata map[string]any, key string, value any) map[string]any {
	cloned := make(map[string]any, len(metadata)+1)
	for existingKey, existingValue := range metadata {
		cloned[existingKey] = existingValue
	}
	cloned[key] = value
	return cloned
}

func metadataWithoutKey(metadata map[string]any, key string) map[string]any {
	if metadata == nil {
		return nil
	}
	if _, exists := metadata[key]; !exists {
		return metadata
	}
	cloned := make(map[string]any, len(metadata)-1)
	for existingKey, existingValue := range metadata {
		if existingKey != key {
			cloned[existingKey] = existingValue
		}
	}
	return cloned
}

func firstNormalizedMetadataID(key string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if metadata == nil {
			continue
		}
		raw, ok := metadata[key].(string)
		if !ok {
			continue
		}
		if normalized := NormalizeExplicitID(raw); normalized != "" {
			return normalized
		}
	}
	return ""
}

func firstMetadataString(key string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if value := metadataString(metadata, key); value != "" {
			return value
		}
	}
	return ""
}

func metadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok || value == nil {
		return ""
	}
	if text, okText := value.(string); okText {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func firstNonNullRawVal(values ...rawJSONVal) (rawJSONVal, bool) {
	for _, value := range values {
		if value.exists() && value.kind != rawJSONNull {
			return value, true
		}
	}
	return rawJSONVal{}, false
}

func firstTrimmedRawString(s *rawJSONScanner, values ...rawJSONVal) []byte {
	value, ok := firstNonNullRawVal(values...)
	if !ok || value.kind != rawJSONString {
		return nil
	}
	return trimRawJSONStringBounds(s.rawStringInner(value))
}

func normalizedRawString(s *rawJSONScanner, value rawJSONVal) string {
	if value.kind != rawJSONString {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(decodeRawJSONString(s.rawStringInner(value))))
}

func normalizedString(value any) string {
	text, _ := value.(string)
	return strings.ToLower(strings.TrimSpace(text))
}

func bytesToReadOnlyString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func sourceFormatEqual(left, right sdktranslator.Format) bool {
	return strings.EqualFold(strings.TrimSpace(left.String()), strings.TrimSpace(right.String()))
}

// Package session derives stable conversation identities and extracts hierarchical session relationships.
package session

import (
	"crypto/sha256"
	"encoding/hex"
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// SessionInfo encapsulates incoming request details needed for session affinity and upstream reporting.
type SessionInfo struct {
	SessionID       string         `json:"session_id"`
	ParentSessionID string         `json:"parent_session_id,omitempty"`
	RootSessionID   string         `json:"root_session_id,omitempty"` // Native cascade identity; not an affinity alias.
	AliasSessionIDs []string       `json:"alias_session_ids,omitempty"`
	AgentName       string         `json:"agent_name,omitempty"`
	ClientType      string         `json:"client_type,omitempty"`
	CallerScope     string         `json:"caller_scope,omitempty"`
	AuthID          string         `json:"auth_id,omitempty"`
	Provider        string         `json:"provider,omitempty"`
	Model           string         `json:"model,omitempty"`
	NodeKind        string         `json:"node_kind,omitempty"`
	IsFork          bool           `json:"is_fork,omitempty"`
	IsCompaction    bool           `json:"is_compaction,omitempty"`
	IsSubagent      bool           `json:"is_subagent,omitempty"`
	Metadata        map[string]any `json:"metadata,omitempty"`
}

// SessionTreeInfo is an alias for SessionInfo for backward compatibility.
type SessionTreeInfo = SessionInfo

// sessionObject indexes top-level fields once so missing session keys do not
// rescan large message arrays for every candidate path.
type sessionObject struct {
	result     ojson.Result
	fields     map[string]ojson.Result
	duplicates map[string]bool
}

func newSessionObject(result ojson.Result) sessionObject {
	object := sessionObject{result: result}
	if result.Type != ojson.JSON {
		return object
	}
	result.ForEach(func(key, value ojson.Result) bool {
		if object.fields == nil {
			object.fields = make(map[string]ojson.Result)
		}
		if _, exists := object.fields[key.Str]; exists {
			if object.duplicates == nil {
				object.duplicates = make(map[string]bool)
			}
			object.duplicates[key.Str] = true
		} else {
			object.fields[key.Str] = value
		}
		return true
	})
	return object
}

func (object sessionObject) Exists() bool {
	return object.result.Exists()
}

// getFirstWinsObjectField returns the value of the first matching literal key
// in a JSON object without falling through to later duplicate sibling keys.
func getFirstWinsObjectField(obj ojson.Result, targetKey string) ojson.Result {
	if !obj.IsObject() {
		return ojson.Result{}
	}
	var found ojson.Result
	obj.ForEach(func(k, v ojson.Result) bool {
		if k.Str == targetKey {
			found = v
			return false
		}
		return true
	})
	return found
}

// getFirstWinsJSONPath walks keys level-by-level through nested JSON objects,
// stopping strictly at the first matching key at every level so duplicate
// objects never fall through to later duplicates.
func getFirstWinsJSONPath(root ojson.Result, keys ...string) ojson.Result {
	cur := root
	for _, key := range keys {
		cur = getFirstWinsObjectField(cur, key)
		if !cur.Exists() {
			return ojson.Result{}
		}
	}
	return cur
}

// GetFirstWins resolves a dot-separated object path strictly first-wins at
// every object level without falling through to duplicate sibling keys.
func (object sessionObject) GetFirstWins(path string) ojson.Result {
	key, remaining, nested := strings.Cut(path, ".")
	value := object.fields[key]
	if !nested || !value.Exists() {
		return value
	}
	cur := value
	for remaining != "" {
		seg, rest, hasMore := strings.Cut(remaining, ".")
		cur = getFirstWinsObjectField(cur, seg)
		if !cur.Exists() {
			return ojson.Result{}
		}
		if !hasMore {
			break
		}
		remaining = rest
	}
	return cur
}

func (object sessionObject) Get(path string) ojson.Result {
	key, remaining, nested := strings.Cut(path, ".")
	if key == "labels" || key == "request" || key == "metadata" {
		return object.GetFirstWins(path)
	}
	if nested && object.duplicates[key] {
		return object.result.Get(path)
	}
	value := object.fields[key]
	if nested && value.Exists() {
		return value.Get(remaining)
	}
	return value
}

func isKeepaliveLabelsObject(labels ojson.Result) bool {
	if !labels.IsObject() {
		return false
	}
	var (
		keepaliveVal, reqIDVal ojson.Result
		gotKeepalive, gotReqID bool
	)
	labels.ForEach(func(k, v ojson.Result) bool {
		switch k.Str {
		case "prompt_cache_keep_alive":
			if !gotKeepalive {
				keepaliveVal = v
				gotKeepalive = true
			}
		case "request_id":
			if !gotReqID {
				reqIDVal = v
				gotReqID = true
			}
		}
		return !(gotKeepalive && gotReqID)
	})
	if gotKeepalive && strings.EqualFold(strings.TrimSpace(keepaliveVal.String()), "true") {
		return true
	}
	return gotReqID && strings.Contains(reqIDVal.String(), "-keepalive-")
}

// IsAntigravityPromptCacheKeepalivePayload reports whether raw JSON represents a
// 270-second Antigravity prompt-cache keepalive ping (nested v1internal or flat
// aicode) using strict level-by-level first-wins key lookup matching outbound
// payload deduplication.
func IsAntigravityPromptCacheKeepalivePayload(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	root := util.ParseGJSONBytesNoCopy(raw)
	if !root.IsObject() {
		return false
	}
	var (
		reqObj, topLabels ojson.Result
		gotReq, gotLabels bool
	)
	root.ForEach(func(k, v ojson.Result) bool {
		switch k.Str {
		case "request":
			if !gotReq {
				reqObj = v
				gotReq = true
			}
		case "labels":
			if !gotLabels {
				topLabels = v
				gotLabels = true
			}
		}
		return !(gotReq && gotLabels)
	})
	if gotReq && isKeepaliveLabelsObject(getFirstWinsObjectField(reqObj, "labels")) {
		return true
	}
	return gotLabels && isKeepaliveLabelsObject(topLabels)
}

// ExtractSessionInfo extracts session hierarchy and client identification from request attributes.
// Priority matches selector.go:
//  1. X-Claude-Code-Session-Id
//  2. Claude Code metadata.user_id session
//  3. Session-Id / Session_id (Codex and compatible clients)
//  4. X-Http-Session-Id / official Antigravity CLI systemInstruction triplet (Antigravity CLI)
//  5. X-Session-ID / X-Session-Affinity / X-Slot-Session-Id
//  6. X-Conversation-Id / X-Thread-Id / X-Client-Request-Id
//  7. Gemini cachedContent
//  8. OpenAI thread_id
//  9. labels.cascade_id / session_id / sessionId
//  10. prompt_cache_key (pck:), conversation.id (conv:), metadata.user_id (user:)
//  11. conversation_id / chat_id
//  12. execution_session_id metadata
func ExtractSessionInfo(headers http.Header, payload []byte, metadata map[string]any) (SessionInfo, bool) {
	var root, reqRoot sessionObject
	var hasNestedReq bool
	if len(payload) > 0 {
		root = newSessionObject(util.ParseGJSONBytesNoCopy(payload))
		req := root.Get("request")
		hasNestedReq = req.Exists() && !root.Get("contents").Exists()
		if hasNestedReq {
			reqRoot = newSessionObject(req)
		}
	}
	cascadeID := sessionLabel(root, reqRoot, "cascade_id")
	rootCascadeID := sessionLabel(root, reqRoot, "root_cascade_id")
	info, ok := extractSessionInfo(headers, payload, metadata, root, reqRoot, hasNestedReq, cascadeID, rootCascadeID)
	if !ok {
		return info, false
	}
	if rootCascadeID != "" {
		info.RootSessionID = strings.Clone(BoundSessionIdentity("session:" + encodeSessionSegment(rootCascadeID)))
	}
	if cascadeID != "" {
		addAlias := func(alias string) {
			alias = strings.Clone(BoundSessionIdentity(alias))
			if alias == "" || alias == info.SessionID || alias == info.ParentSessionID {
				return
			}
			for _, existing := range info.AliasSessionIDs {
				if existing == alias {
					return
				}
			}
			info.AliasSessionIDs = append(info.AliasSessionIDs, alias)
		}
		addCandidateAlias := func(raw string) {
			if raw == "" {
				return
			}
			encoded := encodeSessionSegment(raw)
			addAlias("session:" + encoded)
			if prefix, _, hasPrefix := strings.Cut(info.SessionID, ":"); hasPrefix && prefix != "" && prefix != "session" {
				addAlias(prefix + ":" + encoded)
			}
		}
		expectedCascadePrimary := "session:" + encodeSessionSegment(cascadeID)
		if info.SessionID == expectedCascadePrimary {
			// Emit a reverse sessionId alias ONLY when labels.cascade_id is the
			// primary body session AND sessionId matches the verified FNV-1a64
			// hash of cascade_id (native Antigravity dual-ID requests), preventing
			// unrelated cascades or tenants with generic body sessionIds from
			// colliding in session-affinity maps.
			expectedHash := hashAntigravityCascadeSessionID(cascadeID)
			expectedSanitizedHash := expectedHash
			if strings.Contains(cascadeID, ":") {
				expectedSanitizedHash = hashAntigravityCascadeSessionID(strings.ReplaceAll(cascadeID, ":", "-"))
			}
			for _, path := range []string{"session_id", "sessionId", "sessionID"} {
				sid := normalizedSessionCandidate(root.Get(path).String())
				if sid == "" && hasNestedReq {
					sid = normalizedSessionCandidate(reqRoot.Get(path).String())
				}
				if sid != "" {
					if sid == expectedHash || sid == expectedSanitizedHash {
						addAlias("session:" + encodeSessionSegment(sid))
					}
					break
				}
			}
		} else {
			// When a higher-priority header/session overrides the body, keep
			// cascade_id indexed for subagent parent matching and NEVER emit an
			// unverified global alias for generic body sessionId.
			addCandidateAlias(cascadeID)
		}
	}
	return info, true
}

func hashAntigravityCascadeSessionID(cascadeID string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(cascadeID))
	return strconv.FormatInt(int64(h.Sum64()), 10)
}

// IsVerifiedAntigravityFNVAlias reports whether candidateSessionID is the
// verified FNV-1a64 reverse session alias ("session:<fnv1a64(cascade)>") of a
// body cascade session ("session:<cascade>"). Explicit header overrides (e.g.
// "header:...", "agy:...", "claude:...") always return false so account
// affinity hits via shared body aliases never overwrite canonical identity.
func IsVerifiedAntigravityFNVAlias(canonicalSessionID, candidateSessionID string) bool {
	cascade, okCanon := strings.CutPrefix(strings.TrimSpace(canonicalSessionID), "session:")
	candidate, okCand := strings.CutPrefix(strings.TrimSpace(candidateSessionID), "session:")
	if !okCanon || !okCand || cascade == "" || candidate == "" || cascade == candidate {
		return false
	}
	if strings.Contains(cascade, ":agent:") || strings.Contains(candidate, ":agent:") {
		return false
	}
	rawCascade := decodeSessionSegment(cascade)
	if candidate == hashAntigravityCascadeSessionID(rawCascade) {
		return true
	}
	if strings.Contains(rawCascade, ":") && candidate == hashAntigravityCascadeSessionID(strings.ReplaceAll(rawCascade, ":", "-")) {
		return true
	}
	return false
}

func sessionLabel(root, reqRoot sessionObject, name string) string {
	path := "labels." + name
	if value := normalizedSessionCandidate(root.Get(path).String()); value != "" {
		return value
	}
	return normalizedSessionCandidate(reqRoot.Get(path).String())
}

func extractSessionInfo(headers http.Header, payload []byte, metadata map[string]any, root, reqRoot sessionObject, hasNestedReq bool, cascadeID, rootCascadeID string) (SessionInfo, bool) {
	var info SessionInfo
	if metadata != nil {
		if scope, ok := metadata[cliproxyexecutor.CallerScopeMetadataKey].(string); ok {
			info.CallerScope = strings.TrimSpace(scope)
		}
	}

	var parentCandidate, claudeSessionID, claudeParentID, claudeAgentID string
	if len(payload) > 0 {
		userID := strings.TrimSpace(root.Get("metadata.user_id").String())
		if userID == "" && hasNestedReq {
			userID = strings.TrimSpace(reqRoot.Get("metadata.user_id").String())
		}
		claudeSessionID, claudeParentID, claudeAgentID = parseClaudeMetadataIdentities(userID, root.Get("metadata"))
		for _, p := range []string{
			// Standard session / thread parent keys
			"parent_session_id", "parentSessionId", "parentSessionID",
			"parent_thread_id", "parentThreadId", "parentThreadID",
			"forked_from_thread_id", "forked_from_id",
			"parent_conversation_id", "parentConversationId", "parentConversationID",
			// OpenCode / generic parent ID keys
			"parent_id", "parentId", "parentID",
			// Roo Code / Cline task delegation keys
			"parent_task_id", "parentTaskId", "parentTaskID",
			// OpenHands action tree keys
			"parent_action_id", "parentActionId", "parentActionID",
			// Pi session keys
			"parent_session", "parentSession",
			// Hermes subagent keys
			"parent_subagent_id", "parentSubagentId",
			// OpenClaw fork sources
			"forkSource.sessionId", "fork_source.session_id",
			"previousSessionId", "previous_session_id",
			// Metadata nested keys
			"metadata.parent_session_id", "metadata.parentSessionId", "metadata.parentSessionID",
			"metadata.parent_thread_id", "metadata.parentThreadId",
			"metadata.forked_from_thread_id", "metadata.forked_from_id",
			"metadata.parent_id", "metadata.parentId", "metadata.parentID",
			"metadata.parent_task_id", "metadata.parentTaskId", "metadata.parentTaskID",
			"metadata.parent_action_id", "metadata.parentActionId",
			"metadata.parent_subagent_id", "metadata.parentSubagentId",
			"metadata.parent_session", "metadata.parentSession",
			"metadata.parent_agent_id", "metadata.parentAgentId",
			"metadata.forkSource.sessionId", "metadata.previousSessionId",
			// Extra body nested keys
			"extra_body.parent_session_id", "extra_body.parentSessionId", "extra_body.parentSessionID",
			"extra_body.parent_thread_id", "extra_body.parentThreadId",
			"extra_body.forked_from_thread_id", "extra_body.forked_from_id",
			"extra_body.parent_id", "extra_body.parentId", "extra_body.parentID",
			"extra_body.parent_task_id", "extra_body.parentTaskId",
			"extra_body.parent_action_id", "extra_body.parentActionId",
			"extra_body.parent_subagent_id", "extra_body.parentSubagentId",
			"extra_body.parent_session", "extra_body.parentSession",
		} {
			if val := normalizedSessionCandidate(root.Get(p).String()); val != "" {
				parentCandidate = val
				break
			}
			if hasNestedReq {
				if val := normalizedSessionCandidate(reqRoot.Get(p).String()); val != "" {
					parentCandidate = val
					break
				}
			}
		}
		if parentCandidate == "" {
			for _, value := range []string{sessionLabel(root, reqRoot, "parent_cascade_id"), rootCascadeID} {
				if value != "" && value != cascadeID {
					parentCandidate = value
					break
				}
			}
		}
		if parentCandidate == "" {
			parentCandidate = claudeParentID
		}
	}

	// 1. Anthropic / Claude Code Headers
	if sid := sessionHeaderValue(headers, "X-Claude-Code-Session-Id"); sid != "" {
		info.ClientType = "claude"
		agentID := sessionHeaderValue(headers, "X-Claude-Code-Agent-Id")
		if agentID == "" && root.Exists() {
			agentID = normalizedSessionCandidate(root.Get("metadata.agent_id").String())
			if agentID == "" {
				agentID = normalizedSessionCandidate(root.Get("metadata.subagent_id").String())
			}
			if agentID == "" && hasNestedReq {
				agentID = normalizedSessionCandidate(reqRoot.Get("metadata.agent_id").String())
				if agentID == "" {
					agentID = normalizedSessionCandidate(reqRoot.Get("metadata.subagent_id").String())
				}
			}
		}
		if agentID == "" {
			agentID = claudeAgentID
		}
		parentAgentID := sessionHeaderValue(headers, "X-Claude-Code-Parent-Agent-Id")
		if parentAgentID == "" && root.Exists() {
			parentAgentID = normalizedSessionCandidate(root.Get("metadata.parent_agent_id").String())
			if parentAgentID == "" {
				parentAgentID = normalizedSessionCandidate(root.Get("metadata.parentAgentId").String())
			}
			if parentAgentID == "" && hasNestedReq {
				parentAgentID = normalizedSessionCandidate(reqRoot.Get("metadata.parent_agent_id").String())
				if parentAgentID == "" {
					parentAgentID = normalizedSessionCandidate(reqRoot.Get("metadata.parentAgentId").String())
				}
			}
		}
		if agentID != "" && agentID != "main" {
			info.AgentName = agentID
			info.ParentSessionID = "claude:" + sid
			if parentAgentID != "" && parentAgentID != "main" && parentAgentID != agentID {
				info.ParentSessionID = "claude:" + sid + ":agent:" + parentAgentID
			} else if parentCandidate != "" && parentCandidate != sid {
				info.ParentSessionID = "claude:" + parentCandidate
			}
			info.SessionID = "claude:" + sid + ":agent:" + agentID
		} else {
			info.AgentName = "main"
			info.SessionID = "claude:" + sid
			if parentCandidate != "" && parentCandidate != sid {
				info.ParentSessionID = "claude:" + parentCandidate
				info.AgentName = "subagent"
			}
		}
		return finalizeSessionInfo(info)
	}

	// 2. Claude Code metadata.user_id in payload (outranks generic headers)
	if len(payload) > 0 {
		if sid, parentSID, agentID := claudeSessionID, claudeParentID, claudeAgentID; sid != "" {
			info.ClientType = "claude"
			if agentID == "" {
				agentID = sessionHeaderValue(headers, "X-Claude-Code-Agent-Id")
			}
			if agentID == "" && root.Exists() {
				agentID = normalizedSessionCandidate(root.Get("metadata.agent_id").String())
				if agentID == "" {
					agentID = normalizedSessionCandidate(root.Get("metadata.subagent_id").String())
				}
				if agentID == "" && hasNestedReq {
					agentID = normalizedSessionCandidate(reqRoot.Get("metadata.agent_id").String())
					if agentID == "" {
						agentID = normalizedSessionCandidate(reqRoot.Get("metadata.subagent_id").String())
					}
				}
			}
			parentAgentID := sessionHeaderValue(headers, "X-Claude-Code-Parent-Agent-Id")
			if parentAgentID == "" && root.Exists() {
				parentAgentID = normalizedSessionCandidate(root.Get("metadata.parent_agent_id").String())
				if parentAgentID == "" {
					parentAgentID = normalizedSessionCandidate(root.Get("metadata.parentAgentId").String())
				}
				if parentAgentID == "" && hasNestedReq {
					parentAgentID = normalizedSessionCandidate(reqRoot.Get("metadata.parent_agent_id").String())
					if parentAgentID == "" {
						parentAgentID = normalizedSessionCandidate(reqRoot.Get("metadata.parentAgentId").String())
					}
				}
			}
			if agentID != "" && agentID != "main" {
				info.SessionID = "claude:" + sid + ":agent:" + agentID
				info.ParentSessionID = "claude:" + sid
				if parentAgentID != "" && parentAgentID != "main" && parentAgentID != agentID {
					info.ParentSessionID = "claude:" + sid + ":agent:" + parentAgentID
				} else if parentSID != "" && parentSID != sid {
					info.ParentSessionID = "claude:" + parentSID
				} else if parentCandidate != "" && parentCandidate != sid {
					info.ParentSessionID = "claude:" + parentCandidate
				}
				info.AgentName = agentID
			} else {
				info.SessionID = "claude:" + sid
				if parentSID != "" && parentSID != sid {
					info.ParentSessionID = "claude:" + parentSID
					info.AgentName = "subagent"
				} else if parentCandidate != "" && parentCandidate != sid {
					info.ParentSessionID = "claude:" + parentCandidate
					info.AgentName = "subagent"
				} else {
					info.AgentName = "main"
				}
			}
			return finalizeSessionInfo(info)
		}
	}

	// 3. OpenAI / Codex CLI Headers
	sid := sessionHeaderValue(headers, "Session-Id")
	if sid == "" {
		sid = sessionHeaderValue(headers, "Session_id")
	}
	tid := sessionHeaderValue(headers, "Thread-Id")
	if tid == "" {
		tid = sessionHeaderValue(headers, "Thread_id")
	}

	var codexTurnMeta string
	for k, v := range headers {
		if strings.EqualFold(k, "X-Codex-Turn-Metadata") && len(v) > 0 {
			codexTurnMeta = strings.TrimSpace(v[0])
			break
		}
	}
	var codexTurnMetaJSON ojson.Result
	if codexTurnMeta != "" {
		codexTurnMetaJSON = ojson.Parse(codexTurnMeta)
	}

	if sid == "" && codexTurnMetaJSON.Exists() {
		sid = normalizedSessionCandidate(codexTurnMetaJSON.Get("session_id").String())
	}
	if tid == "" && codexTurnMetaJSON.Exists() {
		tid = normalizedSessionCandidate(codexTurnMetaJSON.Get("thread_id").String())
	}
	if tid == "" && sid != "" && root.Exists() {
		for _, path := range []string{"thread_id", "threadId", "metadata.thread_id"} {
			if tid = normalizedSessionCandidate(root.Get(path).String()); tid != "" {
				break
			}
			if hasNestedReq {
				if tid = normalizedSessionCandidate(reqRoot.Get(path).String()); tid != "" {
					break
				}
			}
		}
	}

	if sid != "" || tid != "" {
		info.ClientType = "codex"
		parentThread := sessionHeaderValue(headers, "x-codex-parent-thread-id")
		if parentThread == "" {
			parentThread = sessionHeaderValue(headers, "X-Codex-Parent-Thread-Id")
		}
		if parentThread == "" && codexTurnMetaJSON.Exists() {
			parentThread = normalizedSessionCandidate(codexTurnMetaJSON.Get("parent_thread_id").String())
		}

		forkedFrom := ""
		if codexTurnMetaJSON.Exists() {
			forkedFrom = normalizedSessionCandidate(codexTurnMetaJSON.Get("forked_from_thread_id").String())
			if forkedFrom == "" {
				forkedFrom = normalizedSessionCandidate(codexTurnMetaJSON.Get("forked_from_id").String())
			}
		}
		if forkedFrom == "" && root.Exists() {
			for _, forkPath := range []string{
				"forked_from_thread_id", "forked_from_id",
				"metadata.forked_from_thread_id", "metadata.forked_from_id",
				"extra_body.forked_from_thread_id", "extra_body.forked_from_id",
			} {
				if forkedFrom = normalizedSessionCandidate(root.Get(forkPath).String()); forkedFrom != "" {
					break
				}
				if hasNestedReq {
					if forkedFrom = normalizedSessionCandidate(reqRoot.Get(forkPath).String()); forkedFrom != "" {
						break
					}
				}
			}
		}

		cleanAgentName := ""
		if codexTurnMetaJSON.Exists() {
			rawName := codexTurnMetaJSON.Get("agent_name").String()
			rawName = strings.TrimPrefix(rawName, "/root/")
			rawName = strings.TrimPrefix(rawName, "/")
			rawName = strings.TrimSpace(rawName)
			rawName = normalizedSessionCandidate(rawName)
			if rawName != "" && rawName != "root" && rawName != "main" {
				cleanAgentName = rawName
			}
		}

		subVal := sessionHeaderValue(headers, "X-Openai-Subagent")
		subagentSignal := subVal != "" && !strings.EqualFold(subVal, "false") && subVal != "0"
		if codexTurnMetaJSON.Exists() && codexTurnMetaJSON.Get("subagent_kind").String() == "thread_spawn" {
			subagentSignal = true
		}

		// 1. Fork detection
		if forkedFrom != "" {
			forkSessionID := tid
			if forkSessionID == "" {
				forkSessionID = sid
			}
			if forkSessionID == forkedFrom && sid != "" && sid != forkedFrom {
				forkSessionID = sid
			}
			info.SessionID = "codex:" + forkSessionID
			info.ParentSessionID = "codex:" + forkedFrom
			info.AgentName = "main"
			info.IsFork = true
			info.IsSubagent = false
			return finalizeSessionInfo(info)
		}

		// 2. Subagent detection (Multi-Agent v2)
		if subagentSignal || (tid != "" && sid != "" && tid != sid) || (parentThread != "" && parentThread != tid && parentThread != sid) {
			childSessionID := tid
			if childSessionID == "" {
				childSessionID = sid
			}
			parentSID := parentThread
			if parentSID == "" {
				parentSID = sid
			}
			if cleanAgentName != "" && sid != "" {
				info.SessionID = "codex:" + sid + ":agent:" + cleanAgentName
				info.AgentName = cleanAgentName
				if parentSID != "" {
					info.ParentSessionID = "codex:" + parentSID
				} else if parentCandidate != "" && parentCandidate != sid {
					info.ParentSessionID = "codex:" + parentCandidate
				}
			} else {
				info.SessionID = "codex:" + childSessionID
				if cleanAgentName != "" {
					info.AgentName = cleanAgentName
				} else {
					info.AgentName = "subagent"
				}
				if parentSID != "" && parentSID != childSessionID {
					info.ParentSessionID = "codex:" + parentSID
				} else if parentCandidate != "" && parentCandidate != childSessionID {
					info.ParentSessionID = "codex:" + parentCandidate
				}
			}
			info.IsSubagent = true
			return finalizeSessionInfo(info)
		}

		// 3. Normal interactive session
		sessionID := sid
		if sessionID == "" {
			sessionID = tid
		}
		info.SessionID = "codex:" + sessionID
		if parentThread != "" && parentThread != sessionID {
			info.ParentSessionID = "codex:" + parentThread
			info.AgentName = "subagent"
			info.IsSubagent = true
		} else if parentCandidate != "" && parentCandidate != sessionID {
			info.ParentSessionID = "codex:" + parentCandidate
			info.AgentName = "subagent"
			info.IsSubagent = true
		} else {
			info.AgentName = "main"
		}
		return finalizeSessionInfo(info)
	}

	// 4. Antigravity CLI (agy) Headers & systemInstruction triplet (outranks generic headers
	// when no native labels.cascade_id is present, matching Claude Code body extraction).
	if sid := sessionHeaderValue(headers, "X-Http-Session-Id"); sid != "" {
		parentSID := firstSessionHeaderValue(headers, "X-Parent-Session-ID", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "agy", "agy:", sid, parentSID, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
	}
	if cascadeID == "" && root.Exists() && !hasBodySessionID(root, reqRoot, hasNestedReq) {
		if sid := antigravitySystemInstructionSessionIDFromObjects(root, reqRoot, hasNestedReq); sid != "" {
			parentSID := firstSessionHeaderValue(headers, "X-Parent-Session-ID", "X-Parent-ID")
			res, okRes := applyHeaderSessionInfo(info, "agy", "agy:", sid, parentSID, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
			if okRes && parentSID == "" && res.ParentSessionID != "" && res.IsSubagent &&
				extractSubagentID(headers, root, reqRoot, hasNestedReq) == "" &&
				isBodyForkCandidate(root, reqRoot, hasNestedReq) {
				res.IsFork = true
				res.IsSubagent = false
				res.AgentName = "main"
			}
			return res, okRes
		}
	}

	// 5. OpenCode / Pi Slot / Task / Generic Headers
	if sid := sessionHeaderValue(headers, "X-Session-ID"); sid != "" {
		parentSID := firstSessionHeaderValue(headers, "X-Parent-Session-ID", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "generic", "header:", sid, parentSID, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
	}
	if sid := sessionHeaderValue(headers, "X-Session-Affinity"); sid != "" {
		parentAffinity := firstSessionHeaderValue(headers, "X-Parent-Session-Affinity", "X-Parent-Session-ID", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "opencode", "affinity:", sid, parentAffinity, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
	}
	if sid := sessionHeaderValue(headers, "X-Slot-Session-Id"); sid != "" {
		parentSID := firstSessionHeaderValue(headers, "X-Parent-Slot-Session-Id", "X-Parent-Session-ID", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "pi", "slot:", sid, parentSID, parentCandidate, "slot", headers, root, reqRoot, hasNestedReq)
	}
	if taskID := firstSessionHeaderValue(headers, "X-Task-ID", "X-Task_ID"); taskID != "" {
		parentTaskID := firstSessionHeaderValue(headers, "X-Parent-Task-ID", "X-Parent-Session-ID", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "task", "task:", taskID, parentTaskID, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
	}
	if sid := sessionHeaderValue(headers, "X-Conversation-Id"); sid != "" {
		parentCID := firstSessionHeaderValue(headers, "X-Parent-Conversation-Id", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "conv", "conv:", sid, parentCID, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
	}
	if sid := sessionHeaderValue(headers, "X-Thread-Id"); sid != "" {
		parentTID := firstSessionHeaderValue(headers, "X-Parent-Thread-Id", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "openai-thread", "thread:", sid, parentTID, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
	}
	if sid := sessionHeaderValue(headers, "X-Client-Request-Id"); sid != "" {
		parentSID := firstSessionHeaderValue(headers, "X-Parent-Session-ID", "X-Parent-ID")
		return applyHeaderSessionInfo(info, "generic", "clientreq:", sid, parentSID, parentCandidate, "main", headers, root, reqRoot, hasNestedReq)
	}

	// 6. Payload inspection
	if len(payload) > 0 && root.Exists() {
		// Gemini context caching
		for _, cachePath := range []string{"cachedContent", "cached_content"} {
			cacheID := normalizedSessionCandidate(root.Get(cachePath).String())
			if cacheID == "" && hasNestedReq {
				cacheID = normalizedSessionCandidate(reqRoot.Get(cachePath).String())
			}
			if cacheID != "" {
				info.ClientType = "gemini"
				info.SessionID = "geminicache:" + cacheID
				if parentCandidate != "" && parentCandidate != cacheID {
					info.ParentSessionID = "geminicache:" + parentCandidate
					info.AgentName = "subagent"
				} else {
					info.AgentName = "main"
				}
				return finalizeSessionInfo(info)
			}
		}

		// OpenAI thread in payload
		for _, threadPath := range []string{"thread_id", "threadId", "metadata.thread_id"} {
			tid := normalizedSessionCandidate(root.Get(threadPath).String())
			if tid == "" && hasNestedReq {
				tid = normalizedSessionCandidate(reqRoot.Get(threadPath).String())
			}
			if tid != "" {
				info.ClientType = "openai-thread"
				info.SessionID = "thread:" + encodeSessionSegment(tid)
				if parentCandidate != "" && parentCandidate != tid {
					info.ParentSessionID = "thread:" + encodeSessionSegment(parentCandidate)
					if isBodyForkCandidate(root, reqRoot, hasNestedReq) {
						info.IsFork = true
						info.IsSubagent = false
						info.AgentName = "main"
					} else {
						info.AgentName = "subagent"
						info.IsSubagent = true
					}
				} else {
					info.AgentName = "main"
				}
				return finalizeSessionInfo(info)
			}
		}

		// Generic session in payload
		agentID := extractSubagentID(headers, root, reqRoot, hasNestedReq)

		for _, path := range []string{
			"labels.cascade_id",
			"session_id", "sessionId", "sessionID",
			"child_session_id", "childSessionId",
			"metadata.session_id", "metadata.sessionId", "metadata.sessionID",
			"metadata.child_session_id",
			"extra_body.session_id", "extra_body.sessionId", "extra_body.sessionID",
		} {
			sid := normalizedSessionCandidate(root.Get(path).String())
			if sid == "" && hasNestedReq {
				sid = normalizedSessionCandidate(reqRoot.Get(path).String())
			}
			if sid != "" {
				info.ClientType = "generic"
				encodedSID := encodeSessionSegment(sid)
				if agentID != "" {
					info.SessionID = "session:" + encodedSID + ":agent:" + encodeSessionSegment(agentID)
					info.ParentSessionID = "session:" + encodedSID
					if parentCandidate != "" && parentCandidate != sid {
						info.ParentSessionID = "session:" + encodeSessionSegment(parentCandidate)
					}
					info.AgentName = agentID
					info.IsSubagent = true
				} else {
					info.SessionID = "session:" + encodedSID
					if parentCandidate != "" && parentCandidate != sid {
						info.ParentSessionID = "session:" + encodeSessionSegment(parentCandidate)
						if isBodyForkCandidate(root, reqRoot, hasNestedReq) {
							info.IsFork = true
							info.IsSubagent = false
							info.AgentName = "main"
						} else {
							info.AgentName = "subagent"
							info.IsSubagent = true
						}
					} else {
						info.AgentName = "main"
					}
				}
				return finalizeSessionInfo(info)
			}
		}

		// Task / Action in payload (Roo Code, Cline, OpenHands)
		for _, path := range []string{
			"task_id", "taskId", "taskID",
			"action_id", "actionId", "actionID",
			"metadata.task_id", "metadata.taskId", "metadata.taskID",
			"metadata.action_id", "metadata.actionId", "metadata.actionID",
			"extra_body.task_id", "extra_body.taskId", "extra_body.taskID",
		} {
			tid := normalizedSessionCandidate(root.Get(path).String())
			if tid == "" && hasNestedReq {
				tid = normalizedSessionCandidate(reqRoot.Get(path).String())
			}
			if tid != "" {
				info.ClientType = "task"
				info.SessionID = "task:" + encodeSessionSegment(tid)
				if parentCandidate != "" && parentCandidate != tid {
					info.ParentSessionID = "task:" + encodeSessionSegment(parentCandidate)
					if isBodyForkCandidate(root, reqRoot, hasNestedReq) {
						info.IsFork = true
						info.IsSubagent = false
						info.AgentName = "main"
					} else {
						info.AgentName = "subagent"
						info.IsSubagent = true
					}
				} else {
					info.AgentName = "main"
				}
				return finalizeSessionInfo(info)
			}
		}

		// Prompt cache key & Conversation object
		var conversationRawID string
		var conversationID string
		conversation := root.Get("conversation")
		if !conversation.Exists() && hasNestedReq {
			conversation = reqRoot.Get("conversation")
		}
		if sid := normalizedSessionCandidate(conversation.Get("id").String()); sid != "" {
			conversationRawID = sid
			conversationID = "conv:" + encodeSessionSegment(sid)
		} else if conversation.Type == ojson.String {
			if sid := normalizedSessionCandidate(conversation.String()); sid != "" {
				conversationRawID = sid
				conversationID = "conv:" + encodeSessionSegment(sid)
			}
		}
		pck := normalizedSessionCandidate(root.Get("prompt_cache_key").String())
		if pck == "" {
			pck = normalizedSessionCandidate(root.Get("promptCacheKey").String())
		}
		if pck == "" && hasNestedReq {
			pck = normalizedSessionCandidate(reqRoot.Get("prompt_cache_key").String())
			if pck == "" {
				pck = normalizedSessionCandidate(reqRoot.Get("promptCacheKey").String())
			}
		}
		if pck != "" {
			info.ClientType = "generic"
			info.SessionID = "pck:" + pck
			if parentCandidate != "" && parentCandidate != pck {
				info.ParentSessionID = "pck:" + parentCandidate
				info.AgentName = "subagent"
			} else {
				info.AgentName = "main"
			}
			return finalizeSessionInfo(info)
		}
		if conversationID != "" {
			info.ClientType = "conv"
			info.SessionID = conversationID
			if parentCandidate != "" && parentCandidate != conversationRawID {
				info.ParentSessionID = "conv:" + encodeSessionSegment(parentCandidate)
				info.AgentName = "subagent"
			} else {
				info.AgentName = "main"
			}
			return finalizeSessionInfo(info)
		}

		// Plain metadata.user_id
		userID := normalizedSessionCandidate(root.Get("metadata.user_id").String())
		if userID == "" && hasNestedReq {
			userID = normalizedSessionCandidate(reqRoot.Get("metadata.user_id").String())
		}
		if userID != "" {
			info.ClientType = "generic"
			info.SessionID = "user:" + userID
			info.AgentName = "main"
			return finalizeSessionInfo(info)
		}

		// Legacy conversation string paths
		for _, convPath := range []string{"labels.conversation_id", "conversation_id", "conversationId", "chat_id", "chatId", "metadata.conversation_id", "extra_body.conversation_id"} {
			cid := normalizedSessionCandidate(root.Get(convPath).String())
			if cid == "" && hasNestedReq {
				cid = normalizedSessionCandidate(reqRoot.Get(convPath).String())
			}
			if cid != "" {
				info.ClientType = "conv"
				info.SessionID = "conv:" + encodeSessionSegment(cid)
				if parentCandidate != "" && parentCandidate != cid {
					info.ParentSessionID = "conv:" + encodeSessionSegment(parentCandidate)
					info.AgentName = "subagent"
				} else {
					info.AgentName = "main"
				}
				return finalizeSessionInfo(info)
			}
		}
	}

	// 7. ExecutionSessionMetadataKey
	if executionID, ok := metadata[cliproxyexecutor.ExecutionSessionMetadataKey].(string); ok {
		if executionID = normalizedSessionCandidate(executionID); executionID != "" {
			info.ClientType = "generic"
			info.SessionID = "execution:" + executionID
			info.AgentName = "main"
			return finalizeSessionInfo(info)
		}
	}

	// 8. LCPAffinitySessionIDMetadataKey
	if lcpID, ok := metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string); ok {
		if lcpID = normalizedSessionCandidate(lcpID); lcpID != "" {
			info.ClientType = "lcp"
			info.SessionID = lcpID
			if parentID, okParent := metadata[cliproxyexecutor.ParentSessionIDMetadataKey].(string); okParent {
				if parentID = normalizedSessionCandidate(parentID); parentID != "" && parentID != lcpID {
					info.ParentSessionID = parentID
					if isCompaction, _ := metadata[cliproxyexecutor.IsCompactionMetadataKey].(bool); isCompaction {
						info.IsCompaction = true
						info.IsFork = false
						info.NodeKind = "compaction"
						info.AgentName = "main"
					} else {
						info.AgentName = "subagent"
						info.IsFork = true
						info.NodeKind = "fork"
					}
				} else {
					info.AgentName = "main"
				}
			} else {
				info.AgentName = "main"
			}
			return finalizeSessionInfo(info)
		}
	}

	return SessionInfo{}, false
}

func hasBodySessionID(root, reqRoot sessionObject, hasNestedReq bool) bool {
	for _, path := range []string{
		"session_id", "sessionId", "sessionID",
		"child_session_id", "childSessionId",
		"metadata.session_id", "metadata.sessionId", "metadata.sessionID",
		"metadata.child_session_id",
		"extra_body.session_id", "extra_body.sessionId", "extra_body.sessionID",
	} {
		if normalizedSessionCandidate(root.Get(path).String()) != "" {
			return true
		}
		if hasNestedReq && normalizedSessionCandidate(reqRoot.Get(path).String()) != "" {
			return true
		}
	}
	return false
}

func isBodyForkCandidate(root, reqRoot sessionObject, hasNestedReq bool) bool {
	if !root.Exists() {
		return false
	}
	for _, k := range []string{
		"forked_from_thread_id", "forked_from_id",
		"forkSource.sessionId", "fork_source.session_id",
		"previousSessionId", "previous_session_id",
		"metadata.forked_from_thread_id", "metadata.forked_from_id",
		"metadata.forkSource.sessionId", "metadata.previousSessionId",
		"extra_body.forked_from_thread_id", "extra_body.forked_from_id",
		"extra_body.forkSource.sessionId", "extra_body.previousSessionId",
	} {
		if val := normalizedSessionCandidate(root.Get(k).String()); val != "" {
			return true
		}
		if hasNestedReq {
			if val := normalizedSessionCandidate(reqRoot.Get(k).String()); val != "" {
				return true
			}
		}
	}
	return false
}

// BoundSessionIdentity bounds an identifier to <= 256 bytes safely,
// preserving uniqueness via SHA256 and guarding against splitting multibyte UTF-8 characters.
func BoundSessionIdentity(id string) string {
	if len(id) <= 256 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	hashHex := hex.EncodeToString(sum[:]) // 64 bytes
	prefixLen := 255 - 1 - len(hashHex)   // 190 bytes
	if prefixLen > len(id) {
		prefixLen = len(id)
	}
	prefix := id[:prefixLen]
	for !utf8.ValidString(prefix) && len(prefix) > 0 {
		prefix = prefix[:len(prefix)-1]
	}
	return prefix + "#" + hashHex
}

func finalizeSessionInfo(info SessionInfo) (SessionInfo, bool) {
	if info.SessionID == "" {
		return SessionInfo{}, false
	}
	info.SessionID = strings.Clone(BoundSessionIdentity(info.SessionID))
	if info.ParentSessionID != "" {
		info.ParentSessionID = strings.Clone(BoundSessionIdentity(info.ParentSessionID))
	}
	if len(info.AliasSessionIDs) > 0 {
		boundedAliases := make([]string, 0, len(info.AliasSessionIDs))
		for _, alias := range info.AliasSessionIDs {
			bounded := strings.Clone(BoundSessionIdentity(alias))
			if bounded == "" || bounded == info.SessionID || bounded == info.ParentSessionID {
				continue
			}
			boundedAliases = append(boundedAliases, bounded)
		}
		info.AliasSessionIDs = boundedAliases
	}
	if info.AgentName == "" {
		info.AgentName = "main"
	} else {
		info.AgentName = strings.Clone(info.AgentName)
	}
	if info.ClientType == "" {
		info.ClientType = "generic"
	} else {
		info.ClientType = strings.Clone(info.ClientType)
	}
	info.NodeKind = strings.Clone(info.NodeKind)
	// Self-referential loop protection
	if info.ParentSessionID == info.SessionID {
		info.ParentSessionID = ""
	}
	return info, true
}

// ExtractTreeInfo is an alias for ExtractSessionInfo for backward compatibility.
func ExtractTreeInfo(headers http.Header, payload []byte, metadata map[string]any) (SessionInfo, bool) {
	return ExtractSessionInfo(headers, payload, metadata)
}

var (
	sessionSegmentReplacer = strings.NewReplacer(
		":agent~", ":agent~~",
		":agent:", ":agent~;",
	)
	sessionSegmentUnreplacer = strings.NewReplacer(
		":agent~;", ":agent:",
		":agent~~", ":agent~",
	)
)

// encodeSessionSegment escapes the reserved ":agent:" delimiter so raw
// session IDs containing it cannot collide with composed "<sid>:agent:<agent>" IDs
// while leaving ordinary identifiers unchanged.
func encodeSessionSegment(raw string) string {
	if !strings.Contains(raw, ":agent") {
		return raw
	}
	return sessionSegmentReplacer.Replace(raw)
}

func decodeSessionSegment(encoded string) string {
	if !strings.Contains(encoded, ":agent~") {
		return encoded
	}
	return sessionSegmentUnreplacer.Replace(encoded)
}

func applyHeaderSessionInfo(
	info SessionInfo,
	clientType, prefix, sid, parentSID, parentCandidate, defaultAgentName string,
	headers http.Header,
	root, reqRoot sessionObject,
	hasNestedReq bool,
) (SessionInfo, bool) {
	info.ClientType = clientType
	encodedSID := encodeSessionSegment(sid)
	info.SessionID = prefix + encodedSID
	agentID := extractSubagentID(headers, root, reqRoot, hasNestedReq)
	if parentSID != "" && parentSID != sid {
		info.ParentSessionID = prefix + encodeSessionSegment(parentSID)
		info.IsSubagent = true
		if agentID != "" {
			info.AgentName = agentID
		} else {
			info.AgentName = "subagent"
		}
		return finalizeSessionInfo(info)
	}
	if agentID != "" {
		info.SessionID = prefix + encodedSID + ":agent:" + encodeSessionSegment(agentID)
		info.ParentSessionID = prefix + encodedSID
		parentAgentID, bodyParentAgentID := extractHeaderParentAgentID(headers, root, reqRoot, hasNestedReq)
		if parentAgentID != "" && parentAgentID != agentID {
			info.ParentSessionID = prefix + encodedSID + ":agent:" + encodeSessionSegment(parentAgentID)
		} else if parentCandidate != "" && parentCandidate != sid && parentCandidate != bodyParentAgentID {
			info.ParentSessionID = prefix + encodeSessionSegment(parentCandidate)
		}
		info.AgentName = agentID
		info.IsSubagent = true
		return finalizeSessionInfo(info)
	}
	if parentCandidate != "" && parentCandidate != sid {
		info.ParentSessionID = prefix + encodeSessionSegment(parentCandidate)
		info.AgentName = "subagent"
		info.IsSubagent = true
	} else {
		info.AgentName = defaultAgentName
	}
	return finalizeSessionInfo(info)
}

// extractSubagentID resolves the first concrete (non-empty, non-"main") subagent
// identifier using the same candidate precedence across header and body session branches.
func extractSubagentID(headers http.Header, root, reqRoot sessionObject, hasNestedReq bool) string {
	if root.Exists() {
		for _, path := range []string{"metadata.agent_id", "metadata.subagent_id"} {
			if agentID := normalizedSessionCandidate(root.Get(path).String()); agentID != "" && agentID != "main" {
				return agentID
			}
		}
	}
	for _, name := range []string{"X-Claude-Code-Agent-Id", "X-Agent-Id"} {
		if agentID := sessionHeaderValue(headers, name); agentID != "" && agentID != "main" {
			return agentID
		}
	}
	if hasNestedReq {
		for _, path := range []string{"metadata.agent_id", "metadata.subagent_id"} {
			if agentID := normalizedSessionCandidate(reqRoot.Get(path).String()); agentID != "" && agentID != "main" {
				return agentID
			}
		}
	}
	return ""
}

func extractHeaderParentAgentID(headers http.Header, root, reqRoot sessionObject, hasNestedReq bool) (parentAgentID, bodyParentAgentID string) {
	if root.Exists() {
		for _, path := range []string{"metadata.parent_agent_id", "metadata.parentAgentId"} {
			if val := normalizedSessionCandidate(root.Get(path).String()); val != "" {
				if bodyParentAgentID == "" {
					bodyParentAgentID = val
				}
				if val != "main" {
					return val, val
				}
			}
		}
	}
	for _, name := range []string{"X-Claude-Code-Parent-Agent-Id", "X-Parent-Agent-Id"} {
		if val := sessionHeaderValue(headers, name); val != "" && val != "main" {
			return val, bodyParentAgentID
		}
	}
	if hasNestedReq {
		for _, path := range []string{"metadata.parent_agent_id", "metadata.parentAgentId"} {
			if val := normalizedSessionCandidate(reqRoot.Get(path).String()); val != "" {
				if bodyParentAgentID == "" {
					bodyParentAgentID = val
				}
				if val != "main" {
					return val, val
				}
			}
		}
	}
	return "", bodyParentAgentID
}

func firstSessionHeaderValue(headers http.Header, names ...string) string {
	for _, name := range names {
		if value := sessionHeaderValue(headers, name); value != "" {
			return value
		}
	}
	return ""
}

func sessionHeaderValue(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if value := normalizedSessionCandidate(headers.Get(name)); value != "" {
		return value
	}
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if normalized := normalizedSessionCandidate(value); normalized != "" {
				return normalized
			}
		}
	}
	return ""
}

func normalizedSessionCandidate(raw string) string {
	return NormalizeExplicitID(raw)
}

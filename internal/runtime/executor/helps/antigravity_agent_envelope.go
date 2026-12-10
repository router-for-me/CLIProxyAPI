package helps

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const maxAntigravityPinnedIDsPerSession = 64

type antigravityAgentSession struct {
	cascade, trajectory    string
	mu                     sync.Mutex
	lastMillis             int64
	usedClaude             bool
	usedClaudeConservative bool
	conservativeKnown      bool
	usedNonGeminiModel     bool
	// activePinCount, ownedIDs, ownedIDOrder, current emitted IDs, primaryKey,
	// and aliasKeys are protected strictly by antigravityAgentOwnershipMu (never
	// session.mu) and bind active-session ID ownership and alias reachability
	// to this session's lifetime in antigravityAgentSessions.
	activePinCount     int
	ownedIDs           map[string]struct{}
	ownedIDOrder       []string
	ownedPromptIDs     map[string]struct{}
	ownedPromptIDOrder []string
	promptRemaps       map[string]string
	promptRemapOrder   []string
	scopedRemaps       map[antigravitySessionRemapKey]string
	scopedRemapOrder   []antigravitySessionRemapKey
	lastCascade        string
	lastTrajectory     string
	lastRoot           string
	lastParent         string
	lastRawCascade     string
	lastRawRoot        string
	lastRawParent      string
	lastRawTraj        string
	lastPromptID       string
	lastRawPromptID    string
	primaryKey         antigravityAgentSessionKey
	aliasKeys          map[antigravityAgentSessionKey]struct{}
}

type antigravityAgentIDKind uint8

const (
	antigravityAgentIDCascade antigravityAgentIDKind = iota
	antigravityAgentIDPrompt
	antigravityAgentIDTrajectory
)

type antigravitySessionRemapKey struct {
	kind  antigravityAgentIDKind
	rawID string
}

type antigravityAgentSessionKey struct {
	authID, sessionID, homeScope, grantScope string
	epoch                                    uint64
}

type antigravityAgentOwnerScope struct {
	authID, homeScope, grantScope string
	epoch                         uint64
}

type antigravityActiveOwnerEntry struct {
	owner    antigravityAgentOwnerScope
	refCount int
}

type antigravityAgentCascadeRemapKey struct {
	owner      antigravityAgentOwnerScope
	kind       antigravityAgentIDKind
	rawCascade string
}

var (
	antigravityAgentSessions       = newAntigravityAgentSessionsLRU(4096)
	antigravityAgentSessionAliases = newAntigravityAgentSessionAliasesLRU(16384)
	antigravityAgentOwnershipMu    sync.Mutex
	antigravityActiveSessionOwners = make(map[string]antigravityActiveOwnerEntry)
	antigravityAgentIDOwners       = cache.NewBoundedLRU[string, antigravityAgentOwnerScope](8192, nil)
	antigravityActivePromptOwners  = make(map[string]antigravityActiveOwnerEntry)
	antigravityAgentPromptIDOwners = cache.NewBoundedLRU[string, antigravityAgentOwnerScope](8192, nil)
	antigravityAgentCascadeRemaps  = cache.NewBoundedLRU[antigravityAgentCascadeRemapKey, string](8192, nil)
)

func newAntigravityAgentSessionsLRU(capacity int) *cache.BoundedLRU[antigravityAgentSessionKey, *antigravityAgentSession] {
	return cache.NewBoundedLRU[antigravityAgentSessionKey, *antigravityAgentSession](capacity, onAntigravityAgentSessionEvictLocked)
}

func newAntigravityAgentSessionAliasesLRU(capacity int) *cache.BoundedLRU[antigravityAgentSessionKey, *antigravityAgentSession] {
	return cache.NewBoundedLRU[antigravityAgentSessionKey, *antigravityAgentSession](capacity, onAntigravityAgentSessionAliasEvictLocked)
}

func onAntigravityAgentSessionAliasEvictLocked(aliasKey antigravityAgentSessionKey, evicted *antigravityAgentSession) {
	if evicted != nil && evicted.aliasKeys != nil {
		delete(evicted.aliasKeys, aliasKey)
	}
}

// onAntigravityAgentSessionEvictLocked runs synchronously inside
// antigravityAgentSessions.GetOrAdd while antigravityAgentOwnershipMu is held.
func onAntigravityAgentSessionEvictLocked(_ antigravityAgentSessionKey, evicted *antigravityAgentSession) {
	if evicted == nil {
		return
	}
	if evicted.activePinCount > 0 {
		evicted.activePinCount--
	}
	if evicted.activePinCount == 0 {
		releaseAntigravityActiveSessionOwnersLocked(evicted)
		releaseAntigravityAgentSessionAliasesLocked(evicted)
	}
}

func isCurrentAntigravitySessionIDLocked(session *antigravityAgentSession, id string) bool {
	if session == nil || id == "" {
		return false
	}
	return id == session.lastCascade ||
		id == session.lastTrajectory ||
		id == session.lastRoot ||
		id == session.lastParent
}

func evictOldestNonCurrentPinnedOwnerLocked(
	activeOwners map[string]antigravityActiveOwnerEntry,
	ownedIDs map[string]struct{},
	ownedIDOrder *[]string,
	isCurrent func(string) bool,
) bool {
	if len(ownedIDs) == 0 {
		return false
	}
	evictID := ""
	evictIdx := -1
	order := *ownedIDOrder
	for idx, candidate := range order {
		if _, exists := ownedIDs[candidate]; !exists {
			continue
		}
		if isCurrent(candidate) {
			continue
		}
		evictID = candidate
		evictIdx = idx
		break
	}
	if evictID == "" {
		for candidate := range ownedIDs {
			if !isCurrent(candidate) {
				evictID = candidate
				break
			}
		}
	}
	if evictID == "" {
		return false
	}
	delete(ownedIDs, evictID)
	if evictIdx >= 0 {
		*ownedIDOrder = append(order[:evictIdx], order[evictIdx+1:]...)
	}
	if entry, ok := activeOwners[evictID]; ok {
		entry.refCount--
		if entry.refCount <= 0 {
			delete(activeOwners, evictID)
		} else {
			activeOwners[evictID] = entry
		}
	}
	return true
}

func pinAntigravityActiveOwnerLocked(
	session *antigravityAgentSession,
	activeOwners map[string]antigravityActiveOwnerEntry,
	ownedIDs *map[string]struct{},
	ownedIDOrder *[]string,
	isCurrent func(string) bool,
	id string,
	ownerScope antigravityAgentOwnerScope,
) {
	if session == nil || session.activePinCount <= 0 || id == "" {
		return
	}
	if *ownedIDs != nil {
		if _, already := (*ownedIDs)[id]; already {
			return
		}
	}
	if existing, ok := activeOwners[id]; ok && existing.owner != ownerScope {
		return
	}
	if len(*ownedIDs) >= maxAntigravityPinnedIDsPerSession {
		if !evictOldestNonCurrentPinnedOwnerLocked(activeOwners, *ownedIDs, ownedIDOrder, isCurrent) {
			return
		}
	}
	if existing, ok := activeOwners[id]; ok {
		existing.refCount++
		activeOwners[id] = existing
	} else {
		activeOwners[id] = antigravityActiveOwnerEntry{
			owner:    ownerScope,
			refCount: 1,
		}
	}
	if *ownedIDs == nil {
		*ownedIDs = make(map[string]struct{}, 4)
	}
	(*ownedIDs)[id] = struct{}{}
	*ownedIDOrder = append(*ownedIDOrder, id)
}

func pinAntigravityActiveSessionOwnerLocked(session *antigravityAgentSession, id string, ownerScope antigravityAgentOwnerScope) {
	if session == nil {
		return
	}
	pinAntigravityActiveOwnerLocked(
		session,
		antigravityActiveSessionOwners,
		&session.ownedIDs,
		&session.ownedIDOrder,
		func(candidate string) bool { return isCurrentAntigravitySessionIDLocked(session, candidate) },
		id,
		ownerScope,
	)
}

func pinAntigravityActivePromptOwnerLocked(session *antigravityAgentSession, id string, ownerScope antigravityAgentOwnerScope) {
	if session == nil {
		return
	}
	pinAntigravityActiveOwnerLocked(
		session,
		antigravityActivePromptOwners,
		&session.ownedPromptIDs,
		&session.ownedPromptIDOrder,
		func(candidate string) bool { return candidate != "" && candidate == session.lastPromptID },
		id,
		ownerScope,
	)
}

func releaseAntigravityActiveOwnerSetLocked(
	activeOwners map[string]antigravityActiveOwnerEntry,
	ownedIDs *map[string]struct{},
	ownedIDOrder *[]string,
) {
	if len(*ownedIDs) == 0 {
		return
	}
	for id := range *ownedIDs {
		if entry, ok := activeOwners[id]; ok {
			entry.refCount--
			if entry.refCount <= 0 {
				delete(activeOwners, id)
			} else {
				activeOwners[id] = entry
			}
		}
	}
	*ownedIDs = nil
	*ownedIDOrder = nil
}

func pinAntigravitySessionPromptRemapLocked(session *antigravityAgentSession, rawPrompt, remappedPrompt string) {
	if session == nil || session.activePinCount <= 0 || rawPrompt == "" || remappedPrompt == "" {
		return
	}
	if session.promptRemaps != nil {
		if _, exists := session.promptRemaps[rawPrompt]; exists {
			session.promptRemaps[rawPrompt] = remappedPrompt
			return
		}
	}
	if len(session.promptRemaps) >= maxAntigravityPinnedIDsPerSession {
		evictRaw := ""
		evictIdx := -1
		for idx, candidate := range session.promptRemapOrder {
			if _, exists := session.promptRemaps[candidate]; !exists {
				continue
			}
			if candidate == session.lastRawPromptID {
				continue
			}
			evictRaw = candidate
			evictIdx = idx
			break
		}
		if evictRaw == "" {
			for candidate := range session.promptRemaps {
				if candidate != session.lastRawPromptID {
					evictRaw = candidate
					break
				}
			}
		}
		if evictRaw == "" {
			return
		}
		delete(session.promptRemaps, evictRaw)
		if evictIdx >= 0 {
			session.promptRemapOrder = append(session.promptRemapOrder[:evictIdx], session.promptRemapOrder[evictIdx+1:]...)
		}
	}
	if session.promptRemaps == nil {
		session.promptRemaps = make(map[string]string, 4)
	}
	session.promptRemaps[rawPrompt] = remappedPrompt
	session.promptRemapOrder = append(session.promptRemapOrder, rawPrompt)
}

func isCurrentAntigravitySessionRawRemapLocked(session *antigravityAgentSession, key antigravitySessionRemapKey) bool {
	if session == nil || key.rawID == "" {
		return false
	}
	switch key.kind {
	case antigravityAgentIDCascade:
		return key.rawID == session.lastRawCascade ||
			key.rawID == session.lastRawRoot ||
			key.rawID == session.lastRawParent
	case antigravityAgentIDTrajectory:
		return key.rawID == session.lastRawTraj
	default:
		return false
	}
}

func pinAntigravitySessionScopedRemapLocked(session *antigravityAgentSession, kind antigravityAgentIDKind, rawID, remappedID string) {
	if session == nil || session.activePinCount <= 0 || rawID == "" || remappedID == "" {
		return
	}
	key := antigravitySessionRemapKey{kind: kind, rawID: rawID}
	if session.scopedRemaps != nil {
		if _, exists := session.scopedRemaps[key]; exists {
			session.scopedRemaps[key] = remappedID
			return
		}
	}
	if len(session.scopedRemaps) >= maxAntigravityPinnedIDsPerSession {
		var evictKey antigravitySessionRemapKey
		evictIdx := -1
		for idx, candidate := range session.scopedRemapOrder {
			if _, exists := session.scopedRemaps[candidate]; !exists {
				continue
			}
			if isCurrentAntigravitySessionRawRemapLocked(session, candidate) {
				continue
			}
			evictKey = candidate
			evictIdx = idx
			break
		}
		if evictKey.rawID == "" {
			for candidate := range session.scopedRemaps {
				if !isCurrentAntigravitySessionRawRemapLocked(session, candidate) {
					evictKey = candidate
					break
				}
			}
		}
		if evictKey.rawID == "" {
			return
		}
		delete(session.scopedRemaps, evictKey)
		if evictIdx >= 0 {
			session.scopedRemapOrder = append(session.scopedRemapOrder[:evictIdx], session.scopedRemapOrder[evictIdx+1:]...)
		}
	}
	if session.scopedRemaps == nil {
		session.scopedRemaps = make(map[antigravitySessionRemapKey]string, 4)
	}
	session.scopedRemaps[key] = remappedID
	session.scopedRemapOrder = append(session.scopedRemapOrder, key)
}

func releaseAntigravityActiveSessionOwnersLocked(session *antigravityAgentSession) {
	if session == nil {
		return
	}
	releaseAntigravityActiveOwnerSetLocked(antigravityActiveSessionOwners, &session.ownedIDs, &session.ownedIDOrder)
	releaseAntigravityActiveOwnerSetLocked(antigravityActivePromptOwners, &session.ownedPromptIDs, &session.ownedPromptIDOrder)
	session.promptRemaps = nil
	session.promptRemapOrder = nil
	session.scopedRemaps = nil
	session.scopedRemapOrder = nil
}

func deriveAntigravityScopedUUID(owner antigravityAgentOwnerScope, kind antigravityAgentIDKind, rawID string, salt int) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "antigravity-remap\x00%d\x00%s\x00%s\x00%s\x00%d\x00%s\x00%d",
		kind, owner.authID, owner.homeScope, owner.grantScope, owner.epoch, rawID, salt)
	var sum [32]byte
	h.Sum(sum[:0])
	var u uuid.UUID
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x50
	u[8] = (u[8] & 0x3f) | 0x80
	return u.String()
}

func releaseAntigravityAgentSessionAliasesLocked(session *antigravityAgentSession) {
	if session == nil || len(session.aliasKeys) == 0 {
		return
	}
	aliasKeys := session.aliasKeys
	session.aliasKeys = nil
	for aliasKey := range aliasKeys {
		if current, ok := antigravityAgentSessionAliases.Peek(aliasKey); ok && current == session {
			antigravityAgentSessionAliases.Delete(aliasKey)
		}
	}
}

type antigravityJSONMember struct {
	key       string
	valRaw    string
	valResult ojson.Result
	updated   bool
}

func isAntigravityPayloadContainerKey(key string) bool {
	switch key {
	case "request", "labels", "metadata", "forkSource", "fork_source", "aicode", "entitlement",
		"toolConfig", "tool_config",
		"functionCallingConfig", "function_calling_config",
		"generationConfig", "generation_config",
		"thinkingConfig", "thinking_config":
		return true
	default:
		return false
	}
}

// DeduplicateAntigravityPayloadObjectKeysDoc structurally removes duplicate
// object keys (strict first-wins, matching session/info.go routing and
// keepalive detection) across Antigravity request payload containers
// (root object, request, labels, and nested config containers) before envelope
// mutation, service_account stripping, and FinalizePayloadDoc. All object
// reconstructions are performed strictly via *ojson.Doc writes. When no
// duplicate or escaped container keys exist, doc is left untouched.
func DeduplicateAntigravityPayloadObjectKeysDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	root := doc.Get("@this")
	if !root.IsObject() {
		return
	}
	deduped, changed := deduplicateAntigravityJSONObjectDoc(root, 0)
	if !changed || deduped == nil {
		return
	}
	*doc = *deduped
}

func deduplicateAntigravityJSONObjectDoc(obj ojson.Result, depth int) (*ojson.Doc, bool) {
	if !obj.IsObject() {
		return nil, false
	}
	var (
		members    []antigravityJSONMember
		seen       map[string]struct{}
		hasDup     bool
		hasEscaped bool
		changed    bool
		malformed  bool
	)
	obj.ForEach(func(k, v ojson.Result) bool {
		rawVal := strings.TrimSpace(v.Raw)
		if rawVal == "" {
			malformed = true
			return false
		}
		if seen == nil {
			seen = make(map[string]struct{}, 8)
		}
		if _, exists := seen[k.Str]; exists {
			// First-wins: drop trailing duplicates so routing, keepalive,
			// service_account stripping, and failover inspect the same key.
			hasDup = true
			return true
		}
		if strings.IndexByte(k.Raw, '\\') >= 0 {
			hasEscaped = true
		}
		seen[k.Str] = struct{}{}
		members = append(members, antigravityJSONMember{
			key:       k.Str,
			valRaw:    rawVal,
			valResult: v,
		})
		return true
	})
	if malformed {
		return nil, false
	}
	if depth < 3 {
		for i := range members {
			if !members[i].valResult.IsObject() || !isAntigravityPayloadContainerKey(members[i].key) {
				continue
			}
			if childDoc, childChanged := deduplicateAntigravityJSONObjectDoc(members[i].valResult, depth+1); childChanged && childDoc != nil {
				members[i].valRaw = childDoc.String()
				members[i].updated = true
				changed = true
			}
		}
	}
	if !hasDup && !hasEscaped && !changed {
		return nil, false
	}
	if !hasDup && !hasEscaped {
		updated := ojson.NewDocString(obj.Raw)
		for i := range members {
			if !members[i].updated {
				continue
			}
			if errSet := updated.SetRaw(":"+ojson.Escape(members[i].key), members[i].valRaw); errSet != nil {
				return nil, false
			}
		}
		return updated, true
	}
	rebuilt := ojson.NewDocString("{}")
	for i := range members {
		if errSet := rebuilt.SetRaw(":"+ojson.Escape(members[i].key), members[i].valRaw); errSet != nil {
			return nil, false
		}
	}
	return rebuilt, true
}

// IsAntigravityAnthropicModel reports whether model identifies an Anthropic
// model in Antigravity Hub 2.36.0 (matching model_config.InferAPIProviderFromModelName).
func IsAntigravityAnthropicModel(model string) bool {
	return util.IsClaudeModel(model)
}

// getFirstWinsAntigravityObjectField returns the value of the first matching
// literal key in obj without falling through to later duplicate sibling keys.
func getFirstWinsAntigravityObjectField(obj ojson.Result, targetKey string) ojson.Result {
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

// getFirstWinsAntigravityJSONPath walks keys level-by-level through nested JSON
// objects, stopping strictly at the first matching key at every level.
func getFirstWinsAntigravityJSONPath(root ojson.Result, keys ...string) ojson.Result {
	cur := root
	for _, key := range keys {
		cur = getFirstWinsAntigravityObjectField(cur, key)
		if !cur.Exists() {
			return ojson.Result{}
		}
	}
	return cur
}

func isAntigravityKeepaliveLabelsObject(labels ojson.Result) bool {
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

func antigravityRawEnvelopeLabelValueDoc(doc *ojson.Doc, key string) string {
	if doc == nil {
		return ""
	}
	root := doc.Get("@this")
	if !root.IsObject() {
		return ""
	}
	if val := getFirstWinsAntigravityJSONPath(root, "request", "labels", key); val.Type == ojson.String {
		if trimmed := strings.TrimSpace(val.Str); trimmed != "" {
			return trimmed
		}
	}
	if val := getFirstWinsAntigravityJSONPath(root, "labels", key); val.Type == ojson.String {
		if trimmed := strings.TrimSpace(val.Str); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ShouldPromoteAntigravitySubagentRequestTypeDoc reports whether doc carries a
// subagent cascade hierarchy (non-empty root_cascade_id or parent_cascade_id
// differing from the raw cascade_id before colon sanitization), matching native
// Hub 2.35.2 promotion of agent -> custom_agent.
func ShouldPromoteAntigravitySubagentRequestTypeDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	cascadeID := antigravityRawEnvelopeLabelValueDoc(doc, "cascade_id")
	rootCascadeID := antigravityRawEnvelopeLabelValueDoc(doc, "root_cascade_id")
	parentCascadeID := antigravityRawEnvelopeLabelValueDoc(doc, "parent_cascade_id")
	return (rootCascadeID != "" && rootCascadeID != cascadeID) ||
		(parentCascadeID != "" && parentCascadeID != cascadeID)
}

// IsAntigravityPromptCacheKeepaliveDoc reports whether doc represents a
// 270-second Antigravity prompt-cache keepalive ping using strict level-by-level
// first-wins key lookup matching outbound payload deduplication.
func IsAntigravityPromptCacheKeepaliveDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	root := doc.Get("@this")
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
	if gotReq && isAntigravityKeepaliveLabelsObject(getFirstWinsAntigravityObjectField(reqObj, "labels")) {
		return true
	}
	return gotLabels && isAntigravityKeepaliveLabelsObject(topLabels)
}

// ApplyAntigravityAgentEnvelopeWithOptions correlates request and label IDs within the
// active credential-scoped session, remapping foreign native cascade/trajectory IDs on
// cross-account failover and enforcing request.sessionId == HashAntigravitySessionID(effectiveCascade).
func ApplyAntigravityAgentEnvelopeWithOptions(doc *ojson.Doc, auth *cliproxyauth.Auth, sessionID, modelName, modelEnum string, forceFailover bool, strict ...bool) {
	applyAntigravityAgentEnvelope(doc, auth, sessionID, modelName, modelEnum, forceFailover, len(strict) > 0 && strict[0], false)
}

// ApplyAntigravityAgentEnvelopeWithStableIDs derives session IDs deterministically
// from the credential and downstream session, so a CPA restart does not change
// the cascade/trajectory of an ongoing conversation.
func ApplyAntigravityAgentEnvelopeWithStableIDs(doc *ojson.Doc, auth *cliproxyauth.Auth, sessionID, modelName, modelEnum string, forceFailover, strict, stable bool) {
	applyAntigravityAgentEnvelope(doc, auth, sessionID, modelName, modelEnum, forceFailover, strict, stable)
}

// ApplyAntigravityAgentEnvelope preserves the default cold-turn identity behavior.
func ApplyAntigravityAgentEnvelope(doc *ojson.Doc, auth *cliproxyauth.Auth, sessionID, modelName, modelEnum string, forceFailoverOpt ...bool) {
	applyAntigravityAgentEnvelope(doc, auth, sessionID, modelName, modelEnum, len(forceFailoverOpt) > 0 && forceFailoverOpt[0], false, false)
}

func applyAntigravityAgentEnvelope(doc *ojson.Doc, auth *cliproxyauth.Auth, sessionID, modelName, modelEnum string, forceFailover, strict, stable bool) {
	if doc == nil {
		return
	}
	// Ensure duplicate object keys (e.g. duplicate request or duplicate
	// cascade_id inside labels) are collapsed before reading or mutating fields.
	DeduplicateAntigravityPayloadObjectKeysDoc(doc)

	key := antigravityAgentSessionKey{sessionID: sessionID}
	if auth != nil {
		key.authID = strings.TrimSpace(auth.ID)
		key.homeScope = strings.TrimSpace(auth.Attributes[cliproxyauth.AntigravityModelEnumHomeScopeAttribute])
		if key.homeScope == "" {
			key.epoch = auth.RegistrationEpoch
			if key.epoch == 0 {
				key.grantScope = antigravityAgentGrantScope(auth)
			}
		}
	}
	if (strict || stable) && key.authID != "" {
		key.grantScope = cliproxyauth.AntigravityAuthGrantFingerprint(auth)
		if key.grantScope == "" {
			key.grantScope = antigravityAgentGrantScope(auth)
		}
	}
	newSessionID := func(kind string) string {
		if (strict || stable) && key.authID != "" && key.sessionID != "" && !forceFailover {
			grant := key.grantScope
			if grant == "" && key.homeScope == "" {
				return uuid.NewString()
			}
			identity := fmt.Sprintf("%q/%q/%q/%q/%q", key.authID, key.homeScope, grant, key.sessionID, kind)
			return uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()
		}
		return uuid.NewString()
	}
	ownerScope := antigravityAgentOwnerScope{
		authID:     key.authID,
		homeScope:  key.homeScope,
		grantScope: key.grantScope,
		epoch:      key.epoch,
	}
	hasCredIdentity := ownerScope.authID != ""
	isKeepalive := IsAntigravityPromptCacheKeepaliveDoc(doc)
	model := strings.ToLower(modelName)
	isAnthropic := IsAntigravityAnthropicModel(modelName)
	contents := doc.Get("request.contents")
	hasPriorModelTurn := antigravityContentsHasPriorModelTurn(contents)
	incomingUsedClaude := strings.EqualFold(strings.TrimSpace(doc.Get("request.labels.used_claude").String()), "true")
	rawIncomingConservative := strings.TrimSpace(doc.Get("request.labels.used_claude_conservative").String())
	hasIncomingConservative := rawIncomingConservative != ""
	incomingUsedClaudeConservative := strings.EqualFold(rawIncomingConservative, "true")
	incomingUsedNonGemini := strings.EqualFold(strings.TrimSpace(doc.Get("request.labels.used_non_gemini_model").String()), "true")

	rawIncomingCascade := doc.Get("request.labels.cascade_id").String()
	rawIncomingRoot := doc.Get("request.labels.root_cascade_id").String()
	rawIncomingParent := doc.Get("request.labels.parent_cascade_id").String()
	rawIncomingTrajectory := doc.Get("request.labels.trajectory_id").String()
	rawIncomingPromptID := doc.Get("request.labels.prompt_id").String()
	if strings.TrimSpace(rawIncomingPromptID) == "" {
		rawIncomingPromptID = doc.Get("labels.prompt_id").String()
	}
	incomingCascade := strings.ReplaceAll(strings.TrimSpace(rawIncomingCascade), ":", "-")
	incomingRoot := strings.ReplaceAll(strings.TrimSpace(rawIncomingRoot), ":", "-")
	incomingParent := strings.ReplaceAll(strings.TrimSpace(rawIncomingParent), ":", "-")
	incomingTrajectory := strings.ReplaceAll(strings.TrimSpace(rawIncomingTrajectory), ":", "-")
	incomingPromptID := strings.ReplaceAll(strings.TrimSpace(rawIncomingPromptID), ":", "-")

	incomingIDs := make([]string, 0, 4)
	appendUniqueID := func(id string) {
		if id == "" {
			return
		}
		for _, existing := range incomingIDs {
			if existing == id {
				return
			}
		}
		incomingIDs = append(incomingIDs, id)
	}
	appendUniqueID(incomingCascade)
	appendUniqueID(incomingTrajectory)
	appendUniqueID(incomingRoot)
	appendUniqueID(incomingParent)

	turns, results := antigravityAgentProgress(contents)
	lastStep := turns + results
	reqTypePrefix := strings.TrimSpace(doc.Get("requestType").String())
	if reqTypePrefix != "custom_agent" {
		reqTypePrefix = "agent"
	}

	var (
		cascade, trajectory    string
		effectiveCascade       string
		effectiveTrajectory    string
		effectiveRoot          string
		effectiveParent        string
		effectivePromptID      string
		stamp                  int64
		usedClaude             bool
		usedClaudeConservative bool
		usedNonGemini          bool
		idOwnerConflict        bool
		promptOwnerConflict    bool
	)

	// Perform session lookup, provenance latching, ownership verification,
	// effective ID resolution/remapping, ownership claiming (for both accepted
	// incoming IDs AND final emitted/proxy-generated IDs), FNV alias registration,
	// and session state commit inside ONE atomic critical section under
	// antigravityAgentOwnershipMu (strict lock order: antigravityAgentOwnershipMu ->
	// session.mu). Keepalive pings remain strictly read-only.
	antigravityAgentOwnershipMu.Lock()
	var (
		session            *antigravityAgentSession
		activeSession      *antigravityAgentSession
		hadExistingSession bool
	)
	if isKeepalive {
		stamp = time.Now().UnixMilli()
		existingSession, ok := antigravityAgentSessions.Peek(key)
		if !ok || existingSession == nil {
			existingSession, ok = antigravityAgentSessionAliases.Peek(key)
		}
		if ok && existingSession != nil {
			activeSession = existingSession
			hadExistingSession = true
			existingSession.mu.Lock()
			cascade = existingSession.cascade
			trajectory = existingSession.trajectory
			usedClaude = existingSession.usedClaude || incomingUsedClaude || isAnthropic
			legacyDefault := !existingSession.conservativeKnown && !hasIncomingConservative && hasPriorModelTurn
			usedClaudeConservative = existingSession.usedClaudeConservative || incomingUsedClaudeConservative || usedClaude || legacyDefault
			usedNonGemini = existingSession.usedNonGeminiModel || incomingUsedNonGemini || !strings.Contains(model, "gemini")
			existingSession.mu.Unlock()
		} else {
			cascade = newSessionID("cascade")
			trajectory = newSessionID("trajectory")
			usedClaude = incomingUsedClaude || isAnthropic
			legacyDefault := !hasIncomingConservative && hasPriorModelTurn
			usedClaudeConservative = incomingUsedClaudeConservative || usedClaude || legacyDefault
			usedNonGemini = incomingUsedNonGemini || !strings.Contains(model, "gemini")
		}
	} else {
		var ok bool
		session, ok = antigravityAgentSessions.Get(key)
		if ok && session != nil {
			hadExistingSession = true
		} else {
			if aliased, okAlias := antigravityAgentSessionAliases.Get(key); okAlias && aliased != nil && aliased.activePinCount > 0 {
				session = aliased
				hadExistingSession = true
				if primary, okPrimary := antigravityAgentSessions.Peek(session.primaryKey); okPrimary && primary == session {
					antigravityAgentSessions.Get(session.primaryKey)
				}
			} else {
				session = antigravityAgentSessions.GetOrAdd(key, func() *antigravityAgentSession {
					return &antigravityAgentSession{
						cascade:        newSessionID("cascade"),
						trajectory:     newSessionID("trajectory"),
						activePinCount: 1,
						primaryKey:     key,
					}
				})
			}
		}
		session.mu.Lock()
		stamp = max(time.Now().UnixMilli(), session.lastMillis+1)
		session.lastMillis = stamp
		if incomingUsedClaude || isAnthropic {
			session.usedClaude = true
		}
		if incomingUsedClaudeConservative || session.usedClaude {
			session.usedClaudeConservative = true
		} else if !session.conservativeKnown && !hasIncomingConservative && hasPriorModelTurn {
			// Legacy multi-turn history arriving cold without used_claude_conservative
			// defaults conservatively to "true" (Hub 2.36.0 02 §2 / 06 §17.5).
			session.usedClaudeConservative = true
		}
		session.conservativeKnown = true
		if incomingUsedNonGemini || !strings.Contains(model, "gemini") {
			session.usedNonGeminiModel = true
		}
		cascade = session.cascade
		trajectory = session.trajectory
		usedClaude = session.usedClaude
		usedClaudeConservative = session.usedClaudeConservative
		usedNonGemini = session.usedNonGeminiModel
		activeSession = session
	}

	effectiveCascade = cascade
	effectiveTrajectory = trajectory

	lookupOwnerLocked := func(
		activeOwners map[string]antigravityActiveOwnerEntry,
		idOwners *cache.BoundedLRU[string, antigravityAgentOwnerScope],
		id string,
	) (antigravityAgentOwnerScope, bool) {
		if active, okActive := activeOwners[id]; okActive {
			return active.owner, true
		}
		if isKeepalive {
			return idOwners.Peek(id)
		}
		return idOwners.Get(id)
	}
	// Read-only foreign-ownership checks used before emitting any cached or
	// deterministically derived ID so keepalive stays read-only and never
	// collides with an ID claimed by another credential.
	isForeignSessionOwnerLocked := func(candidate string) bool {
		if !hasCredIdentity || candidate == "" {
			return false
		}
		if active, okActive := antigravityActiveSessionOwners[candidate]; okActive {
			return active.owner != ownerScope
		}
		if owner, okLRU := antigravityAgentIDOwners.Peek(candidate); okLRU {
			return owner != ownerScope
		}
		return false
	}
	isForeignPromptOwnerLocked := func(candidate string) bool {
		if !hasCredIdentity || candidate == "" {
			return false
		}
		if active, okActive := antigravityActivePromptOwners[candidate]; okActive {
			return active.owner != ownerScope
		}
		if owner, okLRU := antigravityAgentPromptIDOwners.Peek(candidate); okLRU {
			return owner != ownerScope
		}
		return false
	}
	lookupExistingScopedRemapLocked := func(kind antigravityAgentIDKind, rawID string) (string, bool) {
		if rawID == "" {
			return "", false
		}
		if activeSession != nil {
			if kind == antigravityAgentIDPrompt {
				if activeSession.promptRemaps != nil {
					if mapped, ok := activeSession.promptRemaps[rawID]; ok && mapped != "" && mapped != rawID {
						return mapped, true
					}
				}
			} else if activeSession.scopedRemaps != nil {
				if mapped, ok := activeSession.scopedRemaps[antigravitySessionRemapKey{kind: kind, rawID: rawID}]; ok && mapped != "" && mapped != rawID {
					return mapped, true
				}
			}
		}
		remapKey := antigravityAgentCascadeRemapKey{
			owner:      ownerScope,
			kind:       kind,
			rawCascade: rawID,
		}
		var mapped string
		var ok bool
		if isKeepalive {
			mapped, ok = antigravityAgentCascadeRemaps.Peek(remapKey)
		} else {
			mapped, ok = antigravityAgentCascadeRemaps.Get(remapKey)
		}
		if ok && mapped != "" && mapped != rawID {
			return mapped, true
		}
		return "", false
	}

	var (
		cascadeConflict  bool
		rootConflict     bool
		parentConflict   bool
		trajConflict     bool
		failoverConflict bool
	)
	if hasCredIdentity {
		type idOwnership struct {
			hasForeign       bool
			ownedBySelf      bool
			hasExistingRemap bool
		}
		evalSessionIDLocked := func(rawID string, kind antigravityAgentIDKind, sessionMatched bool) idOwnership {
			if rawID == "" {
				return idOwnership{}
			}
			var st idOwnership
			if activeSession != nil && activeSession.scopedRemaps != nil {
				if mapped, ok := activeSession.scopedRemaps[antigravitySessionRemapKey{kind: kind, rawID: rawID}]; ok && mapped != "" && mapped != rawID {
					st.hasExistingRemap = true
				}
			}
			if owner, ok := lookupOwnerLocked(antigravityActiveSessionOwners, antigravityAgentIDOwners, rawID); ok {
				if owner != ownerScope {
					st.hasForeign = true
				} else {
					st.ownedBySelf = true
				}
			}
			if !st.hasForeign && sessionMatched {
				st.ownedBySelf = true
			}
			if !st.hasExistingRemap && !st.hasForeign && !st.ownedBySelf {
				if _, okRemap := lookupExistingScopedRemapLocked(kind, rawID); okRemap {
					st.hasExistingRemap = true
				}
			}
			return st
		}
		cascadeState := evalSessionIDLocked(incomingCascade, antigravityAgentIDCascade, hadExistingSession && cascade == incomingCascade)
		rootState := evalSessionIDLocked(incomingRoot, antigravityAgentIDCascade, hadExistingSession && isCurrentAntigravitySessionIDLocked(activeSession, incomingRoot))
		parentState := evalSessionIDLocked(incomingParent, antigravityAgentIDCascade, hadExistingSession && isCurrentAntigravitySessionIDLocked(activeSession, incomingParent))
		trajState := evalSessionIDLocked(incomingTrajectory, antigravityAgentIDTrajectory, hadExistingSession && trajectory == incomingTrajectory)

		anyForeignOwner := cascadeState.hasForeign || rootState.hasForeign || parentState.hasForeign || trajState.hasForeign
		allIncomingSelfOwned := len(incomingIDs) > 0 &&
			(incomingCascade == "" || cascadeState.ownedBySelf) &&
			(incomingRoot == "" || rootState.ownedBySelf) &&
			(incomingParent == "" || parentState.ownedBySelf) &&
			(incomingTrajectory == "" || trajState.ownedBySelf)
		// Preserve an account's own IDs when returning A->B->A or when parent/root
		// already belong to the target account; remap foreign, previously remapped,
		// or unowned failover IDs individually per field.
		failoverConflict = anyForeignOwner || (forceFailover && !allIncomingSelfOwned)

		cascadeConflict = incomingCascade != "" && (cascadeState.hasForeign || cascadeState.hasExistingRemap || (failoverConflict && !cascadeState.ownedBySelf))
		rootConflict = incomingRoot != "" && (rootState.hasForeign || rootState.hasExistingRemap || (failoverConflict && !rootState.ownedBySelf))
		parentConflict = incomingParent != "" && (parentState.hasForeign || parentState.hasExistingRemap || (failoverConflict && !parentState.ownedBySelf))
		trajConflict = incomingTrajectory != "" && (trajState.hasForeign || trajState.hasExistingRemap || (failoverConflict && !trajState.ownedBySelf))
		idOwnerConflict = cascadeConflict || rootConflict || parentConflict || trajConflict || failoverConflict

		promptHasForeignOwner := false
		promptOwnedBySelf := false
		promptHasExistingRemap := false
		if incomingPromptID != "" {
			if activeSession != nil && activeSession.promptRemaps != nil {
				if mapped, ok := activeSession.promptRemaps[incomingPromptID]; ok && mapped != "" && mapped != incomingPromptID {
					promptHasExistingRemap = true
				}
			}
			if owner, ok := lookupOwnerLocked(antigravityActivePromptOwners, antigravityAgentPromptIDOwners, incomingPromptID); ok {
				if owner != ownerScope {
					promptHasForeignOwner = true
				} else {
					promptOwnedBySelf = true
				}
			}
			if !promptHasExistingRemap && !promptHasForeignOwner && !promptOwnedBySelf {
				if _, okRemap := lookupExistingScopedRemapLocked(antigravityAgentIDPrompt, incomingPromptID); okRemap {
					promptHasExistingRemap = true
				}
			}
		}
		promptOwnerConflict = promptHasForeignOwner || promptHasExistingRemap || (failoverConflict && !promptOwnedBySelf)
	}

	conflictsWithAvoid := func(candidate, rawID string, avoid []string) bool {
		if candidate == "" || candidate == rawID {
			return true
		}
		for _, bad := range avoid {
			if bad != "" && candidate == bad {
				return true
			}
		}
		return false
	}

	remapScopedIDLocked := func(kind antigravityAgentIDKind, rawID string, avoid ...string) string {
		if rawID == "" {
			return ""
		}
		remapKey := antigravityAgentCascadeRemapKey{owner: ownerScope, kind: kind, rawCascade: rawID}
		isForeignCandidate := isForeignSessionOwnerLocked
		if kind == antigravityAgentIDPrompt {
			isForeignCandidate = isForeignPromptOwnerLocked
		}
		if remapped, ok := lookupExistingScopedRemapLocked(kind, rawID); ok &&
			!conflictsWithAvoid(remapped, rawID, avoid) &&
			!isForeignCandidate(remapped) {
			if !isKeepalive {
				antigravityAgentCascadeRemaps.GetOrAdd(remapKey, func() string {
					return remapped
				})
			}
			return remapped
		}
		if !isKeepalive {
			antigravityAgentCascadeRemaps.Delete(remapKey)
		}
		for salt := 0; ; salt++ {
			candidate := deriveAntigravityScopedUUID(ownerScope, kind, rawID, salt)
			if !conflictsWithAvoid(candidate, rawID, avoid) && !isForeignCandidate(candidate) {
				if !isKeepalive {
					antigravityAgentCascadeRemaps.GetOrAdd(remapKey, func() string {
						return candidate
					})
				}
				return candidate
			}
		}
	}

	// Resolve each hierarchy ID individually: preserve self-owned or non-conflicting
	// IDs, remap conflicted or previously remapped IDs deterministically, and keep
	// proxy-generated cascades distinct from incoming root/parent hierarchy IDs.
	if incomingCascade != "" {
		if cascadeConflict {
			var cascadeAvoid []string
			if incomingRoot != "" && !rootConflict && incomingRoot != incomingCascade {
				cascadeAvoid = append(cascadeAvoid, incomingRoot)
			}
			if incomingParent != "" && !parentConflict && incomingParent != incomingCascade {
				cascadeAvoid = append(cascadeAvoid, incomingParent)
			}
			effectiveCascade = remapScopedIDLocked(antigravityAgentIDCascade, incomingCascade, cascadeAvoid...)
		} else {
			effectiveCascade = incomingCascade
		}
	} else if !hadExistingSession && failoverConflict && hasCredIdentity {
		var cascadeSeed string
		switch {
		case key.sessionID != "":
			cascadeSeed = "session-cascade\x00" + key.sessionID
		case incomingRoot != "":
			cascadeSeed = "root-cascade\x00" + incomingRoot
		case incomingParent != "":
			cascadeSeed = "parent-cascade\x00" + incomingParent
		case incomingTrajectory != "":
			cascadeSeed = "traj-cascade\x00" + incomingTrajectory
		case incomingPromptID != "":
			cascadeSeed = "prompt-cascade\x00" + incomingPromptID
		}
		if cascadeSeed != "" {
			var cascadeAvoid []string
			if incomingRoot != "" {
				cascadeAvoid = append(cascadeAvoid, incomingRoot)
			}
			if incomingParent != "" {
				cascadeAvoid = append(cascadeAvoid, incomingParent)
			}
			for salt := 0; ; salt++ {
				candidate := deriveAntigravityScopedUUID(ownerScope, antigravityAgentIDCascade, cascadeSeed, salt)
				if !conflictsWithAvoid(candidate, "", cascadeAvoid) && !isForeignSessionOwnerLocked(candidate) {
					effectiveCascade = candidate
					break
				}
			}
		}
	} else if (incomingRoot != "" && effectiveCascade == incomingRoot) ||
		(incomingParent != "" && effectiveCascade == incomingParent) {
		for {
			candidate := uuid.NewString()
			if candidate != incomingRoot && candidate != incomingParent && !isForeignSessionOwnerLocked(candidate) {
				effectiveCascade = candidate
				break
			}
		}
	}

	if incomingRoot == "" {
		if cascadeConflict || failoverConflict {
			effectiveRoot = effectiveCascade
		}
	} else if incomingRoot == incomingCascade {
		effectiveRoot = effectiveCascade
	} else if rootConflict {
		rootAvoid := []string{effectiveCascade}
		if incomingParent != "" && !parentConflict && incomingParent != incomingRoot {
			rootAvoid = append(rootAvoid, incomingParent)
		}
		effectiveRoot = remapScopedIDLocked(antigravityAgentIDCascade, incomingRoot, rootAvoid...)
	} else {
		effectiveRoot = incomingRoot
	}

	if incomingParent != "" {
		switch incomingParent {
		case incomingCascade:
			effectiveParent = effectiveCascade
		case incomingRoot:
			effectiveParent = effectiveRoot
		default:
			if parentConflict {
				effectiveParent = remapScopedIDLocked(antigravityAgentIDCascade, incomingParent, effectiveCascade, effectiveRoot)
			} else {
				effectiveParent = incomingParent
			}
		}
	}

	currentRoot := effectiveRoot
	if currentRoot == "" {
		currentRoot = effectiveCascade
	}
	currentParent := effectiveParent

	if incomingTrajectory != "" {
		if trajConflict {
			effectiveTrajectory = remapScopedIDLocked(antigravityAgentIDTrajectory, incomingTrajectory, effectiveCascade, currentRoot, currentParent)
		} else {
			effectiveTrajectory = incomingTrajectory
		}
	} else if !hadExistingSession && (cascadeConflict || failoverConflict) && effectiveCascade != "" {
		trajSeed := "session-trajectory\x00" + effectiveCascade
		trajAvoid := []string{effectiveCascade, currentRoot, currentParent}
		for salt := 0; ; salt++ {
			candidate := deriveAntigravityScopedUUID(ownerScope, antigravityAgentIDTrajectory, trajSeed, salt)
			if !conflictsWithAvoid(candidate, "", trajAvoid) && !isForeignSessionOwnerLocked(candidate) {
				effectiveTrajectory = candidate
				break
			}
		}
	}

	if incomingPromptID != "" {
		if promptOwnerConflict {
			effectivePromptID = remapScopedIDLocked(antigravityAgentIDPrompt, incomingPromptID, effectiveCascade, currentRoot, currentParent, effectiveTrajectory)
		} else {
			effectivePromptID = incomingPromptID
		}
	}

	if !isKeepalive {
		if session != nil {
			session.cascade = effectiveCascade
			session.trajectory = effectiveTrajectory
			session.mu.Unlock()
			session.lastCascade = effectiveCascade
			session.lastTrajectory = effectiveTrajectory
			session.lastRoot = currentRoot
			session.lastParent = currentParent
			session.lastPromptID = effectivePromptID
			if cascadeConflict && incomingCascade != "" && effectiveCascade != "" {
				session.lastRawCascade = incomingCascade
			}
			if rootConflict && incomingRoot != "" && currentRoot != "" {
				session.lastRawRoot = incomingRoot
			}
			if parentConflict && incomingParent != "" && currentParent != "" {
				session.lastRawParent = incomingParent
			}
			if trajConflict && incomingTrajectory != "" && effectiveTrajectory != "" {
				session.lastRawTraj = incomingTrajectory
			}
			if cascadeConflict && incomingCascade != "" && effectiveCascade != "" {
				pinAntigravitySessionScopedRemapLocked(session, antigravityAgentIDCascade, incomingCascade, effectiveCascade)
			}
			if rootConflict && incomingRoot != "" && currentRoot != "" {
				pinAntigravitySessionScopedRemapLocked(session, antigravityAgentIDCascade, incomingRoot, currentRoot)
			}
			if parentConflict && incomingParent != "" && currentParent != "" {
				pinAntigravitySessionScopedRemapLocked(session, antigravityAgentIDCascade, incomingParent, currentParent)
			}
			if trajConflict && incomingTrajectory != "" && effectiveTrajectory != "" {
				pinAntigravitySessionScopedRemapLocked(session, antigravityAgentIDTrajectory, incomingTrajectory, effectiveTrajectory)
			}
			if promptOwnerConflict && incomingPromptID != "" && effectivePromptID != "" {
				pinAntigravitySessionPromptRemapLocked(session, incomingPromptID, effectivePromptID)
				session.lastRawPromptID = incomingPromptID
			}
		}
		if hasCredIdentity {
			claimOwnerLocked := func(id string) {
				if id == "" {
					return
				}
				antigravityAgentIDOwners.GetOrAdd(id, func() antigravityAgentOwnerScope {
					return ownerScope
				})
				pinAntigravityActiveSessionOwnerLocked(session, id, ownerScope)
			}
			claimPromptOwnerLocked := func(id string) {
				if id == "" {
					return
				}
				antigravityAgentPromptIDOwners.GetOrAdd(id, func() antigravityAgentOwnerScope {
					return ownerScope
				})
				pinAntigravityActivePromptOwnerLocked(session, id, ownerScope)
			}
			// Claim all final emitted IDs (which already include accepted incoming IDs
			// while excluding any remapped foreign IDs) so another account can never
			// reuse this account's emitted IDs without remapping.
			claimOwnerLocked(effectiveCascade)
			claimOwnerLocked(effectiveTrajectory)
			claimOwnerLocked(currentRoot)
			claimOwnerLocked(currentParent)
			claimPromptOwnerLocked(effectivePromptID)

			// Bind verified FNV-1a sessionId alias keys to this session so a later
			// turn carrying only request.sessionId == HashAntigravitySessionID(C)
			// stays correlated on the exact same cascade and trajectory.
			if session != nil && session.activePinCount > 0 && effectiveCascade != "" {
				fnvSessionID := HashAntigravitySessionID([]byte(effectiveCascade))
				bindAliasLocked := func(aliasSID string) {
					if aliasSID == "" || aliasSID == key.sessionID {
						return
					}
					aliasKey := key
					aliasKey.sessionID = aliasSID
					if existing, okAlias := antigravityAgentSessionAliases.Peek(aliasKey); okAlias && existing == session {
						if session.aliasKeys == nil {
							session.aliasKeys = make(map[antigravityAgentSessionKey]struct{}, 5)
						}
						session.aliasKeys[aliasKey] = struct{}{}
						return
					}
					antigravityAgentSessionAliases.Delete(aliasKey)
					antigravityAgentSessionAliases.GetOrAdd(aliasKey, func() *antigravityAgentSession {
						return session
					})
					if session.aliasKeys == nil {
						session.aliasKeys = make(map[antigravityAgentSessionKey]struct{}, 5)
					}
					session.aliasKeys[aliasKey] = struct{}{}
				}
				positiveSessionID := PositiveAntigravitySessionID(fnvSessionID)
				bindAliasLocked(fnvSessionID)
				bindAliasLocked("session:" + fnvSessionID)
				bindAliasLocked(ScopeAntigravitySessionIDForAuth(ownerScope.authID, fnvSessionID))
				bindAliasLocked(formatAntigravitySessionIDForAuth("canonical-session", ownerScope.authID, fnvSessionID))
				bindAliasLocked(formatAntigravitySessionIDForAuth("canonical-session", ownerScope.authID, "session:"+fnvSessionID))
				// The CLI profile emits a positive signed 64-bit sessionId. Bind
				// that wire form and its scoped aliases too, otherwise a follow-up
				// carrying only the emitted value starts a new cascade.
				bindAliasLocked(positiveSessionID)
				bindAliasLocked("session:" + positiveSessionID)
				bindAliasLocked(ScopeAntigravitySessionIDForAuth(ownerScope.authID, positiveSessionID))
				bindAliasLocked(formatAntigravitySessionIDForAuth("canonical-session", ownerScope.authID, positiveSessionID))
				bindAliasLocked(formatAntigravitySessionIDForAuth("canonical-session", ownerScope.authID, "session:"+positiveSessionID))
			}
		}
	}
	antigravityAgentOwnershipMu.Unlock()

	if cascadeConflict || failoverConflict {
		_ = doc.Set("request.labels.cascade_id", effectiveCascade)
	} else if incomingCascade != "" && rawIncomingCascade != effectiveCascade {
		// Write back trimmed/sanitized incoming labels so derived requestId segments
		// match request.labels identically.
		_ = doc.Set("request.labels.cascade_id", effectiveCascade)
	}
	if rootConflict || cascadeConflict || failoverConflict {
		_ = doc.Set("request.labels.root_cascade_id", currentRoot)
	} else if incomingRoot != "" && rawIncomingRoot != currentRoot {
		_ = doc.Set("request.labels.root_cascade_id", currentRoot)
	}
	if incomingParent != "" && (parentConflict || rawIncomingParent != currentParent) {
		_ = doc.Set("request.labels.parent_cascade_id", currentParent)
	}
	if trajConflict || cascadeConflict || failoverConflict {
		// Cross-account failover or cascade/trajectory remap: rewrite trajectory
		// and request identifiers so foreign provenance never leaks onto this account.
		_ = doc.Set("request.labels.trajectory_id", effectiveTrajectory)
		existingReqID := strings.TrimSpace(doc.Get("request.labels.request_id").String())
		if _, kaSuffix, hasKA := strings.Cut(existingReqID, "-keepalive-"); hasKA {
			_ = doc.Set("request.labels.request_id", effectiveTrajectory+"-keepalive-"+kaSuffix)
		} else {
			_ = doc.Set("request.labels.request_id", effectiveTrajectory+"-"+strconv.Itoa(turns))
		}
		_ = doc.Delete("request.labels." + ojson.Escape("X-Aicode-Request-Id"))
		_ = doc.Set("requestId", fmt.Sprintf("%s/%s/%d/%s/%d", reqTypePrefix, effectiveCascade, stamp, effectiveTrajectory, lastStep+1))
	} else {
		if incomingTrajectory != "" && rawIncomingTrajectory != effectiveTrajectory {
			_ = doc.Set("request.labels.trajectory_id", effectiveTrajectory)
		}
		if strings.TrimSpace(doc.Get("requestId").String()) == "" {
			_ = doc.Set("requestId", fmt.Sprintf("%s/%s/%d/%s/%d", reqTypePrefix, effectiveCascade, stamp, effectiveTrajectory, lastStep+1))
		}
	}
	if promptOwnerConflict {
		if effectivePromptID != "" {
			_ = doc.Set("request.labels.prompt_id", effectivePromptID)
		}
	} else if idOwnerConflict && effectivePromptID != "" && strings.TrimSpace(doc.Get("request.labels.prompt_id").String()) == "" {
		_ = doc.Set("request.labels.prompt_id", effectivePromptID)
	}
	if idOwnerConflict || promptOwnerConflict {
		if doc.Get("labels.prompt_id").Exists() {
			_ = doc.Delete("labels.prompt_id")
		}
		_ = doc.Delete("request.labels." + ojson.Escape("X-Aicode-Prompt-Id"))
		if doc.Get("labels." + ojson.Escape("X-Aicode-Prompt-Id")).Exists() {
			_ = doc.Delete("labels." + ojson.Escape("X-Aicode-Prompt-Id"))
		}
	}

	setIfEmptyString := func(path, value string) {
		if strings.TrimSpace(doc.Get(path).String()) == "" {
			_ = doc.Set(path, value)
		}
	}
	setIfEmptyString("request.labels.cascade_id", effectiveCascade)
	setIfEmptyString("request.labels.root_cascade_id", effectiveCascade)
	setIfEmptyString("request.labels.trajectory_id", effectiveTrajectory)
	fallbackRequestID := strings.TrimSpace(doc.Get("request.labels." + ojson.Escape("X-Aicode-Request-Id")).String())
	if fallbackRequestID == "" {
		fallbackRequestID = effectiveTrajectory + "-" + strconv.Itoa(turns)
	}
	setIfEmptyString("request.labels.request_id", fallbackRequestID)
	setIfEmptyString("request.labels.last_step_index", strconv.Itoa(lastStep))
	if modelEnum != "" {
		_ = doc.Set("request.labels.model_enum", modelEnum)
	} else {
		_ = doc.Delete("request.labels.model_enum")
	}
	_ = doc.Set("request.labels.used_claude", strconv.FormatBool(usedClaude))
	_ = doc.Set("request.labels.used_claude_conservative", strconv.FormatBool(usedClaudeConservative))
	_ = doc.Set("request.labels.used_non_gemini_model", strconv.FormatBool(usedNonGemini))
	if hasCredIdentity || strings.TrimSpace(doc.Get("request.sessionId").String()) == "" {
		_ = doc.Set("request.sessionId", HashAntigravitySessionID([]byte(effectiveCascade)))
	}
	sanitizeAntigravityAgentLabelsDoc(doc)
}

// isForbiddenAntigravityAgentLabelKey reports whether key is a Hub 2.36.0
// internal remote-control or event-time telemetry label that must be scrubbed
// from client-supplied request.labels before outbound emission.
func isForbiddenAntigravityAgentLabelKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "via_remote_control",
		"remote_control_transport",
		"remote_control_user_agent",
		"client_event_time_ms":
		return true
	default:
		return false
	}
}

// ScrubAntigravityForbiddenLabelsDoc removes Hub 2.36.0 forbidden internal
// telemetry labels from request.labels on non-agent requests before
// FinalizePayloadDoc.
func ScrubAntigravityForbiddenLabelsDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	labels := doc.Get("request.labels")
	if !labels.IsObject() {
		return
	}
	var dropKeys []string
	labels.ForEach(func(key, _ ojson.Result) bool {
		if isForbiddenAntigravityAgentLabelKey(key.Str) {
			dropKeys = append(dropKeys, key.Str)
		}
		return true
	})
	for _, key := range dropKeys {
		log.Debugf("antigravity agent envelope: dropping forbidden internal telemetry label %q", key)
		_ = doc.Delete("request.labels." + ojson.Escape(key))
	}
}

// ValidateAntigravityRequestLabelsDoc checks the proto map<string,string> type
// without removing, coercing, or logging any label values.
func ValidateAntigravityRequestLabelsDoc(doc *ojson.Doc) error {
	if doc == nil {
		return nil
	}
	for _, path := range []string{"request.labels", "labels"} {
		labels := doc.Get(path)
		if !labels.Exists() || labels.Type == ojson.Null {
			continue
		}
		if !labels.IsObject() {
			return fmt.Errorf("antigravity %s must be an object of string values", path)
		}
		allStrings := true
		labels.ForEach(func(_, value ojson.Result) bool {
			allStrings = value.Type == ojson.String
			return allStrings
		})
		if !allStrings {
			return fmt.Errorf("antigravity %s values must be strings", path)
		}
	}
	return nil
}

func sanitizeAntigravityAgentLabelsDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	labels := doc.Get("request.labels")
	if !labels.IsObject() {
		return
	}
	var dropKeys []string
	type sanitizedValue struct {
		key, val string
	}
	var cleanVals []sanitizedValue
	labels.ForEach(func(key, value ojson.Result) bool {
		if strings.Contains(key.Str, ":") || isForbiddenAntigravityAgentLabelKey(key.Str) {
			dropKeys = append(dropKeys, key.Str)
			return true
		}
		if value.Type == ojson.String && strings.Contains(value.Str, ":") {
			replacement := "-"
			if key.Str == "subagent_type" {
				replacement = "_"
			}
			cleanVals = append(cleanVals, sanitizedValue{
				key: key.Str,
				val: strings.ReplaceAll(value.Str, ":", replacement),
			})
		}
		return true
	})
	for _, key := range dropKeys {
		if isForbiddenAntigravityAgentLabelKey(key) {
			log.Debugf("antigravity agent envelope: dropping forbidden internal telemetry label %q", key)
		} else {
			log.Debugf("antigravity agent envelope: dropping label with invalid colon key %q", key)
		}
		_ = doc.Delete("request.labels." + ojson.Escape(key))
	}
	for _, item := range cleanVals {
		log.Debugf("antigravity agent envelope: sanitizing label %q value containing colon", item.key)
		_ = doc.Set("request.labels."+ojson.Escape(item.key), item.val)
	}
}

// antigravityAgentGrantScope derives a hashed, refresh-stable credential scope
// for Home-mode auths (RegistrationEpoch == 0) that lack antigravity_model_enum_scope.
func antigravityAgentGrantScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	refreshToken := antigravityAuthMetaString(auth, "refresh_token")
	if refreshToken == "" {
		refreshToken = antigravityAuthMetaString(auth, "refreshToken")
	}
	projectID := antigravityAuthMetaString(auth, "project_id")
	email := antigravityAuthMetaString(auth, "email")
	if email == "" {
		email = antigravityAuthAttrString(auth, "email")
	}
	email = strings.ToLower(email)
	accountID := antigravityAuthMetaString(auth, "account_id")
	if accountID == "" {
		accountID = antigravityAuthAttrString(auth, "account_id")
	}
	accountID = strings.ToLower(accountID)
	// Require an account-level identifier before omitting ephemeral tokens;
	// project_id alone can be shared across distinct Google accounts.
	if refreshToken != "" || email != "" || accountID != "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("stable:%q/%q/%q/%q", refreshToken, projectID, email, accountID)))
		return "stable:" + hex.EncodeToString(sum[:])
	}
	accessToken := antigravityAuthMetaString(auth, "access_token")
	if accessToken == "" {
		accessToken = antigravityAuthMetaString(auth, "accessToken")
	}
	apiKey := antigravityAuthAttrString(auth, cliproxyauth.AttributeAPIKey)
	if apiKey == "" {
		apiKey = antigravityAuthMetaString(auth, "api_key")
	}
	if accessToken != "" || apiKey != "" || projectID != "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("ephemeral:%q/%q/%q", projectID, accessToken, apiKey)))
		return "ephemeral:" + hex.EncodeToString(sum[:])
	}
	return ""
}

func antigravityAuthMetaString(auth *cliproxyauth.Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	value, _ := auth.Metadata[key].(string)
	return strings.TrimSpace(value)
}

func antigravityAuthAttrString(auth *cliproxyauth.Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func antigravityContentsHasPriorModelTurn(contents ojson.Result) bool {
	found := false
	contents.ForEach(func(_, content ojson.Result) bool {
		role := strings.ToLower(strings.TrimSpace(content.Get("role").String()))
		if role == "model" || role == "assistant" {
			found = true
			return false
		}
		return true
	})
	return found
}

func antigravityAgentProgress(contents ojson.Result) (turns, results int) {
	contents.ForEach(func(_, content ojson.Result) bool {
		role := strings.ToLower(strings.TrimSpace(content.Get("role").String()))
		isModel := role == "model" || role == "assistant"
		generated := false
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			// Native tool results can carry the model role; they are steps, not additional model calls.
			if part.Get("functionResponse").IsObject() || part.Get("function_response").IsObject() {
				results++
			} else if isModel {
				generated = true
			}
			return true
		})
		if generated {
			turns++
		}
		return true
	})
	return turns, results
}

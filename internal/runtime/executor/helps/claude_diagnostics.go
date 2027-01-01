package helps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/google/uuid"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	openaichatclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/chat-completions"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	claudeDiagnosticsTTL              = time.Hour
	claudeDiagnosticsCleanupPeriod    = 15 * time.Minute
	claudeDiagnosticsMaxEntries       = 4096
	claudeDiagnosticsEvictBatchSize   = 256
	claudeDiagnosticsMaxRecentMsgs    = 8
	claudeDiagnosticsMaxHistoryNodes  = 32
	claudeDiagnosticsMaxNodeResponses = 8
	claudeSessionDatePinKVPrefix      = "cpa:claude:session-date-pin:"
)

type claudeSessionDatePinKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
	KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error)
}

var currentClaudeSessionDatePinKVClient = func() (claudeSessionDatePinKVClient, bool, error) {
	return homekv.CurrentKVClient()
}

var (
	claudeRequestIDPattern = regexp.MustCompile(`^req_[A-Za-z0-9_-]{1,36}$`)
	claudePromptIDPattern  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

type claudeContextKey string

const (
	claudeSessionIDContextKey        claudeContextKey = "cpa_claude_session_id"
	claudeDatePinSessionIDContextKey claudeContextKey = "cpa_claude_date_pin_session_id"
	claudeContinuityContextKey       claudeContextKey = "cpa_claude_continuity_ctx"
	claudeContinuityFormatContextKey claudeContextKey = "cpa_claude_continuity_format"
	claudeIncomingHeadersContextKey  claudeContextKey = "cpa_claude_incoming_headers"
)

// WithIncomingHeaders attaches incoming HTTP headers to ctx.
func WithIncomingHeaders(ctx context.Context, headers http.Header) context.Context {
	if headers == nil {
		return ctx
	}
	return context.WithValue(ctx, claudeIncomingHeadersContextKey, headers)
}

// IncomingHeadersFromContext retrieves incoming HTTP headers from ctx, if present.
func IncomingHeadersFromContext(ctx context.Context) http.Header {
	if ctx == nil {
		return nil
	}
	if h, ok := ctx.Value(claudeIncomingHeadersContextKey).(http.Header); ok {
		return h
	}
	return nil
}

// ClaudeContinuityContext holds request-scoped continuity state across cloaking and execution.
type ClaudeContinuityContext struct {
	Key                 string
	Sequence            uint64
	PreviousMessageID   string
	PreviousRequestID   string
	ParentGroupID       uint64
	PromptID            string
	PromptIndex         int
	TurnIndex           int
	RequestHash         string
	MatchHistoryLineage bool
	IsReplay            bool
	ReplayBaseSequence  uint64
	// SynthesizedWebSearchIDs maps 0-based assistant message ordinal to Claude
	// server_tool_use IDs whose empty web_search_tool_result blocks were
	// synthesized during Responses request translation for a paused in_progress
	// search call followed by a user turn.
	SynthesizedWebSearchIDs map[int]map[string]struct{}
	// PreStripAssistantContents maps 0-based assistant message ordinal to the
	// pre-strip content array JSON when web_search citations were stripped due
	// to an empty search result in the same turn.
	PreStripAssistantContents map[int][]byte
	// ChatDroppedAssistantExtras maps 0-based emitted assistant message ordinal
	// to extras dropped during OpenAI Chat -> Claude request translation.
	ChatDroppedAssistantExtras map[int][]openaichatclaude.DroppedAssistantExtra
	// ChatDroppedOrphanExtras maps 0-based non-system message boundary slot to
	// extras from dropped OpenAI Chat assistant messages that emitted zero
	// Claude blocks.
	ChatDroppedOrphanExtras map[int][]openaichatclaude.DroppedAssistantExtra
	// DeferredWebSearchMoves records paused web_search_call items relocated by
	// Responses -> Claude request translation across an intervening tool_result
	// turn or reordered within the same assistant message.
	DeferredWebSearchMoves []responsesclaude.DeferredWebSearchMove
	// WebSearchQueryConflictOrdinals marks 0-based assistant ordinals whose
	// folded web_search_call chain contained conflicting non-empty queries.
	WebSearchQueryConflictOrdinals map[int]struct{}
	// CacheBackfilledWebSearchIDs maps 0-based assistant ordinal to tool_use_ids
	// of completed web_search_call items whose empty result was backfilled from
	// the web search result cache (distinct from paused synthesized items).
	CacheBackfilledWebSearchIDs map[int]map[string]struct{}
	// PinnedDate is the calendar date this session was first seen on. The
	// cloaked currentDate reminder reuses it so the reminder text stays
	// byte-stable within a session even when the local date flips mid-session.
	PinnedDate  string
	Initialized bool
}

// WithClaudeSessionID attaches a known Claude session ID to ctx.
func WithClaudeSessionID(ctx context.Context, sessionID string) context.Context {
	if sessionID == "" {
		return ctx
	}
	return context.WithValue(ctx, claudeSessionIDContextKey, sessionID)
}

// ClaudeSessionIDFromContext retrieves the Claude session ID from ctx, if present.
func ClaudeSessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if val, ok := ctx.Value(claudeSessionIDContextKey).(string); ok {
		return val
	}
	return ""
}

// WithClaudeDatePinSessionID attaches a credential-independent conversation session ID
// used to keep session date pins stable across credential switches.
func WithClaudeDatePinSessionID(ctx context.Context, sessionID string) context.Context {
	if sessionID == "" {
		return ctx
	}
	return context.WithValue(ctx, claudeDatePinSessionIDContextKey, sessionID)
}

// ClaudeDatePinSessionIDFromContext retrieves the date-pin session ID from ctx, if present.
func ClaudeDatePinSessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if val, ok := ctx.Value(claudeDatePinSessionIDContextKey).(string); ok {
		return val
	}
	return ""
}

// WithClaudeContinuityContext attaches a mutable ClaudeContinuityContext to ctx
// and hooks synthesized Responses web_search tracking into request translation.
func WithClaudeContinuityContext(ctx context.Context, cc *ClaudeContinuityContext) context.Context {
	if cc == nil {
		return ctx
	}
	ctx = context.WithValue(ctx, claudeContinuityContextKey, cc)
	ctx = responsesclaude.WithSynthesizedWebSearchRecorder(ctx, func(assistantOrdinal int, toolUseID string) {
		if cc.SynthesizedWebSearchIDs == nil {
			cc.SynthesizedWebSearchIDs = make(map[int]map[string]struct{})
		}
		if cc.SynthesizedWebSearchIDs[assistantOrdinal] == nil {
			cc.SynthesizedWebSearchIDs[assistantOrdinal] = make(map[string]struct{})
		}
		cc.SynthesizedWebSearchIDs[assistantOrdinal][toolUseID] = struct{}{}
	})
	ctx = responsesclaude.WithPreStripAssistantContentRecorder(ctx, func(assistantOrdinal int, preStripContentJSON []byte) {
		if cc.PreStripAssistantContents == nil {
			cc.PreStripAssistantContents = make(map[int][]byte)
		}
		cc.PreStripAssistantContents[assistantOrdinal] = append([]byte(nil), preStripContentJSON...)
	})
	ctx = responsesclaude.WithDeferredWebSearchMoveRecorder(ctx, func(mv responsesclaude.DeferredWebSearchMove) {
		cc.DeferredWebSearchMoves = append(cc.DeferredWebSearchMoves, mv)
	})
	ctx = responsesclaude.WithWebSearchQueryConflictRecorder(ctx, func(assistantOrdinal int) {
		if cc.WebSearchQueryConflictOrdinals == nil {
			cc.WebSearchQueryConflictOrdinals = make(map[int]struct{})
		}
		cc.WebSearchQueryConflictOrdinals[assistantOrdinal] = struct{}{}
	})
	ctx = responsesclaude.WithCacheBackfilledWebSearchRecorder(ctx, func(assistantOrdinal int, toolUseID string) {
		if cc.CacheBackfilledWebSearchIDs == nil {
			cc.CacheBackfilledWebSearchIDs = make(map[int]map[string]struct{})
		}
		if cc.CacheBackfilledWebSearchIDs[assistantOrdinal] == nil {
			cc.CacheBackfilledWebSearchIDs[assistantOrdinal] = make(map[string]struct{})
		}
		cc.CacheBackfilledWebSearchIDs[assistantOrdinal][toolUseID] = struct{}{}
	})
	return openaichatclaude.WithDroppedAssistantExtraRecorder(ctx, func(extra openaichatclaude.DroppedAssistantExtra) {
		if extra.AttachedToAssistant {
			if cc.ChatDroppedAssistantExtras == nil {
				cc.ChatDroppedAssistantExtras = make(map[int][]openaichatclaude.DroppedAssistantExtra)
			}
			cc.ChatDroppedAssistantExtras[extra.AssistantOrdinal] = append(cc.ChatDroppedAssistantExtras[extra.AssistantOrdinal], extra)
			return
		}
		if cc.ChatDroppedOrphanExtras == nil {
			cc.ChatDroppedOrphanExtras = make(map[int][]openaichatclaude.DroppedAssistantExtra)
		}
		cc.ChatDroppedOrphanExtras[extra.NonSystemSlot] = append(cc.ChatDroppedOrphanExtras[extra.NonSystemSlot], extra)
	})
}

// WithoutClaudeContinuityTranslationRecorders returns a derived context with
// translation-time continuity recorders disabled (used when translating a
// baseline original payload separately from the working request payload).
func WithoutClaudeContinuityTranslationRecorders(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	ctx = responsesclaude.WithSynthesizedWebSearchRecorder(ctx, nil)
	ctx = responsesclaude.WithPreStripAssistantContentRecorder(ctx, nil)
	ctx = responsesclaude.WithDeferredWebSearchMoveRecorder(ctx, nil)
	ctx = responsesclaude.WithWebSearchQueryConflictRecorder(ctx, nil)
	ctx = responsesclaude.WithCacheBackfilledWebSearchRecorder(ctx, nil)
	return openaichatclaude.WithDroppedAssistantExtraRecorder(ctx, nil)
}

// ClaudeContinuityContextFromContext retrieves the ClaudeContinuityContext from ctx, if present.
func ClaudeContinuityContextFromContext(ctx context.Context) *ClaudeContinuityContext {
	if ctx == nil {
		return nil
	}
	if cc, ok := ctx.Value(claudeContinuityContextKey).(*ClaudeContinuityContext); ok {
		return cc
	}
	return nil
}

// WithClaudeContinuityFormat attaches the client API format used for
// continuity content hashing to ctx.
func WithClaudeContinuityFormat(ctx context.Context, format sdktranslator.Format) context.Context {
	if format == "" {
		return ctx
	}
	return context.WithValue(ctx, claudeContinuityFormatContextKey, format)
}

// ClaudeContinuityFormatFromContext retrieves the client API format from ctx, if present.
func ClaudeContinuityFormatFromContext(ctx context.Context) sdktranslator.Format {
	if ctx == nil {
		return ""
	}
	if format, ok := ctx.Value(claudeContinuityFormatContextKey).(sdktranslator.Format); ok {
		return format
	}
	return ""
}

type claudeMessageRecord struct {
	lookupKey       string
	messageID       string
	requestID       string
	commitMessageID bool
}

type claudeHistoryResponse struct {
	groupID                     uint64
	sequence                    uint64
	messageID                   string
	requestID                   string
	commitMessageID             bool
	responseContentHash         string
	responseOpenAIHash          string
	responseResponsesHash       string
	responseDetailHash          string
	responseResponsesDetailHash string
	responseDropsDetail         bool
	responseUsedOpenAI          bool
	sentPrevMessageID           string
	sentPrevRequestID           string
	sentPrevGroupID             uint64
	promptID                    string
	promptIndex                 int
	turnIndex                   int
}

func (r claudeHistoryResponse) matchesPredecessorIDs(prevMsgID, prevReqID string) bool {
	if prevMsgID == "" && prevReqID == "" {
		return true
	}
	effectiveMsgID := ""
	if r.commitMessageID {
		effectiveMsgID = r.messageID
	}
	if prevMsgID != "" && prevMsgID != effectiveMsgID {
		return false
	}
	if prevReqID != "" && prevReqID != r.requestID {
		return false
	}
	return true
}

func findClaudeHistoryGroupIDForPredecessor(nodes []claudeHistoryNode, prevMsgID, prevReqID string) uint64 {
	if prevMsgID == "" && prevReqID == "" {
		return 0
	}
	for i := len(nodes) - 1; i >= 0; i-- {
		for j := len(nodes[i].responses) - 1; j >= 0; j-- {
			resp := nodes[i].responses[j]
			if resp.groupID != 0 && resp.matchesPredecessorIDs(prevMsgID, prevReqID) {
				return resp.groupID
			}
		}
	}
	return 0
}

type claudeHistoryNode struct {
	requestHash        string
	promptID           string
	promptIndex        int
	turnIndex          int
	sentPrevMessageID  string
	sentPrevRequestID  string
	sentPrevGroupID    uint64
	committedSequence  uint64
	lastAccess         uint64
	responses          []claudeHistoryResponse
	responsesTruncated bool
}

type claudeDiagnosticsEntry struct {
	credentialIdentity    string
	previousMessageID     string
	previousRequestID     string
	promptID              string
	promptIndex           int
	turnIndex             int
	hasPrompt             bool
	lastRequestHash       string
	lastTurnPrevMessageID string
	lastTurnPrevRequestID string
	recentMsgs            []claudeMessageRecord
	historyNodes          []claudeHistoryNode
	pinnedDate            string
	minimumSequence       uint64
	committedSequence     uint64
	lastAccess            uint64
	expiresAt             time.Time
}

// claudeSessionDatePin retains a session date independently of continuity
// state when the operator configures a retention window.
type claudeSessionDatePin struct {
	date      string
	expiresAt time.Time
}

var claudeDiagnosticsState = struct {
	sync.Mutex
	entries      map[string]claudeDiagnosticsEntry
	messageKeys  map[string]string
	datePins     map[string]claudeSessionDatePin
	lastCleanup  time.Time
	nextSequence uint64
	nextAccess   uint64
	nextGroupID  uint64
}{
	entries:     make(map[string]claudeDiagnosticsEntry),
	messageKeys: make(map[string]string),
	datePins:    make(map[string]claudeSessionDatePin),
}

func claudeMessageLookupKey(credentialIdentity, messageID string) string {
	if credentialIdentity == "" || messageID == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(credentialIdentity + "\x00" + messageID))
	return hex.EncodeToString(digest[:])
}

func deleteClaudeDiagnosticsEntryLocked(key string, entry claudeDiagnosticsEntry) {
	for _, rec := range entry.recentMsgs {
		if rec.lookupKey != "" && claudeDiagnosticsState.messageKeys[rec.lookupKey] == key {
			delete(claudeDiagnosticsState.messageKeys, rec.lookupKey)
		}
	}
	delete(claudeDiagnosticsState.entries, key)
}

func findClaudeMessageRecord(records []claudeMessageRecord, messageID string) (claudeMessageRecord, bool) {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].messageID == messageID {
			return records[i], true
		}
	}
	return claudeMessageRecord{}, false
}

func findClaudeHistoryNodeIndex(nodes []claudeHistoryNode, requestHash string) int {
	if requestHash == "" {
		return -1
	}
	for i := range nodes {
		if nodes[i].requestHash == requestHash {
			return i
		}
	}
	return -1
}

func evictClaudeHistoryNodesLocked(nodes []claudeHistoryNode) []claudeHistoryNode {
	for len(nodes) >= claudeDiagnosticsMaxHistoryNodes {
		oldestIdx := 0
		for i := 1; i < len(nodes); i++ {
			if nodes[i].lastAccess < nodes[oldestIdx].lastAccess {
				oldestIdx = i
			}
		}
		nodes = append(nodes[:oldestIdx], nodes[oldestIdx+1:]...)
	}
	return nodes
}

// ClaudeSessionDatePinKey returns the credential-independent store key
// for a session date pin, or "" for an empty session ID.
func ClaudeSessionDatePinKey(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(digest[:])
}

func claudeSessionDatePinKVKey(pinKey string) string {
	if pinKey == "" {
		return ""
	}
	return claudeSessionDatePinKVPrefix + pinKey
}

func normalizeClaudePinnedDate(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != len("2006-01-02") {
		return ""
	}
	if _, errParse := time.Parse("2006-01-02", trimmed); errParse != nil {
		return ""
	}
	return trimmed
}

func lookupClaudeSessionDatePinLocked(pinKey string, now time.Time) string {
	if pinKey == "" {
		return ""
	}
	pin, okPin := claudeDiagnosticsState.datePins[pinKey]
	if !okPin {
		return ""
	}
	if !pin.expiresAt.IsZero() && now.After(pin.expiresAt) {
		return ""
	}
	return normalizeClaudePinnedDate(pin.date)
}

func storePermanentClaudeSessionDatePinLocked(pinKey, date string, now time.Time) {
	if pinKey == "" || date == "" {
		return
	}
	cleanupClaudeDiagnosticsLocked(now)
	if _, okPin := claudeDiagnosticsState.datePins[pinKey]; !okPin {
		evictClaudeSessionDatePinsLocked()
	}
	claudeDiagnosticsState.datePins[pinKey] = claudeSessionDatePin{
		date:      date,
		expiresAt: time.Time{},
	}
}

func storePermanentClaudeSessionDatePin(pinKey, date string) {
	if pinKey == "" || date == "" {
		return
	}
	now := time.Now()
	claudeDiagnosticsState.Lock()
	storePermanentClaudeSessionDatePinLocked(pinKey, date, now)
	claudeDiagnosticsState.Unlock()
}

// IsClaudeSessionDatePinKVActive reports whether a persistent KV store (local
// bbolt or Home KV) is configured as the backing store for Claude session date pins.
func IsClaudeSessionDatePinKVActive() bool {
	_, kvMode, _ := currentClaudeSessionDatePinKVClient()
	return kvMode
}

// LookupClaudeSessionDatePin returns the retained pinned date for a session
// without creating or refreshing it. When a KV store is active, pins are stored
// permanently and retention is ignored; otherwise non-positive retention returns "".
func LookupClaudeSessionDatePin(sessionID string, retention time.Duration) string {
	pinKey := ClaudeSessionDatePinKey(sessionID)
	if pinKey == "" {
		return ""
	}
	client, kvMode, errClient := currentClaudeSessionDatePinKVClient()
	if kvMode {
		if errClient == nil && client != nil {
			raw, found, errGet := client.KVGet(context.Background(), claudeSessionDatePinKVKey(pinKey))
			if errGet == nil {
				if !found {
					return ""
				}
				pinned := normalizeClaudePinnedDate(string(raw))
				if pinned != "" {
					storePermanentClaudeSessionDatePin(pinKey, pinned)
				}
				return pinned
			}
		}
		now := time.Now()
		claudeDiagnosticsState.Lock()
		defer claudeDiagnosticsState.Unlock()
		return lookupClaudeSessionDatePinLocked(pinKey, now)
	}
	if retention <= 0 {
		return ""
	}
	now := time.Now()
	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	return lookupClaudeSessionDatePinLocked(pinKey, now)
}

// IsValidClaudePromptID verifies whether an explicit prompt ID adheres to strict RFC 4122 UUIDv4 semantics.
func IsValidClaudePromptID(id string) bool {
	id = strings.TrimSpace(id)
	if !claudePromptIDPattern.MatchString(id) {
		return false
	}
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.Version() == 4 && parsed.Variant() == uuid.RFC4122
}

// ClaudeDeterministicPromptID generates a deterministic RFC 4122 UUIDv4 from a seed string.
func ClaudeDeterministicPromptID(seed string) string {
	digest := sha256.Sum256([]byte(seed))
	digest[6] = (digest[6] & 0x0f) | 0x40 // Version 4
	digest[8] = (digest[8] & 0x3f) | 0x80 // Variant RFC 4122
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		digest[0:4],
		digest[4:6],
		digest[6:8],
		digest[8:10],
		digest[10:16],
	)
}

// BeginClaudeContinuity starts one request generation for a stable credential
// identity and Claude conversation. It tracks the previous upstream message ID,
// previous upstream request ID (cc_prev_req), and active prompt ID (cc_prompt_id).
// If explicitPromptID is provided and valid, it is adopted. Otherwise if isNewPromptTurn
// is true (or if no prompt ID exists), a fresh UUIDv4 is generated.
func BeginClaudeContinuity(credentialIdentity, sessionID string, isNewPromptTurn bool, explicitPromptID string) (key string, sequence uint64, previousMessageID, previousRequestID, promptID string) {
	key, sequence, previousMessageID, previousRequestID, promptID, _, _, _ = BeginClaudeContinuityWithCounters(credentialIdentity, sessionID, isNewPromptTurn, explicitPromptID)
	return key, sequence, previousMessageID, previousRequestID, promptID
}

// ClaudeContinuityBeginOptions configures BeginClaudeContinuityForRequest.
type ClaudeContinuityBeginOptions struct {
	CredentialIdentity string
	SessionID          string
	IsNewPromptTurn    bool
	ExplicitPromptID   string
	// RequestHash enables exact replay detection when non-empty.
	RequestHash string
	// ParentRequestHash identifies the immediately preceding headerless request
	// prefix (messages before the last assistant message) when MatchHistoryLineage
	// is enabled.
	ParentRequestHash string
	// ParentAssistantHash is the canonical semantic hash of the last assistant
	// message following ParentRequestHash, used to disambiguate when multiple
	// upstream responses completed for ParentRequestHash.
	ParentAssistantHash string
	// ParentAssistantDetailHash is the non-canonical metadata detail hash (such
	// as citations and extra tool_use fields) of the last assistant message.
	ParentAssistantDetailHash string
	// ParentContinuationCandidates lists optional split boundaries inside the
	// last assistant message for pause_turn continuations where multiple server
	// turns were merged into one assistant message by the client.
	ParentContinuationCandidates []ClaudeContinuityParentCandidate
	// ParentFallbackCandidates lists optional fallback parent matchers checked
	// only when neither ParentContinuationCandidates nor the primary parent hash
	// matched (e.g. a cache-backfilled web_search_tool_result whose actual
	// upstream turn ended with server_tool_use only).
	ParentFallbackCandidates []ClaudeContinuityParentCandidate
	// MatchAssistantDetail requires responseDetailHash to equal
	// ParentAssistantDetailHash during MatchHistoryLineage parent matching when
	// the stored response preserved detail metadata.
	MatchAssistantDetail bool
	// MatchFormat identifies the incoming client API format so parent assistant
	// matching compares against the exact matching projection stored for each
	// format-independent Claude response (OpenAI Chat, OpenAI Responses, or
	// native Claude).
	MatchFormat sdktranslator.Format
	// MatchHistoryLineage restricts continuity chaining to verified message
	// history lineage instead of inheriting the entry's latest committed turn.
	MatchHistoryLineage bool
	// ThreadPrevMessageID links headerless thread continuations back to the
	// continuity entry that committed that upstream message ID.
	ThreadPrevMessageID string
}

// ClaudeContinuityParentCandidate identifies an alternative parent prefix and
// assistant suffix boundary for a merged pause_turn continuation turn.
type ClaudeContinuityParentCandidate struct {
	ParentRequestHash         string
	ParentAssistantHash       string
	ParentAssistantDetailHash string
	// ComputeSuffix lazily computes (ParentAssistantHash, ParentAssistantDetailHash)
	// only when ParentRequestHash matches an existing node in historyNodes.
	ComputeSuffix func() (assistantHash, detailHash string)
	// ComputeFallbackSuffix optionally computes an alternative suffix projection
	// (such as omitting cache-backfilled web_search_tool_result blocks) checked
	// with the same match-and-ambiguity rules as primary fallback candidates.
	ComputeFallbackSuffix func() (assistantHash, detailHash string)
}

func matchClaudeHistoryParentResponseWithFallback(
	entry *claudeDiagnosticsEntry,
	parentReqHash, parentAssistHash, parentAssistDetailHash string,
	computeFallback func() (string, string),
	matchDetail bool,
	matchFormat sdktranslator.Format,
	access uint64,
) (foundNode bool, matchedResp claudeHistoryResponse, hasMatched bool, ambiguous bool) {
	foundNode, matchedResp, hasMatched, zeroMatch, ambiguous := matchClaudeHistoryParentResponse(
		entry,
		parentReqHash,
		parentAssistHash,
		parentAssistDetailHash,
		matchDetail,
		matchFormat,
		access,
	)
	if !foundNode || computeFallback == nil || (!hasMatched && !zeroMatch) {
		return foundNode, matchedResp, hasMatched, ambiguous
	}
	fbAssistHash, fbDetailHash := computeFallback()
	fbAssistHash = strings.TrimSpace(fbAssistHash)
	fbDetailHash = strings.TrimSpace(fbDetailHash)
	if fbAssistHash == "" || (fbAssistHash == parentAssistHash && fbDetailHash == parentAssistDetailHash) {
		return foundNode, matchedResp, hasMatched, ambiguous
	}
	fbFound, fbResp, fbMatched, fbZeroMatch, fbAmbiguous := matchClaudeHistoryParentResponse(
		entry,
		parentReqHash,
		fbAssistHash,
		fbDetailHash,
		matchDetail,
		matchFormat,
		access,
	)
	if fbMatched {
		if hasMatched {
			if fbResp.groupID != matchedResp.groupID || (fbResp.groupID == 0 && (fbResp.messageID != matchedResp.messageID || fbResp.requestID != matchedResp.requestID)) {
				return true, claudeHistoryResponse{}, false, true
			}
			return true, matchedResp, true, false
		}
		return true, fbResp, true, false
	}
	if fbFound && fbAmbiguous && !fbZeroMatch {
		return true, claudeHistoryResponse{}, false, true
	}
	return foundNode, matchedResp, hasMatched, ambiguous
}

func matchClaudeHistoryParentResponse(
	entry *claudeDiagnosticsEntry,
	parentReqHash, parentAssistHash, parentAssistDetailHash string,
	matchDetail bool,
	matchFormat sdktranslator.Format,
	access uint64,
) (foundNode bool, matchedResp claudeHistoryResponse, hasMatched bool, zeroMatch bool, ambiguous bool) {
	parentIdx := findClaudeHistoryNodeIndex(entry.historyNodes, parentReqHash)
	if parentIdx < 0 {
		return false, claudeHistoryResponse{}, false, false, false
	}
	parentNode := &entry.historyNodes[parentIdx]
	if len(parentNode.responses) == 0 {
		return false, claudeHistoryResponse{}, false, false, false
	}
	parentNode.lastAccess = access
	if parentNode.responsesTruncated {
		return true, claudeHistoryResponse{}, false, false, true
	}
	hasUnobserved := false
	matchCount := 0
	for _, resp := range parentNode.responses {
		if resp.responseContentHash == "" {
			hasUnobserved = true
			break
		}
		if parentAssistHash == "" {
			continue
		}
		expectedContentHash := resp.responseContentHash
		expectedDetailHash := resp.responseDetailHash
		switch matchFormat {
		case sdktranslator.FormatOpenAI:
			if resp.responseOpenAIHash != "" {
				expectedContentHash = resp.responseOpenAIHash
			}
		case sdktranslator.FormatOpenAIResponse:
			if resp.responseResponsesHash != "" {
				expectedContentHash = resp.responseResponsesHash
			}
			expectedDetailHash = resp.responseResponsesDetailHash
		}
		contentMatches := expectedContentHash == parentAssistHash ||
			(resp.responseUsedOpenAI && resp.responseOpenAIHash != "" && resp.responseOpenAIHash == parentAssistHash)
		if !contentMatches {
			continue
		}
		if expectedDetailHash != parentAssistDetailHash {
			// Any explicit detail metadata carried by the incoming echo (native
			// Claude citations or Responses annotations with encrypted_index) must
			// match the stored response detail hash. When the echo carries no detail
			// metadata, reject only if strict detail matching is enabled and the
			// stored response preserved detail metadata.
			if parentAssistDetailHash != "" {
				continue
			}
			if matchDetail && !resp.responseDropsDetail {
				continue
			}
		}
		matchedResp = resp
		matchCount++
	}
	if !hasUnobserved && matchCount == 1 {
		return true, matchedResp, true, false, false
	}
	return true, claudeHistoryResponse{}, false, !hasUnobserved && matchCount == 0, true
}

// ClaudeContinuityBeginResult contains continuity state selected for a request.
type ClaudeContinuityBeginResult struct {
	Key                string
	Sequence           uint64
	PreviousMessageID  string
	PreviousRequestID  string
	ParentGroupID      uint64
	PromptID           string
	PromptIndex        int
	TurnIndex          int
	HasPriorCommitted  bool
	IsReplay           bool
	ReplayBaseSequence uint64
	// AmbiguousParent is true when MatchHistoryLineage found committed responses
	// for ParentRequestHash but could not safely verify a unique match against
	// ParentAssistantHash (e.g. content mismatch, collision, unobserved response,
	// or truncated response history).
	AmbiguousParent bool
}

// BeginClaudeContinuityWithCounters starts one request generation, computes the
// first-party cc_prompt_index and cc_turn_index (both 1-based per user prompt
// turn, staying unchanged across tool_result continuations and incrementing
// together on each new user prompt), and reports whether this continuity
// generation already has a prior committed response (even when diagnostics
// filtering omitted previousMessageID and the upstream response lacked a
// Request-Id).
func BeginClaudeContinuityWithCounters(credentialIdentity, sessionID string, isNewPromptTurn bool, explicitPromptID string) (key string, sequence uint64, previousMessageID, previousRequestID, promptID string, promptIndex, turnIndex int, hasPriorCommitted bool) {
	res := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: credentialIdentity,
		SessionID:          sessionID,
		IsNewPromptTurn:    isNewPromptTurn,
		ExplicitPromptID:   explicitPromptID,
	})
	return res.Key, res.Sequence, res.PreviousMessageID, res.PreviousRequestID, res.PromptID, res.PromptIndex, res.TurnIndex, res.HasPriorCommitted
}

// BeginClaudeContinuityForRequest resolves continuity state for one request,
// supporting credential-scoped thread message-ID linking and exact replay
// detection so retried identical histories preserve prior tags and counters.
func BeginClaudeContinuityForRequest(opts ClaudeContinuityBeginOptions) ClaudeContinuityBeginResult {
	credentialIdentity := strings.TrimSpace(opts.CredentialIdentity)
	sessionID := strings.TrimSpace(opts.SessionID)
	threadPrevMsgID := strings.TrimSpace(opts.ThreadPrevMessageID)
	if credentialIdentity == "" || (sessionID == "" && threadPrevMsgID == "") {
		return ClaudeContinuityBeginResult{PromptIndex: 1, TurnIndex: 1}
	}
	now := time.Now()

	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	cleanupClaudeDiagnosticsLocked(now)

	key := ""
	if threadPrevMsgID != "" {
		lookupKey := claudeMessageLookupKey(credentialIdentity, threadPrevMsgID)
		if mappedKey, okMap := claudeDiagnosticsState.messageKeys[lookupKey]; okMap {
			if mappedEntry, okEntry := claudeDiagnosticsState.entries[mappedKey]; okEntry && (mappedEntry.expiresAt.IsZero() || !now.After(mappedEntry.expiresAt)) {
				key = mappedKey
			}
		}
	}
	if key == "" {
		if sessionID == "" {
			return ClaudeContinuityBeginResult{PromptIndex: 1, TurnIndex: 1}
		}
		digest := sha256.Sum256([]byte(credentialIdentity + "\x00" + sessionID))
		key = hex.EncodeToString(digest[:])
	}

	entry, found := claudeDiagnosticsState.entries[key]
	newGeneration := !found || (!entry.expiresAt.IsZero() && now.After(entry.expiresAt))
	if newGeneration {
		if found {
			deleteClaudeDiagnosticsEntryLocked(key, entry)
		} else {
			evictClaudeDiagnosticsLocked()
		}
	}

	claudeDiagnosticsState.nextSequence++
	sequence := claudeDiagnosticsState.nextSequence
	if newGeneration {
		entry = claudeDiagnosticsEntry{
			credentialIdentity: credentialIdentity,
			minimumSequence:    sequence,
		}
	} else if entry.credentialIdentity == "" {
		entry.credentialIdentity = credentialIdentity
	}

	explicitPromptID := strings.TrimSpace(opts.ExplicitPromptID)
	explicitValid := explicitPromptID != "" && IsValidClaudePromptID(explicitPromptID)
	requestHash := strings.TrimSpace(opts.RequestHash)
	if opts.MatchHistoryLineage {
		parentReqHash := strings.TrimSpace(opts.ParentRequestHash)
		parentAssistHash := strings.TrimSpace(opts.ParentAssistantHash)
		parentAssistDetailHash := strings.TrimSpace(opts.ParentAssistantDetailHash)
		var matchedResp claudeHistoryResponse
		hasMatchedParent := false
		ambiguousParent := false
		claudeDiagnosticsState.nextAccess++
		// Check deepest pause_turn continuation boundaries first so a completed
		// continuation turn (including an empty web_search_tool_result) links to
		// the continuation node rather than falling back to an earlier paused turn.
		for _, cand := range opts.ParentContinuationCandidates {
			candParentReqHash := strings.TrimSpace(cand.ParentRequestHash)
			if candParentReqHash == "" || findClaudeHistoryNodeIndex(entry.historyNodes, candParentReqHash) < 0 {
				continue
			}
			candAssistHash := strings.TrimSpace(cand.ParentAssistantHash)
			candDetailHash := strings.TrimSpace(cand.ParentAssistantDetailHash)
			if candAssistHash == "" && cand.ComputeSuffix != nil {
				candAssistHash, candDetailHash = cand.ComputeSuffix()
				candAssistHash = strings.TrimSpace(candAssistHash)
				candDetailHash = strings.TrimSpace(candDetailHash)
			}
			candFound, candResp, candMatched, candAmbiguous := matchClaudeHistoryParentResponseWithFallback(
				&entry,
				candParentReqHash,
				candAssistHash,
				candDetailHash,
				cand.ComputeFallbackSuffix,
				opts.MatchAssistantDetail,
				opts.MatchFormat,
				claudeDiagnosticsState.nextAccess,
			)
			if candMatched {
				matchedResp = candResp
				hasMatchedParent = true
				ambiguousParent = false
				break
			}
			if candFound && candAmbiguous {
				ambiguousParent = true
				break
			}
		}
		primaryEvaluated := false
		primaryZeroMatch := false
		if !hasMatchedParent && !ambiguousParent {
			primaryEvaluated = true
			_, matchedResp, hasMatchedParent, primaryZeroMatch, ambiguousParent = matchClaudeHistoryParentResponse(
				&entry,
				parentReqHash,
				parentAssistHash,
				parentAssistDetailHash,
				opts.MatchAssistantDetail,
				opts.MatchFormat,
				claudeDiagnosticsState.nextAccess,
			)
		}
		if primaryEvaluated && len(opts.ParentFallbackCandidates) > 0 && (hasMatchedParent || primaryZeroMatch) {
			for _, cand := range opts.ParentFallbackCandidates {
				candParentReqHash := strings.TrimSpace(cand.ParentRequestHash)
				if candParentReqHash == "" || findClaudeHistoryNodeIndex(entry.historyNodes, candParentReqHash) < 0 {
					continue
				}
				candAssistHash := strings.TrimSpace(cand.ParentAssistantHash)
				candDetailHash := strings.TrimSpace(cand.ParentAssistantDetailHash)
				if candAssistHash == "" && cand.ComputeSuffix != nil {
					candAssistHash, candDetailHash = cand.ComputeSuffix()
					candAssistHash = strings.TrimSpace(candAssistHash)
					candDetailHash = strings.TrimSpace(candDetailHash)
				}
				candFound, candResp, candMatched, candZeroMatch, candAmbiguous := matchClaudeHistoryParentResponse(
					&entry,
					candParentReqHash,
					candAssistHash,
					candDetailHash,
					opts.MatchAssistantDetail,
					opts.MatchFormat,
					claudeDiagnosticsState.nextAccess,
				)
				if candMatched {
					if hasMatchedParent {
						if candResp.groupID != matchedResp.groupID || (candResp.groupID == 0 && (candResp.messageID != matchedResp.messageID || candResp.requestID != matchedResp.requestID)) {
							matchedResp = claudeHistoryResponse{}
							hasMatchedParent = false
							ambiguousParent = true
							break
						}
						continue
					}
					matchedResp = candResp
					hasMatchedParent = true
					ambiguousParent = false
					continue
				}
				if candFound && candAmbiguous && !candZeroMatch {
					matchedResp = claudeHistoryResponse{}
					hasMatchedParent = false
					ambiguousParent = true
					break
				}
			}
		}

		if nodeIdx := findClaudeHistoryNodeIndex(entry.historyNodes, requestHash); nodeIdx >= 0 {
			node := &entry.historyNodes[nodeIdx]
			if !explicitValid || strings.EqualFold(explicitPromptID, node.promptID) {
				promptID := node.promptID
				if promptID == "" && explicitValid {
					promptID = strings.ToLower(explicitPromptID)
				}
				promptIndex := node.promptIndex
				turnIndex := node.turnIndex
				if promptIndex < 1 {
					promptIndex = 1
				}
				if turnIndex < 1 {
					turnIndex = 1
				}
				prevMsgID := node.sentPrevMessageID
				prevReqID := node.sentPrevRequestID
				parentGroupID := node.sentPrevGroupID
				parentMismatch := false
				if parentReqHash != "" {
					if ambiguousParent || !hasMatchedParent {
						parentMismatch = true
					} else if node.sentPrevGroupID != 0 && matchedResp.groupID != 0 {
						if node.sentPrevGroupID != matchedResp.groupID {
							parentMismatch = true
						}
					} else if !matchedResp.matchesPredecessorIDs(prevMsgID, prevReqID) {
						parentMismatch = true
					} else if parentGroupID == 0 {
						parentGroupID = matchedResp.groupID
					}
				}
				if parentMismatch {
					prevMsgID = ""
					prevReqID = ""
					parentGroupID = 0
				}
				node.lastAccess = claudeDiagnosticsState.nextAccess
				entry.lastAccess = claudeDiagnosticsState.nextAccess
				entry.expiresAt = now.Add(claudeDiagnosticsTTL)
				claudeDiagnosticsState.entries[key] = entry
				return ClaudeContinuityBeginResult{
					Key:                key,
					Sequence:           sequence,
					PreviousMessageID:  prevMsgID,
					PreviousRequestID:  prevReqID,
					ParentGroupID:      parentGroupID,
					PromptID:           promptID,
					PromptIndex:        promptIndex,
					TurnIndex:          turnIndex,
					HasPriorCommitted:  true,
					IsReplay:           true,
					ReplayBaseSequence: node.committedSequence,
					AmbiguousParent:    ambiguousParent,
				}
			}
		}

		activePromptID := ""
		promptIndex := 1
		turnIndex := 1
		prevMsgID := ""
		prevReqID := ""
		if hasMatchedParent {
			if matchedResp.commitMessageID {
				prevMsgID = matchedResp.messageID
			}
			prevReqID = matchedResp.requestID
			activePromptID = matchedResp.promptID
			startedNewPrompt := false
			if explicitValid {
				normalizedExplicit := strings.ToLower(explicitPromptID)
				startedNewPrompt = matchedResp.promptID != "" && !strings.EqualFold(normalizedExplicit, matchedResp.promptID)
				activePromptID = normalizedExplicit
			} else if opts.IsNewPromptTurn || activePromptID == "" {
				startedNewPrompt = true
				activePromptID = uuid.NewString()
			}
			if startedNewPrompt {
				promptIndex = matchedResp.promptIndex + 1
				turnIndex = matchedResp.turnIndex + 1
				if promptIndex < 2 {
					promptIndex = 2
				}
				if turnIndex < 2 {
					turnIndex = 2
				}
			} else {
				promptIndex = matchedResp.promptIndex
				turnIndex = matchedResp.turnIndex
				if promptIndex < 1 {
					promptIndex = 1
				}
				if turnIndex < 1 {
					turnIndex = 1
				}
			}
		} else if explicitValid {
			activePromptID = strings.ToLower(explicitPromptID)
		} else {
			activePromptID = uuid.NewString()
		}

		entry.lastAccess = claudeDiagnosticsState.nextAccess
		entry.expiresAt = now.Add(claudeDiagnosticsTTL)
		claudeDiagnosticsState.entries[key] = entry
		var parentGroupID uint64
		if hasMatchedParent {
			parentGroupID = matchedResp.groupID
		}
		return ClaudeContinuityBeginResult{
			Key:               key,
			Sequence:          sequence,
			PreviousMessageID: prevMsgID,
			PreviousRequestID: prevReqID,
			ParentGroupID:     parentGroupID,
			PromptID:          activePromptID,
			PromptIndex:       promptIndex,
			TurnIndex:         turnIndex,
			HasPriorCommitted: hasMatchedParent,
			IsReplay:          false,
			AmbiguousParent:   ambiguousParent,
		}
	}

	hasPriorCommitted := entry.committedSequence > 0 || entry.hasPrompt || entry.previousMessageID != "" || entry.previousRequestID != ""

	if requestHash != "" && hasPriorCommitted && entry.hasPrompt && entry.lastRequestHash != "" && entry.lastRequestHash == requestHash &&
		(!explicitValid || strings.EqualFold(explicitPromptID, entry.promptID)) {
		promptID := entry.promptID
		if promptID == "" && explicitValid {
			promptID = strings.ToLower(explicitPromptID)
		}
		promptIndex := entry.promptIndex
		turnIndex := entry.turnIndex
		if promptIndex < 1 {
			promptIndex = 1
		}
		if turnIndex < 1 {
			turnIndex = 1
		}
		claudeDiagnosticsState.nextAccess++
		entry.lastAccess = claudeDiagnosticsState.nextAccess
		entry.expiresAt = now.Add(claudeDiagnosticsTTL)
		claudeDiagnosticsState.entries[key] = entry
		return ClaudeContinuityBeginResult{
			Key:                key,
			Sequence:           sequence,
			PreviousMessageID:  entry.lastTurnPrevMessageID,
			PreviousRequestID:  entry.lastTurnPrevRequestID,
			PromptID:           promptID,
			PromptIndex:        promptIndex,
			TurnIndex:          turnIndex,
			HasPriorCommitted:  true,
			IsReplay:           true,
			ReplayBaseSequence: entry.committedSequence,
		}
	}

	activePromptID := entry.promptID
	startedNewPrompt := false
	if explicitValid {
		normalizedExplicit := strings.ToLower(explicitPromptID)
		startedNewPrompt = entry.hasPrompt && !strings.EqualFold(normalizedExplicit, entry.promptID)
		activePromptID = normalizedExplicit
	} else if opts.IsNewPromptTurn || activePromptID == "" {
		startedNewPrompt = entry.hasPrompt
		activePromptID = uuid.NewString()
	}

	promptIndex := 1
	turnIndex := 1
	if !entry.hasPrompt {
		promptIndex = 1
		turnIndex = 1
	} else if startedNewPrompt {
		promptIndex = entry.promptIndex + 1
		turnIndex = entry.turnIndex + 1
		if promptIndex < 2 {
			promptIndex = 2
		}
		if turnIndex < 2 {
			turnIndex = 2
		}
	} else {
		promptIndex = entry.promptIndex
		turnIndex = entry.turnIndex
		if promptIndex < 1 {
			promptIndex = 1
		}
		if turnIndex < 1 {
			turnIndex = 1
		}
	}

	prevMsgID := entry.previousMessageID
	prevReqID := entry.previousRequestID
	if threadPrevMsgID != "" {
		if rec, okRec := findClaudeMessageRecord(entry.recentMsgs, threadPrevMsgID); okRec {
			if rec.commitMessageID {
				prevMsgID = rec.messageID
			} else {
				prevMsgID = ""
			}
			prevReqID = rec.requestID
		}
	}

	claudeDiagnosticsState.nextAccess++
	entry.lastAccess = claudeDiagnosticsState.nextAccess
	entry.expiresAt = now.Add(claudeDiagnosticsTTL)
	claudeDiagnosticsState.entries[key] = entry
	return ClaudeContinuityBeginResult{
		Key:               key,
		Sequence:          sequence,
		PreviousMessageID: prevMsgID,
		PreviousRequestID: prevReqID,
		PromptID:          activePromptID,
		PromptIndex:       promptIndex,
		TurnIndex:         turnIndex,
		HasPriorCommitted: hasPriorCommitted,
		IsReplay:          false,
	}
}

// PinClaudeSessionDate returns the calendar date pinned for a session,
// recording date on the first call and returning the pinned value on later
// calls. When a KV store is active, the pin is persisted permanently under a
// session-only KV key and retention is ignored. Otherwise, a non-positive
// retention keeps the legacy continuity-scoped pin (whose lifetime follows
// claudeDiagnosticsTTL) and a positive retention stores the pin in memory
// under a session-only key for retention. An unknown continuity key returns
// date unchanged, matching per-request dates.
func PinClaudeSessionDate(key, sessionID, date string, retention time.Duration) string {
	key = strings.TrimSpace(key)
	sessionID = strings.TrimSpace(sessionID)
	date = strings.TrimSpace(date)
	if key == "" || date == "" {
		return date
	}
	client, kvMode, errClient := currentClaudeSessionDatePinKVClient()
	claudeDiagnosticsState.Lock()
	entry, okEntry := claudeDiagnosticsState.entries[key]
	if !okEntry {
		claudeDiagnosticsState.Unlock()
		return date
	}
	if sessionID != "" && kvMode {
		pinKey := ClaudeSessionDatePinKey(sessionID)
		now := time.Now()
		targetDate := normalizeClaudePinnedDate(date)
		if l1Date := lookupClaudeSessionDatePinLocked(pinKey, now); l1Date != "" {
			targetDate = l1Date
		}
		if errClient == nil && client != nil {
			claudeDiagnosticsState.Unlock()
			ctx := context.Background()
			kvKey := claudeSessionDatePinKVKey(pinKey)
			raw, found, errGet := client.KVGet(ctx, kvKey)
			if errGet == nil && found {
				if pinned := normalizeClaudePinnedDate(string(raw)); pinned != "" {
					storePermanentClaudeSessionDatePin(pinKey, pinned)
					return pinned
				}
				if targetDate == "" {
					return date
				}
				swapped, errCAS := client.KVCompareAndSwap(ctx, kvKey, raw, true, []byte(targetDate), 0)
				if errCAS == nil && swapped {
					storePermanentClaudeSessionDatePin(pinKey, targetDate)
					return targetDate
				}
				if errCAS == nil && !swapped {
					if rawRace, foundRace, errRace := client.KVGet(ctx, kvKey); errRace == nil && foundRace {
						if pinned := normalizeClaudePinnedDate(string(rawRace)); pinned != "" {
							storePermanentClaudeSessionDatePin(pinKey, pinned)
							return pinned
						}
					}
				}
			} else if errGet == nil && !found {
				if targetDate == "" {
					return date
				}
				written, errSet := client.KVSetNX(ctx, kvKey, []byte(targetDate), 0)
				if errSet == nil && written {
					storePermanentClaudeSessionDatePin(pinKey, targetDate)
					return targetDate
				}
				if errSet == nil && !written {
					if rawRace, foundRace, errRace := client.KVGet(ctx, kvKey); errRace == nil && foundRace {
						if pinned := normalizeClaudePinnedDate(string(rawRace)); pinned != "" {
							storePermanentClaudeSessionDatePin(pinKey, pinned)
							return pinned
						}
					}
				}
			}
			claudeDiagnosticsState.Lock()
			entry, okEntry = claudeDiagnosticsState.entries[key]
			if !okEntry {
				claudeDiagnosticsState.Unlock()
				return date
			}
			now = time.Now()
			if l1Date := lookupClaudeSessionDatePinLocked(pinKey, now); l1Date != "" {
				targetDate = l1Date
			}
		}
		if targetDate != "" {
			storePermanentClaudeSessionDatePinLocked(pinKey, targetDate, now)
			if entry.pinnedDate == "" {
				entry.pinnedDate = targetDate
				claudeDiagnosticsState.entries[key] = entry
			}
			claudeDiagnosticsState.Unlock()
			return targetDate
		}
		claudeDiagnosticsState.Unlock()
		return date
	}
	defer claudeDiagnosticsState.Unlock()

	now := time.Now()
	if retention <= 0 || sessionID == "" {
		if entry.pinnedDate == "" {
			entry.pinnedDate = date
			claudeDiagnosticsState.entries[key] = entry
			return date
		}
		return entry.pinnedDate
	}
	cleanupClaudeDiagnosticsLocked(now)
	pinKey := ClaudeSessionDatePinKey(sessionID)
	pin, okPin := claudeDiagnosticsState.datePins[pinKey]
	if !okPin {
		evictClaudeSessionDatePinsLocked()
	}
	if !okPin || (!pin.expiresAt.IsZero() && now.After(pin.expiresAt)) {
		pin.date = date
	}
	pin.expiresAt = now.Add(retention)
	claudeDiagnosticsState.datePins[pinKey] = pin
	return pin.date
}

// BeginClaudeDiagnostics starts one request generation for a stable credential
// identity and Claude conversation. It returns the last successfully completed
// upstream message ID, if any. Only a SHA-256 digest of the credential identity
// and session is retained as the cache key, so access-token rotation does not
// interrupt continuity.
func BeginClaudeDiagnostics(credentialIdentity, sessionID string) (key string, sequence uint64, previousMessageID string) {
	key, sequence, prevMsg, _, _ := BeginClaudeContinuity(credentialIdentity, sessionID, false, "")
	return key, sequence, prevMsg
}

// CommitClaudeContinuity advances continuity only after a response completes.
// It commits the upstream message ID (msg_01...), request ID (req_01...), and prompt ID (cc_prompt_id).
// A non-empty messageID is required so incomplete/truncated streams do not advance sequence.
func CommitClaudeContinuity(key string, sequence uint64, messageID, requestID string, promptIDs ...string) {
	promptID := ""
	if len(promptIDs) > 0 {
		promptID = promptIDs[0]
	}
	commitClaudeContinuityInternal(ClaudeContinuityCommitOptions{
		Key:             key,
		Sequence:        sequence,
		MessageID:       messageID,
		RequestID:       requestID,
		PromptID:        promptID,
		CommitMessageID: true,
	})
}

// CommitClaudeContinuityWithCounters advances continuity including prompt/turn
// counters only after a response completes.
func CommitClaudeContinuityWithCounters(key string, sequence uint64, messageID, requestID, promptID string, promptIndex, turnIndex int) {
	commitClaudeContinuityInternal(ClaudeContinuityCommitOptions{
		Key:             key,
		Sequence:        sequence,
		MessageID:       messageID,
		RequestID:       requestID,
		PromptID:        promptID,
		PromptIndex:     promptIndex,
		TurnIndex:       turnIndex,
		CommitCounters:  true,
		CommitMessageID: true,
	})
}

// ClaudeContinuityCommitOptions configures CommitClaudeContinuityWithRequest.
type ClaudeContinuityCommitOptions struct {
	Key                         string
	Sequence                    uint64
	MessageID                   string
	RequestID                   string
	PromptID                    string
	PromptIndex                 int
	TurnIndex                   int
	CommitCounters              bool
	CommitMessageID             bool
	RequestHash                 string
	ResponseContentHash         string
	ResponseOpenAIHash          string
	ResponseResponsesHash       string
	ResponseDetailHash          string
	ResponseResponsesDetailHash string
	ResponseDropsDetail         bool
	ResponseUsedOpenAI          bool
	MatchHistoryLineage         bool
	SentPreviousMessageID       string
	SentPreviousRequestID       string
	SentPreviousGroupID         uint64
	IsReplay                    bool
	ReplayBaseSequence          uint64
}

// CommitClaudeContinuityWithOptions advances continuity after a completed
// response, allowing callers to skip updating diagnostics.previous_message_id
// when user payload rules touched diagnostics while still advancing billing
// request/prompt/turn continuity.
func CommitClaudeContinuityWithOptions(key string, sequence uint64, messageID, requestID, promptID string, promptIndex, turnIndex int, commitCounters, commitMessageID bool) {
	commitClaudeContinuityInternal(ClaudeContinuityCommitOptions{
		Key:             key,
		Sequence:        sequence,
		MessageID:       messageID,
		RequestID:       requestID,
		PromptID:        promptID,
		PromptIndex:     promptIndex,
		TurnIndex:       turnIndex,
		CommitCounters:  commitCounters,
		CommitMessageID: commitMessageID,
	})
}

// CommitClaudeContinuityWithRequest advances continuity with optional replay
// snapshot tracking and message-ID reverse indexing for thread continuations.
func CommitClaudeContinuityWithRequest(opts ClaudeContinuityCommitOptions) {
	commitClaudeContinuityInternal(opts)
}

func commitClaudeContinuityInternal(opts ClaudeContinuityCommitOptions) {
	key := strings.TrimSpace(opts.Key)
	messageID := strings.TrimSpace(opts.MessageID)
	requestID := strings.TrimSpace(opts.RequestID)
	if key == "" || opts.Sequence == 0 || messageID == "" {
		return
	}
	now := time.Now()

	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	entry, ok := claudeDiagnosticsState.entries[key]
	if !ok || (!entry.expiresAt.IsZero() && now.After(entry.expiresAt)) || opts.Sequence < entry.minimumSequence {
		return
	}
	// Clone strings before storing them in claudeDiagnosticsState so zero-copy
	// slices from request or response JSON buffers cannot stay pinned on the heap.
	key = strings.Clone(key)
	messageID = strings.Clone(messageID)
	trimmedReqHash := strings.Clone(strings.TrimSpace(opts.RequestHash))
	validRequestID := ""
	if requestID != "" && claudeRequestIDPattern.MatchString(requestID) {
		validRequestID = strings.Clone(requestID)
	}
	validPromptID := ""
	if pID := strings.TrimSpace(opts.PromptID); pID != "" && IsValidClaudePromptID(pID) {
		validPromptID = strings.Clone(strings.ToLower(pID))
	}
	sentPrevMsgID := strings.Clone(strings.TrimSpace(opts.SentPreviousMessageID))
	sentPrevReqID := strings.Clone(strings.TrimSpace(opts.SentPreviousRequestID))
	promptIndex := opts.PromptIndex
	turnIndex := opts.TurnIndex
	if promptIndex < 1 {
		promptIndex = 1
	}
	if turnIndex < 1 {
		turnIndex = 1
	}

	if opts.MatchHistoryLineage && trimmedReqHash != "" {
		claudeDiagnosticsState.nextAccess++
		respContentHash := strings.Clone(strings.TrimSpace(opts.ResponseContentHash))
		respOpenAIHash := strings.Clone(strings.TrimSpace(opts.ResponseOpenAIHash))
		respResponsesHash := strings.Clone(strings.TrimSpace(opts.ResponseResponsesHash))
		respDetailHash := strings.Clone(strings.TrimSpace(opts.ResponseDetailHash))
		respResponsesDetailHash := strings.Clone(strings.TrimSpace(opts.ResponseResponsesDetailHash))
		respDropsDetail := opts.ResponseDropsDetail && respDetailHash != ""
		sentPrevGroupID := opts.SentPreviousGroupID
		if sentPrevMsgID == "" && sentPrevReqID == "" {
			sentPrevGroupID = 0
		} else if sentPrevGroupID == 0 {
			sentPrevGroupID = findClaudeHistoryGroupIDForPredecessor(entry.historyNodes, sentPrevMsgID, sentPrevReqID)
		}
		nodeIdx := findClaudeHistoryNodeIndex(entry.historyNodes, trimmedReqHash)
		if nodeIdx < 0 {
			entry.historyNodes = evictClaudeHistoryNodesLocked(entry.historyNodes)
			entry.historyNodes = append(entry.historyNodes, claudeHistoryNode{
				requestHash:       trimmedReqHash,
				promptID:          validPromptID,
				promptIndex:       promptIndex,
				turnIndex:         turnIndex,
				sentPrevMessageID: sentPrevMsgID,
				sentPrevRequestID: sentPrevReqID,
				sentPrevGroupID:   sentPrevGroupID,
				committedSequence: opts.Sequence,
				lastAccess:        claudeDiagnosticsState.nextAccess,
			})
			nodeIdx = len(entry.historyNodes) - 1
		} else {
			node := &entry.historyNodes[nodeIdx]
			if !opts.IsReplay && opts.Sequence >= node.committedSequence {
				if validPromptID != "" {
					node.promptID = validPromptID
				}
				if opts.CommitCounters {
					node.promptIndex = promptIndex
					node.turnIndex = turnIndex
				}
				node.sentPrevMessageID = sentPrevMsgID
				node.sentPrevRequestID = sentPrevReqID
				node.sentPrevGroupID = sentPrevGroupID
			} else if opts.IsReplay && opts.Sequence >= node.committedSequence {
				if sentPrevMsgID == "" && sentPrevReqID == "" {
					node.sentPrevMessageID = ""
					node.sentPrevRequestID = ""
					node.sentPrevGroupID = 0
				} else if sentPrevMsgID != node.sentPrevMessageID || sentPrevReqID != node.sentPrevRequestID {
					node.sentPrevMessageID = sentPrevMsgID
					node.sentPrevRequestID = sentPrevReqID
					node.sentPrevGroupID = sentPrevGroupID
				} else if node.sentPrevGroupID == 0 && sentPrevGroupID != 0 {
					node.sentPrevGroupID = sentPrevGroupID
				}
			}
			if opts.Sequence > node.committedSequence {
				node.committedSequence = opts.Sequence
			}
			node.lastAccess = claudeDiagnosticsState.nextAccess
		}

		node := &entry.historyNodes[nodeIdx]
		respPromptID := validPromptID
		if respPromptID == "" {
			respPromptID = node.promptID
		}
		respPromptIndex := promptIndex
		respTurnIndex := turnIndex
		if !opts.CommitCounters {
			respPromptIndex = node.promptIndex
			respTurnIndex = node.turnIndex
			if respPromptIndex < 1 {
				respPromptIndex = 1
			}
			if respTurnIndex < 1 {
				respTurnIndex = 1
			}
		}
		updatedResp := false
		for i := range node.responses {
			if node.responses[i].sequence == opts.Sequence {
				keepHash := node.responses[i].responseContentHash
				keepOpenAIHash := node.responses[i].responseOpenAIHash
				keepResponsesHash := node.responses[i].responseResponsesHash
				keepDetailHash := node.responses[i].responseDetailHash
				keepResponsesDetailHash := node.responses[i].responseResponsesDetailHash
				keepDropsDetail := node.responses[i].responseDropsDetail
				keepUsedOpenAI := node.responses[i].responseUsedOpenAI
				if respContentHash != "" {
					keepHash = respContentHash
					keepOpenAIHash = respOpenAIHash
					keepResponsesHash = respResponsesHash
					keepDetailHash = respDetailHash
					keepResponsesDetailHash = respResponsesDetailHash
					keepDropsDetail = respDropsDetail
					keepUsedOpenAI = opts.ResponseUsedOpenAI
				}
				node.responses[i] = claudeHistoryResponse{
					groupID:                     node.responses[i].groupID,
					sequence:                    opts.Sequence,
					messageID:                   messageID,
					requestID:                   validRequestID,
					commitMessageID:             opts.CommitMessageID,
					responseContentHash:         keepHash,
					responseOpenAIHash:          keepOpenAIHash,
					responseResponsesHash:       keepResponsesHash,
					responseDetailHash:          keepDetailHash,
					responseResponsesDetailHash: keepResponsesDetailHash,
					responseDropsDetail:         keepDropsDetail,
					responseUsedOpenAI:          keepUsedOpenAI,
					sentPrevMessageID:           sentPrevMsgID,
					sentPrevRequestID:           sentPrevReqID,
					sentPrevGroupID:             sentPrevGroupID,
					promptID:                    respPromptID,
					promptIndex:                 respPromptIndex,
					turnIndex:                   respTurnIndex,
				}
				updatedResp = true
				break
			}
		}
		if !updatedResp && respContentHash != "" && (sentPrevGroupID != 0 || sentPrevMsgID != "" || sentPrevReqID != "") {
			for i := range node.responses {
				prev := node.responses[i]
				samePredecessor := false
				if sentPrevGroupID != 0 && prev.sentPrevGroupID != 0 {
					samePredecessor = prev.sentPrevGroupID == sentPrevGroupID
				} else {
					samePredecessor = prev.sentPrevMessageID == sentPrevMsgID &&
						prev.sentPrevRequestID == sentPrevReqID
				}
				if prev.responseContentHash == respContentHash &&
					prev.responseOpenAIHash == respOpenAIHash &&
					prev.responseResponsesHash == respResponsesHash &&
					prev.responseDetailHash == respDetailHash &&
					prev.responseResponsesDetailHash == respResponsesDetailHash &&
					samePredecessor {
					mergedDropsDetail := prev.responseDropsDetail || respDropsDetail
					mergedUsedOpenAI := prev.responseUsedOpenAI || opts.ResponseUsedOpenAI
					mergedPrevGroupID := sentPrevGroupID
					if mergedPrevGroupID == 0 {
						mergedPrevGroupID = prev.sentPrevGroupID
					}
					if opts.Sequence >= prev.sequence {
						node.responses[i] = claudeHistoryResponse{
							groupID:                     prev.groupID,
							sequence:                    opts.Sequence,
							messageID:                   messageID,
							requestID:                   validRequestID,
							commitMessageID:             opts.CommitMessageID,
							responseContentHash:         respContentHash,
							responseOpenAIHash:          respOpenAIHash,
							responseResponsesHash:       respResponsesHash,
							responseDetailHash:          respDetailHash,
							responseResponsesDetailHash: respResponsesDetailHash,
							responseDropsDetail:         mergedDropsDetail,
							responseUsedOpenAI:          mergedUsedOpenAI,
							sentPrevMessageID:           sentPrevMsgID,
							sentPrevRequestID:           sentPrevReqID,
							sentPrevGroupID:             mergedPrevGroupID,
							promptID:                    respPromptID,
							promptIndex:                 respPromptIndex,
							turnIndex:                   respTurnIndex,
						}
					} else {
						node.responses[i].responseDropsDetail = mergedDropsDetail
						node.responses[i].responseUsedOpenAI = mergedUsedOpenAI
						if node.responses[i].sentPrevGroupID == 0 && mergedPrevGroupID != 0 {
							node.responses[i].sentPrevGroupID = mergedPrevGroupID
						}
					}
					updatedResp = true
					break
				}
			}
		}
		if !updatedResp {
			claudeDiagnosticsState.nextGroupID++
			node.responses = append(node.responses, claudeHistoryResponse{
				groupID:                     claudeDiagnosticsState.nextGroupID,
				sequence:                    opts.Sequence,
				messageID:                   messageID,
				requestID:                   validRequestID,
				commitMessageID:             opts.CommitMessageID,
				responseContentHash:         respContentHash,
				responseOpenAIHash:          respOpenAIHash,
				responseResponsesHash:       respResponsesHash,
				responseDetailHash:          respDetailHash,
				responseResponsesDetailHash: respResponsesDetailHash,
				responseDropsDetail:         respDropsDetail,
				responseUsedOpenAI:          opts.ResponseUsedOpenAI,
				sentPrevMessageID:           sentPrevMsgID,
				sentPrevRequestID:           sentPrevReqID,
				sentPrevGroupID:             sentPrevGroupID,
				promptID:                    respPromptID,
				promptIndex:                 respPromptIndex,
				turnIndex:                   respTurnIndex,
			})
			for len(node.responses) > claudeDiagnosticsMaxNodeResponses {
				node.responses = node.responses[1:]
				node.responsesTruncated = true
			}
		}

		canUpdateSharedEntry := opts.Sequence >= entry.committedSequence &&
			(!opts.IsReplay || (entry.committedSequence == opts.ReplayBaseSequence && (trimmedReqHash == "" || entry.lastRequestHash == trimmedReqHash)))
		if canUpdateSharedEntry {
			if opts.CommitMessageID {
				entry.previousMessageID = messageID
			}
			entry.previousRequestID = validRequestID
			if validPromptID != "" {
				entry.promptID = validPromptID
			}
			if opts.CommitCounters {
				entry.promptIndex = promptIndex
				entry.turnIndex = turnIndex
				entry.hasPrompt = true
			}
			if !opts.IsReplay {
				entry.lastRequestHash = trimmedReqHash
				entry.lastTurnPrevMessageID = sentPrevMsgID
				entry.lastTurnPrevRequestID = sentPrevReqID
			}
			entry.committedSequence = opts.Sequence
		}
		recordClaudeRecentMessageLocked(key, &entry, messageID, validRequestID, opts.CommitMessageID)
		entry.lastAccess = claudeDiagnosticsState.nextAccess
		entry.expiresAt = now.Add(claudeDiagnosticsTTL)
		claudeDiagnosticsState.entries[key] = entry
		return
	}

	if opts.Sequence < entry.committedSequence {
		return
	}
	if opts.IsReplay {
		if entry.committedSequence != opts.ReplayBaseSequence || (trimmedReqHash != "" && entry.lastRequestHash != trimmedReqHash) {
			return
		}
	}
	claudeDiagnosticsState.nextAccess++
	if opts.CommitMessageID {
		entry.previousMessageID = messageID
	}
	entry.previousRequestID = validRequestID
	if validPromptID != "" {
		entry.promptID = validPromptID
	}
	if opts.CommitCounters {
		entry.promptIndex = promptIndex
		entry.turnIndex = turnIndex
		entry.hasPrompt = true
	}
	if !opts.IsReplay {
		entry.lastRequestHash = trimmedReqHash
		entry.lastTurnPrevMessageID = sentPrevMsgID
		entry.lastTurnPrevRequestID = sentPrevReqID
	}
	recordClaudeRecentMessageLocked(key, &entry, messageID, validRequestID, opts.CommitMessageID)
	entry.committedSequence = opts.Sequence
	entry.lastAccess = claudeDiagnosticsState.nextAccess
	entry.expiresAt = now.Add(claudeDiagnosticsTTL)
	claudeDiagnosticsState.entries[key] = entry
}

func recordClaudeRecentMessageLocked(key string, entry *claudeDiagnosticsEntry, messageID, validRequestID string, commitMessageID bool) {
	if entry.credentialIdentity == "" {
		return
	}
	newLookupKey := claudeMessageLookupKey(entry.credentialIdentity, messageID)
	if newLookupKey == "" {
		return
	}
	// Update existing record in place or append while preserving prior
	// response mappings (including pre-replay thread message IDs).
	updatedExisting := false
	for i := range entry.recentMsgs {
		if entry.recentMsgs[i].lookupKey == newLookupKey {
			entry.recentMsgs[i] = claudeMessageRecord{
				lookupKey:       newLookupKey,
				messageID:       messageID,
				requestID:       validRequestID,
				commitMessageID: commitMessageID,
			}
			updatedExisting = true
			break
		}
	}
	if !updatedExisting {
		entry.recentMsgs = append(entry.recentMsgs, claudeMessageRecord{
			lookupKey:       newLookupKey,
			messageID:       messageID,
			requestID:       validRequestID,
			commitMessageID: commitMessageID,
		})
		for len(entry.recentMsgs) > claudeDiagnosticsMaxRecentMsgs {
			oldest := entry.recentMsgs[0]
			entry.recentMsgs = entry.recentMsgs[1:]
			if oldest.lookupKey != "" && claudeDiagnosticsState.messageKeys[oldest.lookupKey] == key {
				delete(claudeDiagnosticsState.messageKeys, oldest.lookupKey)
			}
		}
	}
	claudeDiagnosticsState.messageKeys[newLookupKey] = key
}

// CommitClaudeDiagnostics advances continuity only after a response completes.
// A response from an older concurrently-started request cannot overwrite a
// newer committed generation, including after TTL expiry or capacity eviction.
func CommitClaudeDiagnostics(key string, sequence uint64, messageID string) {
	CommitClaudeContinuity(key, sequence, messageID, "")
}

func cleanupClaudeDiagnosticsLocked(now time.Time) {
	if !claudeDiagnosticsState.lastCleanup.IsZero() && now.Sub(claudeDiagnosticsState.lastCleanup) < claudeDiagnosticsCleanupPeriod {
		return
	}
	for key, entry := range claudeDiagnosticsState.entries {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			deleteClaudeDiagnosticsEntryLocked(key, entry)
		}
	}
	for key, pin := range claudeDiagnosticsState.datePins {
		if !pin.expiresAt.IsZero() && now.After(pin.expiresAt) {
			delete(claudeDiagnosticsState.datePins, key)
		}
	}
	claudeDiagnosticsState.lastCleanup = now
}

// evictClaudeSessionDatePinsLocked drops the pins closest to expiry once
// the store is full. Sliding expiry makes those the least recently used.
func evictClaudeSessionDatePinsLocked() {
	if len(claudeDiagnosticsState.datePins) < claudeDiagnosticsMaxEntries {
		return
	}
	type candidate struct {
		key       string
		expiresAt time.Time
	}
	candidates := make([]candidate, 0, len(claudeDiagnosticsState.datePins))
	for key, pin := range claudeDiagnosticsState.datePins {
		candidates = append(candidates, candidate{key: key, expiresAt: pin.expiresAt})
	}
	sort.Slice(candidates, func(i, j int) bool {
		iZero := candidates[i].expiresAt.IsZero()
		jZero := candidates[j].expiresAt.IsZero()
		if iZero != jZero {
			return !iZero
		}
		return candidates[i].expiresAt.Before(candidates[j].expiresAt)
	})
	count := min(claudeDiagnosticsEvictBatchSize, len(candidates))
	for _, candidate := range candidates[:count] {
		delete(claudeDiagnosticsState.datePins, candidate.key)
	}
}

func evictClaudeDiagnosticsLocked() {
	if len(claudeDiagnosticsState.entries) < claudeDiagnosticsMaxEntries {
		return
	}
	type candidate struct {
		key        string
		lastAccess uint64
	}
	candidates := make([]candidate, 0, len(claudeDiagnosticsState.entries))
	for key, entry := range claudeDiagnosticsState.entries {
		candidates = append(candidates, candidate{key: key, lastAccess: entry.lastAccess})
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].lastAccess < candidates[j].lastAccess
	})
	count := min(claudeDiagnosticsEvictBatchSize, len(candidates))
	for _, candidate := range candidates[:count] {
		if entry, okEntry := claudeDiagnosticsState.entries[candidate.key]; okEntry {
			deleteClaudeDiagnosticsEntryLocked(candidate.key, entry)
		}
	}
}

// ResetClaudeDiagnosticsForTest resets in-memory continuity state for test isolation.
func ResetClaudeDiagnosticsForTest() {
	resetClaudeDiagnosticsForTest()
}

// ClaudeSessionDatePinExpiryForTest returns the expiry of the retained date
// pin for a session, or the zero time when no pin exists.
func ClaudeSessionDatePinExpiryForTest(sessionID string) time.Time {
	pinKey := ClaudeSessionDatePinKey(sessionID)
	if pinKey == "" {
		return time.Time{}
	}
	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	pin, okPin := claudeDiagnosticsState.datePins[pinKey]
	if !okPin {
		return time.Time{}
	}
	return pin.expiresAt
}

// ExpireClaudeDiagnosticsForTest expires continuity entries and retained date
// pins without waiting for wall-clock TTLs. Pin expiry is relative to now.
func ExpireClaudeDiagnosticsForTest(expireContinuity bool, pinExpiryOffset *time.Duration) {
	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	if expireContinuity {
		past := time.Now().Add(-time.Second)
		for key, entry := range claudeDiagnosticsState.entries {
			entry.expiresAt = past
			claudeDiagnosticsState.entries[key] = entry
		}
	}
	if pinExpiryOffset != nil {
		expiresAt := time.Now().Add(*pinExpiryOffset)
		for key, pin := range claudeDiagnosticsState.datePins {
			pin.expiresAt = expiresAt
			claudeDiagnosticsState.datePins[key] = pin
		}
	}
	claudeDiagnosticsState.lastCleanup = time.Time{}
}

func resetClaudeDiagnosticsForTest() {
	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	claudeDiagnosticsState.entries = make(map[string]claudeDiagnosticsEntry)
	claudeDiagnosticsState.messageKeys = make(map[string]string)
	claudeDiagnosticsState.datePins = make(map[string]claudeSessionDatePin)
	claudeDiagnosticsState.lastCleanup = time.Time{}
	claudeDiagnosticsState.nextSequence = 0
	claudeDiagnosticsState.nextAccess = 0
	claudeDiagnosticsState.nextGroupID = 0
}

// IsClaudeNewPromptTurn inspects the request messages to determine whether
// this request starts a new user prompt turn (requiring a new cc_prompt_id)
// versus a tool continuation step (which reuses the current cc_prompt_id).
func IsClaudeNewPromptTurn(body []byte) bool {
	if IsClaudeProbeOrHelperRequest(body) {
		return false
	}
	messages := ojson.GetBytesNoCopy(body, "messages")
	if !messages.IsArray() {
		return true
	}
	arr := messages.Array()
	if len(arr) == 0 {
		return true
	}
	lastMsg := arr[len(arr)-1]
	if lastMsg.Get("role").String() != "user" {
		return false
	}
	content := lastMsg.Get("content")
	if content.IsArray() {
		// If any element is a tool_result, this is a tool continuation turn.
		for _, part := range content.Array() {
			if part.Get("type").String() == "tool_result" {
				return false
			}
		}
	}
	return true
}

var (
	claudePrevReqBillingPattern  = regexp.MustCompile(`\s*cc_prev_req=[^;]+;`)
	claudePromptIDBillingPattern = regexp.MustCompile(`\s*cc_prompt_id=[^;]+;`)
)

func resultHasNonEmptyArrayItems(r ojson.Result) bool {
	if !r.Exists() || r.Type == ojson.Null {
		return false
	}
	if !r.IsArray() {
		return true
	}
	hasItem := false
	r.ForEach(func(_, _ ojson.Result) bool {
		hasItem = true
		return false
	})
	return hasItem
}

func isClaudeProbeRequestFromFields(maxTokens, tools, messages ojson.Result) bool {
	if !maxTokens.Exists() || maxTokens.Int() != 1 {
		return false
	}
	if resultHasNonEmptyArrayItems(tools) {
		return false
	}
	if !messages.Exists() || !messages.IsArray() {
		return true // headless preflight probe without messages
	}
	msgCount := 0
	var firstMsg ojson.Result
	messages.ForEach(func(_, msg ojson.Result) bool {
		msgCount++
		if msgCount == 1 {
			firstMsg = msg
			return true
		}
		return false
	})
	if msgCount == 0 {
		return true // headless preflight probe without messages
	}
	if msgCount != 1 {
		return false
	}
	if firstMsg.Get("role").String() != "user" {
		return false
	}
	content := firstMsg.Get("content")
	if content.Type == ojson.String {
		str := strings.TrimSpace(content.String())
		return str == "quota" || str == "test" || str == "." || str == "probe"
	}
	if content.IsArray() {
		nonReminderCount := 0
		matched := false
		content.ForEach(func(_, part ojson.Result) bool {
			t := strings.TrimSpace(part.Get("text").String())
			if strings.Contains(t, "<system-reminder>") {
				return true
			}
			nonReminderCount++
			if t == "quota" || t == "test" || t == "." || t == "probe" || (t == "Hi" && part.Get("cache_control").Exists()) {
				matched = true
			}
			return true
		})
		return nonReminderCount == 1 && matched
	}
	return false
}

func isClaudeProbeRequest(body []byte) bool {
	maxTokens := ojson.GetBytesNoCopy(body, "max_tokens")
	if !maxTokens.Exists() || maxTokens.Int() != 1 {
		return false
	}
	return isClaudeProbeRequestFromFields(
		maxTokens,
		ojson.GetBytesNoCopy(body, "tools"),
		ojson.GetBytesNoCopy(body, "messages"),
	)
}

func matchesClaudeSystemTitleInstruction(t string) bool {
	return strings.Contains(t, "naming a coding session") ||
		strings.Contains(t, "Return a short title") ||
		strings.Contains(t, "Write the title in the predominant language")
}

func matchesClaudeTitlePrompt(t string) bool {
	return matchesClaudeSystemTitleInstruction(t) || strings.Contains(t, "<session>")
}

func isClaudeTitleHelperInstruction(body []byte) bool {
	system := ojson.GetBytesNoCopy(body, "system")
	if system.IsArray() {
		matched := false
		system.ForEach(func(_, part ojson.Result) bool {
			if matchesClaudeTitlePrompt(part.Get("text").String()) {
				matched = true
				return false
			}
			return true
		})
		if matched {
			return true
		}
	} else if matchesClaudeTitlePrompt(system.String()) {
		return true
	}
	messages := ojson.GetBytesNoCopy(body, "messages")
	if messages.IsArray() {
		matched := false
		messages.ForEach(func(_, msg ojson.Result) bool {
			content := msg.Get("content")
			if content.IsArray() {
				content.ForEach(func(_, part ojson.Result) bool {
					if matchesClaudeTitlePrompt(part.Get("text").String()) {
						matched = true
						return false
					}
					return true
				})
			} else if matchesClaudeTitlePrompt(content.String()) {
				matched = true
			}
			return !matched
		})
		if matched {
			return true
		}
	}
	return false
}

func isClaudeTitleHelperRequest(body []byte) bool {
	// Even with a title output_config schema, the helper check requires at least
	// one of the four title prompt markers below, so skip all JSON walks when
	// none can appear (including ordinary requests that carry output_config.effort).
	// Start needles with non-base64 bytes (' ', '<') so SIMD byte scans fly
	// over megabytes of base64 image blocks without false first-byte matches.
	hasEscape := hasPrintableASCIIUnicodeEscape(body)
	hasSystemTitleMarker := hasEscape ||
		bytes.Contains(body, []byte(" coding session")) ||
		bytes.Contains(body, []byte(" short title")) ||
		bytes.Contains(body, []byte(" predominant language"))
	hasSessionTag := hasEscape || bytes.Contains(body, []byte("<session>"))
	if !hasSystemTitleMarker && !hasSessionTag {
		return false
	}
	if hasEscape || bytes.Contains(body, []byte("output_config")) {
		props := ojson.GetBytesNoCopy(body, "output_config.format.schema.properties")
		if props.Exists() {
			if props.Get("title").Exists() && len(props.Map()) == 1 {
				return isClaudeTitleHelperInstruction(body)
			}
			return false
		}
	}
	if !hasSystemTitleMarker {
		return false
	}

	// When structured output schema is absent, it can only be an internal helper
	// if a system-role block (either in system or in messages) contains the title instruction.
	// Ordinary user messages ("role": "user") without a title schema are never internal helpers.
	system := ojson.GetBytesNoCopy(body, "system")
	if system.IsArray() {
		matched := false
		system.ForEach(func(_, part ojson.Result) bool {
			if matchesClaudeSystemTitleInstruction(part.Get("text").String()) {
				matched = true
				return false
			}
			return true
		})
		if matched {
			return true
		}
	} else if matchesClaudeSystemTitleInstruction(system.String()) {
		return true
	}

	messages := ojson.GetBytesNoCopy(body, "messages")
	if messages.IsArray() {
		matched := false
		messages.ForEach(func(_, msg ojson.Result) bool {
			if msg.Get("role").String() == "system" {
				content := msg.Get("content")
				if content.IsArray() {
					content.ForEach(func(_, part ojson.Result) bool {
						if matchesClaudeSystemTitleInstruction(part.Get("text").String()) {
							matched = true
							return false
						}
						return true
					})
				} else if matchesClaudeSystemTitleInstruction(content.String()) {
					matched = true
				}
			}
			return !matched
		})
		if matched {
			return true
		}
	}
	return false
}

// IsClaudeProbeOrHelperRequest reports whether the request is a minimal
// probe/preflight (max_tokens: 1) or an automated title generation helper,
// which in native Claude Code do not emit cc_prompt_id or cc_prev_req.
func IsClaudeProbeOrHelperRequest(body []byte) bool {
	return isClaudeProbeRequest(body) || isClaudeTitleHelperRequest(body)
}

// IsClaudeQuotaProbeRequest reports the max_tokens=1 quota probe alone,
// excluding the session-title helper that IsClaudeProbeOrHelperRequest also covers.
func IsClaudeQuotaProbeRequest(body []byte) bool {
	return isClaudeProbeRequest(body)
}

// IsClaudeSubagentRequest reports whether the incoming request originates from
// or represents a Claude Code subagent.
func IsClaudeSubagentRequest(headers http.Header, body []byte) bool {
	if val := HeaderValueCaseInsensitive(headers, "X-Claude-Code-Agent-Id"); val != "" {
		return true
	}
	if val := HeaderValueCaseInsensitive(headers, "X-Claude-Code-Parent-Agent-Id"); val != "" {
		return true
	}
	if ojson.GetBytesNoCopy(body, "metadata.user_id.parent_session_id").Exists() {
		return true
	}
	if userID := ojson.GetBytesNoCopy(body, "metadata.user_id").String(); userID != "" {
		if strings.Contains(userID, `"parent_session_id"`) {
			return true
		}
	}
	// Only inspect system[0].text or billing header for cc_is_subagent, never raw user message content
	system := ojson.GetBytesNoCopy(body, "system")
	if system.IsArray() && len(system.Array()) > 0 {
		if strings.Contains(system.Array()[0].Get("text").String(), "cc_is_subagent=true") {
			return true
		}
	} else if system.Type == ojson.String && strings.Contains(system.String(), "cc_is_subagent=true") {
		return true
	}
	return false
}

// ClaudePayloadHas1hTTL reports whether the request payload contains any cache_control
// block with ttl set to "1h".
func ClaudePayloadHas1hTTL(payload []byte) bool {
	// A ttl of "1h" is the JSON string "1h"; its quotes are structural and never
	// escaped, so a payload without that token cannot match.
	if len(payload) == 0 || !jsonMayContainASCII(payload, `"1h"`) || !ojson.ValidBytes(payload) {
		return false
	}
	if topCC := ojson.GetBytesNoCopy(payload, "cache_control"); topCC.IsObject() && topCC.Get("ttl").String() == "1h" {
		return true
	}
	has1h := false
	checkBlock := func(item ojson.Result) bool {
		cc := item.Get("cache_control")
		if cc.IsObject() && cc.Get("ttl").String() == "1h" {
			has1h = true
			return false
		}
		return true
	}
	if tools := ojson.GetBytesNoCopy(payload, "tools"); tools.IsArray() {
		tools.ForEach(func(_, item ojson.Result) bool {
			return checkBlock(item)
		})
		if has1h {
			return true
		}
	}
	if system := ojson.GetBytesNoCopy(payload, "system"); system.IsArray() {
		system.ForEach(func(_, item ojson.Result) bool {
			return checkBlock(item)
		})
		if has1h {
			return true
		}
	}
	if messages := ojson.GetBytesNoCopy(payload, "messages"); messages.IsArray() {
		messages.ForEach(func(_, msg ojson.Result) bool {
			content := msg.Get("content")
			if content.IsArray() {
				content.ForEach(func(_, item ojson.Result) bool {
					return checkBlock(item)
				})
			}
			return !has1h
		})
	}
	return has1h
}

// ClaudeSubagentRequests1h reports whether a subagent request explicitly requests
// 1h cache TTL either via a cache_control block with ttl="1h" in the payload or via
// extended-cache-ttl-2025-04-11 in incoming Anthropic-Beta headers.
func ClaudeSubagentRequests1h(headers http.Header, body []byte) bool {
	if ClaudePayloadHas1hTTL(body) {
		return true
	}
	betas := strings.Join(HeaderValuesCaseInsensitive(headers, "Anthropic-Beta"), ",")
	return strings.Contains(betas, "extended-cache-ttl-2025-04-11")
}

// StripClaudeBillingTags removes cc_prev_req and cc_prompt_id from the billing header in body.
func StripClaudeBillingTags(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	if !StripClaudeBillingTagsDoc(doc) {
		return body
	}
	return doc.Bytes()
}

// StripClaudeBillingTagsDoc removes cc_prev_req and cc_prompt_id from the billing header in doc in place.
func StripClaudeBillingTagsDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	system := doc.Get("system")
	if !system.IsArray() || len(system.Array()) == 0 {
		return false
	}
	billingText := system.Array()[0].Get("text").String()
	if !strings.HasPrefix(billingText, "x-anthropic-billing-header:") {
		return false
	}
	cleaned := claudePrevReqBillingPattern.ReplaceAllString(billingText, "")
	cleaned = claudePromptIDBillingPattern.ReplaceAllString(cleaned, "")
	if cleaned != billingText {
		return doc.Set("system.0.text", cleaned) == nil
	}
	return false
}

// InjectClaudeBillingTags appends cc_prev_req and cc_prompt_id to the billing header in body if present.
func InjectClaudeBillingTags(body []byte, prevReq, promptID string) []byte {
	if len(body) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	if !InjectClaudeBillingTagsDoc(doc, prevReq, promptID) {
		return body
	}
	return doc.Bytes()
}

// InjectClaudeBillingTagsDoc appends cc_prev_req and cc_prompt_id to the billing header in doc in place.
func InjectClaudeBillingTagsDoc(doc *ojson.Doc, prevReq, promptID string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	system := doc.Get("system")
	if !system.IsArray() || len(system.Array()) == 0 {
		return false
	}
	billingText := system.Array()[0].Get("text").String()
	if !strings.HasPrefix(billingText, "x-anthropic-billing-header:") {
		return false
	}
	cleaned := claudePrevReqBillingPattern.ReplaceAllString(billingText, "")
	cleaned = claudePromptIDBillingPattern.ReplaceAllString(cleaned, "")
	cleaned = strings.TrimSpace(cleaned)
	if !strings.HasSuffix(cleaned, ";") {
		cleaned += ";"
	}
	if prevReq != "" {
		cleaned += " cc_prev_req=" + prevReq + ";"
	}
	if promptID != "" {
		cleaned += " cc_prompt_id=" + promptID + ";"
	}
	return doc.Set("system.0.text", cleaned) == nil
}

// IsValidClaudeCacheControl reports whether cc is a valid ephemeral
// cache_control JSON object.
func IsValidClaudeCacheControl(cc ojson.Result) bool {
	if !cc.Exists() || cc.Type == ojson.Null || !cc.IsObject() {
		return false
	}
	typ := cc.Get("type")
	return typ.Type == ojson.String && typ.String() == "ephemeral"
}

func extractClaudeBillingTagsFromText(billingText string) (prevReq, promptID string) {
	if billingText == "" || !strings.HasPrefix(billingText, "x-anthropic-billing-header:") {
		return "", ""
	}
	if idx := strings.Index(billingText, "cc_prev_req="); idx >= 0 {
		val := billingText[idx+len("cc_prev_req="):]
		if end := strings.IndexByte(val, ';'); end >= 0 {
			val = val[:end]
		}
		if claudeRequestIDPattern.MatchString(val) {
			prevReq = strings.Clone(val)
		}
	}
	if idx := strings.Index(billingText, "cc_prompt_id="); idx >= 0 {
		val := billingText[idx+len("cc_prompt_id="):]
		if end := strings.IndexByte(val, ';'); end >= 0 {
			val = val[:end]
		}
		if IsValidClaudePromptID(val) {
			promptID = strings.Clone(strings.ToLower(val))
		}
	}
	return prevReq, promptID
}

// ExtractClaudeBillingTags extracts existing cc_prev_req and cc_prompt_id values
// from a billing header in system text, if present.
func ExtractClaudeBillingTags(body []byte) (prevReq, promptID string) {
	system := ojson.GetBytesNoCopy(body, "system")
	var billingText string
	if system.IsArray() {
		system.ForEach(func(_, part ojson.Result) bool {
			billingText = part.Get("text").String()
			return false
		})
	} else if system.Type == ojson.String {
		billingText = system.String()
	}
	return extractClaudeBillingTagsFromText(billingText)
}

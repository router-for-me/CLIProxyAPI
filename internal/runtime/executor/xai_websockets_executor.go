// Package executor provides runtime execution capabilities for various AI service providers.
// This file implements an xAI executor that uses the Responses API WebSocket transport.
package executor

import (
	"bytes"
	"compress/flate"
	"container/list"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	xaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// XAIWebsocketsExecutor executes xAI Responses requests using a WebSocket transport.
type XAIWebsocketsExecutor struct {
	*XAIExecutor

	store   *codexWebsocketSessionStore
	idStore *xaiWebsocketIDStateStore
}

var globalXAIWebsocketSessionStore = &codexWebsocketSessionStore{
	sessions: make(map[string]*codexWebsocketSession),
}

const (
	defaultXAIWebsocketIDStateIdleTTL         = 24 * time.Hour
	defaultXAIWebsocketIDStateCleanupInterval = 10 * time.Minute
)

var (
	globalXAIWebsocketIDStates = &xaiWebsocketIDStateStore{
		sessions: make(map[string]*xaiWebsocketIDState),
	}
	globalXAIWebsocketIDStateCleanupOnce sync.Once
)

type xaiWebsocketIDStateStore struct {
	mu       sync.Mutex
	sessions map[string]*xaiWebsocketIDState
	order    *list.List // Front is most recently used; back is least recently used.
	idleTTL  time.Duration
	now      func() time.Time
}

type xaiWebsocketIDState struct {
	requestMu                        sync.Mutex
	mu                               sync.Mutex
	downstreamToUpstream             map[string]string
	sequence                         int
	transcriptInput                  []json.RawMessage
	replayCompactedTranscriptOnReset bool

	// Protected by the owning xaiWebsocketIDStateStore.mu.
	sessionID  string
	orderElem  *list.Element
	lastUsed   time.Time
	inFlight   int
	persistent bool
}

type xaiWebsocketRequestIDMapper struct {
	state                       *xaiWebsocketIDState
	downstreamPreviousID        string
	upstreamPreviousID          string
	upstreamResponseID          string
	downstreamResponseID        string
	replayedCompactedTranscript bool
}

func NewXAIWebsocketsExecutor(cfg *config.Config) *XAIWebsocketsExecutor {
	return &XAIWebsocketsExecutor{
		XAIExecutor: NewXAIExecutor(cfg),
		store:       globalXAIWebsocketSessionStore,
		idStore:     globalXAIWebsocketIDStates,
	}
}

func startXAIWebsocketIDStateCleanup() {
	go func() {
		ticker := time.NewTicker(defaultXAIWebsocketIDStateCleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			globalXAIWebsocketIDStates.evictExpired()
		}
	}()
}

func (s *xaiWebsocketIDStateStore) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *xaiWebsocketIDStateStore) effectiveIdleTTL() time.Duration {
	if s != nil && s.idleTTL > 0 {
		return s.idleTTL
	}
	return defaultXAIWebsocketIDStateIdleTTL
}

func (s *xaiWebsocketIDStateStore) ensureInitLocked() {
	if s.sessions == nil {
		s.sessions = make(map[string]*xaiWebsocketIDState)
	}
	if s.order == nil {
		s.order = list.New()
	}
}

func (s *xaiWebsocketIDStateStore) touchLocked(state *xaiWebsocketIDState, now time.Time) {
	state.lastUsed = now
	if state.orderElem != nil {
		s.order.MoveToFront(state.orderElem)
		return
	}
	state.orderElem = s.order.PushFront(state)
}

func (s *xaiWebsocketIDStateStore) removeStateLocked(sessionID string, state *xaiWebsocketIDState) {
	if state == nil {
		return
	}
	if current := s.sessions[sessionID]; current == state {
		delete(s.sessions, sessionID)
	}
	if state.orderElem != nil && s.order != nil {
		s.order.Remove(state.orderElem)
		state.orderElem = nil
	}
}

func (s *xaiWebsocketIDStateStore) evictExpiredLocked(now time.Time) {
	if s.order == nil || s.order.Len() == 0 {
		return
	}
	ttl := s.effectiveIdleTTL()
	for elem := s.order.Back(); elem != nil; {
		prev := elem.Prev()
		state, ok := elem.Value.(*xaiWebsocketIDState)
		if !ok || state == nil {
			s.order.Remove(elem)
			elem = prev
			continue
		}
		if !state.lastUsed.IsZero() && now.Sub(state.lastUsed) < ttl {
			break
		}
		if state.inFlight > 0 {
			elem = prev
			continue
		}
		s.removeStateLocked(state.sessionID, state)
		elem = prev
	}
}

func (s *xaiWebsocketIDStateStore) evictExpired() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.evictExpiredLocked(s.nowTime())
	s.mu.Unlock()
}

func (s *xaiWebsocketIDStateStore) getOrCreateLocked(sessionID string, now time.Time) *xaiWebsocketIDState {
	s.ensureInitLocked()
	s.evictExpiredLocked(now)
	if state := s.sessions[sessionID]; state != nil {
		if state.sessionID == "" {
			state.sessionID = sessionID
		}
		if state.inFlight == 0 && !state.lastUsed.IsZero() && now.Sub(state.lastUsed) >= s.effectiveIdleTTL() {
			s.removeStateLocked(sessionID, state)
		} else {
			s.touchLocked(state, now)
			return state
		}
	}
	state := &xaiWebsocketIDState{
		sessionID:            sessionID,
		downstreamToUpstream: make(map[string]string),
	}
	s.sessions[sessionID] = state
	s.touchLocked(state, now)
	return state
}

func getXAIWebsocketIDState(store *xaiWebsocketIDStateStore, sessionID string) *xaiWebsocketIDState {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || store == nil {
		return nil
	}
	if store == globalXAIWebsocketIDStates {
		globalXAIWebsocketIDStateCleanupOnce.Do(startXAIWebsocketIDStateCleanup)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.getOrCreateLocked(sessionID, store.nowTime())
}

func acquireXAIWebsocketIDState(store *xaiWebsocketIDStateStore, sessionID string, persistent bool) *xaiWebsocketIDState {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || store == nil {
		return nil
	}
	if store == globalXAIWebsocketIDStates {
		globalXAIWebsocketIDStateCleanupOnce.Do(startXAIWebsocketIDStateCleanup)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	state := store.getOrCreateLocked(sessionID, store.nowTime())
	state.inFlight++
	if persistent {
		state.persistent = true
	}
	return state
}

func releaseXAIWebsocketIDState(store *xaiWebsocketIDStateStore, sessionID string, state *xaiWebsocketIDState, deleteIfIdle bool) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || store == nil || state == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	now := store.nowTime()
	if state.inFlight > 0 {
		state.inFlight--
	}
	if current := store.sessions[sessionID]; current == state {
		if deleteIfIdle && !state.persistent && state.inFlight == 0 {
			store.removeStateLocked(sessionID, state)
		} else {
			store.ensureInitLocked()
			store.touchLocked(state, now)
		}
	}
	store.evictExpiredLocked(now)
}

func deleteXAIWebsocketIDState(store *xaiWebsocketIDStateStore, sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || store == nil {
		return
	}
	store.mu.Lock()
	if state := store.sessions[sessionID]; state != nil {
		store.removeStateLocked(sessionID, state)
	}
	store.mu.Unlock()
}

func clearXAIWebsocketIDStates(store *xaiWebsocketIDStateStore) {
	if store == nil {
		return
	}
	store.mu.Lock()
	for sessionID, state := range store.sessions {
		delete(store.sessions, sessionID)
		if state != nil {
			state.orderElem = nil
		}
	}
	if store.order != nil {
		store.order.Init()
	}
	store.mu.Unlock()
}

func newXAIWebsocketRequestIDMapper(store *xaiWebsocketIDStateStore, sessionID string, downstreamRequest []byte) *xaiWebsocketRequestIDMapper {
	return newXAIWebsocketRequestIDMapperForState(getXAIWebsocketIDState(store, sessionID), downstreamRequest)
}

func newXAIWebsocketRequestIDMapperForState(state *xaiWebsocketIDState, downstreamRequest []byte) *xaiWebsocketRequestIDMapper {
	if state == nil {
		return nil
	}
	downstreamPreviousID := strings.TrimSpace(ojson.GetBytesNoCopy(downstreamRequest, "previous_response_id").String())
	upstreamPreviousID := downstreamPreviousID
	if downstreamPreviousID != "" {
		upstreamPreviousID = state.upstreamIDForDownstream(downstreamPreviousID)
	}
	return &xaiWebsocketRequestIDMapper{
		state:                state,
		downstreamPreviousID: downstreamPreviousID,
		upstreamPreviousID:   upstreamPreviousID,
	}
}

func (s *xaiWebsocketIDState) upstreamIDForDownstream(downstreamID string) string {
	downstreamID = strings.TrimSpace(downstreamID)
	if s == nil || downstreamID == "" {
		return downstreamID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if upstreamID, ok := s.downstreamToUpstream[downstreamID]; ok {
		return strings.TrimSpace(upstreamID)
	}
	return downstreamID
}

func (s *xaiWebsocketIDState) mapDownstreamToUpstream(downstreamID string, upstreamID string) {
	downstreamID = strings.TrimSpace(downstreamID)
	if s == nil || downstreamID == "" {
		return
	}
	s.mu.Lock()
	if s.downstreamToUpstream == nil {
		s.downstreamToUpstream = make(map[string]string)
	}
	s.downstreamToUpstream[downstreamID] = strings.TrimSpace(upstreamID)
	s.mu.Unlock()
}

func (s *xaiWebsocketIDState) snapshotTranscriptInput() []byte {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.transcriptInput) == 0 {
		return nil
	}
	return xaiMarshalRawMessages(s.transcriptInput)
}

func (s *xaiWebsocketIDState) prependTranscriptInput(payload []byte) []byte {
	if s == nil || len(payload) == 0 {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !s.prependTranscriptInputDoc(doc) {
		return payload
	}
	return doc.Bytes()
}

func (s *xaiWebsocketIDState) prependTranscriptInputDoc(doc *ojson.Doc) bool {
	if s == nil || doc == nil {
		return false
	}
	s.mu.Lock()
	prefix := make([]json.RawMessage, 0, len(s.transcriptInput))
	for _, item := range s.transcriptInput {
		prefix = append(prefix, bytes.Clone(item))
	}
	s.mu.Unlock()
	if len(prefix) == 0 {
		return false
	}
	current := xaiJSONRawMessages(doc.Get("input"))
	merged := append(prefix, current...)
	return doc.SetRawBytes("input", xaiMarshalRawMessages(merged)) == nil
}

func (s *xaiWebsocketIDState) recordTranscriptTurn(inputSnapshot []json.RawMessage, completedPayload []byte, reset bool) {
	if s == nil || len(completedPayload) == 0 {
		return
	}
	inputItems := make([]json.RawMessage, 0, len(inputSnapshot))
	for _, item := range inputSnapshot {
		inputItems = append(inputItems, bytes.Clone(item))
	}
	outputItems := xaiJSONRawMessages(ojson.GetBytesNoCopy(completedPayload, "response.output"))

	s.mu.Lock()
	defer s.mu.Unlock()
	if reset {
		s.transcriptInput = nil
		s.replayCompactedTranscriptOnReset = false
	}
	if len(inputItems) == 0 && len(outputItems) == 0 {
		return
	}
	s.transcriptInput = append(s.transcriptInput, inputItems...)
	s.transcriptInput = append(s.transcriptInput, outputItems...)
}

func (s *xaiWebsocketIDState) replaceTranscriptWithItems(items ...[]byte) {
	if s == nil {
		return
	}
	next := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		item = bytes.TrimSpace(item)
		if len(item) == 0 || !json.Valid(item) {
			continue
		}
		next = append(next, bytes.Clone(item))
	}
	s.mu.Lock()
	s.transcriptInput = next
	s.replayCompactedTranscriptOnReset = len(next) > 0
	s.mu.Unlock()
}

func (s *xaiWebsocketIDState) prependCompactedTranscriptOnReset(payload []byte) ([]byte, bool) {
	if s == nil || len(payload) == 0 {
		return payload, false
	}
	doc := ojson.NewDoc(payload)
	if !s.prependCompactedTranscriptOnResetDoc(doc) {
		return payload, false
	}
	return doc.Bytes(), true
}

func (s *xaiWebsocketIDState) prependCompactedTranscriptOnResetDoc(doc *ojson.Doc) bool {
	if s == nil || doc == nil {
		return false
	}
	s.mu.Lock()
	if !s.replayCompactedTranscriptOnReset || len(s.transcriptInput) == 0 {
		s.mu.Unlock()
		return false
	}
	prefix := make([]json.RawMessage, 0, len(s.transcriptInput))
	for _, item := range s.transcriptInput {
		prefix = append(prefix, bytes.Clone(item))
	}
	s.mu.Unlock()

	current := xaiJSONRawMessages(doc.Get("input"))
	merged := append(prefix, current...)
	return doc.SetRawBytes("input", xaiMarshalRawMessages(merged)) == nil
}

func xaiJSONRawMessages(result ojson.Result) []json.RawMessage {
	if !result.Exists() || !result.IsArray() {
		return nil
	}
	items := result.Array()
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		raw := bytes.TrimSpace([]byte(item.Raw))
		if len(raw) == 0 || !json.Valid(raw) {
			continue
		}
		out = append(out, bytes.Clone(raw))
	}
	return out
}

func xaiMarshalRawMessages(items []json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(bytes.TrimSpace(item))
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func (m *xaiWebsocketRequestIDMapper) upstreamRequestPayload(payload []byte) []byte {
	if m == nil || len(payload) == 0 {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !m.upstreamRequestPayloadDoc(doc) {
		return payload
	}
	return doc.Bytes()
}

func (m *xaiWebsocketRequestIDMapper) upstreamRequestPayloadDoc(doc *ojson.Doc) bool {
	if m == nil || doc == nil {
		return false
	}
	if m.downstreamPreviousID == m.upstreamPreviousID {
		requestType := strings.TrimSpace(doc.Get("type").String())
		if m.downstreamPreviousID == "" && requestType == "response.append" && m.state != nil {
			replayed := m.state.prependCompactedTranscriptOnResetDoc(doc)
			m.replayedCompactedTranscript = replayed
			return replayed
		}
		return false
	}
	if m.upstreamPreviousID == "" {
		if errDelete := doc.Delete("previous_response_id"); errDelete == nil {
			if m.downstreamPreviousID != "" && m.state != nil {
				m.state.prependTranscriptInputDoc(doc)
				m.replayedCompactedTranscript = true
			}
			return true
		}
		return false
	}
	return doc.Set("previous_response_id", m.upstreamPreviousID) == nil
}

func (m *xaiWebsocketRequestIDMapper) downstreamResponsePayload(payload []byte) []byte {
	if m == nil || len(payload) == 0 {
		return payload
	}
	upstreamResponseID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "response.id").String())
	downstreamResponseID := m.downstreamIDForUpstreamResponse(upstreamResponseID)
	if downstreamResponseID == "" {
		return payload
	}
	return rewriteXAIWebsocketDownstreamIDs(payload, m.upstreamResponseID, downstreamResponseID, m.upstreamPreviousID, m.downstreamPreviousID)
}

func (m *xaiWebsocketRequestIDMapper) downstreamIDForUpstreamResponse(upstreamResponseID string) string {
	upstreamResponseID = strings.TrimSpace(upstreamResponseID)
	if m == nil || m.state == nil {
		return upstreamResponseID
	}
	if m.upstreamResponseID != "" {
		return m.downstreamResponseID
	}
	if upstreamResponseID == "" {
		return ""
	}

	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	m.upstreamResponseID = upstreamResponseID
	m.downstreamResponseID = upstreamResponseID
	if m.state.downstreamToUpstream == nil {
		m.state.downstreamToUpstream = make(map[string]string)
	}
	_, upstreamResponseIDSeen := m.state.downstreamToUpstream[upstreamResponseID]
	if (m.downstreamPreviousID != "" && m.upstreamPreviousID != "" && upstreamResponseID == m.upstreamPreviousID) || upstreamResponseIDSeen {
		m.state.sequence++
		m.downstreamResponseID = fmt.Sprintf("%s-xai-%d", upstreamResponseID, m.state.sequence)
	}
	m.state.downstreamToUpstream[upstreamResponseID] = upstreamResponseID
	m.state.downstreamToUpstream[m.downstreamResponseID] = upstreamResponseID
	return m.downstreamResponseID
}

func rewriteXAIWebsocketDownstreamIDs(payload []byte, upstreamResponseID string, downstreamResponseID string, upstreamPreviousID string, downstreamPreviousID string) []byte {
	upstreamResponseID = strings.TrimSpace(upstreamResponseID)
	downstreamResponseID = strings.TrimSpace(downstreamResponseID)
	upstreamPreviousID = strings.TrimSpace(upstreamPreviousID)
	downstreamPreviousID = strings.TrimSpace(downstreamPreviousID)
	if len(payload) == 0 || (upstreamResponseID == downstreamResponseID && upstreamPreviousID == downstreamPreviousID) {
		return payload
	}

	var value any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if errDecode := decoder.Decode(&value); errDecode != nil {
		return payload
	}
	if !rewriteXAIWebsocketDownstreamIDValue(value, upstreamResponseID, downstreamResponseID, upstreamPreviousID, downstreamPreviousID, "") {
		return payload
	}
	out, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return payload
	}
	return out
}

func rewriteXAIWebsocketDownstreamIDValue(value any, upstreamResponseID string, downstreamResponseID string, upstreamPreviousID string, downstreamPreviousID string, key string) bool {
	switch typed := value.(type) {
	case map[string]any:
		changed := false
		for childKey, childValue := range typed {
			if childString, ok := childValue.(string); ok {
				replaced := rewriteXAIWebsocketDownstreamIDString(childString, childKey, upstreamResponseID, downstreamResponseID, upstreamPreviousID, downstreamPreviousID)
				if replaced != childString {
					typed[childKey] = replaced
					changed = true
				}
				continue
			}
			if rewriteXAIWebsocketDownstreamIDValue(childValue, upstreamResponseID, downstreamResponseID, upstreamPreviousID, downstreamPreviousID, childKey) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for i := range typed {
			if rewriteXAIWebsocketDownstreamIDValue(typed[i], upstreamResponseID, downstreamResponseID, upstreamPreviousID, downstreamPreviousID, key) {
				changed = true
			}
		}
		return changed
	default:
		return false
	}
}

func rewriteXAIWebsocketDownstreamIDString(value string, key string, upstreamResponseID string, downstreamResponseID string, upstreamPreviousID string, downstreamPreviousID string) string {
	switch key {
	case "id", "item_id":
		if upstreamResponseID != "" && downstreamResponseID != "" && downstreamResponseID != upstreamResponseID && strings.Contains(value, upstreamResponseID) {
			return strings.ReplaceAll(value, upstreamResponseID, downstreamResponseID)
		}
	case "previous_response_id":
		if upstreamPreviousID != "" && downstreamPreviousID != "" && value == upstreamPreviousID {
			return downstreamPreviousID
		}
	}
	return value
}

func (e *XAIWebsocketsExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e == nil || e.XAIExecutor == nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("xai websockets executor: executor is nil")
	}
	return e.XAIExecutor.Execute(ctx, auth, req, opts)
}

func (e *XAIWebsocketsExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if e == nil || e.XAIExecutor == nil {
		return nil, fmt.Errorf("xai websockets executor: executor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}
	executionSessionID := executionSessionIDFromOptions(opts)
	explicitSessionID := explicitXAIExecutionSessionID(req, opts)
	reusableIDState := explicitSessionID != ""
	stateSessionID := explicitSessionID
	if stateSessionID == "" {
		stateSessionID = xaiExecutionSessionID(req, opts)
	}
	idStore := e.idStateStore()
	var state *xaiWebsocketIDState
	stateTransferred := false
	stateRequestLocked := false
	if executionSessionID == "" {
		state = acquireXAIWebsocketIDState(idStore, stateSessionID, reusableIDState)
		if state != nil {
			state.requestMu.Lock()
			stateRequestLocked = true
		}
	}
	releaseState := func() {
		if stateRequestLocked {
			state.requestMu.Unlock()
			stateRequestLocked = false
		}
		if state != nil {
			releaseXAIWebsocketIDState(idStore, stateSessionID, state, !reusableIDState)
			state = nil
		}
	}
	defer func() {
		if !stateTransferred {
			releaseState()
		}
	}()
	if xaiInputHasItemType(req.Payload, "compaction_trigger") {
		if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
			return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
		if executionSessionID != "" {
			var sess *codexWebsocketSession
			sess, state = e.acquireSessionAndIDState(executionSessionID)
			if sess != nil {
				sess.reqMu.Lock()
				defer sess.reqMu.Unlock()
			}
		}
		idMapper := newXAIWebsocketRequestIDMapperForState(state, req.Payload)
		return e.executeCompactionTriggerFromWebsocketContext(ctx, auth, req, opts, idMapper)
	}

	// Keep websocket on the official API base URL (or an explicit non-default
	// base_url). Do not reuse xaiChatBaseURL: cli-chat-proxy only accepts HTTP
	// POST and returns 405 for websocket upgrades.
	token, baseURL := xaiCreds(auth)
	if baseURL == "" {
		baseURL = xaiauth.DefaultAPIBaseURL
	}

	prepared, err := e.prepareResponsesWebsocketRequestDoc(ctx, req, opts)
	if err != nil {
		return nil, err
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, prepared.baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)

	httpURL := strings.TrimSuffix(baseURL, "/") + "/responses"
	wsURL, err := buildXAIResponsesWebsocketURL(httpURL)
	if err != nil {
		return nil, err
	}

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}

	var sess *codexWebsocketSession
	isEphemeralSession := false
	if executionSessionID != "" {
		sess, state = e.acquireSessionAndIDState(executionSessionID)
		if sess != nil {
			sess.reqMu.Lock()
		}
	} else {
		isEphemeralSession = true
		sess = newEphemeralCodexWebsocketSession()
	}
	streamSessionLocked := sess != nil && !isEphemeralSession
	unlockStreamSession := func() {
		if sess != nil && streamSessionLocked {
			sess.reqMu.Unlock()
			streamSessionLocked = false
		}
	}
	idMapper := newXAIWebsocketRequestIDMapperForState(state, req.Payload)
	sessCfg := sess.effectiveConfig(authID, e.cfg)
	doc := prepared.ensureDoc()
	if idMapper != nil {
		if websocketSessionTargetChanged(sess, authID, wsURL, executionProxyURL(ctx, sessCfg, auth)) {
			idMapper.upstreamPreviousID = ""
		}
		idMapper.upstreamRequestPayloadDoc(doc)
	}
	sanitizeXAIInputEncryptedContentForBaseURLDoc(doc, baseURL)
	wsHeaders := applyXAIWebsocketHeaders(ctx, http.Header{}, auth, token, prepared.sessionID, opts.Headers)
	normalizeXAIWebsocketRequestDoc(doc)
	// Keep provider-normalized input independent of payload mutations and transport retries.
	transcriptInput := xaiJSONRawMessages(doc.Get("input"))
	helps.FinalizePayloadDoc(helps.WithPayloadFinalizer(ctx, prepared.finalizePayload), doc)
	wsReqBody := buildXAIWebsocketRequestBodyDoc(doc)
	reporter.SetTranslatedReasoningEffort(wsReqBody, e.Identifier())
	requestType := strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "type").String())
	transcriptReset := strings.TrimSpace(ojson.GetBytesNoCopy(wsReqBody, "previous_response_id").String()) == "" &&
		(requestType != "response.append" || (idMapper != nil && idMapper.replayedCompactedTranscript))
	warmupRequest := xaiWebsocketGenerateFalse(wsReqBody)

	wsReqLog := helps.UpstreamRequestLog{
		URL:       wsURL,
		Method:    "WEBSOCKET",
		Headers:   wsHeaders.Clone(),
		Body:      wsReqBody,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	}
	helps.RecordAPIWebsocketRequest(ctx, e.cfg, wsReqLog)
	logXAIWebsocketRequest(executionSessionID, authID, wsURL, wsReqBody)

	var conn *websocket.Conn
	var closer *websocketConnectionCloser
	var respHS *http.Response
	var errDial error
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
		conn, closer = existingWebsocketSessionConn(sess, authID, wsURL, executionProxyURL(ctx, sessCfg, auth))
		if conn == nil {
			unlockStreamSession()
			return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
	} else {
		conn, closer, respHS, errDial = e.ensureUpstreamConn(ctx, auth, sess, authID, wsURL, wsHeaders)
	}
	var upstreamHeaders http.Header
	if respHS != nil {
		upstreamHeaders = respHS.Header.Clone()
	}
	if errDial != nil {
		reporter.Upstream.ObserveWebsocket(wsURL)
		bodyErr := recordWebsocketDialFailure(ctx, e.cfg, wsReqLog, respHS, errDial)
		if respHS != nil && respHS.StatusCode > 0 {
			unlockStreamSession()
			return nil, xaiStatusErr(respHS.StatusCode, bodyErr)
		}
		unlockStreamSession()
		return nil, errDial
	}
	if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
		unlockStreamSession()
		closeWebsocketAfterBindFailure(sess, conn, closer)
		return nil, errBind
	}
	recordAPIWebsocketHandshake(ctx, e.cfg, respHS)
	reporter.StartResponseTTFT()

	if sess == nil {
		logXAIWebsocketConnected(executionSessionID, authID, wsURL)
	}

	var readCh chan codexWebsocketRead
	if sess != nil {
		readCh = sess.activate(conn)
	}

	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	reporter.Upstream.ObserveWebsocket(wsURL)
	if errSend := writeWebsocketPayloadMessage("xai", sess, conn, wsReqBody); errSend != nil {
		errSend = mapXAIWebsocketWriteError(sess, conn, errSend)
		helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
		if sess != nil && !isEphemeralSession {
			if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "send_error", errSend)
				sess.clearActive(conn, readCh)
				sess.reqMu.Unlock()
				if !shouldRetryXAIWebsocketSend(errSend) {
					return nil, errSend
				}
				return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
			}
			e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
			if !shouldRetryXAIWebsocketSend(errSend) {
				sess.clearActive(conn, readCh)
				sess.reqMu.Unlock()
				return nil, errSend
			}
			connRetry, closerRetry, respHSRetry, errDialRetry := e.ensureUpstreamConn(ctx, auth, sess, authID, wsURL, wsHeaders)
			if errDialRetry != nil || connRetry == nil {
				bodyErrRetry := recordWebsocketDialRetryFailure(ctx, e.cfg, wsReqLog, respHSRetry, errDialRetry)
				sess.clearActive(conn, readCh)
				sess.reqMu.Unlock()
				if respHSRetry != nil && respHSRetry.StatusCode > 0 {
					return nil, xaiStatusErr(respHSRetry.StatusCode, bodyErrRetry)
				}
				return nil, errDialRetry
			}
			previousConn, previousReadCh := conn, readCh
			conn = connRetry
			closer = closerRetry
			if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
				clearRetryActiveState(sess, previousConn, previousReadCh)
				sess.reqMu.Unlock()
				closeWebsocketAfterBindFailure(sess, conn, closer)
				return nil, errBind
			}
			readCh = sess.activate(conn)
			// Transport retries reuse the exact final frame.
			wsReqBodyRetry := wsReqBody
			helps.RecordAPIWebsocketRequest(ctx, e.cfg, helps.UpstreamRequestLog{
				URL:       wsURL,
				Method:    "WEBSOCKET",
				Headers:   wsHeaders.Clone(),
				Body:      wsReqBodyRetry,
				Provider:  e.Identifier(),
				AuthID:    authID,
				AuthLabel: authLabel,
				AuthType:  authType,
				AuthValue: authValue,
			})
			logXAIWebsocketRequest(executionSessionID, authID, wsURL, wsReqBodyRetry)
			recordAPIWebsocketHandshake(ctx, e.cfg, respHSRetry)
			reporter.StartResponseTTFT()
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
			if errSendRetry := writeWebsocketPayloadMessage("xai", sess, conn, wsReqBodyRetry); errSendRetry != nil {
				errSendRetry = mapXAIWebsocketWriteError(sess, connRetry, errSendRetry)
				helps.RecordAPIWebsocketError(ctx, e.cfg, "send_retry", errSendRetry)
				e.invalidateUpstreamConn(sess, connRetry, "send_error", errSendRetry)
				sess.clearActive(conn, readCh)
				sess.reqMu.Unlock()
				return nil, errSendRetry
			}
			wsReqBody = wsReqBodyRetry
		} else {
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
				sess.clearActive(conn, readCh)
				if isEphemeralSession {
					closeXAIWebsocketSession(sess, "send_error")
				}
			} else {
				logXAIWebsocketDisconnected(executionSessionID, authID, wsURL, "send_error", errSend)
				if errClose := closer.Close(); errClose != nil {
					log.Errorf("xai websockets executor: close websocket error: %v", errClose)
				}
			}
			return nil, errSend
		}
	}

	out := make(chan cliproxyexecutor.StreamChunk)
	stateTransferred = true
	go func() {
		terminateReason := "completed"
		var terminateErr error

		defer close(out)
		defer releaseState()
		defer func() {
			if sess != nil {
				sess.clearActive(conn, readCh)
				unlockStreamSession()
				if isEphemeralSession {
					closeXAIWebsocketSession(sess, terminateReason)
				}
				return
			}
			logXAIWebsocketDisconnected(executionSessionID, authID, wsURL, terminateReason, terminateErr)
			if errClose := closer.Close(); errClose != nil {
				log.Errorf("xai websockets executor: close websocket error: %v", errClose)
			}
		}()

		send := func(chunk cliproxyexecutor.StreamChunk) bool {
			if ctx == nil {
				out <- chunk
				return true
			}
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}

		var streamUsage helps.StreamUsageBuffer
		defer streamUsage.Publish(ctx, reporter)

		// Validation ends the upstream attempt before downstream delivery or session reuse.
		invalidatePatchAttempt := func() {
			terminateReason = "invalid_tool_arguments"
			terminateErr = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
			if sess != nil {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, terminateReason, terminateErr)
			}
			reporter.PublishFailure(ctx, terminateErr)
		}

		claudeInputTokens := helps.NewClaudeInputTokenState(prepared.from, prepared.to, prepared.responseFormat, prepared.originalPayload)
		var param any
		outputItemsByIndex := make(map[int64][]byte)
		var outputItemsFallback [][]byte
		responseFilter := newXAIInternalXSearchResponseFilter(prepared.filterInternalXSearch, prepared.clientDeclaredTools)
		namespaceRestorer := newXAINamespaceRestorer(prepared.namespaceTools)
		recordedTranscript := false
		for {
			if ctx != nil && ctx.Err() != nil {
				terminateReason = "context_done"
				terminateErr = ctx.Err()
				_ = send(cliproxyexecutor.StreamChunk{Err: ctx.Err()})
				return
			}
			msgType, payload, errRead := readXAIWebsocketMessage(ctx, sess, conn, readCh)
			if errRead != nil {
				if sess != nil && ctx != nil && ctx.Err() != nil {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					_ = send(cliproxyexecutor.StreamChunk{Err: ctx.Err()})
					return
				}
				if ctx == nil || ctx.Err() == nil {
					if errFinish := prepared.applyPatch.Finish(); errFinish != nil {
						events, errBridge := prepared.applyPatch.Bridge.Fail(errFinish)
						errBridge = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
						invalidatePatchAttempt()
						for _, event := range events {
							if cliproxyexecutor.DownstreamWebsocket(ctx) {
								_ = send(cliproxyexecutor.StreamChunk{Payload: event})
							} else {
								_ = send(cliproxyexecutor.StreamChunk{Payload: encodeCodexWebsocketAsSSE(event)})
							}
						}
						_ = send(cliproxyexecutor.StreamChunk{Err: errBridge})
						return
					}
				}
				mappedErr := mapXAIWebsocketReadError(errRead)
				terminateReason = "read_error"
				terminateErr = mappedErr
				helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
				if !streamUsage.PublishFailure(ctx, reporter, mappedErr) {
					reporter.PublishFailure(ctx, mappedErr)
				}
				_ = send(cliproxyexecutor.StreamChunk{Err: mappedErr})
				return
			}
			if msgType != websocket.TextMessage {
				if msgType == websocket.BinaryMessage {
					errBinary := fmt.Errorf("xai websockets executor: unexpected binary message")
					terminateReason = "unexpected_binary"
					terminateErr = errBinary
					helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", errBinary)
					reporter.PublishFailure(ctx, errBinary)
					if sess != nil {
						e.invalidateUpstreamConn(sess, conn, "unexpected_binary", errBinary)
					}
					_ = send(cliproxyexecutor.StreamChunk{Err: errBinary})
					return
				}
				continue
			}

			payload = bytes.TrimSpace(payload)
			if len(payload) == 0 {
				continue
			}
			reporter.MarkFirstResponseByte()
			helps.AppendAPIWebsocketResponse(ctx, e.cfg, payload)
			helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)

			if wsErr, ok := parseXAIWebsocketError(payload); ok {
				if strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String()), "response.failed") {
					streamUsage.ObserveResponsesStream(payload)
				}
				terminateReason = "upstream_error"
				terminateErr = wsErr
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
				if !streamUsage.PublishFailure(ctx, reporter, wsErr) {
					reporter.PublishFailure(ctx, wsErr)
				}
				if sess != nil {
					e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "upstream_error", wsErr)
				}
				_ = send(cliproxyexecutor.StreamChunk{Err: wsErr})
				return
			}

			for _, payload := range xaiNormalizeReasoningSummaryDataEvents(payload) {
				if rawEventType := ojson.GetBytesNoCopy(payload, "type").String(); rawEventType == "response.output_item.done" || rawEventType == "response.completed" || rawEventType == "response.incomplete" || rawEventType == "response.done" || rawEventType == "response.failed" {
					streamUsage.ObserveResponsesStream(payload)
				}
				prepared.applyPatch.RememberDispatcherEvent(payload)
				payload = namespaceRestorer.restore(payload)
				if prepared.webSearchAlias != "" {
					payload = restoreXAIClientWebSearchName(payload, prepared.webSearchAlias)
				}
				payload = responseFilter.apply(payload)
				if len(payload) == 0 {
					continue
				}
				events, errBridge := prepared.applyPatch.Transform(payload)
				if errBridge != nil {
					errBridge = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
					invalidatePatchAttempt()
					for _, event := range events {
						if cliproxyexecutor.DownstreamWebsocket(ctx) {
							_ = send(cliproxyexecutor.StreamChunk{Payload: event})
						} else {
							_ = send(cliproxyexecutor.StreamChunk{Payload: encodeCodexWebsocketAsSSE(event)})
						}
					}
					reporter.PublishFailure(ctx, errBridge)
					_ = send(cliproxyexecutor.StreamChunk{Err: errBridge})
					return
				}
				for _, payload := range events {
					rawEventPayload := payload
					eventType := ojson.GetBytesNoCopy(payload, "type").String()
					patchTerminal := prepared.applyPatch.Active() && (eventType == "response.incomplete" || eventType == "response.failed")
					isTerminalEvent := eventType == "response.completed" || eventType == "response.done" || eventType == "response.failed" || eventType == "error" || patchTerminal
					finishResponseFailed := func() {
						failErr := xaiResponseFailedError(rawEventPayload)
						terminateReason = "upstream_error"
						terminateErr = failErr
						helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", failErr)
						if !streamUsage.PublishFailure(ctx, reporter, failErr) {
							reporter.PublishFailure(ctx, failErr)
						}
						if sess != nil {
							e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "upstream_error", failErr)
						}
						_ = send(cliproxyexecutor.StreamChunk{Err: failErr})
					}
					reporter.ObserveResponseModel(payload)
					warmupCompletedPayload := []byte(nil)
					switch eventType {
					case "response.created":
						if warmupRequest {
							warmupCompletedPayload = buildXAIWebsocketWarmupCompletedPayload(payload)
							if idMapper != nil && idMapper.state != nil && !recordedTranscript {
								idMapper.state.recordTranscriptTurn(transcriptInput, warmupCompletedPayload, transcriptReset)
								recordedTranscript = true
							}
							logXAIWebsocketWarmupCompleted(executionSessionID, authID, wsURL, payload)
						}
					case "response.output_item.done":
						xaiCollectOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
					case "response.completed":
						logXAIWebsocketTerminalResponse(executionSessionID, authID, wsURL, eventType, payload)
						payload = xaiPatchCompletedOutput(payload, outputItemsByIndex, outputItemsFallback)
						payload = xaiNormalizeReasoningSummaryData(payload)
						cacheXAIReasoningReplayFromCompleted(ctx, prepared.replayScope, payload)
						if !warmupRequest && idMapper != nil && idMapper.state != nil && !recordedTranscript {
							idMapper.state.recordTranscriptTurn(transcriptInput, payload, transcriptReset)
							recordedTranscript = true
						}
					case "response.done":
						logXAIWebsocketTerminalResponse(executionSessionID, authID, wsURL, eventType, payload)
						if !warmupRequest && idMapper != nil && idMapper.state != nil && !recordedTranscript {
							idMapper.state.recordTranscriptTurn(transcriptInput, payload, transcriptReset)
							recordedTranscript = true
						}
					}

					if cliproxyexecutor.DownstreamWebsocket(ctx) {
						downstreamPayload := helps.EnsureResponsesUsageDetails(payload)
						downstreamWarmupCompletedPayload := helps.EnsureResponsesUsageDetails(warmupCompletedPayload)
						if idMapper != nil {
							downstreamPayload = idMapper.downstreamResponsePayload(downstreamPayload)
							if len(warmupCompletedPayload) > 0 {
								downstreamWarmupCompletedPayload = idMapper.downstreamResponsePayload(downstreamWarmupCompletedPayload)
							}
						}
						if !send(cliproxyexecutor.StreamChunk{Payload: downstreamPayload}) {
							terminateReason = "context_done"
							terminateErr = ctx.Err()
							return
						}
						if len(downstreamWarmupCompletedPayload) > 0 {
							if !send(cliproxyexecutor.StreamChunk{Payload: downstreamWarmupCompletedPayload}) {
								terminateReason = "context_done"
								terminateErr = ctx.Err()
								return
							}
							return
						}
						if eventType == "response.failed" {
							finishResponseFailed()
							return
						}
						if isTerminalEvent {
							return
						}
						continue
					}

					payload = normalizeCodexWebsocketCompletion(payload)
					line := encodeCodexWebsocketAsSSE(payload)
					chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, prepared.to, prepared.responseFormat, req.Model, prepared.originalPayload, wsReqBody, line, &param, claudeInputTokens)
					if helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
						invalidatePatchAttempt()
					}
					for i := range chunks {
						if !send(cliproxyexecutor.StreamChunk{Payload: chunks[i]}) {
							terminateReason = "context_done"
							terminateErr = ctx.Err()
							return
						}
					}
					if helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
						terminateReason = "invalid_tool_arguments"
						terminateErr = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
						return
					}
					if len(warmupCompletedPayload) > 0 {
						line = encodeCodexWebsocketAsSSE(warmupCompletedPayload)
						chunks = helps.TranslateStreamWithClaudeInputTokens(ctx, prepared.to, prepared.responseFormat, req.Model, prepared.originalPayload, wsReqBody, line, &param, claudeInputTokens)
						if helps.RecordApplyPatchStreamFailure(ctx, param, reporter, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}) {
							invalidatePatchAttempt()
						}
						for i := range chunks {
							if !send(cliproxyexecutor.StreamChunk{Payload: chunks[i]}) {
								terminateReason = "context_done"
								terminateErr = ctx.Err()
								return
							}
						}
						helps.StopApplyPatchStream(ctx, param, reporter, out, statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage})
						return
					}
					if eventType == "response.failed" {
						finishResponseFailed()
						return
					}
					if eventType == "response.completed" || eventType == "response.done" || patchTerminal {
						return
					}
				}
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: out}, nil
}

func (e *XAIWebsocketsExecutor) executeCompactionTriggerFromWebsocketContext(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, idMapper *xaiWebsocketRequestIDMapper) (*cliproxyexecutor.StreamResult, error) {
	if idMapper == nil || idMapper.state == nil {
		return nil, statusErr{code: http.StatusBadRequest, msg: "xai websocket compaction context is unavailable"}
	}
	transcriptInput := idMapper.state.snapshotTranscriptInput()
	var compactPayload []byte
	var inputItemsCount int
	keepPreviousResponseID := false
	if len(transcriptInput) > 0 {
		var errBuild error
		compactPayload, errBuild = buildXAIWebsocketCompactionPayload(req.Payload, transcriptInput)
		if errBuild != nil {
			return nil, errBuild
		}
		inputItemsCount = len(util.ParseGJSONBytesNoCopy(transcriptInput).Array())
	} else {
		filteredPayload := xaiRemoveInputItemsByType(req.Payload, "compaction_trigger")
		payloadInput := ojson.GetBytesNoCopy(filteredPayload, "input")
		if payloadInput.IsArray() && len(payloadInput.Array()) > 0 {
			var errBuild error
			compactPayload, errBuild = buildXAIWebsocketCompactionPayload(filteredPayload, []byte(payloadInput.Raw))
			if errBuild != nil {
				return nil, errBuild
			}
			inputItemsCount = len(payloadInput.Array())
		} else {
			prevID := idMapper.upstreamPreviousID
			if prevID == "" {
				prevID = strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String())
			}
			if prevID != "" {
				keepPreviousResponseID = true
				compactDoc := ojson.NewDoc(req.Payload)
				xaiRemoveInputItemsByTypeDoc(compactDoc, "compaction_trigger")
				_ = compactDoc.Set("previous_response_id", prevID)
				compactPayload = compactDoc.Bytes()
			} else {
				return nil, statusErr{code: http.StatusBadRequest, msg: "xai websocket compaction context is empty"}
			}
		}
	}
	authID := ""
	if auth != nil {
		authID = auth.ID
	}
	log.Infof(
		"xai websockets: compact fallback session=%s auth=%s input_items=%d keep_previous_response_id=%t",
		xaiExecutionSessionID(req, opts),
		strings.TrimSpace(authID),
		inputItemsCount,
		keepPreviousResponseID,
	)
	compactReq := req
	compactReq.Payload = compactPayload

	prepared, data, headers, reporter, errCompactRequest := e.XAIExecutor.executeCompactRequest(ctx, auth, compactReq, opts)
	if errCompactRequest != nil {
		return nil, errCompactRequest
	}

	responseID, compactionItem, errValidate := validateXAIWebsocketCompactionResponse(data)
	if errValidate != nil {
		reporter.PublishFailure(ctx, errValidate)
		return nil, errValidate
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(data))
	idMapper.state.replaceTranscriptWithItems(compactionItem)
	idMapper.state.mapDownstreamToUpstream(responseID, "")

	headers = headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Content-Type", "text/event-stream")

	chunks := xaiBuildCompactionTriggerStreamChunks(prepared, data)
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}, nil
}

func validateXAIWebsocketCompactionResponse(data []byte) (string, []byte, error) {
	if len(data) == 0 || !json.Valid(data) {
		return "", nil, statusErr{code: http.StatusBadGateway, msg: "xai websocket compaction returned invalid JSON"}
	}
	responseIDResult := ojson.GetBytesNoCopy(data, "id")
	output := ojson.GetBytesNoCopy(data, "output")
	if responseIDResult.Type != ojson.String || strings.TrimSpace(responseIDResult.String()) == "" || !output.Exists() || !output.IsArray() {
		return "", nil, statusErr{code: http.StatusBadGateway, msg: "xai websocket compaction response is missing compacted state"}
	}
	items := output.Array()
	if len(items) == 0 {
		return "", nil, statusErr{code: http.StatusBadGateway, msg: "xai websocket compaction response is missing compacted state"}
	}
	item := items[0]
	itemType := item.Get("type")
	encryptedContent := item.Get("encrypted_content")
	if item.Type != ojson.JSON || itemType.Type != ojson.String || strings.TrimSpace(itemType.String()) != "compaction" ||
		encryptedContent.Type != ojson.String || strings.TrimSpace(encryptedContent.String()) == "" {
		return "", nil, statusErr{code: http.StatusBadGateway, msg: "xai websocket compaction response is missing compacted state"}
	}
	normalizedResponseID := xaiCompactionResponseID(data)
	return normalizedResponseID, xaiCompactionOutputItem(data, normalizedResponseID), nil
}

func buildXAIWebsocketCompactionPayload(payload []byte, transcriptInput []byte) ([]byte, error) {
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	if len(transcriptInput) == 0 {
		transcriptInput = []byte("[]")
	}
	doc := ojson.NewDoc(payload)
	if errSet := doc.SetRawBytes("input", transcriptInput); errSet != nil {
		return nil, errSet
	}
	_ = doc.Delete("previous_response_id")
	return doc.Bytes(), nil
}

func xaiWebsocketGenerateFalse(payload []byte) bool {
	generate := ojson.GetBytesNoCopy(payload, "generate")
	return generate.Exists() && !generate.Bool()
}

func buildXAIWebsocketWarmupCompletedPayload(createdPayload []byte) []byte {
	completedDoc := ojson.NewDoc([]byte(`{"type":"response.completed","response":{"output":[],"usage":{"input_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":0}}}`))
	if sequence := ojson.GetBytesNoCopy(createdPayload, "sequence_number"); sequence.Exists() {
		_ = completedDoc.Set("sequence_number", sequence.Int()+1)
	}
	if response := ojson.GetBytesNoCopy(createdPayload, "response"); response.Exists() && response.IsObject() {
		respDoc := ojson.NewDoc([]byte(response.Raw))
		_ = respDoc.Set("status", "completed")
		if !respDoc.Get("output").Exists() {
			_ = respDoc.SetRawBytes("output", []byte("[]"))
		}
		if !respDoc.Get("usage").Exists() {
			_ = respDoc.SetRawBytes("usage", []byte(`{"input_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":0}`))
		}
		_ = completedDoc.SetRawBytes("response", respDoc.Bytes())
	}
	return helps.EnsureResponsesUsageDetails(completedDoc.Bytes())
}

func parseXAIWebsocketError(payload []byte) (error, bool) {
	if wsErr, ok := parseCodexWebsocketError(payload); ok {
		if statusError, okStatus := wsErr.(statusErrWithHeaders); okStatus {
			xaiError := xaiStatusErr(statusError.code, payload)
			// Apply normalized status (e.g. 403 bad-credentials -> 401) and any
			// provider-specific retry hint while preserving websocket headers.
			statusError.code = xaiError.code
			if xaiError.retryAfter != nil {
				statusError.retryAfter = xaiError.retryAfter
			}
			return statusError, true
		}
		return wsErr, true
	}
	if len(payload) == 0 || !ojson.GetBytesNoCopy(payload, "error").Exists() {
		return nil, false
	}
	status := int(ojson.GetBytesNoCopy(payload, "status").Int())
	if status <= 0 {
		status = int(ojson.GetBytesNoCopy(payload, "status_code").Int())
	}
	if status <= 0 {
		status = xaiBareWebsocketErrorStatus(payload)
	}
	outDoc := ojson.NewDoc([]byte(`{}`))
	_ = outDoc.Set("type", "error")
	_ = outDoc.Set("status", status)
	if errNode := ojson.GetBytesNoCopy(payload, "error"); errNode.Exists() {
		_ = outDoc.SetRawBytes("error", []byte(errNode.Raw))
	}
	return xaiStatusErr(status, outDoc.Bytes()), true
}

func xaiBareWebsocketErrorStatus(payload []byte) int {
	for _, path := range []string{"error.code", "error.status", "code"} {
		raw := strings.TrimSpace(ojson.GetBytesNoCopy(payload, path).String())
		if raw == "" {
			continue
		}
		status, errAtoi := strconv.Atoi(raw)
		if errAtoi == nil && status > 0 {
			return status
		}
	}
	message := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "error.message").String())
	if strings.Contains(message, `"code":"400"`) || strings.Contains(message, "Request validation error") {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func xaiResponseFailedError(payload []byte) statusErr {
	doc := xaiTerminalErrorDoc(payload, "response.error")
	if doc == nil {
		doc = xaiTerminalErrorDoc(payload, "error")
	}
	if doc == nil {
		doc = ojson.NewDocString(`{"error":{"message":"upstream stream failed without error details"}}`)
	}
	status := xaiTerminalFailureStatus(payload, doc)
	_ = doc.Set("type", "error")
	_ = doc.Set("status", status)
	if seq := ojson.GetBytesNoCopy(payload, "sequence_number"); seq.Exists() && seq.Type == ojson.Number {
		_ = doc.Set("sequence_number", seq.Int())
	}
	return xaiStatusErr(status, doc.Bytes())
}

func (e *XAIWebsocketsExecutor) prepareResponsesWebsocketRequest(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*xaiPreparedRequest, error) {
	prepared, err := e.prepareResponsesWebsocketRequestDoc(ctx, req, opts)
	if err != nil {
		return nil, err
	}
	if prepared.doc != nil {
		prepared.body = prepared.doc.Bytes()
	}
	return prepared, nil
}

func (e *XAIWebsocketsExecutor) prepareResponsesWebsocketRequestDoc(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*xaiPreparedRequest, error) {
	prepared, err := e.prepareResponsesRequestDoc(ctx, req, opts, true)
	if err != nil {
		return nil, err
	}
	if previousResponseID := strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String()); previousResponseID != "" {
		_ = prepared.ensureDoc().Set("previous_response_id", previousResponseID)
	}
	return prepared, nil
}

func (e *XAIWebsocketsExecutor) dialXAIWebsocket(ctx context.Context, auth *cliproxyauth.Auth, wsURL string, headers http.Header) (*websocket.Conn, *websocketConnectionCloser, *http.Response, error) {
	dialer := newProxyAwareWebsocketDialer(ctx, e.cfg, auth)
	dialer.HandshakeTimeout = codexResponsesWebsocketHandshakeTO
	dialer.EnableCompression = true
	if ctx == nil {
		ctx = context.Background()
	}
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
	}
	closer := newWebsocketConnectionCloser(conn)
	if conn != nil {
		enabled := e.cfg == nil || e.cfg.Codex.WebsocketCompressionEnabled()
		conn.EnableWriteCompression(enabled)
		if enabled {
			// Match Codex's stable flate level and shared compression escape hatch.
			if errSetCompressionLevel := conn.SetCompressionLevel(flate.DefaultCompression); errSetCompressionLevel != nil {
				log.Errorf("set xAI websocket compression level: %v", errSetCompressionLevel)
			}
		}
	}
	return conn, closer, resp, err
}

func explicitXAIExecutionSessionID(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) string {
	if value := executionSessionIDFromOptions(opts); value != "" {
		return value
	}
	return xaiMetadataString(req.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
}

func (e *XAIWebsocketsExecutor) acquireSessionAndIDState(sessionID string) (*codexWebsocketSession, *xaiWebsocketIDState) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || e == nil {
		return nil, nil
	}
	store := e.sessionStore()
	idStore := e.idStateStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.sessions == nil {
		store.sessions = make(map[string]*codexWebsocketSession)
	}
	sess := store.sessions[sessionID]
	if sess == nil {
		sess = &codexWebsocketSession{
			sessionID:            sessionID,
			upstreamDisconnectCh: make(chan error, 1),
		}
		store.sessions[sessionID] = sess
	}
	state := acquireXAIWebsocketIDState(idStore, sessionID, true)
	return sess, state
}

func (e *XAIWebsocketsExecutor) getOrCreateSession(sessionID string) *codexWebsocketSession {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || e == nil {
		return nil
	}
	store := e.store
	if store == nil {
		store = globalXAIWebsocketSessionStore
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.sessions == nil {
		store.sessions = make(map[string]*codexWebsocketSession)
	}
	if sess, ok := store.sessions[sessionID]; ok && sess != nil {
		return sess
	}
	sess := &codexWebsocketSession{
		sessionID:            sessionID,
		upstreamDisconnectCh: make(chan error, 1),
	}
	store.sessions[sessionID] = sess
	return sess
}

func (e *XAIWebsocketsExecutor) UpstreamDisconnectChan(sessionID string) <-chan error {
	sess := e.getOrCreateSession(sessionID)
	if sess == nil {
		return nil
	}
	return sess.upstreamDisconnectCh
}

func (e *XAIWebsocketsExecutor) ensureUpstreamConn(ctx context.Context, auth *cliproxyauth.Auth, sess *codexWebsocketSession, authID string, wsURL string, headers http.Header) (*websocket.Conn, *websocketConnectionCloser, *http.Response, error) {
	if sess == nil {
		return e.dialXAIWebsocket(ctx, auth, wsURL, headers)
	}

	proxyURL := executionProxyURL(ctx, sess.effectiveConfig(authID, e.cfg), auth)
	if staleConn, staleCloser, staleAuthID, staleWSURL, staleLifecycle := detachMismatchedWebsocketSessionConn(sess, authID, wsURL, proxyURL); staleConn != nil {
		staleLastEvent := sess.getLastEventType(staleConn)
		logXAIWebsocketDisconnectedWithLastEvent(sess, sess.sessionID, staleAuthID, staleWSURL, "target_changed", staleLastEvent, nil)
		if staleCloser != nil {
			if errClose := staleCloser.Close(); errClose != nil {
				log.Errorf("xai websockets executor: close stale websocket error: %v", errClose)
			}
		}
		if staleLifecycle != nil {
			staleLifecycle.End("target_changed")
		}
	}

	sess.connMu.Lock()
	conn := sess.conn
	closer := sess.connCloser
	readerConn := sess.readerConn
	sess.connMu.Unlock()
	if conn != nil {
		if readerConn != conn {
			sess.connMu.Lock()
			sess.readerConn = conn
			sess.connMu.Unlock()
			configureXAIWebsocketConn(sess, conn)
			go e.readUpstreamLoop(sess, conn)
		}
		logXAIWebsocketConnectedWithReused(sess, sess.sessionID, authID, wsURL, true)
		return conn, closer, nil, nil
	}

	dialProxyURL := executionProxyURL(ctx, e.cfg, auth)
	conn, closer, resp, errDial := e.dialXAIWebsocket(ctx, auth, wsURL, headers)
	if errDial != nil {
		return nil, closer, resp, errDial
	}

	sess.connMu.Lock()
	if sess.conn != nil {
		previous := sess.conn
		previousCloser := sess.connCloser
		sess.connMu.Unlock()
		if errClose := closer.Close(); errClose != nil {
			log.Errorf("xai websockets executor: close websocket error: %v", errClose)
		}
		logXAIWebsocketConnectedWithReused(sess, sess.sessionID, authID, wsURL, true)
		return previous, previousCloser, nil, nil
	}
	sess.conn = conn
	sess.connCloser = closer
	sess.connCfg = e.cfg
	sess.hasConnCfg = true
	sess.wsURL = wsURL
	sess.authID = authID
	sess.proxyURL = dialProxyURL
	sess.readerConn = conn
	sess.connMu.Unlock()

	configureXAIWebsocketConn(sess, conn)
	go e.readUpstreamLoop(sess, conn)
	logXAIWebsocketConnectedWithReused(sess, sess.sessionID, authID, wsURL, false)
	return conn, closer, resp, nil
}

func configureXAIWebsocketConn(sess *codexWebsocketSession, conn *websocket.Conn) {
	if sess == nil || conn == nil {
		return
	}
	sess.resetTerminalError(conn)
	sess.resetUpstreamDisconnectError(conn)
	conn.SetPingHandler(func(appData string) error {
		sessionID := ""
		if sess != nil {
			sessionID = sess.sessionID
		}
		sessionKind := sessionObjectKind(sess)
		log.Debugf("xai websockets: upstream ping received session=%s session_object=%s ping_bytes=%d", sessionID, sessionKind, len(appData))
		log.Debugf("xai websockets: upstream pong write started session=%s session_object=%s", sessionID, sessionKind)
		start := time.Now()
		// Gorilla websocket allows concurrent WriteControl with WriteMessage.
		// Avoid writeMu here so keepalive pongs are not starved by long payload writes.
		errPong := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Time{})
		if errPong != nil {
			log.Warnf("xai websockets: upstream pong write failed session=%s session_object=%s duration=%v err=%v", sessionID, sessionKind, time.Since(start), errPong)
		} else {
			log.Debugf("xai websockets: upstream pong replied session=%s session_object=%s duration=%v", sessionID, sessionKind, time.Since(start))
		}
		return errPong
	})
	defaultCloseHandler := conn.CloseHandler()
	conn.SetCloseHandler(func(code int, text string) error {
		sess.setUpstreamDisconnectError(conn, &websocket.CloseError{Code: code, Text: text})
		return defaultCloseHandler(code, text)
	})
}

func mapXAIWebsocketReadError(err error) error {
	return mapCodexWebsocketReadError(err)
}

func mapXAIWebsocketWriteError(sess *codexWebsocketSession, conn *websocket.Conn, err error) error {
	return mapCodexWebsocketWriteError(sess, conn, err)
}

func shouldRetryXAIWebsocketSend(err error) bool {
	return shouldRetryCodexWebsocketSend(err)
}

func readXAIWebsocketMessage(ctx context.Context, sess *codexWebsocketSession, conn *websocket.Conn, readCh chan codexWebsocketRead) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if sess == nil {
		if conn == nil {
			return 0, nil, fmt.Errorf("xai websockets executor: websocket conn is nil")
		}
		msgType, payload, errRead := conn.ReadMessage()
		return msgType, payload, errRead
	}
	if conn == nil {
		return 0, nil, fmt.Errorf("xai websockets executor: websocket conn is nil")
	}
	if readCh == nil {
		return 0, nil, fmt.Errorf("xai websockets executor: session read channel is nil")
	}
	for {
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case ev, ok := <-readCh:
			if !ok {
				return 0, nil, fmt.Errorf("xai websockets executor: session read channel closed")
			}
			if ev.conn != conn {
				continue
			}
			if ev.err != nil {
				return 0, nil, ev.err
			}
			return ev.msgType, ev.payload, nil
		}
	}
}

func (e *XAIWebsocketsExecutor) readUpstreamLoop(sess *codexWebsocketSession, conn *websocket.Conn) {
	if e == nil || sess == nil || conn == nil {
		return
	}
	for {
		msgType, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			sess.markTerminalError(conn, errRead)
			invalidate := func() {
				e.invalidateUpstreamConn(sess, conn, "upstream_disconnected", errRead)
			}
			invalidated := false
			ch, done := sess.activeForConn(conn)
			if ch != nil {
				invalidated = sendTerminalWebsocketRead(ch, done, codexWebsocketRead{conn: conn, err: errRead}, invalidate)
				if sess.clearActive(conn, ch) {
					close(ch)
				}
			}
			if !invalidated {
				invalidate()
			}
			return
		}

		if msgType != websocket.TextMessage {
			if msgType == websocket.BinaryMessage {
				errBinary := fmt.Errorf("xai websockets executor: unexpected binary message")
				sess.markTerminalError(conn, errBinary)
				invalidate := func() {
					e.invalidateUpstreamConn(sess, conn, "unexpected_binary", errBinary)
				}
				invalidated := false
				ch, done := sess.activeForConn(conn)
				if ch != nil {
					invalidated = sendTerminalWebsocketRead(ch, done, codexWebsocketRead{conn: conn, err: errBinary}, invalidate)
					if sess.clearActive(conn, ch) {
						close(ch)
					}
				}
				if !invalidated {
					invalidate()
				}
				return
			}
			continue
		}

		payload = bytes.TrimSpace(payload)
		if len(payload) > 0 {
			eventType := strings.Clone(ojson.GetBytesNoCopy(payload, "type").String())
			if eventType != "" {
				sess.setLastEventType(conn, eventType)
			}
		}

		ch, done := sess.activeForConn(conn)
		if ch == nil {
			continue
		}
		select {
		case ch <- codexWebsocketRead{conn: conn, msgType: msgType, payload: payload}:
		case <-done:
		}
	}
}

func (e *XAIWebsocketsExecutor) invalidateUpstreamConn(sess *codexWebsocketSession, conn *websocket.Conn, reason string, err error) {
	e.invalidateUpstreamConnWithNotify(sess, conn, reason, err, true)
}

func (e *XAIWebsocketsExecutor) invalidateUpstreamConnWithoutDisconnectNotify(sess *codexWebsocketSession, conn *websocket.Conn, reason string, err error) {
	e.invalidateUpstreamConnWithNotify(sess, conn, reason, err, false)
}

func (e *XAIWebsocketsExecutor) invalidateUpstreamConnWithNotify(sess *codexWebsocketSession, conn *websocket.Conn, reason string, err error, notify bool) {
	if sess == nil || conn == nil {
		return
	}

	sess.connMu.Lock()
	current := sess.conn
	authID := sess.authID
	wsURL := sess.wsURL
	sessionID := sess.sessionID
	if current == nil || current != conn {
		sess.connMu.Unlock()
		return
	}
	lifecycle := sess.lifecycle
	closer := sess.connCloser
	sess.lifecycle = nil
	sess.lifecycleModel = ""
	sess.conn = nil
	sess.connCloser = nil
	sess.connCfg = nil
	sess.hasConnCfg = false
	if sess.readerConn == conn {
		sess.readerConn = nil
	}
	sess.connMu.Unlock()

	lastEvent := sess.getLastEventType(conn)
	logXAIWebsocketDisconnectedWithLastEvent(sess, sessionID, authID, wsURL, reason, lastEvent, err)
	if notify {
		sess.notifyUpstreamDisconnect(err)
	}
	if closer != nil {
		if errClose := closer.Close(); errClose != nil {
			log.Errorf("xai websockets executor: close websocket error: %v", errClose)
		}
	}
	if lifecycle != nil {
		lifecycle.End(reason)
	}
}

func (e *XAIWebsocketsExecutor) sessionStore() *codexWebsocketSessionStore {
	if e == nil {
		return nil
	}
	if e.store != nil {
		return e.store
	}
	return globalXAIWebsocketSessionStore
}

func (e *XAIWebsocketsExecutor) idStateStore() *xaiWebsocketIDStateStore {
	if e == nil {
		return nil
	}
	if e.idStore != nil {
		return e.idStore
	}
	return globalXAIWebsocketIDStates
}

func (e *XAIWebsocketsExecutor) SharesExecutionSessionsWith(other cliproxyauth.ProviderExecutor) bool {
	if e == nil || other == nil {
		return false
	}
	store := e.sessionStore()
	idStore := e.idStateStore()
	if store == nil || idStore == nil {
		return false
	}
	switch next := other.(type) {
	case *XAIWebsocketsExecutor:
		return next != nil && store == next.sessionStore() && idStore == next.idStateStore()
	case *XAIAutoExecutor:
		return next != nil && next.wsExec != nil && store == next.wsExec.sessionStore() && idStore == next.wsExec.idStateStore()
	default:
		return false
	}
}

func (e *XAIWebsocketsExecutor) CloseAuthExecutionSessions(authID string) {
	if e == nil {
		return
	}
	closeXAIWebsocketSessionsInStoreForAuthID(e.sessionStore(), e.idStateStore(), authID, "auth_removed")
}

func (e *XAIWebsocketsExecutor) CloseExecutionSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if e == nil || sessionID == "" {
		return
	}
	if sessionID == cliproxyauth.CloseAllExecutionSessionsID {
		e.closeAllExecutionSessions("executor_shutdown")
		return
	}

	store := e.sessionStore()
	idStore := e.idStateStore()
	store.mu.Lock()
	sess := store.sessions[sessionID]
	delete(store.sessions, sessionID)
	deleteXAIWebsocketIDState(idStore, sessionID)
	store.mu.Unlock()

	e.closeExecutionSession(sess, "session_closed")
}

func (e *XAIWebsocketsExecutor) closeExecutionSession(sess *codexWebsocketSession, reason string) {
	closeXAIWebsocketSession(sess, reason)
}

func (e *XAIWebsocketsExecutor) closeAllExecutionSessions(reason string) {
	if e == nil {
		return
	}
	store := e.sessionStore()
	idStore := e.idStateStore()
	store.mu.Lock()
	sessions := make([]*codexWebsocketSession, 0, len(store.sessions))
	for sessionID, sess := range store.sessions {
		delete(store.sessions, sessionID)
		if sess != nil {
			sessions = append(sessions, sess)
		}
	}
	clearXAIWebsocketIDStates(idStore)
	store.mu.Unlock()
	for _, sess := range sessions {
		closeXAIWebsocketSession(sess, reason)
	}
}

func closeXAIWebsocketSession(sess *codexWebsocketSession, reason string) {
	if sess == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "session_closed"
	}

	sess.connMu.Lock()
	conn := sess.conn
	authID := sess.authID
	wsURL := sess.wsURL
	lifecycle := sess.lifecycle
	closer := sess.connCloser
	sess.lifecycle = nil
	sess.lifecycleModel = ""
	sess.conn = nil
	sess.connCloser = nil
	sess.connCfg = nil
	sess.hasConnCfg = false
	if sess.readerConn == conn {
		sess.readerConn = nil
	}
	sessionID := sess.sessionID
	sess.connMu.Unlock()

	lastEvent := sess.getLastEventType(conn)
	if conn != nil {
		logXAIWebsocketDisconnectedWithLastEvent(sess, sessionID, authID, wsURL, reason, lastEvent, nil)
		if closer != nil {
			if errClose := closer.Close(); errClose != nil {
				log.Errorf("xai websockets executor: close websocket error: %v", errClose)
			}
		}
	}
	if lifecycle != nil {
		lifecycle.End(reason)
	}
}

// buildXAIWebsocketRequestBodyDoc only adds transport framing to a final business body.
func buildXAIWebsocketRequestBodyDoc(doc *ojson.Doc) []byte {
	if doc == nil || doc.Len() == 0 {
		return nil
	}
	_ = doc.Set("type", "response.create")
	return doc.Bytes()
}

func buildXAIResponsesWebsocketURL(httpURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(httpURL))
	if err != nil {
		return "", err
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		parsed.Scheme = "ws"
	case "https":
		parsed.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("xai websockets executor: unsupported responses websocket URL scheme %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", fmt.Errorf("xai websockets executor: responses websocket URL host is empty")
	}
	return parsed.String(), nil
}

func applyXAIWebsocketHeaders(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, token string, sessionID string, clientHeaders ...http.Header) http.Header {
	if headers == nil {
		headers = http.Header{}
	}
	headers.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		headers.Set("Authorization", "Bearer "+token)
	} else {
		headers.Del("Authorization")
	}
	if sessionID != "" {
		headers.Set("x-grok-conv-id", sessionID)
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	var req *http.Request
	if ctx != nil {
		req = (&http.Request{Header: headers}).WithContext(ctx)
	} else {
		req = &http.Request{Header: headers}
	}
	ensureXAIUserAgent(req, clientHeaders...)
	util.ApplyCustomHeadersFromAttrs(req, attrs, clientHeaders...)
	return headers
}

func logXAIWebsocketRequest(sessionID string, authID string, wsURL string, payload []byte) {
	if len(payload) == 0 {
		log.Infof("xai websockets: upstream request sent session=%s auth=%s url=%s", strings.TrimSpace(sessionID), strings.TrimSpace(authID), strings.TrimSpace(wsURL))
		return
	}
	generateValue := "default"
	if generate := ojson.GetBytesNoCopy(payload, "generate"); generate.Exists() {
		generateValue = strings.TrimSpace(generate.Raw)
	}
	log.Infof(
		"xai websockets: upstream request sent session=%s auth=%s url=%s event=%s previous_response_id=%s generate=%s input_items=%d",
		strings.TrimSpace(sessionID),
		strings.TrimSpace(authID),
		strings.TrimSpace(wsURL),
		strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String()),
		strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String()),
		generateValue,
		len(ojson.GetBytesNoCopy(payload, "input").Array()),
	)
}

func logXAIWebsocketWarmupCompleted(sessionID string, authID string, wsURL string, payload []byte) {
	log.Infof(
		"xai websockets: upstream warmup completed session=%s auth=%s url=%s response_id=%s",
		strings.TrimSpace(sessionID),
		strings.TrimSpace(authID),
		strings.TrimSpace(wsURL),
		strings.TrimSpace(ojson.GetBytesNoCopy(payload, "response.id").String()),
	)
}

func logXAIWebsocketTerminalResponse(sessionID string, authID string, wsURL string, eventType string, payload []byte) {
	log.Infof(
		"xai websockets: upstream terminal response session=%s auth=%s url=%s event=%s response_id=%s previous_response_id=%s",
		strings.TrimSpace(sessionID),
		strings.TrimSpace(authID),
		strings.TrimSpace(wsURL),
		strings.TrimSpace(eventType),
		strings.TrimSpace(ojson.GetBytesNoCopy(payload, "response.id").String()),
		strings.TrimSpace(ojson.GetBytesNoCopy(payload, "response.previous_response_id").String()),
	)
}

func logXAIWebsocketConnected(sessionID string, authID string, wsURL string) {
	logXAIWebsocketConnectedWithReused(nil, sessionID, authID, wsURL, false)
}

func logXAIWebsocketConnectedWithReused(sess *codexWebsocketSession, sessionID string, authID string, wsURL string, reused bool) {
	sessionStr := strings.TrimSpace(sessionID)
	sessionKind := sessionObjectKind(sess)
	if reused {
		log.Infof("xai websockets: upstream connected session=%s auth=%s url=%s session_object=%s reused=true", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind)
		return
	}
	log.Infof("xai websockets: upstream connected session=%s auth=%s url=%s session_object=%s reused=false", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind)
}

func logXAIWebsocketDisconnected(sessionID string, authID string, wsURL string, reason string, err error) {
	logXAIWebsocketDisconnectedWithLastEvent(nil, sessionID, authID, wsURL, reason, "", err)
}

func logXAIWebsocketDisconnectedWithLastEvent(sess *codexWebsocketSession, sessionID string, authID string, wsURL string, reason string, lastEvent string, err error) {
	sessionStr := strings.TrimSpace(sessionID)
	sessionKind := sessionObjectKind(sess)
	terminalStatus := isTerminalEvent(lastEvent)
	if err != nil {
		if lastEvent != "" {
			log.Infof("xai websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s last_event=%s is_terminal=%t err=%v", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason), lastEvent, terminalStatus, err)
			return
		}
		log.Infof("xai websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s is_terminal=false err=%v", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason), err)
		return
	}
	if lastEvent != "" {
		log.Infof("xai websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s last_event=%s is_terminal=%t", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason), lastEvent, terminalStatus)
		return
	}
	log.Infof("xai websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s is_terminal=false", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason))
}

// CloseXAIWebsocketSessionsForAuthID closes all active xAI upstream websocket sessions
// associated with the supplied auth ID.
func CloseXAIWebsocketSessionsForAuthID(authID string, reason string) {
	closeXAIWebsocketSessionsInStoreForAuthID(globalXAIWebsocketSessionStore, globalXAIWebsocketIDStates, authID, reason)
}

func closeXAIWebsocketSessionsInStoreForAuthID(store *codexWebsocketSessionStore, idStore *xaiWebsocketIDStateStore, authID string, reason string) {
	authID = strings.TrimSpace(authID)
	if authID == "" || store == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "auth_removed"
	}

	type sessionItem struct {
		sessionID string
		sess      *codexWebsocketSession
	}

	store.mu.Lock()
	items := make([]sessionItem, 0, len(store.sessions))
	for sessionID, sess := range store.sessions {
		items = append(items, sessionItem{sessionID: sessionID, sess: sess})
	}
	store.mu.Unlock()

	matches := make([]sessionItem, 0)
	for i := range items {
		sess := items[i].sess
		if sess == nil {
			continue
		}
		sess.connMu.Lock()
		sessAuthID := strings.TrimSpace(sess.authID)
		sess.connMu.Unlock()
		if sessAuthID == authID {
			matches = append(matches, items[i])
		}
	}
	if len(matches) == 0 {
		return
	}

	toClose := make([]*codexWebsocketSession, 0, len(matches))
	store.mu.Lock()
	for i := range matches {
		current, ok := store.sessions[matches[i].sessionID]
		if !ok || current == nil || current != matches[i].sess {
			continue
		}
		delete(store.sessions, matches[i].sessionID)
		deleteXAIWebsocketIDState(idStore, matches[i].sessionID)
		toClose = append(toClose, current)
	}
	store.mu.Unlock()

	for i := range toClose {
		closeXAIWebsocketSession(toClose[i], reason)
	}
}

// XAIAutoExecutor routes xAI stream requests to the websocket transport only
// when the downstream transport is websocket and the selected auth enables
// websockets. Non-stream requests keep using the HTTP implementation.
type XAIAutoExecutor struct {
	httpExec *XAIExecutor
	wsExec   *XAIWebsocketsExecutor
}

func NewXAIAutoExecutor(cfg *config.Config) *XAIAutoExecutor {
	return &XAIAutoExecutor{
		httpExec: NewXAIExecutor(cfg),
		wsExec:   NewXAIWebsocketsExecutor(cfg),
	}
}

func (e *XAIAutoExecutor) Identifier() string { return "xai" }

// UsesConfig reports whether the executor was created for cfg.
func (e *XAIAutoExecutor) UsesConfig(cfg *config.Config) bool {
	return e != nil && e.httpExec != nil && e.httpExec.cfg == cfg
}

func (e *XAIAutoExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if e == nil || e.httpExec == nil {
		return nil
	}
	return e.httpExec.PrepareRequest(req, auth)
}

func (e *XAIAutoExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if e == nil || e.httpExec == nil {
		return nil, fmt.Errorf("xai auto executor: http executor is nil")
	}
	return e.httpExec.HttpRequest(ctx, auth, req)
}

func (e *XAIAutoExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e == nil || e.httpExec == nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("xai auto executor: executor is nil")
	}
	return e.httpExec.Execute(ctx, auth, req, opts)
}

func (e *XAIAutoExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if e == nil || e.httpExec == nil || e.wsExec == nil {
		return nil, fmt.Errorf("xai auto executor: executor is nil")
	}
	if cliproxyexecutor.DownstreamWebsocket(ctx) && xaiWebsocketsEnabled(auth) {
		return e.wsExec.ExecuteStream(ctx, auth, req, opts)
	}
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
		return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
	}
	return e.httpExec.ExecuteStream(ctx, auth, req, opts)
}

func (e *XAIAutoExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if e == nil || e.httpExec == nil {
		return nil, fmt.Errorf("xai auto executor: http executor is nil")
	}
	return e.httpExec.Refresh(ctx, auth)
}

func (e *XAIAutoExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e == nil || e.httpExec == nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("xai auto executor: http executor is nil")
	}
	return e.httpExec.CountTokens(ctx, auth, req, opts)
}

func (e *XAIAutoExecutor) CloseExecutionSession(sessionID string) {
	if e == nil || e.wsExec == nil {
		return
	}
	e.wsExec.CloseExecutionSession(sessionID)
}

func (e *XAIAutoExecutor) SharesExecutionSessionsWith(other cliproxyauth.ProviderExecutor) bool {
	if e == nil || e.wsExec == nil {
		return false
	}
	return e.wsExec.SharesExecutionSessionsWith(other)
}

func (e *XAIAutoExecutor) CloseAuthExecutionSessions(authID string) {
	if e == nil || e.wsExec == nil {
		return
	}
	e.wsExec.CloseAuthExecutionSessions(authID)
}

func (e *XAIAutoExecutor) UpstreamDisconnectChan(sessionID string) <-chan error {
	if e == nil || e.wsExec == nil {
		return nil
	}
	return e.wsExec.UpstreamDisconnectChan(sessionID)
}

func xaiWebsocketsEnabled(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	if len(auth.Attributes) > 0 {
		if raw := strings.TrimSpace(auth.Attributes["websockets"]); raw != "" {
			parsed, errParse := strconv.ParseBool(raw)
			if errParse == nil {
				return parsed
			}
		}
	}
	if len(auth.Metadata) == 0 {
		return false
	}
	raw, ok := auth.Metadata["websockets"]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		parsed, errParse := strconv.ParseBool(strings.TrimSpace(v))
		if errParse == nil {
			return parsed
		}
	default:
	}
	return false
}

// SupportsApplyPatch requires both selectable transports to support the tool.
func (e *XAIAutoExecutor) SupportsApplyPatch() bool {
	return e != nil && e.httpExec != nil && e.wsExec != nil && e.httpExec.SupportsApplyPatch() && e.wsExec.SupportsApplyPatch()
}

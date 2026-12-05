package management

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Desktop event stream: GET /v8/management/usage/events pushes each upstream attempt as an SSE
// "request" event and each recorded quota update as "usage", so the desktop refreshes usage only when it changed.

const (
	desktopEventsPluginName = "desktop-events"
	// desktopEventBuffer absorbs a burst of parallel requests; a slower reader gets "resync".
	desktopEventBuffer = 256
	// SSEReplayBuffer bounds the in-memory replay ring for Last-Event-ID reconnects across supervisor handoffs.
	SSEReplayBuffer = 1024
	// sseEpochBytes gives a per-boot random epoch prefix so event IDs never collide across proxy restarts.
	sseEpochBytes = 8
	// desktopEventKeepAlive keeps idle connections open through proxies and detects closed readers.
	desktopEventKeepAlive = 15 * time.Second
)

// desktopRequestEvent is one upstream attempt as the desktop activity view shows it.
type desktopRequestEvent struct {
	TurnKey                 *string                    `json:"turn_key"`
	At                      time.Time                  `json:"at"`
	RequestID               string                     `json:"request_id"`
	UpstreamID              string                     `json:"upstream_id,omitempty"`
	SelectionID             string                     `json:"selection_id,omitempty"`
	TraceID                 string                     `json:"trace_id,omitempty"`
	Provider                string                     `json:"provider"`
	Model                   string                     `json:"model"`
	Alias                   string                     `json:"alias,omitempty"`
	ReasoningEffort         string                     `json:"reasoning_effort,omitempty"`
	ReasoningTokens         *int64                     `json:"reasoning_tokens,omitempty"`
	RequestSettings         *coreusage.RequestSettings `json:"request_settings,omitempty"`
	DownstreamTransport     string                     `json:"downstream_transport,omitempty"`
	UpstreamTransport       string                     `json:"upstream_transport,omitempty"`
	TransportFallbackReason string                     `json:"transport_fallback_reason,omitempty"`
	AuthID                  string                     `json:"auth_id,omitempty"`
	AuthIndex               string                     `json:"auth_index,omitempty"`
	Stream                  bool                       `json:"stream"`
	Failed                  bool                       `json:"failed"`
	StatusCode              int                        `json:"status_code,omitempty"`
	RateLimitHeaders        map[string]string          `json:"rate_limit_headers,omitempty"`
	Error                   string                     `json:"error,omitempty"`
	LatencyMs               int64                      `json:"latency_ms"`
	TTFTMs                  int64                      `json:"ttft_ms,omitempty"`
	OutputTiming            coreusage.OutputTiming     `json:"output_timing"`
	InputTokens             int64                      `json:"input_tokens"`
	Output                  int64                      `json:"output_tokens"`
	// Cached counts cache reads; CacheWrite counts tokens written to the prompt cache.
	Cached         int64  `json:"cached_tokens"`
	CacheWrite     int64  `json:"cache_creation_tokens"`
	CacheWrite1h   *int64 `json:"cache_creation_1h_tokens,omitempty"`
	CacheWriteLong *int64 `json:"cache_creation_long_tokens,omitempty"`
	Tier           string `json:"tier,omitempty"`
	// Purpose identifies window starters and client canary probes.
	Purpose string `json:"purpose,omitempty"`
	// SessionID is the client conversation (e.g. "claude:<session uuid>"); empty when the client sends none.
	SessionID       string `json:"session_id,omitempty"`
	SessionKind     string `json:"session_kind,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	// UserAgent is the client's User-Agent header, naming the program that sent the request; empty when it sent none.
	UserAgent string `json:"user_agent,omitempty"`
}

type desktopStreamItem struct {
	id    uint64
	event desktopRequestEvent
}

type desktopEventSubscriber struct {
	events chan desktopStreamItem
	// overflowed marks dropped events; the reader is told to resync from /usage/windows.
	overflowed atomic.Bool
}

type desktopEventHub struct {
	mu          sync.Mutex
	epoch       string
	nextID      uint64
	ring        []desktopStreamItem
	ringStart   int
	ringCount   int
	subscribers map[*desktopEventSubscriber]struct{}
}

func newDesktopEventEpoch() string {
	buf := make([]byte, sseEpochBytes)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

func newDesktopEventHub(capacity int) *desktopEventHub {
	if capacity <= 0 {
		capacity = SSEReplayBuffer
	}
	return &desktopEventHub{
		epoch:       newDesktopEventEpoch(),
		ring:        make([]desktopStreamItem, capacity),
		subscribers: map[*desktopEventSubscriber]struct{}{},
	}
}

func (hub *desktopEventHub) formatEventID(seq uint64) string {
	return fmt.Sprintf("%s-%d", hub.epoch, seq)
}

func (hub *desktopEventHub) parseEventID(raw string) (uint64, bool) {
	prefix := hub.epoch + "-"
	if !strings.HasPrefix(raw, prefix) {
		return 0, false
	}
	seq, err := strconv.ParseUint(strings.TrimPrefix(raw, prefix), 10, 64)
	if err != nil {
		return 0, false
	}
	return seq, true
}

var desktopEvents = newDesktopEventHub(SSEReplayBuffer)

func registerDesktopEvents() { coreusage.RegisterNamedPlugin(desktopEventsPluginName, desktopEvents) }

func (hub *desktopEventHub) replayLocked(afterSeq uint64) (replay []desktopStreamItem, currentSeq uint64, needResync bool) {
	currentSeq = hub.nextID
	switch {
	case afterSeq == currentSeq:
		return nil, currentSeq, false
	case afterSeq > currentSeq || hub.ringCount == 0:
		return nil, currentSeq, true
	default:
		oldestID := hub.ring[hub.ringStart].id
		if afterSeq+1 < oldestID {
			return nil, currentSeq, true
		}
		skip := int(afterSeq + 1 - oldestID)
		replay = make([]desktopStreamItem, 0, hub.ringCount-skip)
		for i := skip; i < hub.ringCount; i++ {
			idx := (hub.ringStart + i) % len(hub.ring)
			replay = append(replay, hub.ring[idx])
		}
		return replay, currentSeq, false
	}
}

func (hub *desktopEventHub) replayAfter(afterSeq uint64) (replay []desktopStreamItem, currentSeq uint64, needResync bool) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.replayLocked(afterSeq)
}

func (hub *desktopEventHub) subscribe(lastEventID uint64, hasLastEventID bool) (*desktopEventSubscriber, []desktopStreamItem, uint64, bool, func()) {
	sub := &desktopEventSubscriber{events: make(chan desktopStreamItem, desktopEventBuffer)}
	hub.mu.Lock()
	hub.subscribers[sub] = struct{}{}
	currentID := hub.nextID
	startCursor := currentID
	var replay []desktopStreamItem
	needResync := false

	if hasLastEventID {
		replay, currentID, needResync = hub.replayLocked(lastEventID)
		if !needResync && len(replay) > 0 {
			startCursor = lastEventID
		} else {
			startCursor = currentID
		}
	}
	hub.mu.Unlock()

	return sub, replay, startCursor, needResync, func() {
		hub.mu.Lock()
		delete(hub.subscribers, sub)
		hub.mu.Unlock()
	}
}

// HandleUsage implements coreusage.Plugin. It never blocks the usage dispatcher.
func (hub *desktopEventHub) HandleUsage(_ context.Context, record coreusage.Record) {
	event := desktopEventFromRecord(record)
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.nextID++
	item := desktopStreamItem{id: hub.nextID, event: event}
	if len(hub.ring) > 0 {
		if hub.ringCount < len(hub.ring) {
			idx := (hub.ringStart + hub.ringCount) % len(hub.ring)
			hub.ring[idx] = item
			hub.ringCount++
		} else {
			hub.ring[hub.ringStart] = item
			hub.ringStart = (hub.ringStart + 1) % len(hub.ring)
		}
	}
	for sub := range hub.subscribers {
		select {
		case sub.events <- item:
		default:
			sub.overflowed.Store(true)
		}
	}
}

func desktopEventFromRecord(record coreusage.Record) desktopRequestEvent {
	event := desktopRequestEvent{
		At: record.RequestedAt.UTC(), RequestID: record.RequestID, UpstreamID: record.UpstreamID, SelectionID: record.SelectionID, TraceID: record.TraceID, SessionID: record.SessionID,
		UserAgent: record.UserAgent, Provider: record.Provider, Model: record.Model, Alias: record.Alias, AuthID: record.AuthID, AuthIndex: record.AuthIndex,
		ReasoningEffort: record.ReasoningEffort, ParentSessionID: record.ParentSessionID,
		SessionKind:         record.SessionKind,
		DownstreamTransport: record.DownstreamTransport, UpstreamTransport: record.UpstreamTransport, TransportFallbackReason: record.TransportFallbackReason,
		Stream: record.Stream, Failed: record.Failed, StatusCode: record.StatusCode,
		RateLimitHeaders: coreauth.RateLimitHeaders(record.ResponseHeaders),
		LatencyMs:        record.Latency.Milliseconds(), TTFTMs: record.TTFT.Milliseconds(),
		InputTokens: record.Detail.InputTokens, Output: record.Detail.OutputTokens, Cached: record.Detail.CachedTokens,
		CacheWrite:      record.Detail.CacheCreationTokens,
		RequestSettings: record.RequestSettings, Purpose: record.Purpose,
	}
	if record.OutputTiming == nil {
		event.OutputTiming = coreusage.UnsupportedOutputTiming()
	} else {
		event.OutputTiming = *record.OutputTiming
	}
	if record.TurnKey != "" {
		event.TurnKey = &record.TurnKey
	}
	if record.Detail.ReasoningTokensReported {
		event.ReasoningTokens = &record.Detail.ReasoningTokens
	}
	event.CacheWrite1h = coreusage.CloneInt64Ptr(record.Detail.CacheCreation1hTokens)
	event.CacheWriteLong = coreusage.CloneInt64Ptr(record.Detail.CacheCreation12hTokens)
	switch record.ResponseServiceTier {
	case "default", "standard":
		event.Tier = "standard"
	case "priority", "fast":
		event.Tier = "fast"
	case "flex":
		event.Tier = "flex"
	}
	if record.Fail.StatusCode != 0 {
		event.StatusCode = record.Fail.StatusCode
	}
	if record.AccessProvider == WindowStartAccessProvider {
		event.Purpose = WindowStartAccessProvider
	}
	if record.Failed && record.Fail.Body != "" {
		event.Error = coreauth.ExtractUpstreamErrorSummary(record.Fail.Body)
	}
	return event
}

// DesktopEvents streams request events until the client disconnects.
func (h *Handler) DesktopEvents(c *gin.Context) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "streaming unsupported"})
		return
	}

	rawLastID := strings.TrimSpace(c.GetHeader("Last-Event-ID"))
	var lastEventID uint64
	hasLastEventID := false
	invalidLastID := false
	if rawLastID != "" {
		parsed, okID := desktopEvents.parseEventID(rawLastID)
		if !okID {
			invalidLastID = true
		} else {
			lastEventID = parsed
			hasLastEventID = true
		}
	}

	sub, replay, startCursor, needResync, unsubscribe := desktopEvents.subscribe(lastEventID, hasLastEventID)
	defer unsubscribe()
	if invalidLastID {
		needResync = true
	}

	// Capacity 1 coalesces quota updates that land before the reader catches up into one "usage" event.
	updates := make(chan struct{}, 1)
	if h.authManager != nil {
		stopUpdates := h.authManager.SubscribeQuotaUpdates(func() {
			select {
			case updates <- struct{}{}:
			default:
			}
		})
		defer stopUpdates()
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	write := func(seq *uint64, event string, data any) bool {
		payload, errJSON := json.Marshal(data)
		if errJSON != nil {
			return true
		}
		if seq != nil {
			if _, errWrite := fmt.Fprintf(c.Writer, "id: %s\nevent: %s\ndata: %s\n\n", desktopEvents.formatEventID(*seq), event, payload); errWrite != nil {
				return false
			}
		} else if _, errWrite := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event, payload); errWrite != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !write(&startCursor, "ready", gin.H{}) {
		return
	}
	lastSentID := startCursor
	if needResync {
		if !write(&startCursor, "resync", gin.H{}) {
			return
		}
	} else {
		for _, item := range replay {
			id := item.id
			if !write(&id, "request", item.event) {
				return
			}
			lastSentID = item.id
		}
	}
	recoverOverflow := func() bool {
		// Drain the live channel and recover from the replay ring so slow readers
		// never lose events that are still retained in the ring buffer.
		for {
			select {
			case <-sub.events:
			default:
				goto drained
			}
		}
	drained:
		missed, currentSeq, fellBehind := desktopEvents.replayAfter(lastSentID)
		if fellBehind {
			lastSentID = currentSeq
			return write(&currentSeq, "resync", gin.H{})
		}
		for _, item := range missed {
			if item.id <= lastSentID {
				continue
			}
			id := item.id
			if !write(&id, "request", item.event) {
				return false
			}
			lastSentID = item.id
		}
		return true
	}
	keepAlive := time.NewTicker(desktopEventKeepAlive)
	defer keepAlive.Stop()
	for {
		if sub.overflowed.Swap(false) && !recoverOverflow() {
			return
		}
		select {
		case <-c.Request.Context().Done():
			return
		case item := <-sub.events:
			if item.id <= lastSentID {
				continue
			}
			if sub.overflowed.Swap(false) {
				if !recoverOverflow() {
					return
				}
				continue
			}
			id := item.id
			if !write(&id, "request", item.event) {
				return
			}
			lastSentID = item.id
		case <-updates:
			if !write(nil, "usage", gin.H{}) {
				return
			}
		case <-keepAlive.C:
			if _, errWrite := fmt.Fprint(c.Writer, ": keep-alive\n\n"); errWrite != nil {
				return
			}
			flusher.Flush()
		}
	}
}

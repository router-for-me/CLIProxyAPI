package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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

type desktopEventSubscriber struct {
	events chan desktopRequestEvent
	// overflowed marks dropped events; the reader is told to resync from /usage/windows.
	overflowed atomic.Bool
}

type desktopEventHub struct {
	mu          sync.Mutex
	subscribers map[*desktopEventSubscriber]struct{}
}

var desktopEvents = &desktopEventHub{subscribers: map[*desktopEventSubscriber]struct{}{}}

func registerDesktopEvents() { coreusage.RegisterNamedPlugin(desktopEventsPluginName, desktopEvents) }

func (hub *desktopEventHub) subscribe() (*desktopEventSubscriber, func()) {
	sub := &desktopEventSubscriber{events: make(chan desktopRequestEvent, desktopEventBuffer)}
	hub.mu.Lock()
	hub.subscribers[sub] = struct{}{}
	hub.mu.Unlock()
	return sub, func() {
		hub.mu.Lock()
		delete(hub.subscribers, sub)
		hub.mu.Unlock()
	}
}

// HandleUsage implements coreusage.Plugin. It never blocks the usage dispatcher.
func (hub *desktopEventHub) HandleUsage(_ context.Context, record coreusage.Record) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if len(hub.subscribers) == 0 {
		return
	}
	event := desktopEventFromRecord(record)
	for sub := range hub.subscribers {
		select {
		case sub.events <- event:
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
	sub, unsubscribe := desktopEvents.subscribe()
	defer unsubscribe()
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
	write := func(event string, data any) bool {
		payload, errJSON := json.Marshal(data)
		if errJSON != nil {
			return true
		}
		if _, errWrite := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event, payload); errWrite != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !write("ready", gin.H{}) {
		return
	}
	keepAlive := time.NewTicker(desktopEventKeepAlive)
	defer keepAlive.Stop()
	for {
		select {
		case <-c.Request.Context().Done():
			return
		case event := <-sub.events:
			if !write("request", event) {
				return
			}
		case <-updates:
			if !write("usage", gin.H{}) {
				return
			}
		case <-keepAlive.C:
			if _, errWrite := fmt.Fprint(c.Writer, ": keep-alive\n\n"); errWrite != nil {
				return
			}
			flusher.Flush()
		}
		if sub.overflowed.Swap(false) && !write("resync", gin.H{}) {
			return
		}
	}
}

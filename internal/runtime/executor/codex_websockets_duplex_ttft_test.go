package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type codexWSTTFTClock struct {
	mu  sync.Mutex
	now time.Time
}

func newCodexWSTTFTClock(t *testing.T, start time.Time) *codexWSTTFTClock {
	t.Helper()
	clock := &codexWSTTFTClock{now: start}
	restoreUsage := helps.SetUsageNowForTest(clock.Now)
	restoreDuplex := setCodexWebsocketDuplexNowForTest(clock.Now)
	t.Cleanup(func() {
		restoreDuplex()
		restoreUsage()
	})
	return clock
}

func (c *codexWSTTFTClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *codexWSTTFTClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

type codexWSTTFTUsageCapture struct {
	alias        string
	barrierAlias string
	mu           sync.Mutex
	records      []coreusage.Record
	notify       chan struct{}
	barrier      chan struct{}
}

func (c *codexWSTTFTUsageCapture) HandleUsage(_ context.Context, record coreusage.Record) {
	if record.Alias == c.barrierAlias {
		select {
		case c.barrier <- struct{}{}:
		default:
		}
		return
	}
	if record.Alias != c.alias {
		return
	}
	c.mu.Lock()
	c.records = append(c.records, record)
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

type codexWSTTFTNoopUsagePlugin struct{}

func (codexWSTTFTNoopUsagePlugin) HandleUsage(context.Context, coreusage.Record) {}

func newCodexWSTTFTUsageCapture(t *testing.T, alias string) *codexWSTTFTUsageCapture {
	t.Helper()
	coreusage.StartDefault(context.Background())
	capture := &codexWSTTFTUsageCapture{
		alias:        alias,
		barrierAlias: alias + "::barrier",
		notify:       make(chan struct{}, 1),
		barrier:      make(chan struct{}, 1),
	}
	coreusage.RegisterNamedPlugin(alias, capture)
	t.Cleanup(func() {
		coreusage.RegisterNamedPlugin(alias, codexWSTTFTNoopUsagePlugin{})
	})
	return capture
}

func (c *codexWSTTFTUsageCapture) await(t *testing.T) coreusage.Record {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		if len(c.records) > 0 {
			record := c.records[0]
			c.records = c.records[1:]
			c.mu.Unlock()
			return record
		}
		c.mu.Unlock()
		select {
		case <-c.notify:
		case <-deadline.C:
			t.Fatal("timed out waiting for usage record")
			return coreusage.Record{}
		}
	}
}

// assertNoMore flushes the global FIFO usage dispatcher with a barrier record
// and verifies no unexpected extra records were published for this test alias.
func (c *codexWSTTFTUsageCapture) assertNoMore(t *testing.T) {
	t.Helper()
	coreusage.PublishRecord(context.Background(), coreusage.Record{Alias: c.barrierAlias})
	select {
	case <-c.barrier:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for usage barrier")
	}
	c.mu.Lock()
	remaining := len(c.records)
	c.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 extra usage records for %q, got %d", c.alias, remaining)
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) bool {
	t.Helper()
	select {
	case <-ch:
		return true
	case <-time.After(5 * time.Second):
		t.Errorf("timed out waiting for %s", desc)
		return false
	}
}

func TestCodexWebsocketsColdDialIncludedInTTFT(t *testing.T) {
	t.Run("ExecuteStream", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		gotCreated := make(chan struct{})
		gotDelta := make(chan struct{})
		serverDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			// Simulate cold dial + handshake latency before Upgrade completes.
			clock.Advance(350 * time.Millisecond)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read initial create: %v", errRead)
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 400ms
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_cold","model":"gpt-5.4"}}`)); errWrite != nil {
				t.Errorf("write response.created: %v", errWrite)
				return
			}
			if !waitSignal(t, gotCreated, "client response.created") {
				return
			}
			clock.Advance(100 * time.Millisecond) // t0 + 500ms
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"hello"}`)); errWrite != nil {
				t.Errorf("write delta: %v", errWrite)
				return
			}
			if !waitSignal(t, gotDelta, "client delta") {
				return
			}
			clock.Advance(80 * time.Millisecond) // t0 + 580ms
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_cold","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`)); errWrite != nil {
				t.Errorf("write response.completed: %v", errWrite)
				return
			}
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = coreusage.WithRequestedModelAlias(cliproxyexecutor.WithDownstreamWebsocket(ctx), alias)

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-ws-cold-stream",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, req, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			switch ojson.GetBytes(chunk.Payload, "type").String() {
			case "response.created":
				close(gotCreated)
			case "response.output_text.delta":
				close(gotDelta)
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		rec := capture.await(t)
		if !rec.RequestedAt.Equal(t0) {
			t.Fatalf("RequestedAt = %v, want %v", rec.RequestedAt, t0)
		}
		if rec.TTFT != 500*time.Millisecond {
			t.Fatalf("TTFT = %v, want 500ms (includes 350ms cold dial + 150ms token wait)", rec.TTFT)
		}
		if rec.Latency != 580*time.Millisecond {
			t.Fatalf("Latency = %v, want 580ms", rec.Latency)
		}
		if rec.TTFT > rec.Latency {
			t.Fatalf("TTFT (%v) > Latency (%v)", rec.TTFT, rec.Latency)
		}
	})

	t.Run("Execute", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		serverDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			clock.Advance(350 * time.Millisecond)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read initial create: %v", errRead)
				return
			}
			clock.Advance(150 * time.Millisecond) // t0 + 500ms
			for _, frame := range []string{
				`{"type":"response.created","response":{"id":"resp_exec","model":"gpt-5.4"}}`,
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"response.completed","response":{"id":"resp_exec","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}}`,
			} {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return
				}
			}
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-ws-cold-exec",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("openai-response"),
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		if _, errExec := exec.Execute(ctx, credential, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		waitSignal(t, serverDone, "upstream handler exit")

		rec := capture.await(t)
		if !rec.RequestedAt.Equal(t0) {
			t.Fatalf("RequestedAt = %v, want %v", rec.RequestedAt, t0)
		}
		if rec.TTFT != 500*time.Millisecond {
			t.Fatalf("TTFT = %v, want 500ms (includes 350ms cold dial + 150ms response wait)", rec.TTFT)
		}
		if rec.Latency != 500*time.Millisecond {
			t.Fatalf("Latency = %v, want 500ms", rec.Latency)
		}
	})
}

func TestCodexDuplexExplicitPendingCreateTTFT(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	clock := newCodexWSTTFTClock(t, t0)
	alias := t.Name()
	capture := newCodexWSTTFTUsageCapture(t, alias)

	gotSecondCreated := make(chan struct{})
	gotSecondDelta := make(chan struct{})
	serverDone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
		write := func(frame string) bool {
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
				t.Errorf("write frame: %v", errWrite)
				return false
			}
			return true
		}

		// Turn 1 completes at t0.
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read turn 1: %v", errRead)
			return
		}
		if !write(`{"type":"response.created","response":{"id":"first","model":"gpt-5.4"}}`) ||
			!write(`{"type":"response.output_text.delta","delta":"one"}`) ||
			!write(`{"type":"response.completed","response":{"id":"first","status":"completed","output":[],"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}}`) {
			return
		}

		// Turn 2: explicit pending create sent at t1 = t0 + 1000ms.
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read turn 2: %v", errRead)
			return
		}
		// Advance 250ms between sending response.create and receiving response.created.
		clock.Advance(250 * time.Millisecond)
		if !write(`{"type":"response.created","response":{"id":"second","previous_response_id":"first","model":"gpt-5.4"}}`) {
			return
		}
		if !waitSignal(t, gotSecondCreated, "second response.created") {
			return
		}
		clock.Advance(150 * time.Millisecond) // t1 + 400ms
		if !write(`{"type":"response.output_text.delta","delta":"two"}`) {
			return
		}
		if !waitSignal(t, gotSecondDelta, "second delta") {
			return
		}
		clock.Advance(100 * time.Millisecond) // t1 + 500ms
		if !write(`{"type":"response.completed","response":{"id":"second","previous_response_id":"first","status":"completed","output":[],"usage":{"input_tokens":8,"output_tokens":2,"total_tokens":10}}}`) {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	input := make(chan cliproxyexecutor.WebsocketInput, 1)
	ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
	ctx = coreusage.WithRequestedModelAlias(ctx, alias)

	cfg := &config.Config{}
	cfg.Codex.ResponseSteering = true
	cfg.CodexResponseSteering = true
	exec := NewCodexWebsocketsExecutor(cfg)
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	credential := &cliproxyauth.Auth{
		ID:       "codex-duplex-pending-ttft",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":    "test",
			"base_url":   upstream.URL,
			"websockets": "true",
		},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("codex"),
		Stream:       true,
		Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
	}
	result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
	}, opts)
	if errExec != nil {
		t.Fatalf("ExecuteStream() error = %v", errExec)
	}

	var t1 time.Time
	secondDeltaSeen := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		eventType := ojson.GetBytes(chunk.Payload, "type").String()
		respID := ojson.GetBytes(chunk.Payload, "response.id").String()
		switch {
		case eventType == "response.completed" && respID == "first":
			t1 = clock.Advance(1000 * time.Millisecond)
			input <- cliproxyexecutor.WebsocketInput{
				Payload: []byte(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"first","input":[]}`),
			}
		case eventType == "response.created" && respID == "second":
			close(gotSecondCreated)
		case eventType == "response.output_text.delta" && !t1.IsZero() && !secondDeltaSeen:
			secondDeltaSeen = true
			close(gotSecondDelta)
		case eventType == "response.completed" && respID == "second":
			cancel()
		}
	}
	waitSignal(t, serverDone, "upstream handler exit")

	rec1 := capture.await(t)
	rec2 := capture.await(t)
	if !rec1.RequestedAt.Equal(t0) {
		t.Fatalf("turn 1 RequestedAt = %v, want %v", rec1.RequestedAt, t0)
	}
	if !rec2.RequestedAt.Equal(t1) {
		t.Fatalf("turn 2 RequestedAt = %v, want %v", rec2.RequestedAt, t1)
	}
	if rec2.TTFT != 400*time.Millisecond {
		t.Fatalf("turn 2 TTFT = %v, want 400ms (250ms send-to-created + 150ms created-to-delta)", rec2.TTFT)
	}
	if rec2.Latency != 500*time.Millisecond {
		t.Fatalf("turn 2 Latency = %v, want 500ms", rec2.Latency)
	}
	if rec2.TTFT > rec2.Latency {
		t.Fatalf("turn 2 TTFT (%v) > Latency (%v)", rec2.TTFT, rec2.Latency)
	}
}

func TestCodexDuplexAutomaticSuccessorTTFT(t *testing.T) {
	t.Run("mid_turn", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		gotSteerAccepted := make(chan struct{})
		gotFirstEnded := make(chan struct{})
		gotAutoCreated := make(chan struct{})
		gotAutoDelta := make(chan struct{})
		serverDone := make(chan struct{})

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			write := func(frame string) bool {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return false
				}
				return true
			}

			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read initial create: %v", errRead)
				return
			}
			if !write(`{"type":"response.created","response":{"id":"first","model":"gpt-5.4"}}`) {
				return
			}

			// Steer submitted mid-turn at t0 + 100ms while "first" is still running.
			_, steerMsg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(steerMsg, "type").String() != "response.steer" {
				t.Errorf("expected response.steer, got err=%v payload=%s", errRead, steerMsg)
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 150ms
			if !write(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"first"}}`) {
				return
			}
			if !waitSignal(t, gotSteerAccepted, "steer accepted") {
				return
			}

			// Parent "first" ends at t0 + 500ms; automatic successor must anchor to t0 + 500ms.
			clock.Advance(350 * time.Millisecond) // t0 + 500ms
			if !write(`{"type":"response.incomplete","response":{"id":"first","status":"incomplete","output":[],"incomplete_details":{"reason":"steered"},"usage":{"input_tokens":6,"output_tokens":2,"total_tokens":8}}}`) {
				return
			}
			if !waitSignal(t, gotFirstEnded, "first ended") {
				return
			}

			clock.Advance(200 * time.Millisecond) // t0 + 700ms
			if !write(`{"type":"response.created","response":{"id":"automatic","previous_response_id":"first","model":"gpt-5.4"}}`) {
				return
			}
			if !waitSignal(t, gotAutoCreated, "automatic response.created") {
				return
			}

			clock.Advance(120 * time.Millisecond) // t0 + 820ms
			if !write(`{"type":"response.output_text.delta","delta":"steered"}`) {
				return
			}
			if !waitSignal(t, gotAutoDelta, "automatic delta") {
				return
			}

			clock.Advance(80 * time.Millisecond) // t0 + 900ms
			if !write(`{"type":"response.completed","response":{"id":"automatic","previous_response_id":"first","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13}}}`) {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		input := make(chan cliproxyexecutor.WebsocketInput, 1)
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		exec := NewCodexWebsocketsExecutor(cfg)
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-duplex-mid-turn",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			eventType := ojson.GetBytes(chunk.Payload, "type").String()
			respID := ojson.GetBytes(chunk.Payload, "response.id").String()
			switch {
			case eventType == "response.created" && respID == "first":
				clock.Advance(100 * time.Millisecond) // t0 + 100ms
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.steer","previous_response_id":"first","input":"pivot"}`),
				}
			case eventType == "response.steer.accepted":
				close(gotSteerAccepted)
			case eventType == "response.incomplete" && respID == "first":
				close(gotFirstEnded)
			case eventType == "response.created" && respID == "automatic":
				close(gotAutoCreated)
			case eventType == "response.output_text.delta":
				close(gotAutoDelta)
			case eventType == "response.completed" && respID == "automatic":
				cancel()
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		_ = capture.await(t) // first turn
		recAuto := capture.await(t)
		wantAnchor := t0.Add(500 * time.Millisecond)
		if !recAuto.RequestedAt.Equal(wantAnchor) {
			t.Fatalf("automatic RequestedAt = %v, want %v (parent end time)", recAuto.RequestedAt, wantAnchor)
		}
		if recAuto.TTFT != 320*time.Millisecond {
			t.Fatalf("automatic TTFT = %v, want 320ms", recAuto.TTFT)
		}
		if recAuto.Latency != 400*time.Millisecond {
			t.Fatalf("automatic Latency = %v, want 400ms", recAuto.Latency)
		}
		if recAuto.TTFT > recAuto.Latency {
			t.Fatalf("automatic TTFT (%v) > Latency (%v)", recAuto.TTFT, recAuto.Latency)
		}
	})

	t.Run("create_before_steer_pre_end", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		middleReceived := make(chan struct{})
		gotFirstEnded := make(chan struct{})
		gotMiddleCreated := make(chan struct{})
		gotMiddleEnded := make(chan struct{})
		gotSteerAccepted := make(chan struct{})
		gotAutoCreated := make(chan struct{})
		gotAutoDelta := make(chan struct{})
		serverDone := make(chan struct{})

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			write := func(frame string) bool {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return false
				}
				return true
			}

			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read initial create: %v", errRead)
				return
			}
			if !write(`{"type":"response.created","response":{"id":"first","model":"gpt-5.4"}}`) {
				return
			}

			// Middle explicit create arrives first (sent at t0 + 50ms), then steer targeting "first" (sent at t0 + 80ms).
			_, middleMsg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(middleMsg, "type").String() != "response.create" {
				t.Errorf("expected middle response.create, got err=%v payload=%s", errRead, middleMsg)
				return
			}
			close(middleReceived)
			_, steerMsg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(steerMsg, "type").String() != "response.steer" {
				t.Errorf("expected response.steer, got err=%v payload=%s", errRead, steerMsg)
				return
			}

			// "first" completes at t0 + 200ms.
			clock.Advance(120 * time.Millisecond) // t0 + 200ms
			if !write(`{"type":"response.completed","response":{"id":"first","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}}`) {
				return
			}
			if !waitSignal(t, gotFirstEnded, "first completed") {
				return
			}

			// "middle" runs from t0 + 220ms to t0 + 320ms; must not clobber responseEndedAt["first"].
			clock.Advance(20 * time.Millisecond) // t0 + 220ms
			if !write(`{"type":"response.created","response":{"id":"middle","previous_response_id":"first","model":"gpt-5.4"}}`) {
				return
			}
			if !waitSignal(t, gotMiddleCreated, "middle created") {
				return
			}
			clock.Advance(100 * time.Millisecond) // t0 + 320ms
			if !write(`{"type":"response.completed","response":{"id":"middle","previous_response_id":"first","status":"completed","output":[],"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}}`) {
				return
			}
			if !waitSignal(t, gotMiddleEnded, "middle completed") {
				return
			}

			clock.Advance(30 * time.Millisecond) // t0 + 350ms
			if !write(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"first"}}`) {
				return
			}
			if !waitSignal(t, gotSteerAccepted, "steer accepted") {
				return
			}

			// Automatic successor targeting "first" starts at t0 + 450ms; anchor = max(t0+200ms, t0+80ms) = t0+200ms.
			clock.Advance(100 * time.Millisecond) // t0 + 450ms
			if !write(`{"type":"response.created","response":{"id":"automatic","previous_response_id":"first","model":"gpt-5.4"}}`) {
				return
			}
			if !waitSignal(t, gotAutoCreated, "automatic created") {
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 500ms
			if !write(`{"type":"response.output_text.delta","delta":"auto"}`) {
				return
			}
			if !waitSignal(t, gotAutoDelta, "automatic delta") {
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 550ms
			if !write(`{"type":"response.completed","response":{"id":"automatic","previous_response_id":"first","status":"completed","output":[],"usage":{"input_tokens":9,"output_tokens":3,"total_tokens":12}}}`) {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		input := make(chan cliproxyexecutor.WebsocketInput)
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		exec := NewCodexWebsocketsExecutor(cfg)
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-duplex-create-before-steer-pre",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			eventType := ojson.GetBytes(chunk.Payload, "type").String()
			respID := ojson.GetBytes(chunk.Payload, "response.id").String()
			switch {
			case eventType == "response.created" && respID == "first":
				clock.Advance(50 * time.Millisecond) // t0 + 50ms
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"first","input":[]}`),
				}
				if !waitSignal(t, middleReceived, "middle create received by server") {
					cancel()
					break
				}
				clock.Advance(30 * time.Millisecond) // t0 + 80ms
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.steer","previous_response_id":"first","input":"steer-first"}`),
				}
			case eventType == "response.completed" && respID == "first":
				close(gotFirstEnded)
			case eventType == "response.created" && respID == "middle":
				close(gotMiddleCreated)
			case eventType == "response.completed" && respID == "middle":
				close(gotMiddleEnded)
			case eventType == "response.steer.accepted":
				close(gotSteerAccepted)
			case eventType == "response.created" && respID == "automatic":
				close(gotAutoCreated)
			case eventType == "response.output_text.delta":
				close(gotAutoDelta)
			case eventType == "response.completed" && respID == "automatic":
				cancel()
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		_ = capture.await(t) // first
		recMiddle := capture.await(t)
		recAuto := capture.await(t)

		if !recMiddle.RequestedAt.Equal(t0.Add(50 * time.Millisecond)) {
			t.Fatalf("middle RequestedAt = %v, want %v", recMiddle.RequestedAt, t0.Add(50*time.Millisecond))
		}
		if recMiddle.Latency != 270*time.Millisecond {
			t.Fatalf("middle Latency = %v, want 270ms", recMiddle.Latency)
		}
		wantAutoAnchor := t0.Add(200 * time.Millisecond)
		if !recAuto.RequestedAt.Equal(wantAutoAnchor) {
			t.Fatalf("automatic RequestedAt = %v, want %v (first end time)", recAuto.RequestedAt, wantAutoAnchor)
		}
		if recAuto.TTFT != 300*time.Millisecond {
			t.Fatalf("automatic TTFT = %v, want 300ms", recAuto.TTFT)
		}
		if recAuto.Latency != 350*time.Millisecond {
			t.Fatalf("automatic Latency = %v, want 350ms", recAuto.Latency)
		}
	})

	t.Run("create_before_steer_post_end", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		gotFirstEnded := make(chan struct{})
		gotMiddleCreated := make(chan struct{})
		gotMiddleDelta := make(chan struct{})
		gotSteer2Accepted := make(chan struct{})
		gotAutoCreated := make(chan struct{})
		gotAutoDelta := make(chan struct{})
		serverDone := make(chan struct{})

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			write := func(frame string) bool {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return false
				}
				return true
			}

			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read initial create: %v", errRead)
				return
			}
			if !write(`{"type":"response.created","response":{"id":"first","model":"gpt-5.4"}}`) {
				return
			}

			// Middle explicit create arrives (sent at t0 + 50ms).
			_, middleMsg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(middleMsg, "type").String() != "response.create" {
				t.Errorf("expected middle create, got err=%v payload=%s", errRead, middleMsg)
				return
			}

			// "first" completes at t0 + 100ms.
			clock.Advance(50 * time.Millisecond) // t0 + 100ms
			if !write(`{"type":"response.completed","response":{"id":"first","status":"completed","output":[],"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}}`) {
				return
			}
			if !waitSignal(t, gotFirstEnded, "first completed") {
				return
			}

			// "middle" runs to completion at t0 + 250ms.
			clock.Advance(60 * time.Millisecond) // t0 + 160ms
			if !write(`{"type":"response.created","response":{"id":"middle","previous_response_id":"first","model":"gpt-5.4"}}`) {
				return
			}
			if !waitSignal(t, gotMiddleCreated, "middle created") {
				return
			}
			clock.Advance(40 * time.Millisecond) // t0 + 200ms
			if !write(`{"type":"response.output_text.delta","delta":"mid"}`) {
				return
			}
			if !waitSignal(t, gotMiddleDelta, "middle delta") {
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 250ms
			if !write(`{"type":"response.completed","response":{"id":"middle","previous_response_id":"first","status":"completed","output":[],"usage":{"input_tokens":6,"output_tokens":2,"total_tokens":8}}}`) {
				return
			}

			// First steer arrives AFTER "first" ended (at t0 + 400ms), then a second steer at t0 + 500ms.
			_, steer1Msg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(steer1Msg, "type").String() != "response.steer" {
				t.Errorf("expected steer 1, got err=%v payload=%s", errRead, steer1Msg)
				return
			}
			if !write(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"first"}}`) {
				return
			}
			_, steer2Msg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(steer2Msg, "type").String() != "response.steer" {
				t.Errorf("expected steer 2, got err=%v payload=%s", errRead, steer2Msg)
				return
			}
			if !write(`{"type":"response.steer.accepted","steer":{"id":"s2","previous_response_id":"first"}}`) {
				return
			}
			if !waitSignal(t, gotSteer2Accepted, "steer 2 accepted") {
				return
			}

			// Automatic successor must anchor to max(t0+100ms, min(t0+400ms, t0+500ms)) = t0+400ms.
			clock.Advance(200 * time.Millisecond) // t0 + 700ms
			if !write(`{"type":"response.created","response":{"id":"automatic","previous_response_id":"first","model":"gpt-5.4"}}`) {
				return
			}
			if !waitSignal(t, gotAutoCreated, "automatic created") {
				return
			}
			clock.Advance(150 * time.Millisecond) // t0 + 850ms
			if !write(`{"type":"response.output_text.delta","delta":"auto"}`) {
				return
			}
			if !waitSignal(t, gotAutoDelta, "automatic delta") {
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 900ms
			if !write(`{"type":"response.completed","response":{"id":"automatic","previous_response_id":"first","status":"completed","output":[],"usage":{"input_tokens":9,"output_tokens":4,"total_tokens":13}}}`) {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		input := make(chan cliproxyexecutor.WebsocketInput, 1)
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		exec := NewCodexWebsocketsExecutor(cfg)
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-duplex-create-before-steer-post",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		sawMiddleDelta := false
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			eventType := ojson.GetBytes(chunk.Payload, "type").String()
			respID := ojson.GetBytes(chunk.Payload, "response.id").String()
			switch {
			case eventType == "response.created" && respID == "first":
				clock.Advance(50 * time.Millisecond) // t0 + 50ms
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"first","input":[]}`),
				}
			case eventType == "response.completed" && respID == "first":
				close(gotFirstEnded)
			case eventType == "response.created" && respID == "middle":
				close(gotMiddleCreated)
			case eventType == "response.output_text.delta" && !sawMiddleDelta:
				sawMiddleDelta = true
				close(gotMiddleDelta)
			case eventType == "response.completed" && respID == "middle":
				clock.Advance(150 * time.Millisecond) // t0 + 400ms
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.steer","previous_response_id":"first","input":"first-steer"}`),
				}
			case eventType == "response.steer.accepted":
				switch ojson.GetBytes(chunk.Payload, "steer.id").String() {
				case "s1":
					clock.Advance(100 * time.Millisecond) // t0 + 500ms
					input <- cliproxyexecutor.WebsocketInput{
						Payload: []byte(`{"type":"response.steer","previous_response_id":"first","input":"second-steer"}`),
					}
				case "s2":
					close(gotSteer2Accepted)
				}
			case eventType == "response.created" && respID == "automatic":
				close(gotAutoCreated)
			case eventType == "response.output_text.delta" && sawMiddleDelta:
				close(gotAutoDelta)
			case eventType == "response.completed" && respID == "automatic":
				cancel()
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		_ = capture.await(t) // first
		recMiddle := capture.await(t)
		recAuto := capture.await(t)

		if recMiddle.TTFT != 150*time.Millisecond || recMiddle.Latency != 200*time.Millisecond {
			t.Fatalf("middle TTFT/Latency = %v/%v, want 150ms/200ms", recMiddle.TTFT, recMiddle.Latency)
		}
		wantAutoAnchor := t0.Add(400 * time.Millisecond)
		if !recAuto.RequestedAt.Equal(wantAutoAnchor) {
			t.Fatalf("automatic RequestedAt = %v, want %v (earliest matching steer submission)", recAuto.RequestedAt, wantAutoAnchor)
		}
		if recAuto.TTFT != 450*time.Millisecond {
			t.Fatalf("automatic TTFT = %v, want 450ms", recAuto.TTFT)
		}
		if recAuto.Latency != 500*time.Millisecond {
			t.Fatalf("automatic Latency = %v, want 500ms", recAuto.Latency)
		}
		if recAuto.TTFT > recAuto.Latency {
			t.Fatalf("automatic TTFT (%v) > Latency (%v)", recAuto.TTFT, recAuto.Latency)
		}
	})
}

func TestCodexDuplexPreCreatedQueueRejectionTTFT(t *testing.T) {
	t.Run("idle_queue_rejection", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		serverDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			write := func(frame string) bool {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return false
				}
				return true
			}

			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read turn 1: %v", errRead)
				return
			}
			if !write(`{"type":"response.created","response":{"id":"first","model":"gpt-5.4"}}`) ||
				!write(`{"type":"response.completed","response":{"id":"first","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}`) {
				return
			}

			// Rejected follow-up create arrives at t1 = t0 + 1000ms.
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read rejected create: %v", errRead)
				return
			}
			clock.Advance(220 * time.Millisecond) // t1 + 220ms
			if !write(`{"type":"response.failed","response":{"id":"rejected","error":{"type":"invalid_request_error","message":"bad input"}}}`) {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		input := make(chan cliproxyexecutor.WebsocketInput, 1)
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		exec := NewCodexWebsocketsExecutor(cfg)
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-duplex-reject-idle",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		var t1 time.Time
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			eventType := ojson.GetBytes(chunk.Payload, "type").String()
			respID := ojson.GetBytes(chunk.Payload, "response.id").String()
			switch {
			case eventType == "response.completed" && respID == "first":
				t1 = clock.Advance(1000 * time.Millisecond)
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"first","input":[]}`),
				}
			case eventType == "response.failed" && respID == "rejected":
				cancel()
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		_ = capture.await(t) // first
		recRejected := capture.await(t)
		if !recRejected.Failed {
			t.Fatal("expected rejected create usage record to be marked Failed")
		}
		if !recRejected.RequestedAt.Equal(t1) {
			t.Fatalf("rejected RequestedAt = %v, want %v", recRejected.RequestedAt, t1)
		}
		if recRejected.TTFT != 220*time.Millisecond {
			t.Fatalf("rejected TTFT = %v, want 220ms", recRejected.TTFT)
		}
		if recRejected.Latency != 220*time.Millisecond {
			t.Fatalf("rejected Latency = %v, want 220ms", recRejected.Latency)
		}
	})

	t.Run("active_turn_unaffected_by_pending_rejection", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		gotRejected := make(chan struct{})
		gotFirstDelta := make(chan struct{})
		serverDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			write := func(frame string) bool {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return false
				}
				return true
			}

			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read turn 1: %v", errRead)
				return
			}
			if !write(`{"type":"response.created","response":{"id":"first","model":"gpt-5.4"}}`) {
				return
			}

			// Pending create arrives at t0 + 100ms while "first" has not yet emitted any token.
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read pending create: %v", errRead)
				return
			}
			clock.Advance(180 * time.Millisecond) // t0 + 280ms
			if !write(`{"type":"response.failed","response":{"id":"rejected","error":{"type":"invalid_request_error","message":"bad input"}}}`) {
				return
			}
			if !waitSignal(t, gotRejected, "rejected failure") {
				return
			}

			// Now "first" emits its first substantive token at t0 + 400ms and completes at t0 + 450ms.
			clock.Advance(120 * time.Millisecond) // t0 + 400ms
			if !write(`{"type":"response.output_text.delta","delta":"hello"}`) {
				return
			}
			if !waitSignal(t, gotFirstDelta, "first delta") {
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 450ms
			if !write(`{"type":"response.completed","response":{"id":"first","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`) {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		input := make(chan cliproxyexecutor.WebsocketInput, 1)
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		exec := NewCodexWebsocketsExecutor(cfg)
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-duplex-reject-active",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			eventType := ojson.GetBytes(chunk.Payload, "type").String()
			respID := ojson.GetBytes(chunk.Payload, "response.id").String()
			switch {
			case eventType == "response.created" && respID == "first":
				clock.Advance(100 * time.Millisecond) // t0 + 100ms
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"first","input":[]}`),
				}
			case eventType == "response.failed" && respID == "rejected":
				close(gotRejected)
			case eventType == "response.output_text.delta":
				close(gotFirstDelta)
			case eventType == "response.completed" && respID == "first":
				cancel()
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		recRejected := capture.await(t)
		recFirst := capture.await(t)
		if !recRejected.Failed {
			t.Fatal("expected first published record to be the failed pending create")
		}
		if !recRejected.RequestedAt.Equal(t0.Add(100 * time.Millisecond)) {
			t.Fatalf("rejected RequestedAt = %v, want %v", recRejected.RequestedAt, t0.Add(100*time.Millisecond))
		}
		if recRejected.TTFT != 180*time.Millisecond || recRejected.Latency != 180*time.Millisecond {
			t.Fatalf("rejected TTFT/Latency = %v/%v, want 180ms/180ms", recRejected.TTFT, recRejected.Latency)
		}
		if recFirst.Failed {
			t.Fatalf("expected active turn record to succeed, got failed: %+v", recFirst.Fail)
		}
		if !recFirst.RequestedAt.Equal(t0) {
			t.Fatalf("first RequestedAt = %v, want %v", recFirst.RequestedAt, t0)
		}
		if recFirst.TTFT != 400*time.Millisecond {
			t.Fatalf("first TTFT = %v, want 400ms (must not be polluted by pending rejection at 280ms)", recFirst.TTFT)
		}
		if recFirst.Latency != 450*time.Millisecond {
			t.Fatalf("first Latency = %v, want 450ms", recFirst.Latency)
		}
	})
}

func TestCodexDuplexResponseEndedAtEvictionWithResponseOrder(t *testing.T) {
	t.Run("post_eviction_recent_parent", func(t *testing.T) {
		// Exercise >16 sequential turns on one duplex connection so earlier entries
		// are evicted from responseOrder, then verify an automatic successor on the
		// latest retained parent still computes exact TTFT and Latency.
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		const totalExplicitTurns = 18
		gotSteerAccepted := make(chan struct{})
		gotAutoCreated := make(chan struct{})
		gotAutoDelta := make(chan struct{})
		serverDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			write := func(frame string) bool {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return false
				}
				return true
			}
			for turn := 1; turn <= totalExplicitTurns; turn++ {
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					t.Errorf("read turn %d: %v", turn, errRead)
					return
				}
				clock.Advance(10 * time.Millisecond)
				id := fmt.Sprintf("resp_%d", turn)
				if !write(fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"model":"gpt-5.4"}}`, id)) ||
					!write(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, id)) {
					return
				}
			}

			// Steer resp_18 post-end (t0 + 210ms) and trigger automatic successor.
			_, steerMsg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(steerMsg, "type").String() != "response.steer" {
				t.Errorf("expected response.steer after eviction turns, got err=%v payload=%s", errRead, steerMsg)
				return
			}
			if !write(`{"type":"response.steer.accepted","steer":{"id":"s_post_evict","previous_response_id":"resp_18"}}`) {
				return
			}
			if !waitSignal(t, gotSteerAccepted, "steer accepted") {
				return
			}
			clock.Advance(90 * time.Millisecond) // t0 + 300ms
			if !write(`{"type":"response.created","response":{"id":"auto_after_eviction","previous_response_id":"resp_18","model":"gpt-5.4"}}`) {
				return
			}
			if !waitSignal(t, gotAutoCreated, "automatic created") {
				return
			}
			clock.Advance(60 * time.Millisecond) // t0 + 360ms
			if !write(`{"type":"response.output_text.delta","delta":"after-eviction"}`) {
				return
			}
			if !waitSignal(t, gotAutoDelta, "automatic delta") {
				return
			}
			clock.Advance(40 * time.Millisecond) // t0 + 400ms
			if !write(`{"type":"response.completed","response":{"id":"auto_after_eviction","previous_response_id":"resp_18","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`) {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		input := make(chan cliproxyexecutor.WebsocketInput, 1)
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		exec := NewCodexWebsocketsExecutor(cfg)
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-duplex-eviction-recent",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		completedExplicit := 0
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			eventType := ojson.GetBytes(chunk.Payload, "type").String()
			respID := ojson.GetBytes(chunk.Payload, "response.id").String()
			switch {
			case eventType == "response.completed" && strings.HasPrefix(respID, "resp_"):
				completedExplicit++
				if completedExplicit < totalExplicitTurns {
					input <- cliproxyexecutor.WebsocketInput{
						Payload: []byte(fmt.Sprintf(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"resp_%d","input":[]}`, completedExplicit)),
					}
				} else {
					clock.Advance(30 * time.Millisecond) // t0 + 210ms
					input <- cliproxyexecutor.WebsocketInput{
						Payload: []byte(`{"type":"response.steer","previous_response_id":"resp_18","input":"steer-latest"}`),
					}
				}
			case eventType == "response.steer.accepted":
				close(gotSteerAccepted)
			case eventType == "response.created" && respID == "auto_after_eviction":
				close(gotAutoCreated)
			case eventType == "response.output_text.delta":
				close(gotAutoDelta)
			case eventType == "response.completed" && respID == "auto_after_eviction":
				cancel()
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		for turn := 1; turn <= totalExplicitTurns; turn++ {
			rec := capture.await(t)
			if rec.TTFT != 10*time.Millisecond || rec.Latency != 10*time.Millisecond {
				t.Fatalf("turn %d TTFT/Latency = %v/%v, want 10ms/10ms", turn, rec.TTFT, rec.Latency)
			}
		}
		recAuto := capture.await(t)
		capture.assertNoMore(t)
		wantAnchor := t0.Add(210 * time.Millisecond)
		if !recAuto.RequestedAt.Equal(wantAnchor) {
			t.Fatalf("automatic RequestedAt = %v, want %v", recAuto.RequestedAt, wantAnchor)
		}
		if recAuto.TTFT != 150*time.Millisecond {
			t.Fatalf("automatic TTFT = %v, want 150ms", recAuto.TTFT)
		}
		if recAuto.Latency != 190*time.Millisecond {
			t.Fatalf("automatic Latency = %v, want 190ms", recAuto.Latency)
		}
	})

	t.Run("pinned_parent_survives_eviction", func(t *testing.T) {
		// Pin resp_1 via steeringSettings with a mid-turn steer (t0 + 15ms), finish
		// resp_1 at t0 + 40ms, run 16 pre-queued explicit creates (resp_2..resp_17)
		// to evict resp_1 from responseOrder, and verify resp_1's responseEndedAt
		// survives eviction for its automatic successor.
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		const extraExplicitTurns = 16
		allCreatesReceived := make(chan struct{})
		gotResp1Ended := make(chan struct{})
		gotResp17Ended := make(chan struct{})
		gotSteerAccepted := make(chan struct{})
		gotAutoCreated := make(chan struct{})
		gotAutoDelta := make(chan struct{})
		serverDone := make(chan struct{})

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			write := func(frame string) bool {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return false
				}
				return true
			}

			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read initial create: %v", errRead)
				return
			}
			if !write(`{"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`) {
				return
			}

			for i := 0; i < extraExplicitTurns; i++ {
				_, msg, errRead := conn.ReadMessage()
				if errRead != nil || ojson.GetBytes(msg, "type").String() != "response.create" {
					t.Errorf("expected queued create %d, got err=%v payload=%s", i+2, errRead, msg)
					return
				}
			}
			close(allCreatesReceived)

			_, steerMsg, errRead := conn.ReadMessage()
			if errRead != nil || ojson.GetBytes(steerMsg, "type").String() != "response.steer" {
				t.Errorf("expected response.steer targeting resp_1, got err=%v payload=%s", errRead, steerMsg)
				return
			}

			// resp_1 ends at t0 + 40ms (after mid-turn steer submitted at t0 + 15ms).
			clock.Advance(25 * time.Millisecond) // t0 + 40ms
			if !write(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`) {
				return
			}
			if !waitSignal(t, gotResp1Ended, "resp_1 ended") {
				return
			}

			// Run resp_2..resp_17 so responseOrder grows past 16 and evicts resp_1.
			for turn := 2; turn <= extraExplicitTurns+1; turn++ {
				clock.Advance(10 * time.Millisecond)
				id := fmt.Sprintf("resp_%d", turn)
				if !write(fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"previous_response_id":"resp_1","model":"gpt-5.4"}}`, id)) ||
					!write(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"previous_response_id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, id)) {
					return
				}
			}
			if !waitSignal(t, gotResp17Ended, "resp_17 ended") {
				return
			}

			// Accept the pinned steer and start automatic successor for resp_1.
			clock.Advance(30 * time.Millisecond) // t0 + 230ms
			if !write(`{"type":"response.steer.accepted","steer":{"id":"s_pinned","previous_response_id":"resp_1"}}`) {
				return
			}
			if !waitSignal(t, gotSteerAccepted, "pinned steer accepted") {
				return
			}

			clock.Advance(70 * time.Millisecond) // t0 + 300ms
			if !write(`{"type":"response.created","response":{"id":"resp_auto","previous_response_id":"resp_1","model":"gpt-5.4"}}`) {
				return
			}
			if !waitSignal(t, gotAutoCreated, "pinned automatic created") {
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 350ms
			if !write(`{"type":"response.output_text.delta","delta":"pinned"}`) {
				return
			}
			if !waitSignal(t, gotAutoDelta, "pinned automatic delta") {
				return
			}
			clock.Advance(30 * time.Millisecond) // t0 + 380ms
			if !write(`{"type":"response.completed","response":{"id":"resp_auto","previous_response_id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`) {
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		input := make(chan cliproxyexecutor.WebsocketInput, extraExplicitTurns+2)
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		exec := NewCodexWebsocketsExecutor(cfg)
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-duplex-eviction-pinned",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			eventType := ojson.GetBytes(chunk.Payload, "type").String()
			respID := ojson.GetBytes(chunk.Payload, "response.id").String()
			switch {
			case eventType == "response.created" && respID == "resp_1":
				for i := 0; i < extraExplicitTurns; i++ {
					input <- cliproxyexecutor.WebsocketInput{
						Payload: []byte(`{"type":"response.create","model":"gpt-5.4","previous_response_id":"resp_1","input":[]}`),
					}
				}
				if !waitSignal(t, allCreatesReceived, "all queued creates received") {
					cancel()
					break
				}
				clock.Advance(15 * time.Millisecond) // t0 + 15ms
				input <- cliproxyexecutor.WebsocketInput{
					Payload: []byte(`{"type":"response.steer","previous_response_id":"resp_1","input":"pin-resp-1"}`),
				}
			case eventType == "response.completed" && respID == "resp_1":
				close(gotResp1Ended)
			case eventType == "response.completed" && respID == "resp_17":
				close(gotResp17Ended)
			case eventType == "response.steer.accepted":
				close(gotSteerAccepted)
			case eventType == "response.created" && respID == "resp_auto":
				close(gotAutoCreated)
			case eventType == "response.output_text.delta":
				close(gotAutoDelta)
			case eventType == "response.completed" && respID == "resp_auto":
				cancel()
			}
		}
		waitSignal(t, serverDone, "upstream handler exit")

		for i := 0; i < extraExplicitTurns+1; i++ {
			_ = capture.await(t) // resp_1..resp_17
		}
		recAuto := capture.await(t)
		capture.assertNoMore(t)
		wantAnchor := t0.Add(40 * time.Millisecond)
		if !recAuto.RequestedAt.Equal(wantAnchor) {
			t.Fatalf("pinned automatic RequestedAt = %v, want %v (resp_1 end time preserved across eviction)", recAuto.RequestedAt, wantAnchor)
		}
		if recAuto.TTFT != 310*time.Millisecond {
			t.Fatalf("pinned automatic TTFT = %v, want 310ms", recAuto.TTFT)
		}
		if recAuto.Latency != 340*time.Millisecond {
			t.Fatalf("pinned automatic Latency = %v, want 340ms", recAuto.Latency)
		}
	})
}

func TestCodexWebsockets426FallbackTTFTIsolation(t *testing.T) {
	t.Run("ExecuteStream_fallback_isolated", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		var wsAttempts atomic.Int32
		var httpAttempts atomic.Int32
		gotCreated := make(chan struct{})
		gotDelta := make(chan struct{})
		serverDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				wsAttempts.Add(1)
				clock.Advance(300 * time.Millisecond) // t0 + 300ms
				w.WriteHeader(http.StatusUpgradeRequired)
				_, _ = w.Write([]byte(`{"error":{"message":"websocket upgrade required"}}`))
				return
			}
			defer close(serverDone)
			httpAttempts.Add(1)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("expected http.Flusher on fallback response writer")
				return
			}
			clock.Advance(40 * time.Millisecond) // t0 + 340ms
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_http_stream\",\"model\":\"gpt-5.4\"}}\n\n"))
			flusher.Flush()
			if !waitSignal(t, gotCreated, "fallback response.created") {
				return
			}
			clock.Advance(80 * time.Millisecond) // t0 + 420ms
			_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"fallback\"}\n\n"))
			flusher.Flush()
			if !waitSignal(t, gotDelta, "fallback delta") {
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 470ms
			_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http_stream\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n"))
			flusher.Flush()
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-ws-426-stream",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, req, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}
		createdSignaled := false
		deltaSignaled := false
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			if !createdSignaled && bytes.Contains(chunk.Payload, []byte(`"response.created"`)) {
				createdSignaled = true
				close(gotCreated)
			}
			if !deltaSignaled && bytes.Contains(chunk.Payload, []byte(`"response.output_text.delta"`)) {
				deltaSignaled = true
				close(gotDelta)
			}
		}
		waitSignal(t, serverDone, "fallback HTTP handler exit")

		if wsAttempts.Load() != 1 || httpAttempts.Load() != 1 {
			t.Fatalf("attempts ws=%d http=%d, want 1/1", wsAttempts.Load(), httpAttempts.Load())
		}
		rec := capture.await(t)
		capture.assertNoMore(t)
		wantStart := t0.Add(300 * time.Millisecond)
		if !rec.RequestedAt.Equal(wantStart) {
			t.Fatalf("fallback RequestedAt = %v, want %v", rec.RequestedAt, wantStart)
		}
		if rec.TTFT != 120*time.Millisecond {
			t.Fatalf("fallback TTFT = %v, want 120ms (isolated from 300ms WS 426 dial)", rec.TTFT)
		}
		if rec.Latency != 170*time.Millisecond {
			t.Fatalf("fallback Latency = %v, want 170ms", rec.Latency)
		}
	})

	t.Run("Execute_fallback_isolated", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		var wsAttempts atomic.Int32
		var httpAttempts atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				wsAttempts.Add(1)
				clock.Advance(300 * time.Millisecond) // t0 + 300ms
				w.WriteHeader(http.StatusUpgradeRequired)
				_, _ = w.Write([]byte(`{"error":{"message":"websocket upgrade required"}}`))
				return
			}
			httpAttempts.Add(1)
			clock.Advance(120 * time.Millisecond) // t0 + 420ms
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_http_exec\",\"model\":\"gpt-5.4\"}}\n\n" +
					"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http_exec\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":6,\"output_tokens\":1,\"total_tokens\":7}}}\n\n",
			))
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-ws-426-exec",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}
		if _, errExec := exec.Execute(ctx, credential, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if wsAttempts.Load() != 1 || httpAttempts.Load() != 1 {
			t.Fatalf("attempts ws=%d http=%d, want 1/1", wsAttempts.Load(), httpAttempts.Load())
		}
		rec := capture.await(t)
		capture.assertNoMore(t)
		wantStart := t0.Add(300 * time.Millisecond)
		if !rec.RequestedAt.Equal(wantStart) {
			t.Fatalf("fallback RequestedAt = %v, want %v", rec.RequestedAt, wantStart)
		}
		if rec.TTFT != 120*time.Millisecond {
			t.Fatalf("fallback TTFT = %v, want 120ms (isolated from 300ms WS 426 dial)", rec.TTFT)
		}
		if rec.Latency != 120*time.Millisecond {
			t.Fatalf("fallback Latency = %v, want 120ms", rec.Latency)
		}
	})

	t.Run("ExecuteStream_downstream_ws_no_fallback", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clock.Advance(300 * time.Millisecond)
			w.WriteHeader(http.StatusUpgradeRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"websocket upgrade required"}}`))
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = coreusage.WithRequestedModelAlias(cliproxyexecutor.WithDownstreamWebsocket(ctx), alias)

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-ws-426-no-fallback",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		_, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("codex"),
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		})
		var statusHolder interface{ StatusCode() int }
		if !errors.As(errExec, &statusHolder) || statusHolder.StatusCode() != http.StatusUpgradeRequired {
			t.Fatalf("ExecuteStream() error = %v, want HTTP 426", errExec)
		}

		rec := capture.await(t)
		capture.assertNoMore(t)
		if !rec.Failed || rec.Fail.StatusCode != http.StatusUpgradeRequired {
			t.Fatalf("expected failed 426 usage record, got failed=%v status=%d", rec.Failed, rec.Fail.StatusCode)
		}
		if !rec.RequestedAt.Equal(t0) {
			t.Fatalf("RequestedAt = %v, want %v", rec.RequestedAt, t0)
		}
		if rec.Latency != 300*time.Millisecond {
			t.Fatalf("Latency = %v, want 300ms", rec.Latency)
		}
		if rec.TTFT != 0 {
			t.Fatalf("TTFT = %v, want 0", rec.TTFT)
		}
	})
}

func TestCodexWebsocketsSendRetryPreservesInitialTTFT(t *testing.T) {
	t.Run("ExecuteStream", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		var firstWriteFailed atomic.Bool
		testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
			if firstWriteFailed.CompareAndSwap(false, true) {
				clock.Advance(30 * time.Millisecond) // t0 + 150ms
				_ = conn.Close()
			}
		}
		t.Cleanup(func() { testWebsocketWritePayloadHook = nil })

		var dialCount atomic.Int32
		gotCreated := make(chan struct{})
		gotDelta := make(chan struct{})
		secondDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempt := dialCount.Add(1)
			if attempt == 1 {
				clock.Advance(120 * time.Millisecond) // t0 + 120ms
			} else {
				defer close(secondDone)
				clock.Advance(200 * time.Millisecond) // t0 + 350ms
			}
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade attempt %d: %v", attempt, errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			if attempt == 1 {
				_, _, _ = conn.ReadMessage()
				return
			}
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read retry request: %v", errRead)
				return
			}
			clock.Advance(50 * time.Millisecond) // t0 + 400ms
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_retry_stream","model":"gpt-5.4"}}`)); errWrite != nil {
				t.Errorf("write response.created: %v", errWrite)
				return
			}
			if !waitSignal(t, gotCreated, "retry response.created") {
				return
			}
			clock.Advance(80 * time.Millisecond) // t0 + 480ms
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"retried"}`)); errWrite != nil {
				t.Errorf("write delta: %v", errWrite)
				return
			}
			if !waitSignal(t, gotDelta, "retry delta") {
				return
			}
			clock.Advance(40 * time.Millisecond) // t0 + 520ms
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_retry_stream","status":"completed","output":[],"usage":{"input_tokens":8,"output_tokens":2,"total_tokens":10}}}`)); errWrite != nil {
				t.Errorf("write response.completed: %v", errWrite)
				return
			}
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-ws-retry-stream",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		result, errExec := exec.ExecuteStream(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Stream:       true,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		})
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}
		createdSignaled := false
		deltaSignaled := false
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			if !createdSignaled && bytes.Contains(chunk.Payload, []byte(`"response.created"`)) {
				createdSignaled = true
				close(gotCreated)
			}
			if !deltaSignaled && bytes.Contains(chunk.Payload, []byte(`"response.output_text.delta"`)) {
				deltaSignaled = true
				close(gotDelta)
			}
		}
		waitSignal(t, secondDone, "retry upstream handler exit")

		if dialCount.Load() != 2 {
			t.Fatalf("dialCount = %d, want 2", dialCount.Load())
		}
		rec := capture.await(t)
		capture.assertNoMore(t)
		if !rec.RequestedAt.Equal(t0) {
			t.Fatalf("RequestedAt = %v, want %v", rec.RequestedAt, t0)
		}
		if rec.TTFT != 480*time.Millisecond {
			t.Fatalf("TTFT = %v, want 480ms (initial dial + failed write + redial + wait)", rec.TTFT)
		}
		if rec.Latency != 520*time.Millisecond {
			t.Fatalf("Latency = %v, want 520ms", rec.Latency)
		}
	})

	t.Run("Execute", func(t *testing.T) {
		t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		clock := newCodexWSTTFTClock(t, t0)
		alias := t.Name()
		capture := newCodexWSTTFTUsageCapture(t, alias)

		var firstWriteFailed atomic.Bool
		testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
			if firstWriteFailed.CompareAndSwap(false, true) {
				clock.Advance(30 * time.Millisecond) // t0 + 150ms
				_ = conn.Close()
			}
		}
		t.Cleanup(func() { testWebsocketWritePayloadHook = nil })

		var dialCount atomic.Int32
		secondDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempt := dialCount.Add(1)
			if attempt == 1 {
				clock.Advance(120 * time.Millisecond) // t0 + 120ms
			} else {
				defer close(secondDone)
				clock.Advance(200 * time.Millisecond) // t0 + 350ms
			}
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade attempt %d: %v", attempt, errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			if attempt == 1 {
				_, _, _ = conn.ReadMessage()
				return
			}
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read retry request: %v", errRead)
				return
			}
			clock.Advance(130 * time.Millisecond) // t0 + 480ms
			for _, frame := range []string{
				`{"type":"response.created","response":{"id":"resp_retry_exec","model":"gpt-5.4"}}`,
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"response.completed","response":{"id":"resp_retry_exec","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}}`,
			} {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("write frame: %v", errWrite)
					return
				}
			}
		}))
		defer upstream.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = coreusage.WithRequestedModelAlias(ctx, alias)

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		credential := &cliproxyauth.Auth{
			ID:       "codex-ws-retry-exec",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":    "test",
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}
		if _, errExec := exec.Execute(ctx, credential, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Metadata:     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()},
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		waitSignal(t, secondDone, "retry upstream handler exit")

		if dialCount.Load() != 2 {
			t.Fatalf("dialCount = %d, want 2", dialCount.Load())
		}
		rec := capture.await(t)
		capture.assertNoMore(t)
		if !rec.RequestedAt.Equal(t0) {
			t.Fatalf("RequestedAt = %v, want %v", rec.RequestedAt, t0)
		}
		if rec.TTFT != 480*time.Millisecond {
			t.Fatalf("TTFT = %v, want 480ms (initial dial + failed write + redial + wait)", rec.TTFT)
		}
		if rec.Latency != 480*time.Millisecond {
			t.Fatalf("Latency = %v, want 480ms", rec.Latency)
		}
	})
}

package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestXAIWebsocketsEnabledForConfigAPIKey(t *testing.T) {
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"api_key":    "xai-key",
			"websockets": "true",
		},
	}
	if !xaiWebsocketsEnabled(auth) {
		t.Fatal("xaiWebsocketsEnabled() = false, want true")
	}
}

func TestXAIAutoExecutorRequiredUpstreamWebsocketRejectsHTTPFallback(t *testing.T) {
	exec := NewXAIAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "xai-http-only",
		Provider: "xai",
		Attributes: map[string]string{
			"api_key": "xai-key",
		},
	}
	ctx := cliproxyexecutor.WithRequiredUpstreamWebsocket(
		cliproxyexecutor.WithDownstreamWebsocket(context.Background()),
	)
	_, errExecute := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "grok-4",
		Payload: []byte(`{"model":"grok-4","previous_response_id":"resp-1","input":[{"type":"message","id":"msg-2"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response")})
	if errExecute == nil {
		t.Fatal("ExecuteStream() error = nil, want replay-required error")
	}
	statusErr, ok := errExecute.(interface{ StatusCode() int })
	if !ok || statusErr.StatusCode() != http.StatusUpgradeRequired {
		t.Fatalf("ExecuteStream() error = %T %v, want status 426", errExecute, errExecute)
	}
	if got := ojson.Get(errExecute.Error(), "error.code").String(); got != "upstream_http_replay_required" {
		t.Fatalf("ExecuteStream() error code = %q, want upstream_http_replay_required", got)
	}
	requestScoped, ok := errExecute.(cliproxyexecutor.RequestScopedError)
	if !ok || !requestScoped.IsRequestScoped() {
		t.Fatalf("ExecuteStream() error = %T, want request-scoped replay signal", errExecute)
	}
}

func TestXAIWebsocketsRequiredUpstreamRejectsCompactionHTTPFallback(t *testing.T) {
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	ctx := cliproxyexecutor.WithRequiredUpstreamWebsocket(context.Background())
	_, errExecute := exec.ExecuteStream(ctx, &cliproxyauth.Auth{}, cliproxyexecutor.Request{
		Model:   "grok-4",
		Payload: []byte(`{"model":"grok-4","input":[{"type":"compaction_trigger"}]}`),
	}, cliproxyexecutor.Options{})
	if !cliproxyexecutor.IsUpstreamWebsocketReplayRequired(errExecute) {
		t.Fatalf("ExecuteStream() error = %T %v, want replay-required", errExecute, errExecute)
	}
}

func TestXAIWebsocketMissingRequiredSessionDoesNotMarkUpstreamAttempt(t *testing.T) {
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-required-session",
		Provider: "xai",
		Attributes: map[string]string{
			"api_key": "xai-key",
		},
	}
	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(
		cliproxyexecutor.WithRequiredUpstreamWebsocket(context.Background()),
	)
	_, errExecute := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "grok-4",
		Payload: []byte(`{"model":"grok-4","previous_response_id":"resp-1","input":[{"type":"message","role":"user","content":"hello"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "missing-xai-session",
		},
	})
	if !cliproxyexecutor.IsUpstreamWebsocketReplayRequired(errExecute) {
		t.Fatalf("ExecuteStream() error = %T %v, want replay-required", errExecute, errExecute)
	}
	if cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatal("missing retained websocket connection was marked as an upstream attempt")
	}
}

func TestXAIWebsocketSuccessfulHandshakeDoesNotMarkRequestAttempt(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())
	conn, closer, resp, errDial := exec.dialXAIWebsocket(ctx, &cliproxyauth.Auth{}, strings.Replace(server.URL, "http", "ws", 1), http.Header{})
	if errDial != nil || conn == nil {
		t.Fatalf("dialXAIWebsocket() = (%p, %v), want successful connection", conn, errDial)
	}
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	defer func() { _ = closer.Close() }()
	if cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatal("successful handshake was marked before an upstream request was sent")
	}
}

func TestMapXAIWebsocketWriteErrorStopsRetryForMessageTooBig(t *testing.T) {
	networkWriteErr := errors.New("write: broken pipe")
	tests := []struct {
		name       string
		closeCode  int
		writeErr   error
		wantStatus int
		wantRetry  bool
	}{
		{
			name:       "close sent after message too big is request scoped",
			closeCode:  websocket.CloseMessageTooBig,
			writeErr:   websocket.ErrCloseSent,
			wantStatus: http.StatusRequestEntityTooLarge,
			wantRetry:  false,
		},
		{
			name:       "network write error after message too big is request scoped",
			closeCode:  websocket.CloseMessageTooBig,
			writeErr:   networkWriteErr,
			wantStatus: http.StatusRequestEntityTooLarge,
			wantRetry:  false,
		},
		{
			name:      "other close keeps stale connection retry",
			closeCode: websocket.CloseNormalClosure,
			writeErr:  websocket.ErrCloseSent,
			wantRetry: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := &codexWebsocketSession{}
			conn := &websocket.Conn{}
			sess.resetUpstreamDisconnectError(conn)
			sess.setUpstreamDisconnectError(conn, &websocket.CloseError{Code: tt.closeCode})

			mappedErr := mapXAIWebsocketWriteError(sess, conn, tt.writeErr)
			if got := shouldRetryXAIWebsocketSend(mappedErr); got != tt.wantRetry {
				t.Fatalf("shouldRetryXAIWebsocketSend() = %v, want %v; err=%v", got, tt.wantRetry, mappedErr)
			}
			if tt.wantStatus == 0 {
				if !errors.Is(mappedErr, tt.writeErr) {
					t.Fatalf("mapped error = %v, want %v", mappedErr, tt.writeErr)
				}
				return
			}
			statusErr, ok := mappedErr.(interface{ StatusCode() int })
			if !ok || statusErr.StatusCode() != tt.wantStatus {
				t.Fatalf("mapped status = %v, want %d; err=%v", statusErr, tt.wantStatus, mappedErr)
			}
			requestErr, ok := mappedErr.(interface{ IsRequestScoped() bool })
			if !ok || !requestErr.IsRequestScoped() {
				t.Fatalf("mapped error should be request scoped, got %T", mappedErr)
			}
		})
	}
}

func TestXAIWebsocketsExecuteStreamMapsMessageTooBigClose(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		deadline := time.Now().Add(time.Second)
		closeMessage := websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "message too big")
		if errWrite := conn.WriteControl(websocket.CloseMessage, closeMessage, deadline); errWrite != nil {
			t.Errorf("write close websocket message: %v", errWrite)
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4.5",
		Payload: []byte(`{"model":"grok-4.5","input":[{"type":"message","role":"user","content":"hello"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}

	result, err := exec.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	select {
	case chunk, ok := <-result.Chunks:
		if !ok {
			t.Fatal("stream closed before error chunk")
		}
		if chunk.Err == nil {
			t.Fatal("error chunk Err = nil, want message-too-big error")
		}
		statusErr, ok := chunk.Err.(interface{ StatusCode() int })
		if !ok || statusErr.StatusCode() != http.StatusRequestEntityTooLarge {
			t.Fatalf("status error = %v, want %d; err=%v", statusErr, http.StatusRequestEntityTooLarge, chunk.Err)
		}
		if got := ojson.Get(chunk.Err.Error(), "error.code").String(); got != "message_too_big" {
			t.Fatalf("error code = %q, want message_too_big; err=%v", got, chunk.Err)
		}
		requestErr, ok := chunk.Err.(interface{ IsRequestScoped() bool })
		if !ok || !requestErr.IsRequestScoped() {
			t.Fatalf("message-too-big error should be request scoped, got %T", chunk.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for error stream chunk")
	}
}

func TestXAIWebsocketsExecuteStreamSendsResponseCreateWithPreviousResponseID(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedPayload := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("path = %q, want /responses", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer xai-token" {
			t.Errorf("Authorization = %q, want Bearer xai-token", got)
		}
		if got := r.Header.Get("x-grok-conv-id"); got != "execution-session-1" {
			t.Errorf("x-grok-conv-id = %q, want execution-session-1", got)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		capturedPayload <- bytes.Clone(payload)
		completed := []byte(`{"type":"response.completed","response":{"id":"resp-xai-1","output":[],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`)
		if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
			t.Errorf("write completed websocket message: %v", errWrite)
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","stream":true,"previous_response_id":"resp-prev","instructions":"system prompt","input":[{"type":"message","role":"user","content":"hello"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "execution-session-1",
		},
	}
	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(
		cliproxyexecutor.WithDownstreamWebsocket(context.Background()),
	)

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	if !cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatal("websocket write did not mark an upstream attempt")
	}

	select {
	case payload := <-capturedPayload:
		if got := ojson.GetBytes(payload, "type").String(); got != "response.create" {
			t.Fatalf("type = %q, want response.create; payload=%s", got, payload)
		}
		if got := ojson.GetBytes(payload, "previous_response_id").String(); got != "resp-prev" {
			t.Fatalf("previous_response_id = %q, want resp-prev; payload=%s", got, payload)
		}
		if ojson.GetBytes(payload, "stream").Exists() {
			t.Fatalf("stream must be omitted for xAI websocket payload: %s", payload)
		}
		if ojson.GetBytes(payload, "instructions").Exists() {
			t.Fatalf("instructions must be omitted when previous_response_id is set: %s", payload)
		}
		if got := ojson.GetBytes(payload, "prompt_cache_key").String(); got != "execution-session-1" {
			t.Fatalf("prompt_cache_key = %q, want execution-session-1; payload=%s", got, payload)
		}
		if got := ojson.GetBytes(payload, "store").Bool(); !got {
			t.Fatalf("store = false, want true; payload=%s", payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream websocket payload")
	}

	select {
	case chunk, ok := <-result.Chunks:
		if !ok {
			t.Fatal("stream closed before completed chunk")
		}
		if chunk.Err != nil {
			t.Fatalf("chunk error = %v", chunk.Err)
		}
		if got := ojson.GetBytes(bytes.TrimSpace(chunk.Payload), "type").String(); got != "response.completed" {
			t.Fatalf("chunk type = %q, want response.completed; payload=%s", got, chunk.Payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for completed chunk")
	}
}

func TestXAIWebsocketsExecuteStreamRestoresNamespaceToolCalls(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedPayload := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		capturedPayload <- bytes.Clone(payload)

		events := [][]byte{
			[]byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"mcp__exa__web_search_exa","call_id":"call_1","arguments":"{}"}}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp_1","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`),
		}
		for _, event := range events {
			if errWrite := conn.WriteMessage(websocket.TextMessage, event); errWrite != nil {
				t.Errorf("write websocket event: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model: "grok-4.3",
		Payload: []byte(`{
			"model":"grok-4.3",
			"input":[
				{"type":"additional_tools","role":"developer","tools":[{
					"type":"namespace",
					"name":"mcp__exa",
					"tools":[{"type":"function","name":"web_search_exa","parameters":{"type":"object"}}]
				}]},
				{"role":"user","content":"use Exa"}
			]
		}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	select {
	case payload := <-capturedPayload:
		for _, item := range ojson.GetBytes(payload, "input").Array() {
			if got := item.Get("type").String(); got == "additional_tools" {
				t.Fatalf("upstream input contains unsupported additional_tools item: %s", payload)
			}
		}
		if got := ojson.GetBytes(payload, "input.0.role").String(); got != "user" {
			t.Fatalf("input.0.role = %q, want user; payload=%s", got, payload)
		}
		tool := ojson.GetBytes(payload, "tools.0")
		if got := tool.Get("name").String(); got != "mcp__exa__web_search_exa" {
			t.Fatalf("upstream tool name = %q, want qualified name; payload=%s", got, payload)
		}
		if tool.Get("tools").Exists() {
			t.Fatalf("upstream tool should not contain namespace children: %s", payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream websocket payload")
	}

	var outputItemDone, completed ojson.Result
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		payload := ojson.ParseBytes(bytes.TrimSpace(chunk.Payload))
		switch payload.Get("type").String() {
		case "response.output_item.done":
			outputItemDone = payload
		case "response.completed":
			completed = payload
		}
	}

	for label, item := range map[string]ojson.Result{
		"output_item.done": outputItemDone.Get("item"),
		"completed":        completed.Get("response.output.0"),
	} {
		if got := item.Get("name").String(); got != "web_search_exa" {
			t.Fatalf("%s name = %q, want child name; item=%s", label, got, item.Raw)
		}
		if got := item.Get("namespace").String(); got != "mcp__exa" {
			t.Fatalf("%s namespace = %q, want mcp__exa; item=%s", label, got, item.Raw)
		}
	}
}

func TestXAIWebsocketsExecuteStreamRestoresAliasedWebSearch(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedPayload := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		capturedPayload <- bytes.Clone(payload)

		events := [][]byte{
			[]byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"clientfn_web_search","call_id":"call_1","arguments":"{}"}}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp_1","output":[{"type":"function_call","name":"clientfn_web_search","call_id":"call_1"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`),
		}
		for _, event := range events {
			if errWrite := conn.WriteMessage(websocket.TextMessage, event); errWrite != nil {
				t.Errorf("write websocket event: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model: "grok-4.6",
		Payload: []byte(`{
			"model":"grok-4.6",
			"input":[{"role":"user","content":"search query"}],
			"tools":[{"type":"function","name":"web_search","parameters":{"type":"object"}}]
		}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	select {
	case payload := <-capturedPayload:
		tool := ojson.GetBytes(payload, "tools.0")
		if got := tool.Get("name").String(); got != "clientfn_web_search" {
			t.Fatalf("upstream tool name = %q, want clientfn_web_search; payload=%s", got, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream websocket payload")
	}

	var outputItemDone, completed ojson.Result
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		payload := ojson.ParseBytes(bytes.TrimSpace(chunk.Payload))
		switch payload.Get("type").String() {
		case "response.output_item.done":
			outputItemDone = payload
		case "response.completed":
			completed = payload
		}
	}

	for label, item := range map[string]ojson.Result{
		"output_item.done": outputItemDone.Get("item"),
		"completed":        completed.Get("response.output.0"),
	} {
		if got := item.Get("name").String(); got != "web_search" {
			t.Fatalf("%s name = %q, want web_search; item=%s", label, got, item.Raw)
		}
	}
}

func TestXAIWebsocketsExecuteStreamDoesNotRestoreNamespacedClientfnWebSearch(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, _, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}

		events := [][]byte{
			[]byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"acme__clientfn_web_search","call_id":"call_1","arguments":"{}"}}`),
			[]byte(`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","name":"clientfn_web_search","call_id":"call_2","arguments":"{}"}}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp_1","output":[{"type":"function_call","name":"acme__clientfn_web_search","call_id":"call_1"},{"type":"function_call","name":"clientfn_web_search","call_id":"call_2"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`),
		}
		for _, event := range events {
			if errWrite := conn.WriteMessage(websocket.TextMessage, event); errWrite != nil {
				t.Errorf("write websocket event: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model: "grok-4.6",
		Payload: []byte(`{
			"model":"grok-4.6",
			"input":[{"role":"user","content":"search query"}],
			"tools":[
				{"type":"function","name":"web_search","parameters":{"type":"object"}},
				{"type":"namespace","name":"acme","tools":[{"type":"function","name":"clientfn_web_search","parameters":{"type":"object"}}]}
			]
		}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	var outputItemsDone []ojson.Result
	var completed ojson.Result
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		payload := ojson.ParseBytes(bytes.TrimSpace(chunk.Payload))
		switch payload.Get("type").String() {
		case "response.output_item.done":
			outputItemsDone = append(outputItemsDone, payload)
		case "response.completed":
			completed = payload
		}
	}

	if len(outputItemsDone) != 2 {
		t.Fatalf("outputItemsDone length = %d, want 2", len(outputItemsDone))
	}
	// Namespaced tool preserved
	if got := outputItemsDone[0].Get("item.name").String(); got != "clientfn_web_search" {
		t.Fatalf("namespaced item name = %q, want clientfn_web_search", got)
	}
	if got := outputItemsDone[0].Get("item.namespace").String(); got != "acme" {
		t.Fatalf("namespaced item namespace = %q, want acme", got)
	}
	// Unnamespaced tool restored
	if got := outputItemsDone[1].Get("item.name").String(); got != "web_search" {
		t.Fatalf("unnamespaced item name = %q, want web_search", got)
	}

	// Completed output
	if got := completed.Get("response.output.0.name").String(); got != "clientfn_web_search" {
		t.Fatalf("completed 0 name = %q, want clientfn_web_search", got)
	}
	if got := completed.Get("response.output.0.namespace").String(); got != "acme" {
		t.Fatalf("completed 0 namespace = %q, want acme", got)
	}
	if got := completed.Get("response.output.1.name").String(); got != "web_search" {
		t.Fatalf("completed 1 name = %q, want web_search", got)
	}
}

func TestXAIWebsocketsExecuteStreamPreservesClientSameNameToolsWithXSearch(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		// Collision case: internal X Search and client tools both named x_keyword_search.
		events := [][]byte{
			[]byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"xs_call-1","name":"x_keyword_search","input":"{}","status":"completed"}}`),
			[]byte(`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_ns","type":"function_call","call_id":"call_ns","name":"acme__x_keyword_search","arguments":"{}","status":"completed"}}`),
			[]byte(`{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_plain","type":"function_call","call_id":"call_plain","name":"x_keyword_search","arguments":"{}","status":"completed"}}`),
			[]byte(`{"type":"response.output_item.done","output_index":3,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}],"status":"completed"}}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"id":"ctc_1","type":"custom_tool_call","call_id":"xs_call-1","name":"x_keyword_search","input":"{}"},{"id":"fc_ns","type":"function_call","call_id":"call_ns","name":"acme__x_keyword_search","arguments":"{}"},{"id":"fc_plain","type":"function_call","call_id":"call_plain","name":"x_keyword_search","arguments":"{}"},{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`),
		}
		for _, event := range events {
			if errWrite := conn.WriteMessage(websocket.TextMessage, event); errWrite != nil {
				t.Errorf("write websocket event: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model: "grok-4.5",
		Payload: []byte(`{
			"model":"grok-4.5",
			"input":"search X",
			"tools":[
				{"type":"x_search"},
				{"type":"function","name":"x_keyword_search","parameters":{"type":"object"}},
				{"type":"namespace","name":"acme","tools":[
					{"type":"function","name":"x_keyword_search","parameters":{"type":"object"}}
				]}
			]
		}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	var foundPlain, foundNamespaced bool
	var completed ojson.Result
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		payload := ojson.ParseBytes(bytes.TrimSpace(chunk.Payload))
		if strings.Contains(payload.Raw, "xs_call") {
			t.Fatalf("internal X search call_id leaked downstream: %s", payload.Raw)
		}
		if strings.Contains(payload.Raw, "custom_tool_call") {
			t.Fatalf("internal custom_tool_call leaked downstream: %s", payload.Raw)
		}
		switch payload.Get("type").String() {
		case "response.output_item.done":
			item := payload.Get("item")
			if item.Get("type").String() == "custom_tool_call" {
				t.Fatalf("internal custom_tool_call leaked in stream item: %s", item.Raw)
			}
			if item.Get("type").String() != "function_call" {
				continue
			}
			if item.Get("name").String() == "x_keyword_search" && item.Get("namespace").String() == "acme" {
				foundNamespaced = true
			}
			if item.Get("name").String() == "x_keyword_search" && item.Get("namespace").String() == "" && item.Get("call_id").String() == "call_plain" {
				foundPlain = true
			}
		case "response.completed":
			completed = payload
		}
	}
	if !foundPlain {
		t.Fatal("plain client x_keyword_search missing from websocket stream")
	}
	if !foundNamespaced {
		t.Fatal("namespaced client acme.x_keyword_search missing from websocket stream")
	}
	if got := completed.Get("response.output.#").Int(); got != 3 {
		t.Fatalf("completed output length = %d, want 3; completed=%s", got, completed.Raw)
	}
	if completed.Get(`response.output.#(type=="custom_tool_call")`).Exists() {
		t.Fatalf("internal custom_tool_call present in completed output: %s", completed.Raw)
	}
	var completedPlain, completedNamespaced bool
	for _, item := range completed.Get("response.output").Array() {
		if item.Get("type").String() != "function_call" {
			continue
		}
		if item.Get("name").String() == "x_keyword_search" && item.Get("namespace").String() == "acme" {
			completedNamespaced = true
		}
		if item.Get("name").String() == "x_keyword_search" && item.Get("namespace").String() == "" && item.Get("call_id").String() == "call_plain" {
			completedPlain = true
		}
	}
	if !completedPlain || !completedNamespaced {
		t.Fatalf("completed output missing client tools plain=%v namespaced=%v; completed=%s", completedPlain, completedNamespaced, completed.Raw)
	}
}

// TestXAIWebsocketsExecuteStreamPreservesNormalizedCustomSameNameToolWithXSearch exercises
// the real request path for WebSocket: client custom tools normalize to upstream function,
// so the mock asserts the outgoing function tool and feeds back a function_call response.
func TestXAIWebsocketsExecuteStreamPreservesNormalizedCustomSameNameToolWithXSearch(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedPayload := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		capturedPayload <- bytes.Clone(payload)
		// Internal X Search trace + legitimate client function_call for the normalized custom tool.
		events := [][]byte{
			[]byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"xs_call-1","name":"x_keyword_search","input":"{}","status":"completed"}}`),
			[]byte(`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_custom","type":"function_call","call_id":"call_custom","name":"x_keyword_search","arguments":"{}","status":"completed"}}`),
			[]byte(`{"type":"response.output_item.done","output_index":2,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}],"status":"completed"}}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"id":"ctc_1","type":"custom_tool_call","call_id":"xs_call-1","name":"x_keyword_search","input":"{}"},{"id":"fc_custom","type":"function_call","call_id":"call_custom","name":"x_keyword_search","arguments":"{}"},{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`),
		}
		for _, event := range events {
			if errWrite := conn.WriteMessage(websocket.TextMessage, event); errWrite != nil {
				t.Errorf("write websocket event: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model: "grok-4.5",
		Payload: []byte(`{
			"model":"grok-4.5",
			"input":"search X",
			"tools":[
				{"type":"x_search"},
				{"type":"custom","name":"x_keyword_search"}
			]
		}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	var foundClientFunction bool
	var completed ojson.Result
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		payload := ojson.ParseBytes(bytes.TrimSpace(chunk.Payload))
		if strings.Contains(payload.Raw, "xs_call") {
			t.Fatalf("internal X search call_id leaked downstream: %s", payload.Raw)
		}
		if strings.Contains(payload.Raw, "custom_tool_call") {
			t.Fatalf("internal custom_tool_call leaked downstream: %s", payload.Raw)
		}
		switch payload.Get("type").String() {
		case "response.output_item.done":
			item := payload.Get("item")
			if item.Get("type").String() == "custom_tool_call" {
				t.Fatalf("internal custom_tool_call leaked in stream item: %s", item.Raw)
			}
			if item.Get("type").String() == "function_call" &&
				item.Get("name").String() == "x_keyword_search" &&
				item.Get("call_id").String() == "call_custom" {
				foundClientFunction = true
			}
		case "response.completed":
			completed = payload
		}
	}
	if !foundClientFunction {
		t.Fatal("normalized client custom tool function_call missing from websocket stream")
	}
	if got := completed.Get("response.output.#").Int(); got != 2 {
		t.Fatalf("completed output length = %d, want 2; completed=%s", got, completed.Raw)
	}
	if completed.Get(`response.output.#(type=="custom_tool_call")`).Exists() {
		t.Fatalf("internal custom_tool_call present in completed output: %s", completed.Raw)
	}
	var completedClientFunction bool
	for _, item := range completed.Get("response.output").Array() {
		if item.Get("type").String() == "function_call" &&
			item.Get("name").String() == "x_keyword_search" &&
			item.Get("call_id").String() == "call_custom" {
			completedClientFunction = true
		}
	}
	if !completedClientFunction {
		t.Fatalf("completed output missing normalized client custom tool function_call: %s", completed.Raw)
	}

	var gotBody []byte
	select {
	case gotBody = <-capturedPayload:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream websocket request body")
	}
	// response.create keeps tools at the top level of the websocket payload.
	tools := ojson.GetBytes(gotBody, "tools")
	var foundNormalizedFunction bool
	var foundRawCustom bool
	for _, tool := range tools.Array() {
		switch tool.Get("type").String() {
		case "function":
			if tool.Get("name").String() == "x_keyword_search" {
				foundNormalizedFunction = true
			}
		case "custom":
			if tool.Get("name").String() == "x_keyword_search" {
				foundRawCustom = true
			}
		}
	}
	if !foundNormalizedFunction {
		t.Fatalf("upstream websocket request missing normalized function tool x_keyword_search; body=%s", gotBody)
	}
	if foundRawCustom {
		t.Fatalf("upstream websocket request still contains client custom tool type; body=%s", gotBody)
	}
}

func TestXAIWebsocketsExecuteStreamNormalizesReasoningTextEvents(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		events := [][]byte{
			[]byte(`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"rs_1","type":"reasoning","status":"in_progress","summary":[]}}`),
			[]byte(`{"type":"response.content_part.added","sequence_number":2,"item_id":"rs_1","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":""}}`),
			[]byte(`{"type":"response.reasoning_text.delta","sequence_number":3,"item_id":"rs_1","output_index":0,"content_index":0,"delta":"thinking"}`),
			[]byte(`{"type":"response.reasoning_text.done","sequence_number":4,"item_id":"rs_1","output_index":0,"content_index":0,"text":"thinking"}`),
			[]byte(`{"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"id":"rs_1","type":"reasoning","status":"completed","summary":[],"content":[{"type":"reasoning_text","text":"thinking"}]}}`),
			[]byte(`{"type":"response.completed","sequence_number":6,"response":{"id":"resp_1","object":"response","created_at":0,"status":"completed","model":"grok-4.3","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`),
		}
		for _, event := range events {
			if errWrite := conn.WriteMessage(websocket.TextMessage, event); errWrite != nil {
				t.Errorf("write websocket event: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}

	result, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","input":"hello"}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatCodex,
		Stream:         true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	var streamed bytes.Buffer
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		streamed.Write(chunk.Payload)
	}
	output := streamed.String()
	if strings.Contains(output, "reasoning_text") {
		t.Fatalf("stream contains xAI reasoning_text shape: %s", output)
	}
	for _, want := range []string{
		`"type":"response.reasoning_summary_part.added"`,
		`"type":"response.reasoning_summary_text.delta"`,
		`"type":"response.reasoning_summary_text.done"`,
		`"type":"response.reasoning_summary_part.done"`,
		`"part":{"type":"summary_text","text":"thinking"}`,
		`"summary_index":0`,
		`"summary":[{"type":"summary_text","text":"thinking"}]`,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("stream missing %q: %s", want, output)
		}
	}
	textDoneIndex := strings.Index(output, `"type":"response.reasoning_summary_text.done"`)
	partDoneIndex := strings.Index(output, `"type":"response.reasoning_summary_part.done"`)
	if textDoneIndex < 0 || partDoneIndex < 0 || textDoneIndex > partDoneIndex {
		t.Fatalf("reasoning done events are out of order: %s", output)
	}
}

func TestXAIWebsocketsExecuteStreamRewritesRepeatedResponseIDForDownstream(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedPreviousIDs := make(chan string, 3)
	releaseServer := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		for i := 0; i < 3; i++ {
			_, payload, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Errorf("read upstream websocket message: %v", errRead)
				return
			}
			previousID := ojson.GetBytes(payload, "previous_response_id").String()
			capturedPreviousIDs <- previousID
			completed := []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-real","previous_response_id":%q,"output":[{"id":"rs_resp-real","type":"reasoning","status":"completed"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, previousID))
			if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
				t.Errorf("write completed websocket message: %v", errWrite)
				return
			}
		}
		<-releaseServer
	}))
	defer server.Close()
	defer close(releaseServer)

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-id-map",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-id-map-session",
		},
	}
	ctx, capture := captureUpstreamUsage(t)
	ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)

	runRequest := func(previousID string) (string, string, string) {
		body := []byte(`{"model":"grok-4.3","input":[{"type":"message","role":"user","content":"hello"}]}`)
		if previousID != "" {
			body = []byte(fmt.Sprintf(`{"model":"grok-4.3","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"call-1","output":"ok"}]}`, previousID))
		}
		result, err := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "grok-4.3", Payload: body}, opts)
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v", err)
		}
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				t.Fatal("stream closed before completed chunk")
			}
			if chunk.Err != nil {
				t.Fatalf("chunk error = %v", chunk.Err)
			}
			payload := bytes.TrimSpace(chunk.Payload)
			return ojson.GetBytes(payload, "response.id").String(),
				ojson.GetBytes(payload, "response.output.0.id").String(),
				ojson.GetBytes(payload, "response.previous_response_id").String()
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for completed chunk")
		}
		return "", "", ""
	}

	firstDownstreamID, firstOutputID, firstResponsePrevious := runRequest("")
	if firstDownstreamID != "resp-real" {
		t.Fatalf("first downstream id = %q, want resp-real", firstDownstreamID)
	}
	if firstOutputID != "rs_resp-real" {
		t.Fatalf("first output item id = %q, want rs_resp-real", firstOutputID)
	}
	if firstResponsePrevious != "" {
		t.Fatalf("first response previous_response_id = %q, want empty", firstResponsePrevious)
	}
	firstUpstreamPrevious := <-capturedPreviousIDs
	if firstUpstreamPrevious != "" {
		t.Fatalf("first upstream previous_response_id = %q, want empty", firstUpstreamPrevious)
	}

	secondDownstreamID, secondOutputID, secondResponsePrevious := runRequest(firstDownstreamID)
	if secondDownstreamID == "" || secondDownstreamID == "resp-real" {
		t.Fatalf("second downstream id = %q, want synthetic id different from resp-real", secondDownstreamID)
	}
	if secondOutputID == "rs_resp-real" || !strings.Contains(secondOutputID, secondDownstreamID) {
		t.Fatalf("second output item id = %q, want rewritten id containing %q", secondOutputID, secondDownstreamID)
	}
	if secondResponsePrevious != firstDownstreamID {
		t.Fatalf("second response previous_response_id = %q, want %q", secondResponsePrevious, firstDownstreamID)
	}
	secondUpstreamPrevious := <-capturedPreviousIDs
	if secondUpstreamPrevious != "resp-real" {
		t.Fatalf("second upstream previous_response_id = %q, want resp-real", secondUpstreamPrevious)
	}

	thirdDownstreamID, thirdOutputID, thirdResponsePrevious := runRequest(secondDownstreamID)
	if thirdDownstreamID == "" || thirdDownstreamID == "resp-real" || thirdDownstreamID == secondDownstreamID {
		t.Fatalf("third downstream id = %q, want a new synthetic id", thirdDownstreamID)
	}
	if thirdOutputID == "rs_resp-real" || !strings.Contains(thirdOutputID, thirdDownstreamID) {
		t.Fatalf("third output item id = %q, want rewritten id containing %q", thirdOutputID, thirdDownstreamID)
	}
	if thirdResponsePrevious != secondDownstreamID {
		t.Fatalf("third response previous_response_id = %q, want %q", thirdResponsePrevious, secondDownstreamID)
	}
	thirdUpstreamPrevious := <-capturedPreviousIDs
	if thirdUpstreamPrevious != "resp-real" {
		t.Fatalf("third upstream previous_response_id = %q, want resp-real", thirdUpstreamPrevious)
	}
	for turn := range 3 {
		record := capture.await(t)
		if record.UpstreamTransport != "websocket" || record.UpstreamOrigin != "ws"+strings.TrimPrefix(server.URL, "http") || record.UpstreamEndpoint != "/responses" {
			t.Errorf("turn %d destination = %+v", turn, record.UpstreamTarget)
		}
	}
}

func TestXAIWebsocketsExecuteStreamRewritesRepeatedResponseIDWithoutPreviousResponseID(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedPreviousIDs := make(chan string, 2)
	releaseServer := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		for i := 0; i < 2; i++ {
			_, payload, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Errorf("read upstream websocket message: %v", errRead)
				return
			}
			capturedPreviousIDs <- ojson.GetBytes(payload, "previous_response_id").String()
			completed := []byte(`{"type":"response.completed","response":{"id":"resp-real","output":[{"id":"msg_resp-real","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`)
			if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
				t.Errorf("write completed websocket message: %v", errWrite)
				return
			}
		}
		<-releaseServer
	}))
	defer server.Close()
	defer close(releaseServer)

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-id-map-no-prev",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-id-map-no-prev-session",
		},
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	runRequest := func(content string) (string, string) {
		body := []byte(fmt.Sprintf(`{"model":"grok-4.3","input":[{"type":"message","role":"user","content":%q}]}`, content))
		result, err := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "grok-4.3", Payload: body}, opts)
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v", err)
		}
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				t.Fatal("stream closed before completed chunk")
			}
			if chunk.Err != nil {
				t.Fatalf("chunk error = %v", chunk.Err)
			}
			payload := bytes.TrimSpace(chunk.Payload)
			return ojson.GetBytes(payload, "response.id").String(),
				ojson.GetBytes(payload, "response.output.0.id").String()
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for completed chunk")
		}
		return "", ""
	}

	firstDownstreamID, firstOutputID := runRequest("first")
	if firstDownstreamID != "resp-real" {
		t.Fatalf("first downstream id = %q, want resp-real", firstDownstreamID)
	}
	if firstOutputID != "msg_resp-real" {
		t.Fatalf("first output item id = %q, want msg_resp-real", firstOutputID)
	}
	if firstUpstreamPrevious := <-capturedPreviousIDs; firstUpstreamPrevious != "" {
		t.Fatalf("first upstream previous_response_id = %q, want empty", firstUpstreamPrevious)
	}

	secondDownstreamID, secondOutputID := runRequest("second")
	if secondDownstreamID == "" || secondDownstreamID == "resp-real" {
		t.Fatalf("second downstream id = %q, want synthetic id different from resp-real", secondDownstreamID)
	}
	if secondOutputID == "msg_resp-real" || !strings.Contains(secondOutputID, secondDownstreamID) {
		t.Fatalf("second output item id = %q, want rewritten id containing %q", secondOutputID, secondDownstreamID)
	}
	if secondUpstreamPrevious := <-capturedPreviousIDs; secondUpstreamPrevious != "" {
		t.Fatalf("second upstream previous_response_id = %q, want empty", secondUpstreamPrevious)
	}
}

func TestXAIWebsocketsExecuteStreamReplaysTranscriptWhenAuthChanges(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	type capturedRequest struct {
		authorization string
		payload       []byte
	}
	captured := make(chan capturedRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil {
				t.Errorf("close upstream websocket: %v", errClose)
			}
		}()

		for {
			_, payload, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			authorization := r.Header.Get("Authorization")
			captured <- capturedRequest{authorization: authorization, payload: bytes.Clone(payload)}
			responseID := "resp-auth-a"
			if strings.Contains(authorization, "token-c") {
				responseID = "resp-auth-c"
			}
			completed := []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"output":[{"type":"message","id":%q,"role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}`, responseID, "msg-"+responseID))
			if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
				t.Errorf("write completed websocket message: %v", errWrite)
				return
			}
		}
	}))
	defer server.Close()
	rejectedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "rejected", http.StatusUnauthorized)
	}))
	defer rejectedServer.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{Payload: config.PayloadConfig{
		Replace:  []config.PayloadReplaceRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Target: config.PayloadReplaceTarget{Role: "user", All: true}, Replacements: []config.PayloadReplacement{{"hero": "hero!"}}}},
		Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*", Match: []map[string]any{{"input.0.content": "hero"}}}}, Params: map[string]any{"instructions": "fresh-history"}}},
	}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	defer exec.CloseExecutionSession("xai-auth-switch-session")

	newAuth := func(id string, token string, baseURL string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       id,
			Provider: "xai",
			Attributes: map[string]string{
				"base_url":   baseURL,
				"websockets": "true",
			},
			Metadata: map[string]any{"access_token": token},
		}
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-auth-switch-session",
		},
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	runRequest := func(auth *cliproxyauth.Auth, body []byte) []byte {
		result, errExecute := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "grok-4.3", Payload: body}, opts)
		if errExecute != nil {
			t.Fatalf("ExecuteStream() error = %v", errExecute)
		}
		var completed []byte
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			if ojson.GetBytes(chunk.Payload, "type").String() == "response.completed" {
				completed = bytes.Clone(chunk.Payload)
			}
		}
		if len(completed) == 0 {
			t.Fatal("stream did not return response.completed")
		}
		return completed
	}

	firstCompleted := runRequest(newAuth("auth-a", "token-a", server.URL), []byte(`{"model":"grok-4.3","input":[{"type":"message","id":"user-1","role":"user","content":"hero"}]}`))
	firstResponseID := ojson.GetBytes(firstCompleted, "response.id").String()
	if firstResponseID != "resp-auth-a" {
		t.Fatalf("first response ID = %q, want resp-auth-a", firstResponseID)
	}
	firstUpstream := <-captured
	if firstUpstream.authorization != "Bearer token-a" {
		t.Fatalf("first Authorization = %q, want Bearer token-a", firstUpstream.authorization)
	}

	secondBody := []byte(fmt.Sprintf(`{"model":"grok-4.3","previous_response_id":%q,"input":[{"type":"message","id":"user-2","role":"user","content":"hero"}]}`, firstResponseID))
	beforeFailure := getXAIWebsocketIDState(exec.idStore, "xai-auth-switch-session").snapshotTranscriptInput()
	if _, errExecute := exec.ExecuteStream(ctx, newAuth("auth-b", "token-b", rejectedServer.URL), cliproxyexecutor.Request{Model: "grok-4.3", Payload: secondBody}, opts); errExecute == nil {
		t.Fatal("expected auth B websocket handshake to fail")
	}
	if after := getXAIWebsocketIDState(exec.idStore, "xai-auth-switch-session").snapshotTranscriptInput(); !bytes.Equal(beforeFailure, after) {
		t.Fatalf("failed handshake committed history: %s", after)
	}
	secondCompleted := runRequest(newAuth("auth-c", "token-c", server.URL), secondBody)
	secondUpstream := <-captured
	if secondUpstream.authorization != "Bearer token-c" {
		t.Fatalf("second successful Authorization = %q, want Bearer token-c", secondUpstream.authorization)
	}
	if ojson.GetBytes(secondUpstream.payload, "previous_response_id").Exists() {
		t.Fatalf("previous_response_id was sent after auth switch: %s", secondUpstream.payload)
	}
	input := ojson.GetBytes(secondUpstream.payload, "input").Array()
	if len(input) != 3 {
		t.Fatalf("replayed input len = %d, want 3: %s", len(input), secondUpstream.payload)
	}
	if input[0].Get("id").String() != "user-1" || input[1].Get("id").String() != "msg-resp-auth-a" || input[2].Get("id").String() != "user-2" {
		t.Fatalf("unexpected replayed input: %s", secondUpstream.payload)
	}
	for turn := 3; turn <= 5; turn++ {
		if input[0].Get("content").String() != "hero!" || input[2].Get("content").String() != "hero!" {
			t.Fatalf("replay did not start from unconfigured users: %s", secondUpstream.payload)
		}
		if ojson.GetBytes(secondUpstream.payload, "instructions").String() != "fresh-history" {
			t.Fatalf("conditional rule did not see fresh history: %s", secondUpstream.payload)
		}
		body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"message","id":"user-%d","role":"user","content":"hero"}]}`, ojson.GetBytes(secondCompleted, "response.id").String(), turn))
		secondCompleted = runRequest(newAuth(fmt.Sprintf("auth-%d", turn), "token-c", server.URL), body)
		secondUpstream = <-captured
		input = ojson.GetBytes(secondUpstream.payload, "input").Array()
		if len(input) != turn*2-1 {
			t.Fatalf("replay count = %d: %s", len(input), secondUpstream.payload)
		}
		if bytes.Contains(secondUpstream.payload, []byte("hero!!")) {
			t.Fatalf("replacement accumulated: %s", secondUpstream.payload)
		}
	}
}

func TestXAIWebsocketsExecuteStreamCompactionTriggerUsesHTTPCompactWithRecordedContext(t *testing.T) {
	nativeEncryptedContent := testValidGrokEncryptedContent()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedWebsocketPayload := make(chan []byte, 1)
	capturedCompactPayload := make(chan []byte, 1)
	compactResponse := []byte(fmt.Sprintf(`{"id":"resp_compact","model":"grok-4.3","output":[{"type":"compaction","encrypted_content":%q}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`, nativeEncryptedContent))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade websocket: %v", err)
				return
			}
			defer func() { _ = conn.Close() }()

			for i := 0; i < 5; i++ {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, payload, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Errorf("read upstream websocket message: %v", errRead)
					return
				}
				capturedWebsocketPayload <- bytes.Clone(payload)
				completed := []byte(`{"type":"response.completed","response":{"id":"resp-real","output":[{"type":"message","id":"out-1","role":"assistant","content":"first answer"}],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`)
				if i >= 1 {
					completed = []byte(`{"type":"response.completed","response":{"id":"resp-after-compact","output":[{"type":"message","id":"out-2","role":"assistant","content":"second answer"}],"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`)
				}
				if xaiWebsocketGenerateFalse(payload) {
					completed = []byte(`{"type":"response.created","response":{"id":"warmup","output":[]}}`)
				}
				if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
					t.Errorf("write completed websocket message: %v", errWrite)
					return
				}
			}
		case "/responses/compact":
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read compact body: %v", errRead)
				return
			}
			capturedCompactPayload <- bytes.Clone(body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(compactResponse)
		default:
			t.Errorf("path = %q, want /responses", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{Payload: config.PayloadConfig{Replace: []config.PayloadReplaceRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Target: config.PayloadReplaceTarget{Role: "user", All: true}, Replacements: []config.PayloadReplacement{{"hero": "hero!"}}}}}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-compaction",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-compaction-session",
		},
	}

	result, err := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","stream":true,"input":[{"type":"message","id":"msg-1","role":"user","content":"hero"}]}`),
	}, opts)
	if err != nil {
		t.Fatalf("ExecuteStream first turn error: %v", err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}

	select {
	case payload := <-capturedWebsocketPayload:
		if got := ojson.GetBytes(payload, "type").String(); got != "response.create" {
			t.Fatalf("type = %q, want response.create; payload=%s", got, payload)
		}
		input := ojson.GetBytes(payload, "input")
		if !input.IsArray() || len(input.Array()) != 1 {
			t.Fatalf("input = %s, want one first-turn item", input.Raw)
		}
		if ojson.GetBytes(payload, "stream").Exists() {
			t.Fatalf("stream must be omitted for xAI websocket payload: %s", payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream websocket payload")
	}

	compactResult, err := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","stream":true,"previous_response_id":"resp-real-xai-1","input":[{"type":"compaction_trigger"}]}`),
	}, opts)
	if err != nil {
		t.Fatalf("ExecuteStream compaction trigger error: %v", err)
	}
	for chunk := range compactResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("compact stream chunk error = %v", chunk.Err)
		}
	}

	select {
	case payload := <-capturedCompactPayload:
		if xaiInputHasItemType(payload, "compaction_trigger") {
			t.Fatalf("compaction_trigger reached xai compact body: %s", payload)
		}
		input := ojson.GetBytes(payload, "input")
		if !input.IsArray() || len(input.Array()) != 2 {
			t.Fatalf("compact input = %s, want first request input plus response output", input.Raw)
		}
		if got := input.Array()[0].Get("content").String(); got != "hero!" {
			t.Fatalf("compaction re-applied rules to configured history: %s", payload)
		}
		if got := input.Array()[0].Get("id").String(); got != "msg-1" {
			t.Fatalf("compact input[0].id = %q, want msg-1; payload=%s", got, payload)
		}
		if got := input.Array()[1].Get("id").String(); got != "out-1" {
			t.Fatalf("compact input[1].id = %q, want out-1; payload=%s", got, payload)
		}
		if got := ojson.GetBytes(payload, "previous_response_id").String(); got != "" {
			t.Fatalf("compact previous_response_id = %q, want empty; payload=%s", got, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for compact HTTP payload")
	}

	nextResult, err := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","stream":true,"previous_response_id":"resp_compact","input":[{"type":"message","id":"msg-2","role":"user","content":"hero"}]}`),
	}, opts)
	if err != nil {
		t.Fatalf("ExecuteStream post-compaction turn error: %v", err)
	}
	for chunk := range nextResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("post-compaction stream chunk error = %v", chunk.Err)
		}
	}
	select {
	case payload := <-capturedWebsocketPayload:
		if got := ojson.GetBytes(payload, "previous_response_id").String(); got != "" {
			t.Fatalf("post-compaction previous_response_id = %q, want empty; payload=%s", got, payload)
		}
		input := ojson.GetBytes(payload, "input")
		if !input.IsArray() || len(input.Array()) != 2 {
			t.Fatalf("post-compaction input = %s, want compaction item plus new message", input.Raw)
		}
		if got := input.Array()[0].Get("type").String(); got != "compaction" {
			t.Fatalf("post-compaction input[0].type = %q, want compaction; payload=%s", got, payload)
		}
		if got := input.Array()[0].Get("encrypted_content").String(); got != nativeEncryptedContent {
			t.Fatalf("post-compaction input[0].encrypted_content = %q, want native sample; payload=%s", got, payload)
		}
		if got := input.Array()[1].Get("id").String(); got != "msg-2" {
			t.Fatalf("post-compaction input[1].id = %q, want msg-2; payload=%s", got, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-compaction websocket payload")
	}
	for _, frame := range []struct {
		kind        string
		generate    bool
		wantInput   int
		wantHistory int
	}{
		{"response.append", false, 1, 4},
		{"response.append", true, 1, 6},
		{"response.create", true, 1, 2},
	} {
		doc := ojson.NewDocString(`{"input":[{"type":"message","role":"user","content":"hero"}]}`)
		_ = doc.Set("type", frame.kind)
		_ = doc.Set("generate", frame.generate)
		result, errFrame := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(t.Context()), auth, cliproxyexecutor.Request{Model: "grok-4.3", Payload: doc.Bytes()}, opts)
		if errFrame != nil {
			t.Fatal(errFrame)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
		sent := <-capturedWebsocketPayload
		if ojson.GetBytes(sent, "input.#").Int() != int64(frame.wantInput) || ojson.GetBytes(sent, "input.0.content").String() != "hero!" {
			t.Fatalf("invalid post-compaction frame: %s", sent)
		}
		history := getXAIWebsocketIDState(exec.idStore, "xai-compaction-session").snapshotTranscriptInput()
		if len(ojson.ParseBytes(history).Array()) != frame.wantHistory || bytes.Contains(history, []byte("hero!")) {
			t.Fatalf("invalid unconfigured history after %s generate=%v: %s", frame.kind, frame.generate, history)
		}
	}
}

func TestXAIWebsocketPostCompactionAppendWithoutPreviousReplaysCompactedTranscript(t *testing.T) {
	store := &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	state := getXAIWebsocketIDState(store, "post-compaction-append-session")
	state.replaceTranscriptWithItems([]byte(`{"type":"compaction","encrypted_content":"compact-state"}`))
	state.mapDownstreamToUpstream("resp-compact", "")

	fullReset := []byte(`{"type":"response.create","model":"grok-4.3","input":[{"type":"message","id":"msg-full"}]}`)
	fullMapper := newXAIWebsocketRequestIDMapper(store, "post-compaction-append-session", fullReset)
	if full := fullMapper.upstreamRequestPayload(fullReset); len(ojson.GetBytes(full, "input").Array()) != 1 {
		t.Fatalf("self-contained response.create unexpectedly replayed compacted transcript: %s", full)
	}

	payload := []byte(`{"type":"response.append","model":"grok-4.3","input":[{"type":"message","id":"msg-2","role":"user","content":"second"}]}`)
	mapper := newXAIWebsocketRequestIDMapper(store, "post-compaction-append-session", payload)
	got := mapper.upstreamRequestPayload(payload)
	input := ojson.GetBytes(got, "input").Array()
	if len(input) != 2 {
		t.Fatalf("post-compaction append input len = %d, want 2: %s", len(input), got)
	}
	if gotType := input[0].Get("type").String(); gotType != "compaction" {
		t.Fatalf("post-compaction append input[0].type = %q, want compaction: %s", gotType, got)
	}
	if gotID := input[1].Get("id").String(); gotID != "msg-2" {
		t.Fatalf("post-compaction append input[1].id = %q, want msg-2: %s", gotID, got)
	}

	state.recordTranscriptTurn(xaiJSONRawMessages(ojson.GetBytes(got, "input")), []byte(`{"type":"response.completed","response":{"id":"resp-after-compact","output":[{"type":"message","id":"out-2"}]}}`), true)
	nextPayload := []byte(`{"type":"response.create","model":"grok-4.3","input":[{"type":"message","id":"msg-3"}]}`)
	nextMapper := newXAIWebsocketRequestIDMapper(store, "post-compaction-append-session", nextPayload)
	next := nextMapper.upstreamRequestPayload(nextPayload)
	if nextInput := ojson.GetBytes(next, "input").Array(); len(nextInput) != 1 || nextInput[0].Get("id").String() != "msg-3" {
		t.Fatalf("compacted transcript replay was not cleared after success: %s", next)
	}
}

func TestXAIWebsocketPostCompactionWarmupPreservesTranscriptForLaterCompaction(t *testing.T) {
	store := &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	state := getXAIWebsocketIDState(store, "warmup-reset-session")
	state.replaceTranscriptWithItems([]byte(`{"type":"compaction","encrypted_content":"compact-state"}`))

	warmupPayload := []byte(`{"type":"response.append","model":"grok-4.3","generate":false,"input":[{"type":"message","id":"warmup-context"}]}`)
	warmupMapper := newXAIWebsocketRequestIDMapper(store, "warmup-reset-session", warmupPayload)
	warmupUpstream := warmupMapper.upstreamRequestPayload(warmupPayload)
	if !warmupMapper.replayedCompactedTranscript {
		t.Fatal("post-compaction warmup did not mark full transcript replay")
	}
	state.recordTranscriptTurn(
		xaiJSONRawMessages(ojson.GetBytes(warmupUpstream, "input")),
		[]byte(`{"type":"response.completed","response":{"id":"resp-warmup","output":[]}}`),
		true,
	)

	appendPayload := []byte(`{"type":"response.append","model":"grok-4.3","input":[{"type":"message","id":"msg-after-warmup"}]}`)
	appendMapper := newXAIWebsocketRequestIDMapper(store, "warmup-reset-session", appendPayload)
	appendUpstream := appendMapper.upstreamRequestPayload(appendPayload)
	input := ojson.GetBytes(appendUpstream, "input").Array()
	if len(input) != 1 || input[0].Get("id").String() != "msg-after-warmup" {
		t.Fatalf("warmup retained pending replay instead of native append: %s", appendUpstream)
	}
	state.recordTranscriptTurn(
		xaiJSONRawMessages(ojson.GetBytes(appendUpstream, "input")),
		[]byte(`{"type":"response.completed","response":{"id":"resp-after-warmup","output":[{"type":"message","id":"out-after-warmup"}]}}`),
		false,
	)

	transcript := ojson.ParseBytes(state.snapshotTranscriptInput()).Array()
	wantTypes := []string{"compaction", "message", "message", "message"}
	if len(transcript) != len(wantTypes) {
		t.Fatalf("post-warmup transcript len = %d, want %d: %s", len(transcript), len(wantTypes), state.snapshotTranscriptInput())
	}
	for i, wantType := range wantTypes {
		if gotType := transcript[i].Get("type").String(); gotType != wantType {
			t.Fatalf("post-warmup transcript[%d].type = %q, want %q: %s", i, gotType, wantType, state.snapshotTranscriptInput())
		}
	}
}

func TestXAIWebsocketEmptyFullResetClearsPendingCompactionReplay(t *testing.T) {
	store := &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	state := getXAIWebsocketIDState(store, "empty-reset-session")
	state.replaceTranscriptWithItems([]byte(`{"type":"compaction","encrypted_content":"stale-compact-state"}`))
	state.recordTranscriptTurn(
		nil,
		[]byte(`{"type":"response.completed","response":{"id":"resp-empty","output":[]}}`),
		true,
	)

	appendPayload := []byte(`{"type":"response.append","model":"grok-4.3","input":[{"type":"message","id":"msg-new"}]}`)
	mapper := newXAIWebsocketRequestIDMapper(store, "empty-reset-session", appendPayload)
	got := mapper.upstreamRequestPayload(appendPayload)
	input := ojson.GetBytes(got, "input").Array()
	if len(input) != 1 || input[0].Get("id").String() != "msg-new" {
		t.Fatalf("empty full reset retained stale compaction replay: %s", got)
	}
}

func TestValidateXAIWebsocketCompactionResponse(t *testing.T) {
	valid := []byte(`{"id":"resp_compact","output":[{"type":"compaction","encrypted_content":"opaque-state"}]}`)
	responseID, item, err := validateXAIWebsocketCompactionResponse(valid)
	if err != nil {
		t.Fatalf("valid compaction response error: %v", err)
	}
	if responseID != "resp_compact" || ojson.GetBytes(item, "encrypted_content").String() != "opaque-state" {
		t.Fatalf("validated compaction response = id:%q item:%s", responseID, item)
	}

	for _, payload := range [][]byte{
		nil,
		[]byte(`{}`),
		[]byte(`{"id":"resp_empty","output":[]}`),
		[]byte(`{"id":123,"output":[{"type":"compaction","encrypted_content":"opaque"}]}`),
		[]byte(`{"id":"resp_object","output":{"0":{"type":"compaction","encrypted_content":"opaque"}}}`),
		[]byte(`{"id":"resp_numeric_state","output":[{"type":"compaction","encrypted_content":123}]}`),
		[]byte(`{"id":"resp_missing_state","output":[{"type":"compaction"}]}`),
	} {
		if _, _, errInvalid := validateXAIWebsocketCompactionResponse(payload); errInvalid == nil {
			t.Fatalf("invalid compaction response accepted: %s", payload)
		}
	}
}

func TestBuildXAIWebsocketRequestBodySetsStoreAndKeepsPromptCacheKey(t *testing.T) {
	body := []byte(`{"model":"grok-4.3","stream":true,"stream_options":{"include_usage":true},"background":true,"prompt_cache_key":"cache-1","previous_response_id":"resp-prev","instructions":"system prompt","input":[{"type":"message","role":"user","content":"hello"}]}`)

	doc := ojson.NewDoc(body)
	normalizeXAIWebsocketRequestDoc(doc)
	payload := buildXAIWebsocketRequestBodyDoc(doc)

	if got := ojson.GetBytes(payload, "type").String(); got != "response.create" {
		t.Fatalf("type = %q, want response.create; payload=%s", got, payload)
	}
	if ojson.GetBytes(payload, "stream").Exists() {
		t.Fatalf("stream must be omitted for xAI websocket payload: %s", payload)
	}
	if ojson.GetBytes(payload, "stream_options").Exists() {
		t.Fatalf("stream_options must be omitted for xAI websocket payload: %s", payload)
	}
	if ojson.GetBytes(payload, "background").Exists() {
		t.Fatalf("background must be omitted for xAI websocket payload: %s", payload)
	}
	if got := ojson.GetBytes(payload, "prompt_cache_key").String(); got != "cache-1" {
		t.Fatalf("prompt_cache_key = %q, want cache-1; payload=%s", got, payload)
	}
	if got := ojson.GetBytes(payload, "store").Bool(); !got {
		t.Fatalf("store = false, want true; payload=%s", payload)
	}
	if ojson.GetBytes(payload, "instructions").Exists() {
		t.Fatalf("instructions must be omitted when previous_response_id is set: %s", payload)
	}
}

func TestXAIWebsocketsExecuteStreamCompletesGenerateFalseWarmup(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedPayload := make(chan []byte, 1)
	releaseServer := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		capturedPayload <- bytes.Clone(payload)
		created := []byte(`{"type":"response.created","response":{"id":"resp-warmup-1","object":"response","status":"in_progress","output":[]}}`)
		if errWrite := conn.WriteMessage(websocket.TextMessage, created); errWrite != nil {
			t.Errorf("write created websocket message: %v", errWrite)
			return
		}
		<-releaseServer
	}))
	defer server.Close()
	defer close(releaseServer)

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-warmup",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","generate":false,"input":[{"type":"message","role":"user","content":"warm up"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	select {
	case payload := <-capturedPayload:
		if got := ojson.GetBytes(payload, "generate").Bool(); got {
			t.Fatalf("generate = true, want false; payload=%s", payload)
		}
		if got := ojson.GetBytes(payload, "type").String(); got != "response.create" {
			t.Fatalf("type = %q, want response.create; payload=%s", got, payload)
		}
		if got := ojson.GetBytes(payload, "store").Bool(); !got {
			t.Fatalf("store = false, want true; payload=%s", payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream websocket payload")
	}

	var gotTypes []string
	for {
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				if len(gotTypes) != 2 {
					t.Fatalf("event types = %v, want response.created and response.completed", gotTypes)
				}
				return
			}
			if chunk.Err != nil {
				t.Fatalf("chunk error = %v", chunk.Err)
			}
			gotTypes = append(gotTypes, ojson.GetBytes(bytes.TrimSpace(chunk.Payload), "type").String())
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for warmup stream to close; event types so far: %v", gotTypes)
		}
	}
}

func TestXAIWebsocketsExecuteStreamHandshakeFreeUsageExhaustedSetsRetryAfter(t *testing.T) {
	body := []byte(`{"code":"subscription:free-usage-exhausted","error":"You've used all the included free usage for now."}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		if _, errWrite := w.Write(body); errWrite != nil {
			t.Errorf("write handshake rejection: %v", errWrite)
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-free-usage",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","input":"hello"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}

	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())
	_, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err == nil {
		t.Fatal("ExecuteStream() error = nil, want handshake rejection")
	}
	if !cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatal("429 websocket handshake was not marked as an upstream attempt")
	}
	status, ok := err.(interface{ StatusCode() int })
	if !ok || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %#v, want 429", err)
	}
	retryable, ok := err.(interface{ RetryAfter() *time.Duration })
	if !ok || retryable.RetryAfter() == nil {
		t.Fatalf("expected RetryAfter for free-usage-exhausted handshake error: %#v", err)
	}
	if got := *retryable.RetryAfter(); got != 24*time.Hour {
		t.Fatalf("RetryAfter = %v, want 24h", got)
	}
	if got := err.Error(); got != string(body) {
		t.Fatalf("error payload = %q, want %q", got, body)
	}
}

func TestParseXAIWebsocketErrorFreeUsageExhaustedSetsRetryAfter(t *testing.T) {
	payload := []byte(`{"type":"error","status":429,"error":{"code":"subscription:free-usage-exhausted","message":"You've used all the included free usage for now."}}`)
	err, ok := parseXAIWebsocketError(payload)
	if !ok {
		t.Fatal("expected xAI websocket error")
	}

	retryable, ok := err.(interface{ RetryAfter() *time.Duration })
	if !ok || retryable.RetryAfter() == nil {
		t.Fatalf("expected RetryAfter for free-usage-exhausted websocket event: %#v", err)
	}
	if got := *retryable.RetryAfter(); got != 24*time.Hour {
		t.Fatalf("RetryAfter = %v, want 24h", got)
	}
	parsed := ojson.Parse(err.Error())
	if got := parsed.Get("status").Int(); got != http.StatusTooManyRequests {
		t.Fatalf("error status = %d, want 429; payload=%s", got, err)
	}
	if got := parsed.Get("error.code").String(); got != "subscription:free-usage-exhausted" {
		t.Fatalf("error code = %q, want free-usage-exhausted; payload=%s", got, err)
	}
}

func TestParseXAIWebsocketErrorBadCredentialsRemapsToUnauthorized(t *testing.T) {
	payload := []byte(`{"type":"error","status":403,"headers":{"x-request-id":"req-bad-credentials"},"error":{"code":"unauthenticated:bad-credentials","message":"The OAuth2 access token could not be validated."}}`)
	err, ok := parseXAIWebsocketError(payload)
	if !ok {
		t.Fatal("expected xAI websocket error")
	}

	status, okStatus := err.(interface{ StatusCode() int })
	if !okStatus || status.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("status = %#v, want 401", err)
	}
	headerSource, okHeaders := err.(interface{ Headers() http.Header })
	if !okHeaders {
		t.Fatalf("expected websocket error to preserve headers, got %#v", err)
	}
	if got := headerSource.Headers().Get("x-request-id"); got != "req-bad-credentials" {
		t.Fatalf("x-request-id = %q, want req-bad-credentials", got)
	}
	parsed := ojson.Parse(err.Error())
	if got := parsed.Get("error.code").String(); got != "unauthenticated:bad-credentials" {
		t.Fatalf("error code = %q, want unauthenticated:bad-credentials; payload=%s", got, err)
	}
}

func TestParseXAIWebsocketBareErrorBadCredentialsRemapsToUnauthorized(t *testing.T) {
	payload := []byte(`{"status":403,"error":{"code":"unauthenticated:bad-credentials","message":"The OAuth2 access token could not be validated."}}`)
	err, ok := parseXAIWebsocketError(payload)
	if !ok {
		t.Fatal("expected bare xAI websocket error")
	}

	status, okStatus := err.(interface{ StatusCode() int })
	if !okStatus || status.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("status = %#v, want 401", err)
	}
}

func TestParseXAIWebsocketBareErrorFreeUsageExhaustedSetsRetryAfter(t *testing.T) {
	payload := []byte(`{"status":429,"error":{"code":"subscription:free-usage-exhausted","message":"You've used all the included free usage for now."}}`)
	err, ok := parseXAIWebsocketError(payload)
	if !ok {
		t.Fatal("expected bare xAI websocket error")
	}

	retryable, ok := err.(interface{ RetryAfter() *time.Duration })
	if !ok || retryable.RetryAfter() == nil {
		t.Fatalf("expected RetryAfter for bare free-usage-exhausted websocket event: %#v", err)
	}
	if got := *retryable.RetryAfter(); got != 24*time.Hour {
		t.Fatalf("RetryAfter = %v, want 24h", got)
	}
	parsed := ojson.Parse(err.Error())
	if got := parsed.Get("type").String(); got != "error" {
		t.Fatalf("error type = %q, want error; payload=%s", got, err)
	}
	if got := parsed.Get("error.code").String(); got != "subscription:free-usage-exhausted" {
		t.Fatalf("error code = %q, want free-usage-exhausted; payload=%s", got, err)
	}
}

func TestXAIWebsocketsExecuteStreamStopsOnBareErrorPayload(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	releaseServer := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		payload := []byte(`{"error":{"message":"Request validation error: {\"code\":\"400\",\"error\":\"Argument not supported: instructions and previous_response_id together\"}","type":"api_error"}}`)
		if errWrite := conn.WriteMessage(websocket.TextMessage, payload); errWrite != nil {
			t.Errorf("write error websocket message: %v", errWrite)
			return
		}
		<-releaseServer
	}))
	defer server.Close()
	defer close(releaseServer)

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-error",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","input":"hello"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}

	select {
	case chunk, ok := <-result.Chunks:
		if !ok {
			t.Fatal("stream closed before error chunk")
		}
		if chunk.Err == nil {
			t.Fatalf("chunk error = nil, want upstream error; payload=%s", chunk.Payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bare upstream error")
	}
}

func TestXAIWebsocketsCompactionTriggerFreshSessionFallback(t *testing.T) {
	capturedCompactPayload := make(chan []byte, 4)
	compactResponse := []byte(`{"id":"resp_compact_fresh","output":[{"id":"cmp-1","type":"compaction","encrypted_content":"ZW5jcnlwdGVk"}]}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses/compact":
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read compact body: %v", errRead)
				return
			}
			capturedCompactPayload <- bytes.Clone(body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(compactResponse)
		default:
			t.Errorf("path = %q, want /responses/compact", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-compaction-fresh",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}

	// 1. Fresh session with payload input containing history + compaction_trigger (and a previous_response_id that should be dropped)
	optsInput := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-compaction-fresh-input-session",
		},
	}
	compactResult, err := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","stream":true,"previous_response_id":"resp-should-be-dropped","input":[{"type":"message","id":"msg-fresh-1","role":"user","content":"hello"},{"type":"compaction_trigger"}]}`),
	}, optsInput)
	if err != nil {
		t.Fatalf("ExecuteStream fresh session with payload input error: %v", err)
	}
	for chunk := range compactResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("compact stream chunk error = %v", chunk.Err)
		}
	}
	select {
	case payload := <-capturedCompactPayload:
		if xaiInputHasItemType(payload, "compaction_trigger") {
			t.Fatalf("compaction_trigger reached xai compact body: %s", payload)
		}
		input := ojson.GetBytes(payload, "input")
		if !input.IsArray() || len(input.Array()) != 1 {
			t.Fatalf("compact input = %s, want 1 item", input.Raw)
		}
		if got := input.Array()[0].Get("id").String(); got != "msg-fresh-1" {
			t.Fatalf("compact input[0].id = %q, want msg-fresh-1; payload=%s", got, payload)
		}
		if got := ojson.GetBytes(payload, "previous_response_id").String(); got != "" {
			t.Fatalf("compact previous_response_id = %q, want empty; payload=%s", got, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for compact HTTP payload")
	}

	// 2. Fresh session with previous_response_id and trigger-only input
	optsPrev := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-compaction-fresh-prev-session",
		},
	}
	compactResultPrev, err := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","stream":true,"previous_response_id":"resp-prev-123","input":[{"type":"compaction_trigger"}]}`),
	}, optsPrev)
	if err != nil {
		t.Fatalf("ExecuteStream fresh session with previous_response_id error: %v", err)
	}
	for chunk := range compactResultPrev.Chunks {
		if chunk.Err != nil {
			t.Fatalf("compact stream chunk error = %v", chunk.Err)
		}
	}
	select {
	case payload := <-capturedCompactPayload:
		if xaiInputHasItemType(payload, "compaction_trigger") {
			t.Fatalf("compaction_trigger reached xai compact body: %s", payload)
		}
		if got := ojson.GetBytes(payload, "previous_response_id").String(); got != "resp-prev-123" {
			t.Fatalf("compact previous_response_id = %q, want resp-prev-123; payload=%s", got, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for compact HTTP payload")
	}

	// 3. Fresh session with only compaction_trigger (no messages, no previous_response_id) returns 400
	optsEmpty := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-compaction-fresh-empty-session",
		},
	}
	_, errEmpty := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","stream":true,"input":[{"type":"compaction_trigger"}]}`),
	}, optsEmpty)
	if errEmpty == nil || !strings.Contains(errEmpty.Error(), "xai websocket compaction context is empty") {
		t.Fatalf("ExecuteStream empty context error = %v, want compaction context is empty", errEmpty)
	}
	statusError, okStatus := errEmpty.(interface{ StatusCode() int })
	if !okStatus || statusError.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error status = %v, want %d", errEmpty, http.StatusBadRequest)
	}
}

func TestConfigureXAIWebsocketConnResetsTerminalErrorOnReplacement(t *testing.T) {
	oldConn := &websocket.Conn{}
	newConn := &websocket.Conn{}
	sess := &codexWebsocketSession{conn: oldConn}
	oldErr := errors.New("old connection terminated")
	if !sess.markTerminalError(oldConn, oldErr) {
		t.Fatal("old connection terminal error was not recorded")
	}

	sess.connMu.Lock()
	sess.conn = newConn
	sess.connMu.Unlock()
	configureXAIWebsocketConn(sess, newConn)

	sess.activeMu.Lock()
	terminalConn, terminalErr := sess.terminalConn, sess.terminalErr
	sess.activeMu.Unlock()
	if terminalErr != nil {
		t.Fatalf("terminal error after configuring replacement = %v, want nil", terminalErr)
	}
	if terminalConn != newConn {
		t.Fatal("terminal state still references the old connection after replacement")
	}
	if sess.markTerminalError(oldConn, oldErr) {
		t.Fatal("old connection overwrote the replacement terminal state")
	}

	newErr := errors.New("replacement connection terminated")
	if !sess.markTerminalError(newConn, newErr) {
		t.Fatal("replacement connection terminal error was not recorded")
	}
	readCh := sess.activate(newConn)
	select {
	case event, ok := <-readCh:
		if !ok || event.conn != newConn || !errors.Is(event.err, newErr) {
			t.Fatalf("replacement terminal event = %#v, want replacement connection error", event)
		}
	default:
		t.Fatal("replacement connection terminal error was not replayed")
	}
}

func TestXAIWebsockets_PingHandlerDoesNotBlockOnWriteMu(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	serverConnCh := make(chan *websocket.Conn, 1)
	pongReceived := make(chan string, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		conn.SetPongHandler(func(appData string) error {
			pongReceived <- appData
			return nil
		})
		serverConnCh <- conn
		for {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientConn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket failed: %v", errDial)
	}
	defer func() { _ = clientConn.Close() }()

	serverConn := <-serverConnCh
	defer func() { _ = serverConn.Close() }()

	sess := &codexWebsocketSession{sessionID: "test-xai-keepalive"}
	configureXAIWebsocketConn(sess, clientConn)

	// Start client read loop so it processes control frames.
	go func() {
		for {
			if _, _, errRead := clientConn.ReadMessage(); errRead != nil {
				return
			}
		}
	}()

	// Simulate an active application message write holding writeMu.
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()

	// Upstream sends a keepalive ping while writeMu is held.
	errPing := serverConn.WriteControl(websocket.PingMessage, []byte("xai-keepalive-ping"), time.Now().Add(time.Second))
	if errPing != nil {
		t.Fatalf("failed to send ping: %v", errPing)
	}

	// Pong must be received promptly without being starved by writeMu.
	select {
	case got := <-pongReceived:
		if got != "xai-keepalive-ping" {
			t.Fatalf("unexpected pong payload: got %q, want xai-keepalive-ping", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("pong response was blocked/starved while writeMu was held")
	}
}

func TestXAIWebsockets_KeepalivePingDuringUpload_WithSession(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	serverPongCh := make(chan string, 1)
	inWriteHook := make(chan struct{})
	var inWriteHookOnce sync.Once
	pongDeliveredDuringWrite := make(chan struct{})
	var pongDeliveredOnce sync.Once

	testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
		// A failed write is retried on a new connection, which runs the hook
		// and the handler again; a second close would panic the package run.
		inWriteHookOnce.Do(func() { close(inWriteHook) })
		select {
		case <-pongDeliveredDuringWrite:
		case <-time.After(2 * time.Second):
			t.Error("timed out waiting for pong delivery while xai payload write was held in hook")
		}
	}
	defer func() { testWebsocketWritePayloadHook = nil }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		conn.SetPongHandler(func(appData string) error {
			serverPongCh <- appData
			return nil
		})

		payloadReceived := make(chan struct{})
		go func() {
			signaled := false
			for {
				if _, _, errReadLoop := conn.ReadMessage(); errReadLoop != nil {
					return
				}
				if !signaled {
					signaled = true
					close(payloadReceived)
				}
			}
		}()

		select {
		case <-inWriteHook:
		case <-time.After(2 * time.Second):
			t.Errorf("timed out waiting for client write hook")
			return
		}

		_ = conn.WriteControl(websocket.PingMessage, []byte("xai-session-ping"), time.Now().Add(time.Second))

		select {
		case got := <-serverPongCh:
			if got != "xai-session-ping" {
				t.Errorf("unexpected pong payload: got %q, want xai-session-ping", got)
			}
			pongDeliveredOnce.Do(func() { close(pongDeliveredDuringWrite) })
		case <-time.After(2 * time.Second):
			t.Errorf("pong was not received while payload write was in progress")
			return
		}

		// The held client write is released together with the pong. Closing the
		// socket before that payload arrives fails the write with "use of closed
		// network connection", so answer only once the request is in.
		select {
		case <-payloadReceived:
		case <-time.After(2 * time.Second):
			t.Errorf("client payload never reached the server")
			return
		}
		respPayload := []byte(`{"type":"response.done","response":{"id":"resp-1","status":"completed","output":[]}}`)
		_ = conn.WriteMessage(websocket.TextMessage, respPayload)
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "auth-xai-session-ping",
		Provider: "xai",
		Attributes: map[string]string{
			"api_key":  "xai-test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4",
		Payload: []byte(`{"model":"grok-4","input":[{"type":"message","role":"user","content":"ping test"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "xai-session-ping-test",
		},
	}

	result, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() failed: %v", errStream)
	}

	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
	}
}

func TestXAIWebsockets_KeepalivePingDuringUpload_Sessionless(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	serverPongCh := make(chan string, 1)
	inWriteHook := make(chan struct{})
	var inWriteHookOnce sync.Once
	pongDeliveredDuringWrite := make(chan struct{})
	var pongDeliveredOnce sync.Once

	testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
		// A failed write is retried on a new connection, which runs the hook
		// and the handler again; a second close would panic the package run.
		inWriteHookOnce.Do(func() { close(inWriteHook) })
		select {
		case <-pongDeliveredDuringWrite:
		case <-time.After(2 * time.Second):
			t.Error("timed out waiting for pong delivery while xai sessionless payload write was held in hook")
		}
	}
	defer func() { testWebsocketWritePayloadHook = nil }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		conn.SetPongHandler(func(appData string) error {
			serverPongCh <- appData
			return nil
		})

		payloadReceived := make(chan struct{})
		go func() {
			signaled := false
			for {
				if _, _, errReadLoop := conn.ReadMessage(); errReadLoop != nil {
					return
				}
				if !signaled {
					signaled = true
					close(payloadReceived)
				}
			}
		}()

		select {
		case <-inWriteHook:
		case <-time.After(2 * time.Second):
			t.Errorf("timed out waiting for client write hook")
			return
		}

		_ = conn.WriteControl(websocket.PingMessage, []byte("xai-sessionless-ping"), time.Now().Add(time.Second))

		select {
		case got := <-serverPongCh:
			if got != "xai-sessionless-ping" {
				t.Errorf("unexpected pong payload: got %q, want xai-sessionless-ping", got)
			}
			pongDeliveredOnce.Do(func() { close(pongDeliveredDuringWrite) })
		case <-time.After(2 * time.Second):
			t.Errorf("pong was not received while payload write was in progress on sessionless connection")
			return
		}

		// The held client write is released together with the pong. Closing the
		// socket before that payload arrives fails the write with "use of closed
		// network connection", so answer only once the request is in.
		select {
		case <-payloadReceived:
		case <-time.After(2 * time.Second):
			t.Errorf("client payload never reached the server")
			return
		}
		respPayload := []byte(`{"type":"response.done","response":{"id":"resp-1","status":"completed","output":[]}}`)
		_ = conn.WriteMessage(websocket.TextMessage, respPayload)
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "auth-xai-sessionless-ping",
		Provider: "xai",
		Attributes: map[string]string{
			"api_key":  "xai-test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4",
		Payload: []byte(`{"model":"grok-4","input":[{"type":"message","role":"user","content":"ping test sessionless"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	}

	result, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() failed: %v", errStream)
	}

	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
	}
}

func TestXAIWebsocketApplyPatchTransport(t *testing.T) {
	for _, fold := range []bool{false, true} {
		for _, tc := range []struct{ downstreamWS, snapshotOnly, sparseTerminal, lateName bool }{
			{false, false, false, false}, {true, false, false, false},
			{false, true, false, false}, {true, true, false, false},
			{false, true, true, false}, {true, true, true, false},
			{false, true, false, true}, {true, true, false, true},
			{false, true, true, true}, {true, true, true, true},
		} {
			downstreamWS, snapshotOnly := tc.downstreamWS, tc.snapshotOnly
			t.Run(fmt.Sprintf("fold=%v/ws=%v/snapshotOnly=%v/sparseTerminal=%v/lateName=%v", fold, downstreamWS, snapshotOnly, tc.sparseTerminal, tc.lateName), func(t *testing.T) {
				bodies := make(chan []byte, 1)
				upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, errUpgrade := upgrader.Upgrade(w, r, nil)
					if errUpgrade != nil {
						return
					}
					defer func() {
						if errClose := conn.Close(); errClose != nil {
							t.Logf("close test websocket: %v", errClose)
						}
					}()
					_, body, errRead := conn.ReadMessage()
					if errRead != nil {
						return
					}
					bodies <- body
					name, args := "apply_patch", `{"input":"p\n中😀"}`
					if fold {
						name = "n"
						args = `{"name":"apply_patch","arguments":{"input":"p\n中😀"}}`
					}
					added := fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a","call_id":"c","name":%q,"arguments":""}}`, name)
					done := fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"a","call_id":"c","name":%q,"arguments":%q}}`, name, args)
					events := []string{added}
					if !snapshotOnly {
						events = append(events, fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"a","delta":%q}`, args))
					} else {
						// Call identity may first arrive with the omitted-arguments item completion.
						added = fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a","name":%q,"arguments":""}}`, name)
						events[0] = added
						done = fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"a","call_id":"c","name":%q}}`, name)
					}
					events = append(events, fmt.Sprintf(`{"type":"response.function_call_arguments.done","item_id":"a","arguments":%q}`, args), done, `{"type":"response.completed","response":{"id":"r","output":[]}}`)
					if tc.lateName {
						events[0] = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a"}}`
					}
					if tc.sparseTerminal {
						events[len(events)-1] = fmt.Sprintf(`{"type":"response.completed","response":{"id":"r","output":[{"type":"function_call","id":"a","call_id":"c","name":%q}]}}`, name)
					}
					for _, e := range events {
						if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(e)); errWrite != nil {
							return
						}
					}
				}))
				defer server.Close()
				tools := `[{"type":"custom","name":"apply_patch"}]`
				cfg := &config.Config{}
				if fold {
					var declarations []string
					declarations = append(declarations, `{"type":"custom","name":"apply_patch"}`)
					for i := 0; i < 205; i++ {
						declarations = append(declarations, fmt.Sprintf(`{"type":"function","name":"lookup%d","parameters":{"type":"object"}}`, i))
					}
					tools = `[{"type":"namespace","name":"n","tools":[` + strings.Join(declarations, ",") + `]}]`
				}
				exec := NewXAIWebsocketsExecutor(cfg)
				exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
				auth := &cliproxyauth.Auth{ID: "patch-ws", Provider: "xai", Attributes: map[string]string{"base_url": server.URL, "api_key": "test", "websockets": "true"}}
				ctx := t.Context()
				if downstreamWS {
					ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)
				}
				result, errExecute := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "grok-4", Payload: []byte(`{"input":[],"tools":` + tools + `}`)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
				if errExecute != nil {
					t.Fatal(errExecute)
				}
				var output, final []byte
				var lifecycle [][]byte
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					output = append(output, chunk.Payload...)
					lifecycle = append(lifecycle, applyPatchTestPayloads(chunk.Payload)...)
					payload := bytes.TrimSpace(bytes.TrimPrefix(chunk.Payload, []byte("data:")))
					if ojson.GetBytes(payload, "type").String() == "response.completed" {
						final = []byte(ojson.GetBytes(payload, "response").Raw)
					}
				}
				if !bytes.Contains(output, []byte(`"custom_tool_call"`)) || !bytes.Contains(output, []byte(`"response.custom_tool_call_input.done"`)) || !bytes.Contains(output, []byte(`"input":"p\n中😀"`)) {
					t.Fatalf("actual websocket bridge bypass: %s", output)
				}
				if snapshotOnly && bytes.Contains(output, []byte(`"response.custom_tool_call_input.delta"`)) {
					t.Fatalf("snapshot-only completion invented progress: %s", output)
				}
				var fragments []string
				if !snapshotOnly && !fold {
					fragments = []string{"p\n中😀"}
				}
				assertApplyPatchIdentityLifecycle(t, lifecycle, "a", "c", "p\n中😀", 0, fragments)
				if ojson.GetBytes(final, "output.0.type").String() != "custom_tool_call" || ojson.GetBytes(final, "output.0.input").String() != "p\n中😀" || ojson.GetBytes(final, "output.0.call_id").String() != "c" || (fold && ojson.GetBytes(final, "output.0.namespace").String() != "n") {
					t.Fatalf("terminal lost child input/identity: %s", final)
				}
				if bytes.Count(output, []byte(`"type":"response.custom_tool_call_input.done"`)) != 1 || bytes.Count(output, []byte(`"type":"response.completed"`)) != 1 {
					t.Fatalf("duplicate completion: %s", output)
				}
				body := <-bodies
				if fold {
					if ojson.GetBytes(body, "tools.0.name").String() != "n" || !strings.Contains(ojson.GetBytes(body, "tools.0.description").String(), "apply_patch") {
						t.Fatalf("dispatcher lost patch: %s", body)
					}
				} else if !ojson.GetBytes(body, "tools.0.parameters.properties.input").Exists() {
					t.Fatalf("missing patch schema: %s", body)
				}
			})
		}
	}
}

func TestXAIWebsocketApplyPatchIncompleteEOF(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil {
				t.Logf("close test websocket: %v", errClose)
			}
		}()
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"a","name":"apply_patch","arguments":""}}`))
	}))
	defer server.Close()
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	result, errExecute := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(t.Context()), &cliproxyauth.Auth{Provider: "xai", Attributes: map[string]string{"base_url": server.URL, "api_key": "test", "websockets": "true"}}, cliproxyexecutor.Request{Model: "grok-4", Payload: []byte(`{"input":[],"tools":[{"type":"custom","name":"apply_patch"}]}`)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	var output []byte
	var streamErr error
	for chunk := range result.Chunks {
		output = append(output, chunk.Payload...)
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	assertTask6PatchError(t, streamErr)
	if streamErr == nil || !bytes.Contains(output, []byte(`"type":"response.failed"`)) || bytes.Count(output, []byte(`"type":"response.failed"`)) != 1 || bytes.Contains(output, []byte(`"type":"response.completed"`)) {
		t.Fatalf("bridge EOF was not finished: %s err=%v", output, streamErr)
	}
}

func TestApplyXAIWebsocketHeaders_UserAgent(t *testing.T) {
	t.Run("defaults to Grok workspace User-Agent when downstream User-Agent is absent", func(t *testing.T) {
		headers := applyXAIWebsocketHeaders(context.Background(), nil, &cliproxyauth.Auth{Provider: "xai"}, "token", "sess-1")
		if got, want := headers.Get("User-Agent"), "xai-grok-workspace/"+xaiClientVersion(); got != want {
			t.Fatalf("User-Agent = %q, want %q", got, want)
		}
	})

	t.Run("forwards downstream User-Agent when provided", func(t *testing.T) {
		clientHeaders := http.Header{"User-Agent": []string{"ws-downstream-client/1.0"}}
		headers := applyXAIWebsocketHeaders(context.Background(), nil, &cliproxyauth.Auth{Provider: "xai"}, "token", "sess-1", clientHeaders)
		if got := headers.Get("User-Agent"); got != "ws-downstream-client/1.0" {
			t.Fatalf("User-Agent = %q, want ws-downstream-client/1.0", got)
		}
	})

	t.Run("custom header:User-Agent overrides downstream User-Agent", func(t *testing.T) {
		clientHeaders := http.Header{"User-Agent": []string{"ws-downstream-client/1.0"}}
		auth := &cliproxyauth.Auth{
			Provider: "xai",
			Attributes: map[string]string{
				"header:User-Agent": "ws-custom-ua/2.0",
			},
		}
		headers := applyXAIWebsocketHeaders(context.Background(), nil, auth, "token", "sess-1", clientHeaders)
		if got := headers.Get("User-Agent"); got != "ws-custom-ua/2.0" {
			t.Fatalf("User-Agent = %q, want ws-custom-ua/2.0", got)
		}
	})
}

func TestXAIWebsocketReconnectUpgradeRejectionRecordedWhenRequestLogDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dials.Add(1) == 1 {
			conn, errUpgrade := upgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			for {
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "9")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"xai websocket reconnect rate limited"}}`))
	}))
	defer server.Close()

	var writes atomic.Int32
	testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
		if writes.Add(1) == 1 {
			_ = conn.SetWriteDeadline(time.Now().Add(-time.Second))
		}
	}
	defer func() { testWebsocketWritePayloadHook = nil }()

	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-ws-reconnect",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"api_key":    "xai-secret-key",
			"websockets": "true",
		},
	}
	_, errExec := exec.ExecuteStream(
		ctx,
		auth,
		cliproxyexecutor.Request{
			Model:   "grok-4",
			Payload: []byte(`{"model":"grok-4","input":[{"type":"message","role":"user","content":"reconnect"}]}`),
		},
		cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Metadata: map[string]any{
				cliproxyexecutor.ExecutionSessionMetadataKey: "sess-xai-reconnect",
			},
		},
	)
	if errExec == nil {
		t.Fatal("expected ExecuteStream reconnect rejection to fail")
	}

	value, exists := ginCtx.Get(logging.DeferredAPIResponseContextKey)
	if !exists {
		t.Fatal("deferred API response was not recorded on websocket reconnect rejection")
	}
	deferred, ok := value.(logging.DeferredAPIResponse)
	if !ok || deferred == nil {
		t.Fatalf("deferred API response = %#v, want logging.DeferredAPIResponse", value)
	}
	rendered := string(deferred.RenderAPIResponse())
	for _, want := range []string{
		"=== API RESPONSE 1 ===",
		"Status: 101",
		"=== API RESPONSE 2 ===",
		"Status: 429",
		"Retry-After: 9",
		`{"error":{"message":"xai websocket reconnect rate limited"}}`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("deferred API response missing %q:\n%s", want, rendered)
		}
	}

	t.Run("reconnect transport failure without HTTP response", func(t *testing.T) {
		var transportDials atomic.Int32
		var transportServer *httptest.Server
		transportServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if transportDials.Add(1) == 1 {
				conn, errUpgrade := upgrader.Upgrade(w, r, nil)
				if errUpgrade != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				for {
					if _, _, errRead := conn.ReadMessage(); errRead != nil {
						return
					}
				}
			}
			hijacker, ok := w.(http.Hijacker)
			if ok {
				if rawConn, _, errHijack := hijacker.Hijack(); errHijack == nil {
					_ = rawConn.Close()
				}
			}
		}))
		defer transportServer.Close()

		var transportWrites atomic.Int32
		testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
			if transportWrites.Add(1) == 1 {
				_ = conn.SetWriteDeadline(time.Now().Add(-time.Second))
			}
		}
		defer func() { testWebsocketWritePayloadHook = nil }()

		subGinCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		subCtx := context.WithValue(context.Background(), "gin", subGinCtx)
		subExec := NewXAIWebsocketsExecutor(&config.Config{})
		subExec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
		_, errSub := subExec.ExecuteStream(
			subCtx,
			&cliproxyauth.Auth{
				ID:       "xai-ws-transport",
				Provider: "xai",
				Attributes: map[string]string{
					"base_url":   transportServer.URL,
					"api_key":    "xai-secret-key",
					"websockets": "true",
				},
			},
			cliproxyexecutor.Request{
				Model:   "grok-4",
				Payload: []byte(`{"model":"grok-4","input":[{"type":"message","role":"user","content":"reconnect"}]}`),
			},
			cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
				Metadata: map[string]any{
					cliproxyexecutor.ExecutionSessionMetadataKey: "sess-xai-transport",
				},
			},
		)
		if errSub == nil {
			t.Fatal("expected transport reconnect failure")
		}
		subVal, ok := subGinCtx.Get(logging.DeferredAPIResponseContextKey)
		if !ok {
			t.Fatal("deferred API response missing on transport reconnect failure")
		}
		subRendered := string(subVal.(logging.DeferredAPIResponse).RenderAPIResponse())
		for _, want := range []string{
			"=== API RESPONSE 1 ===",
		} {
			if !strings.Contains(subRendered, want) {
				t.Fatalf("transport reconnect response missing %q:\n%s", want, subRendered)
			}
		}
	})

	t.Run("initial handshake failure with HTTP response records dial error", func(t *testing.T) {
		for _, invalid101 := range []bool{false, true} {
			caseName := "status_403"
			if invalid101 {
				caseName = "invalid_101"
			}
			t.Run(caseName, func(t *testing.T) {
				initServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if invalid101 {
						hijacker, ok := w.(http.Hijacker)
						if !ok {
							t.Error("hijacker unsupported")
							return
						}
						rawConn, rawBuf, errHijack := hijacker.Hijack()
						if errHijack != nil {
							t.Errorf("hijack: %v", errHijack)
							return
						}
						_, _ = rawBuf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: invalid\r\n\r\n")
						_ = rawBuf.Flush()
						_ = rawConn.Close()
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"message":"initial xai ws forbidden"}}`))
				}))
				defer initServer.Close()

				initGinCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				initCtx := context.WithValue(context.Background(), "gin", initGinCtx)
				initExec := NewXAIWebsocketsExecutor(&config.Config{})
				initExec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
				_, errInit := initExec.ExecuteStream(
					initCtx,
					&cliproxyauth.Auth{
						ID:       "xai-ws-init",
						Provider: "xai",
						Attributes: map[string]string{
							"base_url":   initServer.URL,
							"api_key":    "xai-secret-key",
							"websockets": "true",
						},
					},
					cliproxyexecutor.Request{
						Model:   "grok-4",
						Payload: []byte(`{"model":"grok-4","input":[{"type":"message","role":"user","content":"init"}]}`),
					},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
				)
				if errInit == nil {
					t.Fatal("expected initial handshake failure")
				}
				initVal, ok := initGinCtx.Get(logging.DeferredAPIResponseContextKey)
				if !ok {
					t.Fatal("deferred API response missing on initial handshake failure")
				}
				initRendered := string(initVal.(logging.DeferredAPIResponse).RenderAPIResponse())
				wantStatus := "Status: 403"
				if invalid101 {
					wantStatus = "Status: 101"
				}
				if !strings.Contains(initRendered, wantStatus) || strings.Contains(initRendered, "Error: dial:") {
					t.Fatalf("initial handshake response must contain only upstream details:\n%s", initRendered)
				}
			})
		}
	})
}

func TestXAIWebsocketIDStateEvictsEphemeralSessionOnStreamCompletion(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil {
				t.Logf("close upstream test websocket: %v", errClose)
			}
		}()

		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			t.Errorf("read upstream websocket message: %v", errRead)
			return
		}
		completed := []byte(`{"type":"response.completed","response":{"id":"resp-ephemeral-1","output":[{"id":"msg-1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
		if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
			t.Errorf("write completed websocket message: %v", errWrite)
		}
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-ephemeral",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","prompt_cache_key":"ephemeral-cache-key","input":[{"type":"message","role":"user","content":"hello"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}
	result, errStream := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}

	exec.idStore.mu.Lock()
	remaining := len(exec.idStore.sessions)
	exec.idStore.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("ephemeral idStore entries = %d, want 0", remaining)
	}
}

func TestXAIWebsocketIDStateEvictsEphemeralSessionOnEarlyError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"forbidden"}}`))
	}))
	defer server.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-ephemeral-err",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	req := cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: []byte(`{"model":"grok-4.3","prompt_cache_key":"ephemeral-error-key","input":[{"type":"message","role":"user","content":"hello"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}
	if _, errStream := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, req, opts); errStream == nil {
		t.Fatal("ExecuteStream() error = nil, want handshake failure")
	}

	exec.idStore.mu.Lock()
	remaining := len(exec.idStore.sessions)
	exec.idStore.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("ephemeral idStore entries after early error = %d, want 0", remaining)
	}
}

func TestXAIWebsocketIDStateCloseAllExecutionSessionsClearsStore(t *testing.T) {
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{sessions: make(map[string]*xaiWebsocketIDState)}

	state := getXAIWebsocketIDState(exec.idStore, "persistent-session-1")
	state.mapDownstreamToUpstream("resp-1", "resp-1")
	exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)

	exec.idStore.mu.Lock()
	remaining := len(exec.idStore.sessions)
	exec.idStore.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("idStore entries after CloseAllExecutionSessionsID = %d, want 0", remaining)
	}
}

func TestXAIWebsocketIDStateIdleTTLEvictsAfter24Hours(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	store := &xaiWebsocketIDStateStore{
		sessions: make(map[string]*xaiWebsocketIDState),
		now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	}
	if gotTTL := store.effectiveIdleTTL(); gotTTL != 24*time.Hour {
		t.Fatalf("default effectiveIdleTTL() = %v, want %v", gotTTL, 24*time.Hour)
	}

	stale := getXAIWebsocketIDState(store, "stale-session")
	stale.mapDownstreamToUpstream("resp-stale", "resp-stale")
	stale.recordTranscriptTurn(xaiJSONRawMessages(ojson.Parse(`[{"type":"message","role":"user","content":"stale"}]`)), []byte(`{"response":{"output":[]}}`), true)

	active := getXAIWebsocketIDState(store, "active-session")
	active.mapDownstreamToUpstream("resp-active", "resp-active")
	active.recordTranscriptTurn(xaiJSONRawMessages(ojson.Parse(`[{"type":"message","role":"user","content":"active"}]`)), []byte(`{"response":{"output":[]}}`), true)

	advance(24*time.Hour - time.Second)
	store.evictExpired()
	store.mu.Lock()
	if len(store.sessions) != 2 {
		store.mu.Unlock()
		t.Fatalf("entries before 24h idle TTL = %d, want 2", len(store.sessions))
	}
	store.mu.Unlock()

	// Touch active-session right before 24h so its idle timer resets.
	if got := getXAIWebsocketIDState(store, "active-session"); got != active {
		t.Fatal("expected active-session state to be reused before expiration")
	}

	advance(time.Second)
	store.evictExpired()
	store.mu.Lock()
	_, stalePresent := store.sessions["stale-session"]
	_, activePresent := store.sessions["active-session"]
	orderLen := store.order.Len()
	store.mu.Unlock()
	if stalePresent {
		t.Fatal("stale-session remained in store after 24h idle TTL")
	}
	if !activePresent || orderLen != 1 {
		t.Fatalf("activePresent=%t orderLen=%d, want true and 1", activePresent, orderLen)
	}

	advance(24 * time.Hour)
	// Accessing a new session must also sweep the now-expired active-session.
	_ = getXAIWebsocketIDState(store, "fresh-session")
	store.mu.Lock()
	_, activePresentAfter := store.sessions["active-session"]
	_, freshPresent := store.sessions["fresh-session"]
	sessionsLen := len(store.sessions)
	orderLen = store.order.Len()
	store.mu.Unlock()
	if activePresentAfter || !freshPresent || sessionsLen != 1 || orderLen != 1 {
		t.Fatalf("post-expiry state active=%t fresh=%t sessions=%d order=%d, want false, true, 1, 1", activePresentAfter, freshPresent, sessionsLen, orderLen)
	}
}

func TestXAIWebsocketIDStateNoBoundedCapacityLimit(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	store := &xaiWebsocketIDStateStore{
		sessions: make(map[string]*xaiWebsocketIDState),
		now:      func() time.Time { return now },
	}

	const totalSessions = 1500
	for i := 0; i < totalSessions; i++ {
		state := getXAIWebsocketIDState(store, fmt.Sprintf("session-%d", i))
		state.mapDownstreamToUpstream(fmt.Sprintf("resp-%d", i), fmt.Sprintf("resp-%d", i))
	}

	store.mu.Lock()
	retained := len(store.sessions)
	orderLen := store.order.Len()
	store.mu.Unlock()
	if retained != totalSessions || orderLen != totalSessions {
		t.Fatalf("retained sessions=%d order=%d, want %d (unbounded capacity within 24h TTL)", retained, orderLen, totalSessions)
	}

	now = now.Add(24 * time.Hour)
	store.evictExpired()
	store.mu.Lock()
	remaining := len(store.sessions)
	orderLen = store.order.Len()
	store.mu.Unlock()
	if remaining != 0 || orderLen != 0 {
		t.Fatalf("remaining sessions=%d order=%d after 24h idle TTL, want 0", remaining, orderLen)
	}
}

func TestXAIWebsocketIDStateInFlightProtectedAcrossIdleTTL(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	store := &xaiWebsocketIDStateStore{
		sessions: make(map[string]*xaiWebsocketIDState),
		now:      func() time.Time { return now },
	}

	inFlightState := acquireXAIWebsocketIDState(store, "inflight-session", true)
	inFlightState.recordTranscriptTurn(xaiJSONRawMessages(ojson.Parse(`[{"type":"message","role":"user","content":"long-turn"}]`)), []byte(`{"response":{"output":[]}}`), true)

	now = now.Add(time.Hour)
	idleState := acquireXAIWebsocketIDState(store, "idle-session", true)
	releaseXAIWebsocketIDState(store, "idle-session", idleState, false)

	// Advance past 24h for both entries; idle-session must be evicted while inflight-session stays protected.
	now = now.Add(24 * time.Hour)
	store.evictExpired()
	store.mu.Lock()
	_, idlePresent := store.sessions["idle-session"]
	_, inFlightPresent := store.sessions["inflight-session"]
	store.mu.Unlock()
	if idlePresent {
		t.Fatal("idle-session remained after exceeding 24h idle TTL")
	}
	if !inFlightPresent {
		t.Fatal("inflight-session was evicted while still in-flight")
	}

	// Releasing inflight-session resets its idle clock from the release timestamp.
	now = now.Add(time.Hour)
	releaseXAIWebsocketIDState(store, "inflight-session", inFlightState, false)
	store.mu.Lock()
	_, stillPresent := store.sessions["inflight-session"]
	store.mu.Unlock()
	if !stillPresent {
		t.Fatal("inflight-session was unexpectedly evicted immediately upon release")
	}

	now = now.Add(24*time.Hour - time.Second)
	store.evictExpired()
	store.mu.Lock()
	_, stillPresent = store.sessions["inflight-session"]
	store.mu.Unlock()
	if !stillPresent {
		t.Fatal("inflight-session was evicted before 24h idle window elapsed after release")
	}

	now = now.Add(time.Second)
	store.evictExpired()
	store.mu.Lock()
	remaining := len(store.sessions)
	orderLen := store.order.Len()
	store.mu.Unlock()
	if remaining != 0 || orderLen != 0 {
		t.Fatalf("remaining=%d orderLen=%d after 24h post-release TTL, want 0", remaining, orderLen)
	}
}

func TestXAIWebsocketIDStateConcurrentEphemeralAndPersistentNoRace(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil {
				t.Logf("close concurrent test websocket: %v", errClose)
			}
		}()
		for {
			_, _, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			completed := []byte(`{"type":"response.completed","response":{"id":"resp-conc","output":[{"id":"msg-conc","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
			if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
				return
			}
		}
	}))
	defer server.Close()

	var clockMu sync.Mutex
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{
		sessions: make(map[string]*xaiWebsocketIDState),
		now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	}
	defer exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)
	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-concurrent",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}

	var wg sync.WaitGroup
	// Concurrent ephemeral streams sharing the same prompt_cache_key.
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := cliproxyexecutor.Request{
				Model:   "grok-4.3",
				Payload: []byte(`{"model":"grok-4.3","prompt_cache_key":"shared-ephemeral-key","input":[{"type":"message","role":"user","content":"hi"}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
			}
			result, errStream := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth.Clone(), req, opts)
			if errStream != nil {
				t.Errorf("ephemeral ExecuteStream() error = %v", errStream)
				return
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Errorf("ephemeral stream chunk error = %v", chunk.Err)
				}
			}
		}()
	}

	// Concurrent persistent streams interleaved with evictExpired and explicit session close.
	for i := 0; i < 4; i++ {
		sessionID := fmt.Sprintf("persistent-conc-%d", i)
		wg.Add(1)
		go func(sid string, closeAfter bool) {
			defer wg.Done()
			req := cliproxyexecutor.Request{
				Model:   "grok-4.3",
				Payload: []byte(`{"model":"grok-4.3","input":[{"type":"message","role":"user","content":"hi"}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Metadata:       map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: sid},
			}
			result, errStream := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth.Clone(), req, opts)
			if errStream != nil {
				t.Errorf("persistent ExecuteStream(%s) error = %v", sid, errStream)
				return
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Errorf("persistent stream(%s) chunk error = %v", sid, chunk.Err)
				}
			}
			exec.idStore.evictExpired()
			if closeAfter {
				exec.CloseExecutionSession(sid)
			}
		}(sessionID, i%2 == 0)
	}
	wg.Wait()

	exec.idStore.mu.Lock()
	_, sharedEphemeralPresent := exec.idStore.sessions["shared-ephemeral-key"]
	remainingBeforeTTL := len(exec.idStore.sessions)
	exec.idStore.mu.Unlock()
	if sharedEphemeralPresent {
		t.Fatal("shared-ephemeral-key leaked after all concurrent ephemeral streams finished")
	}
	if remainingBeforeTTL != 2 {
		t.Fatalf("remaining unclosed persistent sessions = %d, want 2", remainingBeforeTTL)
	}

	clockMu.Lock()
	now = now.Add(24 * time.Hour)
	clockMu.Unlock()
	exec.idStore.evictExpired()

	exec.idStore.mu.Lock()
	remainingAfterTTL := len(exec.idStore.sessions)
	orderLenAfterTTL := exec.idStore.order.Len()
	exec.idStore.mu.Unlock()
	if remainingAfterTTL != 0 || orderLenAfterTTL != 0 {
		t.Fatalf("remaining=%d order=%d after 24h TTL sweep, want 0", remainingAfterTTL, orderLenAfterTTL)
	}
}

func TestXAIWebsocketIDStateRetainsExplicitReqMetadataSessionAcrossEphemeralTurns(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	capturedCompactPayload := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses":
			conn, errUpgrade := upgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close req metadata test websocket: %v", errClose)
				}
			}()
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read upstream websocket message: %v", errRead)
				return
			}
			completed := []byte(`{"type":"response.completed","response":{"id":"resp-req-meta-1","output":[{"id":"msg-1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"turn-1-answer"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
			if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
				t.Errorf("write completed websocket message: %v", errWrite)
			}
		case "/responses/compact":
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read compact body: %v", errRead)
				return
			}
			capturedCompactPayload <- bytes.Clone(body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_compact_req_meta","output":[{"id":"cmp-1","type":"compaction","encrypted_content":"ZW5jcnlwdGVk"}]}`))
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer server.Close()

	var clockMu sync.Mutex
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.idStore = &xaiWebsocketIDStateStore{
		sessions: make(map[string]*xaiWebsocketIDState),
		now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	}
	defer exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)

	auth := &cliproxyauth.Auth{
		ID:       "xai-auth-req-meta",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url":   server.URL,
			"websockets": "true",
		},
		Metadata: map[string]any{"access_token": "xai-token"},
	}
	reqMetadata := map[string]any{
		cliproxyexecutor.ExecutionSessionMetadataKey: "req-meta-logical-session",
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}

	// Turn 1: ephemeral upstream websocket connection, explicit session ID only in req.Metadata.
	turn1, errTurn1 := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth.Clone(), cliproxyexecutor.Request{
		Model:    "grok-4.3",
		Payload:  []byte(`{"model":"grok-4.3","input":[{"type":"message","role":"user","content":"remember-me"}]}`),
		Metadata: reqMetadata,
	}, opts)
	if errTurn1 != nil {
		t.Fatalf("turn 1 ExecuteStream() error = %v", errTurn1)
	}
	for chunk := range turn1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("turn 1 stream chunk error = %v", chunk.Err)
		}
	}

	// Turn 2: compaction_trigger with no inline history or previous_response_id must reuse recorded state.
	turn2, errTurn2 := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth.Clone(), cliproxyexecutor.Request{
		Model:    "grok-4.3",
		Payload:  []byte(`{"model":"grok-4.3","stream":true,"input":[{"type":"compaction_trigger"}]}`),
		Metadata: reqMetadata,
	}, opts)
	if errTurn2 != nil {
		t.Fatalf("turn 2 compaction ExecuteStream() error = %v", errTurn2)
	}
	for chunk := range turn2.Chunks {
		if chunk.Err != nil {
			t.Fatalf("turn 2 compaction chunk error = %v", chunk.Err)
		}
	}

	select {
	case compactBody := <-capturedCompactPayload:
		if !bytes.Contains(compactBody, []byte("remember-me")) || !bytes.Contains(compactBody, []byte("turn-1-answer")) {
			t.Fatalf("compact request missing prior turn transcript: %s", compactBody)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for /responses/compact request")
	}

	// Explicit req.Metadata session still expires after the 24h idle TTL.
	clockMu.Lock()
	now = now.Add(24 * time.Hour)
	clockMu.Unlock()
	exec.idStore.evictExpired()
	exec.idStore.mu.Lock()
	remaining := len(exec.idStore.sessions)
	exec.idStore.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("req.Metadata session remained after 24h idle TTL: remaining=%d", remaining)
	}
}

func TestXAIWebsocketIDStateCloseAllAtomicWithConcurrentAcquire(t *testing.T) {
	exec := NewXAIWebsocketsExecutor(&config.Config{})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}

	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	inAcquire := make(chan struct{})
	releaseAcquire := make(chan struct{})
	var hookArmed atomic.Bool

	exec.idStore = &xaiWebsocketIDStateStore{
		sessions: make(map[string]*xaiWebsocketIDState),
		now: func() time.Time {
			if hookArmed.CompareAndSwap(true, false) {
				close(inAcquire)
				<-releaseAcquire
			}
			return now
		},
	}
	defer exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)

	// Seed an existing persistent session.
	_, oldState := exec.acquireSessionAndIDState("old-session")
	releaseXAIWebsocketIDState(exec.idStore, "old-session", oldState, false)

	// Pause acquireSessionAndIDState("new-session") inside idStore.now() while it holds store.mu,
	// start closeAllExecutionSessions concurrently, and verify it blocks until both stores update atomically.
	hookArmed.Store(true)
	acquireDone := make(chan struct{})
	var acquiredSess *codexWebsocketSession
	var acquiredState *xaiWebsocketIDState
	go func() {
		defer close(acquireDone)
		acquiredSess, acquiredState = exec.acquireSessionAndIDState("new-session")
	}()

	<-inAcquire
	closeStarted := make(chan struct{})
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		close(closeStarted)
		exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)
	}()
	<-closeStarted

	// Confirm closeAllExecutionSessions cannot clear idStore while acquireSessionAndIDState holds store.mu.
	select {
	case <-closeDone:
		t.Fatal("CloseAllExecutionSessionsID completed while acquireSessionAndIDState held store.mu")
	default:
	}

	close(releaseAcquire)
	<-acquireDone
	<-closeDone

	if acquiredSess == nil || acquiredState == nil {
		t.Fatalf("acquireSessionAndIDState() returned (%v, %v), want non-nil pair", acquiredSess, acquiredState)
	}
	releaseXAIWebsocketIDState(exec.idStore, "new-session", acquiredState, false)

	// After closeAll completes, both the old and newly acquired sessions must be removed from both stores together.
	exec.store.mu.Lock()
	storeCount := len(exec.store.sessions)
	exec.store.mu.Unlock()
	exec.idStore.mu.Lock()
	idCount := len(exec.idStore.sessions)
	exec.idStore.mu.Unlock()
	if storeCount != 0 || idCount != 0 {
		t.Fatalf("post-closeAll storeCount=%d idCount=%d, want both 0 (atomic teardown)", storeCount, idCount)
	}

	// Stress concurrent acquire + release + closeAll and verify the store/idStore pairing invariant.
	for iter := 0; iter < 40; iter++ {
		sessionID := fmt.Sprintf("atomic-session-%d", iter)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, st := exec.acquireSessionAndIDState(sessionID)
			releaseXAIWebsocketIDState(exec.idStore, sessionID, st, false)
		}()
		go func() {
			defer wg.Done()
			<-start
			exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)
		}()
		close(start)
		wg.Wait()

		exec.store.mu.Lock()
		exec.idStore.mu.Lock()
		for sid := range exec.store.sessions {
			if exec.idStore.sessions[sid] == nil {
				exec.idStore.mu.Unlock()
				exec.store.mu.Unlock()
				t.Fatalf("iteration %d: session %q remained in store without matching idStore entry", iter, sid)
			}
		}
		exec.idStore.mu.Unlock()
		exec.store.mu.Unlock()
	}
}

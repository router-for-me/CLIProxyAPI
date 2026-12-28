package executor

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func newMockCodexHTTPToWSServer(t *testing.T, onWSCreate func(raw []byte, headers http.Header) []string, wsDialStatus int, onHTTP func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var wsHits atomic.Int32
	var httpHits atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			wsHits.Add(1)
			if wsDialStatus != 0 && wsDialStatus != http.StatusSwitchingProtocols {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(wsDialStatus)
				_, _ = w.Write([]byte(`{"error":{"message":"ws rejected","type":"invalid_request_error"}}`))
				return
			}
			respHdr := http.Header{}
			respHdr.Set("X-Upstream-Trace", "trace-ws-ok")
			respHdr.Add("Connection", "x-hop-only, X-Second-Hop")
			respHdr.Set("X-Hop-Only", "drop-me")
			respHdr.Set("X-Second-Hop", "drop-me")
			respHdr.Set("Sec-WebSocket-Custom-Header", "drop-me")
			conn, err := upgrader.Upgrade(w, r, respHdr)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			for _, frame := range onWSCreate(payload, r.Header) {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					return
				}
			}
			return
		}
		httpHits.Add(1)
		if onHTTP != nil {
			onHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_http_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-6.3-astra\",\"output\":[{\"type\":\"message\",\"id\":\"msg_http_1\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"from-http\"}]}],\"usage\":{\"input_tokens\":12,\"output_tokens\":4,\"total_tokens\":16}}}\n\n"))
	}))
	t.Cleanup(srv.Close)
	return srv, &wsHits, &httpHits
}

func standardCodexWSFrames(text string) []string {
	return []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_ws_1","object":"response","status":"in_progress","model":"gpt-6.3-astra","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_ws_1","role":"assistant","status":"in_progress","content":[]}}`,
		`{"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_ws_1","output_index":0,"content_index":0,"delta":"` + text + `"}`,
		`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"type":"message","id":"msg_ws_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"` + text + `"}]}}`,
		`{"type":"response.completed","sequence_number":4,"response":{"id":"resp_ws_1","object":"response","status":"completed","model":"gpt-6.3-astra","output":[{"type":"message","id":"msg_ws_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"` + text + `"}]}],"usage":{"input_tokens":8,"input_tokens_details":{"cached_tokens":0},"output_tokens":3,"total_tokens":11}}}`,
	}
}

func TestCodexAutoExecutorOAuthHTTPToWebsockets(t *testing.T) {
	for _, tc := range []struct {
		name, file               string
		wantHTTPToWS, wantWSToWS bool
	}{
		{"default", `{"type":"codex","access_token":"test"}`, false, false},
		{"http_only", `{"type":"codex","access_token":"test","http_to_websockets":true}`, true, false},
		{"ws_only", `{"type":"codex","access_token":"test","websockets":true,"http_to_websockets":false}`, false, true},
		{"both", `{"type":"codex","access_token":"test","websockets":true,"http_to_websockets":true,"use_siwc":true,"siwc":{"access_token":"test"}}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auths, err := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{Config: &config.Config{}}, "codex-test.json", []byte(tc.file))
			if err != nil || len(auths) != 1 {
				t.Fatalf("load OAuth file: got %d credentials, err=%v", len(auths), err)
			}
			ctx := context.Background()
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
			if got := codexShouldUseWebsockets(ctx, auths[0], opts); got != tc.wantHTTPToWS {
				t.Errorf("HTTP to WS = %t, want %t", got, tc.wantHTTPToWS)
			}
			if got := codexShouldUseWebsockets(cliproxyexecutor.WithDownstreamWebsocket(ctx), auths[0], opts); got != tc.wantWSToWS {
				t.Errorf("WS to WS = %t, want %t", got, tc.wantWSToWS)
			}
		})
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsDefaultKeepsHTTP(t *testing.T) {
	srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, func(raw []byte, _ http.Header) []string {
		return standardCodexWSFrames("from-ws")
	}, 0, nil)

	exec := NewCodexAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "codex-ws-only",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":    "test-key",
			"base_url":   srv.URL,
			"websockets": "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-6.3-astra",
		Payload: []byte(`{"model":"gpt-6.3-astra","store":false,"input":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

	resp, err := exec.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if wsHits.Load() != 0 || httpHits.Load() != 1 {
		t.Fatalf("hits = (ws:%d, http:%d), want (0, 1)", wsHits.Load(), httpHits.Load())
	}
	if !strings.Contains(string(resp.Payload), "from-http") {
		t.Fatalf("unexpected payload: %s", resp.Payload)
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsExecuteAndStream(t *testing.T) {
	srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, func(raw []byte, headers http.Header) []string {
		if got := headers.Get("X-Custom-Session"); got != "pck:pc-999" {
			t.Errorf("X-Custom-Session = %q, want pck:pc-999", got)
		}
		if got := ojson.GetBytesNoCopy(raw, "type").String(); got != "response.create" {
			t.Errorf("ws frame type = %q, want response.create", got)
		}
		return standardCodexWSFrames("from-ws")
	}, 0, nil)

	exec := NewCodexAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "codex-http-to-ws",
		Provider: "codex",
		Attributes: map[string]string{
			"header:X-Custom-Session":              "$CPA-SESSION-ID",
			"api_key":                              "test-key",
			"base_url":                             srv.URL,
			cliproxyauth.AttributeHTTPToWebsockets: "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-6.3-astra",
		Payload: []byte(`{"model":"gpt-6.3-astra","store":false,"prompt_cache_key":"pc-999","input":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

	checkHeaders := func(headers http.Header) {
		t.Helper()
		for _, name := range []string{"Upgrade", "Connection", "Sec-WebSocket-Accept", "Sec-WebSocket-Custom-Header", "X-Hop-Only", "X-Second-Hop"} {
			if headers.Values(name) != nil {
				t.Errorf("websocket handshake header %q leaked to HTTP response: %v", name, headers)
			}
		}
		if got := headers.Get("X-Upstream-Trace"); got != "trace-ws-ok" {
			t.Errorf("X-Upstream-Trace = %q, want trace-ws-ok", got)
		}
	}

	// 1. Non-stream HTTP -> WS
	resp, err := exec.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if wsHits.Load() != 1 || httpHits.Load() != 0 {
		t.Fatalf("after Execute hits = (ws:%d, http:%d), want (1, 0)", wsHits.Load(), httpHits.Load())
	}
	if !strings.Contains(string(resp.Payload), "from-ws") {
		t.Fatalf("unexpected non-stream payload: %s", resp.Payload)
	}
	checkHeaders(resp.Headers)

	// 2. Stream HTTP (SSE) -> WS
	streamRes, err := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Stream:       true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream failed: %v", err)
	}
	checkHeaders(streamRes.Headers)
	var joined bytes.Buffer
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		joined.Write(chunk.Payload)
	}
	if wsHits.Load() != 2 || httpHits.Load() != 0 {
		t.Fatalf("after ExecuteStream hits = (ws:%d, http:%d), want (2, 0)", wsHits.Load(), httpHits.Load())
	}
	if !strings.Contains(joined.String(), "data: ") || !strings.Contains(joined.String(), "from-ws") {
		t.Fatalf("expected SSE output containing from-ws, got: %s", joined.String())
	}
}

func TestCodexHTTPToWebsocketsCancelSOCKSHandshake(t *testing.T) {
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			addr, greeting, peerDone := startBlackholeSOCKS5GreetingProxy(t)
			dialer := newProxyAwareWebsocketDialer(context.Background(), nil, &cliproxyauth.Auth{ProxyURL: scheme + "://" + addr})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				conn, err := dialer.NetDialContext(ctx, "tcp", "example.com:443")
				if conn != nil {
					_ = conn.Close()
				}
				done <- err
			}()
			select {
			case <-greeting:
			case <-time.After(2 * time.Second):
				t.Fatal("missing SOCKS greeting")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("dial error = %v, want cancellation", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("SOCKS handshake outlived cancellation")
			}
			select {
			case err := <-peerDone:
				if !isPeerClosedReadError(err) {
					t.Fatalf("expected proxy socket close, got %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("proxy socket left open")
			}
		})
	}
}

func TestCodexHTTPToWebsocketsCancelUpload(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "sse"}[stream], func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			upgrader := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				// Read only the first frame header, then stop draining the upload.
				if _, _, errRead := conn.NextReader(); errRead != nil {
					t.Error(errRead)
					return
				}
				close(started)
				<-release
			}))
			defer srv.Close()
			defer close(release)
			exec := NewCodexAutoExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{Provider: "codex", ProxyURL: "direct", Attributes: map[string]string{
				"api_key": "test-key", "base_url": srv.URL, cliproxyauth.AttributeHTTPToWebsockets: "true",
			}}
			doc := ojson.NewDocString(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":""}]}`)
			if err := doc.Set("input.0.content", strings.Repeat("x", 4<<20)); err != nil {
				t.Fatal(err)
			}
			req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: doc.Bytes()}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: stream}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if stream {
					_, err := exec.ExecuteStream(ctx, auth, req, opts)
					done <- err
				} else {
					_, err := exec.Execute(ctx, auth, req, opts)
					done <- err
				}
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("upload did not start: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("upload did not start")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("upload error = %v, want cancellation", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("upload outlived cancellation")
			}
		})
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsRequestFields(t *testing.T) {
	for _, tc := range []struct {
		name         string
		downstreamWS bool
		override     string
		want         string
	}{
		{name: "http"},
		{name: "http_payload_override", override: "resp_configured", want: "resp_configured"},
		{name: "native_websocket", downstreamWS: true, want: "resp_previous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := make(chan []byte, 2)
			srv, wsHits, _ := newMockCodexHTTPToWSServer(t, func(raw []byte, _ http.Header) []string {
				frames <- raw
				id := ojson.GetBytesNoCopy(raw, "previous_response_id")
				if id.Exists() != (tc.want != "") || id.String() != tc.want {
					t.Errorf("upstream previous_response_id = %s, want %q", id.Raw, tc.want)
				}
				return standardCodexWSFrames("ok")
			}, 0, nil)
			cfg := &config.Config{}
			if tc.override != "" {
				cfg.Payload.Override = []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{
						"previous_response_id":         tc.override,
						"generate":                     true,
						"safety_identifier":            "configured",
						"prompt_cache_retention":       "24h",
						"stream_options.include_usage": true,
						"audit.-1":                     "once",
					},
				}}
			}
			exec := NewCodexAutoExecutor(cfg)
			auth := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{
				"api_key": "test-key", "base_url": srv.URL, "websockets": "true",
				cliproxyauth.AttributeHTTPToWebsockets: "true",
			}}
			ctx := context.Background()
			if tc.downstreamWS {
				ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)
			}
			req := cliproxyexecutor.Request{
				Model: "gpt-6.3-astra",
				Payload: []byte(`{
					"model":"gpt-6.3-astra","store":false,"generate":false,"previous_response_id":"resp_previous",
					"prompt_cache_retention":"in-memory","safety_identifier":"caller",
					"stream_options":{"include_usage":true,"reasoning_summary_delivery":"sequential_cutoff"},
					"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"continue"}]
				}`),
			}
			runCodexHTTPToWSRequests(t, exec, ctx, auth, req, sdktranslator.FormatOpenAIResponse)
			if wsHits.Load() != 2 {
				t.Fatalf("websocket requests = %d, want 2", wsHits.Load())
			}
			for _, stream := range []bool{false, true} {
				body := ojson.GetBytesNoCopy(<-frames, "@this")
				switch {
				case tc.downstreamWS:
					if body.Get("generate").Raw != "false" {
						t.Errorf("stream=%t: lost native WS warmup: %s", stream, body.Raw)
					}
				case tc.override != "":
					if !body.Get("generate").Bool() || body.Get("safety_identifier").String() != "configured" ||
						body.Get("prompt_cache_retention").String() != "24h" || !body.Get("stream_options.include_usage").Bool() || body.Get("audit.#").Int() != 1 {
						t.Errorf("stream=%t: payload rules not applied exactly once: %s", stream, body.Raw)
					}
				default:
					for _, field := range []string{"generate", "prompt_cache_retention", "safety_identifier", "stream_options.include_usage"} {
						if body.Get(field).Exists() {
							t.Errorf("stream=%t: unexpected %s", stream, field)
						}
					}
					if (stream && body.Get("stream_options.reasoning_summary_delivery").String() != "sequential_cutoff") ||
						(!stream && body.Get("stream_options").Exists()) {
						t.Errorf("stream=%t: unexpected stream_options: %s", stream, body.Get("stream_options").Raw)
					}
				}
			}
		})
	}
}

func runCodexHTTPToWSRequests(t *testing.T, exec *CodexAutoExecutor, ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, from sdktranslator.Format) []byte {
	t.Helper()
	opts := cliproxyexecutor.Options{SourceFormat: from}
	resp, err := exec.Execute(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Stream = true
	res, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
	return resp.Payload
}

func TestCodexAutoExecutorHTTPToWebsocketsCrossProtocolOpenAIChat(t *testing.T) {
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Set("userApiKey", "caller-key")
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	derived := map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "ctx:v1:chat-root"}
	for _, tc := range []struct {
		name, key string
		metadata  map[string]any
	}{
		{name: "explicit", key: " chat-cache ", metadata: derived},
		{name: "derived_session", metadata: derived},
		{name: "caller_api_key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}]}`)
			if tc.key != "" {
				_ = doc.Set("prompt_cache_key", tc.key)
			}
			req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: doc.Bytes(), Metadata: tc.metadata}
			exec := NewCodexAutoExecutor(&config.Config{})
			baseline, _, err := exec.httpExec.cacheHelper(ctx, sdktranslator.FormatOpenAI, "https://example.com/responses", req, []byte("{}"), nil)
			if err != nil {
				t.Fatal(err)
			}
			want := baseline.Header.Get("Session-Id")
			if want == "" || tc.key != "" && want != strings.TrimSpace(tc.key) {
				t.Fatalf("unexpected HTTP cache key: %q", want)
			}
			srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, func(raw []byte, headers http.Header) []string {
				if got := ojson.GetBytesNoCopy(raw, "prompt_cache_key").String(); got != want {
					t.Errorf("prompt_cache_key = %q, want %q", got, want)
				}
				if got := headers.Get("Session_id"); got != want {
					t.Errorf("Session_id = %q, want %q", got, want)
				}
				return standardCodexWSFrames("chat-via-ws")
			}, 0, nil)
			auth := &cliproxyauth.Auth{ID: "codex-http-to-ws-chat", Provider: "codex", Attributes: map[string]string{
				"api_key": "upstream-key", "base_url": srv.URL,
				cliproxyauth.AttributeHTTPToWebsockets: "true",
			}}
			payload := runCodexHTTPToWSRequests(t, exec, ctx, auth, req, sdktranslator.FormatOpenAI)
			if !strings.Contains(string(payload), "chat-via-ws") {
				t.Fatalf("unexpected chat payload: %s", payload)
			}
			if wsHits.Load() != 2 || httpHits.Load() != 0 {
				t.Fatalf("hits = (ws:%d, http:%d), want (2, 0)", wsHits.Load(), httpHits.Load())
			}
		})
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsDialFallback(t *testing.T) {
	for _, status := range []int{
		http.StatusUpgradeRequired,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusNotImplemented,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ctx, capture := captureUpstreamUsage(t)
			srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, nil, status, nil)
			exec := NewCodexAutoExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:       "codex-fallback",
				Provider: "codex",
				Attributes: map[string]string{
					"api_key":                              "test-key",
					"base_url":                             srv.URL,
					cliproxyauth.AttributeHTTPToWebsockets: "true",
				},
			}
			req := cliproxyexecutor.Request{
				Model:   "gpt-6.3-astra",
				Payload: []byte(`{"model":"gpt-6.3-astra","store":false,"input":[{"role":"user","content":"hi"}]}`),
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

			resp, err := exec.Execute(ctx, auth, req, opts)
			if err != nil {
				t.Fatalf("Execute fallback failed for %d: %v", status, err)
			}
			if wsHits.Load() != 1 || httpHits.Load() != 1 {
				t.Fatalf("Execute hits = (ws:%d, http:%d), want (1, 1)", wsHits.Load(), httpHits.Load())
			}
			if !strings.Contains(string(resp.Payload), "from-http") {
				t.Fatalf("expected HTTP fallback payload, got: %s", resp.Payload)
			}

			streamRes, err := exec.ExecuteStream(ctx, auth, req, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
				Stream:       true,
			})
			if err != nil {
				t.Fatalf("ExecuteStream fallback failed for %d: %v", status, err)
			}
			var buf bytes.Buffer
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					t.Fatalf("fallback stream chunk error: %v", chunk.Err)
				}
				buf.Write(chunk.Payload)
			}
			if wsHits.Load() != 2 || httpHits.Load() != 2 {
				t.Fatalf("ExecuteStream hits = (ws:%d, http:%d), want (2, 2)", wsHits.Load(), httpHits.Load())
			}
			if !strings.Contains(buf.String(), "from-http") {
				t.Fatalf("expected HTTP fallback stream payload, got: %s", buf.String())
			}
			for range 2 {
				record := capture.await(t)
				if record.Failed || record.UpstreamOrigin != srv.URL || record.UpstreamTransport != "http" || record.UpstreamEndpoint != "POST /responses" {
					t.Errorf("fallback destination = %+v, failed = %t", record.UpstreamTarget, record.Failed)
				}
			}
		})
	}

	// Auth/rate-limit errors must NOT silently fall back to HTTP (both Execute and ExecuteStream).
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run("no_fallback_"+http.StatusText(status), func(t *testing.T) {
			ctx, capture := captureUpstreamUsage(t)
			srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, nil, status, nil)
			exec := NewCodexAutoExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:       "codex-no-fallback",
				Provider: "codex",
				Attributes: map[string]string{
					"api_key":                              "test-key",
					"base_url":                             srv.URL,
					cliproxyauth.AttributeHTTPToWebsockets: "true",
				},
			}
			req := cliproxyexecutor.Request{
				Model:   "gpt-6.3-astra",
				Payload: []byte(`{"model":"gpt-6.3-astra","store":false,"input":[{"role":"user","content":"hi"}]}`),
			}
			_, err := exec.Execute(ctx, auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
			if err == nil {
				t.Fatalf("expected error for status %d, got nil", status)
			}
			if wsHits.Load() != 1 || httpHits.Load() != 0 {
				t.Fatalf("Execute hits = (ws:%d, http:%d), want (1, 0)", wsHits.Load(), httpHits.Load())
			}
			_, errStream := exec.ExecuteStream(ctx, auth, req, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
				Stream:       true,
			})
			if errStream == nil {
				t.Fatalf("expected stream error for status %d, got nil", status)
			}
			if wsHits.Load() != 2 || httpHits.Load() != 0 {
				t.Fatalf("ExecuteStream hits = (ws:%d, http:%d), want (2, 0)", wsHits.Load(), httpHits.Load())
			}
			for range 2 {
				record := capture.await(t)
				if !record.Failed || record.UpstreamOrigin != "ws"+strings.TrimPrefix(srv.URL, "http") || record.UpstreamTransport != "websocket" || record.UpstreamEndpoint != "/responses" {
					t.Errorf("rejected handshake destination = %+v, failed = %t", record.UpstreamTarget, record.Failed)
				}
			}
		})
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsImagesAPIStaysHTTP(t *testing.T) {
	srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, func(raw []byte, _ http.Header) []string {
		t.Errorf("images API request must not hit websocket transport")
		return standardCodexWSFrames("wrong")
	}, 0, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_img_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-image-1\",\"output\":[{\"type\":\"image_generation_call\",\"id\":\"ig_1\",\"status\":\"completed\",\"result\":\"aW1hZ2U=\"}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n"))
	})

	exec := NewCodexAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "codex-images-http",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":                              "test-key",
			"base_url":                             srv.URL,
			"websockets":                           "true",
			cliproxyauth.AttributeHTTPToWebsockets: "true",
		},
	}

	for _, tc := range []struct {
		name   string
		path   string
		stream bool
	}{
		{name: "generations_nonstream", path: "/v1/images/generations", stream: false},
		{name: "edits_nonstream", path: "/v1/images/edits", stream: false},
		{name: "generations_stream", path: "/v1/images/generations", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeHTTP := httpHits.Load()
			req := cliproxyexecutor.Request{
				Model:   "gpt-image-1",
				Payload: []byte(`{"model":"gpt-image-1","prompt":"draw a cat"}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FromString(codexOpenAIImageSourceFormat),
				Stream:       tc.stream,
				Metadata: map[string]any{
					"request_path": tc.path,
				},
			}
			if tc.stream {
				res, err := exec.ExecuteStream(context.Background(), auth, req, opts)
				if err != nil {
					t.Fatalf("ExecuteStream failed: %v", err)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error: %v", chunk.Err)
					}
				}
			} else {
				if _, err := exec.Execute(context.Background(), auth, req, opts); err != nil {
					t.Fatalf("Execute failed: %v", err)
				}
			}
			if wsHits.Load() != 0 || httpHits.Load() != beforeHTTP+1 {
				t.Fatalf("hits = (ws:%d, http:%d), want (0, %d)", wsHits.Load(), httpHits.Load(), beforeHTTP+1)
			}
		})
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsDoesNotForceDownstreamWS(t *testing.T) {
	srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, func(raw []byte, _ http.Header) []string {
		return standardCodexWSFrames("from-ws")
	}, 0, nil)

	exec := NewCodexAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "codex-http-only-flag",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":                              "test-key",
			"base_url":                             srv.URL,
			cliproxyauth.AttributeHTTPToWebsockets: "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-6.3-astra",
		Payload: []byte(`{"model":"gpt-6.3-astra","store":false,"input":[{"role":"user","content":"hi"}]}`),
	}
	// Downstream websocket without websockets=true keeps existing websockets flag semantics.
	wsCtx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
	if _, err := exec.Execute(wsCtx, auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if wsHits.Load() != 0 || httpHits.Load() != 1 {
		t.Fatalf("hits = (ws:%d, http:%d), want (0, 1)", wsHits.Load(), httpHits.Load())
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsCompactStaysHTTP(t *testing.T) {
	srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, nil, 0, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
			t.Errorf("unexpected HTTP path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"cmp_1","object":"response.compaction","output":[]}`))
	})

	exec := NewCodexAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "codex-compact",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":                              "test-key",
			"base_url":                             srv.URL,
			cliproxyauth.AttributeHTTPToWebsockets: "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-6.3-astra",
		Payload: []byte(`{"model":"gpt-6.3-astra","input":[{"role":"user","content":"hi"}]}`),
	}
	resp, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Alt:          "responses/compact",
	})
	if err != nil {
		t.Fatalf("compact Execute failed: %v", err)
	}
	if wsHits.Load() != 0 || httpHits.Load() != 1 {
		t.Fatalf("hits = (ws:%d, http:%d), want (0, 1)", wsHits.Load(), httpHits.Load())
	}
	if !strings.Contains(string(resp.Payload), "cmp_1") {
		t.Fatalf("unexpected compact payload: %s", resp.Payload)
	}
}

type homeStyleAttemptLifecycle struct {
	cancel  context.CancelFunc
	binds   atomic.Int32
	retains atomic.Int32
	ends    atomic.Int32
	closers []func() error
}

func (l *homeStyleAttemptLifecycle) Bind(closeFn func() error) error {
	l.binds.Add(1)
	if closeFn != nil {
		l.closers = append(l.closers, closeFn)
	}
	return nil
}

func (l *homeStyleAttemptLifecycle) Retain() {
	l.retains.Add(1)
}

func (l *homeStyleAttemptLifecycle) End(string) {
	l.ends.Add(1)
	if l.cancel != nil {
		l.cancel()
	}
	for _, fn := range l.closers {
		_ = fn()
	}
}

func TestCodexAutoExecutorHTTPToWebsocketsHomeLifecycleNotEndedPrematurely(t *testing.T) {
	srv, wsHits, httpHits := newMockCodexHTTPToWSServer(t, func(raw []byte, _ http.Header) []string {
		return standardCodexWSFrames("home-ok")
	}, 0, nil)

	exec := NewCodexAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "codex-home-http-to-ws",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":                              "test-key",
			"base_url":                             srv.URL,
			cliproxyauth.AttributeHTTPToWebsockets: "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-6.3-astra",
		Payload: []byte(`{"model":"gpt-6.3-astra","store":false,"input":[{"role":"user","content":"hi"}]}`),
	}

	t.Run("nonstream", func(t *testing.T) {
		attemptCtx, cancelAttempt := context.WithCancel(context.Background())
		defer cancelAttempt()
		lifecycle := &homeStyleAttemptLifecycle{cancel: cancelAttempt}
		resp, err := exec.Execute(attemptCtx, auth, req, cliproxyexecutor.Options{
			SourceFormat:       sdktranslator.FormatOpenAIResponse,
			ExecutionLifecycle: lifecycle,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !strings.Contains(string(resp.Payload), "home-ok") {
			t.Fatalf("unexpected payload: %s", string(resp.Payload))
		}
		if attemptCtx.Err() != nil {
			t.Fatalf("attemptCtx was canceled prematurely: %v", attemptCtx.Err())
		}
		if lifecycle.binds.Load() != 1 {
			t.Fatalf("lifecycle Bind calls = %d, want 1", lifecycle.binds.Load())
		}
		if lifecycle.retains.Load() != 0 {
			t.Fatalf("lifecycle Retain calls = %d, want 0 for ephemeral HTTP-to-WS", lifecycle.retains.Load())
		}
		if lifecycle.ends.Load() != 0 {
			t.Fatalf("lifecycle End calls = %d, want 0 (conductor owns selection lifecycle)", lifecycle.ends.Load())
		}
	})

	t.Run("stream", func(t *testing.T) {
		attemptCtx, cancelAttempt := context.WithCancel(context.Background())
		defer cancelAttempt()
		lifecycle := &homeStyleAttemptLifecycle{cancel: cancelAttempt}
		streamRes, err := exec.ExecuteStream(attemptCtx, auth, req, cliproxyexecutor.Options{
			SourceFormat:       sdktranslator.FormatOpenAIResponse,
			Stream:             true,
			ExecutionLifecycle: lifecycle,
		})
		if err != nil {
			t.Fatalf("ExecuteStream failed: %v", err)
		}
		var combined strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk err: %v", chunk.Err)
			}
			combined.Write(chunk.Payload)
		}
		if !strings.Contains(combined.String(), "response.completed") {
			t.Fatalf("missing response.completed in stream output: %s", combined.String())
		}
		if attemptCtx.Err() != nil {
			t.Fatalf("attemptCtx was canceled prematurely during stream: %v", attemptCtx.Err())
		}
		if lifecycle.binds.Load() != 1 {
			t.Fatalf("lifecycle Bind calls = %d, want 1", lifecycle.binds.Load())
		}
		if lifecycle.retains.Load() != 0 {
			t.Fatalf("lifecycle Retain calls = %d, want 0 for ephemeral HTTP-to-WS", lifecycle.retains.Load())
		}
		if lifecycle.ends.Load() != 0 {
			t.Fatalf("lifecycle End calls = %d, want 0", lifecycle.ends.Load())
		}
	})

	if wsHits.Load() != 2 || httpHits.Load() != 0 {
		t.Fatalf("hits = (ws:%d, http:%d), want (2, 0)", wsHits.Load(), httpHits.Load())
	}
}

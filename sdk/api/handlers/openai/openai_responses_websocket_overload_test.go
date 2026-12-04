package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const issue8663OverloadBody = `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","code":"server_is_overloaded"},"headers":{"retry-after":"347","retry-after-ms":"347000"}}`

const issue8663OverloadBodyWithoutHeaders = `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","code":"server_is_overloaded"}}`

const issue8663OverloadWSFrame = `{"type":"error","status":502,"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","code":"server_is_overloaded"},"headers":{"retry-after":"347","retry-after-ms":"347000"}}`

type issue8663StatusError struct {
	status int
	msg    string
}

func (e issue8663StatusError) Error() string {
	return e.msg
}

func (e issue8663StatusError) StatusCode() int {
	return e.status
}

func extractRetryAfterHeader(payload []byte) string {
	if v := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "headers.Retry-After").String()); v != "" {
		return v
	}
	if v := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "headers.retry-after").String()); v != "" {
		return v
	}
	return ""
}

func TestShouldExposeResponsesUpstreamErrorOverload(t *testing.T) {
	overloadErr := issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8663OverloadBody,
	}
	if clienterror.IsRequestFault(http.StatusBadGateway, overloadErr) {
		t.Fatal("server_is_overloaded must not be classified as a client request fault")
	}

	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{
			name:   "502 server_is_overloaded with top-level headers",
			status: http.StatusBadGateway,
			body:   issue8663OverloadBody,
			want:   true,
		},
		{
			name:   "503 server_is_overloaded",
			status: http.StatusServiceUnavailable,
			body:   `{"type":"error","status":503,"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","code":"server_is_overloaded"}}`,
			want:   true,
		},
		{
			name:   "response.failed server_is_overloaded",
			status: http.StatusBadGateway,
			body:   `{"type":"response.failed","response":{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"overloaded"}}}`,
			want:   true,
		},
		{
			name:   "plain 502 bad gateway remains hidden",
			status: http.StatusBadGateway,
			body:   "bad gateway",
			want:   false,
		},
		{
			name:   "plain 503 service unavailable remains hidden",
			status: http.StatusServiceUnavailable,
			body:   `{"error":{"type":"server_error","code":"internal_server_error","message":"temporary failure"}}`,
			want:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errMsg := &interfaces.ErrorMessage{
				StatusCode: tc.status,
				Error:      issue8663StatusError{status: tc.status, msg: tc.body},
			}
			if got := shouldExposeResponsesUpstreamError(errMsg); got != tc.want {
				t.Fatalf("shouldExposeResponsesUpstreamError() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestResponsesWebsocketOverloadDisconnectChannelExposesPayloadAndCloseFrame(t *testing.T) {
	serverErrCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			serverErrCh <- errUpgrade
			return
		}
		writer := newResponsesWebsocketWriter(conn)
		disconnectErr := issue8663StatusError{
			status: http.StatusBadGateway,
			msg:    issue8663OverloadBody,
		}
		if closed := writer.closeForUpstreamDisconnect(disconnectErr, newInMemoryWebsocketTimelineLog()); !closed {
			serverErrCh <- errors.New("closeForUpstreamDisconnect returned false")
			return
		}
		serverErrCh <- nil
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Logf("close handshake response body: %v", errClose)
			}
		}()
	}
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Logf("close client websocket: %v", errClose)
		}
	}()

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, payload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected overload JSON error frame, got read error: %v", errRead)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("msgType = %d, want TextMessage (%d)", msgType, websocket.TextMessage)
	}
	if got := ojson.GetBytesNoCopy(payload, "type").String(); got != wsEventTypeError {
		t.Fatalf("payload type = %q, want %q; payload=%s", got, wsEventTypeError, payload)
	}
	if got := int(ojson.GetBytesNoCopy(payload, "status").Int()); got != http.StatusBadGateway {
		t.Fatalf("payload status = %d, want %d; payload=%s", got, http.StatusBadGateway, payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("payload error.code = %q, want server_is_overloaded; payload=%s", got, payload)
	}
	if got := extractRetryAfterHeader(payload); got != "347" {
		t.Fatalf("payload Retry-After header = %q, want 347; payload=%s", got, payload)
	}

	_, extra, errCloseFrame := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errCloseFrame, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013) close frame after error payload, got payload=%s err=%v", extra, errCloseFrame)
	}

	if errServer := <-serverErrCh; errServer != nil {
		t.Fatalf("server error: %v", errServer)
	}
}

func TestResponsesWebsocketUpstream502OverloadExposesErrorRetryAfterAndCloseFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name string
		mode string
	}{
		{name: "ws_upgrade_http_502_header_only", mode: "http_502_header_only"},
		{name: "ws_upgrade_http_502_body_headers_only", mode: "http_502_body_only"},
		{name: "ws_frame_502_pre_output", mode: "ws_pre_output"},
		{name: "ws_frame_502_mid_stream", mode: "ws_mid_stream"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.mode == "http_502_header_only" {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After", "347")
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte(issue8663OverloadBodyWithoutHeaders))
					return
				}
				if tc.mode == "http_502_body_only" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte(issue8663OverloadBody))
					return
				}
				c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if errUpgrade != nil {
					t.Error(errUpgrade)
					return
				}
				defer func() {
					if errClose := c.Close(); errClose != nil {
						t.Logf("close upstream websocket: %v", errClose)
					}
				}()
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, _, errRead := c.ReadMessage()
				if errRead != nil {
					return
				}
				if tc.mode == "ws_mid_stream" {
					_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-overload-1","status":"in_progress","output":[]}}`))
				}
				_ = c.WriteMessage(websocket.TextMessage, []byte(issue8663OverloadWSFrame))
			}))
			t.Cleanup(upstream.Close)

			cfg := &config.Config{
				DisableCooling:      true,
				RequestRetry:        0,
				MaxRetryCredentials: 1,
			}
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

			modelName := "codex-issue8663-" + tc.mode
			authID := "auth-issue8663-" + tc.mode
			if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
				ID:       authID,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":    "key-issue8663",
					"base_url":   upstream.URL,
					"websockets": "true",
				},
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelName}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

			base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
			h := NewOpenAIResponsesAPIHandler(base)
			router := gin.New()
			router.GET("/v1/responses", h.ResponsesWebsocket)
			downstream := httptest.NewServer(router)
			t.Cleanup(downstream.Close)
			wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

			conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if resp != nil && resp.Body != nil {
				defer func() {
					if errClose := resp.Body.Close(); errClose != nil {
						t.Logf("close downstream handshake response body: %v", errClose)
					}
				}()
			}
			if errDial != nil {
				t.Fatalf("dial downstream websocket: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close downstream websocket: %v", errClose)
				}
			}()

			req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"hello"}]}`, modelName)
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
				t.Fatalf("write request: %v", errWrite)
			}

			var errFrame []byte
			for {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				msgType, frame, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Fatalf("expected overload JSON error frame, got read error: %v", errRead)
				}
				if msgType != websocket.TextMessage {
					t.Fatalf("msgType = %d, want TextMessage (%d)", msgType, websocket.TextMessage)
				}
				eventType := ojson.GetBytesNoCopy(frame, "type").String()
				if eventType == "response.created" && tc.mode == "ws_mid_stream" {
					continue
				}
				if eventType == wsEventTypeError {
					errFrame = frame
					break
				}
				t.Fatalf("unexpected frame before overload error: %s", frame)
			}

			if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusBadGateway {
				t.Fatalf("errFrame status = %d, want %d; frame=%s", got, http.StatusBadGateway, errFrame)
			}
			if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
				t.Fatalf("errFrame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
			}
			if got := ojson.GetBytesNoCopy(errFrame, "error.type").String(); got != "service_unavailable_error" {
				t.Fatalf("errFrame error.type = %q, want service_unavailable_error; frame=%s", got, errFrame)
			}
			retryAfterStr := extractRetryAfterHeader(errFrame)
			retryAfterSec, errConv := strconv.Atoi(retryAfterStr)
			if errConv != nil || retryAfterSec < 340 || retryAfterSec > 347 {
				t.Fatalf("errFrame Retry-After = %q, want ~347; frame=%s", retryAfterStr, errFrame)
			}

			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, extra, errAfter := conn.ReadMessage()
			var closeErr *websocket.CloseError
			if !errors.As(errAfter, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
				t.Fatalf("expected CloseTryAgainLater (1013) close frame after error payload, got extra=%s err=%v", extra, errAfter)
			}
		})
	}
}

func TestResponsesWebsocketOverloadFailoverWithHealthyAlternative(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var authACalls, authBCalls atomic.Int32
	var authBOverload atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if authHeader == "Bearer key-a" {
			authACalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "347")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(issue8663OverloadBody))
			return
		}
		if authHeader == "Bearer key-b" {
			authBCalls.Add(1)
			if authBOverload.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "347")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(issue8663OverloadBody))
				return
			}
			c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Error(errUpgrade)
				return
			}
			defer func() {
				if errClose := c.Close(); errClose != nil {
					t.Logf("close upstream websocket: %v", errClose)
				}
			}()
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, errRead := c.ReadMessage()
			if errRead != nil {
				return
			}
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-b-1","status":"in_progress","output":[]}}`))
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-b-1","status":"completed","output":[{"id":"msg-b-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`))
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		DisableCooling:      true,
		RequestRetry:        0,
		MaxRetryCredentials: 2,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

	modelName := "codex-issue8663-failover"
	for _, spec := range []struct {
		id  string
		key string
	}{
		{id: "auth-a", key: "key-a"},
		{id: "auth-b", key: "key-b"},
	} {
		if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
			ID:       spec.id,
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"api_key":    spec.key,
				"base_url":   upstream.URL,
				"websockets": "true",
			},
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(spec.id, "codex", []*registry.ModelInfo{{ID: modelName}})
		authID := spec.id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

	// 1. When auth-a fails with 502 server_is_overloaded, CPA fails over silently to healthy auth-b.
	conn1, resp1, errDial1 := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp1 != nil && resp1.Body != nil {
		defer func() {
			if errClose := resp1.Body.Close(); errClose != nil {
				t.Logf("close handshake response body: %v", errClose)
			}
		}()
	}
	if errDial1 != nil {
		t.Fatalf("dial first downstream websocket: %v", errDial1)
	}
	defer func() {
		if errClose := conn1.Close(); errClose != nil {
			t.Logf("close first downstream websocket: %v", errClose)
		}
	}()

	req1 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"failover"}]}`, modelName)
	if errWrite := conn1.WriteMessage(websocket.TextMessage, []byte(req1)); errWrite != nil {
		t.Fatalf("write request 1: %v", errWrite)
	}
	for {
		_ = conn1.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, frame, errRead := conn1.ReadMessage()
		if errRead != nil {
			t.Fatalf("expected failover to auth-b to succeed, got read error: %v", errRead)
		}
		if ojson.GetBytesNoCopy(frame, "type").String() == "response.completed" {
			break
		}
	}
	if authACalls.Load() != 1 || authBCalls.Load() != 1 {
		t.Fatalf("calls = (a=%d, b=%d), want (1, 1)", authACalls.Load(), authBCalls.Load())
	}

	// 2. When all credentials return 502 server_is_overloaded, the terminal overload frame and 1013 close frame are sent.
	authBOverload.Store(true)
	conn2, resp2, errDial2 := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp2 != nil && resp2.Body != nil {
		defer func() {
			if errClose := resp2.Body.Close(); errClose != nil {
				t.Logf("close second handshake response body: %v", errClose)
			}
		}()
	}
	if errDial2 != nil {
		t.Fatalf("dial second downstream websocket: %v", errDial2)
	}
	defer func() {
		if errClose := conn2.Close(); errClose != nil {
			t.Logf("close second downstream websocket: %v", errClose)
		}
	}()

	req2 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-2","role":"user","content":"all overloaded"}]}`, modelName)
	if errWrite := conn2.WriteMessage(websocket.TextMessage, []byte(req2)); errWrite != nil {
		t.Fatalf("write request 2: %v", errWrite)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, errFrame, errRead2 := conn2.ReadMessage()
	if errRead2 != nil {
		t.Fatalf("expected terminal overload error frame when all credentials fail, got read error: %v", errRead2)
	}
	if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusBadGateway {
		t.Fatalf("errFrame status = %d, want %d; frame=%s", got, http.StatusBadGateway, errFrame)
	}
	if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("errFrame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
	}
	if got := extractRetryAfterHeader(errFrame); got == "" {
		t.Fatalf("errFrame Retry-After header is empty; frame=%s", errFrame)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra, errClose2 := conn2.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose2, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013) close frame, got extra=%s err=%v", extra, errClose2)
	}
}

func TestResponsesWebsocketPinnedSingleCredentialContinuationOverload(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var returnOverload atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Error(errUpgrade)
			return
		}
		defer func() {
			if errClose := c.Close(); errClose != nil {
				t.Logf("close upstream websocket: %v", errClose)
			}
		}()
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		for turn := 1; ; turn++ {
			_, payload, errRead := c.ReadMessage()
			if errRead != nil {
				return
			}
			if ojson.GetBytesNoCopy(payload, "type").String() != "response.create" {
				continue
			}
			if returnOverload.Load() {
				_ = c.WriteMessage(websocket.TextMessage, []byte(issue8663OverloadWSFrame))
				continue
			}
			respID := fmt.Sprintf("resp-pin-%d", turn)
			_ = c.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"status":"in_progress","output":[]}}`, respID)))
			_ = c.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[{"id":"msg-%d","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`, respID, turn)))
		}
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		DisableCooling:      true,
		RequestRetry:        0,
		MaxRetryCredentials: 1,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

	modelName := "codex-issue8663-pinned-single"
	authID := "auth-issue8663-pinned-single"
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:       authID,
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":    "key-pin-single",
			"base_url":   upstream.URL,
			"websockets": "true",
		},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

	conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Logf("close handshake response body: %v", errClose)
			}
		}()
	}
	if errDial != nil {
		t.Fatalf("dial downstream websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Logf("close downstream websocket: %v", errClose)
		}
	}()

	req1 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"hello"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req1)); errWrite != nil {
		t.Fatalf("write request 1: %v", errWrite)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, frame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("turn 1 failed: %v", errRead)
		}
		if ojson.GetBytesNoCopy(frame, "type").String() == "response.completed" {
			break
		}
	}

	returnOverload.Store(true)
	req2 := fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"resp-pin-1","input":[{"type":"message","id":"msg-2","role":"user","content":"followup"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req2)); errWrite != nil {
		t.Fatalf("write request 2: %v", errWrite)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, errFrame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected overload JSON error frame on single-credential continuation, got error: %v", errRead)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("msgType = %d, want TextMessage (%d)", msgType, websocket.TextMessage)
	}
	if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusBadGateway {
		t.Fatalf("errFrame status = %d, want %d; frame=%s", got, http.StatusBadGateway, errFrame)
	}
	if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("errFrame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
	}
	if got := extractRetryAfterHeader(errFrame); got == "" {
		t.Fatalf("errFrame Retry-After header is empty; frame=%s", errFrame)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra, errCloseFrame := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errCloseFrame, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013) close frame, got extra=%s err=%v", extra, errCloseFrame)
	}
}

func TestBuildResponsesWebsocketErrorPayloadBodyHeadersOnlyPromoteRetryAfter(t *testing.T) {
	bodyWithSensitiveHeaders := `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","code":"server_is_overloaded"},"headers":{"retry-after":"347","retry-after-ms":"347000","set-cookie":"session=secret","x-internal-host":"node-7"}}`
	payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
		StatusCode: http.StatusBadGateway,
		Error:      issue8663StatusError{status: http.StatusBadGateway, msg: bodyWithSensitiveHeaders},
	})
	if errBuild != nil {
		t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
	}
	if got := extractRetryAfterHeader(payload); got != "347" {
		t.Fatalf("Retry-After = %q, want 347; payload=%s", got, payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "headers.retry-after-ms").String(); got != "347000" {
		t.Fatalf("retry-after-ms = %q, want 347000; payload=%s", got, payload)
	}
	if ojson.GetBytesNoCopy(payload, "headers.set-cookie").Exists() || ojson.GetBytesNoCopy(payload, "headers.Set-Cookie").Exists() {
		t.Fatalf("Set-Cookie header leaked from error body into websocket headers: %s", payload)
	}
	if ojson.GetBytesNoCopy(payload, "headers.x-internal-host").Exists() || ojson.GetBytesNoCopy(payload, "headers.X-Internal-Host").Exists() {
		t.Fatalf("x-internal-host header leaked from error body into websocket headers: %s", payload)
	}
}

type issue8663ConcurrentDisconnectExecutor struct {
	websocketUpstreamDisconnectExecutor
	streamErrCh    <-chan error
	onCloseSession func()
}

func (e *issue8663ConcurrentDisconnectExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 2)
	go func() {
		defer close(chunks)
		chunks <- coreexecutor.StreamChunk{
			Payload: []byte(`{"type":"response.created","response":{"id":"resp-race-1","status":"in_progress","output":[]}}`),
		}
		if errStream := <-e.streamErrCh; errStream != nil {
			chunks <- coreexecutor.StreamChunk{Err: errStream}
		}
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *issue8663ConcurrentDisconnectExecutor) CloseExecutionSession(sessionID string) {
	if e.onCloseSession != nil {
		e.onCloseSession()
	}
}

func TestResponsesWebsocketMidStreamOverloadConcurrentDisconnectDoesNotCloseEarly(t *testing.T) {
	gin.SetMode(gin.TestMode)

	ownerPaused := make(chan struct{})
	releaseOwner := make(chan struct{})
	deferEntered := make(chan struct{})
	var pauseOnce atomic.Bool
	var deferOnce atomic.Bool

	hook := func() {
		if pauseOnce.CompareAndSwap(false, true) {
			close(ownerPaused)
			<-releaseOwner
		}
	}
	responsesWebsocketBeforeTerminalWriteHook.Store(&hook)
	t.Cleanup(func() {
		responsesWebsocketBeforeTerminalWriteHook.Store(nil)
	})

	streamErrCh := make(chan error, 1)
	subscribedCh := make(chan string, 1)
	disconnectErr := issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8663OverloadBody,
	}

	exec := &issue8663ConcurrentDisconnectExecutor{
		websocketUpstreamDisconnectExecutor: websocketUpstreamDisconnectExecutor{
			provider:   "codex",
			subscribed: subscribedCh,
		},
		streamErrCh: streamErrCh,
		onCloseSession: func() {
			if deferOnce.CompareAndSwap(false, true) {
				close(deferEntered)
			}
		},
	}

	cfg := &config.Config{
		DisableCooling:      true,
		RequestRetry:        0,
		MaxRetryCredentials: 1,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(exec)

	modelName := "codex-issue8663-race"
	authID := "auth-issue8663-race"
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:       authID,
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":    "key-race",
			"websockets": "true",
		},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

	conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Logf("close handshake response body: %v", errClose)
			}
		}()
	}
	if errDial != nil {
		t.Fatalf("dial downstream websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Logf("close downstream websocket: %v", errClose)
		}
	}()

	req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"race"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
		t.Fatalf("write request: %v", errWrite)
	}

	// Wait for response.created so the turn is actively streaming mid-response.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, createdFrame, errCreated := conn.ReadMessage()
	if errCreated != nil {
		t.Fatalf("read response.created: %v", errCreated)
	}
	if got := ojson.GetBytesNoCopy(createdFrame, "type").String(); got != "response.created" {
		t.Fatalf("first frame type = %q, want response.created", got)
	}

	var sessionID string
	select {
	case sessionID = <-subscribedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream disconnect subscription")
	}

	// 1. Trigger the disconnect subscriber first and pause it right after it claims closing ownership.
	exec.TriggerDisconnect(sessionID, disconnectErr)
	select {
	case <-ownerPaused:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for disconnect writer to claim terminal close ownership")
	}

	// 2. Deliver the same error on the stream error channel so the forwarding goroutine exits into defer.
	streamErrCh <- disconnectErr
	select {
	case <-deferEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handler defer to begin shutdown while disconnect writer holds ownership")
	}

	// 3. Release the disconnect writer and verify the handler waited instead of tearing down conn early.
	close(releaseOwner)

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, errFrame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected overload JSON error frame after concurrent disconnect race, got error: %v", errRead)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("msgType = %d, want TextMessage (%d)", msgType, websocket.TextMessage)
	}
	if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusBadGateway {
		t.Fatalf("errFrame status = %d, want %d; frame=%s", got, http.StatusBadGateway, errFrame)
	}
	if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("errFrame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
	}
	if got := extractRetryAfterHeader(errFrame); got != "347" {
		t.Fatalf("errFrame Retry-After = %q, want 347; frame=%s", got, errFrame)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra, errCloseFrame := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errCloseFrame, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013) close frame after concurrent disconnect race, got extra=%s err=%v", extra, errCloseFrame)
	}
}

func TestResponsesWebsocketTerminalCloseWaitsForActiveDataWrite(t *testing.T) {
	createdPayload := []byte(`{"type":"response.created","response":{"id":"resp-active-write-1","status":"in_progress","output":[]}}`)

	cases := []struct {
		name           string
		wantErrorFrame bool
		closeFn        func(w *responsesWebsocketWriter) (bool, error)
	}{
		{
			name:           "closeWithPayloadAndCloseFrame",
			wantErrorFrame: true,
			closeFn: func(w *responsesWebsocketWriter) (bool, error) {
				return w.closeWithPayloadAndCloseFrame([]byte(issue8663OverloadWSFrame), websocket.CloseTryAgainLater, "overloaded")
			},
		},
		{
			name:           "closeWithCloseFrame",
			wantErrorFrame: false,
			closeFn: func(w *responsesWebsocketWriter) (bool, error) {
				return w.closeWithCloseFrame(websocket.CloseTryAgainLater, "server is overloaded")
			},
		},
		{
			name:           "closeForUpstreamDisconnect",
			wantErrorFrame: true,
			closeFn: func(w *responsesWebsocketWriter) (bool, error) {
				disconnectErr := issue8663StatusError{
					status: http.StatusBadGateway,
					msg:    issue8663OverloadBody,
				}
				timeline := newInMemoryWebsocketTimelineLog()
				closed := w.closeForUpstreamDisconnect(disconnectErr, timeline)
				if !closed {
					return false, errors.New("closeForUpstreamDisconnect returned false")
				}
				if !strings.Contains(timeline.String(), "server_is_overloaded") {
					return false, fmt.Errorf("timeline missing overload payload: %s", timeline.String())
				}
				return true, nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverErrCh := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
				if errUpgrade != nil {
					serverErrCh <- errUpgrade
					return
				}
				writer := newResponsesWebsocketWriter(conn)

				// Simulate an in-flight writeResponsesWebsocketPayload holding writeMu.
				writer.writeMu.Lock()
				if errWrite := conn.WriteMessage(websocket.TextMessage, createdPayload); errWrite != nil {
					writer.writeMu.Unlock()
					serverErrCh <- errWrite
					return
				}

				type closeResult struct {
					wrote bool
					err   error
				}
				closeDone := make(chan closeResult, 1)
				go func() {
					wrote, errClose := tc.closeFn(writer)
					closeDone <- closeResult{wrote: wrote, err: errClose}
				}()

				deadline := time.Now().Add(time.Second)
				for !writer.closing.Load() && time.Now().Before(deadline) {
					runtime.Gosched()
				}
				if !writer.closing.Load() {
					writer.writeMu.Unlock()
					serverErrCh <- errors.New("terminal close did not claim closing state")
					return
				}

				// Ensure the terminal closer waits while writeMu is held instead of returning early.
				select {
				case res := <-closeDone:
					writer.writeMu.Unlock()
					serverErrCh <- fmt.Errorf("terminal close returned early while writeMu held: wrote=%t err=%v", res.wrote, res.err)
					return
				case <-time.After(25 * time.Millisecond):
				}

				writer.writeMu.Unlock()
				res := <-closeDone
				if !res.wrote || res.err != nil {
					serverErrCh <- fmt.Errorf("terminal close after writeMu unlock failed: wrote=%t err=%v", res.wrote, res.err)
					return
				}
				serverErrCh <- nil
			}))
			defer server.Close()

			wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
			conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if resp != nil && resp.Body != nil {
				defer func() {
					if errClose := resp.Body.Close(); errClose != nil {
						t.Logf("close handshake response body: %v", errClose)
					}
				}()
			}
			if errDial != nil {
				t.Fatalf("dial websocket: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close client websocket: %v", errClose)
				}
			}()

			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, firstFrame, errFirst := conn.ReadMessage()
			if errFirst != nil {
				t.Fatalf("read response.created: %v", errFirst)
			}
			if got := ojson.GetBytesNoCopy(firstFrame, "type").String(); got != "response.created" {
				t.Fatalf("first frame type = %q, want response.created", got)
			}

			if tc.wantErrorFrame {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				msgType, errFrame, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Fatalf("expected overload JSON error frame after response.created, got: %v", errRead)
				}
				if msgType != websocket.TextMessage {
					t.Fatalf("msgType = %d, want TextMessage (%d)", msgType, websocket.TextMessage)
				}
				if got := ojson.GetBytesNoCopy(errFrame, "type").String(); got != wsEventTypeError {
					t.Fatalf("error frame type = %q, want %q; frame=%s", got, wsEventTypeError, errFrame)
				}
				if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
					t.Fatalf("error frame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
				}
				if got := extractRetryAfterHeader(errFrame); got != "347" {
					t.Fatalf("error frame Retry-After = %q, want 347; frame=%s", got, errFrame)
				}
			}

			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, extra, errCloseFrame := conn.ReadMessage()
			var closeErr *websocket.CloseError
			if !errors.As(errCloseFrame, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
				t.Fatalf("expected CloseTryAgainLater (1013) close frame, got extra=%s err=%v", extra, errCloseFrame)
			}

			if errServer := <-serverErrCh; errServer != nil {
				t.Fatalf("server error: %v", errServer)
			}
		})
	}
}

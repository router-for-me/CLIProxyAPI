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
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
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

func TestResponsesWebsocketMidStreamOverloadSuppressesRetryAfterWithHealthyAlternative(t *testing.T) {
	gin.SetMode(gin.TestMode)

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
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, _, errRead := c.ReadMessage(); errRead != nil {
			return
		}
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-8789-mid-1","status":"in_progress","output":[]}}`))
		_ = c.WriteMessage(websocket.TextMessage, []byte(issue8663OverloadWSFrame))
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 2,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

	modelName := "codex-issue8789-midstream-healthy-sibling"
	for _, spec := range []struct {
		id  string
		key string
	}{
		{id: "auth-8789-mid-a", key: "key-a"},
		{id: "auth-8789-mid-b", key: "key-b"},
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

	req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"hello"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
		t.Fatalf("write request: %v", errWrite)
	}

	var errFrame []byte
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, frame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("expected overload JSON error frame, got read error: %v", errRead)
		}
		eventType := ojson.GetBytesNoCopy(frame, "type").String()
		if eventType == "response.created" {
			continue
		}
		if eventType == wsEventTypeError {
			errFrame = frame
			break
		}
		t.Fatalf("unexpected frame before overload error: %s", frame)
	}

	if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusBadGateway {
		t.Fatalf("errFrame status = %d, want 502; frame=%s", got, errFrame)
	}
	if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("errFrame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
	}
	if got := extractRetryAfterHeader(errFrame); got != "" {
		t.Fatalf("single-credential Retry-After leaked despite healthy alternative: %q; frame=%s", got, errFrame)
	}
	if got := strings.TrimSpace(ojson.GetBytesNoCopy(errFrame, "headers.retry-after-ms").String()); got != "" {
		t.Fatalf("single-credential retry-after-ms leaked despite healthy alternative: %q; frame=%s", got, errFrame)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013), got extra=%s err=%v", extra, errClose)
	}
}

type issue8789PinnedRaceExecutor struct {
	websocketUpstreamDisconnectExecutor
	turn         atomic.Int32
	turn2Created chan struct{}
	streamErrCh  <-chan error
}

func (e *issue8789PinnedRaceExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	turn := e.turn.Add(1)
	chunks := make(chan coreexecutor.StreamChunk, 3)
	if turn == 1 {
		chunks <- coreexecutor.StreamChunk{
			Payload: []byte(`{"type":"response.created","response":{"id":"resp-8789-pin-1","status":"in_progress","output":[]}}`),
		}
		chunks <- coreexecutor.StreamChunk{
			Payload: []byte(`{"type":"response.completed","response":{"id":"resp-8789-pin-1","status":"completed","output":[{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`),
		}
		close(chunks)
		return &coreexecutor.StreamResult{Chunks: chunks}, nil
	}
	go func() {
		defer close(chunks)
		chunks <- coreexecutor.StreamChunk{
			Payload: []byte(`{"type":"response.created","response":{"id":"resp-8789-pin-2","status":"in_progress","output":[]}}`),
		}
		if e.turn2Created != nil {
			close(e.turn2Created)
		}
		if errStream := <-e.streamErrCh; errStream != nil {
			chunks <- coreexecutor.StreamChunk{Err: errStream}
		}
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func TestResponsesWebsocketPinnedContinuationMidStreamOverloadReplays1012InsteadOfDisconnect502(t *testing.T) {
	gin.SetMode(gin.TestMode)

	streamErrCh := make(chan error, 1)
	subscribedCh := make(chan string, 1)
	turn2Created := make(chan struct{})
	exec := &issue8789PinnedRaceExecutor{
		websocketUpstreamDisconnectExecutor: websocketUpstreamDisconnectExecutor{
			provider:   "codex",
			subscribed: subscribedCh,
		},
		turn2Created: turn2Created,
		streamErrCh:  streamErrCh,
	}

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 2,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(exec)

	modelName := "codex-issue8789-pinned-race"
	for _, spec := range []struct {
		id  string
		key string
	}{
		{id: "auth-8789-pin-a", key: "key-a"},
		{id: "auth-8789-pin-b", key: "key-b"},
	} {
		if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
			ID:       spec.id,
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"api_key":    spec.key,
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

	var sessionID string
	select {
	case sessionID = <-subscribedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream disconnect subscription")
	}

	// Turn 1 completes on auth-8789-pin-a and pins the websocket session.
	req1 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"turn 1"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req1)); errWrite != nil {
		t.Fatalf("write turn 1: %v", errWrite)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, frame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("turn 1 read error: %v", errRead)
		}
		if ojson.GetBytesNoCopy(frame, "type").String() == "response.completed" {
			break
		}
	}

	// Turn 2 continues on the pinned credential and emits response.created before 502 overload.
	req2 := fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"resp-8789-pin-1","input":[{"type":"message","id":"msg-2","role":"user","content":"turn 2"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req2)); errWrite != nil {
		t.Fatalf("write turn 2: %v", errWrite)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, createdFrame, errCreated := conn.ReadMessage()
	if errCreated != nil {
		t.Fatalf("turn 2 response.created read error: %v", errCreated)
	}
	if got := ojson.GetBytesNoCopy(createdFrame, "type").String(); got != "response.created" {
		t.Fatalf("turn 2 first frame = %q, want response.created", got)
	}

	overloadErr := issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8663OverloadBody,
	}
	// Fire disconnectCh ahead of streamErrCh so the subscriber races first.
	exec.TriggerDisconnect(sessionID, overloadErr)
	streamErrCh <- overloadErr

	// Healthy alternative auth-8789-pin-b is available, so the handler must close with
	// 1012 (replay on a fresh socket) instead of hijacking with 502 + Retry-After + 1013.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, unexpectedFrame, errClose := conn.ReadMessage()
	if errClose == nil {
		t.Fatalf("expected 1012 replay close instead of error payload frame: %s", unexpectedFrame)
	}
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseServiceRestart {
		t.Fatalf("expected CloseServiceRestart (1012) for pinned continuation failover, got err=%v", errClose)
	}
}

func TestResponsesWebsocketAllCoolingOverloadAuthUnavailableExposesOverloadAnd1013(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 2,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

	modelName := "codex-issue8789-all-cooling-overload"
	for _, spec := range []struct {
		id       string
		key      string
		cooldown time.Duration
	}{
		{id: "auth-8789-cool-a", key: "key-a", cooldown: 25 * time.Second},
		{id: "auth-8789-cool-b", key: "key-b", cooldown: 347 * time.Second},
	} {
		if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
			ID:       spec.id,
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"api_key":    spec.key,
				"websockets": "true",
			},
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(spec.id, "codex", []*registry.ModelInfo{{ID: modelName}})
		authID := spec.id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

		retryAfter := spec.cooldown
		manager.MarkResult(context.Background(), coreauth.Result{
			AuthID:     spec.id,
			Provider:   "codex",
			Model:      modelName,
			Success:    false,
			RetryAfter: &retryAfter,
			Error: &coreauth.Error{
				HTTPStatus: http.StatusBadGateway,
				Message:    issue8663OverloadBody,
			},
		})
	}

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

	req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"all cooling"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
		t.Fatalf("write request: %v", errWrite)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, errFrame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected overload JSON error frame when all credentials are in overload cooldown, got read error: %v", errRead)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("msgType = %d, want TextMessage (%d)", msgType, websocket.TextMessage)
	}
	if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusServiceUnavailable {
		t.Fatalf("errFrame status = %d, want 503; frame=%s", got, errFrame)
	}
	if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("errFrame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
	}
	if got := ojson.GetBytesNoCopy(errFrame, "error.type").String(); got != "service_unavailable_error" {
		t.Fatalf("errFrame error.type = %q, want service_unavailable_error; frame=%s", got, errFrame)
	}
	retryAfterStr := extractRetryAfterHeader(errFrame)
	retryAfterSec, errConv := strconv.Atoi(retryAfterStr)
	if errConv != nil || retryAfterSec <= 0 || retryAfterSec > 30 {
		t.Fatalf("errFrame Retry-After = %q, want earliest pool cooldown (~25s, not 347s); frame=%s", retryAfterStr, errFrame)
	}
	if got := strings.TrimSpace(ojson.GetBytesNoCopy(errFrame, "headers.retry-after-ms").String()); got != "" {
		t.Fatalf("stale embedded retry-after-ms leaked into all-cooling 503 payload: %q; frame=%s", got, errFrame)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013), got extra=%s err=%v", extra, errClose)
	}
}

func TestResponsesWebsocketPinnedContinuationMidStreamOverloadStreamFirstRaceReplays1012(t *testing.T) {
	gin.SetMode(gin.TestMode)

	streamErrCh := make(chan error, 1)
	subscribedCh := make(chan string, 1)
	turn2Created := make(chan struct{})
	exec := &issue8789PinnedRaceExecutor{
		websocketUpstreamDisconnectExecutor: websocketUpstreamDisconnectExecutor{
			provider:   "codex",
			subscribed: subscribedCh,
		},
		turn2Created: turn2Created,
		streamErrCh:  streamErrCh,
	}

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 2,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(exec)

	modelName := "codex-issue8789-pinned-stream-first-race"
	for _, spec := range []struct {
		id  string
		key string
	}{
		{id: "auth-8789-sf-a", key: "key-a"},
		{id: "auth-8789-sf-b", key: "key-b"},
	} {
		if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
			ID:       spec.id,
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"api_key":    spec.key,
				"websockets": "true",
			},
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(spec.id, "codex", []*registry.ModelInfo{{ID: modelName}})
		authID := spec.id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}

	replayPaused := make(chan struct{})
	releaseReplay := make(chan struct{})
	disconnectDone := make(chan struct{})

	beforeReplayHook := func() {
		close(replayPaused)
		<-releaseReplay
	}
	afterDisconnectHook := func() {
		close(disconnectDone)
	}
	responsesWebsocketBeforeReplayCloseHook.Store(&beforeReplayHook)
	responsesWebsocketAfterDisconnectSubscriberHook.Store(&afterDisconnectHook)
	t.Cleanup(func() {
		responsesWebsocketBeforeReplayCloseHook.Store(nil)
		responsesWebsocketAfterDisconnectSubscriberHook.Store(nil)
	})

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

	var sessionID string
	select {
	case sessionID = <-subscribedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream disconnect subscription")
	}

	// Turn 1 completes on auth-8789-sf-a and pins the websocket session.
	req1 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"turn 1"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req1)); errWrite != nil {
		t.Fatalf("write turn 1: %v", errWrite)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, frame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("turn 1 read error: %v", errRead)
		}
		if ojson.GetBytesNoCopy(frame, "type").String() == "response.completed" {
			break
		}
	}

	// Turn 2 continues on the pinned credential and emits response.created before 502 overload.
	req2 := fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"resp-8789-pin-1","input":[{"type":"message","id":"msg-2","role":"user","content":"turn 2"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req2)); errWrite != nil {
		t.Fatalf("write turn 2: %v", errWrite)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, createdFrame, errCreated := conn.ReadMessage()
	if errCreated != nil {
		t.Fatalf("turn 2 response.created read error: %v", errCreated)
	}
	if got := ojson.GetBytesNoCopy(createdFrame, "type").String(); got != "response.created" {
		t.Fatalf("turn 2 first frame = %q, want response.created", got)
	}

	overloadErr := issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8663OverloadBody,
	}
	// Deliver streamErrCh FIRST so forwardResponsesWebsocket returns and enters the
	// window right before writer.closeForUpstreamError(replayErr).
	streamErrCh <- overloadErr

	select {
	case <-replayPaused:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handler to reach replay close window")
	}

	// Fire disconnectCh while the handler is paused in that exact window and wait for
	// the disconnect subscriber to finish before releasing the 1012 replay close.
	exec.TriggerDisconnect(sessionID, overloadErr)
	select {
	case <-disconnectDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for disconnect subscriber to complete")
	}
	close(releaseReplay)

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, unexpectedFrame, errClose := conn.ReadMessage()
	if errClose == nil {
		t.Fatalf("expected 1012 replay close instead of disconnect error payload frame: %s", unexpectedFrame)
	}
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseServiceRestart {
		t.Fatalf("expected CloseServiceRestart (1012) for stream-first pinned continuation failover, got err=%v", errClose)
	}
}

func TestResponsesWebsocketAllCoolingOverloadDoesNotLeakPriorCallerErrorObject(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const sensitiveCaller1OverloadBody = `{"error":{"message":"Overloaded on shard https://internal.example/trace?secret=caller1","type":"service_unavailable_error","code":"server_is_overloaded","param":"caller1_secret_param","request_id":"req_caller_1_private"},"headers":{"retry-after":"25","retry-after-ms":"25000"}}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "25")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(sensitiveCaller1OverloadBody))
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 1,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

	modelName := "codex-issue8789-no-cross-caller-leak"
	authID := "auth-8789-noleak-a"
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:       authID,
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":    "key-a",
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

	// Caller 1 hits the upstream 502 overload and puts the credential into cooldown.
	conn1, resp1, errDial1 := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp1 != nil && resp1.Body != nil {
		defer func() {
			if errClose := resp1.Body.Close(); errClose != nil {
				t.Logf("close caller1 handshake body: %v", errClose)
			}
		}()
	}
	if errDial1 != nil {
		t.Fatalf("dial caller1 websocket: %v", errDial1)
	}
	defer func() {
		if errClose := conn1.Close(); errClose != nil {
			t.Logf("close caller1 websocket: %v", errClose)
		}
	}()
	req1 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-c1","role":"user","content":"caller 1"}]}`, modelName)
	if errWrite := conn1.WriteMessage(websocket.TextMessage, []byte(req1)); errWrite != nil {
		t.Fatalf("write caller1 request: %v", errWrite)
	}
	_ = conn1.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, errRead1 := conn1.ReadMessage(); errRead1 != nil {
		t.Fatalf("caller1 expected error frame, got %v", errRead1)
	}

	// Independent Caller 2 arrives while the pool is in all-cooling overload state.
	conn2, resp2, errDial2 := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp2 != nil && resp2.Body != nil {
		defer func() {
			if errClose := resp2.Body.Close(); errClose != nil {
				t.Logf("close caller2 handshake body: %v", errClose)
			}
		}()
	}
	if errDial2 != nil {
		t.Fatalf("dial caller2 websocket: %v", errDial2)
	}
	defer func() {
		if errClose := conn2.Close(); errClose != nil {
			t.Logf("close caller2 websocket: %v", errClose)
		}
	}()
	req2 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-c2","role":"user","content":"caller 2"}]}`, modelName)
	if errWrite := conn2.WriteMessage(websocket.TextMessage, []byte(req2)); errWrite != nil {
		t.Fatalf("write caller2 request: %v", errWrite)
	}

	_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, frame2, errRead2 := conn2.ReadMessage()
	if errRead2 != nil {
		t.Fatalf("caller2 expected sanitized overload error frame, got %v", errRead2)
	}
	if got := int(ojson.GetBytesNoCopy(frame2, "status").Int()); got != http.StatusServiceUnavailable {
		t.Fatalf("caller2 status = %d, want 503; frame=%s", got, frame2)
	}
	if got := ojson.GetBytesNoCopy(frame2, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("caller2 error.code = %q, want server_is_overloaded; frame=%s", got, frame2)
	}
	if got := ojson.GetBytesNoCopy(frame2, "error.type").String(); got != "service_unavailable_error" {
		t.Fatalf("caller2 error.type = %q, want service_unavailable_error; frame=%s", got, frame2)
	}
	if got := ojson.GetBytesNoCopy(frame2, "error.message").String(); got != responsesWebsocketCanonicalOverloadMessage {
		t.Fatalf("caller2 error.message = %q, want canonical %q; frame=%s", got, responsesWebsocketCanonicalOverloadMessage, frame2)
	}
	retryAfterStr := extractRetryAfterHeader(frame2)
	retryAfterSec, errConv := strconv.Atoi(retryAfterStr)
	if errConv != nil || retryAfterSec <= 0 || retryAfterSec > 30 {
		t.Fatalf("caller2 Retry-After = %q, want pool cooldown (~25s); frame=%s", retryAfterStr, frame2)
	}
	frameText := string(frame2)
	for _, secret := range []string{"internal.example", "secret=caller1", "caller1_secret_param", "req_caller_1_private"} {
		if strings.Contains(frameText, secret) {
			t.Fatalf("caller2 frame leaked prior caller detail %q: %s", secret, frameText)
		}
	}

	_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra2, errClose2 := conn2.ReadMessage()
	var closeErr2 *websocket.CloseError
	if !errors.As(errClose2, &closeErr2) || closeErr2.Code != websocket.CloseTryAgainLater {
		t.Fatalf("caller2 expected CloseTryAgainLater (1013), got extra=%s err=%v", extra2, errClose2)
	}
	for _, secret := range []string{"internal.example", "secret=caller1", "caller1_secret_param", "req_caller_1_private"} {
		if strings.Contains(closeErr2.Text, secret) {
			t.Fatalf("caller2 close reason leaked prior caller detail %q: %q", secret, closeErr2.Text)
		}
	}
}

type issue8789StaticModelRouter struct {
	targetProvider string
	targetModel    string
}

func (*issue8789StaticModelRouter) HasModelRouters() bool { return true }

func (r *issue8789StaticModelRouter) RouteModel(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
	return pluginapi.ModelRouteResponse{
		Handled:     true,
		TargetKind:  pluginapi.ModelRouteTargetProvider,
		Target:      r.targetProvider,
		TargetModel: r.targetModel,
	}, true
}

type issue8789DisconnectFirstExecutor struct {
	websocketUpstreamDisconnectExecutor
	createdSent chan struct{}
	streamHold  <-chan struct{}
}

func (e *issue8789DisconnectFirstExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 2)
	go func() {
		defer close(chunks)
		chunks <- coreexecutor.StreamChunk{
			Payload: []byte(`{"type":"response.created","response":{"id":"resp-8789-routed-1","status":"in_progress","output":[]}}`),
		}
		if e.createdSent != nil {
			close(e.createdSent)
		}
		<-e.streamHold
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func TestResponsesWebsocketDisconnectReconcilesRetryAfterUsingResolvedModelRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	subscribedCh := make(chan string, 1)
	createdSent := make(chan struct{})
	streamHold := make(chan struct{})
	defer close(streamHold)

	exec := &issue8789DisconnectFirstExecutor{
		websocketUpstreamDisconnectExecutor: websocketUpstreamDisconnectExecutor{
			provider:   "codex",
			subscribed: subscribedCh,
		},
		createdSent: createdSent,
		streamHold:  streamHold,
	}

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 2,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(exec)

	routedModel := "codex-issue8789-routed-target"
	for _, spec := range []struct {
		id  string
		key string
	}{
		{id: "auth-8789-route-a", key: "key-a"},
		{id: "auth-8789-route-b", key: "key-b"},
	} {
		if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
			ID:       spec.id,
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"api_key":    spec.key,
				"websockets": "true",
			},
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(spec.id, "codex", []*registry.ModelInfo{{ID: routedModel}})
		authID := spec.id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	base.SetModelRouterHost(&issue8789StaticModelRouter{
		targetProvider: "codex",
		targetModel:    routedModel,
	})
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

	var sessionID string
	select {
	case sessionID = <-subscribedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream disconnect subscription")
	}

	// Client sends virtual model "auto" which routes to routedModel on codex.
	req := `{"type":"response.create","model":"auto","input":[{"type":"message","id":"msg-1","role":"user","content":"hello routed"}]}`
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
		t.Fatalf("write request: %v", errWrite)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, createdFrame, errCreated := conn.ReadMessage()
	if errCreated != nil {
		t.Fatalf("response.created read error: %v", errCreated)
	}
	if got := ojson.GetBytesNoCopy(createdFrame, "type").String(); got != "response.created" {
		t.Fatalf("first frame = %q, want response.created", got)
	}

	// Trigger disconnectCh directly while stream stays open so disconnectCh owns closure.
	exec.TriggerDisconnect(sessionID, issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8663OverloadBody,
	})

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, errFrame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected overload JSON error frame, got %v", errRead)
	}
	if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusBadGateway {
		t.Fatalf("errFrame status = %d, want 502; frame=%s", got, errFrame)
	}
	if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("errFrame error.code = %q, want server_is_overloaded; frame=%s", got, errFrame)
	}
	if got := extractRetryAfterHeader(errFrame); got != "" {
		t.Fatalf("disconnectCh leaked single-credential Retry-After=%q for routed model with healthy sibling; frame=%s", got, errFrame)
	}
	if got := strings.TrimSpace(ojson.GetBytesNoCopy(errFrame, "headers.retry-after-ms").String()); got != "" {
		t.Fatalf("disconnectCh leaked retry-after-ms=%q for routed model with healthy sibling; frame=%s", got, errFrame)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013), got extra=%s err=%v", extra, errClose)
	}
}

type issue8789RewriteUAInterceptorHost struct {
	handlers.PluginInterceptorHost
	userAgent string
}

func (*issue8789RewriteUAInterceptorHost) HasRequestInterceptors() bool { return true }
func (*issue8789RewriteUAInterceptorHost) HasStreamInterceptors() bool  { return false }

func (h *issue8789RewriteUAInterceptorHost) InterceptRequestBeforeAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	headers := req.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("User-Agent", h.userAgent)
	return pluginapi.RequestInterceptResponse{Headers: headers}
}

func (*issue8789RewriteUAInterceptorHost) InterceptRequestAfterAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}

func TestResponsesWebsocketDisconnectUsesPostBeforeAuthInterceptorHeadersForPoolEligibility(t *testing.T) {
	gin.SetMode(gin.TestMode)

	subscribedCh := make(chan string, 1)
	createdSent := make(chan struct{})
	streamHold := make(chan struct{})
	defer close(streamHold)

	exec := &issue8789DisconnectFirstExecutor{
		websocketUpstreamDisconnectExecutor: websocketUpstreamDisconnectExecutor{
			provider:   "codex",
			subscribed: subscribedCh,
		},
		createdSent: createdSent,
		streamHold:  streamHold,
	}

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 2,
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
	manager.RegisterExecutor(exec)

	modelName := "codex-issue8789-intercepted-ua-eligibility"
	// auth-a serves the request; auth-b is a SIWC credential whose nested SIWC
	// token is valid (healthy for non-Codex User-Agent) while its outer token is
	// expired (ineligible/blocked once InterceptRequestBeforeAuth rewrites
	// User-Agent to a Codex CLI identifier).
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "auth-8789-ua-a",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":    "key-a",
			"websockets": "true",
		},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "auth-8789-ua-b",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
		Metadata: map[string]any{
			"use_siwc":     true,
			"access_token": "expired-outer-token",
			"expired":      time.Now().Add(-1 * time.Hour).Format(time.RFC3339),
			"siwc": map[string]any{
				"access_token": "valid-siwc-token",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			},
		},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	for _, authID := range []string{"auth-8789-ua-a", "auth-8789-ua-b"} {
		id := authID
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: modelName}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	base.SetPluginHost(&issue8789RewriteUAInterceptorHost{userAgent: "codex_cli_rs/0.100.0"})
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

	dialHeaders := http.Header{}
	dialHeaders.Set("User-Agent", "custom-client/1.0")
	conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, dialHeaders)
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

	var sessionID string
	select {
	case sessionID = <-subscribedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream disconnect subscription")
	}

	req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"hello intercepted ua"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
		t.Fatalf("write request: %v", errWrite)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, createdFrame, errCreated := conn.ReadMessage()
	if errCreated != nil {
		t.Fatalf("response.created read error: %v", errCreated)
	}
	if got := ojson.GetBytesNoCopy(createdFrame, "type").String(); got != "response.created" {
		t.Fatalf("first frame = %q, want response.created", got)
	}

	exec.TriggerDisconnect(sessionID, issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8663OverloadBody,
	})

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, errFrame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected overload JSON error frame, got %v", errRead)
	}
	if got := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); got != http.StatusBadGateway {
		t.Fatalf("errFrame status = %d, want 502; frame=%s", got, errFrame)
	}
	// Because the pre-auth interceptor rewrote User-Agent to codex_cli_rs/0.100.0,
	// auth-8789-ua-b's expired outer token makes it ineligible. Disconnect handling
	// must therefore preserve Retry-After instead of suppressing it as if auth-b
	// were healthy.
	retryAfterStr := extractRetryAfterHeader(errFrame)
	retryAfterSec, errConv := strconv.Atoi(retryAfterStr)
	if errConv != nil || retryAfterSec < 340 || retryAfterSec > 347 {
		t.Fatalf("errFrame Retry-After = %q, want preserved ~347s because intercepted User-Agent makes SIWC sibling ineligible; frame=%s", retryAfterStr, errFrame)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, extra, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseTryAgainLater {
		t.Fatalf("expected CloseTryAgainLater (1013), got extra=%s err=%v", extra, errClose)
	}
}

const issue8837NestedOverloadBody = `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","param":null,"code":"server_is_overloaded","headers":{"retry-after":"344","retry-after-ms":"344000"}},"sequence_number":3}`

type issue8837SafeHeaderStatusError struct {
	status      int
	msg         string
	safeHeaders http.Header
}

func (e issue8837SafeHeaderStatusError) Error() string {
	return e.msg
}

func (e issue8837SafeHeaderStatusError) StatusCode() int {
	return e.status
}

func (e issue8837SafeHeaderStatusError) SafeResponseHeaders() http.Header {
	return e.safeHeaders.Clone()
}

func TestBuildResponsesWebsocketErrorPayloadDropsNestedRetryAfterWhenSiblingReady(t *testing.T) {
	const modelName = "codex-issue8837-sibling-ready"
	ctx := context.Background()

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(&config.Config{}))
	for _, id := range []string{"auth-8837-a", "auth-8837-b"} {
		if _, errRegister := manager.Register(ctx, &coreauth.Auth{
			ID:       id,
			Provider: "codex",
			Status:   coreauth.StatusActive,
		}); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", id, errRegister)
		}
		authID := id
		registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelName}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}

	upstreamErr := issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8837NestedOverloadBody,
	}
	annotated := manager.AnnotateMidStreamOverloadRetryAfter(ctx, []string{"codex"}, modelName, coreexecutor.Options{}, "auth-8837-a", upstreamErr)
	if !coreauth.HasTrustedRetryDeadline(annotated) {
		t.Fatalf("expected HasTrustedRetryDeadline(annotated) = true when sibling credential is ready; got %T", annotated)
	}

	payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
		StatusCode: http.StatusBadGateway,
		Error:      annotated,
	})
	if errBuild != nil {
		t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
	}

	if got := extractRetryAfterHeader(payload); got != "" {
		t.Fatalf("top-level Retry-After = %q, want empty; payload=%s", got, payload)
	}
	if ojson.GetBytesNoCopy(payload, "headers").Exists() {
		t.Fatalf("top-level headers should be omitted when sibling is ready; payload=%s", payload)
	}
	if ojson.GetBytesNoCopy(payload, "error.headers").Exists() {
		t.Fatalf("nested error.headers leaked stale retry-after when sibling is ready; payload=%s", payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("error.code = %q, want server_is_overloaded; payload=%s", got, payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "error.type").String(); got != "service_unavailable_error" {
		t.Fatalf("error.type = %q, want service_unavailable_error; payload=%s", got, payload)
	}
}

func TestBuildResponsesWebsocketErrorPayloadReplacesNestedRetryAfterWhenAllCooling(t *testing.T) {
	const modelName = "codex-issue8837-all-cooling"
	ctx := context.Background()

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(&config.Config{}))
	for _, id := range []string{"auth-8837-cool-a", "auth-8837-cool-b"} {
		if _, errRegister := manager.Register(ctx, &coreauth.Auth{
			ID:       id,
			Provider: "codex",
			Status:   coreauth.StatusActive,
		}); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", id, errRegister)
		}
		authID := id
		registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelName}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}

	siblingCooldown := 15 * time.Second
	manager.MarkResult(ctx, coreauth.Result{
		AuthID:     "auth-8837-cool-b",
		Provider:   "codex",
		Model:      modelName,
		Success:    false,
		RetryAfter: &siblingCooldown,
		Error: &coreauth.Error{
			HTTPStatus: http.StatusBadGateway,
			Message:    issue8837NestedOverloadBody,
		},
	})

	upstreamErr := issue8663StatusError{
		status: http.StatusBadGateway,
		msg:    issue8837NestedOverloadBody,
	}
	annotated := manager.AnnotateMidStreamOverloadRetryAfter(ctx, []string{"codex"}, modelName, coreexecutor.Options{}, "auth-8837-cool-a", upstreamErr)
	if !coreauth.HasTrustedRetryDeadline(annotated) {
		t.Fatalf("expected HasTrustedRetryDeadline(annotated) = true when all credentials are cooling; got %T", annotated)
	}

	payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
		StatusCode: http.StatusBadGateway,
		Error:      annotated,
	})
	if errBuild != nil {
		t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
	}

	topRetry := extractRetryAfterHeader(payload)
	topSec, errConv := strconv.Atoi(topRetry)
	if errConv != nil || topSec < 1 || topSec > 20 {
		t.Fatalf("top-level Retry-After = %q, want pool earliest recovery (1..20s); payload=%s", topRetry, payload)
	}
	nestedRetry := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "error.headers.retry-after").String())
	if nestedRetry != topRetry {
		t.Fatalf("nested error.headers.retry-after = %q, want match top-level %q; payload=%s", nestedRetry, topRetry, payload)
	}
	if ojson.GetBytesNoCopy(payload, "error.headers.retry-after-ms").Exists() {
		t.Fatalf("stale nested error.headers.retry-after-ms should be removed when trusted headers only supply Retry-After; payload=%s", payload)
	}
}

func TestBuildResponsesWebsocketErrorPayloadNestedRetryAfterEdgeCases(t *testing.T) {
	t.Run("preserves sibling non-retry headers and clears mixed-case retry headers when suppressed", func(t *testing.T) {
		const modelName = "codex-issue8837-preserve-other-headers"
		ctx := context.Background()

		manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
		manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(&config.Config{}))
		for _, id := range []string{"auth-8837-edge-a", "auth-8837-edge-b"} {
			if _, errRegister := manager.Register(ctx, &coreauth.Auth{
				ID:       id,
				Provider: "codex",
				Status:   coreauth.StatusActive,
			}); errRegister != nil {
				t.Fatalf("Register(%s) error = %v", id, errRegister)
			}
			authID := id
			registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelName}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		}

		body := `{"error":{"message":"Overloaded","type":"service_unavailable_error","code":"server_is_overloaded","headers":{"Retry-After":"344","RETRY-AFTER-MS":"344000","x-request-id":"req-8837"}}}`
		annotated := manager.AnnotateMidStreamOverloadRetryAfter(ctx, []string{"codex"}, modelName, coreexecutor.Options{}, "auth-8837-edge-a", issue8663StatusError{
			status: http.StatusBadGateway,
			msg:    body,
		})
		payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
			StatusCode: http.StatusBadGateway,
			Error:      annotated,
		})
		if errBuild != nil {
			t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
		}
		for _, path := range []string{"error.headers.Retry-After", "error.headers.retry-after", "error.headers.RETRY-AFTER-MS", "error.headers.retry-after-ms"} {
			if ojson.GetBytesNoCopy(payload, path).Exists() {
				t.Fatalf("%s should be removed; payload=%s", path, payload)
			}
		}
		if got := ojson.GetBytesNoCopy(payload, "error.headers.x-request-id").String(); got != "req-8837" {
			t.Fatalf("error.headers.x-request-id = %q, want req-8837; payload=%s", got, payload)
		}
	})

	t.Run("replaces mixed-case nested retry headers with trusted Retry-After and drops stale ms hint", func(t *testing.T) {
		body := `{"error":{"message":"Overloaded","type":"service_unavailable_error","code":"server_is_overloaded","headers":{"Retry-After":"344","RETRY-AFTER-MS":"344000","x-request-id":"req-8837"}}}`
		payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
			StatusCode: http.StatusBadGateway,
			Error: issue8837SafeHeaderStatusError{
				status:      http.StatusBadGateway,
				msg:         body,
				safeHeaders: http.Header{"Retry-After": {"12"}},
			},
		})
		if errBuild != nil {
			t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.headers.retry-after").String(); got != "12" {
			t.Fatalf("error.headers.retry-after = %q, want 12; payload=%s", got, payload)
		}
		for _, path := range []string{"error.headers.Retry-After", "error.headers.RETRY-AFTER-MS", "error.headers.retry-after-ms"} {
			if ojson.GetBytesNoCopy(payload, path).Exists() {
				t.Fatalf("stale nested header %s should not survive; payload=%s", path, payload)
			}
		}
		if got := ojson.GetBytesNoCopy(payload, "error.headers.x-request-id").String(); got != "req-8837" {
			t.Fatalf("error.headers.x-request-id = %q, want req-8837; payload=%s", got, payload)
		}
	})

	t.Run("reconciles promoted response.error.headers when sibling is ready", func(t *testing.T) {
		const modelName = "codex-issue8837-response-error-headers"
		ctx := context.Background()

		manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
		manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(&config.Config{}))
		for _, id := range []string{"auth-8837-resp-a", "auth-8837-resp-b"} {
			if _, errRegister := manager.Register(ctx, &coreauth.Auth{
				ID:       id,
				Provider: "codex",
				Status:   coreauth.StatusActive,
			}); errRegister != nil {
				t.Fatalf("Register(%s) error = %v", id, errRegister)
			}
			authID := id
			registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: modelName}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		}

		body := `{"type":"response.failed","response":{"error":{"message":"Overloaded","type":"service_unavailable_error","code":"server_is_overloaded","headers":{"retry-after":"344","retry-after-ms":"344000"}}}}`
		annotated := manager.AnnotateMidStreamOverloadRetryAfter(ctx, []string{"codex"}, modelName, coreexecutor.Options{}, "auth-8837-resp-a", issue8663StatusError{
			status: http.StatusBadGateway,
			msg:    body,
		})
		payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
			StatusCode: http.StatusBadGateway,
			Error:      annotated,
		})
		if errBuild != nil {
			t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
		}
		if ojson.GetBytesNoCopy(payload, "error.headers").Exists() {
			t.Fatalf("promoted response.error.headers should be removed when sibling is ready; payload=%s", payload)
		}
	})

	t.Run("does not fabricate error.headers when upstream error object has no headers", func(t *testing.T) {
		payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
			StatusCode: http.StatusServiceUnavailable,
			Error: issue8837SafeHeaderStatusError{
				status:      http.StatusServiceUnavailable,
				msg:         issue8663OverloadBodyWithoutHeaders,
				safeHeaders: http.Header{"Retry-After": {"18"}},
			},
		})
		if errBuild != nil {
			t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
		}
		if got := extractRetryAfterHeader(payload); got != "18" {
			t.Fatalf("top-level Retry-After = %q, want 18; payload=%s", got, payload)
		}
		if ojson.GetBytesNoCopy(payload, "error.headers").Exists() {
			t.Fatalf("error.headers should not be created when absent from upstream error object; payload=%s", payload)
		}
	})

	t.Run("leaves untrusted nested error.headers intact", func(t *testing.T) {
		payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
			StatusCode: http.StatusBadGateway,
			Error: issue8663StatusError{
				status: http.StatusBadGateway,
				msg:    issue8837NestedOverloadBody,
			},
		})
		if errBuild != nil {
			t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.headers.retry-after").String(); got != "344" {
			t.Fatalf("untrusted error.headers.retry-after = %q, want 344; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.headers.retry-after-ms").String(); got != "344000" {
			t.Fatalf("untrusted error.headers.retry-after-ms = %q, want 344000; payload=%s", got, payload)
		}
	})
}

package live

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type captureLiveScheduler struct {
	mu       sync.Mutex
	requests []pluginapi.SchedulerPickRequest
}

func (s *captureLiveScheduler) PickAuth(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if len(req.Candidates) == 0 {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return pluginapi.SchedulerPickResponse{
		Handled: true,
		AuthID:  req.Candidates[0].ID,
	}, true, nil
}

func (s *captureLiveScheduler) lastRequest() (pluginapi.SchedulerPickRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		return pluginapi.SchedulerPickRequest{}, false
	}
	return s.requests[len(s.requests)-1], true
}

func newLiveCallerScopeTestSetup(t *testing.T) (*Handler, *captureLiveScheduler) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := auth.NewManager(nil, nil, nil)
	scheduler := &captureLiveScheduler{}
	manager.SetPluginScheduler(scheduler)
	executor := &captureExecutor{
		statusCode:   http.StatusOK,
		responseBody: io.NopCloser(strings.NewReader("v=0\r\n")),
	}
	manager.RegisterExecutor(executor)
	registerCredential(t, manager, &auth.Auth{
		ID:       "codex-oauth-live",
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{"access_token": "oauth-token", "account_id": "acct-live"},
	})
	handler := NewHandler(manager, nil)
	t.Cleanup(handler.Close)
	return handler, scheduler
}

func TestCodexLiveHandleForwardsCallerScope(t *testing.T) {
	wantScope := coresession.CallerScope("live-caller-principal")

	t.Run("authenticated", func(t *testing.T) {
		handler, scheduler := newLiveCallerScopeTestSetup(t)
		router := gin.New()
		router.POST("/v1/live", func(c *gin.Context) {
			c.Set("userApiKey", "live-caller-principal")
			handler.Handle(c)
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/live", strings.NewReader("v=0\r\n"))
		req.Header.Set("Content-Type", "application/sdp")
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		pickReq, ok := scheduler.lastRequest()
		if !ok {
			t.Fatal("scheduler PickAuth was not called")
		}
		if got, _ := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey].(string); got != wantScope {
			t.Fatalf("Options.Metadata[%q] = %q, want %q", coreexecutor.CallerScopeMetadataKey, got, wantScope)
		}
	})

	t.Run("ephemeral client secret preserves caller_scope when authorization stripped", func(t *testing.T) {
		handler, scheduler := newLiveCallerScopeTestSetup(t)
		router := gin.New()
		router.POST("/v1/realtime/calls", func(c *gin.Context) {
			c.Set("userApiKey", "live-caller-principal")
			c.Set(ClientSecretPrincipalContextKey, "sess_ephemeral_1")
			handler.Handle(c)
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/realtime/calls", strings.NewReader("v=0\r\n"))
		req.Header.Set("Authorization", "Bearer ek_ephemeral_token")
		req.Header.Set("Content-Type", "application/sdp")
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		pickReq, ok := scheduler.lastRequest()
		if !ok {
			t.Fatal("scheduler PickAuth was not called")
		}
		if got, _ := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey].(string); got != wantScope {
			t.Fatalf("Options.Metadata[%q] = %q, want %q", coreexecutor.CallerScopeMetadataKey, got, wantScope)
		}
		if authHdr := pickReq.Options.Headers["Authorization"]; len(authHdr) != 0 {
			t.Fatalf("expected Authorization header stripped for client secret, got %v", authHdr)
		}
	})

	t.Run("unauthenticated omits caller_scope", func(t *testing.T) {
		handler, scheduler := newLiveCallerScopeTestSetup(t)
		router := gin.New()
		router.POST("/v1/live", handler.Handle)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/live", strings.NewReader("v=0\r\n"))
		req.Header.Set("Content-Type", "application/sdp")
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		pickReq, ok := scheduler.lastRequest()
		if !ok {
			t.Fatal("scheduler PickAuth was not called")
		}
		if _, exists := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey]; exists {
			t.Fatalf("unauthenticated request unexpectedly included %q: %#v", coreexecutor.CallerScopeMetadataKey, pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey])
		}
	})
}

func TestCodexLiveDirectWebsocketForwardsCallerScope(t *testing.T) {
	wantScope := coresession.CallerScope("ws-caller-principal")

	for _, tc := range []struct {
		name      string
		apiKey    string
		wantScope string
		wantExist bool
	}{
		{name: "authenticated", apiKey: "ws-caller-principal", wantScope: wantScope, wantExist: true},
		{name: "unauthenticated", apiKey: "", wantExist: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"stop"}`)
			}))
			defer upstream.Close()

			handler, scheduler := newLiveCallerScopeTestSetup(t)
			handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http") + "/v1"

			router := gin.New()
			router.GET("/v1/realtime", func(c *gin.Context) {
				if tc.apiKey != "" {
					c.Set("userApiKey", tc.apiKey)
				}
				handler.HandleRealtimeWebsocket(c)
			})
			downstream := httptest.NewServer(router)
			defer downstream.Close()

			wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/realtime?model=gpt-realtime"
			conn, resp, _ := websocket.DefaultDialer.Dial(wsURL, nil)
			if conn != nil {
				_ = conn.Close()
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}

			pickReq, ok := scheduler.lastRequest()
			if !ok {
				t.Fatal("scheduler PickAuth was not called")
			}
			got, exists := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey]
			if exists != tc.wantExist {
				t.Fatalf("caller_scope exists = %v (val=%#v), want %v", exists, got, tc.wantExist)
			}
			if tc.wantExist && got != tc.wantScope {
				t.Fatalf("Options.Metadata[%q] = %q, want %q", coreexecutor.CallerScopeMetadataKey, got, tc.wantScope)
			}
		})
	}
}

func TestCodexLiveHangupForwardsCallerScope(t *testing.T) {
	wantScope := coresession.CallerScope("owner-key")

	for _, tc := range []struct {
		name      string
		apiKey    string
		wantScope string
		wantExist bool
	}{
		{name: "authenticated", apiKey: "owner-key", wantScope: wantScope, wantExist: true},
		{name: "unauthenticated", apiKey: "", wantExist: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, scheduler := newLiveCallerScopeTestSetup(t)
			sess := liveSession{
				authID: "codex-oauth-live",
				model:  defaultLiveModel,
			}
			if tc.apiKey != "" {
				sess.ownerPrincipal = tc.apiKey
				sess.ownerProvider = "static"
			}
			handler.sessions.put("call-123", sess)

			router := gin.New()
			router.POST("/v1/realtime/calls/:call_id/hangup", func(c *gin.Context) {
				if tc.apiKey != "" {
					c.Set("userApiKey", tc.apiKey)
					c.Set("accessProvider", "static")
				}
				handler.HandleHangup(c)
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/realtime/calls/call-123/hangup", nil)
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			pickReq, ok := scheduler.lastRequest()
			if !ok {
				t.Fatal("scheduler PickAuth was not called")
			}
			got, exists := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey]
			if exists != tc.wantExist {
				t.Fatalf("caller_scope exists = %v (val=%#v), want %v", exists, got, tc.wantExist)
			}
			if tc.wantExist && got != tc.wantScope {
				t.Fatalf("Options.Metadata[%q] = %q, want %q", coreexecutor.CallerScopeMetadataKey, got, tc.wantScope)
			}
			if gotPinned, _ := pickReq.Options.Metadata[coreexecutor.PinnedAuthMetadataKey].(string); gotPinned != "codex-oauth-live" {
				t.Fatalf("PinnedAuthMetadataKey = %q, want codex-oauth-live", gotPinned)
			}
			if gotExec, _ := pickReq.Options.Metadata[coreexecutor.ExecutionSessionMetadataKey].(string); gotExec != "call-123" {
				t.Fatalf("ExecutionSessionMetadataKey = %q, want call-123", gotExec)
			}
		})
	}
}

func TestCodexLiveSidebandForwardsCallerScope(t *testing.T) {
	wantScope := coresession.CallerScope("sideband-owner-key")

	for _, tc := range []struct {
		name      string
		apiKey    string
		wantScope string
		wantExist bool
	}{
		{name: "authenticated", apiKey: "sideband-owner-key", wantScope: wantScope, wantExist: true},
		{name: "unauthenticated", apiKey: "", wantExist: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"stop"}`)
			}))
			defer upstream.Close()

			handler, scheduler := newLiveCallerScopeTestSetup(t)
			handler.sidebandAPIBaseURL = "ws" + strings.TrimPrefix(upstream.URL, "http") + "/v1"
			sess := liveSession{
				authID: "codex-oauth-live",
				model:  defaultLiveModel,
			}
			if tc.apiKey != "" {
				sess.ownerPrincipal = tc.apiKey
				sess.ownerProvider = "static"
			}
			handler.sessions.put("call-sideband-1", sess)

			router := gin.New()
			router.GET("/v1/live/:call_id", func(c *gin.Context) {
				if tc.apiKey != "" {
					c.Set("userApiKey", tc.apiKey)
					c.Set("accessProvider", "static")
				}
				handler.HandleSideband(c)
			})
			downstream := httptest.NewServer(router)
			defer downstream.Close()

			wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/live/call-sideband-1"
			conn, resp, _ := websocket.DefaultDialer.Dial(wsURL, nil)
			if conn != nil {
				_ = conn.Close()
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}

			pickReq, ok := scheduler.lastRequest()
			if !ok {
				t.Fatal("scheduler PickAuth was not called")
			}
			got, exists := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey]
			if exists != tc.wantExist {
				t.Fatalf("caller_scope exists = %v (val=%#v), want %v", exists, got, tc.wantExist)
			}
			if tc.wantExist && got != tc.wantScope {
				t.Fatalf("Options.Metadata[%q] = %q, want %q", coreexecutor.CallerScopeMetadataKey, got, tc.wantScope)
			}
			if gotPinned, _ := pickReq.Options.Metadata[coreexecutor.PinnedAuthMetadataKey].(string); gotPinned != "codex-oauth-live" {
				t.Fatalf("PinnedAuthMetadataKey = %q, want codex-oauth-live", gotPinned)
			}
			if gotExec, _ := pickReq.Options.Metadata[coreexecutor.ExecutionSessionMetadataKey].(string); gotExec != "call-sideband-1" {
				t.Fatalf("ExecutionSessionMetadataKey = %q, want call-sideband-1", gotExec)
			}
		})
	}
}

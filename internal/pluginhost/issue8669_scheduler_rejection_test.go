package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSchedulerSyntheticQuotaRejection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, streaming := range []bool{false, true} {
		name := "decodes snake_case"
		result := json.RawMessage(`{
			"handled":true,"reject":true,"reject_code":"usage_limit_reached",
			"reject_http_status":429,"reject_retry_after_seconds":3600,
			"reject_reason":"Plan quota exhausted",
			"reject_body":{"error":{"code":"usage_limit_reached","type":"usage_limit_reached","message":"Plan quota exhausted","resets_at":1893456000,"resets_in_seconds":3600}}
		}`)
		if streaming {
			name = "decodes Go field names"
			result = json.RawMessage(`{
				"Handled":true,"Reject":true,"RejectCode":"usage_limit_reached",
				"RejectHTTPStatus":429,"RejectRetryAfterSeconds":3600,
				"RejectReason":"Plan quota exhausted",
				"RejectBody":{"error":{"code":"usage_limit_reached","type":"usage_limit_reached","message":"Plan quota exhausted","resets_at":1893456000,"resets_in_seconds":3600}}
			}`)
		}
		t.Run(name, func(t *testing.T) {
			const authID, provider, model = "synthetic-quota-auth", "codex", "synthetic-quota-model"
			var picks, sent atomic.Int32
			raw, errMarshal := json.Marshal(pluginabi.Envelope{OK: true, Result: result})
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			client := staticEnvelopePluginClient{raw: raw}
			host := newHostWithRecords(capabilityRecord{
				id: "synthetic-quota-plugin",
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					Scheduler: schedulerFunc(func(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						picks.Add(1)
						return callPlugin[pluginapi.SchedulerPickResponse](ctx, client, pluginabi.MethodSchedulerPick, req)
					}),
				}},
			})
			cfg := &config.Config{}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(1, 0, 0)
			manager.SetPluginScheduler(host)
			if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
				ID: authID, Provider: provider, Status: coreauth.StatusActive,
			}); errReg != nil {
				t.Fatal(errReg)
			}
			registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
			manager.RegisterExecutor(&endToEndSelectionTestExecutor{
				provider: provider,
				execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
					sent.Add(1)
					return coreexecutor.Response{Payload: []byte("{}")}, nil
				},
				executeStream: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					sent.Add(1)
					return nil, nil
				},
			})
			handler := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
			router := gin.New()
			router.POST("/v1/responses", handler.Responses)
			payload := `{"model":"synthetic-quota-model","input":"test"}`
			if streaming {
				payload = `{"model":"synthetic-quota-model","input":"test","stream":true}`
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			checkSchedulerQuotaResponse(t, w.Code, w.Header().Get("Retry-After"), w.Body.String())
			if picks.Load() != 1 || sent.Load() != 0 {
				t.Fatalf("HTTP: picks=%d upstream calls=%d, want 1 and 0", picks.Load(), sent.Load())
			}
			if !streaming {
				return
			}
			router.GET("/v1/responses", handler.ResponsesWebsocket)
			server := httptest.NewServer(router)
			defer server.Close()
			conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
			if errDial != nil {
				t.Fatal(errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Error(errClose)
				}
			}()
			if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
				t.Fatal(errDeadline)
			}
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"synthetic-quota-model","input":[{"role":"user","content":"test"}]}`)); errWrite != nil {
				t.Fatal(errWrite)
			}
			_, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatal(errRead)
			}
			msg := string(frame)
			checkSchedulerQuotaResponse(t, int(ojson.Get(msg, "status").Int()), ojson.Get(msg, "headers.Retry-After").String(), msg)
			if picks.Load() != 2 || sent.Load() != 0 {
				t.Fatalf("HTTP then WebSocket: picks=%d upstream calls=%d, want 2 and 0", picks.Load(), sent.Load())
			}
		})
	}
}

func checkSchedulerQuotaResponse(t *testing.T, status int, retryAfter, body string) {
	t.Helper()
	if status != http.StatusTooManyRequests || retryAfter != "3600" ||
		ojson.Get(body, "error.code").String() != "usage_limit_reached" ||
		ojson.Get(body, "error.type").String() != "usage_limit_reached" ||
		ojson.Get(body, "error.resets_at").Int() != 1893456000 ||
		ojson.Get(body, "error.resets_in_seconds").Int() != 3600 {
		t.Errorf("status=%d retry-after=%q body=%s", status, retryAfter, body)
	}
}

func TestSchedulerExplicitRejectionDefaultCodeAndCustomStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const authID, provider, model = "synthetic-custom-auth", "codex", "synthetic-custom-model"
	var picks, sent atomic.Int32
	// Omit reject_code so it defaults to "auth_unavailable" while supplying HTTP 503, Retry-After, and JSON body.
	result := json.RawMessage(`{
		"handled":true,"reject":true,
		"reject_http_status":503,"reject_retry_after_seconds":120,
		"reject_body":{"error":{"code":"quota_maintenance","type":"service_unavailable","message":"Scheduled maintenance"}}
	}`)
	raw, errMarshal := json.Marshal(pluginabi.Envelope{OK: true, Result: result})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	client := staticEnvelopePluginClient{raw: raw}
	host := newHostWithRecords(capabilityRecord{
		id: "synthetic-custom-plugin",
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			Scheduler: schedulerFunc(func(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
				picks.Add(1)
				return callPlugin[pluginapi.SchedulerPickResponse](ctx, client, pluginabi.MethodSchedulerPick, req)
			}),
		}},
	})
	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(2, 0, 0)
	manager.SetPluginScheduler(host)
	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID: authID, Provider: provider, Status: coreauth.StatusActive,
	}); errReg != nil {
		t.Fatal(errReg)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	manager.RegisterExecutor(&endToEndSelectionTestExecutor{
		provider: provider,
		execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
			sent.Add(1)
			return coreexecutor.Response{Payload: []byte("{}")}, nil
		},
		executeStream: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			sent.Add(1)
			return nil, nil
		},
	})
	handler := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.POST("/v1/responses", handler.Responses)
	router.GET("/v1/responses", handler.ResponsesWebsocket)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"synthetic-custom-model","input":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "120" ||
		ojson.Get(w.Body.String(), "error.code").String() != "quota_maintenance" ||
		ojson.Get(w.Body.String(), "error.type").String() != "service_unavailable" {
		t.Fatalf("HTTP: status=%d retry-after=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if picks.Load() != 1 || sent.Load() != 0 {
		t.Fatalf("HTTP: picks=%d upstream calls=%d, want 1 and 0", picks.Load(), sent.Load())
	}

	server := httptest.NewServer(router)
	defer server.Close()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"synthetic-custom-model","input":[{"role":"user","content":"test"}]}`)); errWrite != nil {
		t.Fatal(errWrite)
	}
	_, frame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatal(errRead)
	}
	msg := string(frame)
	if int(ojson.Get(msg, "status").Int()) != http.StatusServiceUnavailable ||
		ojson.Get(msg, "headers.Retry-After").String() != "120" ||
		ojson.Get(msg, "error.code").String() != "quota_maintenance" ||
		ojson.Get(msg, "error.type").String() != "service_unavailable" {
		t.Fatalf("WS: msg=%s", msg)
	}
	if picks.Load() != 2 || sent.Load() != 0 {
		t.Fatalf("HTTP then WebSocket: picks=%d upstream calls=%d, want 2 and 0", picks.Load(), sent.Load())
	}
}

func TestSchedulerExplicitRejectionPreservesExplicit503WithUsageLimitBodyOnHTTPAndWS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const authID, provider, model = "synthetic-503-quota-auth", "codex", "synthetic-503-quota-model"
	var picks, sent atomic.Int32
	result := json.RawMessage(`{
		"handled":true,"reject":true,"reject_code":"usage_limit_reached",
		"reject_http_status":503,"reject_retry_after_seconds":90,
		"reject_body":{"error":{"code":"usage_limit_reached","type":"usage_limit_reached","message":"Quota service overloaded"}}
	}`)
	raw, errMarshal := json.Marshal(pluginabi.Envelope{OK: true, Result: result})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	client := staticEnvelopePluginClient{raw: raw}
	host := newHostWithRecords(capabilityRecord{
		id: "synthetic-503-quota-plugin",
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			Scheduler: schedulerFunc(func(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
				picks.Add(1)
				return callPlugin[pluginapi.SchedulerPickResponse](ctx, client, pluginabi.MethodSchedulerPick, req)
			}),
		}},
	})
	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(1, 0, 0)
	manager.SetPluginScheduler(host)
	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID: authID, Provider: provider, Status: coreauth.StatusActive,
	}); errReg != nil {
		t.Fatal(errReg)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	manager.RegisterExecutor(&endToEndSelectionTestExecutor{
		provider: provider,
		execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
			sent.Add(1)
			return coreexecutor.Response{Payload: []byte("{}")}, nil
		},
		executeStream: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
			sent.Add(1)
			return nil, nil
		},
	})
	handler := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.POST("/v1/responses", handler.Responses)
	router.GET("/v1/responses", handler.ResponsesWebsocket)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"synthetic-503-quota-model","input":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "90" ||
		ojson.Get(w.Body.String(), "error.type").String() != "usage_limit_reached" {
		t.Fatalf("HTTP: status=%d retry-after=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}

	server := httptest.NewServer(router)
	defer server.Close()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"synthetic-503-quota-model","input":[{"role":"user","content":"test"}]}`)); errWrite != nil {
		t.Fatal(errWrite)
	}
	_, frame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatal(errRead)
	}
	msg := string(frame)
	if int(ojson.Get(msg, "status").Int()) != http.StatusServiceUnavailable ||
		ojson.Get(msg, "headers.Retry-After").String() != "90" ||
		ojson.Get(msg, "error.type").String() != "usage_limit_reached" {
		t.Fatalf("WS: msg=%s", msg)
	}
	if picks.Load() != 2 || sent.Load() != 0 {
		t.Fatalf("HTTP then WebSocket: picks=%d upstream calls=%d, want 2 and 0", picks.Load(), sent.Load())
	}
}

func TestSchedulerExplicitRejectionInvalidBodyAndDefaultStatusOverRPC(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name           string
		result         json.RawMessage
		wantStatus     int
		wantRetryAfter string
		wantBodySubstr string
	}{
		{
			name: "invalid non-object reject_body still preserves 429 and single pick",
			result: json.RawMessage(`{
				"handled":true,"reject":true,"reject_code":"usage_limit_reached",
				"reject_http_status":429,"reject_retry_after_seconds":3600,
				"reject_reason":"Plan quota exhausted","reject_body":[]
			}`),
			wantStatus:     http.StatusTooManyRequests,
			wantRetryAfter: "3600",
			wantBodySubstr: "Plan quota exhausted",
		},
		{
			name: "body only without status or code keeps default 503",
			result: json.RawMessage(`{
				"handled":true,"reject":true,
				"reject_body":{"error":{"code":"pool_paused","type":"service_unavailable","message":"Pool paused"}}
			}`),
			wantStatus:     http.StatusServiceUnavailable,
			wantRetryAfter: "",
			wantBodySubstr: `"code":"pool_paused"`,
		},
		{
			name: "retry-after only without status or code keeps default 503",
			result: json.RawMessage(`{
				"handled":true,"reject":true,"reject_retry_after_seconds":45
			}`),
			wantStatus:     http.StatusServiceUnavailable,
			wantRetryAfter: "45",
			wantBodySubstr: "scheduler rejected candidate selection",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authID := "synthetic-rpc-edge-" + strings.ReplaceAll(tc.name, " ", "-")
			model := "synthetic-rpc-edge-model-" + strings.ReplaceAll(tc.name, " ", "-")
			const provider = "codex"
			var picks, sent atomic.Int32
			raw, errMarshal := json.Marshal(pluginabi.Envelope{OK: true, Result: tc.result})
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			client := staticEnvelopePluginClient{raw: raw}
			host := newHostWithRecords(capabilityRecord{
				id: "synthetic-rpc-edge-plugin",
				plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
					Scheduler: schedulerFunc(func(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
						picks.Add(1)
						return callPlugin[pluginapi.SchedulerPickResponse](ctx, client, pluginabi.MethodSchedulerPick, req)
					}),
				}},
			})
			cfg := &config.Config{}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(1, 0, 0)
			manager.SetPluginScheduler(host)
			if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
				ID: authID, Provider: provider, Status: coreauth.StatusActive,
			}); errReg != nil {
				t.Fatal(errReg)
			}
			registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
			manager.RegisterExecutor(&endToEndSelectionTestExecutor{
				provider: provider,
				execute: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
					sent.Add(1)
					return coreexecutor.Response{Payload: []byte("{}")}, nil
				},
				executeStream: func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					sent.Add(1)
					return nil, nil
				},
			})
			handler := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
			router := gin.New()
			router.POST("/v1/responses", handler.Responses)

			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+model+`","input":"test"}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.wantStatus || w.Header().Get("Retry-After") != tc.wantRetryAfter || !strings.Contains(w.Body.String(), tc.wantBodySubstr) {
				t.Fatalf("status=%d retry-after=%q body=%s, want status=%d retry-after=%q substr=%q",
					w.Code, w.Header().Get("Retry-After"), w.Body.String(), tc.wantStatus, tc.wantRetryAfter, tc.wantBodySubstr)
			}
			if picks.Load() != 1 || sent.Load() != 0 {
				t.Fatalf("picks=%d upstream calls=%d, want 1 and 0", picks.Load(), sent.Load())
			}
		})
	}
}

package openai

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

type prewarmCloseTrackingExecutor struct {
	websocketProviderCaptureExecutor
	closedSessions atomic.Int32
	streamCalls    atomic.Int32
}

func (e *prewarmCloseTrackingExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.streamCalls.Add(1)
	return e.websocketProviderCaptureExecutor.ExecuteStream(ctx, auth, req, opts)
}

func (e *prewarmCloseTrackingExecutor) CloseExecutionSession(string) {
	e.closedSessions.Add(1)
}

type prewarmPluginRouteHost struct {
	streamCalls atomic.Int32
}

func (h *prewarmPluginRouteHost) HasModelRouters() bool { return true }

func (h *prewarmPluginRouteHost) RouteModel(_ context.Context, _ pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
	return pluginapi.ModelRouteResponse{
		Handled:    true,
		TargetKind: pluginapi.ModelRouteTargetExecutor,
		Target:     "http-plugin",
	}, true
}

func (h *prewarmPluginRouteHost) ExecutePluginExecutor(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (h *prewarmPluginRouteHost) ExecutePluginExecutorStream(context.Context, string, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	h.streamCalls.Add(1)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"resp_plugin","status":"completed","output":[]}}`)}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (h *prewarmPluginRouteHost) CountPluginExecutor(context.Context, string, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func TestResponsesWebsocketPrewarmClosesStaleUpstreamOnHTTPFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)

	wsModel := "prewarm-close-ws-model"
	httpModel := "prewarm-close-http-model"

	wsExec := &prewarmCloseTrackingExecutor{
		websocketProviderCaptureExecutor: websocketProviderCaptureExecutor{
			provider: "codex",
			websocketCaptureExecutor: websocketCaptureExecutor{
				responses: [][]byte{[]byte(`{"type":"response.completed","response":{"id":"resp_ws_1","status":"completed","output":[]}}`)},
			},
		},
	}
	httpExec := &prewarmCloseTrackingExecutor{
		websocketProviderCaptureExecutor: websocketProviderCaptureExecutor{
			provider: "openai-compatibility",
			websocketCaptureExecutor: websocketCaptureExecutor{
				responses: [][]byte{[]byte(`{"type":"response.completed","response":{"id":"resp_http_1","status":"completed","output":[]}}`)},
			},
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(wsExec)
	manager.RegisterExecutor(httpExec)

	wsAuth := &coreauth.Auth{
		ID:       "prewarm-close-ws-auth",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
	}
	httpAuth := &coreauth.Auth{
		ID:       "prewarm-close-http-auth",
		Provider: "openai-compatibility",
		Status:   coreauth.StatusActive,
	}
	if _, errReg := manager.Register(context.Background(), wsAuth); errReg != nil {
		t.Fatalf("register ws auth: %v", errReg)
	}
	if _, errReg := manager.Register(context.Background(), httpAuth); errReg != nil {
		t.Fatalf("register http auth: %v", errReg)
	}

	registry.GetGlobalRegistry().RegisterClient(wsAuth.ID, wsAuth.Provider, []*registry.ModelInfo{{ID: wsModel}})
	registry.GetGlobalRegistry().RegisterClient(httpAuth.ID, httpAuth.Provider, []*registry.ModelInfo{{ID: httpModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(wsAuth.ID)
		registry.GetGlobalRegistry().UnregisterClient(httpAuth.ID)
	})

	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			log.Debugf("close test websocket: %v", errClose)
		}
	}()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatalf("set read deadline: %v", errDeadline)
	}

	// First turn establishes an upstream WS session.
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+wsModel+`","input":[{"type":"message","role":"user","content":"hi"}]}`)); errWrite != nil {
		t.Fatalf("write ws turn: %v", errWrite)
	}
	_, donePayload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read ws turn response: %v", errRead)
	}
	if got := ojson.GetBytesNoCopy(donePayload, "type").String(); got != "response.completed" {
		t.Fatalf("first turn event = %q, want response.completed: %s", got, donePayload)
	}
	if wsExec.closedSessions.Load() != 0 {
		t.Fatalf("closedSessions before fallback prewarm = %d, want 0", wsExec.closedSessions.Load())
	}

	// Second turn is a generate:false prewarm routed to an HTTP-only model.
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+httpModel+`","generate":false,"input":[{"type":"message","role":"user","content":"warm"}]}`)); errWrite != nil {
		t.Fatalf("write fallback prewarm: %v", errWrite)
	}
	_, createdPayload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read prewarm created: %v", errRead)
	}
	_, completedPayload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read prewarm completed: %v", errRead)
	}

	createdID := ojson.GetBytesNoCopy(createdPayload, "response.id").String()
	completedID := ojson.GetBytesNoCopy(completedPayload, "response.id").String()
	totalTokens := ojson.GetBytesNoCopy(completedPayload, "response.usage.total_tokens").Int()
	if ojson.GetBytesNoCopy(createdPayload, "type").String() != "response.created" {
		t.Fatalf("prewarm created event = %s", createdPayload)
	}
	if ojson.GetBytesNoCopy(completedPayload, "type").String() != "response.completed" {
		t.Fatalf("prewarm completed event = %s", completedPayload)
	}
	if createdID == "" || createdID != completedID {
		t.Fatalf("prewarm response IDs mismatch: created=%q completed=%q", createdID, completedID)
	}
	if totalTokens != 0 {
		t.Fatalf("prewarm total_tokens = %d, want 0", totalTokens)
	}
	if httpExec.streamCalls.Load() != 0 {
		t.Fatalf("HTTP executor streamCalls = %d, want 0", httpExec.streamCalls.Load())
	}
	if wsExec.closedSessions.Load() != 1 {
		t.Fatalf("old WS closedSessions = %d, want 1", wsExec.closedSessions.Load())
	}
}

func TestResponsesWebsocketPrewarmPluginRouteStaysLocal(t *testing.T) {
	gin.SetMode(gin.TestMode)

	modelName := "prewarm-plugin-ws-model"
	wsExec := &prewarmCloseTrackingExecutor{
		websocketProviderCaptureExecutor: websocketProviderCaptureExecutor{
			provider: "codex",
			websocketCaptureExecutor: websocketCaptureExecutor{
				responses: [][]byte{[]byte(`{"type":"response.completed","response":{"id":"resp_ws_1","status":"completed","output":[]}}`)},
			},
		},
	}
	pluginHost := &prewarmPluginRouteHost{}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(wsExec)
	wsAuth := &coreauth.Auth{
		ID:       "prewarm-plugin-ws-auth",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
	}
	if _, errReg := manager.Register(context.Background(), wsAuth); errReg != nil {
		t.Fatalf("register ws auth: %v", errReg)
	}
	registry.GetGlobalRegistry().RegisterClient(wsAuth.ID, wsAuth.Provider, []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(wsAuth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	base.SetModelRouterHost(pluginHost)
	h := NewOpenAIResponsesAPIHandler(base)

	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			log.Debugf("close test websocket: %v", errClose)
		}
	}()
	if errDeadline := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatalf("set read deadline: %v", errDeadline)
	}

	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+modelName+`","generate":false,"input":[{"type":"message","role":"user","content":"warm"}]}`)); errWrite != nil {
		t.Fatalf("write prewarm: %v", errWrite)
	}
	_, createdPayload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read prewarm created: %v", errRead)
	}
	_, completedPayload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read prewarm completed: %v", errRead)
	}

	createdID := ojson.GetBytesNoCopy(createdPayload, "response.id").String()
	completedID := ojson.GetBytesNoCopy(completedPayload, "response.id").String()
	if createdID == "" || createdID != completedID {
		t.Fatalf("prewarm response IDs mismatch: created=%q completed=%q", createdID, completedID)
	}
	if ojson.GetBytesNoCopy(completedPayload, "response.usage.total_tokens").Int() != 0 {
		t.Fatalf("prewarm total_tokens != 0: %s", completedPayload)
	}
	if pluginHost.streamCalls.Load() != 0 || wsExec.streamCalls.Load() != 0 {
		t.Fatalf("expected local prewarm only; plugin=%d ws=%d", pluginHost.streamCalls.Load(), wsExec.streamCalls.Load())
	}
}

package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type recordingAutoWSExecutor struct {
	provider string
	mu       sync.Mutex
	models   []string
}

func (e *recordingAutoWSExecutor) Identifier() string { return e.provider }

func (e *recordingAutoWSExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *recordingAutoWSExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	e.models = append(e.models, req.Model)
	e.mu.Unlock()
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{
		Payload: []byte(`{"type":"response.completed","response":{"id":"resp-auto-ws","output":[]}}`),
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *recordingAutoWSExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *recordingAutoWSExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *recordingAutoWSExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestResponsesWebsocketExplicitOpenAICompatAutoModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const compatProvider = "openai-compatible-wsrouter"
	compatAuthID := t.Name() + "-compat"
	codexAuthID := t.Name() + "-codex"
	now := time.Now().Unix()

	cfg := &internalconfig.Config{
		OpenAICompatibility: []internalconfig.OpenAICompatibility{
			{
				Name:    "wsrouter",
				BaseURL: "https://wsrouter.example.com/v1",
				APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{
					{APIKey: "test-key"},
				},
				Models: []internalconfig.OpenAICompatibilityModel{
					{Name: "downstream-auto", Alias: "auto"},
				},
			},
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)

	compatExec := &recordingAutoWSExecutor{provider: compatProvider}
	codexExec := &recordingAutoWSExecutor{provider: "codex"}
	manager.RegisterExecutor(compatExec)
	manager.RegisterExecutor(codexExec)

	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID:       compatAuthID,
		Provider: compatProvider,
		Label:    "wsrouter",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"source":       "config:wsrouter[0]",
			"api_key":      "test-key",
			"base_url":     "https://wsrouter.example.com/v1",
			"compat_name":  "wsrouter",
			"provider_key": compatProvider,
			"config_index": "0",
		},
	}); errReg != nil {
		t.Fatalf("register compat auth: %v", errReg)
	}
	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID:       codexAuthID,
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
	}); errReg != nil {
		t.Fatalf("register codex auth: %v", errReg)
	}

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(compatAuthID, compatProvider, []*registry.ModelInfo{
		{ID: "auto", Created: now, Type: "openai-compatibility", OwnedBy: "wsrouter"},
	})
	reg.RegisterClient(codexAuthID, "codex", []*registry.ModelInfo{
		{ID: "gpt-5.4-ws-auto-test", Created: now + 60, Type: "codex", OwnedBy: "openai"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(compatAuthID)
		reg.UnregisterClient(codexAuthID)
	})

	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))

	availAuths, modelKey := h.responsesWebsocketAvailableAuthsForModel("auto")
	if modelKey != "auto" {
		t.Fatalf("responsesWebsocketAvailableAuthsForModel(auto) modelKey = %q, want %q", modelKey, "auto")
	}
	if len(availAuths) != 1 || availAuths[0].ID != compatAuthID {
		t.Fatalf("responsesWebsocketAvailableAuthsForModel(auto) auths = %v, want [%s]", availAuths, compatAuthID)
	}
	if h.responsesWebsocketUsesUpstreamWebsocketPassthrough("auto") {
		t.Fatal("responsesWebsocketUsesUpstreamWebsocketPassthrough(auto) = true, want false for openai-compatibility")
	}

	router := gin.New()
	router.GET("/v1/responses/ws", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses/ws"
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("close websocket: %v", errClose)
		}
	}()

	req := `{"type":"response.create","model":"auto","input":[]}`
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
		t.Fatalf("write websocket request: %v", errWrite)
	}
	_, payload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read websocket response: %v", errRead)
	}
	if got := ojson.GetBytesNoCopy(payload, "type").String(); got != wsEventTypeCompleted {
		t.Fatalf("response type = %q, want %q: %s", got, wsEventTypeCompleted, payload)
	}

	codexExec.mu.Lock()
	codexModels := append([]string(nil), codexExec.models...)
	codexExec.mu.Unlock()
	if len(codexModels) != 0 {
		t.Fatalf("codex executor unexpectedly received models %v", codexModels)
	}

	compatExec.mu.Lock()
	compatModels := append([]string(nil), compatExec.models...)
	compatExec.mu.Unlock()
	if len(compatModels) != 1 || compatModels[0] != "downstream-auto" {
		t.Fatalf("compat executor models = %v, want [downstream-auto]", compatModels)
	}
}

func TestResponsesWebsocketExactSuffixedAutoModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const compatProvider = "openai-compatible-wssuffixed"
	compatAuthID := t.Name() + "-compat"
	codexAuthID := t.Name() + "-codex"
	now := time.Now().Unix()

	cfg := &internalconfig.Config{
		OpenAICompatibility: []internalconfig.OpenAICompatibility{
			{
				Name:    "wssuffixed",
				BaseURL: "https://wssuffixed.example.com/v1",
				APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{
					{APIKey: "test-key"},
				},
				Models: []internalconfig.OpenAICompatibilityModel{
					{Name: "downstream-medium", Alias: "auto(medium)"},
				},
			},
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)

	compatExec := &recordingAutoWSExecutor{provider: compatProvider}
	codexExec := &recordingAutoWSExecutor{provider: "codex"}
	manager.RegisterExecutor(compatExec)
	manager.RegisterExecutor(codexExec)

	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID:       compatAuthID,
		Provider: compatProvider,
		Label:    "wssuffixed",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"source":       "config:wssuffixed[0]",
			"api_key":      "test-key",
			"base_url":     "https://wssuffixed.example.com/v1",
			"compat_name":  "wssuffixed",
			"provider_key": compatProvider,
			"config_index": "0",
		},
	}); errReg != nil {
		t.Fatalf("register compat auth: %v", errReg)
	}
	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID:       codexAuthID,
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
	}); errReg != nil {
		t.Fatalf("register codex auth: %v", errReg)
	}

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(compatAuthID, compatProvider, []*registry.ModelInfo{
		{ID: "auto(medium)", Created: now, Type: "openai-compatibility", OwnedBy: "wssuffixed"},
	})
	reg.RegisterClient(codexAuthID, "codex", []*registry.ModelInfo{
		{ID: "gpt-5.4-ws-suffixed-test", Created: now + 60, Type: "codex", OwnedBy: "openai"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(compatAuthID)
		reg.UnregisterClient(codexAuthID)
	})

	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))

	availAuths, modelKey := h.responsesWebsocketAvailableAuthsForModel("auto(medium)")
	if modelKey != "auto(medium)" {
		t.Fatalf("responsesWebsocketAvailableAuthsForModel(auto(medium)) modelKey = %q, want %q", modelKey, "auto(medium)")
	}
	if len(availAuths) != 1 || availAuths[0].ID != compatAuthID {
		t.Fatalf("responsesWebsocketAvailableAuthsForModel(auto(medium)) auths = %v, want [%s]", availAuths, compatAuthID)
	}

	router := gin.New()
	router.GET("/v1/responses/ws", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses/ws"
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("close websocket: %v", errClose)
		}
	}()

	req := `{"type":"response.create","model":"auto(medium)","input":[]}`
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(req)); errWrite != nil {
		t.Fatalf("write websocket request: %v", errWrite)
	}
	_, payload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read websocket response: %v", errRead)
	}
	if got := ojson.GetBytesNoCopy(payload, "type").String(); got != wsEventTypeCompleted {
		t.Fatalf("response type = %q, want %q: %s", got, wsEventTypeCompleted, payload)
	}

	compatExec.mu.Lock()
	compatModels := append([]string(nil), compatExec.models...)
	compatExec.mu.Unlock()
	if len(compatModels) != 1 || compatModels[0] != "downstream-medium(medium)" {
		t.Fatalf("compat executor models = %v, want [downstream-medium(medium)]", compatModels)
	}
}

type homeAutoResponsesWebsocketDispatcher struct {
	calls  atomic.Int32
	mu     sync.Mutex
	models []string
}

func (*homeAutoResponsesWebsocketDispatcher) HeartbeatOK() bool { return true }

func (d *homeAutoResponsesWebsocketDispatcher) RPopAuth(_ context.Context, model, _ string, _ http.Header, _ int) ([]byte, error) {
	d.calls.Add(1)
	d.mu.Lock()
	d.models = append(d.models, model)
	d.mu.Unlock()
	return json.Marshal(coreauth.Auth{
		ID:       "home-auto-auth",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
	})
}

func (*homeAutoResponsesWebsocketDispatcher) AbortAmbiguousDispatch() {}

func TestResponsesWebsocketHomeEnabledSkipsGlobalAutoResolution(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dispatcher := &homeAutoResponsesWebsocketDispatcher{}
	executor := &homeResponsesWebsocketExecutor{provider: "codex"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(executor)

	// Register an unrelated local model on another provider; under HomeEnabled(),
	// responses websocket resolution must NOT resolve bare "auto" to this local model.
	localClientID := t.Name() + "-local-gemini"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(localClientID, "gemini", []*registry.ModelInfo{
		{ID: "local-gemini-newer", Created: time.Now().Unix() + 60},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(localClientID)
	})

	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	if got := h.responsesWebsocketResolvedModelName("auto"); got != "auto" {
		t.Fatalf("responsesWebsocketResolvedModelName(auto) under HomeEnabled = %q, want %q", got, "auto")
	}
	if got := h.responsesWebsocketResolvedModelName("auto(high)"); got != "auto(high)" {
		t.Fatalf("responsesWebsocketResolvedModelName(auto(high)) under HomeEnabled = %q, want %q", got, "auto(high)")
	}
	router := gin.New()
	router.GET("/v1/responses/ws", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses/ws"
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("close websocket: %v", errClose)
		}
	}()

	requests := []string{
		`{"type":"response.create","model":"auto","input":[]}`,
		`{"type":"response.create","model":"auto","input":[]}`,
	}
	for index, request := range requests {
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(request)); errWrite != nil {
			t.Fatalf("write websocket request %d: %v", index+1, errWrite)
		}
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read websocket response %d: %v", index+1, errRead)
		}
		if got := ojson.GetBytesNoCopy(payload, "type").String(); got != wsEventTypeCompleted {
			t.Fatalf("response %d type = %q, want %q: %s", index+1, got, wsEventTypeCompleted, payload)
		}
	}

	dispatcher.mu.Lock()
	dispatchedModels := append([]string(nil), dispatcher.models...)
	dispatcher.mu.Unlock()
	if len(dispatchedModels) != 1 || dispatchedModels[0] != "auto" {
		t.Fatalf("Home dispatched models = %v, want [auto] (single RPOP with pinned reuse)", dispatchedModels)
	}
	if got := dispatcher.calls.Load(); got != 1 {
		t.Fatalf("Home RPOP calls = %d, want 1 after pinned auth reuse", got)
	}
	executor.mu.Lock()
	metadata := append([]map[string]any(nil), executor.metadata...)
	executor.mu.Unlock()
	if len(metadata) != 2 {
		t.Fatalf("executor calls = %d, want 2", len(metadata))
	}
	if got := metadata[1][coreexecutor.PinnedAuthMetadataKey]; got != "home-auto-auth" {
		t.Fatalf("second turn pinned auth metadata = %#v, want home-auto-auth", got)
	}
}

func TestResponsesWebsocketHomeEnabledSameNameLocalAutoKeepsPinnedAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dispatcher := &homeAutoResponsesWebsocketDispatcher{}
	executor := &homeResponsesWebsocketExecutor{provider: "codex"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(executor)
	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "home-auto-auth",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
	}); errReg != nil {
		t.Fatalf("register local same-id codex auth: %v", errReg)
	}

	// Register a local openai-compatibility provider publishing the SAME "auto" model name;
	// Home-dispatched turns for "auto" on Codex must not be vetoed by this local registration
	// even when a local AuthManager entry shares the same credential ID.
	localClientID := t.Name() + "-local-compat"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(localClientID, "openai-compatible-local", []*registry.ModelInfo{
		{ID: "auto", Created: time.Now().Unix()},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(localClientID)
	})

	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.GET("/v1/responses/ws", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses/ws"
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("close websocket: %v", errClose)
		}
	}()

	requests := []string{
		`{"type":"response.create","model":"auto","input":[{"type":"message","role":"user","content":"turn 1"}]}`,
		`{"type":"response.create","model":"auto","previous_response_id":"home-response","input":[{"type":"message","role":"user","content":"turn 2"}]}`,
	}
	for index, request := range requests {
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(request)); errWrite != nil {
			t.Fatalf("write websocket request %d: %v", index+1, errWrite)
		}
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read websocket response %d: %v", index+1, errRead)
		}
		if got := ojson.GetBytesNoCopy(payload, "type").String(); got != wsEventTypeCompleted {
			t.Fatalf("response %d type = %q, want %q: %s", index+1, got, wsEventTypeCompleted, payload)
		}
	}

	if got := dispatcher.calls.Load(); got != 1 {
		t.Fatalf("Home RPOP calls = %d, want 1 across continuation turns", got)
	}
	executor.mu.Lock()
	metadata := append([]map[string]any(nil), executor.metadata...)
	executor.mu.Unlock()
	if len(metadata) != 2 {
		t.Fatalf("executor calls = %d, want 2", len(metadata))
	}
	if got := metadata[1][coreexecutor.PinnedAuthMetadataKey]; got != "home-auto-auth" {
		t.Fatalf("second turn pinned auth metadata = %#v, want home-auto-auth", got)
	}
}

package cliproxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkhandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdkpluginhost "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
	"golang.org/x/crypto/bcrypt"
)

type dynamicRefreshTestPlugin struct {
	mu                sync.RWMutex
	provider          string
	staticModels      []pluginapi.ModelInfo
	authModels        []pluginapi.ModelInfo
	staticCalls       atomic.Int32
	authCalls         atomic.Int32
	refreshCalls      atomic.Int32
	executeCalls      atomic.Int32
	onStaticHook      func(context.Context) error
	onForAuthHook     func(context.Context, pluginapi.AuthModelRequest) error
	onForAuthRespHook func(context.Context, pluginapi.AuthModelRequest, *pluginapi.ModelResponse) error
}

func (p *dynamicRefreshTestPlugin) Identifier() string {
	p.mu.RLock()
	provider := p.provider
	p.mu.RUnlock()
	return provider
}

func (p *dynamicRefreshTestPlugin) setProvider(provider string) {
	p.mu.Lock()
	p.provider = provider
	p.mu.Unlock()
}

func (p *dynamicRefreshTestPlugin) ParseAuth(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	return pluginapi.AuthParseResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) StartLogin(context.Context, pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	return pluginapi.AuthLoginStartResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) PollLogin(context.Context, pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	return pluginapi.AuthLoginPollResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) RefreshAuth(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	p.refreshCalls.Add(1)
	return pluginapi.AuthRefreshResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) StaticModels(ctx context.Context, _ pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	p.staticCalls.Add(1)
	// Capture the snapshot on entry so a slow/blocked call returns its entry-time
	// stale data even if models are updated while the hook is blocked.
	p.mu.RLock()
	provider := p.provider
	models := slices.Clone(p.staticModels)
	p.mu.RUnlock()
	if p.onStaticHook != nil {
		if errHook := p.onStaticHook(ctx); errHook != nil {
			return pluginapi.ModelResponse{}, errHook
		}
	}
	return pluginapi.ModelResponse{
		Provider: provider,
		Models:   models,
	}, nil
}

func (p *dynamicRefreshTestPlugin) ModelsForAuth(ctx context.Context, req pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	p.authCalls.Add(1)
	p.mu.RLock()
	provider := p.provider
	models := slices.Clone(p.authModels)
	p.mu.RUnlock()
	resp := pluginapi.ModelResponse{
		Provider: provider,
		Models:   models,
	}
	if p.onForAuthHook != nil {
		if errHook := p.onForAuthHook(ctx, req); errHook != nil {
			return pluginapi.ModelResponse{}, errHook
		}
	}
	if p.onForAuthRespHook != nil {
		if errResp := p.onForAuthRespHook(ctx, req, &resp); errResp != nil {
			return pluginapi.ModelResponse{}, errResp
		}
	}
	return resp, nil
}

func (p *dynamicRefreshTestPlugin) Execute(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	p.executeCalls.Add(1)
	return pluginapi.ExecutorResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) ExecuteStream(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	return pluginapi.ExecutorStreamResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, nil
}

func (p *dynamicRefreshTestPlugin) setModels(staticModels, authModels []pluginapi.ModelInfo) {
	p.mu.Lock()
	p.staticModels = slices.Clone(staticModels)
	p.authModels = slices.Clone(authModels)
	p.mu.Unlock()
}

type dynamicCatalogOnlyRegistrar struct {
	provider string
	mu       sync.RWMutex
	models   []pluginapi.ModelInfo
	calls    atomic.Int32
}

func (r *dynamicCatalogOnlyRegistrar) RegisterModels(context.Context, pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
	r.calls.Add(1)
	r.mu.RLock()
	models := slices.Clone(r.models)
	r.mu.RUnlock()
	return pluginapi.ModelRegistrationResponse{
		Provider: r.provider,
		Models:   models,
	}, nil
}

func (r *dynamicCatalogOnlyRegistrar) setModels(models []pluginapi.ModelInfo) {
	r.mu.Lock()
	r.models = slices.Clone(models)
	r.mu.Unlock()
}

func newRefreshTestServiceAndHandler(t *testing.T, rawCfgBody string) (*Service, *pluginhost.Host, *coreauth.Manager, http.Handler, string) {
	t.Helper()
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	hash, errHash := bcrypt.GenerateFromPassword([]byte("test-secret"), bcrypt.MinCost)
	if errHash != nil {
		t.Fatalf("bcrypt.GenerateFromPassword: %v", errHash)
	}
	rawCfg := "port: 8317\napi-keys:\n  - test-api-key\nremote-management:\n  secret-key: " + string(hash) + "\n" + rawCfgBody
	if errWrite := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile: %v", errWrite)
	}
	cfg, errLoad := config.LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatalf("config.LoadConfig: %v", errLoad)
	}
	cfg.AuthDir = tmpDir

	host := pluginhost.New()
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	svc, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(cfgPath).
		WithCoreAuthManager(manager).
		WithPluginHost(host).
		Build()
	if errBuild != nil {
		t.Fatalf("Builder.Build: %v", errBuild)
	}
	apiServer := api.NewServer(svc.currentConfig(), svc.coreManager, svc.accessManager, svc.configPath, svc.serverOptions...)
	return svc, host, manager, apiServer.Handler(), cfgPath
}

func doMgmtPost(handler http.Handler, path string, body string) *httptest.ResponseRecorder {
	var bodyReader *bytes.Reader
	if body != "" {
		bodyReader = bytes.NewReader([]byte(body))
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(http.MethodPost, path, bodyReader)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-secret")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func fetchV1ModelIDs(t *testing.T, handler http.Handler) map[string]bool {
	t.Helper()
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer test-api-key")
	modelsRec := httptest.NewRecorder()
	handler.ServeHTTP(modelsRec, modelsReq)
	if modelsRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d, want %d; body = %s", modelsRec.Code, http.StatusOK, modelsRec.Body.String())
	}
	var modelsBody struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if errUnmarshal := json.Unmarshal(modelsRec.Body.Bytes(), &modelsBody); errUnmarshal != nil {
		t.Fatalf("unmarshal /v1/models: %v", errUnmarshal)
	}
	modelIDs := make(map[string]bool, len(modelsBody.Data))
	for _, item := range modelsBody.Data {
		modelIDs[item.ID] = true
	}
	return modelIDs
}

func TestManagementV8RefreshPluginModels_RefreshesWithoutConfigMutationOrRestart(t *testing.T) {
	const (
		pluginID = "example-plugin-9433"
		provider = "example-provider-9433"
	)

	svc, host, manager, handler, cfgPath := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n"+
			"oauth-excluded-models:\n  "+provider+":\n    - excluded-model-9433\n"+
			"oauth-model-alias:\n  "+provider+":\n    - name: alias-source-9433\n      alias: alias-target-9433\n",
	)

	plugin := &dynamicRefreshTestPlugin{provider: provider}
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "model-v1-9433", DisplayName: "Model V1"}},
		[]pluginapi.ModelInfo{
			{ID: "model-v1-9433", DisplayName: "Model V1"},
			{ID: "excluded-model-9433", DisplayName: "Excluded"},
		},
	)
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	auth1, errReg1 := manager.Register(t.Context(), &coreauth.Auth{
		ID:       provider + "-auth-1",
		Provider: provider,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": "oauth",
		},
	})
	if errReg1 != nil {
		t.Fatalf("manager.Register auth1: %v", errReg1)
	}
	auth2, errReg2 := manager.Register(t.Context(), &coreauth.Auth{
		ID:       provider + "-auth-2",
		Provider: provider,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind":       "oauth",
			"excluded_models": "excluded-model-9433,cred-excluded-9433",
		},
	})
	if errReg2 != nil {
		t.Fatalf("manager.Register auth2: %v", errReg2)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(auth1.ID)
		internalregistry.GetGlobalRegistry().UnregisterClient(auth2.ID)
	})

	svc.syncPluginModelRuntime(t.Context())
	reg := internalregistry.GetGlobalRegistry()
	if !reg.ClientSupportsModel(auth1.ID, "model-v1-9433") {
		t.Fatal("expected auth1 to support model-v1-9433 initially")
	}

	var beforeGen uint64
	for _, info := range host.RegisteredPlugins() {
		if info.ID == pluginID {
			beforeGen = info.RuntimeGeneration
		}
	}
	beforeCfg, errReadBefore := os.ReadFile(cfgPath)
	if errReadBefore != nil {
		t.Fatalf("os.ReadFile before refresh: %v", errReadBefore)
	}
	staticCallsBefore := plugin.staticCalls.Load()
	authCallsBefore := plugin.authCalls.Load()

	// Update plugin runtime state without touching config.yaml or restarting the plugin.
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "model-v2-9433", DisplayName: "Model V2"}},
		[]pluginapi.ModelInfo{
			{ID: "model-v2-9433", DisplayName: "Model V2"},
			{ID: "alias-source-9433", DisplayName: "Alias Source"},
			{ID: "excluded-model-9433", DisplayName: "Excluded"},
			{ID: "cred-excluded-9433", DisplayName: "Cred Excluded"},
		},
	)

	rec := doMgmtPost(handler, "/v8/management/plugins/"+pluginID+"/models/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v8/management/plugins/%s/models/refresh status = %d, want %d; body = %s", pluginID, rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Status           string `json:"status"`
		PluginID         string `json:"plugin_id"`
		RefreshedAuths   int    `json:"refreshed_auths"`
		RegisteredModels int    `json:"registered_models"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
		t.Fatalf("unmarshal response %q: %v", rec.Body.String(), errUnmarshal)
	}
	if resp.Status != "ok" || resp.PluginID != pluginID || resp.RefreshedAuths != 2 || resp.RegisteredModels != 3 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Verify /v1/models reflects the refreshed plugin models and filtering rules immediately.
	modelIDs := fetchV1ModelIDs(t, handler)
	if modelIDs["model-v1-9433"] {
		t.Fatal("stale model-v1-9433 remained in /v1/models after refresh")
	}
	if !modelIDs["model-v2-9433"] {
		t.Fatal("expected model-v2-9433 in /v1/models after refresh")
	}
	if !modelIDs["alias-target-9433"] {
		t.Fatal("expected aliased model alias-target-9433 in /v1/models after refresh")
	}
	if reg.ClientSupportsModel(auth1.ID, "excluded-model-9433") {
		t.Fatal("auth1 should exclude excluded-model-9433 via oauth-excluded-models")
	}
	if reg.ClientSupportsModel(auth2.ID, "cred-excluded-9433") {
		t.Fatal("auth2 should exclude cred-excluded-9433 via per-credential excluded_models")
	}

	// Verify scheduler routing reflects the refreshed models immediately.
	if selected, errPickNew := manager.SelectAuth(t.Context(), provider, "model-v2-9433", cliproxyexecutor.Options{}); errPickNew != nil || selected == nil {
		t.Fatalf("SelectAuth(model-v2-9433) = (%v, %v), want active auth", selected, errPickNew)
	}
	if selectedAlias, errPickAlias := manager.SelectAuth(t.Context(), provider, "alias-target-9433", cliproxyexecutor.Options{}); errPickAlias != nil || selectedAlias == nil {
		t.Fatalf("SelectAuth(alias-target-9433) = (%v, %v), want active auth", selectedAlias, errPickAlias)
	}
	if selectedStale, errPickStale := manager.SelectAuth(t.Context(), provider, "model-v1-9433", cliproxyexecutor.Options{}); errPickStale == nil && selectedStale != nil {
		t.Fatalf("SelectAuth(model-v1-9433) unexpectedly returned %q after model removal", selectedStale.ID)
	}
	if gotStaticDelta := plugin.staticCalls.Load() - staticCallsBefore; gotStaticDelta != 1 {
		t.Fatalf("StaticModels call delta = %d, want 1", gotStaticDelta)
	}
	if gotAuthDelta := plugin.authCalls.Load() - authCallsBefore; gotAuthDelta != 2 {
		t.Fatalf("ModelsForAuth call delta = %d, want 2", gotAuthDelta)
	}

	// Verify /v8/management/routing/model-definitions/:channel reflects refreshed static models.
	defReq := httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/"+provider, nil)
	defReq.RemoteAddr = "127.0.0.1:1234"
	defReq.Header.Set("Authorization", "Bearer test-secret")
	defRec := httptest.NewRecorder()
	handler.ServeHTTP(defRec, defReq)
	if defRec.Code != http.StatusOK {
		t.Fatalf("GET model-definitions status = %d; body = %s", defRec.Code, defRec.Body.String())
	}
	if !strings.Contains(defRec.Body.String(), "model-v2-9433") || strings.Contains(defRec.Body.String(), "model-v1-9433") {
		t.Fatalf("model-definitions did not reflect refreshed static models: %s", defRec.Body.String())
	}

	// Verify side-effect-free guarantees: config.yaml unchanged, plugin not restarted, RefreshAuth not called.
	afterCfg, errReadAfter := os.ReadFile(cfgPath)
	if errReadAfter != nil {
		t.Fatalf("os.ReadFile after refresh: %v", errReadAfter)
	}
	if !bytes.Equal(beforeCfg, afterCfg) {
		t.Fatal("config.yaml was unexpectedly modified by plugin model refresh")
	}
	if got := plugin.refreshCalls.Load(); got != 0 {
		t.Fatalf("plugin RefreshAuth calls = %d, want 0", got)
	}
	var afterGen uint64
	for _, info := range host.RegisteredPlugins() {
		if info.ID == pluginID {
			afterGen = info.RuntimeGeneration
		}
	}
	if beforeGen == 0 || afterGen != beforeGen {
		t.Fatalf("plugin runtime generation changed: before=%d after=%d", beforeGen, afterGen)
	}

	// Clearing all plugin models removes them cleanly from /v1/models.
	plugin.setModels(nil, nil)
	recClear := doMgmtPost(handler, "/v8/management/plugins/"+pluginID+"/models/refresh", "")
	if recClear.Code != http.StatusOK {
		t.Fatalf("clear refresh status = %d, want %d; body = %s", recClear.Code, http.StatusOK, recClear.Body.String())
	}
	var clearResp struct {
		RefreshedAuths   int `json:"refreshed_auths"`
		RegisteredModels int `json:"registered_models"`
	}
	if errUnmarshal := json.Unmarshal(recClear.Body.Bytes(), &clearResp); errUnmarshal != nil {
		t.Fatalf("unmarshal clear response: %v", errUnmarshal)
	}
	if clearResp.RefreshedAuths != 2 || clearResp.RegisteredModels != 0 {
		t.Fatalf("unexpected clear response: %+v", clearResp)
	}
	clearedModelIDs := fetchV1ModelIDs(t, handler)
	if clearedModelIDs["model-v2-9433"] || clearedModelIDs["alias-target-9433"] {
		t.Fatalf("expected cleared models to be removed from /v1/models, got %v", clearedModelIDs)
	}
}

func TestManagementV8RefreshPluginModels_ValidationAndErrors(t *testing.T) {
	const (
		activeID   = "active-plugin-9433"
		disabledID = "disabled-plugin-9433"
		fusedID    = "fused-plugin-9433"
		failingID  = "failing-plugin-9433"
		noModelID  = "nomodel-plugin-9433"
	)

	svc, host, manager, handler, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+activeID+":\n      enabled: true\n    "+disabledID+":\n      enabled: false\n    "+fusedID+":\n      enabled: true\n    "+failingID+":\n      enabled: true\n    "+noModelID+":\n      enabled: true\n",
	)

	activePlugin := &dynamicRefreshTestPlugin{provider: "active-prov-9433"}
	activePlugin.setModels(
		[]pluginapi.ModelInfo{{ID: "active-m1-9433"}},
		[]pluginapi.ModelInfo{{ID: "active-m1-9433"}},
	)
	host.RegisterPluginForTest(activeID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       activePlugin,
			ModelProvider:      activePlugin,
			Executor:           activePlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	var panicOnStatic atomic.Bool
	fusedPlugin := &dynamicRefreshTestPlugin{
		provider: "fused-prov-9433",
		onStaticHook: func(context.Context) error {
			if panicOnStatic.Load() {
				panic("boom during static models")
			}
			return nil
		},
	}
	fusedPlugin.setModels([]pluginapi.ModelInfo{{ID: "fused-m1-9433"}}, nil)
	host.RegisterPluginForTest(fusedID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider: fusedPlugin,
		},
	})

	var failStatic atomic.Bool
	failingPlugin := &dynamicRefreshTestPlugin{
		provider: "failing-prov-9433",
		onStaticHook: func(context.Context) error {
			if failStatic.Load() {
				return errors.New("upstream catalog error")
			}
			return nil
		},
	}
	failingPlugin.setModels(
		[]pluginapi.ModelInfo{{ID: "failing-m1-9433"}},
		[]pluginapi.ModelInfo{{ID: "failing-m1-9433"}},
	)
	host.RegisterPluginForTest(failingID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       failingPlugin,
			ModelProvider:      failingPlugin,
			Executor:           failingPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	host.RegisterPluginForTest(noModelID, pluginapi.Plugin{})

	failAuth, errRegFail := manager.Register(t.Context(), &coreauth.Auth{
		ID:       "failing-prov-9433-auth-1",
		Provider: "failing-prov-9433",
		Status:   coreauth.StatusActive,
	})
	if errRegFail != nil {
		t.Fatalf("manager.Register failAuth: %v", errRegFail)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(failAuth.ID)
	})

	svc.syncPluginModelRuntime(t.Context())

	// 1. Invalid plugin ID -> 400.
	recBadID := doMgmtPost(handler, "/v8/management/plugins/bad$id/models/refresh", "")
	if recBadID.Code != http.StatusBadRequest {
		t.Fatalf("invalid plugin id status = %d, want %d; body = %s", recBadID.Code, http.StatusBadRequest, recBadID.Body.String())
	}

	// 2. Non-existent plugin -> 404.
	recMissing := doMgmtPost(handler, "/v8/management/plugins/does-not-exist-9433/models/refresh", "")
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("missing plugin status = %d, want %d; body = %s", recMissing.Code, http.StatusNotFound, recMissing.Body.String())
	}

	// 3. Disabled plugin -> 404.
	recDisabled := doMgmtPost(handler, "/v8/management/plugins/"+disabledID+"/models/refresh", "")
	if recDisabled.Code != http.StatusNotFound {
		t.Fatalf("disabled plugin status = %d, want %d; body = %s", recDisabled.Code, http.StatusNotFound, recDisabled.Body.String())
	}

	// 4. Plugin without model capabilities -> 200 with zero counts.
	recNoModel := doMgmtPost(handler, "/v8/management/plugins/"+noModelID+"/models/refresh", "")
	if recNoModel.Code != http.StatusOK {
		t.Fatalf("no-model plugin status = %d, want %d; body = %s", recNoModel.Code, http.StatusOK, recNoModel.Body.String())
	}
	var noModelResp struct {
		Status           string `json:"status"`
		PluginID         string `json:"plugin_id"`
		RefreshedAuths   int    `json:"refreshed_auths"`
		RegisteredModels int    `json:"registered_models"`
	}
	if errUnmarshal := json.Unmarshal(recNoModel.Body.Bytes(), &noModelResp); errUnmarshal != nil {
		t.Fatalf("unmarshal no-model response: %v", errUnmarshal)
	}
	if noModelResp.Status != "ok" || noModelResp.PluginID != noModelID || noModelResp.RefreshedAuths != 0 || noModelResp.RegisteredModels != 0 {
		t.Fatalf("unexpected no-model response: %+v", noModelResp)
	}

	// 5. Plugin that panics during refresh becomes fused -> 409, and subsequent requests also return 409.
	panicOnStatic.Store(true)
	recFuseNow := doMgmtPost(handler, "/v8/management/plugins/"+fusedID+"/models/refresh", "")
	if recFuseNow.Code != http.StatusConflict {
		t.Fatalf("panic-fused plugin status = %d, want %d; body = %s", recFuseNow.Code, http.StatusConflict, recFuseNow.Body.String())
	}
	recAlreadyFused := doMgmtPost(handler, "/v8/management/plugins/"+fusedID+"/models/refresh", "")
	if recAlreadyFused.Code != http.StatusConflict {
		t.Fatalf("already-fused plugin status = %d, want %d; body = %s", recAlreadyFused.Code, http.StatusConflict, recAlreadyFused.Body.String())
	}
	if !strings.Contains(recAlreadyFused.Body.String(), pluginhost.ScopedManagementErrPluginFused) {
		t.Fatalf("expected plugin_fused error code, got %s", recAlreadyFused.Body.String())
	}

	// 6. Plugin StaticModels error -> 502 while preserving previous registrations.
	failStatic.Store(true)
	recFail := doMgmtPost(handler, "/v8/management/plugins/"+failingID+"/models/refresh", "")
	if recFail.Code != http.StatusBadGateway {
		t.Fatalf("failing plugin status = %d, want %d; body = %s", recFail.Code, http.StatusBadGateway, recFail.Body.String())
	}
	if !internalregistry.GetGlobalRegistry().ClientSupportsModel(failAuth.ID, "failing-m1-9433") {
		t.Fatal("existing model registration should remain intact after failed refresh")
	}

	// 7. Global plugins.enabled: false -> 404.
	_, hostDisabledGlobal, _, handlerDisabledGlobal, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: false\n  configs:\n    "+activeID+":\n      enabled: true\n",
	)
	hostDisabledGlobal.RegisterPluginForTest(activeID, pluginapi.Plugin{})
	recGlobalDisabled := doMgmtPost(handlerDisabledGlobal, "/v8/management/plugins/"+activeID+"/models/refresh", "")
	if recGlobalDisabled.Code != http.StatusNotFound {
		t.Fatalf("globally disabled plugins status = %d, want %d; body = %s", recGlobalDisabled.Code, http.StatusNotFound, recGlobalDisabled.Body.String())
	}
}

func TestRefreshPluginModels_IsolatesTargetPluginAndSupportsStaticAndCatalogPlugins(t *testing.T) {
	const (
		pluginAID = "iso-plugin-a-9433"
		pluginBID = "iso-plugin-b-9433"
		staticID  = "static-exec-plugin-9433"
		catID     = "catalog-only-plugin-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginAID+":\n      enabled: true\n    "+pluginBID+":\n      enabled: true\n    "+staticID+":\n      enabled: true\n    "+catID+":\n      enabled: true\n",
	)

	pluginA := &dynamicRefreshTestPlugin{provider: "iso-prov-a-9433"}
	pluginA.setModels(
		[]pluginapi.ModelInfo{{ID: "iso-a-v1-9433"}},
		[]pluginapi.ModelInfo{{ID: "iso-a-v1-9433"}},
	)
	pluginB := &dynamicRefreshTestPlugin{provider: "iso-prov-b-9433"}
	pluginB.setModels(
		[]pluginapi.ModelInfo{{ID: "iso-b-v1-9433"}},
		[]pluginapi.ModelInfo{{ID: "iso-b-v1-9433"}},
	)
	staticPlugin := &dynamicRefreshTestPlugin{provider: "static-prov-9433"}
	staticPlugin.setModels([]pluginapi.ModelInfo{{ID: "static-v1-9433"}}, nil)
	catalogPlugin := &dynamicCatalogOnlyRegistrar{
		provider: "claude",
		models:   []pluginapi.ModelInfo{{ID: "claude-cat-v1-9433"}},
	}

	host.RegisterPluginForTest(pluginAID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       pluginA,
			ModelProvider:      pluginA,
			Executor:           pluginA,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})
	host.RegisterPluginForTest(pluginBID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       pluginB,
			ModelProvider:      pluginB,
			Executor:           pluginB,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})
	host.RegisterPluginForTest(staticID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      staticPlugin,
			Executor:           staticPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})
	host.RegisterPluginForTest(catID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelRegistrar: catalogPlugin,
		},
	})

	authA, errA := manager.Register(t.Context(), &coreauth.Auth{ID: "iso-a-auth-1", Provider: "iso-prov-a-9433", Status: coreauth.StatusActive})
	if errA != nil {
		t.Fatalf("register authA: %v", errA)
	}
	authB, errB := manager.Register(t.Context(), &coreauth.Auth{ID: "iso-b-auth-1", Provider: "iso-prov-b-9433", Status: coreauth.StatusActive})
	if errB != nil {
		t.Fatalf("register authB: %v", errB)
	}
	authClaude, errC := manager.Register(t.Context(), &coreauth.Auth{ID: "claude-cat-auth-1", Provider: "claude", Status: coreauth.StatusActive})
	if errC != nil {
		t.Fatalf("register authClaude: %v", errC)
	}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
		reg.UnregisterClient(authClaude.ID)
		reg.UnregisterClient("plugin:" + staticID + ":static-prov-9433:executor")
	})

	svc.syncPluginModelRuntime(t.Context())
	bStaticBefore := pluginB.staticCalls.Load()
	bAuthBefore := pluginB.authCalls.Load()
	catCallsBefore := catalogPlugin.calls.Load()

	// Refresh only pluginA via public SDK API.
	pluginA.setModels(
		[]pluginapi.ModelInfo{{ID: "iso-a-v2-9433"}},
		[]pluginapi.ModelInfo{{ID: "iso-a-v2-9433"}, {ID: "iso-a-v3-9433"}},
	)
	resA, errRefreshA := svc.RefreshPluginModels(t.Context(), pluginAID)
	if errRefreshA != nil {
		t.Fatalf("RefreshPluginModels(pluginA): %v", errRefreshA)
	}
	if resA.PluginID != pluginAID || resA.RefreshedAuths != 1 || resA.RegisteredModels != 2 {
		t.Fatalf("unexpected resA: %+v", resA)
	}
	if !reg.ClientSupportsModel(authA.ID, "iso-a-v2-9433") || reg.ClientSupportsModel(authA.ID, "iso-a-v1-9433") {
		t.Fatal("pluginA models were not updated properly")
	}
	if pluginB.staticCalls.Load() != bStaticBefore || pluginB.authCalls.Load() != bAuthBefore {
		t.Fatalf("pluginB was invoked while refreshing pluginA: static=%d->%d auth=%d->%d", bStaticBefore, pluginB.staticCalls.Load(), bAuthBefore, pluginB.authCalls.Load())
	}
	if catalogPlugin.calls.Load() != catCallsBefore {
		t.Fatalf("catalog plugin was invoked while refreshing pluginA")
	}
	if !reg.ClientSupportsModel(authB.ID, "iso-b-v1-9433") {
		t.Fatal("pluginB model registration was unexpectedly affected")
	}

	// Refresh static-executor plugin (0 auths, static client in ModelRegistry).
	staticPlugin.setModels([]pluginapi.ModelInfo{{ID: "static-v2-9433"}, {ID: "static-v3-9433"}}, nil)
	resStatic, errStatic := svc.RefreshPluginModels(t.Context(), staticID)
	if errStatic != nil {
		t.Fatalf("RefreshPluginModels(static): %v", errStatic)
	}
	if resStatic.RefreshedAuths != 0 || resStatic.RegisteredModels != 2 {
		t.Fatalf("unexpected resStatic: %+v", resStatic)
	}
	staticClientID := "plugin:" + staticID + ":static-prov-9433:executor"
	if !reg.ClientSupportsModel(staticClientID, "static-v2-9433") || reg.ClientSupportsModel(staticClientID, "static-v1-9433") {
		t.Fatal("static executor client models were not refreshed")
	}

	// Clearing static-executor plugin unregisters its static client cleanly.
	staticPlugin.setModels(nil, nil)
	resStaticClear, errStaticClear := svc.RefreshPluginModels(t.Context(), staticID)
	if errStaticClear != nil {
		t.Fatalf("RefreshPluginModels(static clear): %v", errStaticClear)
	}
	if resStaticClear.RefreshedAuths != 0 || resStaticClear.RegisteredModels != 0 {
		t.Fatalf("unexpected resStaticClear: %+v", resStaticClear)
	}
	if reg.ClientSupportsModel(staticClientID, "static-v2-9433") {
		t.Fatal("static executor client should have been unregistered when empty")
	}

	// Refresh catalog-only static-append plugin updates attached models on claude auth.
	catalogPlugin.setModels([]pluginapi.ModelInfo{{ID: "claude-cat-v2-9433"}})
	resCat, errCat := svc.RefreshPluginModels(t.Context(), catID)
	if errCat != nil {
		t.Fatalf("RefreshPluginModels(catalog): %v", errCat)
	}
	if resCat.RefreshedAuths != 1 || resCat.RegisteredModels != 1 {
		t.Fatalf("unexpected resCat: %+v", resCat)
	}
	if !reg.ClientSupportsModel(authClaude.ID, "claude-cat-v2-9433") || reg.ClientSupportsModel(authClaude.ID, "claude-cat-v1-9433") {
		t.Fatal("catalog-only plugin static append models did not update on authClaude")
	}
}

func TestRefreshPluginModels_CoalescesConcurrentRequestsAndAllowsCrossPluginParallelism(t *testing.T) {
	const (
		pluginAID = "sf-plugin-a-9433"
		pluginBID = "sf-plugin-b-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginAID+":\n      enabled: true\n    "+pluginBID+":\n      enabled: true\n",
	)

	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var gateEnabled atomic.Bool

	pluginA := &dynamicRefreshTestPlugin{
		provider: "sf-prov-a-9433",
		onStaticHook: func(ctx context.Context) error {
			if !gateEnabled.Load() {
				return nil
			}
			entered <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	pluginA.setModels(
		[]pluginapi.ModelInfo{{ID: "sf-a-m1-9433"}},
		[]pluginapi.ModelInfo{{ID: "sf-a-m1-9433"}},
	)

	pluginB := &dynamicRefreshTestPlugin{provider: "sf-prov-b-9433"}
	pluginB.setModels(
		[]pluginapi.ModelInfo{{ID: "sf-b-m1-9433"}},
		[]pluginapi.ModelInfo{{ID: "sf-b-m1-9433"}},
	)

	host.RegisterPluginForTest(pluginAID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       pluginA,
			ModelProvider:      pluginA,
			Executor:           pluginA,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})
	host.RegisterPluginForTest(pluginBID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       pluginB,
			ModelProvider:      pluginB,
			Executor:           pluginB,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	authA, errA := manager.Register(t.Context(), &coreauth.Auth{ID: "sf-a-auth-1", Provider: "sf-prov-a-9433", Status: coreauth.StatusActive})
	if errA != nil {
		t.Fatalf("register authA: %v", errA)
	}
	authB, errB := manager.Register(t.Context(), &coreauth.Auth{ID: "sf-b-auth-1", Provider: "sf-prov-b-9433", Status: coreauth.StatusActive})
	if errB != nil {
		t.Fatalf("register authB: %v", errB)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(authA.ID)
		internalregistry.GetGlobalRegistry().UnregisterClient(authB.ID)
	})

	svc.syncPluginModelRuntime(t.Context())
	callsBefore := pluginA.staticCalls.Load()
	gateEnabled.Store(true)

	type callOutcome struct {
		res PluginModelRefreshResult
		err error
	}
	const waiters = 5
	outcomes := make([]callOutcome, waiters)
	var wg sync.WaitGroup

	// Start first call and wait until it enters pluginA.StaticModels.
	wg.Add(1)
	go func() {
		defer wg.Done()
		res, errCall := svc.RefreshPluginModels(t.Context(), pluginAID)
		outcomes[0] = callOutcome{res: res, err: errCall}
	}()
	<-entered

	waiterJoined := make(chan struct{}, waiters)
	svc.pluginModelRefreshWaiterJoinedHook = func(id string) {
		if id == pluginAID {
			waiterJoined <- struct{}{}
		}
	}
	t.Cleanup(func() {
		svc.pluginModelRefreshWaiterJoinedHook = nil
	})

	// Launch a cancelable waiter that cancels while other waiters remain active.
	cancelCtx, cancelWaiter := context.WithCancel(t.Context())
	canceledDone := make(chan error, 1)
	go func() {
		_, errCanceled := svc.RefreshPluginModels(cancelCtx, pluginAID)
		canceledDone <- errCanceled
	}()

	// Launch remaining coalesced waiters.
	for i := 1; i < waiters; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, errCall := svc.RefreshPluginModels(t.Context(), pluginAID)
			outcomes[idx] = callOutcome{res: res, err: errCall}
		}()
	}

	// Wait deterministically until every coalesced waiter has joined the shared flight.
	for i := 0; i < waiters; i++ {
		<-waiterJoined
	}

	// Cancel the single extra waiter; it must return context.Canceled without aborting the shared flight.
	cancelWaiter()
	if errWaiter := <-canceledDone; !errors.Is(errWaiter, context.Canceled) {
		t.Fatalf("canceled waiter err = %v, want context.Canceled", errWaiter)
	}

	// While pluginA is blocked inside StaticModels, pluginB must refresh without blocking.
	resB, errBRefresh := svc.RefreshPluginModels(t.Context(), pluginBID)
	if errBRefresh != nil {
		t.Fatalf("RefreshPluginModels(pluginB) while pluginA blocked: %v", errBRefresh)
	}
	if resB.PluginID != pluginBID || resB.RefreshedAuths != 1 || resB.RegisteredModels != 1 {
		t.Fatalf("unexpected resB: %+v", resB)
	}

	// Release pluginA and verify all 5 coalesced callers succeeded with only 1 StaticModels invocation.
	close(release)
	wg.Wait()

	if gotCalls := pluginA.staticCalls.Load() - callsBefore; gotCalls != 1 {
		t.Fatalf("pluginA StaticModels calls during coalesced burst = %d, want 1", gotCalls)
	}
	for i, outcome := range outcomes {
		if outcome.err != nil {
			t.Fatalf("waiter %d err = %v", i, outcome.err)
		}
		if outcome.res.PluginID != pluginAID || outcome.res.RefreshedAuths != 1 || outcome.res.RegisteredModels != 1 {
			t.Fatalf("waiter %d unexpected result: %+v", i, outcome.res)
		}
	}

	// Verify all-waiters-canceled cancels the underlying flight and allows a fresh subsequent call.
	release2 := make(chan struct{})
	entered2 := make(chan struct{}, 1)
	canceledObserved := make(chan struct{}, 1)
	pluginA.onStaticHook = func(ctx context.Context) error {
		entered2 <- struct{}{}
		select {
		case <-release2:
			return nil
		case <-ctx.Done():
			canceledObserved <- struct{}{}
			return ctx.Err()
		}
	}
	allCancelCtx, cancelAll := context.WithCancel(t.Context())
	allCancelErr := make(chan error, 1)
	go func() {
		_, errCall := svc.RefreshPluginModels(allCancelCtx, pluginAID)
		allCancelErr <- errCall
	}()
	<-entered2
	cancelAll()
	if errCall := <-allCancelErr; !errors.Is(errCall, context.Canceled) {
		t.Fatalf("sole canceled caller err = %v, want context.Canceled", errCall)
	}
	<-canceledObserved

	// A new call after full cancellation must run cleanly.
	pluginA.onStaticHook = nil
	resAfter, errAfter := svc.RefreshPluginModels(t.Context(), pluginAID)
	if errAfter != nil || resAfter.RegisteredModels != 1 {
		t.Fatalf("fresh refresh after cancellation = (%+v, %v), want 1 model and nil err", resAfter, errAfter)
	}
}

func TestManagementV8ModelsRefresh_OptionalPluginIntegration(t *testing.T) {
	const (
		pluginID = "combo-plugin-9433"
		provider = "combo-prov-9433"
	)

	modelsDir := filepath.Join("..", "..", "internal", "registry", "models")
	baseModels, errModels := os.ReadFile(filepath.Join(modelsDir, "models.json"))
	if errModels != nil {
		t.Fatalf("read models.json: %v", errModels)
	}
	baseCodex, errCodex := os.ReadFile(filepath.Join(modelsDir, "codex_client_models.json"))
	if errCodex != nil {
		t.Fatalf("read codex_client_models.json: %v", errCodex)
	}
	baseDevin, errDevin := os.ReadFile(filepath.Join(modelsDir, "devin_models.json"))
	if errDevin != nil {
		t.Fatalf("read devin_models.json: %v", errDevin)
	}

	generalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(baseModels)
	}))
	t.Cleanup(generalSrv.Close)
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(baseCodex)
	}))
	t.Cleanup(codexSrv.Close)
	devinSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(baseDevin)
	}))
	t.Cleanup(devinSrv.Close)

	svc, host, manager, handler, _ := newRefreshTestServiceAndHandler(t,
		"models:\n  catalog: "+generalSrv.URL+"\n  codex-catalog: "+codexSrv.URL+"\n  devin-catalog: "+devinSrv.URL+"\n"+
			"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n",
	)

	plugin := &dynamicRefreshTestPlugin{provider: provider}
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "combo-v1-9433"}},
		[]pluginapi.ModelInfo{{ID: "combo-v1-9433"}},
	)
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})
	auth, errReg := manager.Register(t.Context(), &coreauth.Auth{ID: "combo-auth-1", Provider: provider, Status: coreauth.StatusActive})
	if errReg != nil {
		t.Fatalf("register auth: %v", errReg)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	svc.syncPluginModelRuntime(t.Context())

	// 1. Default POST /v8/management/models/refresh without body does not refresh plugins.
	callsBefore := plugin.staticCalls.Load()
	recDefault := doMgmtPost(handler, "/v8/management/models/refresh", "")
	if recDefault.Code != http.StatusOK {
		t.Fatalf("default models/refresh status = %d; body = %s", recDefault.Code, recDefault.Body.String())
	}
	if plugin.staticCalls.Load() != callsBefore {
		t.Fatal("default POST /v8/management/models/refresh should not invoke plugins")
	}

	// 2. include_plugins: true refreshes all enabled plugins.
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "combo-v2-9433"}},
		[]pluginapi.ModelInfo{{ID: "combo-v2-9433"}},
	)
	recInclude := doMgmtPost(handler, "/v8/management/models/refresh", `{"include_plugins":true}`)
	if recInclude.Code != http.StatusOK {
		t.Fatalf("include_plugins models/refresh status = %d; body = %s", recInclude.Code, recInclude.Body.String())
	}
	var includeResp struct {
		OK      bool                       `json:"ok"`
		Plugins []PluginModelRefreshResult `json:"plugins"`
	}
	if errUnmarshal := json.Unmarshal(recInclude.Body.Bytes(), &includeResp); errUnmarshal != nil {
		t.Fatalf("unmarshal include_plugins response: %v", errUnmarshal)
	}
	if !includeResp.OK || len(includeResp.Plugins) != 1 || includeResp.Plugins[0].PluginID != pluginID || includeResp.Plugins[0].RegisteredModels != 1 {
		t.Fatalf("unexpected include_plugins response: %+v", includeResp)
	}
	if !internalregistry.GetGlobalRegistry().ClientSupportsModel(auth.ID, "combo-v2-9433") {
		t.Fatal("expected combo-v2-9433 after include_plugins refresh")
	}

	// 3. plugin_id refreshes only the requested plugin and validates missing IDs with 404.
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "combo-v3-9433"}},
		[]pluginapi.ModelInfo{{ID: "combo-v3-9433"}},
	)
	recTargeted := doMgmtPost(handler, "/v8/management/models/refresh", `{"plugin_id":"`+pluginID+`"}`)
	if recTargeted.Code != http.StatusOK {
		t.Fatalf("targeted models/refresh status = %d; body = %s", recTargeted.Code, recTargeted.Body.String())
	}
	if !internalregistry.GetGlobalRegistry().ClientSupportsModel(auth.ID, "combo-v3-9433") {
		t.Fatal("expected combo-v3-9433 after targeted plugin_id refresh")
	}

	recUnknown := doMgmtPost(handler, "/v8/management/models/refresh", `{"plugin_id":"missing-plugin-9433"}`)
	if recUnknown.Code != http.StatusNotFound {
		t.Fatalf("unknown plugin_id status = %d, want %d; body = %s", recUnknown.Code, http.StatusNotFound, recUnknown.Body.String())
	}

	recBadJSON := doMgmtPost(handler, "/v8/management/models/refresh", `{not-json`)
	if recBadJSON.Code != http.StatusBadRequest {
		t.Fatalf("malformed body status = %d, want %d; body = %s", recBadJSON.Code, http.StatusBadRequest, recBadJSON.Body.String())
	}
}

func TestRefreshPluginModels_HigherPriorityOwnerIsNotInvokedByShadowedPlugin(t *testing.T) {
	const (
		hiID     = "hi-owner-9433"
		loID     = "lo-shadowed-9433"
		provider = "shared-prov-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+hiID+":\n      enabled: true\n    "+loID+":\n      enabled: true\n",
	)

	hiPlugin := &dynamicRefreshTestPlugin{provider: provider}
	hiPlugin.setModels([]pluginapi.ModelInfo{{ID: "hi-m1-9433"}}, []pluginapi.ModelInfo{{ID: "hi-m1-9433"}})
	loPlugin := &dynamicRefreshTestPlugin{provider: provider}
	loPlugin.setModels([]pluginapi.ModelInfo{{ID: "lo-m1-9433"}}, []pluginapi.ModelInfo{{ID: "lo-m1-9433"}})

	host.RegisterPluginWithPriorityForTest(hiID, 10, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       hiPlugin,
			ModelProvider:      hiPlugin,
			Executor:           hiPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})
	host.RegisterPluginWithPriorityForTest(loID, 1, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       loPlugin,
			ModelProvider:      loPlugin,
			Executor:           loPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	auth, errReg := manager.Register(t.Context(), &coreauth.Auth{ID: "shared-auth-1", Provider: provider, Status: coreauth.StatusActive})
	if errReg != nil {
		t.Fatalf("register auth: %v", errReg)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	svc.syncPluginModelRuntime(t.Context())

	hiAuthBefore := hiPlugin.authCalls.Load()
	resLo, errLo := svc.RefreshPluginModels(t.Context(), loID)
	if errLo != nil {
		t.Fatalf("RefreshPluginModels(lo): %v", errLo)
	}
	if resLo.RefreshedAuths != 0 {
		t.Fatalf("shadowed plugin RefreshedAuths = %d, want 0", resLo.RefreshedAuths)
	}
	if hiPlugin.authCalls.Load() != hiAuthBefore {
		t.Fatalf("refreshing shadowed plugin invoked higher-priority plugin ModelsForAuth")
	}
}

func TestRefreshEnabledPluginModels_SkipsFusedPlugins(t *testing.T) {
	const (
		goodID  = "good-enabled-9433"
		fusedID = "fused-enabled-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+goodID+":\n      enabled: true\n    "+fusedID+":\n      enabled: true\n",
	)

	goodPlugin := &dynamicRefreshTestPlugin{provider: "good-prov-9433"}
	goodPlugin.setModels([]pluginapi.ModelInfo{{ID: "good-m1-9433"}}, []pluginapi.ModelInfo{{ID: "good-m1-9433"}})
	var panicNow atomic.Bool
	fusedPlugin := &dynamicRefreshTestPlugin{
		provider: "fused-enabled-prov-9433",
		onStaticHook: func(context.Context) error {
			if panicNow.Load() {
				panic("fuse me")
			}
			return nil
		},
	}
	fusedPlugin.setModels([]pluginapi.ModelInfo{{ID: "fused-m1-9433"}}, nil)

	host.RegisterPluginForTest(goodID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       goodPlugin,
			ModelProvider:      goodPlugin,
			Executor:           goodPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})
	host.RegisterPluginForTest(fusedID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider: fusedPlugin,
		},
	})

	auth, errReg := manager.Register(t.Context(), &coreauth.Auth{ID: "good-auth-1", Provider: "good-prov-9433", Status: coreauth.StatusActive})
	if errReg != nil {
		t.Fatalf("register auth: %v", errReg)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	svc.syncPluginModelRuntime(t.Context())

	// Trigger fusing of fusedID.
	panicNow.Store(true)
	if _, errFuse := svc.RefreshPluginModels(t.Context(), fusedID); !errors.Is(errFuse, ErrPluginFused) {
		t.Fatalf("expected ErrPluginFused, got %v", errFuse)
	}

	goodPlugin.setModels([]pluginapi.ModelInfo{{ID: "good-m2-9433"}}, []pluginapi.ModelInfo{{ID: "good-m2-9433"}})
	results, errAll := svc.RefreshEnabledPluginModels(t.Context())
	if errAll != nil {
		t.Fatalf("RefreshEnabledPluginModels: %v", errAll)
	}
	if len(results) != 1 || results[0].PluginID != goodID || results[0].RegisteredModels != 1 {
		t.Fatalf("unexpected RefreshEnabledPluginModels results: %+v", results)
	}
	if !internalregistry.GetGlobalRegistry().ClientSupportsModel(auth.ID, "good-m2-9433") {
		t.Fatal("expected good-m2-9433 to be registered")
	}
}

func TestRefreshPluginModels_StaticExecutorWithRealAuthsReplacesAndClearsAuthModels(t *testing.T) {
	const (
		pluginID = "static-with-auth-9433"
		provider = "static-with-auth-prov-9433"
	)

	svc, host, manager, handler, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n",
	)

	staticPlugin := &dynamicRefreshTestPlugin{provider: provider}
	staticPlugin.setModels([]pluginapi.ModelInfo{{ID: "static-auth-v1-9433"}}, nil)
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      staticPlugin,
			Executor:           staticPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})

	realAuth, errReg := manager.Register(t.Context(), &coreauth.Auth{
		ID:       provider + "-cred-1",
		Provider: provider,
		Status:   coreauth.StatusActive,
	})
	if errReg != nil {
		t.Fatalf("register realAuth: %v", errReg)
	}
	staticClientID := "plugin:" + pluginID + ":" + provider + ":executor"
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(realAuth.ID)
		reg.UnregisterClient(staticClientID)
	})

	svc.syncPluginModelRuntime(t.Context())
	if !reg.ClientSupportsModel(realAuth.ID, "static-auth-v1-9433") || !reg.ClientSupportsModel(staticClientID, "static-auth-v1-9433") {
		t.Fatal("expected initial static model on both static client and real credential")
	}

	// Replace models: both the static client and the real credential must switch to v2.
	staticPlugin.setModels([]pluginapi.ModelInfo{{ID: "static-auth-v2-9433"}}, nil)
	resReplace, errReplace := svc.RefreshPluginModels(t.Context(), pluginID)
	if errReplace != nil {
		t.Fatalf("RefreshPluginModels(replace): %v", errReplace)
	}
	if resReplace.RefreshedAuths != 1 || resReplace.RegisteredModels != 1 {
		t.Fatalf("unexpected resReplace: %+v", resReplace)
	}
	if reg.ClientSupportsModel(realAuth.ID, "static-auth-v1-9433") || !reg.ClientSupportsModel(realAuth.ID, "static-auth-v2-9433") {
		t.Fatal("real credential retained stale static model after replace")
	}
	modelsAfterReplace := fetchV1ModelIDs(t, handler)
	if modelsAfterReplace["static-auth-v1-9433"] || !modelsAfterReplace["static-auth-v2-9433"] {
		t.Fatalf("unexpected /v1/models after replace: %v", modelsAfterReplace)
	}

	// Clear models, but cancel deterministically right after the static commit
	// before real credentials are updated, then retry: the retry must still clean
	// up the real credential's stale model.
	staticPlugin.setModels(nil, nil)
	cancelClearCtx, cancelClear := context.WithCancel(t.Context())
	svc.pluginModelRefreshMu.Lock()
	svc.pluginModelRefreshAfterStaticHook = func(id string) {
		if id == pluginID {
			cancelClear()
		}
	}
	svc.pluginModelRefreshMu.Unlock()
	_, errClearCanceled := svc.RefreshPluginModels(cancelClearCtx, pluginID)
	svc.pluginModelRefreshMu.Lock()
	svc.pluginModelRefreshAfterStaticHook = nil
	svc.pluginModelRefreshMu.Unlock()
	if !errors.Is(errClearCanceled, context.Canceled) {
		t.Fatalf("canceled clear err = %v, want context.Canceled", errClearCanceled)
	}
	if !reg.ClientSupportsModel(realAuth.ID, "static-auth-v2-9433") {
		t.Fatal("expected real credential to still hold stale model prior to retry after mid-refresh cancellation")
	}

	// Retry clear: pending static cleanup must reconcile the real credential cleanly.
	resClear, errClear := svc.RefreshPluginModels(t.Context(), pluginID)
	if errClear != nil {
		t.Fatalf("RefreshPluginModels(clear retry): %v", errClear)
	}
	if resClear.RefreshedAuths != 1 || resClear.RegisteredModels != 0 {
		t.Fatalf("unexpected resClear: %+v", resClear)
	}
	if reg.ClientSupportsModel(realAuth.ID, "static-auth-v2-9433") || reg.ClientSupportsModel(staticClientID, "static-auth-v2-9433") {
		t.Fatal("stale static model remained after retrying cleared static plugin")
	}
	modelsAfterClear := fetchV1ModelIDs(t, handler)
	if modelsAfterClear["static-auth-v2-9433"] {
		t.Fatalf("cleared static model still present in /v1/models: %v", modelsAfterClear)
	}
}

func TestRefreshPluginModels_CatalogPluginDoesNotInvokeOtherPluginModelsForAuth(t *testing.T) {
	const (
		catalogID = "cat-shared-9433"
		oauthID   = "oauth-shared-9433"
		provider  = "shared-cat-oauth-prov-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+catalogID+":\n      enabled: true\n    "+oauthID+":\n      enabled: true\n",
	)

	catPlugin := &dynamicCatalogOnlyRegistrar{
		provider: provider,
		models:   []pluginapi.ModelInfo{{ID: "cat-m1-9433"}},
	}
	oauthPlugin := &dynamicRefreshTestPlugin{provider: provider}
	oauthPlugin.setModels(
		[]pluginapi.ModelInfo{{ID: "oauth-m1-9433"}},
		[]pluginapi.ModelInfo{{ID: "oauth-m1-9433"}},
	)

	host.RegisterPluginForTest(catalogID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelRegistrar: catPlugin,
		},
	})
	host.RegisterPluginForTest(oauthID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       oauthPlugin,
			ModelProvider:      oauthPlugin,
			Executor:           oauthPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	auth, errReg := manager.Register(t.Context(), &coreauth.Auth{
		ID:       provider + "-auth-1",
		Provider: provider,
		Status:   coreauth.StatusActive,
	})
	if errReg != nil {
		t.Fatalf("register auth: %v", errReg)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	svc.syncPluginModelRuntime(t.Context())

	oauthAuthCallsBefore := oauthPlugin.authCalls.Load()
	catPlugin.setModels([]pluginapi.ModelInfo{{ID: "cat-m2-9433"}})
	resCat, errCat := svc.RefreshPluginModels(t.Context(), catalogID)
	if errCat != nil {
		t.Fatalf("RefreshPluginModels(catalog): %v", errCat)
	}
	if resCat.RefreshedAuths != 0 {
		t.Fatalf("catalog plugin RefreshedAuths = %d, want 0 when another plugin owns ModelsForAuth", resCat.RefreshedAuths)
	}
	if oauthPlugin.authCalls.Load() != oauthAuthCallsBefore {
		t.Fatalf("refreshing catalog plugin unexpectedly invoked other plugin's ModelsForAuth (%d -> %d)", oauthAuthCallsBefore, oauthPlugin.authCalls.Load())
	}
}

func TestRefreshPluginModels_ExecutorPriorityPreservedAndStaleExecutorUnregistered(t *testing.T) {
	const (
		hiOAuthID       = "hi-oauth-exec-9433"
		loStaticID      = "lo-static-exec-9433"
		sharedProv      = "shared-exec-prov-9433"
		migratorID      = "migrator-static-9433"
		oldProv         = "migrator-old-prov-9433"
		newProv         = "migrator-new-prov-9433"
		emptyMigratorID = "empty-migrator-9433"
		emptyOldProv    = "empty-old-prov-9433"
		emptyNewProv    = "empty-new-prov-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+hiOAuthID+":\n      enabled: true\n    "+loStaticID+":\n      enabled: true\n    "+migratorID+":\n      enabled: true\n    "+emptyMigratorID+":\n      enabled: true\n",
	)

	hiOAuth := &dynamicRefreshTestPlugin{provider: sharedProv}
	hiOAuth.setModels([]pluginapi.ModelInfo{{ID: "hi-oauth-m1-9433"}}, []pluginapi.ModelInfo{{ID: "hi-oauth-m1-9433"}})
	loStatic := &dynamicRefreshTestPlugin{provider: sharedProv}
	loStatic.setModels([]pluginapi.ModelInfo{{ID: "lo-static-m1-9433"}}, nil)
	migrator := &dynamicRefreshTestPlugin{provider: oldProv}
	migrator.setModels([]pluginapi.ModelInfo{{ID: "migrator-v1-9433"}}, nil)
	// emptyMigrator starts with an empty static catalog and registers its initial
	// executor solely via Executor.Identifier().
	emptyMigrator := &dynamicRefreshTestPlugin{provider: emptyOldProv}

	host.RegisterPluginWithPriorityForTest(hiOAuthID, 10, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:          hiOAuth,
			ModelProvider:         hiOAuth,
			Executor:              hiOAuth,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeOAuth,
			ExecutorInputFormats:  []string{"openai"},
			ExecutorOutputFormats: []string{"openai"},
		},
	})
	host.RegisterPluginWithPriorityForTest(loStaticID, 1, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:         loStatic,
			Executor:              loStatic,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
			ExecutorInputFormats:  []string{"openai"},
			ExecutorOutputFormats: []string{"openai"},
		},
	})
	host.RegisterPluginForTest(migratorID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      migrator,
			Executor:           migrator,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})
	host.RegisterPluginForTest(emptyMigratorID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      emptyMigrator,
			Executor:           emptyMigrator,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})

	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient("plugin:" + loStaticID + ":" + sharedProv + ":executor")
		reg.UnregisterClient("plugin:" + migratorID + ":" + oldProv + ":executor")
		reg.UnregisterClient("plugin:" + migratorID + ":" + newProv + ":executor")
		reg.UnregisterClient("plugin:" + emptyMigratorID + ":" + emptyOldProv + ":executor")
		reg.UnregisterClient("plugin:" + emptyMigratorID + ":" + emptyNewProv + ":executor")
	})

	svc.syncPluginModelRuntime(t.Context())

	// Refresh low-priority static plugin: it must not override the high-priority OAuth executor.
	loStatic.setModels([]pluginapi.ModelInfo{{ID: "lo-static-m2-9433"}}, nil)
	if _, errLo := svc.RefreshPluginModels(t.Context(), loStaticID); errLo != nil {
		t.Fatalf("RefreshPluginModels(loStatic): %v", errLo)
	}
	exec, okExec := manager.Executor(sharedProv)
	if !okExec || exec == nil {
		t.Fatalf("expected executor for %s to remain registered", sharedProv)
	}
	if _, errExec := exec.Execute(t.Context(), nil, cliproxyexecutor.Request{Model: "hi-oauth-m1-9433"}, cliproxyexecutor.Options{SourceFormat: "openai"}); errExec != nil {
		t.Fatalf("Execute on %s: %v", sharedProv, errExec)
	}
	if hiOAuth.executeCalls.Load() != 1 || loStatic.executeCalls.Load() != 0 {
		t.Fatalf("executor ownership corrupted: hiCalls=%d loCalls=%d", hiOAuth.executeCalls.Load(), loStatic.executeCalls.Load())
	}
	if reg.ClientSupportsModel("plugin:"+loStaticID+":"+sharedProv+":executor", "lo-static-m2-9433") {
		t.Fatal("low-priority static plugin should not register static models for provider owned by higher-priority OAuth plugin")
	}

	// Migrate static plugin from oldProv to newProv: old executor and static client must be unregistered.
	if _, okOldBefore := manager.Executor(oldProv); !okOldBefore {
		t.Fatalf("expected initial executor for %s", oldProv)
	}
	migrator.setProvider(newProv)
	migrator.setModels([]pluginapi.ModelInfo{{ID: "migrator-v2-9433"}}, nil)
	resMigrate, errMigrate := svc.RefreshPluginModels(t.Context(), migratorID)
	if errMigrate != nil {
		t.Fatalf("RefreshPluginModels(migrator): %v", errMigrate)
	}
	if resMigrate.RegisteredModels != 1 {
		t.Fatalf("migrator RegisteredModels = %d, want 1", resMigrate.RegisteredModels)
	}
	if _, okOldAfter := manager.Executor(oldProv); okOldAfter {
		t.Fatalf("stale executor for %s was not unregistered after provider migration", oldProv)
	}
	if _, okNewAfter := manager.Executor(newProv); !okNewAfter {
		t.Fatalf("new executor for %s was not registered after provider migration", newProv)
	}
	if reg.ClientSupportsModel("plugin:"+migratorID+":"+oldProv+":executor", "migrator-v1-9433") {
		t.Fatal("stale static client remained registered after provider migration")
	}
	if !reg.ClientSupportsModel("plugin:"+migratorID+":"+newProv+":executor", "migrator-v2-9433") {
		t.Fatal("new static client was not registered after provider migration")
	}

	// Migrate an initially-empty static plugin registered via Executor.Identifier()
	// from emptyOldProv to emptyNewProv: emptyOldProv executor must be unregistered.
	if _, okEmptyOldBefore := manager.Executor(emptyOldProv); !okEmptyOldBefore {
		t.Fatalf("expected initial identifier-only executor for %s", emptyOldProv)
	}
	emptyMigrator.setProvider(emptyNewProv)
	emptyMigrator.setModels([]pluginapi.ModelInfo{{ID: "empty-migrator-v1-9433"}}, nil)
	resEmptyMigrate, errEmptyMigrate := svc.RefreshPluginModels(t.Context(), emptyMigratorID)
	if errEmptyMigrate != nil {
		t.Fatalf("RefreshPluginModels(emptyMigrator): %v", errEmptyMigrate)
	}
	if resEmptyMigrate.RegisteredModels != 1 {
		t.Fatalf("emptyMigrator RegisteredModels = %d, want 1", resEmptyMigrate.RegisteredModels)
	}
	if _, okEmptyOldAfter := manager.Executor(emptyOldProv); okEmptyOldAfter {
		t.Fatalf("stale identifier-only executor for %s was not unregistered after migration", emptyOldProv)
	}
	if _, okEmptyNewAfter := manager.Executor(emptyNewProv); !okEmptyNewAfter {
		t.Fatalf("new executor for %s was not registered after migration", emptyNewProv)
	}
}

func TestManagementV8RefreshPluginModels_ModelsForAuthFailureReturnsErrorAndDoesNotCountFailedAuth(t *testing.T) {
	const (
		pluginID = "auth-fail-plugin-9433"
		provider = "auth-fail-prov-9433"
	)

	svc, host, manager, handler, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n",
	)

	var failAuthID atomic.Value
	failAuthID.Store("")
	plugin := &dynamicRefreshTestPlugin{
		provider: provider,
		onForAuthHook: func(_ context.Context, req pluginapi.AuthModelRequest) error {
			if target, _ := failAuthID.Load().(string); target != "" && req.AuthID == target {
				return errors.New("upstream per-auth discovery failed")
			}
			return nil
		},
	}
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "af-v1-9433"}},
		[]pluginapi.ModelInfo{{ID: "af-v1-9433"}},
	)
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	goodAuth, errGood := manager.Register(t.Context(), &coreauth.Auth{ID: provider + "-good", Provider: provider, Status: coreauth.StatusActive})
	if errGood != nil {
		t.Fatalf("register goodAuth: %v", errGood)
	}
	badAuth, errBad := manager.Register(t.Context(), &coreauth.Auth{ID: provider + "-bad", Provider: provider, Status: coreauth.StatusActive})
	if errBad != nil {
		t.Fatalf("register badAuth: %v", errBad)
	}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(goodAuth.ID)
		reg.UnregisterClient(badAuth.ID)
	})

	svc.syncPluginModelRuntime(t.Context())

	// Update models and fail only badAuth during ModelsForAuth.
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "af-v2-9433"}},
		[]pluginapi.ModelInfo{{ID: "af-v2-9433"}},
	)
	failAuthID.Store(badAuth.ID)

	res, errSDK := svc.RefreshPluginModels(t.Context(), pluginID)
	if errSDK == nil {
		t.Fatal("expected RefreshPluginModels to return an error when ModelsForAuth fails")
	}
	if res.RefreshedAuths != 1 || res.RegisteredModels != 1 {
		t.Fatalf("expected only the succeeding auth to be counted (1 auth, 1 model), got %+v", res)
	}
	if !reg.ClientSupportsModel(goodAuth.ID, "af-v2-9433") {
		t.Fatal("expected succeeding auth to have updated model af-v2-9433")
	}
	if !reg.ClientSupportsModel(badAuth.ID, "af-v1-9433") {
		t.Fatal("expected failing auth to retain prior model af-v1-9433")
	}

	// HTTP endpoint must report failure (502) rather than 200 ok.
	rec := doMgmtPost(handler, "/v8/management/plugins/"+pluginID+"/models/refresh", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST /v8/management/plugins/%s/models/refresh status = %d, want %d; body = %s", pluginID, rec.Code, http.StatusBadGateway, rec.Body.String())
	}
}

func TestManagementV8RefreshPluginModels_ReconcileFailureClearsPriorSuccessCount(t *testing.T) {
	const (
		pluginID = "reconcile-fail-plugin-9433"
		provider = "reconcile-fail-prov-9433"
	)

	svc, host, manager, handler, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n",
	)

	var (
		armed   atomic.Bool
		attempt atomic.Int32
	)
	plugin := &dynamicRefreshTestPlugin{
		provider: provider,
		onForAuthRespHook: func(_ context.Context, req pluginapi.AuthModelRequest, resp *pluginapi.ModelResponse) error {
			if !armed.Load() {
				return nil
			}
			callIdx := attempt.Add(1)
			if callIdx == 1 {
				// First pass succeeds and emits an AuthUpdate that advances auth.Generation,
				// triggering the reconciliation pass within RefreshPluginModels.
				resp.AuthUpdate = pluginapi.AuthData{
					Metadata: map[string]any{"reconcile_marker": "bump-gen"},
				}
				return nil
			}
			return errors.New("reconcile pass discovery failed")
		},
	}
	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "rec-v1-9433"}},
		[]pluginapi.ModelInfo{{ID: "rec-v1-9433"}},
	)
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	auth, errAuth := manager.Register(t.Context(), &coreauth.Auth{
		ID:       provider + "-auth-1",
		Provider: provider,
		Status:   coreauth.StatusActive,
	})
	if errAuth != nil {
		t.Fatalf("register auth: %v", errAuth)
	}
	t.Cleanup(func() {
		internalregistry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	svc.syncPluginModelRuntime(t.Context())

	plugin.setModels(
		[]pluginapi.ModelInfo{{ID: "rec-v2-9433"}},
		[]pluginapi.ModelInfo{{ID: "rec-v2-9433"}},
	)
	armed.Store(true)
	res, errSDK := svc.RefreshPluginModels(t.Context(), pluginID)
	if errSDK == nil {
		t.Fatal("expected RefreshPluginModels to fail when reconciliation pass fails")
	}
	if attempt.Load() < 2 {
		t.Fatalf("expected at least 2 ModelsForAuth calls (initial + reconcile), got %d", attempt.Load())
	}
	if res.RefreshedAuths != 0 || res.RegisteredModels != 0 {
		t.Fatalf("reconcile failure must not retain prior pass success counts, got %+v", res)
	}

	// Re-arm and confirm HTTP endpoint also returns 502.
	attempt.Store(0)
	rec := doMgmtPost(handler, "/v8/management/plugins/"+pluginID+"/models/refresh", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST /v8/management/plugins/%s/models/refresh status = %d, want %d; body = %s", pluginID, rec.Code, http.StatusBadGateway, rec.Body.String())
	}
}

func TestRefreshPluginModels_NamedOpenAICompatibilityProviderIsolation(t *testing.T) {
	const (
		pluginID    = "compat-cat-plugin-9433"
		alphaKey    = "openai-compatible-alpha-9433"
		betaKey     = "openai-compatible-beta-9433"
		alphaBaseM  = "alpha-base-9433"
		betaBaseM   = "beta-base-9433"
		alphaPlugV1 = "alpha-plugin-v1-9433"
		alphaPlugV2 = "alpha-plugin-v2-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n"+
			"openai-compatibility:\n"+
			"  - name: alpha-9433\n    base-url: https://alpha.example/v1\n    api-key-entries:\n      - api-key: key-alpha\n    models:\n      - name: "+alphaBaseM+"\n"+
			"  - name: beta-9433\n    base-url: https://beta.example/v1\n    api-key-entries:\n      - api-key: key-beta\n    models:\n      - name: "+betaBaseM+"\n",
	)

	catPlugin := &dynamicCatalogOnlyRegistrar{
		provider: alphaKey,
		models:   []pluginapi.ModelInfo{{ID: alphaPlugV1}},
	}
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelRegistrar: catPlugin,
		},
	})

	authAlpha, errAlpha := manager.Register(t.Context(), &coreauth.Auth{
		ID:       "compat-alpha-auth-1",
		Provider: alphaKey,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"compat_name":  "alpha-9433",
			"provider_key": alphaKey,
			"api_key":      "key-alpha",
		},
	})
	if errAlpha != nil {
		t.Fatalf("register authAlpha: %v", errAlpha)
	}
	authBeta, errBeta := manager.Register(t.Context(), &coreauth.Auth{
		ID:       "compat-beta-auth-1",
		Provider: betaKey,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"compat_name":  "beta-9433",
			"provider_key": betaKey,
			"api_key":      "key-beta",
		},
	})
	if errBeta != nil {
		t.Fatalf("register authBeta: %v", errBeta)
	}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(authAlpha.ID)
		reg.UnregisterClient(authBeta.ID)
	})

	svc.syncPluginModelRuntime(t.Context())
	if !reg.ClientSupportsModel(authAlpha.ID, alphaPlugV1) || !reg.ClientSupportsModel(authBeta.ID, betaBaseM) {
		t.Fatal("expected initial models on named OpenAI compatibility auths")
	}

	catPlugin.setModels([]pluginapi.ModelInfo{{ID: alphaPlugV2}})
	res, errRefresh := svc.RefreshPluginModels(t.Context(), pluginID)
	if errRefresh != nil {
		t.Fatalf("RefreshPluginModels(compat): %v", errRefresh)
	}
	if res.RefreshedAuths != 1 || res.RegisteredModels != 1 {
		t.Fatalf("unexpected compat refresh result: %+v", res)
	}
	if !reg.ClientSupportsModel(authAlpha.ID, alphaPlugV2) || reg.ClientSupportsModel(authAlpha.ID, alphaPlugV1) {
		t.Fatal("named OpenAI compatibility provider authAlpha did not refresh plugin models")
	}
	if !reg.ClientSupportsModel(authBeta.ID, betaBaseM) || reg.ClientSupportsModel(authBeta.ID, alphaPlugV2) {
		t.Fatal("unrelated named OpenAI compatibility provider authBeta was unexpectedly affected")
	}
}

func TestRefreshPluginModels_CanceledRefreshDoesNotOverwriteNewerRefresh(t *testing.T) {
	const (
		pluginID = "cancel-order-plugin-9433"
		provider = "cancel-order-prov-9433"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n",
	)

	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	var callNum atomic.Int32

	plugin := &dynamicRefreshTestPlugin{
		provider: provider,
		onStaticHook: func(ctx context.Context) error {
			if callNum.Add(1) == 1 {
				// Simulate a slow plugin call that returns stale data after its caller canceled.
				firstEntered <- struct{}{}
				<-releaseFirst
			}
			return nil
		},
	}
	plugin.setModels([]pluginapi.ModelInfo{{ID: "stale-v1-9433"}}, []pluginapi.ModelInfo{{ID: "stale-v1-9433"}})
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	auth, errReg := manager.Register(t.Context(), &coreauth.Auth{
		ID:       provider + "-auth-1",
		Provider: provider,
		Status:   coreauth.StatusActive,
	})
	if errReg != nil {
		t.Fatalf("register auth: %v", errReg)
	}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(auth.ID)
	})

	// Initial sync before turning on call-number gating.
	callNum.Store(10)
	svc.syncPluginModelRuntime(t.Context())
	callNum.Store(0)

	queuedCh := make(chan struct{}, 4)
	svc.pluginModelRefreshMu.Lock()
	svc.pluginModelRefreshQueuedHook = func(id string) {
		if id == pluginID {
			queuedCh <- struct{}{}
		}
	}
	svc.pluginModelRefreshMu.Unlock()
	t.Cleanup(func() {
		svc.pluginModelRefreshMu.Lock()
		svc.pluginModelRefreshQueuedHook = nil
		svc.pluginModelRefreshMu.Unlock()
	})

	// Start refresh A (captures stale-v1-9433 on entry) and cancel its sole caller while blocked.
	ctxA, cancelA := context.WithCancel(t.Context())
	errACh := make(chan error, 1)
	go func() {
		_, errCall := svc.RefreshPluginModels(ctxA, pluginID)
		errACh <- errCall
	}()
	<-firstEntered
	cancelA()
	if errA := <-errACh; !errors.Is(errA, context.Canceled) {
		t.Fatalf("canceled refresh A err = %v, want context.Canceled", errA)
	}

	// Start refresh B queued behind A, then cancel B as well before A exits.
	// Canceling B must return immediately AND keep the serialization chain intact
	// so refresh C cannot run concurrently with the still-unwinding A.
	ctxB, cancelB := context.WithCancel(t.Context())
	errBCh := make(chan error, 1)
	go func() {
		_, errCall := svc.RefreshPluginModels(ctxB, pluginID)
		errBCh <- errCall
	}()
	<-queuedCh
	cancelB()
	if errB := <-errBCh; !errors.Is(errB, context.Canceled) {
		t.Fatalf("canceled refresh B err = %v, want context.Canceled", errB)
	}

	// Update plugin models to fresh-v2-9433 and start refresh C while A is still unwinding.
	plugin.setModels([]pluginapi.ModelInfo{{ID: "fresh-v2-9433"}}, []pluginapi.ModelInfo{{ID: "fresh-v2-9433"}})
	type thirdOutcome struct {
		res PluginModelRefreshResult
		err error
	}
	outCCh := make(chan thirdOutcome, 1)
	go func() {
		res, errCall := svc.RefreshPluginModels(t.Context(), pluginID)
		outCCh <- thirdOutcome{res: res, err: errCall}
	}()
	// Deterministically wait until C has queued behind B (and transitively A).
	<-queuedCh
	if gotCalls := callNum.Load(); gotCalls != 1 {
		t.Fatalf("refresh C bypassed canceled predecessor chain while A was still running (static calls = %d, want 1)", gotCalls)
	}

	// Allow stale canceled refresh A (carrying entry-time stale-v1-9433 snapshot) to return.
	// C must serialize after A's complete exit and publish fresh-v2-9433 cleanly.
	close(releaseFirst)
	outC := <-outCCh
	if outC.err != nil {
		t.Fatalf("refresh C err = %v", outC.err)
	}
	if outC.res.RefreshedAuths != 1 || outC.res.RegisteredModels != 1 {
		t.Fatalf("unexpected refresh C result: %+v", outC.res)
	}
	if !reg.ClientSupportsModel(auth.ID, "fresh-v2-9433") || reg.ClientSupportsModel(auth.ID, "stale-v1-9433") {
		t.Fatal("stale canceled refresh overwrote newer refresh result")
	}
}

func TestSDKPluginHostPluginStatus(t *testing.T) {
	host := sdkpluginhost.New()
	registered, fused := host.PluginStatus("missing-plugin")
	if registered || fused {
		t.Fatalf("PluginStatus(missing) = (%v, %v), want (false, false)", registered, fused)
	}
}

func TestRefreshPluginModels_CrossPluginStaticPriorityReArbitration(t *testing.T) {
	const (
		lowID       = "a-low-static-9451"
		highID      = "z-high-static-9451"
		lowProv     = "low-static-prov-9451"
		highProv    = "high-static-prov-9451"
		sharedModel = "shared-model-9451"
		lowOnly     = "low-only-model-9451"
	)

	svc, host, manager, handler, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+lowID+":\n      enabled: true\n    "+highID+":\n      enabled: true\n",
	)

	lowPlugin := &dynamicRefreshTestPlugin{provider: lowProv}
	lowPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)
	highPlugin := &dynamicRefreshTestPlugin{provider: highProv}
	highPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)

	host.RegisterPluginWithPriorityForTest(lowID, 10, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:         lowPlugin,
			Executor:              lowPlugin,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
			ExecutorInputFormats:  []string{"openai"},
			ExecutorOutputFormats: []string{"openai"},
		},
	})
	host.RegisterPluginWithPriorityForTest(highID, 20, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:         highPlugin,
			Executor:              highPlugin,
			ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
			ExecutorInputFormats:  []string{"openai"},
			ExecutorOutputFormats: []string{"openai"},
		},
	})

	lowAuth, errLowAuth := manager.Register(t.Context(), &coreauth.Auth{
		ID:       lowProv + "-cred-1",
		Provider: lowProv,
		Status:   coreauth.StatusActive,
	})
	if errLowAuth != nil {
		t.Fatalf("register lowAuth: %v", errLowAuth)
	}
	highAuth, errHighAuth := manager.Register(t.Context(), &coreauth.Auth{
		ID:       highProv + "-cred-1",
		Provider: highProv,
		Status:   coreauth.StatusActive,
	})
	if errHighAuth != nil {
		t.Fatalf("register highAuth: %v", errHighAuth)
	}

	lowStaticClient := "plugin:" + lowID + ":" + lowProv + ":executor"
	highStaticClient := "plugin:" + highID + ":" + highProv + ":executor"
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(lowAuth.ID)
		reg.UnregisterClient(highAuth.ID)
		reg.UnregisterClient(lowStaticClient)
		reg.UnregisterClient(highStaticClient)
	})

	svc.syncPluginModelRuntime(t.Context())

	// Startup: z-high owns shared-model and shadows a-low.
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{highProv}) {
		t.Fatalf("initial providers for %s = %v, want [%s]", sharedModel, got, highProv)
	}
	if _, okLowExec := manager.Executor(lowProv); okLowExec {
		t.Fatal("low-priority static executor should be shadowed at startup")
	}
	if reg.ClientSupportsModel(lowAuth.ID, sharedModel) {
		t.Fatal("lowAuth should not support shadowed model at startup")
	}

	// Scenario 1: z-high removes shared-model and refreshes via HTTP management endpoint.
	// a-low must immediately reclaim shared-model without invoking a-low.
	lowStaticCallsBefore := lowPlugin.staticCalls.Load()
	highPlugin.setModels(nil, nil)
	recDrop := doMgmtPost(handler, "/v8/management/plugins/"+highID+"/models/refresh", "")
	if recDrop.Code != http.StatusOK {
		t.Fatalf("POST refresh z-high drop status = %d, want 200; body = %s", recDrop.Code, recDrop.Body.String())
	}
	var dropResp struct {
		Status           string `json:"status"`
		PluginID         string `json:"plugin_id"`
		RefreshedAuths   int    `json:"refreshed_auths"`
		RegisteredModels int    `json:"registered_models"`
	}
	if errUnmarshal := json.Unmarshal(recDrop.Body.Bytes(), &dropResp); errUnmarshal != nil {
		t.Fatalf("unmarshal dropResp: %v", errUnmarshal)
	}
	if dropResp.Status != "ok" || dropResp.PluginID != highID || dropResp.RefreshedAuths != 1 || dropResp.RegisteredModels != 0 {
		t.Fatalf("unexpected dropResp (must not count peer auths/models): %+v", dropResp)
	}
	if lowPlugin.staticCalls.Load() != lowStaticCallsBefore {
		t.Fatalf("refreshing z-high unexpectedly invoked a-low StaticModels")
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{lowProv}) {
		t.Fatalf("after z-high drop, providers for %s = %v, want [%s]", sharedModel, got, lowProv)
	}
	if _, okLowExec := manager.Executor(lowProv); !okLowExec {
		t.Fatal("low-priority static executor was not promoted after z-high dropped shared-model")
	}
	if !reg.ClientSupportsModel(lowStaticClient, sharedModel) || !reg.ClientSupportsModel(lowAuth.ID, sharedModel) {
		t.Fatal("low-priority static client and credential did not reclaim shared-model")
	}
	if reg.ClientSupportsModel(highStaticClient, sharedModel) || reg.ClientSupportsModel(highAuth.ID, sharedModel) {
		t.Fatal("high-priority static client or credential still held removed shared-model")
	}
	if selected, errPick := manager.SelectAuth(t.Context(), lowProv, sharedModel, cliproxyexecutor.Options{}); errPick != nil || selected == nil || selected.ID != lowAuth.ID {
		t.Fatalf("SelectAuth(%s, %s) = (%v, %v), want %s", lowProv, sharedModel, selected, errPick, lowAuth.ID)
	}

	// Scenario 3 (full shadow): z-high re-adds shared-model and refreshes; a-low must be revoked.
	lowStaticCallsBefore = lowPlugin.staticCalls.Load()
	highPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)
	resReclaim, errReclaim := svc.RefreshPluginModels(t.Context(), highID)
	if errReclaim != nil {
		t.Fatalf("RefreshPluginModels(z-high reclaim): %v", errReclaim)
	}
	if resReclaim.RefreshedAuths != 1 || resReclaim.RegisteredModels != 1 {
		t.Fatalf("unexpected resReclaim: %+v", resReclaim)
	}
	if lowPlugin.staticCalls.Load() != lowStaticCallsBefore {
		t.Fatalf("refreshing z-high unexpectedly invoked a-low StaticModels during reclaim")
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{highProv}) {
		t.Fatalf("after z-high reclaim, providers for %s = %v, want [%s]", sharedModel, got, highProv)
	}
	if _, okLowExec := manager.Executor(lowProv); okLowExec {
		t.Fatal("stale low-priority executor remained registered after z-high reclaimed shared-model")
	}
	if reg.ClientSupportsModel(lowStaticClient, sharedModel) || reg.ClientSupportsModel(lowAuth.ID, sharedModel) {
		t.Fatal("stale low-priority static client or credential remained registered after z-high reclaimed shared-model")
	}

	// Scenario 3 (partial overlap): a-low has [sharedModel, lowOnly] and serves both after z-high drops;
	// then z-high re-adds sharedModel and refreshes, trimming only sharedModel from a-low while keeping lowOnly.
	highPlugin.setModels(nil, nil)
	if _, errDrop2 := svc.RefreshPluginModels(t.Context(), highID); errDrop2 != nil {
		t.Fatalf("RefreshPluginModels(z-high drop2): %v", errDrop2)
	}
	lowPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}, {ID: lowOnly}}, nil)
	resLow, errLow := svc.RefreshPluginModels(t.Context(), lowID)
	if errLow != nil {
		t.Fatalf("RefreshPluginModels(a-low partial): %v", errLow)
	}
	if resLow.RegisteredModels != 2 {
		t.Fatalf("a-low RegisteredModels while z-high empty = %d, want 2", resLow.RegisteredModels)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{lowProv}) {
		t.Fatalf("providers for %s before partial reclaim = %v, want [%s]", sharedModel, got, lowProv)
	}

	// Cancel deterministically right after static commit when z-high re-adds sharedModel,
	// then retry via RefreshPluginModels to verify pending peer static-append reconciliation
	// still cleans up lowAuth cleanly. Calling refreshPluginModelsOnce directly avoids any
	// goroutine scheduling race between caller context cancellation and singleflight forwarding.
	highPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)
	cancelCtx, cancelAfterStatic := context.WithCancel(t.Context())
	svc.pluginModelRefreshMu.Lock()
	svc.pluginModelRefreshAfterStaticHook = func(id string) {
		if id == highID {
			cancelAfterStatic()
		}
	}
	svc.pluginModelRefreshMu.Unlock()
	_, errCanceledReclaim := svc.refreshPluginModelsOnce(cancelCtx, highID)
	svc.pluginModelRefreshMu.Lock()
	svc.pluginModelRefreshAfterStaticHook = nil
	svc.pluginModelRefreshMu.Unlock()
	if !errors.Is(errCanceledReclaim, context.Canceled) {
		t.Fatalf("canceled reclaim err = %v, want context.Canceled", errCanceledReclaim)
	}
	if !reg.ClientSupportsModel(lowAuth.ID, sharedModel) {
		t.Fatal("expected lowAuth to still hold stale shared-model before retry")
	}

	resPartialReclaim, errPartialReclaim := svc.RefreshPluginModels(t.Context(), highID)
	if errPartialReclaim != nil {
		t.Fatalf("RefreshPluginModels(z-high partial reclaim retry): %v", errPartialReclaim)
	}
	if resPartialReclaim.RefreshedAuths != 1 || resPartialReclaim.RegisteredModels != 1 {
		t.Fatalf("unexpected resPartialReclaim: %+v", resPartialReclaim)
	}
	if _, okLowExec := manager.Executor(lowProv); !okLowExec {
		t.Fatal("low-priority executor should remain registered for non-overlapping lowOnly")
	}
	if got := sdkhandlers.RegisteredModelProviders(lowOnly, lowOnly); !slices.Equal(got, []string{lowProv}) {
		t.Fatalf("providers for %s = %v, want [%s]", lowOnly, got, lowProv)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{highProv}) {
		t.Fatalf("providers for %s = %v, want [%s]", sharedModel, got, highProv)
	}
	if reg.ClientSupportsModel(lowStaticClient, sharedModel) || reg.ClientSupportsModel(lowAuth.ID, sharedModel) {
		t.Fatal("a-low static client or credential retained shadowed shared-model after partial reclaim")
	}
	if !reg.ClientSupportsModel(lowStaticClient, lowOnly) || !reg.ClientSupportsModel(lowAuth.ID, lowOnly) {
		t.Fatal("a-low static client or credential lost non-overlapping lowOnly after partial reclaim")
	}
}

func TestRefreshEnabledPluginModels_LexicographicallyEarlierLowerPriorityRecoversSharedModel(t *testing.T) {
	const (
		lowID       = "a-low-full-9451"
		highID      = "z-high-full-9451"
		lowProv     = "a-low-full-prov-9451"
		highProv    = "z-high-full-prov-9451"
		sharedModel = "shared-full-model-9451"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+lowID+":\n      enabled: true\n    "+highID+":\n      enabled: true\n",
	)

	lowPlugin := &dynamicRefreshTestPlugin{provider: lowProv}
	lowPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)
	highPlugin := &dynamicRefreshTestPlugin{provider: highProv}
	highPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)

	host.RegisterPluginWithPriorityForTest(lowID, 10, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      lowPlugin,
			Executor:           lowPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})
	host.RegisterPluginWithPriorityForTest(highID, 20, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      highPlugin,
			Executor:           highPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})

	lowStaticClient := "plugin:" + lowID + ":" + lowProv + ":executor"
	highStaticClient := "plugin:" + highID + ":" + highProv + ":executor"
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(lowStaticClient)
		reg.UnregisterClient(highStaticClient)
	})

	svc.syncPluginModelRuntime(t.Context())
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{highProv}) {
		t.Fatalf("initial providers for %s = %v, want [%s]", sharedModel, got, highProv)
	}

	// Scenario 2: z-high removes shared-model; full RefreshEnabledPluginModels must refresh
	// in priority order and recover shared-model under a-low even though "a-low" < "z-high".
	highPlugin.setModels(nil, nil)
	results, errAll := svc.RefreshEnabledPluginModels(t.Context())
	if errAll != nil {
		t.Fatalf("RefreshEnabledPluginModels(drop): %v", errAll)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2: %+v", len(results), results)
	}
	if results[0].PluginID != highID || results[0].RegisteredModels != 0 {
		t.Fatalf("results[0] = %+v, want {PluginID:%s RegisteredModels:0}", results[0], highID)
	}
	if results[1].PluginID != lowID || results[1].RegisteredModels != 1 {
		t.Fatalf("results[1] = %+v, want {PluginID:%s RegisteredModels:1}", results[1], lowID)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{lowProv}) {
		t.Fatalf("after full refresh drop, providers for %s = %v, want [%s]", sharedModel, got, lowProv)
	}
	if _, okLowExec := manager.Executor(lowProv); !okLowExec {
		t.Fatal("low-priority executor was not registered after full refresh")
	}

	// Full refresh when z-high re-adds shared-model revokes a-low and reports accurate counts.
	highPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)
	resultsReAdd, errReAdd := svc.RefreshEnabledPluginModels(t.Context())
	if errReAdd != nil {
		t.Fatalf("RefreshEnabledPluginModels(re-add): %v", errReAdd)
	}
	if len(resultsReAdd) != 2 ||
		resultsReAdd[0].PluginID != highID || resultsReAdd[0].RegisteredModels != 1 ||
		resultsReAdd[1].PluginID != lowID || resultsReAdd[1].RegisteredModels != 0 {
		t.Fatalf("unexpected resultsReAdd: %+v", resultsReAdd)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{highProv}) {
		t.Fatalf("after full refresh re-add, providers for %s = %v, want [%s]", sharedModel, got, highProv)
	}
	if _, okLowExec := manager.Executor(lowProv); okLowExec {
		t.Fatal("low-priority executor was not unregistered after full refresh re-add")
	}

	// Even manual reverse-order single-plugin refreshes (a-low then z-high) recover shared-model.
	highPlugin.setModels(nil, nil)
	if _, errLowFirst := svc.RefreshPluginModels(t.Context(), lowID); errLowFirst != nil {
		t.Fatalf("RefreshPluginModels(a-low first): %v", errLowFirst)
	}
	if _, errHighSecond := svc.RefreshPluginModels(t.Context(), highID); errHighSecond != nil {
		t.Fatalf("RefreshPluginModels(z-high second): %v", errHighSecond)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{lowProv}) {
		t.Fatalf("after manual reverse-order refresh, providers for %s = %v, want [%s]", sharedModel, got, lowProv)
	}
}

func TestRefreshPluginModels_ConcurrentOverlappingStaticRefreshMaintainsPriority(t *testing.T) {
	const (
		lowID       = "a-low-race-9451"
		highID      = "z-high-race-9451"
		lowProv     = "a-low-race-prov-9451"
		highProv    = "z-high-race-prov-9451"
		sharedModel = "shared-race-model-9451"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+lowID+":\n      enabled: true\n    "+highID+":\n      enabled: true\n",
	)

	lowPlugin := &dynamicRefreshTestPlugin{provider: lowProv}
	lowPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)
	highPlugin := &dynamicRefreshTestPlugin{provider: highProv}
	highPlugin.setModels([]pluginapi.ModelInfo{{ID: sharedModel}}, nil)

	host.RegisterPluginWithPriorityForTest(lowID, 10, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      lowPlugin,
			Executor:           lowPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})
	host.RegisterPluginWithPriorityForTest(highID, 20, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      highPlugin,
			Executor:           highPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})

	lowStaticClient := "plugin:" + lowID + ":" + lowProv + ":executor"
	highStaticClient := "plugin:" + highID + ":" + highProv + ":executor"
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(lowStaticClient)
		reg.UnregisterClient(highStaticClient)
	})

	svc.syncPluginModelRuntime(t.Context())

	// Concurrently refresh both plugins while z-high drops shared-model.
	highPlugin.setModels(nil, nil)
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errCall := svc.RefreshPluginModels(t.Context(), lowID)
		errCh <- errCall
	}()
	go func() {
		defer wg.Done()
		_, errCall := svc.RefreshPluginModels(t.Context(), highID)
		errCh <- errCall
	}()
	wg.Wait()
	close(errCh)
	for errCall := range errCh {
		if errCall != nil {
			t.Fatalf("concurrent RefreshPluginModels error: %v", errCall)
		}
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedModel, sharedModel); !slices.Equal(got, []string{lowProv}) {
		t.Fatalf("after concurrent drop, providers for %s = %v, want [%s]", sharedModel, got, lowProv)
	}
	if _, okLowExec := manager.Executor(lowProv); !okLowExec {
		t.Fatal("low-priority executor missing after concurrent drop")
	}
}

func TestRefreshPluginModels_NativeProviderCredentialReArbitratesCompetingStaticPlugin(t *testing.T) {
	const (
		nativeProv       = "claude"
		staticExtID      = "native-static-ext-9451"
		catalogExtID     = "native-catalog-ext-9451"
		fallbackID       = "fallback-static-9451"
		fallbackProv     = "fallback-static-prov-9451"
		sharedStaticMod  = "native-ext-shared-static-9451"
		sharedCatalogMod = "native-ext-shared-catalog-9451"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+staticExtID+":\n      enabled: true\n    "+catalogExtID+":\n      enabled: true\n    "+fallbackID+":\n      enabled: true\n",
	)

	staticExt := &dynamicRefreshTestPlugin{provider: nativeProv}
	staticExt.setModels([]pluginapi.ModelInfo{{ID: sharedStaticMod}}, nil)
	catalogExt := &dynamicCatalogOnlyRegistrar{
		provider: nativeProv,
		models:   []pluginapi.ModelInfo{{ID: sharedCatalogMod}},
	}
	fallbackPlugin := &dynamicRefreshTestPlugin{provider: fallbackProv}
	fallbackPlugin.setModels([]pluginapi.ModelInfo{
		{ID: sharedStaticMod},
		{ID: sharedCatalogMod},
	}, nil)

	host.RegisterPluginWithPriorityForTest(staticExtID, 30, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      staticExt,
			Executor:           staticExt,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})
	host.RegisterPluginWithPriorityForTest(catalogExtID, 25, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelRegistrar: catalogExt,
		},
	})
	host.RegisterPluginWithPriorityForTest(fallbackID, 10, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      fallbackPlugin,
			Executor:           fallbackPlugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})

	nativeAuth, errNative := manager.Register(t.Context(), &coreauth.Auth{
		ID:       "claude-native-auth-9451",
		Provider: nativeProv,
		Status:   coreauth.StatusActive,
	})
	if errNative != nil {
		t.Fatalf("register nativeAuth: %v", errNative)
	}
	fallbackAuth, errFallback := manager.Register(t.Context(), &coreauth.Auth{
		ID:       fallbackProv + "-cred-1",
		Provider: fallbackProv,
		Status:   coreauth.StatusActive,
	})
	if errFallback != nil {
		t.Fatalf("register fallbackAuth: %v", errFallback)
	}

	fallbackStaticClient := "plugin:" + fallbackID + ":" + fallbackProv + ":executor"
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(nativeAuth.ID)
		reg.UnregisterClient(fallbackAuth.ID)
		reg.UnregisterClient(fallbackStaticClient)
	})

	// First sync populates nativeAuth with the appended models from staticExt/catalogExt;
	// second sync establishes the steady state where RegisterExecutors observes those
	// native credential models in the registry and shadows fallbackPlugin.
	svc.syncPluginModelRuntime(t.Context())
	svc.syncPluginModelRuntime(t.Context())

	// Startup: nativeAuth publishes both appended models, shadowing fallbackPlugin.
	if got := sdkhandlers.RegisteredModelProviders(sharedStaticMod, sharedStaticMod); !slices.Equal(got, []string{nativeProv}) {
		t.Fatalf("initial providers for %s = %v, want [%s]", sharedStaticMod, got, nativeProv)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedCatalogMod, sharedCatalogMod); !slices.Equal(got, []string{nativeProv}) {
		t.Fatalf("initial providers for %s = %v, want [%s]", sharedCatalogMod, got, nativeProv)
	}
	if _, okFallbackExec := manager.Executor(fallbackProv); okFallbackExec {
		t.Fatal("fallback executor should be shadowed at startup")
	}
	if reg.ClientSupportsModel(fallbackAuth.ID, sharedStaticMod) || reg.ClientSupportsModel(fallbackAuth.ID, sharedCatalogMod) {
		t.Fatal("fallbackAuth should not support models shadowed by native credentials at startup")
	}

	// 1. Static-executor plugin attached to native provider removes sharedStaticMod.
	// After nativeAuth drops sharedStaticMod, post-auth re-arbitration must immediately promote fallback.
	fallbackCallsBefore := fallbackPlugin.staticCalls.Load()
	staticExt.setModels(nil, nil)
	resDropStatic, errDropStatic := svc.RefreshPluginModels(t.Context(), staticExtID)
	if errDropStatic != nil {
		t.Fatalf("RefreshPluginModels(staticExt drop): %v", errDropStatic)
	}
	if resDropStatic.RefreshedAuths != 1 || resDropStatic.RegisteredModels != 0 {
		t.Fatalf("unexpected resDropStatic (must not count peer auths): %+v", resDropStatic)
	}
	if fallbackPlugin.staticCalls.Load() != fallbackCallsBefore {
		t.Fatal("refreshing staticExt unexpectedly invoked fallbackPlugin StaticModels")
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedStaticMod, sharedStaticMod); !slices.Equal(got, []string{fallbackProv}) {
		t.Fatalf("after staticExt drop, providers for %s = %v, want [%s]", sharedStaticMod, got, fallbackProv)
	}
	if _, okFallbackExec := manager.Executor(fallbackProv); !okFallbackExec {
		t.Fatal("fallback executor was not promoted after native credential dropped sharedStaticMod")
	}
	if !reg.ClientSupportsModel(fallbackStaticClient, sharedStaticMod) || !reg.ClientSupportsModel(fallbackAuth.ID, sharedStaticMod) {
		t.Fatal("fallback static client and credential did not reclaim sharedStaticMod")
	}

	// 2. Catalog-only plugin attached to native provider removes sharedCatalogMod.
	// After nativeAuth drops sharedCatalogMod, fallback must reclaim sharedCatalogMod too.
	catalogExt.setModels(nil)
	if _, errDropCat := svc.RefreshPluginModels(t.Context(), catalogExtID); errDropCat != nil {
		t.Fatalf("RefreshPluginModels(catalogExt drop): %v", errDropCat)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedCatalogMod, sharedCatalogMod); !slices.Equal(got, []string{fallbackProv}) {
		t.Fatalf("after catalogExt drop, providers for %s = %v, want [%s]", sharedCatalogMod, got, fallbackProv)
	}
	if !reg.ClientSupportsModel(fallbackStaticClient, sharedCatalogMod) || !reg.ClientSupportsModel(fallbackAuth.ID, sharedCatalogMod) {
		t.Fatal("fallback static client and credential did not reclaim sharedCatalogMod")
	}

	// 3. Static-executor plugin attached to native provider re-adds sharedStaticMod.
	// After nativeAuth republishes sharedStaticMod, fallback must yield sharedStaticMod while keeping sharedCatalogMod.
	staticExt.setModels([]pluginapi.ModelInfo{{ID: sharedStaticMod}}, nil)
	if _, errReAddStatic := svc.RefreshPluginModels(t.Context(), staticExtID); errReAddStatic != nil {
		t.Fatalf("RefreshPluginModels(staticExt re-add): %v", errReAddStatic)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedStaticMod, sharedStaticMod); !slices.Equal(got, []string{nativeProv}) {
		t.Fatalf("after staticExt re-add, providers for %s = %v, want [%s]", sharedStaticMod, got, nativeProv)
	}
	if reg.ClientSupportsModel(fallbackStaticClient, sharedStaticMod) || reg.ClientSupportsModel(fallbackAuth.ID, sharedStaticMod) {
		t.Fatal("fallback static client or credential retained sharedStaticMod after native credential reclaimed it")
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedCatalogMod, sharedCatalogMod); !slices.Equal(got, []string{fallbackProv}) {
		t.Fatalf("sharedCatalogMod should remain on fallbackProv, got %v", got)
	}

	// 4. Catalog-only plugin re-adds sharedCatalogMod.
	// After nativeAuth republishes sharedCatalogMod, fallback has no remaining models and must be unregistered.
	catalogExt.setModels([]pluginapi.ModelInfo{{ID: sharedCatalogMod}})
	if _, errReAddCat := svc.RefreshPluginModels(t.Context(), catalogExtID); errReAddCat != nil {
		t.Fatalf("RefreshPluginModels(catalogExt re-add): %v", errReAddCat)
	}
	if got := sdkhandlers.RegisteredModelProviders(sharedCatalogMod, sharedCatalogMod); !slices.Equal(got, []string{nativeProv}) {
		t.Fatalf("after catalogExt re-add, providers for %s = %v, want [%s]", sharedCatalogMod, got, nativeProv)
	}
	if _, okFallbackExec := manager.Executor(fallbackProv); okFallbackExec {
		t.Fatal("fallback executor should be unregistered after native credentials reclaim all shared models")
	}
	if reg.ClientSupportsModel(fallbackStaticClient, sharedCatalogMod) || reg.ClientSupportsModel(fallbackAuth.ID, sharedCatalogMod) {
		t.Fatal("fallback static client or credential retained sharedCatalogMod after native credential reclaimed it")
	}
}

func TestRefreshPluginModels_MigrateFromNativeToPrefixedNonNativeCountsAllModels(t *testing.T) {
	const (
		nativeProv = "claude"
		customProv = "migrated-custom-prov-9451"
		pluginID   = "native-to-custom-migrator-9451"
		sharedMod  = "migrated-shared-model-9451"
	)

	svc, host, manager, _, _ := newRefreshTestServiceAndHandler(t,
		"plugins:\n  enabled: true\n  configs:\n    "+pluginID+":\n      enabled: true\n",
	)

	migrator := &dynamicRefreshTestPlugin{provider: nativeProv}
	migrator.setModels([]pluginapi.ModelInfo{{ID: sharedMod}}, nil)
	host.RegisterPluginWithPriorityForTest(pluginID, 20, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider:      migrator,
			Executor:           migrator,
			ExecutorModelScope: pluginapi.ExecutorModelScopeStatic,
		},
	})

	nativeAuth, errNative := manager.Register(t.Context(), &coreauth.Auth{
		ID:       "claude-migrate-auth-9451",
		Provider: nativeProv,
		Status:   coreauth.StatusActive,
	})
	if errNative != nil {
		t.Fatalf("register nativeAuth: %v", errNative)
	}
	customStaticClient := "plugin:" + pluginID + ":" + customProv + ":executor"
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		reg.UnregisterClient(nativeAuth.ID)
		reg.UnregisterClient(customStaticClient)
	})

	svc.syncPluginModelRuntime(t.Context())
	if !reg.ClientSupportsModel(nativeAuth.ID, sharedMod) {
		t.Fatalf("expected nativeAuth to publish %s before migration", sharedMod)
	}

	// Register the custom provider credential after initial sync so syncPluginModelRuntime
	// does not pre-bind a fallback native OpenAI-compat executor for customProv.
	customAuth, errCustom := manager.Register(t.Context(), &coreauth.Auth{
		ID:       "custom-migrate-auth-9451",
		Provider: customProv,
		Prefix:   "team",
		Status:   coreauth.StatusActive,
	})
	if errCustom != nil {
		t.Fatalf("register customAuth: %v", errCustom)
	}
	t.Cleanup(func() {
		reg.UnregisterClient(customAuth.ID)
	})

	// Migrate the plugin's static model from native provider "claude" to non-native customProv
	// with a prefixed credential. Phase 1 sees stale nativeAuth holding sharedMod, Phase 2 drops
	// sharedMod from nativeAuth, and post-auth re-arbitration promotes customProv and updates
	// both StaticClientIDs and StaticAppendModelIDs so both sharedMod and team/sharedMod count.
	migrator.setProvider(customProv)
	resMigrate, errMigrate := svc.RefreshPluginModels(t.Context(), pluginID)
	if errMigrate != nil {
		t.Fatalf("RefreshPluginModels(migrate): %v", errMigrate)
	}
	if resMigrate.RefreshedAuths != 2 {
		t.Fatalf("RefreshedAuths = %d, want 2 (nativeAuth cleanup + customAuth sync)", resMigrate.RefreshedAuths)
	}
	if resMigrate.RegisteredModels != 2 {
		t.Fatalf("RegisteredModels = %d, want 2 (%s and team/%s)", resMigrate.RegisteredModels, sharedMod, sharedMod)
	}
	if reg.ClientSupportsModel(nativeAuth.ID, sharedMod) {
		t.Fatalf("nativeAuth still supports %s after migration", sharedMod)
	}
	if _, okCustomExec := manager.Executor(customProv); !okCustomExec {
		t.Fatalf("custom executor %s was not registered after migration", customProv)
	}
	if !reg.ClientSupportsModel(customStaticClient, sharedMod) {
		t.Fatalf("custom static client %s missing migrated model %s; models=%#v", customStaticClient, sharedMod, reg.GetModelsForClient(customStaticClient))
	}
	if !reg.ClientSupportsModel(customAuth.ID, "team/"+sharedMod) {
		t.Fatalf("prefixed credential %s missing migrated model team/%s; models=%#v", customAuth.ID, sharedMod, reg.GetModelsForClient(customAuth.ID))
	}
}

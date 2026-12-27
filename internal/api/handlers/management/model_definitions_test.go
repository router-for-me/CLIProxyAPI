package management

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type staticPluginModelProvider struct {
	provider string
	models   []pluginapi.ModelInfo
}

func (p staticPluginModelProvider) StaticModels(context.Context, pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{
		Provider: p.provider,
		Models:   p.models,
	}, nil
}

func (p staticPluginModelProvider) ModelsForAuth(context.Context, pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{}, nil
}

func invokeGetStaticModelDefinitions(t *testing.T, h *Handler, channel string) (*httptest.ResponseRecorder, struct {
	Channel string               `json:"channel"`
	Error   string               `json:"error"`
	Models  []registry.ModelInfo `json:"models"`
}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{{Key: "channel", Value: channel}}
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/"+channel, nil)
	h.GetStaticModelDefinitions(ctx)

	var body struct {
		Channel string               `json:"channel"`
		Error   string               `json:"error"`
		Models  []registry.ModelInfo `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &body); errUnmarshal != nil {
		t.Fatalf("unmarshal response body %q: %v", rec.Body.String(), errUnmarshal)
	}
	return rec, body
}

func TestGetStaticModelDefinitions_BuiltInChannel(t *testing.T) {
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)

	rec, body := invokeGetStaticModelDefinitions(t, h, "claude")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if body.Channel != "claude" {
		t.Fatalf("channel = %q, want %q", body.Channel, "claude")
	}
	if len(body.Models) == 0 {
		t.Fatal("expected non-empty models for built-in channel claude")
	}
}

func TestGetStaticModelDefinitions_FallsBackToPluginStaticModels(t *testing.T) {
	const provider = "workbuddy"
	reg := registry.GetGlobalRegistry()
	clientID := "workbuddy-cred-1.json"
	reg.RegisterClient(clientID, provider, []*registry.ModelInfo{
		{ID: "workbuddy-from-registry", DisplayName: "WorkBuddy Registry"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(clientID)
	})

	host := pluginhost.New()
	pluginID := "workbuddy-plugin"
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider: staticPluginModelProvider{
				provider: provider,
				models: []pluginapi.ModelInfo{
					{ID: "workbuddy-pro", DisplayName: "WorkBuddy Pro"},
					{ID: "workbuddy-lite", DisplayName: "WorkBuddy Lite"},
				},
			},
		},
	})
	host.RegisterModels(t.Context(), reg)
	host.RegisterExecutors(coreauth.NewManager(nil, nil, nil), reg)

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	h.SetPluginHost(host)

	rec, body := invokeGetStaticModelDefinitions(t, h, "WorkBuddy")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if body.Channel != provider {
		t.Fatalf("channel = %q, want %q", body.Channel, provider)
	}
	if len(body.Models) != 2 || body.Models[0].ID != "workbuddy-pro" || body.Models[1].ID != "workbuddy-lite" {
		t.Fatalf("models = %#v, want [workbuddy-pro workbuddy-lite]", body.Models)
	}
}

func TestGetStaticModelDefinitions_FallsBackToRegistryModelsForPerAuthPlugin(t *testing.T) {
	const provider = "qoderwork"
	reg := registry.GetGlobalRegistry()
	clientID := "qoderwork-cred-1.json"
	reg.RegisterClient(clientID, provider, []*registry.ModelInfo{
		{ID: "qwen3.8-plus-QoderWork", DisplayName: "Qwen 3.8 Plus"},
		{ID: "qwen3.8-flash-QoderWork", DisplayName: "Qwen 3.8 Flash"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(clientID)
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	h.SetPluginHost(pluginhost.New())

	rec, body := invokeGetStaticModelDefinitions(t, h, "QoderWork")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if body.Channel != provider {
		t.Fatalf("channel = %q, want %q", body.Channel, provider)
	}
	if len(body.Models) != 2 || body.Models[0].ID != "qwen3.8-flash-QoderWork" || body.Models[1].ID != "qwen3.8-plus-QoderWork" {
		t.Fatalf("models = %#v, want [qwen3.8-flash-QoderWork qwen3.8-plus-QoderWork]", body.Models)
	}
}

func TestGetStaticModelDefinitions_RejectsUnknownChannel(t *testing.T) {
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	h.SetPluginHost(pluginhost.New())

	rec, body := invokeGetStaticModelDefinitions(t, h, "nonexistent-provider")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if body.Error != "unknown channel" || body.Channel != "nonexistent-provider" {
		t.Fatalf("body = %#v, want unknown channel error for nonexistent-provider", body)
	}
}

func TestRefreshModelDefinitions_UpdatesCatalogAndReportsChangedProviders(t *testing.T) {
	modelsDir := filepath.Join("..", "..", "..", "registry", "models")
	baseModels, err := os.ReadFile(filepath.Join(modelsDir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	baseCodex, err := os.ReadFile(filepath.Join(modelsDir, "codex_client_models.json"))
	if err != nil {
		t.Fatal(err)
	}
	baseDevin, err := os.ReadFile(filepath.Join(modelsDir, "devin_models.json"))
	if err != nil {
		t.Fatal(err)
	}

	var rawCatalog map[string]json.RawMessage
	if err := json.Unmarshal(baseModels, &rawCatalog); err != nil {
		t.Fatal(err)
	}
	var claudeModels []registry.ModelInfo
	if err := json.Unmarshal(rawCatalog["claude"], &claudeModels); err != nil {
		t.Fatal(err)
	}
	claudeModels = append(claudeModels, registry.ModelInfo{
		ID:          "claude-mgmt-refresh-7039",
		DisplayName: "Claude Mgmt Refresh 7039",
	})
	updatedClaude, err := json.Marshal(claudeModels)
	if err != nil {
		t.Fatal(err)
	}
	rawCatalog["claude"] = updatedClaude
	updatedModelsJSON, err := json.Marshal(rawCatalog)
	if err != nil {
		t.Fatal(err)
	}

	var generalPayload atomic.Value
	generalPayload.Store(updatedModelsJSON)
	generalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(generalPayload.Load().([]byte))
	}))
	t.Cleanup(generalSrv.Close)

	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(baseCodex)
	}))
	t.Cleanup(codexSrv.Close)

	devinSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(baseDevin)
	}))
	t.Cleanup(devinSrv.Close)

	cfg := &config.Config{
		AuthDir: t.TempDir(),
		Models: config.ModelCatalogs{
			Catalog:      generalSrv.URL,
			CodexCatalog: codexSrv.URL,
			DevinCatalog: devinSrv.URL,
		},
	}
	h := NewHandlerWithoutConfigFilePath(cfg, nil)
	t.Cleanup(func() {
		generalPayload.Store(baseModels)
		if _, errRestore := registry.RefreshModelCatalogsWithPolicy(context.Background(), cfg.Models, false); errRestore != nil {
			t.Errorf("restore model catalogs failed: %v", errRestore)
		}
	})

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/model-definitions/refresh", nil)
	h.RefreshModelDefinitions(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp struct {
		OK               bool     `json:"ok"`
		Catalog          string   `json:"catalog"`
		CodexCatalog     string   `json:"codex_catalog"`
		DevinCatalog     string   `json:"devin_catalog"`
		ChangedProviders []string `json:"changed_providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response %q: %v", rec.Body.String(), err)
	}
	if !resp.OK || resp.Catalog != generalSrv.URL || resp.CodexCatalog != codexSrv.URL || resp.DevinCatalog != devinSrv.URL {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if !slices.Contains(resp.ChangedProviders, "claude") {
		t.Fatalf("changed_providers = %v, want claude", resp.ChangedProviders)
	}

	_, defs := invokeGetStaticModelDefinitions(t, h, "claude")
	found := false
	for _, m := range defs.Models {
		if m.ID == "claude-mgmt-refresh-7039" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected claude-mgmt-refresh-7039 in GetStaticModelDefinitions after refresh")
	}

	// Invalid remote payload must return 502 Bad Gateway and keep last valid catalog.
	generalPayload.Store([]byte("invalid-json"))
	recFail := httptest.NewRecorder()
	ctxFail, _ := gin.CreateTestContext(recFail)
	ctxFail.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/model-definitions/refresh", nil)
	h.RefreshModelDefinitions(ctxFail)
	if recFail.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d; body = %s", recFail.Code, http.StatusBadGateway, recFail.Body.String())
	}
}

func TestRefreshModelDefinitions_UsesConfiguredProxy(t *testing.T) {
	modelsDir := filepath.Join("..", "..", "..", "registry", "models")
	baseModels, errReadModels := os.ReadFile(filepath.Join(modelsDir, "models.json"))
	if errReadModels != nil {
		t.Fatal(errReadModels)
	}
	baseCodex, errReadCodex := os.ReadFile(filepath.Join(modelsDir, "codex_client_models.json"))
	if errReadCodex != nil {
		t.Fatal(errReadCodex)
	}
	baseDevin, errReadDevin := os.ReadFile(filepath.Join(modelsDir, "devin_models.json"))
	if errReadDevin != nil {
		t.Fatal(errReadDevin)
	}

	generalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(baseModels)
	}))
	t.Cleanup(generalSrv.Close)

	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(baseCodex)
	}))
	t.Cleanup(codexSrv.Close)

	devinSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(baseDevin)
	}))
	t.Cleanup(devinSrv.Close)

	var proxiedHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxiedHits.Add(1)
		outbound, errReq := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), nil)
		if errReq != nil {
			http.Error(w, errReq.Error(), http.StatusBadGateway)
			return
		}
		outbound.Header = r.Header.Clone()
		direct := &http.Client{Transport: &http.Transport{Proxy: nil}}
		resp, errDo := direct.Do(outbound)
		if errDo != nil {
			http.Error(w, errDo.Error(), http.StatusBadGateway)
			return
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Errorf("proxy upstream response body close error: %v", errClose)
			}
		}()
		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(proxySrv.Close)

	cfg := &config.Config{
		AuthDir: t.TempDir(),
		SDKConfig: config.SDKConfig{
			ProxyURL: proxySrv.URL,
		},
		Models: config.ModelCatalogs{
			Catalog:      generalSrv.URL,
			CodexCatalog: codexSrv.URL,
			DevinCatalog: devinSrv.URL,
		},
	}
	h := NewHandlerWithoutConfigFilePath(cfg, nil)

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v8/management/routing/model-definitions/refresh", nil)
	h.RefreshModelDefinitions(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if proxiedHits.Load() != 3 {
		t.Fatalf("proxiedHits = %d, want 3 (all three catalogs routed via configured proxy-url)", proxiedHits.Load())
	}
}

type oauthCatalogPlugin struct {
	provider string
	models   []pluginapi.ModelInfo
}

func (p oauthCatalogPlugin) Identifier() string { return p.provider }

func (p oauthCatalogPlugin) ParseAuth(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	return pluginapi.AuthParseResponse{}, nil
}

func (p oauthCatalogPlugin) StartLogin(context.Context, pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	return pluginapi.AuthLoginStartResponse{}, nil
}

func (p oauthCatalogPlugin) PollLogin(context.Context, pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	return pluginapi.AuthLoginPollResponse{}, nil
}

func (p oauthCatalogPlugin) RefreshAuth(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	return pluginapi.AuthRefreshResponse{}, nil
}

func (p oauthCatalogPlugin) StaticModels(context.Context, pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: p.provider, Models: p.models}, nil
}

func (p oauthCatalogPlugin) ModelsForAuth(context.Context, pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: p.provider, Models: p.models}, nil
}

func (p oauthCatalogPlugin) Execute(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}

func (p oauthCatalogPlugin) ExecuteStream(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	return pluginapi.ExecutorStreamResponse{}, nil
}

func (p oauthCatalogPlugin) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}

func (p oauthCatalogPlugin) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, nil
}

func TestGetStaticModelDefinitions_OAuthPluginCatalogDecoupledFromRegistry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope pluginapi.ExecutorModelScope
	}{
		{name: "unset scope with auth provider", scope: ""},
		{name: "explicit oauth scope", scope: pluginapi.ExecutorModelScopeOAuth},
		{name: "explicit both scope with auth provider", scope: pluginapi.ExecutorModelScopeBoth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := "demo-oauth-7512-" + strings.ReplaceAll(tc.name, " ", "-")
			reg := registry.GetGlobalRegistry()
			pluginID := provider + "-plugin"
			staticClientID := "plugin:" + pluginID + ":" + provider + ":executor"
			t.Cleanup(func() {
				reg.UnregisterClient(staticClientID)
			})

			plugin := oauthCatalogPlugin{
				provider: provider,
				models: []pluginapi.ModelInfo{
					{ID: "demo-a", DisplayName: "Demo A"},
					{ID: "demo-blocked", DisplayName: "Demo Blocked"},
				},
			}
			host := pluginhost.New()
			host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					AuthProvider:       plugin,
					ModelProvider:      plugin,
					Executor:           plugin,
					ExecutorModelScope: tc.scope,
				},
			})
			host.RegisterModels(t.Context(), reg)
			host.RegisterExecutors(coreauth.NewManager(nil, nil, nil), reg)

			if available := reg.GetAvailableModelsByProvider(provider); len(available) != 0 {
				t.Fatalf("GetAvailableModelsByProvider(%q) = %#v, want empty without active credentials", provider, available)
			}

			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
			h.SetPluginHost(host)

			rec, body := invokeGetStaticModelDefinitions(t, h, provider)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
			}
			if len(body.Models) != 2 || body.Models[0].ID != "demo-a" || body.Models[1].ID != "demo-blocked" {
				t.Fatalf("models = %#v, want [demo-a demo-blocked]", body.Models)
			}
		})
	}
}

func TestGetStaticModelDefinitions_V8NamespacesCopilotAndDevin(t *testing.T) {
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)

	invokeV8 := func(channel string, v8 bool) []registry.ModelInfo {
		t.Helper()
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		ctx.Params = gin.Params{{Key: "channel", Value: channel}}
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/"+channel, nil)
		h.GetStaticModelDefinitions(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("channel=%s v8=%t status=%d body=%s", channel, v8, rec.Code, rec.Body.String())
		}
		var body struct {
			Models []registry.ModelInfo `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &body); errUnmarshal != nil {
			t.Fatalf("unmarshal %s: %v", channel, errUnmarshal)
		}
		if len(body.Models) == 0 {
			t.Fatalf("channel=%s v8=%t returned no models", channel, v8)
		}
		return body.Models
	}

	for _, channel := range []string{"copilot", "devin"} {
		prefix := channel + "/"
		v8Models := invokeV8(channel, true)
		v0Models := invokeV8(channel, false)
		if len(v8Models) != len(v0Models) {
			t.Fatalf("%s lengths: v8=%d v0=%d", channel, len(v8Models), len(v0Models))
		}
		for i := range v8Models {
			if strings.HasPrefix(v0Models[i].ID, prefix) {
				t.Fatalf("%s v0 model unexpectedly prefixed: %q", channel, v0Models[i].ID)
			}
			if want := prefix + v0Models[i].ID; v8Models[i].ID != want {
				t.Fatalf("%s v8 model[%d] = %q, want %q", channel, i, v8Models[i].ID, want)
			}
		}
	}

	claudeV8 := invokeV8("claude", true)
	claudeV0 := invokeV8("claude", false)
	if claudeV8[0].ID != claudeV0[0].ID || strings.HasPrefix(claudeV8[0].ID, "claude/") {
		t.Fatalf("claude models should remain unprefixed: v8=%q v0=%q", claudeV8[0].ID, claudeV0[0].ID)
	}
}

func TestGetStaticModelDefinitions_V8MergesDiscoveredCandidatesLeavingV0Unchanged(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	const clientID = "issue-8839-mgmt-ag"
	reg.UnregisterClient(clientID)
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	if _, ok := reg.ReplaceClientModelsWithCandidates(clientID, "antigravity", reg.ClientRegistrationEpoch(clientID), nil, []*registry.ModelInfo{
		{ID: "gemini-4-hydrogen-xhigh", DisplayName: "Should Not Clobber Static"},
		{ID: "gemini-4-hydrogen-low", DisplayName: "Gemini 4 Hydrogen (Low)", Type: "antigravity", OwnedBy: "antigravity"},
		{ID: "gemini-4-hydrogen-sonar", DisplayName: "Gemini 4 Hydrogen Sonar", Type: "antigravity", OwnedBy: "antigravity"},
	}); !ok {
		t.Fatal("ReplaceClientModelsWithCandidates failed")
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	invoke := func(v8 bool) []registry.ModelInfo {
		t.Helper()
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		ctx.Params = gin.Params{{Key: "channel", Value: "Antigravity"}}
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/Antigravity", nil)
		h.GetStaticModelDefinitions(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("v8=%t status=%d body=%s", v8, rec.Code, rec.Body.String())
		}
		var body struct {
			Models []registry.ModelInfo `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &body); errUnmarshal != nil {
			t.Fatalf("unmarshal: %v", errUnmarshal)
		}
		return body.Models
	}

	v8Models := invoke(true)
	v0Models := invoke(false)
	staticModels := registry.GetStaticModelDefinitionsByChannel("antigravity")
	if len(v0Models) != len(staticModels) {
		t.Fatalf("v0 len=%d, want static len=%d", len(v0Models), len(staticModels))
	}
	if len(v8Models) != len(staticModels)+2 {
		t.Fatalf("v8 len=%d, want %d", len(v8Models), len(staticModels)+2)
	}
	// Static ordering and metadata must be preserved; extra candidates appended in sorted order.
	for i := range staticModels {
		if v8Models[i].ID != staticModels[i].ID || v8Models[i].DisplayName != staticModels[i].DisplayName {
			t.Fatalf("v8Models[%d] = (%q, %q), want static (%q, %q)", i, v8Models[i].ID, v8Models[i].DisplayName, staticModels[i].ID, staticModels[i].DisplayName)
		}
	}
	if v8Models[len(staticModels)].ID != "gemini-4-hydrogen-low" || v8Models[len(staticModels)+1].ID != "gemini-4-hydrogen-sonar" {
		t.Fatalf("appended candidates = [%q, %q], want [gemini-4-hydrogen-low, gemini-4-hydrogen-sonar]",
			v8Models[len(staticModels)].ID, v8Models[len(staticModels)+1].ID)
	}
}

func TestGetStaticModelDefinitions_V8ReturnsAntigravityCandidatesWhenStaticCatalogEmpty(t *testing.T) {
	modelsDir := filepath.Join("..", "..", "..", "registry", "models")
	baseModels, errRead := os.ReadFile(filepath.Join(modelsDir, "models.json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	baseCodex, errCodex := os.ReadFile(filepath.Join(modelsDir, "codex_client_models.json"))
	if errCodex != nil {
		t.Fatal(errCodex)
	}
	baseDevin, errDevin := os.ReadFile(filepath.Join(modelsDir, "devin_models.json"))
	if errDevin != nil {
		t.Fatal(errDevin)
	}

	var rawCatalog map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(baseModels, &rawCatalog); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	rawCatalog["antigravity"] = json.RawMessage("[]")
	emptyAntigravityCatalog, errMarshal := json.Marshal(rawCatalog)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}

	var generalPayload atomic.Value
	generalPayload.Store(emptyAntigravityCatalog)
	generalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(generalPayload.Load().([]byte))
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

	sources := config.ModelCatalogs{
		Catalog:      generalSrv.URL,
		CodexCatalog: codexSrv.URL,
		DevinCatalog: devinSrv.URL,
	}
	t.Cleanup(func() {
		generalPayload.Store(baseModels)
		if _, errRestore := registry.RefreshModelCatalogsWithPolicy(context.Background(), sources, false); errRestore != nil {
			t.Errorf("restore model catalogs failed: %v", errRestore)
		}
	})
	if _, errRefresh := registry.RefreshModelCatalogsWithPolicy(context.Background(), sources, false); errRefresh != nil {
		t.Fatalf("refresh empty antigravity catalog: %v", errRefresh)
	}
	if got := registry.GetStaticModelDefinitionsByChannel("antigravity"); len(got) != 0 {
		t.Fatalf("expected empty static antigravity catalog, got %d models", len(got))
	}

	reg := registry.GetGlobalRegistry()
	const clientID = "issue-8839-empty-static-ag"
	reg.UnregisterClient(clientID)
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	// Simulate wildcard exclusion (*) where routable models are empty and no plugins exist.
	if _, ok := reg.ReplaceClientModelsWithCandidates(clientID, "antigravity", reg.ClientRegistrationEpoch(clientID), nil, []*registry.ModelInfo{
		{ID: "gemini-4-hydrogen-low", DisplayName: "Gemini 4 Hydrogen (Low)", Type: "antigravity", OwnedBy: "antigravity"},
		{ID: "gemini-4-hydrogen-sonar", DisplayName: "Gemini 4 Hydrogen Sonar", Type: "antigravity", OwnedBy: "antigravity"},
	}); !ok {
		t.Fatal("ReplaceClientModelsWithCandidates failed")
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Set(ConfigV8ContextKey, true)
	ctx.Params = gin.Params{{Key: "channel", Value: "antigravity"}}
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/antigravity", nil)
	h.GetStaticModelDefinitions(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Models []registry.ModelInfo `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &body); errUnmarshal != nil {
		t.Fatalf("unmarshal: %v", errUnmarshal)
	}
	if len(body.Models) != 2 || body.Models[0].ID != "gemini-4-hydrogen-low" || body.Models[1].ID != "gemini-4-hydrogen-sonar" {
		t.Fatalf("models = %+v, want [gemini-4-hydrogen-low gemini-4-hydrogen-sonar]", body.Models)
	}

	// Even when routable models carry an alias/prefix, v8 must return native candidates rather than falling back to post-alias registry models.
	if _, ok := reg.ReplaceClientModelsWithCandidates(clientID, "antigravity", reg.ClientRegistrationEpoch(clientID),
		[]*registry.ModelInfo{{ID: "corp/custom-alias", Type: "antigravity", OwnedBy: "antigravity"}},
		[]*registry.ModelInfo{{ID: "gemini-4-hydrogen-low", Type: "antigravity", OwnedBy: "antigravity"}},
	); !ok {
		t.Fatal("ReplaceClientModelsWithCandidates(aliased) failed")
	}
	recAliased := httptest.NewRecorder()
	ctxAliased, _ := gin.CreateTestContext(recAliased)
	ctxAliased.Set(ConfigV8ContextKey, true)
	ctxAliased.Params = gin.Params{{Key: "channel", Value: "antigravity"}}
	ctxAliased.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/antigravity", nil)
	h.GetStaticModelDefinitions(ctxAliased)
	if recAliased.Code != http.StatusOK {
		t.Fatalf("aliased status=%d, want 200; body=%s", recAliased.Code, recAliased.Body.String())
	}
	var aliasedBody struct {
		Models []registry.ModelInfo `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(recAliased.Body.Bytes(), &aliasedBody); errUnmarshal != nil {
		t.Fatalf("unmarshal aliased: %v", errUnmarshal)
	}
	if len(aliasedBody.Models) != 1 || aliasedBody.Models[0].ID != "gemini-4-hydrogen-low" {
		t.Fatalf("aliased empty-static models = %+v, want [gemini-4-hydrogen-low]", aliasedBody.Models)
	}
}

func TestGetStaticModelDefinitions_V8MergesPluginCandidatesAndPreservesStaticMetadata(t *testing.T) {
	reg := registry.GetGlobalRegistry()

	// Case 1: Plugin declares partial StaticModels AND active credential discovers extra candidates.
	const (
		mergedProvider = "workbuddy-merged-8939"
		mergedClientID = "issue-8939-mgmt-merged"
	)
	reg.UnregisterClient(mergedClientID)
	t.Cleanup(func() { reg.UnregisterClient(mergedClientID) })

	host := pluginhost.New()
	host.RegisterPluginForTest(mergedProvider+"-plugin", pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider: staticPluginModelProvider{
				provider: mergedProvider,
				models: []pluginapi.ModelInfo{
					{ID: "wb-static", DisplayName: "WB Static Metadata"},
				},
			},
		},
	})
	host.RegisterModels(t.Context(), reg)
	host.RegisterExecutors(coreauth.NewManager(nil, nil, nil), reg)

	if !reg.RegisterClientIfEpochCurrentWithCandidates(mergedClientID, mergedProvider, reg.ClientRegistrationEpoch(mergedClientID),
		nil,
		[]*registry.ModelInfo{
			{ID: "wb-static", DisplayName: "Should Not Clobber Plugin Static"},
			{ID: "wb-dynamic-excluded", DisplayName: "WB Dynamic Excluded"},
		},
		func() bool { return true },
	) {
		t.Fatal("RegisterClientIfEpochCurrentWithCandidates(merged) failed")
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	h.SetPluginHost(host)

	invoke := func(channel string, v8 bool) (*httptest.ResponseRecorder, []registry.ModelInfo) {
		t.Helper()
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		ctx.Params = gin.Params{{Key: "channel", Value: channel}}
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/routing/model-definitions/"+channel, nil)
		h.GetStaticModelDefinitions(ctx)
		if rec.Code != http.StatusOK {
			return rec, nil
		}
		var body struct {
			Models []registry.ModelInfo `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &body); errUnmarshal != nil {
			t.Fatalf("unmarshal %s v8=%t: %v", channel, v8, errUnmarshal)
		}
		return rec, body.Models
	}

	recV8, v8Models := invoke(mergedProvider, true)
	if recV8.Code != http.StatusOK {
		t.Fatalf("v8 merged status=%d body=%s", recV8.Code, recV8.Body.String())
	}
	if len(v8Models) != 2 || v8Models[0].ID != "wb-static" || v8Models[0].DisplayName != "WB Static Metadata" || v8Models[1].ID != "wb-dynamic-excluded" {
		t.Fatalf("v8 merged models = %+v, want [wb-static(WB Static Metadata) wb-dynamic-excluded]", v8Models)
	}
	recV0, v0Models := invoke(mergedProvider, false)
	if recV0.Code != http.StatusOK {
		t.Fatalf("v0 merged status=%d body=%s", recV0.Code, recV0.Body.String())
	}
	if len(v0Models) != 1 || v0Models[0].ID != "wb-static" {
		t.Fatalf("v0 merged models = %+v, want only [wb-static]", v0Models)
	}

	// Case 2: Dynamic-only plugin (no StaticModels) with aliased/prefixed routable model and native candidates.
	const (
		dynProvider = "workbuddy-dyn-8939"
		dynClientID = "issue-8939-mgmt-dyn"
	)
	reg.UnregisterClient(dynClientID)
	t.Cleanup(func() { reg.UnregisterClient(dynClientID) })
	if !reg.RegisterClientIfEpochCurrentWithCandidates(dynClientID, dynProvider, reg.ClientRegistrationEpoch(dynClientID),
		[]*registry.ModelInfo{{ID: "corp/wb-alias"}},
		[]*registry.ModelInfo{{ID: "wb-excluded"}, {ID: "wb-native"}},
		func() bool { return true },
	) {
		t.Fatal("RegisterClientIfEpochCurrentWithCandidates(dyn) failed")
	}

	recDynV8, dynV8Models := invoke(dynProvider, true)
	if recDynV8.Code != http.StatusOK {
		t.Fatalf("v8 dyn status=%d body=%s", recDynV8.Code, recDynV8.Body.String())
	}
	if len(dynV8Models) != 2 || dynV8Models[0].ID != "wb-excluded" || dynV8Models[1].ID != "wb-native" {
		t.Fatalf("v8 dyn models = %+v, want [wb-excluded wb-native]", dynV8Models)
	}
	recDynV0, dynV0Models := invoke(dynProvider, false)
	if recDynV0.Code != http.StatusOK {
		t.Fatalf("v0 dyn status=%d body=%s", recDynV0.Code, recDynV0.Body.String())
	}
	if len(dynV0Models) != 1 || dynV0Models[0].ID != "corp/wb-alias" {
		t.Fatalf("v0 dyn models = %+v, want legacy fallback [corp/wb-alias]", dynV0Models)
	}
}

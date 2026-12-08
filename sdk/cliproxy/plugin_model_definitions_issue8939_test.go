package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"golang.org/x/crypto/bcrypt"
)

type issue8939DynamicOAuthPlugin struct {
	provider      string
	staticModels  []pluginapi.ModelInfo
	dynamicModels *[]pluginapi.ModelInfo
	authUpdate    **pluginapi.AuthData
}

func (p issue8939DynamicOAuthPlugin) Identifier() string { return p.provider }

func (p issue8939DynamicOAuthPlugin) ParseAuth(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	return pluginapi.AuthParseResponse{}, nil
}

func (p issue8939DynamicOAuthPlugin) StartLogin(context.Context, pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	return pluginapi.AuthLoginStartResponse{}, nil
}

func (p issue8939DynamicOAuthPlugin) PollLogin(context.Context, pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	return pluginapi.AuthLoginPollResponse{}, nil
}

func (p issue8939DynamicOAuthPlugin) RefreshAuth(context.Context, pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	return pluginapi.AuthRefreshResponse{}, nil
}

func (p issue8939DynamicOAuthPlugin) StaticModels(context.Context, pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: p.provider, Models: p.staticModels}, nil
}

func (p issue8939DynamicOAuthPlugin) ModelsForAuth(context.Context, pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	resp := pluginapi.ModelResponse{Provider: p.provider}
	if p.dynamicModels != nil {
		resp.Models = append([]pluginapi.ModelInfo(nil), (*p.dynamicModels)...)
	}
	if p.authUpdate != nil && *p.authUpdate != nil {
		resp.AuthUpdate = **p.authUpdate
	}
	return resp, nil
}

func (p issue8939DynamicOAuthPlugin) Execute(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}

func (p issue8939DynamicOAuthPlugin) ExecuteStream(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	return pluginapi.ExecutorStreamResponse{}, nil
}

func (p issue8939DynamicOAuthPlugin) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}

func (p issue8939DynamicOAuthPlugin) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, nil
}

func TestOAuthPluginDynamicModelsExposedInV8ModelDefinitionsPicker(t *testing.T) {
	const (
		provider      = "workbuddy-issue8939"
		pluginID      = provider + "-plugin"
		keepModel     = "wb-model-keep"
		excludedModel = "wb-model-excluded"
		aliasTarget   = "wb-model-aliased"
		aliasName     = "wb-custom-alias"
	)

	hash, errHash := bcrypt.GenerateFromPassword([]byte("test-secret"), bcrypt.MinCost)
	if errHash != nil {
		t.Fatalf("bcrypt.GenerateFromPassword: %v", errHash)
	}

	dynamicModels := []pluginapi.ModelInfo{
		{ID: keepModel, DisplayName: "WB Keep"},
		{ID: excludedModel, DisplayName: "WB Excluded"},
		{ID: aliasTarget, DisplayName: "WB Aliased"},
	}
	plugin := issue8939DynamicOAuthPlugin{
		provider:      provider,
		dynamicModels: &dynamicModels,
	}

	host := pluginhost.New()
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	cfg := &config.Config{
		AuthDir: t.TempDir(),
		OAuthExcludedModels: map[string][]string{
			provider: {excludedModel},
		},
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			provider: {{Name: aliasTarget, Alias: aliasName}},
		},
	}
	cfg.ForceModelPrefix = true
	cfg.RemoteManagement.SecretKey = string(hash)

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	reg := internalregistry.GetGlobalRegistry()
	host.RegisterModels(t.Context(), reg)
	host.RegisterExecutors(manager, reg)

	svc := &Service{cfg: cfg, coreManager: manager, pluginHost: host}
	cred := &coreauth.Auth{
		ID:       provider + "-auth-1",
		Provider: provider,
		Prefix:   "corp",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": "oauth",
		},
	}
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("manager.Register: %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)

	apiServer := api.NewServer(cfg, manager, access.NewManager(), filepath.Join(cfg.AuthDir, "config.yaml"), api.WithPluginHost(host))
	httpHandler := apiServer.Handler()

	doGet := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer test-secret")
		httpHandler.ServeHTTP(rec, req)
		return rec
	}

	fetchDefs := func(path string) map[string]internalregistry.ModelInfo {
		t.Helper()
		rec := doGet(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var payload struct {
			Channel string                       `json:"channel"`
			Models  []internalregistry.ModelInfo `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
			t.Fatalf("unmarshal %s: %v", path, errUnmarshal)
		}
		out := make(map[string]internalregistry.ModelInfo, len(payload.Models))
		for _, m := range payload.Models {
			out[m.ID] = m
		}
		return out
	}

	// 1. v8 model-definitions must return all pre-exclusion, pre-alias, pre-prefix native candidates.
	v8Defs := fetchDefs("/v8/management/routing/model-definitions/" + provider)
	for _, id := range []string{keepModel, excludedModel, aliasTarget} {
		if _, ok := v8Defs[id]; !ok {
			t.Fatalf("v8 model-definitions missing pre-exclusion native model %q; got %v", id, v8Defs)
		}
	}
	for _, forbidden := range []string{aliasName, "corp/" + aliasName, "corp/" + keepModel} {
		if _, exists := v8Defs[forbidden]; exists {
			t.Fatalf("v8 model-definitions unexpectedly exposed %q", forbidden)
		}
	}

	// 2. Routable models must remain strictly post-exclusion, post-alias, and post-prefix.
	if GlobalModelRegistry().ClientSupportsModel(auth.ID, excludedModel) || GlobalModelRegistry().ClientSupportsModel(auth.ID, "corp/"+excludedModel) {
		t.Fatal("excluded model must not be routable")
	}
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "corp/"+aliasName) {
		t.Fatalf("expected aliased+prefixed route corp/%s to remain routable", aliasName)
	}
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "corp/"+keepModel) {
		t.Fatalf("expected prefixed route corp/%s to remain routable", keepModel)
	}

	// 3. Deprecated v0 endpoint must remain unchanged (post-exclusion fallback only).
	v0Defs := fetchDefs("/v0/management/model-definitions/" + provider)
	if _, exists := v0Defs[excludedModel]; exists {
		t.Fatal("v0 model-definitions must remain unchanged and omit excluded dynamic models")
	}

	// 4. Wildcard exclusion (*) removes all routable models while keeping candidates in v8 picker.
	svc.cfgMu.Lock()
	svc.cfg.OAuthExcludedModels[provider] = []string{"*"}
	svc.cfgMu.Unlock()
	svc.registerModelsForAuth(t.Context(), auth)
	if routed := GlobalModelRegistry().GetModelsForClient(auth.ID); len(routed) != 0 {
		t.Fatalf("expected 0 routable models under wildcard exclusion, got %d", len(routed))
	}
	v8AfterWildcard := fetchDefs("/v8/management/routing/model-definitions/" + provider)
	for _, id := range []string{keepModel, excludedModel, aliasTarget} {
		if _, ok := v8AfterWildcard[id]; !ok {
			t.Fatalf("v8 model-definitions lost %q under wildcard exclusion", id)
		}
	}
	if recV0 := doGet("/v0/management/model-definitions/" + provider); recV0.Code != http.StatusBadRequest {
		t.Fatalf("v0 under wildcard exclusion status=%d, want 400", recV0.Code)
	}

	// 5. Removing wildcard exclusion restores routable models while keeping candidates intact.
	svc.cfgMu.Lock()
	svc.cfg.OAuthExcludedModels[provider] = []string{excludedModel}
	svc.cfgMu.Unlock()
	svc.registerModelsForAuth(t.Context(), auth)
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "corp/"+keepModel) {
		t.Fatalf("expected corp/%s routable after removing wildcard exclusion", keepModel)
	}
	v8AfterRestore := fetchDefs("/v8/management/routing/model-definitions/" + provider)
	if len(v8AfterRestore) != 3 {
		t.Fatalf("v8 after restoring exclusions got %d models, want 3", len(v8AfterRestore))
	}

	// 6. Returning zero discovered models clears prior candidates cleanly.
	dynamicModels = nil
	svc.registerModelsForAuth(t.Context(), auth)
	if recEmpty := doGet("/v8/management/routing/model-definitions/" + provider); recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("v8 after empty discovery status=%d, want 400; body=%s", recEmpty.Code, recEmpty.Body.String())
	}

	// Re-populate candidates and verify disabling the credential removes them.
	dynamicModels = []pluginapi.ModelInfo{
		{ID: keepModel, DisplayName: "WB Keep"},
		{ID: excludedModel, DisplayName: "WB Excluded"},
		{ID: aliasTarget, DisplayName: "WB Aliased"},
	}
	svc.registerModelsForAuth(t.Context(), auth)
	if len(fetchDefs("/v8/management/routing/model-definitions/"+provider)) != 3 {
		t.Fatal("expected 3 models after re-populating dynamic discovery")
	}

	disabled := auth.Clone()
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	disabled, errUpdate := manager.Update(t.Context(), disabled)
	if errUpdate != nil {
		t.Fatalf("manager.Update(disabled): %v", errUpdate)
	}
	svc.registerModelsForAuth(t.Context(), disabled)
	if recDisabled := doGet("/v8/management/routing/model-definitions/" + provider); recDisabled.Code != http.StatusBadRequest {
		t.Fatalf("v8 after disabling credential status=%d, want 400; body=%s", recDisabled.Code, recDisabled.Body.String())
	}

	// 7. API-key credentials handled by a plugin must not record OAuth exclusion candidates.
	apiKeyCred := &coreauth.Auth{
		ID:       provider + "-apikey-1",
		Provider: provider,
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"auth_kind": coreauth.AuthKindAPIKey,
			"api_key":   "sk-test",
		},
	}
	apiKeyAuth, errAPIKey := manager.Register(t.Context(), apiKeyCred)
	if errAPIKey != nil {
		t.Fatalf("manager.Register(apikey): %v", errAPIKey)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(apiKeyAuth.ID) })
	svc.registerModelsForAuth(t.Context(), apiKeyAuth)
	if gotCandidates := reg.GetModelCandidatesByProvider(provider); len(gotCandidates) != 0 {
		t.Fatalf("apikey plugin auth unexpectedly recorded OAuth candidates: %+v", gotCandidates)
	}
}

func TestOAuthPluginBuiltinChannelDynamicModelsMergedIntoV8ModelDefinitions(t *testing.T) {
	staticClaude := internalregistry.GetStaticModelDefinitionsByChannel("claude")
	if len(staticClaude) == 0 {
		t.Fatal("expected non-empty static claude catalog")
	}
	staticID := staticClaude[0].ID
	staticDisplayName := staticClaude[0].DisplayName

	const (
		provider   = "claude"
		pluginID   = "claude-dynamic-issue8939-plugin"
		extraModel = "claude-plugin-extra-8939"
	)

	hash, errHash := bcrypt.GenerateFromPassword([]byte("test-secret"), bcrypt.MinCost)
	if errHash != nil {
		t.Fatalf("bcrypt.GenerateFromPassword: %v", errHash)
	}

	dynamicModels := []pluginapi.ModelInfo{
		{ID: staticID, DisplayName: "Should Not Clobber Static Claude"},
		{ID: extraModel, DisplayName: "Claude Plugin Extra"},
	}
	plugin := issue8939DynamicOAuthPlugin{
		provider:      provider,
		dynamicModels: &dynamicModels,
	}

	host := pluginhost.New()
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	cfg := &config.Config{
		AuthDir: t.TempDir(),
		OAuthExcludedModels: map[string][]string{
			provider: {extraModel},
		},
	}
	cfg.RemoteManagement.SecretKey = string(hash)

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	reg := internalregistry.GetGlobalRegistry()
	host.RegisterModels(t.Context(), reg)
	host.RegisterExecutors(manager, reg)

	svc := &Service{cfg: cfg, coreManager: manager, pluginHost: host}
	cred := &coreauth.Auth{
		ID:         "claude-plugin-auth-8939",
		Provider:   provider,
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "oauth"},
	}
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("manager.Register: %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)

	apiServer := api.NewServer(cfg, manager, access.NewManager(), filepath.Join(cfg.AuthDir, "config.yaml"), api.WithPluginHost(host))
	httpHandler := apiServer.Handler()

	fetchDefs := func(path string) map[string]internalregistry.ModelInfo {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer test-secret")
		httpHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var payload struct {
			Models []internalregistry.ModelInfo `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
			t.Fatalf("unmarshal %s: %v", path, errUnmarshal)
		}
		out := make(map[string]internalregistry.ModelInfo, len(payload.Models))
		for _, m := range payload.Models {
			out[m.ID] = m
		}
		return out
	}

	v8Defs := fetchDefs("/v8/management/routing/model-definitions/claude")
	if _, ok := v8Defs[extraModel]; !ok {
		t.Fatalf("v8 claude model-definitions missing plugin-discovered model %q", extraModel)
	}
	if got := v8Defs[staticID].DisplayName; got != staticDisplayName {
		t.Fatalf("static metadata clobbered for %q: got %q, want %q", staticID, got, staticDisplayName)
	}
	if GlobalModelRegistry().ClientSupportsModel(auth.ID, extraModel) {
		t.Fatalf("excluded plugin model %q must not be routable", extraModel)
	}

	v0Defs := fetchDefs("/v0/management/model-definitions/claude")
	if _, exists := v0Defs[extraModel]; exists {
		t.Fatalf("v0 claude model-definitions unexpectedly exposed plugin dynamic model %q", extraModel)
	}

	disabled := auth.Clone()
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	disabled, errUpdate := manager.Update(t.Context(), disabled)
	if errUpdate != nil {
		t.Fatalf("manager.Update(disabled): %v", errUpdate)
	}
	svc.registerModelsForAuth(t.Context(), disabled)
	v8AfterDisable := fetchDefs("/v8/management/routing/model-definitions/claude")
	if _, exists := v8AfterDisable[extraModel]; exists {
		t.Fatalf("v8 claude model-definitions retained %q after credential was disabled", extraModel)
	}
	if _, ok := v8AfterDisable[staticID]; !ok {
		t.Fatalf("v8 claude model-definitions lost static model %q after disable", staticID)
	}
}

func TestOAuthPluginAuthUpdateDisabledUnregistersCandidatesUnderWildcardExclusion(t *testing.T) {
	const (
		provider = "workbuddy-disable-update-8939"
		pluginID = provider + "-plugin"
	)

	dynamicModels := []pluginapi.ModelInfo{
		{ID: "wb-a", DisplayName: "WB A"},
		{ID: "wb-b", DisplayName: "WB B"},
	}
	var authUpdate *pluginapi.AuthData
	plugin := issue8939DynamicOAuthPlugin{
		provider:      provider,
		dynamicModels: &dynamicModels,
		authUpdate:    &authUpdate,
	}

	host := pluginhost.New()
	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			AuthProvider:       plugin,
			ModelProvider:      plugin,
			Executor:           plugin,
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		},
	})

	cfg := &config.Config{
		AuthDir: t.TempDir(),
		OAuthExcludedModels: map[string][]string{
			provider: {"*"},
		},
	}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	reg := internalregistry.GetGlobalRegistry()
	host.RegisterModels(t.Context(), reg)
	host.RegisterExecutors(manager, reg)

	svc := &Service{cfg: cfg, coreManager: manager, pluginHost: host}
	cred := &coreauth.Auth{
		ID:         provider + "-auth-1",
		Provider:   provider,
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "oauth"},
	}
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("manager.Register: %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Initial wildcard-excluded registration retains candidates.
	svc.registerModelsForAuth(t.Context(), auth)
	if got := reg.GetModelCandidatesByProvider(provider); len(got) != 2 {
		t.Fatalf("initial candidates = %+v, want 2", got)
	}

	// Next discovery returns both models AND AuthUpdate.Disabled=true.
	authUpdate = &pluginapi.AuthData{Provider: provider, Disabled: true}

	latest, ok := manager.GetByID(auth.ID)
	if !ok {
		t.Fatal("expected auth in manager")
	}
	svc.registerModelsForAuth(t.Context(), latest)

	updated, ok := manager.GetByID(auth.ID)
	if !ok || !updated.Disabled {
		t.Fatalf("expected auth disabled in manager, got ok=%t auth=%+v", ok, updated)
	}
	if routed := reg.GetModelsForClient(auth.ID); len(routed) != 0 {
		t.Fatalf("expected 0 routable models after AuthUpdate.Disabled=true, got %+v", routed)
	}
	if remaining := reg.GetModelCandidatesByProvider(provider); len(remaining) != 0 {
		t.Fatalf("AuthUpdate.Disabled=true leaked candidates under wildcard exclusion: %+v", remaining)
	}

	// Without coreManager, AuthUpdate with a different ID and Disabled=true must still unregister the original auth ID.
	noMgrAuth := &coreauth.Auth{
		ID:         provider + "-no-mgr-auth-1",
		Provider:   provider,
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "oauth"},
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(noMgrAuth.ID) })
	noMgrSvc := &Service{cfg: cfg, pluginHost: host}

	authUpdate = nil
	noMgrSvc.registerModelsForAuth(t.Context(), noMgrAuth)
	if got := reg.GetModelCandidatesByProvider(provider); len(got) != 2 {
		t.Fatalf("no-manager initial candidates = %+v, want 2", got)
	}

	authUpdate = &pluginapi.AuthData{ID: "different-plugin-auth-id", Provider: provider, Disabled: true}
	noMgrSvc.registerModelsForAuth(t.Context(), noMgrAuth)
	if routed := reg.GetModelsForClient(noMgrAuth.ID); len(routed) != 0 {
		t.Fatalf("no-manager expected 0 routable models, got %+v", routed)
	}
	if remaining := reg.GetModelCandidatesByProvider(provider); len(remaining) != 0 {
		t.Fatalf("no-manager AuthUpdate.Disabled=true with foreign ID leaked candidates: %+v", remaining)
	}
}

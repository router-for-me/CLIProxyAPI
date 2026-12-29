package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"golang.org/x/crypto/bcrypt"
)

type issue8601PluginModelProvider struct {
	provider string
	models   []pluginapi.ModelInfo
}

func (p issue8601PluginModelProvider) StaticModels(context.Context, pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: p.provider, Models: p.models}, nil
}

func (p issue8601PluginModelProvider) ModelsForAuth(context.Context, pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: p.provider, Models: p.models}, nil
}

func TestPatchAuthFileFieldsModelAliasesApplyImmediately_Issue8601(t *testing.T) {
	const (
		provider      = "demo-oauth-issue8601"
		fileName      = "demo.json"
		upstreamModel = "demo-upstream"
		globalAlias   = "demo-global"
		publicAlias   = "demo-public"
		renamedAlias  = "demo-renamed"
	)

	authDir := t.TempDir()
	filePath := filepath.Join(authDir, fileName)
	initialJSON := `{"type":"` + provider + `","access_token":"tok-1"}`
	if errWrite := os.WriteFile(filePath, []byte(initialJSON), 0o600); errWrite != nil {
		t.Fatalf("write initial auth file: %v", errWrite)
	}

	reg := internalregistry.GetGlobalRegistry()
	reg.UnregisterClient(fileName)
	t.Cleanup(func() {
		reg.UnregisterClient(fileName)
	})

	secretKey := "issue8601-secret"
	hashedSecret, errHash := bcrypt.GenerateFromPassword([]byte(secretKey), bcrypt.DefaultCost)
	if errHash != nil {
		t.Fatalf("bcrypt hash failed: %v", errHash)
	}

	cfg := &config.Config{
		AuthDir: authDir,
		RemoteManagement: config.RemoteManagement{
			SecretKey:   string(hashedSecret),
			AllowRemote: true,
		},
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			provider: {
				{Name: upstreamModel, Alias: globalAlias, Fork: true},
			},
		},
	}

	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(filepath.Join(authDir, "config.yaml")).
		Build()
	if errBuild != nil {
		t.Fatalf("Build() failed: %v", errBuild)
	}

	pluginID := "plugin-issue8601"
	service.pluginHost.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider: issue8601PluginModelProvider{
				provider: provider,
				models:   []pluginapi.ModelInfo{{ID: upstreamModel, DisplayName: "Demo Upstream"}},
			},
		},
	})
	service.pluginHost.RegisterModels(t.Context(), reg)
	service.pluginHost.RegisterExecutors(service.coreManager, reg)
	t.Cleanup(func() {
		reg.UnregisterClient("plugin:" + pluginID + ":" + provider)
	})

	server := api.NewServer(service.cfg, service.coreManager, service.accessManager, service.configPath, service.serverOptions...)
	if server == nil {
		t.Fatal("NewServer() returned nil")
	}
	handler := server.Handler()

	authRecord := &coreauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: provider,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":         provider,
			"access_token": "tok-1",
		},
		Attributes: map[string]string{
			coreauth.AttributePath:          filePath,
			coreauth.AttributeSource:        filePath,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
			coreauth.AttributeAuthKind:      "oauth",
		},
	}
	if _, errRegister := service.coreManager.Register(t.Context(), authRecord); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	syncHook := service.runtimeAuthSyncHook()
	if errSync := syncHook(t.Context(), authRecord); errSync != nil {
		t.Fatalf("initial sync failed: %v", errSync)
	}

	fetchModels := func() map[string]bool {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/models status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
			t.Fatalf("decode /v1/models: %v", errDecode)
		}
		out := make(map[string]bool, len(resp.Data))
		for _, item := range resp.Data {
			out[item.ID] = true
		}
		return out
	}

	patchAliases := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secretKey)
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH /v8/management/credentials/fields status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}

	readPersistedAliases := func() []config.OAuthModelAlias {
		t.Helper()
		raw, errRead := os.ReadFile(filePath)
		if errRead != nil {
			t.Fatalf("read persisted auth file: %v", errRead)
		}
		var doc struct {
			ModelAliases []config.OAuthModelAlias `json:"model_aliases"`
		}
		if errUnmarshal := json.Unmarshal(raw, &doc); errUnmarshal != nil {
			t.Fatalf("unmarshal persisted auth file: %v", errUnmarshal)
		}
		return doc.ModelAliases
	}

	currentAuth := func() *coreauth.Auth {
		t.Helper()
		got, ok := service.coreManager.GetByID(fileName)
		if !ok || got == nil {
			t.Fatalf("auth %q missing from manager", fileName)
		}
		return got
	}

	// 0. Baseline: upstream and provider-level global alias are listed.
	models := fetchModels()
	if !models[upstreamModel] || !models[globalAlias] || models[publicAlias] {
		t.Fatalf("baseline /v1/models unexpected: upstream=%v global=%v public=%v", models[upstreamModel], models[globalAlias], models[publicAlias])
	}

	// 1. Add first per-credential alias with fork=true.
	patchAliases(`{"name":"demo.json","model_aliases":[{"name":"demo-upstream","alias":"demo-public","fork":true}]}`)
	persisted := readPersistedAliases()
	if len(persisted) != 1 || persisted[0].Name != upstreamModel || persisted[0].Alias != publicAlias || !persisted[0].Fork {
		t.Fatalf("persisted model_aliases after add = %+v", persisted)
	}
	models = fetchModels()
	if !models[upstreamModel] || !models[publicAlias] {
		t.Fatalf("after add /v1/models missing expected models: upstream=%v public=%v", models[upstreamModel], models[publicAlias])
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), publicAlias); got != upstreamModel {
		t.Fatalf("ResolveExecutionModel(%q) after add = %q, want %q", publicAlias, got, upstreamModel)
	}

	// 2. Replace alias list (fork=false) so old alias is removed and new alias applies.
	patchAliases(`{"name":"demo.json","model_aliases":[{"name":"demo-upstream","alias":"demo-renamed","fork":false}]}`)
	persisted = readPersistedAliases()
	if len(persisted) != 1 || persisted[0].Name != upstreamModel || persisted[0].Alias != renamedAlias || persisted[0].Fork {
		t.Fatalf("persisted model_aliases after replace = %+v", persisted)
	}
	models = fetchModels()
	if models[publicAlias] || !models[renamedAlias] {
		t.Fatalf("after replace /v1/models unexpected: public=%v renamed=%v", models[publicAlias], models[renamedAlias])
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), renamedAlias); got != upstreamModel {
		t.Fatalf("ResolveExecutionModel(%q) after replace = %q, want %q", renamedAlias, got, upstreamModel)
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), publicAlias); got != publicAlias {
		t.Fatalf("ResolveExecutionModel(%q) after replace = %q, want %q", publicAlias, got, publicAlias)
	}

	// 3. Clear alias list with [] so runtime override is deleted and original + global catalog returns.
	patchAliases(`{"name":"demo.json","model_aliases":[]}`)
	persisted = readPersistedAliases()
	if len(persisted) != 0 {
		t.Fatalf("persisted model_aliases after clear = %+v, want empty", persisted)
	}
	if _, exists := currentAuth().Attributes["model_aliases"]; exists {
		t.Fatalf("expected runtime model_aliases attribute to be deleted after clear, got %q", currentAuth().Attributes["model_aliases"])
	}
	models = fetchModels()
	if !models[upstreamModel] || !models[globalAlias] || models[renamedAlias] || models[publicAlias] {
		t.Fatalf("after clear /v1/models unexpected: upstream=%v global=%v renamed=%v public=%v", models[upstreamModel], models[globalAlias], models[renamedAlias], models[publicAlias])
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), renamedAlias); got != renamedAlias {
		t.Fatalf("ResolveExecutionModel(%q) after clear = %q, want %q", renamedAlias, got, renamedAlias)
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), globalAlias); got != upstreamModel {
		t.Fatalf("ResolveExecutionModel(%q) after clear = %q, want %q", globalAlias, got, upstreamModel)
	}
}

type issue8601PluginAuthParser struct {
	provider      string
	defaultAlias  string
	upstreamModel string
}

func (p issue8601PluginAuthParser) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if !strings.EqualFold(strings.TrimSpace(req.Provider), p.provider) {
		return nil, false, nil
	}
	auth := &coreauth.Auth{
		ID:       req.FileName,
		FileName: req.FileName,
		Provider: p.provider,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":         p.provider,
			"access_token": "tok-plugin",
		},
		Attributes: map[string]string{
			coreauth.AttributeAuthKind: "oauth",
		},
	}
	coreauth.SetOAuthModelAliasesAttribute(auth, []config.OAuthModelAlias{
		{Name: p.upstreamModel, Alias: p.defaultAlias, Fork: false},
	})
	return auth, true, nil
}

func TestPatchAuthFileFieldsModelAliasesRestoresPluginDefault_Issue8601(t *testing.T) {
	const (
		provider      = "demo-plugin-default-issue8601"
		fileName      = "demo-plugin.json"
		upstreamModel = "demo-upstream"
		pluginAlias   = "plugin-public"
		fileAlias     = "file-public"
	)

	authDir := t.TempDir()
	filePath := filepath.Join(authDir, fileName)
	initialJSON := `{"type":"` + provider + `","access_token":"tok-plugin"}`
	if errWrite := os.WriteFile(filePath, []byte(initialJSON), 0o600); errWrite != nil {
		t.Fatalf("write initial auth file: %v", errWrite)
	}

	reg := internalregistry.GetGlobalRegistry()
	reg.UnregisterClient(fileName)
	t.Cleanup(func() {
		reg.UnregisterClient(fileName)
	})

	secretKey := "issue8601-plugin-secret"
	hashedSecret, errHash := bcrypt.GenerateFromPassword([]byte(secretKey), bcrypt.DefaultCost)
	if errHash != nil {
		t.Fatalf("bcrypt hash failed: %v", errHash)
	}

	cfg := &config.Config{
		AuthDir: authDir,
		RemoteManagement: config.RemoteManagement{
			SecretKey:   string(hashedSecret),
			AllowRemote: true,
		},
	}

	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(filepath.Join(authDir, "config.yaml")).
		Build()
	if errBuild != nil {
		t.Fatalf("Build() failed: %v", errBuild)
	}

	pluginID := "plugin-default-issue8601"
	service.pluginHost.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			ModelProvider: issue8601PluginModelProvider{
				provider: provider,
				models:   []pluginapi.ModelInfo{{ID: upstreamModel, DisplayName: "Demo Upstream"}},
			},
		},
	})
	service.pluginHost.RegisterModels(t.Context(), reg)
	service.pluginHost.RegisterExecutors(service.coreManager, reg)
	t.Cleanup(func() {
		reg.UnregisterClient("plugin:" + pluginID + ":" + provider)
	})

	parser := issue8601PluginAuthParser{
		provider:      provider,
		defaultAlias:  pluginAlias,
		upstreamModel: upstreamModel,
	}
	synthCtx := &synthesizer.SynthesisContext{
		Config:           cfg,
		AuthDir:          authDir,
		Now:              time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
		IDGenerator:      synthesizer.NewStableIDGenerator(),
		PluginAuthParser: parser,
	}
	synthesized, errSynth := synthesizer.SynthesizeAuthFile(synthCtx, filePath, []byte(initialJSON))
	if errSynth != nil || len(synthesized) != 1 {
		t.Fatalf("SynthesizeAuthFile() err=%v len=%d", errSynth, len(synthesized))
	}
	authRecord := synthesized[0]

	server := api.NewServer(service.cfg, service.coreManager, service.accessManager, service.configPath, service.serverOptions...)
	if server == nil {
		t.Fatal("NewServer() returned nil")
	}
	handler := server.Handler()

	if _, errRegister := service.coreManager.Register(t.Context(), authRecord); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	syncHook := service.runtimeAuthSyncHook()
	if errSync := syncHook(t.Context(), authRecord); errSync != nil {
		t.Fatalf("initial sync failed: %v", errSync)
	}

	fetchModels := func() map[string]bool {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/models status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
			t.Fatalf("decode /v1/models: %v", errDecode)
		}
		out := make(map[string]bool, len(resp.Data))
		for _, item := range resp.Data {
			out[item.ID] = true
		}
		return out
	}

	patchAliases := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secretKey)
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH /v8/management/credentials/fields status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}

	currentAuth := func() *coreauth.Auth {
		t.Helper()
		got, ok := service.coreManager.GetByID(fileName)
		if !ok || got == nil {
			t.Fatalf("auth %q missing from manager", fileName)
		}
		return got
	}

	// 1. Baseline: plugin-provided default alias is active.
	models := fetchModels()
	if !models[pluginAlias] || models[fileAlias] {
		t.Fatalf("baseline /v1/models unexpected: plugin=%v file=%v", models[pluginAlias], models[fileAlias])
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), pluginAlias); got != upstreamModel {
		t.Fatalf("baseline ResolveExecutionModel(%q) = %q, want %q", pluginAlias, got, upstreamModel)
	}

	// 2. Override with file-level model_aliases via PATCH.
	patchAliases(`{"name":"demo-plugin.json","model_aliases":[{"name":"demo-upstream","alias":"file-public","fork":true}]}`)
	models = fetchModels()
	if !models[fileAlias] || !models[upstreamModel] || models[pluginAlias] {
		t.Fatalf("after override /v1/models unexpected: upstream=%v file=%v plugin=%v", models[upstreamModel], models[fileAlias], models[pluginAlias])
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), fileAlias); got != upstreamModel {
		t.Fatalf("after override ResolveExecutionModel(%q) = %q, want %q", fileAlias, got, upstreamModel)
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), pluginAlias); got != pluginAlias {
		t.Fatalf("after override ResolveExecutionModel(%q) = %q, want %q", pluginAlias, got, pluginAlias)
	}

	// 3. Clear file-level override via PATCH and verify plugin default alias is immediately restored.
	patchAliases(`{"name":"demo-plugin.json","model_aliases":[]}`)
	models = fetchModels()
	if !models[pluginAlias] || models[fileAlias] || models[upstreamModel] {
		t.Fatalf("after clear /v1/models unexpected: plugin=%v file=%v upstream=%v", models[pluginAlias], models[fileAlias], models[upstreamModel])
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), pluginAlias); got != upstreamModel {
		t.Fatalf("after clear ResolveExecutionModel(%q) = %q, want %q", pluginAlias, got, upstreamModel)
	}
	if got := service.coreManager.ResolveExecutionModel(currentAuth(), fileAlias); got != fileAlias {
		t.Fatalf("after clear ResolveExecutionModel(%q) = %q, want %q", fileAlias, got, fileAlias)
	}

	// 4. Reloading from the persisted file yields the exact same effective model_aliases attribute.
	persistedRaw, errRead := os.ReadFile(filePath)
	if errRead != nil {
		t.Fatalf("read persisted file: %v", errRead)
	}
	reloaded, errReload := synthesizer.SynthesizeAuthFile(synthCtx, filePath, persistedRaw)
	if errReload != nil || len(reloaded) != 1 {
		t.Fatalf("reload SynthesizeAuthFile() err=%v len=%d", errReload, len(reloaded))
	}
	if got, want := reloaded[0].Attributes["model_aliases"], currentAuth().Attributes["model_aliases"]; got != want {
		t.Fatalf("reloaded model_aliases = %q, want runtime %q", got, want)
	}
}

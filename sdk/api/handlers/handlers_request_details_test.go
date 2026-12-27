package handlers

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestGetRequestDetails_PreservesSuffix(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	now := time.Now().Unix()

	modelRegistry.RegisterClient("test-request-details-gemini", "gemini", []*registry.ModelInfo{
		{ID: "gemini-2.5-pro", Created: now + 30},
		{ID: "gemini-2.5-flash", Created: now + 25},
	})
	modelRegistry.RegisterClient("test-request-details-openai", "openai", []*registry.ModelInfo{
		{ID: "gpt-5.2", Created: now + 20},
	})
	modelRegistry.RegisterClient("test-request-details-claude", "claude", []*registry.ModelInfo{
		{ID: "claude-sonnet-4-5", Created: now + 5},
	})

	// Ensure cleanup of all test registrations.
	clientIDs := []string{
		"test-request-details-gemini",
		"test-request-details-openai",
		"test-request-details-claude",
	}
	for _, clientID := range clientIDs {
		id := clientID
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(id)
		})
	}

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))

	tests := []struct {
		name          string
		inputModel    string
		wantProviders []string
		wantModel     string
		wantErr       bool
	}{
		{
			name:          "numeric suffix preserved",
			inputModel:    "gemini-2.5-pro(8192)",
			wantProviders: []string{"gemini"},
			wantModel:     "gemini-2.5-pro(8192)",
			wantErr:       false,
		},
		{
			name:          "level suffix preserved",
			inputModel:    "gpt-5.2(high)",
			wantProviders: []string{"openai"},
			wantModel:     "gpt-5.2(high)",
			wantErr:       false,
		},
		{
			name:          "no suffix unchanged",
			inputModel:    "claude-sonnet-4-5",
			wantProviders: []string{"claude"},
			wantModel:     "claude-sonnet-4-5",
			wantErr:       false,
		},
		{
			name:          "unknown model with suffix",
			inputModel:    "unknown-model(8192)",
			wantProviders: nil,
			wantModel:     "",
			wantErr:       true,
		},
		{
			name:          "auto suffix resolved",
			inputModel:    "auto(high)",
			wantProviders: []string{"gemini"},
			wantModel:     "gemini-2.5-pro(high)",
			wantErr:       false,
		},
		{
			name:          "special suffix none preserved",
			inputModel:    "gemini-2.5-flash(none)",
			wantProviders: []string{"gemini"},
			wantModel:     "gemini-2.5-flash(none)",
			wantErr:       false,
		},
		{
			name:          "special suffix auto preserved",
			inputModel:    "claude-sonnet-4-5(auto)",
			wantProviders: []string{"claude"},
			wantModel:     "claude-sonnet-4-5(auto)",
			wantErr:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			providers, model, errMsg := handler.getRequestDetails(tt.inputModel)
			if (errMsg != nil) != tt.wantErr {
				t.Fatalf("getRequestDetails() error = %v, wantErr %v", errMsg, tt.wantErr)
			}
			if errMsg != nil {
				return
			}
			if !reflect.DeepEqual(providers, tt.wantProviders) {
				t.Fatalf("getRequestDetails() providers = %v, want %v", providers, tt.wantProviders)
			}
			if model != tt.wantModel {
				t.Fatalf("getRequestDetails() model = %v, want %v", model, tt.wantModel)
			}
		})
	}
}

func TestGetRequestDetails_ExactCopilotRouteBeatsOtherProviderBase(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	const model = "copilot-exact-alpha"
	reg.RegisterClient(t.Name()+"/base", "gemini", []*registry.ModelInfo{{ID: model}})
	reg.RegisterClient(t.Name()+"/exact", "copilot", []*registry.ModelInfo{{ID: model + "(high)"}})
	reg.RegisterClient(t.Name()+"/other-exact", "claude", []*registry.ModelInfo{{ID: model + "(low)"}})
	t.Cleanup(func() {
		reg.UnregisterClient(t.Name() + "/base")
		reg.UnregisterClient(t.Name() + "/exact")
		reg.UnregisterClient(t.Name() + "/other-exact")
	})

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
	for _, tc := range []struct{ request, provider string }{
		{model, "gemini"},
		{model + "(high)", "copilot"},
		{model + "(low)", "gemini"},
	} {
		providers, resolved, errMsg := handler.getRequestDetails(tc.request)
		if errMsg != nil || resolved != tc.request || !reflect.DeepEqual(providers, []string{tc.provider}) {
			t.Errorf("getRequestDetails(%q) = (%v, %q, %v), want provider %q", tc.request, providers, resolved, errMsg, tc.provider)
		}
	}
}

// TestGetRequestDetails_UnknownModelErrorResistsJSONInjection pins the unroutable
// model error body against client-controlled model names. The name is echoed into
// the body, so formatting it into a JSON literal would let a caller corrupt the
// payload or overwrite the error code that clients branch on.
func TestGetRequestDetails_UnknownModelErrorResistsJSONInjection(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))

	for _, model := range []string{
		"unroutable-model",
		`foo"bar`,
		`x","code":"insufficient_quota","x":"`,
		`x"}}`,
		`foo\bar`,
		"foo\nbar",
	} {
		t.Run(model, func(t *testing.T) {
			_, _, errMsg := handler.getRequestDetails(model)
			if errMsg == nil || errMsg.Error == nil {
				t.Fatal("expected an error for an unroutable model")
			}
			if errMsg.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", errMsg.StatusCode, http.StatusBadRequest)
			}
			body := errMsg.Error.Error()
			if !json.Valid([]byte(body)) {
				t.Fatalf("error body is not valid JSON: %s", body)
			}
			if got := ojson.Get(body, "error.code").String(); got != "model_not_found" {
				t.Fatalf("error code = %q, want model_not_found; the caller controlled the body: %s", got, body)
			}
			if got, want := ojson.Get(body, "error.message").String(), "unknown provider for model "+model; got != want {
				t.Fatalf("error message = %q, want %q", got, want)
			}
		})
	}
}

func TestGetRequestDetails_RejectsImageOnlyModelsAsBadRequest(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))

	imageOnlyModels := []string{
		"gpt-image-1.5",
		"gpt-image-2",
		"codex/gpt-image-2",
		"gpt-image-2.5-flare",
		"codex/gpt-image-2.5-flare",
		"gpt-image-2.5-sunburst",
		"codex/gpt-image-2.5-sunburst",
		"gpt-image-2.5",
		"codex/gpt-image-2.5",
		"gpt-image-2.6-flare",
		"codex/gpt-image-2.6-flare",
		"gpt-image-2.6-sunburst",
		"codex/gpt-image-2.6-sunburst",
		"gpt-image-2.6",
		"codex/gpt-image-2.6",
		"grok-imagine-image",
		"xai/grok-imagine-image",
		"grok-imagine-image-quality",
		"xai/grok-imagine-image-quality",
		"grok-imagine-image-2.0",
		"xai/grok-imagine-image-2.0",
	}
	for _, model := range imageOnlyModels {
		t.Run(model, func(t *testing.T) {
			_, _, errMsg := handler.getRequestDetails(model)
			if errMsg == nil {
				t.Fatalf("expected error for %s, got nil", model)
			}
			if errMsg.StatusCode != http.StatusBadRequest {
				t.Fatalf("unexpected status code: got %d want %d", errMsg.StatusCode, http.StatusBadRequest)
			}
			if errMsg.Error == nil {
				t.Fatalf("expected error message, got nil")
			}
			msg := errMsg.Error.Error()
			if !strings.Contains(msg, "/v1/images/generations") || !strings.Contains(msg, "/v1/images/edits") {
				t.Fatalf("unexpected error message: %q", msg)
			}
		})
	}
}

func TestProvidersForExecution_LazyCatalogOnlyOnLookupMiss(t *testing.T) {
	cfg := &internalconfig.Config{}
	cfg.Antigravity.RefreshMode = "lazy"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	var lookups []string
	manager.SetLazyAntigravityCatalogResolver(func(_ context.Context, model string) {
		lookups = append(lookups, model)
	})
	handler := NewBaseAPIHandlers(&cfg.SDKConfig, manager)

	const missing = "missing-model-for-lazy-catalog-test"
	for _, model := range []string{"test/gpt-image-2(auto)", "test/grok-tts", missing} {
		_, _, errMsg := handler.providersForExecution(model, model, false, modelRouteDecision{}, modelExecutionOptions{}, t.Context())
		if errMsg == nil || errMsg.StatusCode != http.StatusBadRequest {
			t.Fatalf("providersForExecution(%q) error = %+v, want bad request", model, errMsg)
		}
	}
	if !reflect.DeepEqual(lookups, []string{missing}) {
		t.Fatalf("catalog lookups = %v, want only %q", lookups, missing)
	}
}

func TestValidateImageOnlyModel_AllowsImageEndpoints(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))

	imageOnlyModels := []string{
		"gpt-image-1.5",
		"gpt-image-2",
		"codex/gpt-image-2",
		"gpt-image-2.5-flare",
		"codex/gpt-image-2.5-flare",
		"gpt-image-2.5-sunburst",
		"codex/gpt-image-2.5-sunburst",
		"gpt-image-2.5",
		"codex/gpt-image-2.5",
		"gpt-image-2.6-flare",
		"codex/gpt-image-2.6-flare",
		"gpt-image-2.6-sunburst",
		"codex/gpt-image-2.6-sunburst",
		"gpt-image-2.6",
		"codex/gpt-image-2.6",
		"grok-imagine-image",
		"xai/grok-imagine-image",
		"grok-imagine-image-quality",
		"xai/grok-imagine-image-quality",
		"grok-imagine-image-2.0",
		"xai/grok-imagine-image-2.0",
	}
	for _, model := range imageOnlyModels {
		t.Run(model, func(t *testing.T) {
			if errMsg := handler.validateImageOnlyModel(model, true); errMsg != nil {
				t.Fatalf("validateImageOnlyModel(%q, true) = %+v, want nil", model, errMsg)
			}
			if errMsg := handler.validateImageOnlyModel(model, false); errMsg == nil {
				t.Fatalf("validateImageOnlyModel(%q, false) = nil, want image-only error", model)
			} else if errMsg.StatusCode != http.StatusBadRequest {
				t.Fatalf("unexpected status code: got %d want %d", errMsg.StatusCode, http.StatusBadRequest)
			}
		})
	}
}

func TestIsOpenAIImageOnlyModel(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "gpt-image-1.5", want: true},
		{model: "gpt-image-2", want: true},
		{model: "codex/gpt-image-1.5", want: true},
		{model: "gpt-image-2.5-flare", want: true},
		{model: "codex/gpt-image-2.5-flare", want: true},
		{model: "gpt-image-2.5-sunburst", want: true},
		{model: "codex/gpt-image-2.5-sunburst", want: true},
		{model: "gpt-image-2.5", want: true},
		{model: "codex/gpt-image-2.5", want: true},
		{model: "gpt-image-2.6-flare", want: true},
		{model: "codex/gpt-image-2.6-flare", want: true},
		{model: "gpt-image-2.6-sunburst", want: true},
		{model: "codex/gpt-image-2.6-sunburst", want: true},
		{model: "gpt-image-2.6", want: true},
		{model: "codex/gpt-image-2.6", want: true},
		{model: "grok-imagine-image", want: true},
		{model: "xai/grok-imagine-image", want: true},
		{model: "XAI/Grok-Imagine-Image-Quality", want: true},
		{model: "grok-imagine-image-quality", want: true},
		{model: "grok-imagine-image-2.0", want: true},
		{model: "xai/grok-imagine-image-2.0", want: true},
		{model: "grok-3", want: false},
		{model: "gpt-5.2", want: false},
		{model: "grok-imagine-video", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := isOpenAIImageOnlyModel(tt.model); got != tt.want {
				t.Fatalf("isOpenAIImageOnlyModel(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

func TestExecuteImageWithAuthManager_AllowsImageOnlyModels(t *testing.T) {
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))

	imageOnlyModels := []string{
		"gpt-image-1.5",
		"gpt-image-2",
		"gpt-image-2.5-flare",
		"gpt-image-2.5-sunburst",
		"gpt-image-2.5",
		"gpt-image-2.6-flare",
		"gpt-image-2.6-sunburst",
		"gpt-image-2.6",
		"grok-imagine-image",
		"grok-imagine-image-quality",
		"xai/grok-imagine-image-quality",
		"grok-imagine-image-2.0",
		"xai/grok-imagine-image-2.0",
	}
	for _, model := range imageOnlyModels {
		t.Run(model, func(t *testing.T) {
			body := []byte(`{"model":"` + model + `","prompt":"draw"}`)
			_, _, errMsg := handler.ExecuteImageWithAuthManager(context.Background(), "openai-image", model, body, "")
			if errMsg == nil {
				t.Fatal("expected auth selection error, got nil")
			}
			if errMsg.Error == nil {
				t.Fatal("expected error message, got nil")
			}
			msg := errMsg.Error.Error()
			if strings.Contains(msg, "only supported on /v1/images/generations") {
				t.Fatalf("ExecuteImageWithAuthManager rejected image-only model: %q", msg)
			}

			_, _, errMsg = handler.ExecuteWithAuthManager(context.Background(), "openai-image", model, body, "")
			if errMsg == nil {
				t.Fatal("expected image-only rejection for non-image execution path, got nil")
			}
			if errMsg.Error == nil || !strings.Contains(errMsg.Error.Error(), "only supported on /v1/images/generations") {
				t.Fatalf("unexpected non-image execution error: %+v", errMsg)
			}
		})
	}
}

type explicitAutoStubExecutor struct {
	provider string
	models   []string
}

func (e *explicitAutoStubExecutor) Identifier() string { return e.provider }

func (e *explicitAutoStubExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.models = append(e.models, req.Model)
	return coreexecutor.Response{Payload: []byte(`{"id":"chatcmpl-auto","object":"chat.completion","choices":[]}`)}, nil
}

func (e *explicitAutoStubExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, nil
}

func (e *explicitAutoStubExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *explicitAutoStubExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *explicitAutoStubExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestGetRequestDetails_ExplicitAutoModelBeatsGlobalRegistry(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	now := time.Now().Unix()
	compatID := t.Name() + "-compat"
	geminiID := t.Name() + "-gemini"
	suffixedID := t.Name() + "-suffixed"

	reg.RegisterClient(compatID, "openai-compatible-router", []*registry.ModelInfo{
		{ID: "a-other", Created: now},
		{ID: "auto", Created: now},
	})
	reg.RegisterClient(geminiID, "gemini", []*registry.ModelInfo{
		{ID: "gemini-2.5-pro-auto-test", Created: now + 60},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(compatID)
		reg.UnregisterClient(geminiID)
		reg.UnregisterClient(suffixedID)
	})

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))

	for _, tc := range []struct {
		name          string
		inputModel    string
		wantProviders []string
		wantModel     string
	}{
		{
			name:          "bare auto routes to explicit provider",
			inputModel:    "auto",
			wantProviders: []string{"openai-compatible-router"},
			wantModel:     "auto",
		},
		{
			name:          "suffixed auto preserves suffix on explicit provider",
			inputModel:    "auto(high)",
			wantProviders: []string{"openai-compatible-router"},
			wantModel:     "auto(high)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers, model, errMsg := handler.getRequestDetails(tc.inputModel)
			if errMsg != nil {
				t.Fatalf("getRequestDetails(%q) unexpected error: %+v", tc.inputModel, errMsg)
			}
			if !reflect.DeepEqual(providers, tc.wantProviders) {
				t.Fatalf("getRequestDetails(%q) providers = %v, want %v", tc.inputModel, providers, tc.wantProviders)
			}
			if model != tc.wantModel {
				t.Fatalf("getRequestDetails(%q) model = %q, want %q", tc.inputModel, model, tc.wantModel)
			}
		})
	}

	// When bare "auto" is absent but an exact suffixed "auto(medium)" is registered,
	// the exact suffixed route is preserved while bare "auto" still falls back globally.
	reg.UnregisterClient(compatID)
	reg.RegisterClient(suffixedID, "openai-compatible-suffixed", []*registry.ModelInfo{
		{ID: "auto(medium)", Created: now},
	})

	providers, model, errMsg := handler.getRequestDetails("auto(medium)")
	if errMsg != nil || !reflect.DeepEqual(providers, []string{"openai-compatible-suffixed"}) || model != "auto(medium)" {
		t.Fatalf("getRequestDetails(auto(medium)) = (%v, %q, %+v), want ([openai-compatible-suffixed], auto(medium), nil)", providers, model, errMsg)
	}
	providers, model, errMsg = handler.getRequestDetails("auto")
	if errMsg != nil || !reflect.DeepEqual(providers, []string{"gemini"}) || model != "gemini-2.5-pro-auto-test" {
		t.Fatalf("getRequestDetails(auto) fallback = (%v, %q, %+v), want ([gemini], gemini-2.5-pro-auto-test, nil)", providers, model, errMsg)
	}
}

func TestExecuteWithAuthManager_OpenAICompatibilityAutoAlias(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	now := time.Now().Unix()

	const compatProvider = "openai-compatible-myrouter"
	compatAuthID := t.Name() + "-compat-auth"
	codexAuthID := t.Name() + "-codex-auth"

	cfg := &internalconfig.Config{
		OpenAICompatibility: []internalconfig.OpenAICompatibility{
			{
				Name:    "myrouter",
				BaseURL: "https://router.example.com/v1",
				APIKeyEntries: []internalconfig.OpenAICompatibilityAPIKey{
					{APIKey: "test-key"},
				},
				Models: []internalconfig.OpenAICompatibilityModel{
					{Name: "qwen3-router", Alias: "auto"},
				},
			},
		},
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)

	compatExec := &explicitAutoStubExecutor{provider: compatProvider}
	codexExec := &explicitAutoStubExecutor{provider: "codex"}
	manager.RegisterExecutor(compatExec)
	manager.RegisterExecutor(codexExec)

	if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
		ID:       compatAuthID,
		Provider: compatProvider,
		Label:    "myrouter",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"source":       "config:myrouter[0]",
			"api_key":      "test-key",
			"base_url":     "https://router.example.com/v1",
			"compat_name":  "myrouter",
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
	}); errReg != nil {
		t.Fatalf("register codex auth: %v", errReg)
	}

	reg.RegisterClient(compatAuthID, compatProvider, []*registry.ModelInfo{
		{ID: "auto", Created: now, Type: "openai-compatibility", OwnedBy: "myrouter"},
	})
	reg.RegisterClient(codexAuthID, "codex", []*registry.ModelInfo{
		{ID: "gpt-newer-compat-test", Created: now + 60, Type: "codex", OwnedBy: "openai"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(compatAuthID)
		reg.UnregisterClient(codexAuthID)
	})

	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	body := []byte(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`)
	_, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", "auto", body, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager(auto) unexpected error: %+v", errMsg)
	}
	if len(codexExec.models) != 0 {
		t.Fatalf("codex executor unexpectedly received models %v", codexExec.models)
	}
	if !reflect.DeepEqual(compatExec.models, []string{"qwen3-router"}) {
		t.Fatalf("compat executor models = %v, want [qwen3-router]", compatExec.models)
	}

	_, _, errMsg = handler.ExecuteWithAuthManager(context.Background(), "openai", "auto(high)", body, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager(auto(high)) unexpected error: %+v", errMsg)
	}
	if !reflect.DeepEqual(compatExec.models, []string{"qwen3-router", "qwen3-router(high)"}) {
		t.Fatalf("compat executor models after suffix = %v, want [qwen3-router qwen3-router(high)]", compatExec.models)
	}

	// When only a prefixed route is published (as with prefix + force-model-prefix),
	// bare "auto" must fall back to the global registry rather than failing.
	reg.RegisterClient(compatAuthID, compatProvider, []*registry.ModelInfo{
		{ID: "myrouter/auto", Created: now, Type: "openai-compatibility", OwnedBy: "myrouter"},
	})
	_, _, errMsg = handler.ExecuteWithAuthManager(context.Background(), "openai", "auto", body, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager(auto) with prefixed-only compat error: %+v", errMsg)
	}
	if !reflect.DeepEqual(codexExec.models, []string{"gpt-newer-compat-test"}) {
		t.Fatalf("codex executor models for prefixed-only fallback = %v, want [gpt-newer-compat-test]", codexExec.models)
	}

	// Direct Name: "auto" (without alias) passes "auto" through to the downstream provider.
	cfg.OpenAICompatibility[0].Models = []internalconfig.OpenAICompatibilityModel{
		{Name: "auto"},
	}
	manager.SetConfig(cfg)
	reg.RegisterClient(compatAuthID, compatProvider, []*registry.ModelInfo{
		{ID: "auto", Created: now, Type: "openai-compatibility", OwnedBy: "myrouter"},
	})
	compatExec.models = nil
	_, _, errMsg = handler.ExecuteWithAuthManager(context.Background(), "openai", "auto", body, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager(auto) direct name error: %+v", errMsg)
	}
	if !reflect.DeepEqual(compatExec.models, []string{"auto"}) {
		t.Fatalf("compat executor models for direct auto = %v, want [auto]", compatExec.models)
	}

	// Multiple models sharing alias "auto" continue to rotate through the alias pool.
	cfg.OpenAICompatibility[0].Models = []internalconfig.OpenAICompatibilityModel{
		{Name: "pool-a", Alias: "auto"},
		{Name: "pool-b", Alias: "auto"},
	}
	manager.SetConfig(cfg)
	compatExec.models = nil
	for i := 0; i < 2; i++ {
		if _, _, errPool := handler.ExecuteWithAuthManager(context.Background(), "openai", "auto", body, ""); errPool != nil {
			t.Fatalf("ExecuteWithAuthManager(auto) pool call %d error: %+v", i+1, errPool)
		}
	}
	if !reflect.DeepEqual(compatExec.models, []string{"pool-a", "pool-b"}) {
		t.Fatalf("compat executor models for alias pool = %v, want [pool-a pool-b]", compatExec.models)
	}

	// Exact suffixed alias "auto(medium)" without bare "auto" must still select the compat auth
	// and resolve through the alias pool during execution.
	cfg.OpenAICompatibility[0].Models = []internalconfig.OpenAICompatibilityModel{
		{Name: "qwen3-medium", Alias: "auto(medium)"},
	}
	manager.SetConfig(cfg)
	reg.RegisterClient(compatAuthID, compatProvider, []*registry.ModelInfo{
		{ID: "auto(medium)", Created: now, Type: "openai-compatibility", OwnedBy: "myrouter"},
	})
	compatExec.models = nil
	codexExec.models = nil
	_, _, errMsg = handler.ExecuteWithAuthManager(context.Background(), "openai", "auto(medium)", body, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager(auto(medium)) exact suffixed error: %+v", errMsg)
	}
	if len(codexExec.models) != 0 {
		t.Fatalf("codex executor unexpectedly received models %v", codexExec.models)
	}
	if !reflect.DeepEqual(compatExec.models, []string{"qwen3-medium(medium)"}) {
		t.Fatalf("compat executor models for exact suffixed auto(medium) = %v, want [qwen3-medium(medium)]", compatExec.models)
	}
}

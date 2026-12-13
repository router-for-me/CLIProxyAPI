package cliproxy

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityAICodeProbeSkipsAPIKeyCredential(t *testing.T) {
	apiKeyAuth := &coreauth.Auth{
		ID:       "ag-static.json",
		Provider: "antigravity",
		ProxyURL: "http://127.0.0.1:1",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey,
		},
		Metadata: map[string]any{
			"type":          "antigravity",
			"auth_kind":     "apikey",
			"access_token":  "static-token",
			"refresh_token": "stray-refresh-token",
		},
	}
	if grant := coreauth.AntigravityRefreshGrant(apiKeyAuth); grant != "" {
		t.Fatalf("AntigravityRefreshGrant(apikey) = %q, want empty", grant)
	}
	svc := &Service{cfg: &config.Config{}}
	_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(context.Background(), apiKeyAuth, svc.cfg, config.AntigravityAICodeEndpointModeAuto, "http://127.0.0.1:1", "")
	if outcome != antigravityAICodeProbeSkipped {
		t.Fatalf("probeAntigravityAICodeControlPlane(apikey) outcome = %v, want skipped", outcome)
	}
}

func TestAntigravityAPIKeyOnlyAttributeSupportsModelProbeDiscovery(t *testing.T) {
	attrOnlyAG := &coreauth.Auth{
		ID:       "ag-attr-only-key.json",
		FileName: "ag-attr-only-key.json",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind:      coreauth.AuthKindAPIKey,
			coreauth.AttributeAPIKey:        "sk-ag-static-attr-only",
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":       "antigravity",
			"project_id": "proj-1",
		},
	}
	if got := coreauth.AntigravityAccessToken(attrOnlyAG); got != "sk-ag-static-attr-only" {
		t.Fatalf("AntigravityAccessToken(attr-only api_key) = %q, want sk-ag-static-attr-only", got)
	}
	if shouldSkipAntigravityModelProbe(attrOnlyAG, time.Now()) {
		t.Fatal("shouldSkipAntigravityModelProbe(attr-only api_key) = true, want false")
	}
}

func TestFileBackedPluginAuthDoesNotRegisterConfigOpenAICompatModels(t *testing.T) {
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:    "shared-compat-9043",
				BaseURL: "https://config.example/v1",
				Models:  []config.OpenAICompatibilityModel{{Name: "upstream-model", Alias: "config-compat-alias-9043"}},
			},
		},
	}
	svc := &Service{cfg: cfg}
	fileAuth := &coreauth.Auth{
		ID:       "file-compat-9043.json",
		FileName: "file-compat-9043.json",
		Provider: "shared-compat-9043",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind:      coreauth.AuthKindAPIKey,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
			coreauth.AttributePath:          "/auths/file-compat-9043.json",
			"compat_name":                   "shared-compat-9043",
		},
	}
	t.Cleanup(func() {
		GlobalModelRegistry().UnregisterClient(fileAuth.ID)
	})
	svc.registerModelsForAuth(context.Background(), fileAuth)
	if models := GlobalModelRegistry().GetModelsForClient(fileAuth.ID); len(models) != 0 {
		t.Fatalf("file-backed plugin auth registered config OpenAICompatibility models: got %d models, want 0", len(models))
	}

	// Existing plugin OAuth auths referencing a configured OpenAI-compatible provider must keep registering its models.
	pluginOAuthCompat := &coreauth.Auth{
		ID:       "plugin-oauth-compat-9043.json",
		FileName: "plugin-oauth-compat-9043.json",
		Provider: "plugin-provider",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind:      coreauth.AuthKindOAuth,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
			coreauth.AttributePath:          "/auths/plugin-oauth-compat-9043.json",
			"compat_name":                   "shared-compat-9043",
			"provider_key":                  "shared-compat-9043",
		},
		Metadata: map[string]any{
			"access_token":  "oauth-tok",
			"refresh_token": "oauth-rt",
		},
	}
	t.Cleanup(func() {
		GlobalModelRegistry().UnregisterClient(pluginOAuthCompat.ID)
	})
	svc.registerModelsForAuth(context.Background(), pluginOAuthCompat)
	if models := GlobalModelRegistry().GetModelsForClient(pluginOAuthCompat.ID); len(models) != 1 || models[0].ID != "config-compat-alias-9043" {
		t.Fatalf("plugin OAuth compat auth lost configured models: got %+v, want [config-compat-alias-9043]", models)
	}
}

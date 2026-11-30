package auth

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestPersistedAntigravityCatalogRequiresAllBindings(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	origClock := antigravityCatalogNow
	antigravityCatalogNow = func() time.Time { return now }
	t.Cleanup(func() { antigravityCatalogNow = origClock })
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = config.AntigravityAICodeEndpointModeV1Alpha
	auth := &Auth{ID: "persisted-exact-route", Provider: "antigravity", Attributes: map[string]string{"baseUrl": "https://catalog.example.invalid"}, Metadata: map[string]any{
		"access_token": "fixture", "refresh_token": "grant-a", "project_id": "example-project", "aicode_scope_granted": true,
	}}
	route, endpoint := antigravityPersistedCatalogRoute(auth, cfg)
	data := map[string]any{
		"model_ids": []string{"model-a"}, "project_id": "example-project", "endpoint": "https://catalog.example.invalid",
		"route_fingerprint": route, "grant_fingerprint": AntigravityAuthGrantFingerprint(auth),
		"updated_at": now.Add(-time.Minute).Format(time.RFC3339), "expires_at": now.Add(time.Hour).Format(time.RFC3339),
		"aicode_catalog_endpoint": AntigravityAICodeEndpointFingerprint(endpoint),
		"aicode_user_tier":        "verified-tier", "aicode_user_tier_endpoint": AntigravityAICodeEndpointFingerprint(endpoint),
		"aicode_experiences": map[string]any{"model-a": "exp-model-a"}, "aicode_flags_loaded": true,
		"aicode_experiment_flags": map[string]any{AntigravityAICodeFlagUseJetskiEndpoint: true},
		"aicode_surface_config":   map[string]any{"audio_transcription_experiences": map[string]any{"default_experience": "exp-audio"}},
	}
	auth.Metadata["antigravity_capability_hints"] = data
	got := SelectAntigravityModel(t.Context(), auth, "model-a", "", cfg)
	if got.AICodeExperience != "exp-model-a" || got.AICodeUserTier != "verified-tier" || !got.AICodeJetskiEnabled || got.AICodeSurfaceConfig.DefaultExperienceForRequestType("audio_transcription") != "exp-audio" {
		t.Fatalf("verified metadata not restored: %+v", got)
	}
	for _, field := range []string{"grant_fingerprint", "project_id", "route_fingerprint", "endpoint", "aicode_catalog_endpoint", "expires_at"} {
		t.Run(field, func(t *testing.T) {
			old := data[field]
			data[field] = "mismatch"
			defer func() { data[field] = old }()
			got := SelectAntigravityModel(t.Context(), auth, "model-a", "", cfg)
			if got.AICodeExperience != "" || got.AICodeUserTier != "" || got.AICodeFlagsLoaded {
				t.Fatalf("restored mismatched %s: %+v", field, got)
			}
		})
	}
	for _, name := range []string{"model-not-listed", ""} {
		if got := SelectAntigravityModel(t.Context(), auth, name, "", cfg); got.AICodeFlagsLoaded {
			t.Fatalf("restored context for %q: %+v", name, got)
		}
	}
	auth.RequiresSignIn = true
	if got := SelectAntigravityModel(t.Context(), auth, "model-a", "", cfg); got.AICodeFlagsLoaded {
		t.Fatal("restored context for credential requiring sign-in")
	}
}

func TestAntigravityCurrentScopeDenialWinsOverHistoricalScope(t *testing.T) {
	old := map[string]any{"aicode_scope_granted": true, "scope": antigravity.AICodeScope, "antigravity_capability_hints": map[string]any{"aicode_flags_loaded": true}}
	legacy := &Auth{Provider: "antigravity", Metadata: map[string]any{"scope": antigravity.AICodeScope}}
	if !authMetadataHasAntigravityScope(legacy) {
		t.Fatal("missing current evidence should still read the scope on unmerged legacy records")
	}
	legacy.Metadata["aicode_scope_granted"] = false
	if authMetadataHasAntigravityScope(legacy) {
		t.Fatal("explicit denial was overridden by historical scope")
	}
	current := &Auth{Provider: "antigravity", Metadata: map[string]any{"aicode_scope_granted": false}}
	MergeExistingAuthMetadata(current, old)
	if _, exists := current.Metadata["scope"]; exists || current.Metadata["aicode_scope_granted"] != false || authMetadataHasAntigravityScope(current) || current.Metadata["antigravity_capability_hints"] != nil {
		t.Fatalf("merge restored historical grant fields: %v", current.Metadata)
	}
}

func TestAntigravityCatalogCredentialAliasesAndAdminEndpoints(t *testing.T) {
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", "")
	auth := &Auth{ID: "scoped-credits-fixture", Provider: "antigravity", Metadata: map[string]any{"baseUrl": "https://untrusted.invalid", "base_urls": []any{"https://untrusted.invalid"}, "token": map[string]any{"refresh_token": "grant-a"}}}
	if got := AntigravityModelProbeBaseURLs(auth)[0]; got != antigravity.DailyAPIEndpoint {
		t.Fatalf("used metadata URL: %s", got)
	}
	auth.Attributes = map[string]string{"baseUrls": "http://untrusted.invalid, https://configured.invalid"}
	if got := AntigravityModelProbeBaseURLs(auth)[0]; got != "https://configured.invalid" {
		t.Fatalf("did not use validated admin URL: %s", got)
	}
	if got := AntigravityRefreshGrant(auth); got != "grant-a" {
		t.Fatalf("nested grant = %q", got)
	}
	t.Cleanup(func() { EvictAntigravityCreditsHint(auth.ID) })
	SetAntigravityCreditsHintForAuth(auth, AntigravityCreditsHint{Known: true, Available: true})
	if got, ok := GetAntigravityCreditsHintForAuth(auth); !ok || !got.Known {
		t.Fatal("credential-scoped hint was not stored")
	}
	other := auth.Clone()
	other.Metadata["refreshToken"] = "grant-b"
	if _, ok := GetAntigravityCreditsHintForAuth(other); ok {
		t.Fatal("hint crossed grants at epoch zero")
	}
	EvictAntigravityCreditsHint(auth.ID)
	if _, ok := GetAntigravityCreditsHintForAuth(auth); ok {
		t.Fatal("credential hint survived eviction")
	}
}

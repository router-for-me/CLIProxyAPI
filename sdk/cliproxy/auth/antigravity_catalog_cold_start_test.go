package auth

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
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

func TestSelectAntigravityModelLocalKVMismatchedSnapshotFallsBackToPersistedCatalog(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	origClock := antigravityCatalogNow
	antigravityCatalogNow = func() time.Time { return now }
	t.Cleanup(func() { antigravityCatalogNow = origClock })

	newFixture := func(id string) (*Auth, *config.Config, string) {
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = config.AntigravityAICodeEndpointModeV1Alpha
		auth := &Auth{
			ID:         id,
			Provider:   "antigravity",
			Attributes: map[string]string{"baseUrl": "https://catalog.example.invalid"},
			Metadata: map[string]any{
				"access_token":         "fixture",
				"refresh_token":        "grant-current",
				"project_id":           "example-project",
				"aicode_scope_granted": true,
			},
			antigravityEnumRegistration: "reg-current",
		}
		route, endpoint := antigravityPersistedCatalogRoute(auth, cfg)
		auth.Metadata["antigravity_capability_hints"] = map[string]any{
			"model_ids":                 []string{"model-a"},
			"project_id":                "example-project",
			"endpoint":                  "https://catalog.example.invalid",
			"route_fingerprint":         route,
			"grant_fingerprint":         AntigravityAuthGrantFingerprint(auth),
			"updated_at":                now.Add(-time.Minute).Format(time.RFC3339),
			"expires_at":                now.Add(time.Hour).Format(time.RFC3339),
			"deprecated_model_reroutes": map[string]any{"model-legacy": "model-a"},
			"deprecated_model_enums":    map[string]any{"model-legacy": "MODEL_PERSISTED_A"},
			"aicode_catalog_endpoint":   AntigravityAICodeEndpointFingerprint(endpoint),
			"aicode_user_tier":          "verified-tier",
			"aicode_user_tier_endpoint": AntigravityAICodeEndpointFingerprint(endpoint),
			"aicode_experiences":        map[string]any{"model-a": "exp-model-a"},
			"aicode_flags_loaded":       true,
			"aicode_experiment_flags":   map[string]any{AntigravityAICodeFlagUseJetskiEndpoint: true},
			"aicode_surface_config": map[string]any{
				"audio_transcription_experiences": map[string]any{"default_experience": "exp-audio"},
			},
			"adaptiveThinkingModelIds": []string{"model-a"},
			"modelThinkingLevels":      map[string]any{"model-a": "high"},
		}
		key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
		return auth, cfg, key
	}

	openLocalKV := func(t *testing.T, name string) kvstore.KVClient {
		t.Helper()
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), name+".db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})
		client, active, errClient := kvstore.CurrentKVClient()
		if errClient != nil || !active || client == nil {
			t.Fatalf("CurrentKVClient() = (%v, %v, %v), want active client", client, active, errClient)
		}
		return client
	}

	assertPersistedRestored := func(t *testing.T, auth *Auth, cfg *config.Config) {
		t.Helper()
		got := SelectAntigravityModel(t.Context(), auth, "model-a", "", cfg)
		if got.AICodeExperience != "exp-model-a" ||
			got.AICodeUserTier != "verified-tier" ||
			!got.AICodeJetskiEnabled ||
			!got.AICodeFlagsLoaded ||
			got.AICodeSurfaceConfig.DefaultExperienceForRequestType("audio_transcription") != "exp-audio" ||
			!got.AdaptiveThinking ||
			got.ModelThinkingLevel != "high" {
			t.Fatalf("persisted catalog fallback not restored: %+v", got)
		}
		rerouted := SelectAntigravityModel(t.Context(), auth, "model-legacy", "", cfg)
		if rerouted.ID != "model-a" || rerouted.Enum != "MODEL_PERSISTED_A" || rerouted.AICodeExperience != "exp-model-a" {
			t.Fatalf("persisted deprecated reroute not restored: %+v", rerouted)
		}
	}

	t.Run("mismatched_registration", func(t *testing.T) {
		client := openLocalKV(t, "mismatched-registration")
		auth, cfg, key := newFixture("kv-mismatched-registration")
		staleDoc := ojson.NewDocString("{}")
		_ = staleDoc.Set("scope", antigravityLocalModelEnumScope(auth))
		_ = staleDoc.Set("registration", "reg-previous")
		_ = staleDoc.Set("models", map[string]string{"model-a": "MODEL_STALE_REG"})
		if okSet, errSet := client.KVSet(t.Context(), key, staleDoc.Bytes(), kvstore.KVSetOptions{PX: antigravityModelEnumTTL}); errSet != nil || !okSet {
			t.Fatalf("KVSet() = (%v, %v), want (true, nil)", okSet, errSet)
		}
		assertPersistedRestored(t, auth, cfg)
	})

	t.Run("mismatched_scope", func(t *testing.T) {
		client := openLocalKV(t, "mismatched-scope")
		auth, cfg, key := newFixture("kv-mismatched-scope")
		staleDoc := ojson.NewDocString("{}")
		_ = staleDoc.Set("scope", "stale-scope-from-prior-grant")
		_ = staleDoc.Set("registration", auth.antigravityEnumRegistration)
		_ = staleDoc.Set("models", map[string]string{"model-a": "MODEL_STALE_SCOPE"})
		if okSet, errSet := client.KVSet(t.Context(), key, staleDoc.Bytes(), kvstore.KVSetOptions{PX: antigravityModelEnumTTL}); errSet != nil || !okSet {
			t.Fatalf("KVSet() = (%v, %v), want (true, nil)", okSet, errSet)
		}
		assertPersistedRestored(t, auth, cfg)
	})

	t.Run("corrupt_kv_snapshot_fails_closed", func(t *testing.T) {
		client := openLocalKV(t, "corrupt-snapshot")
		auth, cfg, key := newFixture("kv-corrupt-snapshot")
		if okSet, errSet := client.KVSet(t.Context(), key, []byte("{corrupt"), kvstore.KVSetOptions{PX: antigravityModelEnumTTL}); errSet != nil || !okSet {
			t.Fatalf("KVSet() = (%v, %v), want (true, nil)", okSet, errSet)
		}
		got := SelectAntigravityModel(t.Context(), auth, "model-a", "", cfg)
		if got.AICodeExperience != "" || got.AICodeUserTier != "" || got.AICodeFlagsLoaded || got.AdaptiveThinking {
			t.Fatalf("corrupt KV snapshot unexpectedly fell back to persisted hints: %+v", got)
		}
	})

	t.Run("unavailable_kv_fails_closed", func(t *testing.T) {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})
		if errConfigure := kvstore.ConfigureLocal(true, t.TempDir()); errConfigure == nil {
			t.Fatal("ConfigureLocal(dir) = nil, want open error")
		}
		auth, cfg, _ := newFixture("kv-unavailable")
		got := SelectAntigravityModel(t.Context(), auth, "model-a", "", cfg)
		if got.AICodeExperience != "" || got.AICodeUserTier != "" || got.AICodeFlagsLoaded || got.AdaptiveThinking {
			t.Fatalf("unavailable KV unexpectedly fell back to persisted hints: %+v", got)
		}
	})

	t.Run("matched_kv_snapshot_with_stale_route_skips_persisted_fallback", func(t *testing.T) {
		client := openLocalKV(t, "matched-stale-route")
		auth, cfg, key := newFixture("kv-matched-stale-route")
		doc := ojson.NewDocString("{}")
		_ = doc.Set("scope", antigravityLocalModelEnumScope(auth))
		_ = doc.Set("registration", auth.antigravityEnumRegistration)
		_ = doc.Set("models", map[string]string{"model-a": "MODEL_KV_MATCHED"})
		_ = doc.Set("routeFingerprint", "stale-route-fingerprint")
		_ = doc.Set("aicodeUserTier", "stale-kv-tier")
		_ = doc.Set("aicodeFlagsLoaded", true)
		if okSet, errSet := client.KVSet(t.Context(), key, doc.Bytes(), kvstore.KVSetOptions{PX: antigravityModelEnumTTL}); errSet != nil || !okSet {
			t.Fatalf("KVSet() = (%v, %v), want (true, nil)", okSet, errSet)
		}
		got := SelectAntigravityModel(t.Context(), auth, "model-a", "", cfg)
		if got.Enum != "MODEL_KV_MATCHED" || got.AICodeUserTier != "" || got.AICodeFlagsLoaded || got.AICodeExperience != "" {
			t.Fatalf("matched KV snapshot with stale route = %+v, want Enum=MODEL_KV_MATCHED and empty AICode metadata", got)
		}
	})
}

// The route a saved catalog is checked against ignores a static header:User-Agent, as on dev, so it matches the
// route fingerprint the probes save (the credential's user_agent).
func TestAntigravityPersistedCatalogRouteIgnoresStaticCustomUserAgent(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	const mac = "antigravity/2.36.0 darwin/arm64"
	plain := &Auth{ID: "catalog-route-plain", Provider: "antigravity", Attributes: map[string]string{"user_agent": mac}}
	withHeader := &Auth{ID: "catalog-route-header", Provider: "antigravity", Attributes: map[string]string{
		"user_agent": mac, "header:User-Agent": "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64)",
	}}
	want := AntigravityCatalogRouteFingerprint("", mac)
	for name, auth := range map[string]*Auth{"plain": plain, "header": withHeader} {
		if route, _ := antigravityPersistedCatalogRoute(auth, &config.Config{}); route != want {
			t.Fatalf("%s persisted route = %q, want %q", name, route, want)
		}
	}
}

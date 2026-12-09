package auth

import (
	"path/filepath"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestSelectAntigravityModel_BaseGroupDefaultFallback(t *testing.T) {
	run := func(t *testing.T, useKV bool) {
		if useKV {
			if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); errConfigure != nil {
				t.Fatal(errConfigure)
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})
		}

		auth := &Auth{
			ID:       "antigravity-group-default-" + t.Name(),
			Provider: "antigravity",
			Metadata: map[string]any{"email": "user@example.com"},
		}
		models := map[string]string{
			"gemini-4-neon-low":     "MODEL_GEMINI_4_NEON_LOW",
			"gemini-4-neon-medium":  "MODEL_GEMINI_4_NEON_MEDIUM",
			"gemini-4-neon-high":    "MODEL_GEMINI_4_NEON_HIGH",
			"direct-and-group":      "MODEL_DIRECT",
			"direct-and-group-high": "MODEL_DIRECT_HIGH",
		}
		groups := map[string]map[string]int{
			"gemini-4-neon": {
				"low":    65536,
				"medium": 65536,
				"high":   65536,
			},
			"direct-and-group": {
				"high": 32768,
			},
		}
		webSearch := map[string]bool{
			"gemini-4-neon-medium": true,
			"gemini-4-neon-high":   true,
		}
		StoreAntigravityModelCatalogFull(t.Context(), auth, models, groups, webSearch, nil, nil, nil)

		// Omitted thinking level selects preferred default (medium).
		sel := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "", nil)
		if sel.ID != "gemini-4-neon-medium" || sel.Enum != "MODEL_GEMINI_4_NEON_MEDIUM" || sel.MaxOutputTokens != 65536 || !sel.WebSearch {
			t.Fatalf("omitted level selection = %+v, want gemini-4-neon-medium", sel)
		}

		// Explicit level selects matching variant.
		selHigh := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "high", nil)
		if selHigh.ID != "gemini-4-neon-high" || selHigh.Enum != "MODEL_GEMINI_4_NEON_HIGH" {
			t.Fatalf("high level selection = %+v, want gemini-4-neon-high", selHigh)
		}

		// Unmatched level on a virtual group falls back to preferred default.
		selUnmatched := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "minimal", nil)
		if selUnmatched.ID != "gemini-4-neon-medium" || selUnmatched.Enum != "MODEL_GEMINI_4_NEON_MEDIUM" {
			t.Fatalf("unmatched level selection = %+v, want gemini-4-neon-medium", selUnmatched)
		}

		// Excluded medium falls back to next preferred eligible variant (high).
		cfgExcludeMed := &internalconfig.Config{
			OAuthExcludedModels: map[string][]string{
				"antigravity": {"gemini-4-neon-medium"},
			},
		}
		selExcludeMed := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "", cfgExcludeMed)
		if selExcludeMed.ID != "gemini-4-neon-high" || selExcludeMed.Enum != "MODEL_GEMINI_4_NEON_HIGH" {
			t.Fatalf("excluded-medium selection = %+v, want gemini-4-neon-high", selExcludeMed)
		}

		// Model with its own direct enum keeps it when thinking level is omitted.
		selDirect := SelectAntigravityModel(t.Context(), auth, "direct-and-group", "", nil)
		if selDirect.ID != "direct-and-group" || selDirect.Enum != "MODEL_DIRECT" {
			t.Fatalf("direct model selection = %+v, want direct-and-group/MODEL_DIRECT", selDirect)
		}
	}

	t.Run("in_memory_lru", func(t *testing.T) { run(t, false) })
	t.Run("local_kv", func(t *testing.T) { run(t, true) })
}

func TestSelectAntigravityModel_CustomFallbackSuffixMatchesSelectedEnum(t *testing.T) {
	run := func(t *testing.T, useKV bool) {
		if useKV {
			if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); errConfigure != nil {
				t.Fatal(errConfigure)
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})
		}

		auth := &Auth{
			ID:       "antigravity-custom-suffix-" + t.Name(),
			Provider: "antigravity",
			Metadata: map[string]any{"email": "user@example.com"},
		}
		models := map[string]string{
			"demo-alpha": "MODEL_DEMO_ALPHA",
			"demo-beta":  "MODEL_DEMO_BETA",
			"demo-gamma": "MODEL_DEMO_GAMMA",
			"demo-delta": "MODEL_DEMO_DELTA",
		}
		groups := map[string]map[string]int{
			"demo": {
				"alpha": 16384,
				"beta":  32768,
				"gamma": 49152,
				"delta": 65536,
			},
		}
		StoreAntigravityModelCatalogFull(t.Context(), auth, models, groups, nil, nil, nil, nil)

		for range 50 {
			sel := SelectAntigravityModel(t.Context(), auth, "demo", "", nil)
			if sel.ID != "demo-alpha" || sel.Enum != "MODEL_DEMO_ALPHA" || sel.MaxOutputTokens != 16384 {
				t.Fatalf("custom suffix fallback = %+v, want demo-alpha / MODEL_DEMO_ALPHA / 16384", sel)
			}
		}
	}

	t.Run("in_memory_lru", func(t *testing.T) { run(t, false) })
	t.Run("local_kv", func(t *testing.T) { run(t, true) })
}

func TestSelectAntigravityModel_PersistedThinkingGroupsFallback(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	origClock := antigravityCatalogNow
	antigravityCatalogNow = func() time.Time { return now }
	t.Cleanup(func() { antigravityCatalogNow = origClock })

	cfg := &internalconfig.Config{}
	cfg.Antigravity.AICodeEndpointMode = internalconfig.AntigravityAICodeEndpointModeV1Alpha
	auth := &Auth{
		ID:         "persisted-thinking-group-fallback",
		Provider:   "antigravity",
		Attributes: map[string]string{"baseUrl": "https://catalog.example.invalid"},
		Metadata: map[string]any{
			"access_token":         "fixture",
			"refresh_token":        "grant-persisted-group",
			"project_id":           "example-project",
			"aicode_scope_granted": true,
		},
	}
	route, endpoint := antigravityPersistedCatalogRoute(auth, cfg)
	auth.Metadata["antigravity_capability_hints"] = map[string]any{
		"model_ids": []string{
			"gemini-4-neon-low",
			"gemini-4-neon-medium",
			"gemini-4-neon-high",
			"direct-and-group",
			"direct-and-group-high",
		},
		"thinking_groups": map[string]any{
			"gemini-4-neon": map[string]any{
				"low":    65536,
				"medium": 65536,
				"high":   65536,
			},
			"direct-and-group": map[string]any{
				"high": 32768,
			},
		},
		"thinking_web_search": map[string]any{
			"gemini-4-neon-medium": true,
			"gemini-4-neon-high":   true,
		},
		"project_id":                "example-project",
		"endpoint":                  "https://catalog.example.invalid",
		"route_fingerprint":         route,
		"grant_fingerprint":         AntigravityAuthGrantFingerprint(auth),
		"updated_at":                now.Add(-time.Minute).Format(time.RFC3339),
		"expires_at":                now.Add(time.Hour).Format(time.RFC3339),
		"aicode_catalog_endpoint":   AntigravityAICodeEndpointFingerprint(endpoint),
		"aicode_user_tier":          "verified-tier",
		"aicode_user_tier_endpoint": AntigravityAICodeEndpointFingerprint(endpoint),
		"aicode_experiences": map[string]any{
			"gemini-4-neon-medium": "exp-neon-med",
			"gemini-4-neon-high":   "exp-neon-high",
		},
	}

	sel := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "", cfg)
	if sel.ID != "gemini-4-neon-medium" || sel.MaxOutputTokens != 65536 || !sel.WebSearch || sel.AICodeExperience != "exp-neon-med" {
		t.Fatalf("persisted default fallback = %+v, want gemini-4-neon-medium / 65536 / ws=true / exp-neon-med", sel)
	}

	selHigh := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "high", cfg)
	if selHigh.ID != "gemini-4-neon-high" || selHigh.MaxOutputTokens != 65536 || !selHigh.WebSearch || selHigh.AICodeExperience != "exp-neon-high" {
		t.Fatalf("persisted explicit level = %+v, want gemini-4-neon-high / 65536 / ws=true / exp-neon-high", selHigh)
	}

	selUnmatched := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "minimal", cfg)
	if selUnmatched.ID != "gemini-4-neon-medium" || selUnmatched.MaxOutputTokens != 65536 {
		t.Fatalf("persisted unmatched level = %+v, want gemini-4-neon-medium", selUnmatched)
	}

	cfgExcludeMed := &internalconfig.Config{
		OAuthExcludedModels: map[string][]string{
			"antigravity": {"gemini-4-neon-medium"},
		},
	}
	cfgExcludeMed.Antigravity.AICodeEndpointMode = internalconfig.AntigravityAICodeEndpointModeV1Alpha
	selExcludeMed := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "", cfgExcludeMed)
	if selExcludeMed.ID != "gemini-4-neon-high" || selExcludeMed.AICodeExperience != "exp-neon-high" {
		t.Fatalf("persisted excluded-medium fallback = %+v, want gemini-4-neon-high", selExcludeMed)
	}

	selDirect := SelectAntigravityModel(t.Context(), auth, "direct-and-group", "", cfg)
	if selDirect.ID != "direct-and-group" {
		t.Fatalf("persisted direct model = %+v, want direct-and-group", selDirect)
	}
}

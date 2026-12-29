package auth

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestSelectAntigravityModelBareGeminiFamilyInMemoryAndPersistedIssue9082(t *testing.T) {
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})

	t.Run("in_memory_snapshot_resolves_level_and_default_and_tiered", func(t *testing.T) {
		auth := &Auth{
			ID:                          "issue-9082-in-memory",
			Provider:                    "antigravity",
			Attributes:                  make(map[string]string),
			Metadata:                    map[string]any{"refresh_token": "refresh-in-memory-9082"},
			antigravityEnumRegistration: "reg-9082-mem",
		}
		models := map[string]string{
			"gemini-4-neon-low":       "MODEL_PLACEHOLDER_M534",
			"gemini-4-neon-medium":    "MODEL_PLACEHOLDER_M533",
			"gemini-4-neon-high":      "MODEL_PLACEHOLDER_M532",
			"gemini-4-neon-xhigh":     "MODEL_PLACEHOLDER_M535",
			"gemini-3.8-flash-tiered": "MODEL_PLACEHOLDER_M323",
		}
		groups := map[string]map[string]int{
			"gemini-4-neon": {"low": 65536, "medium": 65536, "high": 65536, "xhigh": 65536},
		}
		if !StoreAntigravityModelCatalog(t.Context(), auth, models, groups, nil) {
			t.Fatal("StoreAntigravityModelCatalog() = false")
		}

		selDefault := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "", nil)
		if selDefault.ID != "gemini-4-neon-high" || selDefault.Enum != "MODEL_PLACEHOLDER_M532" || !selDefault.WebSearch || selDefault.MaxOutputTokens != 0 {
			t.Fatalf("SelectAntigravityModel(bare default) = %+v, want gemini-4-neon-high / M532 / WebSearch=true / MaxOutputTokens=0", selDefault)
		}

		selLow := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "low", nil)
		if selLow.ID != "gemini-4-neon-low" || selLow.Enum != "MODEL_PLACEHOLDER_M534" || !selLow.WebSearch || selLow.MaxOutputTokens != 65536 {
			t.Fatalf("SelectAntigravityModel(bare low) = %+v, want gemini-4-neon-low / M534 / WebSearch=true / MaxOutputTokens=65536", selLow)
		}

		selTiered := SelectAntigravityModel(t.Context(), auth, "gemini-3.8-flash", "high", nil)
		if selTiered.ID != "gemini-3.8-flash-tiered" || selTiered.Enum != "MODEL_PLACEHOLDER_M323" || !selTiered.WebSearch {
			t.Fatalf("SelectAntigravityModel(bare tiered fallback) = %+v, want gemini-3.8-flash-tiered / M323 / WebSearch=true", selTiered)
		}

		// Non-Gemini bare IDs must remain untouched.
		selNonGemini := SelectAntigravityModel(t.Context(), auth, "claude-opus-5-5", "", nil)
		if selNonGemini.ID != "claude-opus-5-5" || selNonGemini.Enum != "" {
			t.Fatalf("SelectAntigravityModel(non-gemini bare) = %+v, want unchanged", selNonGemini)
		}
	})

	t.Run("persisted_metadata_fallback_resolves_bare_gemini_family", func(t *testing.T) {
		cfg := &config.Config{}
		auth := &Auth{
			ID:         "issue-9082-persisted-fallback",
			Provider:   "antigravity",
			Attributes: map[string]string{"baseUrl": "https://catalog.example.invalid"},
			Metadata: map[string]any{
				"access_token":  "token-persisted-9082",
				"refresh_token": "refresh-persisted-9082",
				"project_id":    "proj-9082",
			},
			antigravityEnumRegistration: "reg-9082-persisted",
		}
		now := time.Now().UTC()
		routeFP, _ := antigravityPersistedCatalogRoute(auth, cfg)
		grantFP := AntigravityAuthGrantFingerprint(auth)
		auth.Metadata["antigravity_capability_hints"] = map[string]any{
			"project_id":           "proj-9082",
			"endpoint":             "https://catalog.example.invalid",
			"route_fingerprint":    routeFP,
			"grant_fingerprint":    grantFP,
			"updated_at":           now.Format(time.RFC3339),
			"expires_at":           now.Add(time.Hour).Format(time.RFC3339),
			"model_ids":            []any{"gemini-4-neon-low", "gemini-4-neon-high", "gemini-3.8-flash-tiered"},
			"web_search_model_ids": []any{"gemini-4-neon-low", "gemini-4-neon-high", "gemini-3.8-flash-tiered"},
		}

		selLow := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "low", cfg)
		if selLow.ID != "gemini-4-neon-low" || !selLow.WebSearch {
			t.Fatalf("persisted SelectAntigravityModel(bare low) = %+v, want gemini-4-neon-low / WebSearch=true", selLow)
		}

		selDefault := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "", cfg)
		if selDefault.ID != "gemini-4-neon-high" || !selDefault.WebSearch {
			t.Fatalf("persisted SelectAntigravityModel(bare default) = %+v, want gemini-4-neon-high / WebSearch=true", selDefault)
		}

		selTiered := SelectAntigravityModel(t.Context(), auth, "gemini-3.8-flash", "", cfg)
		if selTiered.ID != "gemini-3.8-flash-tiered" || !selTiered.WebSearch {
			t.Fatalf("persisted SelectAntigravityModel(bare tiered) = %+v, want gemini-3.8-flash-tiered / WebSearch=true", selTiered)
		}
		// Non-canonical level like "sonar" must not concatenate to gemini-4-neon-sonar in persisted fallback.
		selNonCanon := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "sonar", cfg)
		if selNonCanon.ID != "gemini-4-neon-high" {
			t.Fatalf("persisted SelectAntigravityModel(bare sonar) = %+v, want fallback gemini-4-neon-high", selNonCanon)
		}

		// Persisted unavailable_model_ids must prevent bare family resolution.
		auth.Metadata["antigravity_capability_hints"].(map[string]any)["unavailable_model_ids"] = []any{"gemini-4-neon"}
		selBlocked := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "low", cfg)
		if selBlocked.ID != "gemini-4-neon" || selBlocked.BareGeminiResolved {
			t.Fatalf("persisted SelectAntigravityModel(unavailable bare) = %+v, want unresolved gemini-4-neon", selBlocked)
		}
	})

	t.Run("thinking_groups_enforce_nonzero_target_and_ungrouped_rejects_noncanonical_level", func(t *testing.T) {
		auth := &Auth{
			ID:         "issue-9082-group-eligibility",
			Provider:   "antigravity",
			Attributes: make(map[string]string),
			Metadata: map[string]any{
				"refresh_token": "refresh-group-9082",
			},
			antigravityEnumRegistration: "reg-9082-group",
		}
		if !StoreAntigravityModelCatalogWithCapabilities(
			t.Context(),
			auth,
			map[string]string{
				"gemini-4-neon-high":      "MODEL_M532",
				"gemini-4-neon-low":       "MODEL_M534",
				"gemini-4-neon-xhigh":     "MODEL_M535",
				"gemini-4-hydrogen-high":  "MODEL_M600",
				"gemini-4-hydrogen-sonar": "MODEL_M601",
			},
			map[string]map[string]int{
				// high has limit 0 (non-target); xhigh is NOT listed in group; only low is target-eligible.
				"gemini-4-neon": {"high": 0, "low": 65536},
			},
			nil,
			nil,
			nil,
			nil,
			nil,
		) {
			t.Fatal("StoreAntigravityModelCatalogWithCapabilities() = false")
		}

		// Default fallback must skip zero-limit high and undeclared xhigh, selecting low.
		selDefault := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "", nil)
		if selDefault.ID != "gemini-4-neon-low" || selDefault.Enum != "MODEL_M534" {
			t.Fatalf("grouped zero-limit default = %+v, want gemini-4-neon-low", selDefault)
		}

		// Explicit request for undeclared xhigh must NOT bypass the group declaration.
		selUndeclared := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon", "xhigh", nil)
		if selUndeclared.ID != "gemini-4-neon-low" || selUndeclared.Enum != "MODEL_M534" {
			t.Fatalf("grouped undeclared xhigh = %+v, want fallback gemini-4-neon-low", selUndeclared)
		}

		// Ungrouped gemini-4-hydrogen must ignore non-canonical level "sonar" and pick canonical -high.
		selNonCanon := SelectAntigravityModel(t.Context(), auth, "gemini-4-hydrogen", "sonar", nil)
		if selNonCanon.ID != "gemini-4-hydrogen-high" || selNonCanon.Enum != "MODEL_M600" {
			t.Fatalf("ungrouped non-canonical sonar = %+v, want gemini-4-hydrogen-high", selNonCanon)
		}
	})

	t.Run("enumless_and_mixed_catalog_models_resolve_in_memory_and_local_kv", func(t *testing.T) {
		for _, mode := range []string{"memory", "local-kv"} {
			t.Run(mode, func(t *testing.T) {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Fatal(errShutdown)
				}
				if mode == "local-kv" {
					if errCfg := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "enumless-9082.db")); errCfg != nil {
						t.Fatal(errCfg)
					}
				}
				t.Cleanup(func() {
					if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
						t.Error(errShutdown)
					}
				})

				auth := &Auth{
					ID:                          "issue-9082-enumless-" + mode,
					Provider:                    "antigravity",
					Attributes:                  make(map[string]string),
					Metadata:                    map[string]any{"refresh_token": "refresh-enumless-" + mode},
					antigravityEnumRegistration: "reg-enumless-" + mode,
				}
				stored := StoreAntigravityModelCatalogWithCapabilities(
					t.Context(),
					auth,
					map[string]string{
						"gemini-5-mixed-low": "MODEL_M901",
					},
					nil, nil, nil, nil, nil,
					&AntigravityModelCatalogCapabilities{
						CatalogModelIDs: map[string]struct{}{
							"gemini-5-mixed-high":  {},
							"gemini-5-native-bare": {},
						},
					},
				)
				if !stored {
					t.Fatal("StoreAntigravityModelCatalogWithCapabilities() = false")
				}

				// Default picks enum-less -high over enum-backed -low (canonical priority).
				selHigh := SelectAntigravityModel(t.Context(), auth, "gemini-5-mixed", "", nil)
				if selHigh.ID != "gemini-5-mixed-high" || selHigh.Enum != "" || !selHigh.BareGeminiResolved {
					t.Fatalf("mixed default = %+v, want gemini-5-mixed-high (empty enum, BareGeminiResolved=true)", selHigh)
				}
				// Explicit low picks enum-backed -low.
				selLow := SelectAntigravityModel(t.Context(), auth, "gemini-5-mixed", "low", nil)
				if selLow.ID != "gemini-5-mixed-low" || selLow.Enum != "MODEL_M901" || !selLow.BareGeminiResolved {
					t.Fatalf("mixed low = %+v, want gemini-5-mixed-low / MODEL_M901", selLow)
				}
				// Native enum-less bare model ID must NOT be rewritten.
				selNative := SelectAntigravityModel(t.Context(), auth, "gemini-5-native-bare", "", nil)
				if selNative.ID != "gemini-5-native-bare" || selNative.BareGeminiResolved {
					t.Fatalf("native enum-less bare = %+v, want untouched gemini-5-native-bare", selNative)
				}
			})
		}
	})
}

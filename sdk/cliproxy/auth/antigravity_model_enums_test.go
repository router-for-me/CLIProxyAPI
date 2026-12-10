package auth

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestAntigravityModelEnumSnapshotMissingWithoutActiveKV(t *testing.T) {
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})

	newAuth := func(id, registration string) *Auth {
		return &Auth{
			ID:                          id,
			Provider:                    "antigravity",
			Attributes:                  make(map[string]string),
			Metadata:                    map[string]any{"refresh_token": "refresh-token"},
			antigravityEnumRegistration: registration,
		}
	}

	t.Run("missing", func(t *testing.T) {
		missing, errMissing := AntigravityModelEnumSnapshotMissing(t.Context(), newAuth("snapshot-missing-memory-mode", "registration-memory-mode"))
		if errMissing != nil {
			t.Fatalf("AntigravityModelEnumSnapshotMissing() error = %v", errMissing)
		}
		if !missing {
			t.Fatal("AntigravityModelEnumSnapshotMissing() = false, want true for an empty standalone snapshot cache")
		}
	})

	t.Run("matching", func(t *testing.T) {
		auth := newAuth("snapshot-present-memory-mode", "registration-memory-mode")
		if !StoreAntigravityModelCatalog(t.Context(), auth, map[string]string{"gemini": "MODEL_GEMINI"}, nil, nil) {
			t.Fatal("StoreAntigravityModelCatalog() = false")
		}
		missing, errMissing := AntigravityModelEnumSnapshotMissing(t.Context(), auth)
		if errMissing != nil {
			t.Fatalf("AntigravityModelEnumSnapshotMissing() error = %v", errMissing)
		}
		if missing {
			t.Fatal("AntigravityModelEnumSnapshotMissing() = true, want false for a matching standalone snapshot")
		}
	})

	t.Run("registration mismatch", func(t *testing.T) {
		stored := newAuth("snapshot-mismatch-memory-mode", "old-registration")
		if !StoreAntigravityModelCatalog(t.Context(), stored, map[string]string{"gemini": "MODEL_GEMINI"}, nil, nil) {
			t.Fatal("StoreAntigravityModelCatalog() = false")
		}
		current := stored.Clone()
		current.antigravityEnumRegistration = "new-registration"
		missing, errMissing := AntigravityModelEnumSnapshotMissing(t.Context(), current)
		if errMissing != nil {
			t.Fatalf("AntigravityModelEnumSnapshotMissing() error = %v", errMissing)
		}
		if !missing {
			t.Fatal("AntigravityModelEnumSnapshotMissing() = false, want true for a stale standalone snapshot")
		}
	})
}

func TestAntigravityModelEnumSnapshotAICodeFieldsRoundTrip(t *testing.T) {
	newSurfaceConfig := func() *AntigravityAICodeSurfaceConfig {
		return &AntigravityAICodeSurfaceConfig{
			ImageGenerationExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-img-1", "exp-img-2"},
				DefaultExperience: "exp-img-1",
			},
			CommitMessageExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-commit-1"},
				DefaultExperience: "exp-commit-1",
			},
			WebSearchExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-search-1"},
				DefaultExperience: "exp-search-1",
			},
			AgentExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-agent-1", "exp-agent-2"},
				DefaultExperience: "exp-agent-1",
			},
			TieredFlashLiteExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-flash-lite"},
				DefaultExperience: "exp-flash-lite",
			},
			TieredFlashExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-flash"},
				DefaultExperience: "exp-flash",
			},
			TieredProExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-pro"},
				DefaultExperience: "exp-pro",
			},
			AudioTranscriptionExperiences: &AntigravityAICodeExperienceGroup{
				ExperienceNames:   []string{"exp-audio"},
				DefaultExperience: "exp-audio",
			},
		}
	}

	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			manager := NewManager(nil, nil, nil)
			cred := &Auth{
				ID:         "aicode-roundtrip-" + mode,
				Provider:   "antigravity",
				Attributes: make(map[string]string),
				Metadata:   map[string]any{"refresh_token": "refresh-roundtrip-" + mode},
			}
			auth, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			meta := &AntigravityAICodeCatalogMetadata{
				Experiences: map[string]string{
					"Gemini-4-Carbon-High": "chat-gemini-4-carbon-high",
					"gemini-3-flash":       "chat-gemini-3-flash",
				},
				SurfaceConfig: newSurfaceConfig(),
				UserTier:      "g1-pro-tier",
				ExperimentFlags: map[string]bool{
					AntigravityAICodeFlagUseJetskiEndpoint:  true,
					AntigravityAICodeFlagUsePreprodEndpoint: false,
					"use-aicode-fetch-licenses":             true,
				},
				FlagsLoaded: true,
			}

			stored := manager.StoreAntigravityModelCatalogFull(
				t.Context(),
				auth,
				map[string]string{
					"gemini-4-carbon-high": "MODEL_PLACEHOLDER_M660",
					"gemini-3-flash":       "MODEL_PLACEHOLDER_M18",
				},
				nil,
				nil,
				nil,
				nil,
				meta,
			)
			if !stored {
				t.Fatal("StoreAntigravityModelCatalogFull() = false, want true")
			}

			// Mutate input metadata after store to verify defensive cloning on write.
			meta.Experiences["gemini-4-carbon-high"] = "mutated-exp"
			meta.ExperimentFlags[AntigravityAICodeFlagUseJetskiEndpoint] = false
			meta.SurfaceConfig.AgentExperiences.DefaultExperience = "mutated-agent"

			if mode == "local-kv" {
				client, active, errClient := kvstore.CurrentKVClient()
				if errClient != nil || !active {
					t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
				}
				key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
				raw, found, errGet := client.KVGet(t.Context(), key)
				if errGet != nil || !found {
					t.Fatalf("KVGet() found=%v err=%v", found, errGet)
				}
				doc := ojson.ParseBytes(raw)
				if got := doc.Get("aicodeUserTier").Str; got != "g1-pro-tier" {
					t.Fatalf("KV aicodeUserTier = %q, want g1-pro-tier", got)
				}
				if doc.Get("aicodeFlagsLoaded").Type != ojson.True {
					t.Fatalf("KV aicodeFlagsLoaded = %s, want true", doc.Get("aicodeFlagsLoaded").Raw)
				}
				if got := doc.Get("aicodeExperiences." + ojson.Escape("gemini-4-carbon-high")).Str; got != "chat-gemini-4-carbon-high" {
					t.Fatalf("KV aicodeExperiences = %q, want chat-gemini-4-carbon-high", got)
				}
				if doc.Get("aicodeExperimentFlags."+ojson.Escape(AntigravityAICodeFlagUseJetskiEndpoint)).Type != ojson.True {
					t.Fatalf("KV aicodeExperimentFlags jetski = %s, want true", doc.Get("aicodeExperimentFlags").Raw)
				}
				scDoc := doc.Get("aicodeSurfaceConfig")
				for _, field := range []string{
					"imageGenerationExperiences",
					"commitMessageExperiences",
					"webSearchExperiences",
					"agentExperiences",
					"tieredFlashLiteExperiences",
					"tieredFlashExperiences",
					"tieredProExperiences",
					"audioTranscriptionExperiences",
				} {
					group := scDoc.Get(field)
					if !group.IsObject() || group.Get("defaultExperience").Str == "" || !group.Get("experienceNames").IsArray() {
						t.Fatalf("KV aicodeSurfaceConfig.%s invalid: %s", field, group.Raw)
					}
				}
			}

			sel := SelectAntigravityModel(t.Context(), auth, "gemini-4-carbon-high", "", nil)
			if sel.ID != "gemini-4-carbon-high" || sel.Enum != "MODEL_PLACEHOLDER_M660" {
				t.Fatalf("SelectAntigravityModel matched = %+v", sel)
			}
			if sel.AICodeExperience != "chat-gemini-4-carbon-high" {
				t.Fatalf("AICodeExperience = %q, want chat-gemini-4-carbon-high", sel.AICodeExperience)
			}
			if sel.AICodeUserTier != "g1-pro-tier" || !sel.AICodeFlagsLoaded || !sel.AICodeJetskiEnabled || sel.AICodePreprodEnabled {
				t.Fatalf("unexpected AICode selection fields: %+v", sel)
			}
			if sel.AICodeSurfaceConfig == nil {
				t.Fatal("AICodeSurfaceConfig = nil, want non-nil")
			}
			if got := sel.AICodeSurfaceConfig.DefaultExperienceForRequestType("image_gen"); got != "exp-img-1" {
				t.Fatalf("DefaultExperienceForRequestType(image_gen) = %q, want exp-img-1", got)
			}
			if got := sel.AICodeSurfaceConfig.DefaultExperienceForRequestType("generate_commit_message"); got != "exp-commit-1" {
				t.Fatalf("DefaultExperienceForRequestType(generate_commit_message) = %q, want exp-commit-1", got)
			}
			if got := sel.AICodeSurfaceConfig.DefaultExperienceForRequestType("web_search"); got != "exp-search-1" {
				t.Fatalf("DefaultExperienceForRequestType(web_search) = %q, want exp-search-1", got)
			}
			if got := sel.AICodeSurfaceConfig.DefaultExperienceForRequestType("agent"); got != "exp-agent-1" {
				t.Fatalf("DefaultExperienceForRequestType(agent) = %q, want exp-agent-1", got)
			}
			if sel.AICodeSurfaceConfig.TieredFlashLiteExperiences.DefaultExperience != "exp-flash-lite" ||
				sel.AICodeSurfaceConfig.TieredFlashExperiences.DefaultExperience != "exp-flash" ||
				sel.AICodeSurfaceConfig.TieredProExperiences.DefaultExperience != "exp-pro" ||
				sel.AICodeSurfaceConfig.AudioTranscriptionExperiences.DefaultExperience != "exp-audio" {
				t.Fatalf("tiered/audio surfaceConfig groups lost on round-trip: %+v", sel.AICodeSurfaceConfig)
			}

			// Mutate returned selection to verify defensive cloning on read.
			sel.AICodeExperimentFlags[AntigravityAICodeFlagUseJetskiEndpoint] = false
			sel.AICodeSurfaceConfig.AgentExperiences.DefaultExperience = "corrupted"

			// Unmatched model must still receive credential-level AICode fields.
			selMiss := SelectAntigravityModel(t.Context(), auth, "unlisted-custom-model", "", nil)
			if selMiss.ID != "unlisted-custom-model" || selMiss.Enum != "" || selMiss.AICodeExperience != "" {
				t.Fatalf("SelectAntigravityModel miss = %+v", selMiss)
			}
			if selMiss.AICodeUserTier != "g1-pro-tier" || !selMiss.AICodeFlagsLoaded || !selMiss.AICodeJetskiEnabled || selMiss.AICodePreprodEnabled {
				t.Fatalf("unmatched model lost credential-level AICode fields: %+v", selMiss)
			}
			if selMiss.AICodeSurfaceConfig == nil || selMiss.AICodeSurfaceConfig.DefaultExperienceForRequestType("agent") != "exp-agent-1" {
				t.Fatalf("unmatched model surfaceConfig corrupted or missing: %+v", selMiss.AICodeSurfaceConfig)
			}

			// LookupAntigravityAICodeSnapshot (package-level and Manager) must return complete metadata.
			snapMeta, okSnap := LookupAntigravityAICodeSnapshot(t.Context(), auth)
			if !okSnap || !snapMeta.FlagsLoaded || snapMeta.UserTier != "g1-pro-tier" ||
				snapMeta.Experiences["gemini-3-flash"] != "chat-gemini-3-flash" ||
				!snapMeta.ExperimentFlags[AntigravityAICodeFlagUseJetskiEndpoint] ||
				snapMeta.SurfaceConfig == nil || snapMeta.SurfaceConfig.DefaultExperienceForRequestType("agent") != "exp-agent-1" {
				t.Fatalf("LookupAntigravityAICodeSnapshot() = (%+v, %v)", snapMeta, okSnap)
			}
			mgrMeta, okMgr := manager.LookupAntigravityAICodeSnapshot(t.Context(), auth)
			if !okMgr || mgrMeta.UserTier != "g1-pro-tier" || !mgrMeta.FlagsLoaded {
				t.Fatalf("Manager.LookupAntigravityAICodeSnapshot() = (%+v, %v)", mgrMeta, okMgr)
			}
			if _, okMissing := LookupAntigravityAICodeSnapshot(t.Context(), &Auth{
				ID:       "nonexistent-aicode",
				Provider: "antigravity",
				Metadata: map[string]any{"refresh_token": "other"},
			}); okMissing {
				t.Fatal("LookupAntigravityAICodeSnapshot(missing) = true, want false")
			}

			// Verify preprod flag derivation when enabled.
			if !manager.StoreAntigravityModelCatalogFull(t.Context(), auth, map[string]string{"gemini-3-flash": "M18"}, nil, nil, nil, nil, &AntigravityAICodeCatalogMetadata{
				ExperimentFlags: map[string]bool{
					AntigravityAICodeFlagUseJetskiEndpoint:  false,
					AntigravityAICodeFlagUsePreprodEndpoint: true,
				},
				FlagsLoaded: true,
			}) {
				t.Fatal("StoreAntigravityModelCatalogFull(preprod) = false")
			}
			selPreprod := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if selPreprod.AICodeJetskiEnabled || !selPreprod.AICodePreprodEnabled || !selPreprod.AICodeFlagsLoaded {
				t.Fatalf("preprod selection = %+v, want Jetski=false Preprod=true FlagsLoaded=true", selPreprod)
			}
		})
	}

	t.Run("backward_compat_old_kv_snapshot_without_aicode_fields", func(t *testing.T) {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "legacy.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})

		auth := &Auth{
			ID:         "legacy-kv-auth",
			Provider:   "antigravity",
			Attributes: make(map[string]string),
			Metadata: map[string]any{
				"refresh_token": "legacy-refresh",
				"project_id":    "legacy-project",
			},
			antigravityEnumRegistration: "legacy-reg",
		}
		client, active, errClient := kvstore.CurrentKVClient()
		if errClient != nil || !active {
			t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
		}
		// Construct the pre-upgrade scope using the original raw refreshGrant + project + endpoint hash.
		legacyScope := kvstore.HashKeyPart(fmt.Sprintf("%q/%q/%q", "legacy-refresh", "legacy-project", AntigravityModelProbeBaseURLs(auth)[0]))
		if legacyScope == antigravityLocalModelEnumScope(auth) {
			t.Fatal("legacy scope unexpectedly matched domain-separated scope; test does not exercise backward compatibility")
		}
		key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
		legacyDoc := ojson.NewDocString("{}")
		_ = legacyDoc.Set("scope", legacyScope)
		_ = legacyDoc.Set("registration", auth.antigravityEnumRegistration)
		_ = legacyDoc.Set("models", map[string]string{
			"gemini-2.5-pro":        "MODEL_GOOGLE_GEMINI_2_5_PRO",
			"gemini-3.8-flash-high": "M321",
			"gemini-3.8-flash-low":  "M320",
		})
		_ = legacyDoc.Set("thinkingGroups", map[string]map[string]int{
			"gemini-3.8-flash": {"high": 65536, "low": 16384},
		})
		_ = legacyDoc.Set("thinkingWebSearch", map[string]bool{
			"gemini-3.8-flash-high": true,
		})
		if okSet, errSet := client.KVSet(t.Context(), key, legacyDoc.Bytes(), kvstore.KVSetOptions{PX: antigravityModelEnumTTL}); errSet != nil || !okSet {
			t.Fatalf("KVSet legacy = (%v, %v)", okSet, errSet)
		}

		sel := SelectAntigravityModel(t.Context(), auth, "gemini-2.5-pro", "", nil)
		if sel.ID != "gemini-2.5-pro" || sel.Enum != "MODEL_GOOGLE_GEMINI_2_5_PRO" {
			t.Fatalf("legacy SelectAntigravityModel(base) = %+v", sel)
		}
		if sel.AICodeExperience != "" || sel.AICodeSurfaceConfig != nil || sel.AICodeUserTier != "" ||
			sel.AICodeExperimentFlags != nil || sel.AICodeJetskiEnabled || sel.AICodePreprodEnabled || sel.AICodeFlagsLoaded {
			t.Fatalf("legacy snapshot must yield zero AICode fields, got %+v", sel)
		}
		selThinking := SelectAntigravityModel(t.Context(), auth, "gemini-3.8-flash", "high", nil)
		if selThinking.ID != "gemini-3.8-flash-high" || selThinking.Enum != "M321" || selThinking.MaxOutputTokens != 65536 || !selThinking.WebSearch {
			t.Fatalf("legacy SelectAntigravityModel(thinkingGroups) = %+v, want gemini-3.8-flash-high / M321 / 65536 / ws=true", selThinking)
		}
		if missing, errMissing := AntigravityModelEnumSnapshotMissing(t.Context(), auth); errMissing != nil || missing {
			t.Fatalf("legacy AntigravityModelEnumSnapshotMissing() = (%v, %v), want (false, nil)", missing, errMissing)
		}
		if !StoreAntigravityModelEnums(t.Context(), auth, nil) {
			t.Fatal("legacy StoreAntigravityModelEnums(nil) TTL renewal = false, want true")
		}
		meta, okSnap := LookupAntigravityAICodeSnapshot(t.Context(), auth)
		if !okSnap || meta.FlagsLoaded || meta.UserTier != "" || meta.SurfaceConfig != nil || len(meta.Experiences) != 0 {
			t.Fatalf("legacy LookupAntigravityAICodeSnapshot = (%+v, %v), want (zero, true)", meta, okSnap)
		}

		// Access-token-only credentials must remain isolated and must NOT match a legacy refresh-grant snapshot,
		// even when the raw access_token string equals the legacy refresh_token string.
		accessOnly := &Auth{
			ID:         auth.ID,
			Provider:   "antigravity",
			Attributes: make(map[string]string),
			Metadata: map[string]any{
				"access_token": "legacy-refresh",
				"project_id":   "legacy-project",
			},
			antigravityEnumRegistration: auth.antigravityEnumRegistration,
		}
		selAccessOnly := SelectAntigravityModel(t.Context(), accessOnly, "gemini-2.5-pro", "", nil)
		if selAccessOnly.Enum != "" {
			t.Fatalf("access-token-only auth unexpectedly matched legacy refresh-grant snapshot: %+v", selAccessOnly)
		}
	})
}

func TestSelectAntigravityModelReMatchesExperienceAfterDeprecationAndThinkingSwitch(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			auth := &Auth{
				ID:                          "rematch-exp-" + mode,
				Provider:                    "antigravity",
				Attributes:                  make(map[string]string),
				Metadata:                    map[string]any{"refresh_token": "refresh-rematch-" + mode},
				antigravityEnumRegistration: "reg-rematch",
			}

			stored := StoreAntigravityModelCatalogFull(
				t.Context(),
				auth,
				map[string]string{
					"gemini-3.8-flash-high": "M321",
					"gemini-3.8-flash-low":  "M320",
					"gemini-4-carbon-high":  "M660",
					"gemini-4-carbon-low":   "M659",
				},
				map[string]map[string]int{
					"gemini-3.8-flash": {"high": 32768, "low": 65536},
					"gemini-4-carbon":  {"high": 65536, "low": 32768},
				},
				map[string]bool{
					"gemini-3.8-flash-low": true,
					"gemini-4-carbon-low":  true,
				},
				map[string]string{
					"old-gemini-legacy": "gemini-4-carbon-high",
				},
				map[string]string{
					"old-gemini-legacy": "M660",
				},
				&AntigravityAICodeCatalogMetadata{
					Experiences: map[string]string{
						"old-gemini-legacy":     "exp-old-legacy",
						"gemini-4-carbon-high":  "exp-carbon-high",
						"gemini-4-carbon-low":   "exp-carbon-low",
						"gemini-3.8-flash-high": "exp-flash-high",
						"gemini-3.8-flash-low":  "exp-flash-low",
					},
					FlagsLoaded: true,
				},
			)
			if !stored {
				t.Fatal("StoreAntigravityModelCatalogFull() = false")
			}

			// 1. Deprecation reroute resolves the replacement model's experience.
			selDep := SelectAntigravityModel(t.Context(), auth, "old-gemini-legacy", "", nil)
			if selDep.ID != "gemini-4-carbon-high" || selDep.Enum != "M660" || selDep.AICodeExperience != "exp-carbon-high" {
				t.Fatalf("deprecation selection = %+v, want ID=gemini-4-carbon-high Enum=M660 Exp=exp-carbon-high", selDep)
			}

			// 2. Thinking variant switch resolves the target thinking variant's experience.
			selThink := SelectAntigravityModel(t.Context(), auth, "gemini-3.8-flash-high", "low", nil)
			if selThink.ID != "gemini-3.8-flash-low" || selThink.Enum != "M320" || selThink.MaxOutputTokens != 65536 || !selThink.WebSearch || selThink.AICodeExperience != "exp-flash-low" {
				t.Fatalf("thinking switch selection = %+v, want ID=gemini-3.8-flash-low Enum=M320 Exp=exp-flash-low", selThink)
			}

			// 3. Combined deprecation reroute + thinking switch resolves the final target model's experience.
			selBoth := SelectAntigravityModel(t.Context(), auth, "old-gemini-legacy", "low", nil)
			if selBoth.ID != "gemini-4-carbon-low" || selBoth.Enum != "M659" || selBoth.MaxOutputTokens != 32768 || !selBoth.WebSearch || selBoth.AICodeExperience != "exp-carbon-low" {
				t.Fatalf("combined deprecation+thinking selection = %+v, want ID=gemini-4-carbon-low Enum=M659 Exp=exp-carbon-low", selBoth)
			}

			// 4. Case-insensitive lookup matches normalized experience key.
			selCase := SelectAntigravityModel(t.Context(), auth, "GEMINI-4-CARBON-HIGH", "", nil)
			if selCase.AICodeExperience != "exp-carbon-high" {
				t.Fatalf("case-insensitive selection = %+v, want Exp=exp-carbon-high", selCase)
			}
		})
	}
}

func TestStoreAntigravityModelCatalogFullRejectsOversizedKVSnapshot(t *testing.T) {
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "oversize.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})

	auth := &Auth{
		ID:                          "oversize-kv-guard",
		Provider:                    "antigravity",
		Attributes:                  make(map[string]string),
		Metadata:                    map[string]any{"refresh_token": "refresh-oversize-kv"},
		antigravityEnumRegistration: "reg-oversize",
	}

	// Seed a valid KV snapshot first.
	if !StoreAntigravityModelCatalogFull(
		t.Context(),
		auth,
		map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
		nil,
		nil,
		nil,
		nil,
		&AntigravityAICodeCatalogMetadata{
			Experiences: map[string]string{"gemini-3-flash": "exp-valid-baseline"},
			UserTier:    "g1-pro-tier",
			FlagsLoaded: true,
		},
	) {
		t.Fatal("initial StoreAntigravityModelCatalogFull() = false, want true")
	}

	// Build an oversized catalog exceeding antigravityModelEnumMaxSnapshotBytes (2 MiB).
	hugeModels := make(map[string]string, 16000)
	enumVal := "MODEL_PLACEHOLDER_" + strings.Repeat("X", 80)
	for i := range 16000 {
		hugeModels[fmt.Sprintf("model-oversize-entry-%06d-%s", i, strings.Repeat("a", 40))] = enumVal
	}
	if StoreAntigravityModelCatalogFull(
		t.Context(),
		auth,
		hugeModels,
		nil,
		nil,
		nil,
		nil,
		&AntigravityAICodeCatalogMetadata{
			UserTier:    "corrupted-oversize-tier",
			FlagsLoaded: true,
		},
	) {
		t.Fatal("StoreAntigravityModelCatalogFull() succeeded for >2 MiB snapshot, want false")
	}

	// Existing valid KV snapshot must remain completely intact and readable.
	sel := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if sel.Enum != "MODEL_PLACEHOLDER_M18" || sel.AICodeExperience != "exp-valid-baseline" || sel.AICodeUserTier != "g1-pro-tier" || !sel.AICodeFlagsLoaded {
		t.Fatalf("existing KV snapshot was damaged after oversized write rejection: %+v", sel)
	}
	meta, okSnap := LookupAntigravityAICodeSnapshot(t.Context(), auth)
	if !okSnap || meta.UserTier != "g1-pro-tier" || meta.Experiences["gemini-3-flash"] != "exp-valid-baseline" {
		t.Fatalf("LookupAntigravityAICodeSnapshot() after oversized rejection = (%+v, %v)", meta, okSnap)
	}
}

func TestAntigravityAICodeSurfaceConfigNormalizationParityAcrossKVAndLRU(t *testing.T) {
	inputSurface := &AntigravityAICodeSurfaceConfig{
		AgentExperiences: &AntigravityAICodeExperienceGroup{
			ExperienceNames:   []string{" exp ", "", "   ", " exp-2 "},
			DefaultExperience: " exp ",
		},
		WebSearchExperiences: &AntigravityAICodeExperienceGroup{
			ExperienceNames:   []string{"  ", ""},
			DefaultExperience: "   ",
		},
		ImageGenerationExperiences: &AntigravityAICodeExperienceGroup{
			ExperienceNames: []string{"", " img-exp "},
		},
	}

	results := make(map[string]*AntigravityAICodeSurfaceConfig, 2)
	lookupResults := make(map[string]*AntigravityAICodeSurfaceConfig, 2)
	for _, mode := range []string{"memory", "local-kv"} {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if mode == "local-kv" {
			if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "parity.db")); errConfigure != nil {
				t.Fatal(errConfigure)
			}
		}

		auth := &Auth{
			ID:                          "surface-parity-" + mode,
			Provider:                    "antigravity",
			Attributes:                  make(map[string]string),
			Metadata:                    map[string]any{"refresh_token": "refresh-parity-" + mode},
			antigravityEnumRegistration: "reg-parity",
		}
		if !StoreAntigravityModelCatalogFull(
			t.Context(),
			auth,
			map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
			nil,
			nil,
			nil,
			nil,
			&AntigravityAICodeCatalogMetadata{
				SurfaceConfig: inputSurface,
				FlagsLoaded:   true,
			},
		) {
			t.Fatalf("%s: StoreAntigravityModelCatalogFull() = false", mode)
		}

		sel := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		results[mode] = sel.AICodeSurfaceConfig
		meta, okMeta := LookupAntigravityAICodeSnapshot(t.Context(), auth)
		if !okMeta {
			t.Fatalf("%s: LookupAntigravityAICodeSnapshot() = false", mode)
		}
		lookupResults[mode] = meta.SurfaceConfig

		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
	}

	want := &AntigravityAICodeSurfaceConfig{
		AgentExperiences: &AntigravityAICodeExperienceGroup{
			ExperienceNames:   []string{"exp", "exp-2"},
			DefaultExperience: "exp",
		},
		ImageGenerationExperiences: &AntigravityAICodeExperienceGroup{
			ExperienceNames: []string{"img-exp"},
		},
	}
	if !reflect.DeepEqual(results["memory"], want) {
		t.Fatalf("memory SelectAntigravityModel SurfaceConfig = %#v, want %#v", results["memory"], want)
	}
	if !reflect.DeepEqual(results["local-kv"], want) {
		t.Fatalf("local-kv SelectAntigravityModel SurfaceConfig = %#v, want %#v", results["local-kv"], want)
	}
	if !reflect.DeepEqual(results["memory"], results["local-kv"]) {
		t.Fatalf("KV vs LRU SurfaceConfig mismatch: memory=%#v kv=%#v", results["memory"], results["local-kv"])
	}
	if !reflect.DeepEqual(lookupResults["memory"], lookupResults["local-kv"]) {
		t.Fatalf("KV vs LRU LookupAntigravityAICodeSnapshot SurfaceConfig mismatch: memory=%#v kv=%#v", lookupResults["memory"], lookupResults["local-kv"])
	}
}

func TestPersistedAntigravityDeprecatedReroutesRejectsMissingOrMismatchedGrantFingerprint(t *testing.T) {
	const endpoint = "https://daily-cloudcode-pa.googleapis.com"
	buildPersisted := func(grantFP string) map[string]any {
		m := map[string]any{
			"project_id": "proj-dep-scope",
			"endpoint":   endpoint,
			"model_ids":  []any{"gemini-4-carbon-high"},
			"deprecated_model_reroutes": map[string]any{
				"claude-legacy": "gemini-4-carbon-high",
			},
			"deprecated_model_enums": map[string]any{
				"claude-legacy": "MODEL_PLACEHOLDER_M660",
			},
		}
		if grantFP != "" {
			m["grant_fingerprint"] = grantFP
		}
		return m
	}

	for _, tc := range []struct {
		name           string
		metadata       map[string]any
		persistedFP    string
		wantReroutedID string
	}{
		{
			name:           "refresh_token_auth_rejects_missing_legacy_grant_fingerprint",
			metadata:       map[string]any{"refresh_token": "refresh-acct-a", "access_token": "tok-a", "project_id": "proj-dep-scope"},
			persistedFP:    "",
			wantReroutedID: "claude-legacy",
		},
		{
			name:           "access_token_only_auth_rejects_missing_legacy_grant_fingerprint",
			metadata:       map[string]any{"access_token": "access-only-acct-a", "project_id": "proj-dep-scope"},
			persistedFP:    "",
			wantReroutedID: "claude-legacy",
		},
		{
			name:           "access_token_only_auth_rejects_other_access_token_fingerprint",
			metadata:       map[string]any{"access_token": "access-only-acct-b", "project_id": "proj-dep-scope"},
			persistedFP:    AntigravityCredentialGrantFingerprint("", "access-only-acct-a"),
			wantReroutedID: "claude-legacy",
		},
		{
			name:           "refresh_token_auth_rejects_same_secret_under_access_domain",
			metadata:       map[string]any{"refresh_token": "shared-secret", "project_id": "proj-dep-scope"},
			persistedFP:    AntigravityCredentialGrantFingerprint("", "shared-secret"),
			wantReroutedID: "claude-legacy",
		},
		{
			name:           "refresh_token_auth_accepts_matching_grant_fingerprint",
			metadata:       map[string]any{"refresh_token": "refresh-acct-a", "access_token": "rotated-tok", "project_id": "proj-dep-scope"},
			persistedFP:    AntigravityCredentialGrantFingerprint("refresh-acct-a", ""),
			wantReroutedID: "gemini-4-carbon-high",
		},
		{
			name:           "access_token_only_auth_accepts_matching_grant_fingerprint",
			metadata:       map[string]any{"access_token": "access-only-acct-a", "project_id": "proj-dep-scope"},
			persistedFP:    AntigravityCredentialGrantFingerprint("", "access-only-acct-a"),
			wantReroutedID: "gemini-4-carbon-high",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := make(map[string]any, len(tc.metadata)+1)
			for k, v := range tc.metadata {
				meta[k] = v
			}
			meta["antigravity_capability_hints"] = buildPersisted(tc.persistedFP)
			auth := &Auth{
				ID:       "dep-fp-" + tc.name,
				Provider: "antigravity",
				Metadata: meta,
			}
			persisted := meta["antigravity_capability_hints"].(map[string]any)
			persisted["route_fingerprint"], _ = antigravityPersistedCatalogRoute(auth, nil)
			persisted["expires_at"] = antigravityCatalogNow().Add(time.Hour).Format(time.RFC3339)
			sel := SelectAntigravityModel(t.Context(), auth, "claude-legacy", "", nil)
			if sel.ID != tc.wantReroutedID {
				t.Fatalf("SelectAntigravityModel() ID = %q, want %q (sel=%+v)", sel.ID, tc.wantReroutedID, sel)
			}
		})
	}
}

func TestSelectAntigravityModelRejectsStaleRouteAICodeMetadata(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "stale-route.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "https://gateway-a.example.com")

			cfgV1Alpha := &config.Config{}
			cfgV1Alpha.Antigravity.AICodeEndpointMode = config.AntigravityAICodeEndpointModeV1Alpha
			cfgV1Internal := &config.Config{}
			cfgV1Internal.Antigravity.AICodeEndpointMode = config.AntigravityAICodeEndpointModeV1Internal

			auth := &Auth{
				ID:                          "stale-route-select-" + mode,
				Provider:                    "antigravity",
				Attributes:                  make(map[string]string),
				Metadata:                    map[string]any{"refresh_token": "refresh-stale-route-" + mode},
				antigravityEnumRegistration: "reg-stale-route",
			}
			routeFPA := AntigravitySnapshotRouteFingerprint(auth, cfgV1Alpha)
			if !StoreAntigravityModelCatalogFull(
				t.Context(),
				auth,
				map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
				nil,
				nil,
				nil,
				nil,
				&AntigravityAICodeCatalogMetadata{
					Experiences:      map[string]string{"gemini-3-flash": "exp-gateway-a"},
					UserTier:         "tier-gateway-a",
					UserTierEndpoint: "https://gateway-a.example.com",
					ExperimentFlags:  map[string]bool{AntigravityAICodeFlagUseJetskiEndpoint: true},
					FlagsLoaded:      true,
					RouteFingerprint: routeFPA,
				},
			) {
				t.Fatal("StoreAntigravityModelCatalogFull() = false")
			}

			// Matching config route receives full AICode metadata.
			selMatch := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfgV1Alpha)
			if selMatch.AICodeExperience != "exp-gateway-a" || selMatch.AICodeUserTier != "tier-gateway-a" || !selMatch.AICodeJetskiEnabled || !selMatch.AICodeFlagsLoaded {
				t.Fatalf("matching route selection = %+v", selMatch)
			}

			// Mode switch to v1internal rejects stale v1alpha AICode metadata immediately.
			selModeMismatch := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfgV1Internal)
			if selModeMismatch.AICodeExperience != "" || selModeMismatch.AICodeUserTier != "" || selModeMismatch.AICodeJetskiEnabled || selModeMismatch.AICodeFlagsLoaded {
				t.Fatalf("v1internal selection leaked stale v1alpha metadata: %+v", selModeMismatch)
			}

			// Endpoint switch rejects stale gateway-a AICode metadata immediately.
			t.Setenv("AICODE_ENDPOINT_URL", "https://gateway-b.example.com")
			selEPMismatch := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfgV1Alpha)
			if selEPMismatch.AICodeExperience != "" || selEPMismatch.AICodeUserTier != "" || selEPMismatch.AICodeJetskiEnabled || selEPMismatch.AICodeFlagsLoaded {
				t.Fatalf("gateway-b selection leaked stale gateway-a metadata: %+v", selEPMismatch)
			}

			// Clearing with matching routeFPA keeps snapshot intact; clearing with routeFPB deletes it.
			if ClearStaleRouteAntigravityModelEnumSnapshot(t.Context(), auth, routeFPA) {
				t.Fatal("ClearStaleRouteAntigravityModelEnumSnapshot(same route) = true, want false")
			}
			routeFPB := AntigravitySnapshotRouteFingerprint(auth, cfgV1Alpha)
			if !ClearStaleRouteAntigravityModelEnumSnapshot(t.Context(), auth, routeFPB) {
				t.Fatal("ClearStaleRouteAntigravityModelEnumSnapshot(different route) = false, want true")
			}
			if _, okAfter := LookupAntigravityAICodeSnapshot(t.Context(), auth); okAfter {
				t.Fatal("LookupAntigravityAICodeSnapshot() still returned cleared stale-route snapshot")
			}
		})
	}
}

func TestAntigravityIDNAAndPunycodeHostNormalization(t *testing.T) {
	if !MatchesAntigravityAICodeTargetHost("https://bücher.example", "https://xn--bcher-kva.example") {
		t.Fatal("MatchesAntigravityAICodeTargetHost(unicode, punycode) = false, want true")
	}
	if !MatchesAntigravityAICodeTargetHost("https://xn--bcher-kva.example", "https://bücher.example") {
		t.Fatal("MatchesAntigravityAICodeTargetHost(punycode, unicode) = false, want true")
	}
	if !MatchesAntigravityAICodeTargetHost("https://BÜCHER.EXAMPLE.:8443/v1", "https://xn--bcher-kva.example") {
		t.Fatal("MatchesAntigravityAICodeTargetHost(uppercase unicode + trailing dot + port, punycode) = false, want true")
	}
	if MatchesAntigravityAICodeTargetHost("https://other.example", "https://xn--bcher-kva.example") {
		t.Fatal("MatchesAntigravityAICodeTargetHost(other, punycode) = true, want false")
	}
	if !IsAntigravityAICodeHost("https://bücher.aicode.googleapis.com") ||
		!IsAntigravityAICodeHost("https://xn--bcher-kva.aicode.googleapis.com") ||
		!IsAntigravityAICodeHost("https://aicode。googleapis。com") {
		t.Fatal("IsAntigravityAICodeHost did not normalize IDNA/Punycode/ideographic-dot Google AICode hostnames")
	}
	filtered := FilterAntigravityNonAICodeBaseURLs(
		[]string{"https://bücher.example", "https://ccpa.example"},
		"https://xn--bcher-kva.example",
		"https://default.example",
	)
	if !reflect.DeepEqual(filtered, []string{"https://ccpa.example"}) {
		t.Fatalf("FilterAntigravityNonAICodeBaseURLs(unicode vs punycode) = %v, want [https://ccpa.example]", filtered)
	}
	fallback := FilterAntigravityNonAICodeBaseURLs(
		[]string{"https://xn--bcher-kva.example"},
		"https://bücher.example",
		"https://default.example",
	)
	if !reflect.DeepEqual(fallback, []string{"https://default.example"}) {
		t.Fatalf("FilterAntigravityNonAICodeBaseURLs(punycode vs unicode) = %v, want [https://default.example]", fallback)
	}
}

func TestAntigravityAICodeEndpointFingerprintAndKVStorage(t *testing.T) {
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "tier-fp.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})

	rawWithCreds := "https://alice:secretpass@gateway.example"
	fp := AntigravityAICodeEndpointFingerprint(rawWithCreds)
	if !strings.HasPrefix(fp, "sha256:") || len(fp) != len("sha256:")+64 {
		t.Fatalf("AntigravityAICodeEndpointFingerprint = %q, want sha256:<64-hex>", fp)
	}
	if strings.Contains(fp, "alice") || strings.Contains(fp, "secretpass") || strings.Contains(fp, "gateway.example") {
		t.Fatalf("fingerprint leaked raw URL or credentials: %q", fp)
	}
	if fpNoCreds := AntigravityAICodeEndpointFingerprint("https://gateway.example/"); fpNoCreds != fp {
		t.Fatalf("fingerprint mismatch with/without userinfo: got %q, want %q", fpNoCreds, fp)
	}
	if fpIdempotent := AntigravityAICodeEndpointFingerprint(strings.ToUpper(fp)); fpIdempotent != fp {
		t.Fatalf("fingerprint not idempotent: got %q, want %q", fpIdempotent, fp)
	}

	auth := &Auth{
		ID:                          "tier-fp-kv-auth",
		Provider:                    "antigravity",
		Attributes:                  make(map[string]string),
		Metadata:                    map[string]any{"refresh_token": "refresh-tier-fp"},
		antigravityEnumRegistration: "reg-tier-fp",
	}
	if !StoreAntigravityModelCatalogFull(
		t.Context(),
		auth,
		map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
		nil,
		nil,
		nil,
		nil,
		&AntigravityAICodeCatalogMetadata{
			UserTier:         "PRO",
			UserTierEndpoint: rawWithCreds,
			FlagsLoaded:      true,
		},
	) {
		t.Fatal("StoreAntigravityModelCatalogFull() = false")
	}

	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active {
		t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
	}
	key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
	rawKV, found, errGet := client.KVGet(t.Context(), key)
	if errGet != nil || !found {
		t.Fatalf("KVGet() = (%v, %v), want found", found, errGet)
	}
	rawStr := string(rawKV)
	if strings.Contains(rawStr, "alice") || strings.Contains(rawStr, "secretpass") || strings.Contains(rawStr, "gateway.example") {
		t.Fatalf("KV snapshot leaked raw UserTierEndpoint or userinfo: %s", rawStr)
	}
	if gotEP := ojson.GetBytes(rawKV, "aicodeUserTierEndpoint").Str; gotEP != fp {
		t.Fatalf("KV aicodeUserTierEndpoint = %q, want %q", gotEP, fp)
	}
	meta, okSnap := LookupAntigravityAICodeSnapshot(t.Context(), auth)
	if !okSnap || meta.UserTier != "PRO" || meta.UserTierEndpoint != fp {
		t.Fatalf("LookupAntigravityAICodeSnapshot() = (%+v, %v), want UserTier=PRO UserTierEndpoint=%q", meta, okSnap, fp)
	}

	// Pre-existing KV snapshot storing a legacy raw URL still normalizes to the same fingerprint on read.
	legacyDoc := ojson.NewDoc(rawKV)
	_ = legacyDoc.Set("aicodeUserTierEndpoint", "https://gateway.example")
	if okSet, errSet := client.KVSet(t.Context(), key, legacyDoc.Bytes(), kvstore.KVSetOptions{PX: antigravityModelEnumTTL}); errSet != nil || !okSet {
		t.Fatalf("KVSet legacy raw endpoint = (%v, %v)", okSet, errSet)
	}
	metaLegacy, okLegacy := LookupAntigravityAICodeSnapshot(t.Context(), auth)
	if !okLegacy || metaLegacy.UserTierEndpoint != fp {
		t.Fatalf("legacy raw UserTierEndpoint read = (%+v, %v), want normalized %q", metaLegacy, okLegacy, fp)
	}
}

func TestAntigravityModelEnumPerKeyLockingConcurrentPublishAndClear(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "concurrent.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			auth := &Auth{
				ID:                          "concurrent-publish-clear-" + mode,
				Provider:                    "antigravity",
				Attributes:                  make(map[string]string),
				Metadata:                    map[string]any{"refresh_token": "refresh-concurrent-" + mode},
				antigravityEnumRegistration: "reg-concurrent",
			}
			const (
				routeFPA = "route-fp-old-a"
				routeFPB = "route-fp-new-b"
			)
			for iter := 0; iter < 60; iter++ {
				if !StoreAntigravityModelCatalogFull(
					t.Context(),
					auth,
					map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
					nil,
					nil,
					nil,
					nil,
					&AntigravityAICodeCatalogMetadata{
						UserTier:         "tier-a",
						FlagsLoaded:      true,
						RouteFingerprint: routeFPA,
					},
				) {
					t.Fatalf("iter %d: seed routeA failed", iter)
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					if !StoreAntigravityModelCatalogFull(
						t.Context(),
						auth,
						map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
						nil,
						nil,
						nil,
						nil,
						&AntigravityAICodeCatalogMetadata{
							UserTier:         "tier-b",
							FlagsLoaded:      true,
							RouteFingerprint: routeFPB,
						},
					) {
						t.Errorf("iter %d: publish routeB failed", iter)
					}
				}()
				go func() {
					defer wg.Done()
					<-start
					ClearStaleRouteAntigravityModelEnumSnapshot(t.Context(), auth, routeFPB)
				}()
				close(start)
				wg.Wait()

				// Regardless of which goroutine acquired the per-key lock first,
				// the freshly published routeB snapshot must never be deleted by the stale-route clearer.
				meta, okSnap := LookupAntigravityAICodeSnapshot(t.Context(), auth)
				if !okSnap || meta.RouteFingerprint != routeFPB || meta.UserTier != "tier-b" {
					t.Fatalf("iter %d: routeB snapshot corrupted or deleted after concurrent publish+clear: (%+v, %v)", iter, meta, okSnap)
				}
			}
		})
	}
}

func TestAntigravityLeadingZeroPortNormalization(t *testing.T) {
	for _, tc := range []struct {
		name      string
		candidate string
		target    string
		want      bool
	}{
		{
			name:      "ipv4_leading_zero_candidate_vs_canonical_target",
			candidate: "http://127.0.0.1:08080",
			target:    "http://127.0.0.1:8080",
			want:      true,
		},
		{
			name:      "ipv4_canonical_candidate_vs_leading_zero_target",
			candidate: "http://127.0.0.1:8080",
			target:    "http://127.0.0.1:08080",
			want:      true,
		},
		{
			name:      "https_leading_zero_default_port",
			candidate: "https://127.0.0.1:0443",
			target:    "https://127.0.0.1",
			want:      true,
		},
		{
			name:      "http_ipv6_loopback_leading_zero_default_port",
			candidate: "http://[::1]:00080",
			target:    "http://[::1]",
			want:      true,
		},
		{
			name:      "localhost_leading_zero_port",
			candidate: "http://localhost:08080",
			target:    "http://localhost:8080",
			want:      true,
		},
		{
			name:      "ipv4_mapped_ipv6_leading_zero_port",
			candidate: "http://[::ffff:127.0.0.1]:08080",
			target:    "http://127.0.0.1:8080",
			want:      true,
		},
		{
			name:      "ipv4_different_port_with_leading_zero",
			candidate: "http://127.0.0.1:08081",
			target:    "http://127.0.0.1:8080",
			want:      false,
		},
		{
			name:      "ipv4_zero_port_does_not_match_valid_port",
			candidate: "http://127.0.0.1:0",
			target:    "http://127.0.0.1:80",
			want:      false,
		},
		{
			name:      "ipv4_out_of_range_port_does_not_match",
			candidate: "http://127.0.0.1:65536",
			target:    "http://127.0.0.1:8080",
			want:      false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MatchesAntigravityAICodeTargetHost(tc.candidate, tc.target); got != tc.want {
				t.Fatalf("MatchesAntigravityAICodeTargetHost(%q, %q) = %v, want %v", tc.candidate, tc.target, got, tc.want)
			}
		})
	}

	filtered := FilterAntigravityNonAICodeBaseURLs(
		[]string{"http://127.0.0.1:08080", "http://127.0.0.1:9090"},
		"http://127.0.0.1:8080",
		"https://default.example",
	)
	if !reflect.DeepEqual(filtered, []string{"http://127.0.0.1:9090"}) {
		t.Fatalf("FilterAntigravityNonAICodeBaseURLs(leading-zero candidate) = %v, want [http://127.0.0.1:9090]", filtered)
	}

	filteredReverse := FilterAntigravityNonAICodeBaseURLs(
		[]string{"http://127.0.0.1:8080", "http://127.0.0.1:9090"},
		"http://127.0.0.1:08080",
		"https://default.example",
	)
	if !reflect.DeepEqual(filteredReverse, []string{"http://127.0.0.1:9090"}) {
		t.Fatalf("FilterAntigravityNonAICodeBaseURLs(leading-zero target) = %v, want [http://127.0.0.1:9090]", filteredReverse)
	}
}

func TestAntigravityLegacyLocalKVScopeDisabledWhenPrimaryBaseURLFilteredAsAICodeHost(t *testing.T) {
	for _, tc := range []struct {
		name      string
		aicodeEnv string
		aicodeGW  string
	}{
		{
			name:      "custom_aicode_gateway_env",
			aicodeEnv: "https://aicode-gw.example",
			aicodeGW:  "https://aicode-gw.example",
		},
		{
			name:      "known_google_aicode_host",
			aicodeEnv: "",
			aicodeGW:  "https://aicode.googleapis.com",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "legacy-ccpa-scope.db")); errConfigure != nil {
				t.Fatal(errConfigure)
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})
			t.Setenv("AICODE_ENDPOINT_URL", tc.aicodeEnv)

			const (
				ccpaA = "https://ccpa-a.example"
				ccpaB = "https://ccpa-b.example"
			)
			authA := &Auth{
				ID:       "legacy-filtered-gw-" + tc.name,
				Provider: "antigravity",
				Attributes: map[string]string{
					"base_urls": tc.aicodeGW + "," + ccpaA,
				},
				Metadata: map[string]any{
					"refresh_token": "legacy-refresh-gw",
					"project_id":    "legacy-project-gw",
				},
				antigravityEnumRegistration: "reg-legacy-gw",
			}
			authB := authA.Clone()
			authB.Attributes["base_urls"] = tc.aicodeGW + "," + ccpaB
			authB.antigravityEnumRegistration = authA.antigravityEnumRegistration

			// Pre-upgrade scope hashed raw AntigravityModelProbeBaseURLs(auth)[0] (the AICode gateway).
			legacyRawScope := kvstore.HashKeyPart(fmt.Sprintf("%q/%q/%q", "legacy-refresh-gw", "legacy-project-gw", tc.aicodeGW))
			client, active, errClient := kvstore.CurrentKVClient()
			if errClient != nil || !active {
				t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
			}
			key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(authA.ID)
			legacyDoc := ojson.NewDocString("{}")
			_ = legacyDoc.Set("scope", legacyRawScope)
			_ = legacyDoc.Set("registration", authA.antigravityEnumRegistration)
			_ = legacyDoc.Set("models", map[string]string{
				"gemini-3-flash": "MODEL_CCPA_A_LEGACY",
			})
			if okSet, errSet := client.KVSet(t.Context(), key, legacyDoc.Bytes(), kvstore.KVSetOptions{PX: antigravityModelEnumTTL}); errSet != nil || !okSet {
				t.Fatalf("KVSet legacy = (%v, %v)", okSet, errSet)
			}

			// Because base_urls[0] is filtered out as an AICode gateway, legacy scope fallback must be disabled.
			if got := antigravityLegacyLocalModelEnumScope(authA); got != "" {
				t.Fatalf("antigravityLegacyLocalModelEnumScope([AICode-GW, CCPA-A]) = %q, want empty", got)
			}
			if got := antigravityLegacyLocalModelEnumScope(authB); got != "" {
				t.Fatalf("antigravityLegacyLocalModelEnumScope([AICode-GW, CCPA-B]) = %q, want empty", got)
			}

			// Switching [AICode-GW, CCPA-A] -> [AICode-GW, CCPA-B] must NOT accept CCPA-A's legacy KV snapshot.
			selB := SelectAntigravityModel(t.Context(), authB, "gemini-3-flash", "", nil)
			if selB.Enum != "" {
				t.Fatalf("SelectAntigravityModel([AICode-GW, CCPA-B]) accepted CCPA-A legacy KV snapshot: %+v", selB)
			}
			if _, okSnap := LookupAntigravityAICodeSnapshot(t.Context(), authB); okSnap {
				t.Fatal("LookupAntigravityAICodeSnapshot([AICode-GW, CCPA-B]) unexpectedly accepted CCPA-A legacy KV snapshot")
			}
			if missing, errMissing := AntigravityModelEnumSnapshotMissing(t.Context(), authB); errMissing != nil || !missing {
				t.Fatalf("AntigravityModelEnumSnapshotMissing([AICode-GW, CCPA-B]) = (%v, %v), want (true, nil)", missing, errMissing)
			}
			if StoreAntigravityModelEnums(t.Context(), authB, nil) {
				t.Fatal("StoreAntigravityModelEnums([AICode-GW, CCPA-B], nil) unexpectedly renewed CCPA-A legacy KV snapshot")
			}
		})
	}
}

func TestClearStaleRouteAntigravityModelEnumSnapshotWithStatus(t *testing.T) {
	for _, useKV := range []bool{false, true} {
		modeName := "memory_lru"
		if useKV {
			modeName = "bolt_kv"
		}
		t.Run(modeName, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if useKV {
				kvPath := filepath.Join(t.TempDir(), "force-clear.db")
				t.Cleanup(func() {
					if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
						t.Error(errShutdown)
					}
				})
				if errConfigure := kvstore.ConfigureLocal(true, kvPath); errConfigure != nil {
					t.Fatalf("ConfigureLocal() error = %v", errConfigure)
				}
			}

			auth := &Auth{
				ID:                          "force-clear-" + modeName,
				Provider:                    "antigravity",
				Attributes:                  map[string]string{"base_url": "https://ccpa.example"},
				Metadata:                    map[string]any{"refresh_token": "refresh-force-clear"},
				antigravityEnumRegistration: "reg-force-clear-" + modeName,
			}
			const routeFP = "same-route-fp"
			if !StoreAntigravityModelCatalogFull(
				t.Context(),
				auth,
				map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
				nil,
				nil,
				nil,
				nil,
				&AntigravityAICodeCatalogMetadata{
					UserTier:         "tier-proxy-a",
					FlagsLoaded:      true,
					RouteFingerprint: routeFP,
				},
			) {
				t.Fatal("StoreAntigravityModelCatalogFull() = false")
			}

			// Non-forced clear with matching routeFingerprint leaves snapshot intact without error.
			cleared, errClear := ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(t.Context(), auth, routeFP, false)
			if cleared || errClear != nil {
				t.Fatalf("non-forced clear(same routeFP) = (%v, %v), want (false, nil)", cleared, errClear)
			}
			if got, ok := LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); !ok || got != "MODEL_PLACEHOLDER_M18" {
				t.Fatalf("snapshot unexpectedly removed on non-forced same-route clear: (%q, %v)", got, ok)
			}

			// Canceled context must report an error and leave snapshot untouched.
			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()
			clearedCanceled, errCanceled := ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(canceledCtx, auth, routeFP, true)
			if clearedCanceled || errCanceled == nil {
				t.Fatalf("forced clear with canceled ctx = (%v, %v), want (false, non-nil error)", clearedCanceled, errCanceled)
			}
			if got, ok := LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); !ok || got != "MODEL_PLACEHOLDER_M18" {
				t.Fatalf("snapshot unexpectedly removed on canceled clear: (%q, %v)", got, ok)
			}

			// Forced clear deletes snapshot even when routeFingerprint matches.
			clearedForce, errForce := ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(t.Context(), auth, routeFP, true)
			if !clearedForce || errForce != nil {
				t.Fatalf("forced clear(same routeFP) = (%v, %v), want (true, nil)", clearedForce, errForce)
			}
			if _, ok := LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); ok {
				t.Fatal("LookupAntigravityModelEnum() still returned snapshot after forced clear")
			}
			if _, okMeta := LookupAntigravityAICodeSnapshot(t.Context(), auth); okMeta {
				t.Fatal("LookupAntigravityAICodeSnapshot() still returned metadata after forced clear")
			}
		})
	}

	t.Run("kv_unavailable_returns_error", func(t *testing.T) {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})
		// Pointing ConfigureLocal at an existing directory fails opening bbolt and marks local KV unavailable.
		if errConfigure := kvstore.ConfigureLocal(true, t.TempDir()); errConfigure == nil {
			t.Fatal("ConfigureLocal(dir) = nil, want open error")
		}
		auth := &Auth{
			ID:                          "force-clear-kv-unavailable",
			Provider:                    "antigravity",
			Attributes:                  map[string]string{"base_url": "https://ccpa.example"},
			Metadata:                    map[string]any{"refresh_token": "refresh-kv-unavailable"},
			antigravityEnumRegistration: "reg-kv-unavailable",
		}
		cleared, errClear := ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(t.Context(), auth, "route-fp", true)
		if cleared || errClear == nil {
			t.Fatalf("forced clear with unavailable KV = (%v, %v), want (false, non-nil error)", cleared, errClear)
		}
	})
}

func TestClearStaleRouteAntigravityModelEnumSnapshotIfCurrent_AbortsOnProxySwitchBack(t *testing.T) {
	for _, useKV := range []bool{false, true} {
		modeName := "memory_lru"
		if useKV {
			modeName = "bolt_kv"
		}
		t.Run(modeName, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if useKV {
				kvPath := filepath.Join(t.TempDir(), "proxy-switch-back.db")
				t.Cleanup(func() {
					if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
						t.Error(errShutdown)
					}
				})
				if errConfigure := kvstore.ConfigureLocal(true, kvPath); errConfigure != nil {
					t.Fatalf("ConfigureLocal() error = %v", errConfigure)
				}
			}

			const routeFP = "shared-proxy-route-fp"

			t.Run("auth_proxy_switched_back_before_clear", func(t *testing.T) {
				manager := NewManager(nil, nil, nil)
				authInit := &Auth{
					ID:         "proxy-switch-back-" + modeName,
					Provider:   "antigravity",
					ProxyURL:   "http://proxy-a.invalid:8080",
					Attributes: map[string]string{"base_url": "https://ccpa.example"},
					Metadata:   map[string]any{"refresh_token": "refresh-proxy-switch-back"},
				}
				authA1, errReg := manager.Register(t.Context(), authInit)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				if !manager.StoreAntigravityModelCatalogFull(
					t.Context(),
					authA1,
					map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
					nil,
					nil,
					nil,
					nil,
					&AntigravityAICodeCatalogMetadata{
						UserTier:         "tier-proxy-a",
						FlagsLoaded:      true,
						RouteFingerprint: routeFP,
					},
				) {
					t.Fatal("StoreAntigravityModelCatalogFull(A1) = false")
				}

				// Switch auth ProxyURL to Proxy B (Gen=2), capturing authB for a delayed stale-clear.
				nextB := authA1.Clone()
				nextB.ProxyURL = "http://proxy-b.invalid:8080"
				authB, errUpdB := manager.Update(t.Context(), nextB)
				if errUpdB != nil {
					t.Fatalf("Update(Proxy B) error = %v", errUpdB)
				}

				// Switch auth ProxyURL back to Proxy A (Gen=3) before B's stale-clear executes.
				nextA2 := authB.Clone()
				nextA2.ProxyURL = "http://proxy-a.invalid:8080"
				authA2, errUpdA := manager.Update(t.Context(), nextA2)
				if errUpdA != nil {
					t.Fatalf("Update(Proxy A) error = %v", errUpdA)
				}

				cleared, superseded, errClear := manager.ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(t.Context(), authB, routeFP, true, nil)
				if cleared || !superseded || errClear != nil {
					t.Fatalf("ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(stale authB) = (%v, %v, %v), want (false, true, nil)", cleared, superseded, errClear)
				}
				if got, ok := LookupAntigravityModelEnum(t.Context(), authA2, "gemini-3-flash"); !ok || got != "MODEL_PLACEHOLDER_M18" {
					t.Fatalf("Proxy A snapshot was unexpectedly deleted by delayed Proxy B clear: (%q, %v)", got, ok)
				}
				if meta, okMeta := LookupAntigravityAICodeSnapshot(t.Context(), authA2); !okMeta || meta.UserTier != "tier-proxy-a" {
					t.Fatalf("Proxy A AICode metadata was unexpectedly deleted: (%+v, %v)", meta, okMeta)
				}
			})

			t.Run("route_switched_back_while_waiting_for_key_lock", func(t *testing.T) {
				manager := NewManager(nil, nil, nil)
				authInit := &Auth{
					ID:         "key-lock-switch-back-" + modeName,
					Provider:   "antigravity",
					Attributes: map[string]string{"base_url": "https://ccpa.example"},
					Metadata:   map[string]any{"refresh_token": "refresh-key-lock-switch-back"},
				}
				auth, errReg := manager.Register(t.Context(), authInit)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				if !manager.StoreAntigravityModelCatalogFull(
					t.Context(),
					auth,
					map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
					nil,
					nil,
					nil,
					nil,
					&AntigravityAICodeCatalogMetadata{
						UserTier:         "tier-proxy-a-keylock",
						FlagsLoaded:      true,
						RouteFingerprint: routeFP,
					},
				) {
					t.Fatal("StoreAntigravityModelCatalogFull(A) = false")
				}

				// Hold the per-key KV/LRU lock while B passes the initial check under
				// authMutationLock, then switch the effective route back to A before
				// releasing the per-key lock.
				key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
				unlockKey := lockAntigravityModelEnumKey(key)

				var routeBActive atomic.Bool
				routeBActive.Store(true)
				passedInitialCheck := make(chan struct{})
				var once sync.Once
				guardDelete := func(current *Auth, deleteFn func() (bool, error)) (bool, error) {
					ok := routeBActive.Load()
					once.Do(func() { close(passedInitialCheck) })
					if !ok {
						return true, nil
					}
					if deleteFn == nil {
						return false, nil
					}
					_, errDel := deleteFn()
					return false, errDel
				}

				type clearResult struct {
					cleared    bool
					superseded bool
					err        error
				}
				doneCh := make(chan clearResult, 1)
				go func() {
					cleared, superseded, errClear := manager.ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(t.Context(), auth, routeFP, true, guardDelete)
					doneCh <- clearResult{cleared: cleared, superseded: superseded, err: errClear}
				}()

				<-passedInitialCheck
				// Flip active route back to A before B acquires the per-key lock.
				routeBActive.Store(false)
				unlockKey()

				res := <-doneCh
				if res.cleared || !res.superseded || res.err != nil {
					t.Fatalf("ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(route switched before key lock) = (%v, %v, %v), want (false, true, nil)", res.cleared, res.superseded, res.err)
				}
				if got, ok := LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); !ok || got != "MODEL_PLACEHOLDER_M18" {
					t.Fatalf("Proxy A snapshot was unexpectedly deleted after per-key lock re-check: (%q, %v)", got, ok)
				}
				if meta, okMeta := LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta || meta.UserTier != "tier-proxy-a-keylock" {
					t.Fatalf("Proxy A AICode metadata was unexpectedly deleted after per-key lock re-check: (%+v, %v)", meta, okMeta)
				}
			})

			t.Run("guard_lock_held_continuously_across_delete", func(t *testing.T) {
				manager := NewManager(nil, nil, nil)
				authInit := &Auth{
					ID:         "guard-continuous-lock-" + modeName,
					Provider:   "antigravity",
					Attributes: map[string]string{"base_url": "https://ccpa.example"},
					Metadata:   map[string]any{"refresh_token": "refresh-guard-continuous-lock"},
				}
				auth, errReg := manager.Register(t.Context(), authInit)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				if !manager.StoreAntigravityModelCatalogFull(
					t.Context(),
					auth,
					map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
					nil,
					nil,
					nil,
					nil,
					&AntigravityAICodeCatalogMetadata{
						UserTier:         "tier-proxy-a-guard",
						FlagsLoaded:      true,
						RouteFingerprint: routeFP,
					},
				) {
					t.Fatal("StoreAntigravityModelCatalogFull() = false")
				}

				var cfgMu sync.RWMutex
				globalProxy := "http://proxy-b.invalid:8080"
				var deleteExecutedUnderRLock atomic.Bool
				var deletedPublishedFlag atomic.Bool
				guardDelete := func(current *Auth, deleteFn func() (bool, error)) (bool, error) {
					cfgMu.RLock()
					defer cfgMu.RUnlock()
					if globalProxy != "http://proxy-b.invalid:8080" {
						return true, nil
					}
					if deleteFn == nil {
						return false, nil
					}
					if cfgMu.TryLock() {
						cfgMu.Unlock()
						t.Error("expected cfgMu.RLock to be held continuously across deleteFn")
					} else {
						deleteExecutedUnderRLock.Store(true)
					}
					deletedPublished, errDel := deleteFn()
					deletedPublishedFlag.Store(deletedPublished)
					return false, errDel
				}

				cleared, superseded, errClear := manager.ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(t.Context(), auth, routeFP, true, guardDelete)
				if !cleared || superseded || errClear != nil {
					t.Fatalf("ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent() = (%v, %v, %v), want (true, false, nil)", cleared, superseded, errClear)
				}
				if !deleteExecutedUnderRLock.Load() {
					t.Fatal("expected guardDelete to execute deleteFn while holding cfgMu.RLock")
				}
				if !deletedPublishedFlag.Load() {
					t.Fatal("expected deleteFn to report deletedPublished=true when active backend snapshot was deleted")
				}
				if _, ok := LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); ok {
					t.Fatal("expected stale snapshot to be deleted when route remained Proxy B")
				}
			})
		})
	}
}

func TestAntigravityAICodeSnapshotQuotaProjectSkippingAndCleartextBaseURL(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	// Cleartext http://businessaicode.googleapis.com must be excluded from CCPA probes
	// AND rejected as an explicit AICode base URL override.
	cleartextAuth := &Auth{
		ID:         "cleartext-aicode-base",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"project_id": "proj-clean"},
	}
	if !IsAntigravityAICodeHost("http://businessaicode.googleapis.com") {
		t.Fatal("IsAntigravityAICodeHost must identify http://businessaicode.googleapis.com to exclude it from CCPA probes")
	}
	if urls := AntigravityEffectiveModelProbeBaseURLs(cleartextAuth); len(urls) != 1 || urls[0] != antigravity.DailyAPIEndpoint {
		t.Fatalf("AntigravityEffectiveModelProbeBaseURLs(http businessaicode) = %v, want [%s]", urls, antigravity.DailyAPIEndpoint)
	}
	if base, explicit := resolveAntigravityExplicitAICodeBaseURL(cleartextAuth); explicit || base != "" {
		t.Fatalf("resolveAntigravityExplicitAICodeBaseURL(http businessaicode) = (%q, %v), want (%q, false)", base, explicit, "")
	}

	// Invalid quota_project candidates must be skipped so routeFingerprint matches fallback project_id.
	invalidValues := []string{"projects/", "projects/projects/p", "projects/ proj-a", "proj-a\r\n"}
	baselineAuth := &Auth{
		ID:       "quota-baseline",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-fallback"},
	}
	cfgV1Alpha := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
	}
	baselineFP := AntigravitySnapshotRouteFingerprint(baselineAuth, cfgV1Alpha)
	for _, bad := range invalidValues {
		attrBad := &Auth{
			ID:         "quota-bad-attr",
			Provider:   "antigravity",
			Attributes: map[string]string{"quota_project": bad},
			Metadata:   map[string]any{"quota_project": bad, "project_id": "proj-fallback"},
		}
		if got := resolveAntigravityAICodeQuotaProjectForSnapshot(attrBad); got != "proj-fallback" {
			t.Fatalf("resolveAntigravityAICodeQuotaProjectForSnapshot(bad=%q) = %q, want proj-fallback", bad, got)
		}
		if gotFP := AntigravitySnapshotRouteFingerprint(attrBad, cfgV1Alpha); gotFP != baselineFP {
			t.Fatalf("routeFingerprint mismatch for skipped bad quota %q: got %q, want %q", bad, gotFP, baselineFP)
		}
	}

	// Invalid administrator candidates are skipped, and credential metadata never becomes a route.
	for _, tc := range []struct {
		name string
		auth *Auth
		want string
	}{
		{
			name: "http_attr_does_not_trust_https_metadata",
			auth: &Auth{
				ID:         "skip-http-to-meta",
				Provider:   "antigravity",
				Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
				Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
			},
			want: "",
		},
		{
			name: "crlf_attr_and_metadata_both_rejected",
			auth: &Auth{
				ID:         "skip-crlf-to-meta",
				Provider:   "antigravity",
				Attributes: map[string]string{"base_url": "https://businessaicode.googleapis.com\r\n"},
				Metadata:   map[string]any{"base_url": "https://preprod-aicode.sandbox.googleapis.com"},
			},
			want: "",
		},
		{
			name: "base_urls_skips_http_to_https_business",
			auth: &Auth{
				ID:         "skip-base-urls",
				Provider:   "antigravity",
				Attributes: map[string]string{"base_urls": "http://businessaicode.googleapis.com, https://businessaicode.googleapis.com"},
			},
			want: "https://businessaicode.googleapis.com",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ResolveAntigravityCustomAICodeBaseURL(tc.auth)
			if ok != (tc.want != "") || got != tc.want {
				t.Fatalf("ResolveAntigravityCustomAICodeBaseURL() = (%q, %v), want (%q, true)", got, ok, tc.want)
			}
			gotExplicit, explicit := resolveAntigravityExplicitAICodeBaseURL(tc.auth)
			if explicit != (tc.want != "") || gotExplicit != tc.want {
				t.Fatalf("resolveAntigravityExplicitAICodeBaseURL() = (%q, %v), want (%q, true)", gotExplicit, explicit, tc.want)
			}
		})
	}

	// Trailing CRLF as sole candidate must be strictly rejected (not trimmed away).
	crlfOnly := &Auth{
		ID:         "crlf-only-base",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if got, ok := ResolveAntigravityCustomAICodeBaseURL(crlfOnly); ok || got != "" {
		t.Fatalf("ResolveAntigravityCustomAICodeBaseURL(crlf-only) = (%q, %v), want (%q, false)", got, ok, "")
	}

	// Legacy quota project aliases (quotaProject, projectId, project) match Home precedence and routeFingerprint.
	for _, aliasKey := range []string{"quotaProject", "projectId", "project"} {
		legacyAuth := &Auth{
			ID:       "legacy-alias-" + aliasKey,
			Provider: "antigravity",
			Metadata: map[string]any{aliasKey: "projects/proj-fallback"},
		}
		if got := ResolveAntigravityAICodeQuotaProject(legacyAuth); got != "proj-fallback" {
			t.Fatalf("ResolveAntigravityAICodeQuotaProject(%s) = %q, want proj-fallback", aliasKey, got)
		}
		if gotFP := AntigravitySnapshotRouteFingerprint(legacyAuth, cfgV1Alpha); gotFP != baselineFP {
			t.Fatalf("routeFingerprint(%s) = %q, want %q", aliasKey, gotFP, baselineFP)
		}
	}
}

func TestSelectAntigravityModelAICodeMetadataSuppressed(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "suppressed-aicode.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			manager := NewManager(nil, nil, nil)
			auth, errReg := manager.Register(t.Context(), &Auth{
				ID:       "suppressed-aicode-" + mode,
				Provider: "antigravity",
				Metadata: map[string]any{"refresh_token": "rt-suppressed-" + mode},
			})
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() { SetAntigravityAICodeMetadataSuppressed(auth.ID, false) })

			meta := &AntigravityAICodeCatalogMetadata{
				Experiences: map[string]string{"gemini-3-flash": "exp-r4"},
				SurfaceConfig: &AntigravityAICodeSurfaceConfig{
					AgentExperiences: &AntigravityAICodeExperienceGroup{
						ExperienceNames:   []string{"exp-r4"},
						DefaultExperience: "exp-r4",
					},
				},
				UserTier:         "g1-pro-tier",
				UserTierEndpoint: "https://daily-cloudcode-pa.sandbox.googleapis.com",
				ExperimentFlags: map[string]bool{
					AntigravityAICodeFlagUseJetskiEndpoint:  true,
					AntigravityAICodeFlagUsePreprodEndpoint: true,
				},
				FlagsLoaded: true,
			}
			if !manager.StoreAntigravityModelCatalogFull(
				t.Context(),
				auth,
				map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
				nil,
				nil,
				nil,
				nil,
				meta,
			) {
				t.Fatal("StoreAntigravityModelCatalogFull() = false")
			}

			SetAntigravityAICodeMetadataSuppressed(auth.ID, true)
			if !IsAntigravityAICodeMetadataSuppressed(auth.ID) {
				t.Fatal("IsAntigravityAICodeMetadataSuppressed() = false, want true")
			}
			suppressedSel := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if suppressedSel.Enum != "MODEL_PLACEHOLDER_M18" {
				t.Fatalf("suppressed selection Enum = %q, want MODEL_PLACEHOLDER_M18", suppressedSel.Enum)
			}
			if suppressedSel.AICodeUserTier != "" ||
				suppressedSel.AICodeJetskiEnabled ||
				suppressedSel.AICodePreprodEnabled ||
				suppressedSel.AICodeFlagsLoaded ||
				len(suppressedSel.AICodeExperimentFlags) > 0 ||
				suppressedSel.AICodeSurfaceConfig != nil ||
				suppressedSel.AICodeExperience != "" {
				t.Fatalf("suppressed selection leaked AICode metadata: %+v", suppressedSel)
			}

			// Clearing suppression restores normal snapshot resolution.
			SetAntigravityAICodeMetadataSuppressed(auth.ID, false)
			if IsAntigravityAICodeMetadataSuppressed(auth.ID) {
				t.Fatal("IsAntigravityAICodeMetadataSuppressed() = true after clear, want false")
			}
			restoredSel := SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if restoredSel.Enum != "MODEL_PLACEHOLDER_M18" ||
				restoredSel.AICodeUserTier != "g1-pro-tier" ||
				!restoredSel.AICodeJetskiEnabled ||
				!restoredSel.AICodePreprodEnabled ||
				!restoredSel.AICodeFlagsLoaded ||
				restoredSel.AICodeSurfaceConfig == nil ||
				restoredSel.AICodeExperience != "exp-r4" {
				t.Fatalf("restored selection = %+v, want full AICode metadata", restoredSel)
			}

			// Removing the credential must clean up any active suppression entry.
			SetAntigravityAICodeMetadataSuppressed(auth.ID, true)
			manager.Remove(t.Context(), auth.ID)
			if IsAntigravityAICodeMetadataSuppressed(auth.ID) {
				t.Fatal("Manager.Remove() did not clear AICode metadata suppression")
			}
		})
	}
}

type antigravityInvalidateHookSelector struct {
	RoundRobinSelector
	onInvalidate func(authID string)
}

func (s *antigravityInvalidateHookSelector) InvalidateAuth(authID string) {
	if s.onInvalidate != nil {
		s.onInvalidate(authID)
	}
}

func TestManagerRemoveIfDoesNotClearConcurrentReregisteredAICodeSuppression(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "removeif-race-aicode.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			authID := "removeif-rereg-race-" + mode
			svcOwnerA := NextAntigravitySuppressionOwnerID()
			svcOwnerB := NextAntigravitySuppressionOwnerID()
			t.Cleanup(func() {
				ClearAntigravityAICodeMetadataSuppressedOwner(svcOwnerA)
				ClearAntigravityAICodeMetadataSuppressedOwner(svcOwnerB)
			})

			selector := &antigravityInvalidateHookSelector{}
			managerA := NewManager(nil, selector, nil)
			managerB := NewManager(nil, nil, nil)

			auth1, errReg1 := managerA.Register(t.Context(), &Auth{
				ID:       authID,
				Provider: "antigravity",
				Metadata: map[string]any{"refresh_token": "rt-epoch-1-" + mode},
			})
			if errReg1 != nil {
				t.Fatalf("managerA.Register(auth1) error = %v", errReg1)
			}
			authB, errRegB := managerB.Register(t.Context(), &Auth{
				ID:       authID,
				Provider: "antigravity",
				Metadata: map[string]any{"refresh_token": "rt-mgr-b-" + mode},
			})
			if errRegB != nil {
				t.Fatalf("managerB.Register(authB) error = %v", errRegB)
			}

			SetAntigravityAICodeMetadataSuppressedForManager(svcOwnerA, managerA.AntigravitySuppressionOwnerID(), auth1.RegistrationEpoch, auth1.ID, true)
			SetAntigravityAICodeMetadataSuppressedForManager(svcOwnerB, managerB.AntigravitySuppressionOwnerID(), authB.RegistrationEpoch, authB.ID, true)

			staleMeta := &AntigravityAICodeCatalogMetadata{
				Experiences: map[string]string{"gemini-3-flash": "exp-rereg"},
				SurfaceConfig: &AntigravityAICodeSurfaceConfig{
					AgentExperiences: &AntigravityAICodeExperienceGroup{
						ExperienceNames:   []string{"exp-rereg"},
						DefaultExperience: "exp-rereg",
					},
				},
				UserTier:         "g1-pro-tier",
				UserTierEndpoint: "https://daily-cloudcode-pa.sandbox.googleapis.com",
				ExperimentFlags: map[string]bool{
					AntigravityAICodeFlagUseJetskiEndpoint:  true,
					AntigravityAICodeFlagUsePreprodEndpoint: true,
				},
				FlagsLoaded: true,
			}

			var (
				once    sync.Once
				hookRan bool
				hookErr string
				auth2   *Auth
			)
			// Deterministically interleave re-registration + new suppression in the
			// post-unlock window of Manager.RemoveIf (after m.mu.Unlock and releaseMutation).
			selector.onInvalidate = func(id string) {
				once.Do(func() {
					hookRan = true
					if isAntigravityAICodeMetadataSuppressedForAuth(auth1) {
						hookErr = "auth1 suppression was not cleared before m.mu.Unlock"
						return
					}
					if !isAntigravityAICodeMetadataSuppressedForAuth(authB) {
						hookErr = "managerA.RemoveIf cleared unrelated managerB suppression"
						return
					}
					var errReg2 error
					auth2, errReg2 = managerA.Register(t.Context(), &Auth{
						ID:       id,
						Provider: "antigravity",
						Metadata: map[string]any{"refresh_token": "rt-epoch-2-" + mode},
					})
					if errReg2 != nil {
						hookErr = fmt.Sprintf("re-register auth2 error = %v", errReg2)
						return
					}
					if !managerA.StoreAntigravityModelCatalogFull(
						t.Context(),
						auth2,
						map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
						nil,
						nil,
						nil,
						nil,
						staleMeta,
					) {
						hookErr = "StoreAntigravityModelCatalogFull(auth2) = false"
						return
					}
					SetAntigravityAICodeMetadataSuppressedForManager(svcOwnerA, managerA.AntigravitySuppressionOwnerID(), auth2.RegistrationEpoch, auth2.ID, true)
				})
			}

			if !managerA.RemoveIf(t.Context(), auth1.ID, nil) {
				t.Fatal("managerA.RemoveIf() = false, want true")
			}
			if !hookRan {
				t.Fatal("expected invalidate hook to execute during Manager.RemoveIf")
			}
			if hookErr != "" {
				t.Fatalf("interleaved hook failure: %s", hookErr)
			}
			if auth2 == nil || auth2.RegistrationEpoch <= auth1.RegistrationEpoch {
				t.Fatalf("re-registered auth2 = %+v, want RegistrationEpoch > %d", auth2, auth1.RegistrationEpoch)
			}
			if !isAntigravityAICodeMetadataSuppressedForAuth(auth2) {
				t.Fatal("Manager.RemoveIf cleared suppression mark belonging to newly re-registered auth2")
			}
			if !isAntigravityAICodeMetadataSuppressedForAuth(authB) {
				t.Fatal("Manager.RemoveIf / re-registration cleared suppression mark belonging to managerB")
			}

			sel2 := SelectAntigravityModel(t.Context(), auth2, "gemini-3-flash", "", nil)
			if sel2.Enum != "MODEL_PLACEHOLDER_M18" {
				t.Fatalf("auth2 selection Enum = %q, want MODEL_PLACEHOLDER_M18", sel2.Enum)
			}
			if sel2.AICodeUserTier != "" ||
				sel2.AICodeJetskiEnabled ||
				sel2.AICodePreprodEnabled ||
				sel2.AICodeFlagsLoaded ||
				len(sel2.AICodeExperimentFlags) > 0 ||
				sel2.AICodeSurfaceConfig != nil ||
				sel2.AICodeExperience != "" {
				t.Fatalf("auth2 SelectAntigravityModel leaked stale AICode metadata after old RemoveIf: %+v", sel2)
			}

			// Even a delayed epoch-scoped clear for the removed epoch must never wipe auth2.
			clearAntigravityAICodeMetadataSuppressedForManagerEpoch(managerA.AntigravitySuppressionOwnerID(), auth2.ID, auth1.RegistrationEpoch)
			if !isAntigravityAICodeMetadataSuppressedForAuth(auth2) {
				t.Fatal("old-epoch scoped clear wiped suppression for newer registration epoch")
			}

			ClearAntigravityAICodeMetadataSuppressedOwner(svcOwnerA)
			if isAntigravityAICodeMetadataSuppressedForAuth(auth2) {
				t.Fatal("ClearAntigravityAICodeMetadataSuppressedOwner(svcOwnerA) did not clear auth2")
			}
			if !isAntigravityAICodeMetadataSuppressedForAuth(authB) {
				t.Fatal("ClearAntigravityAICodeMetadataSuppressedOwner(svcOwnerA) cleared unrelated svcOwnerB")
			}
			ClearAntigravityAICodeMetadataSuppressedOwner(svcOwnerB)
			if IsAntigravityAICodeMetadataSuppressed(authID) {
				t.Fatal("suppression map retained entries after all owners cleared")
			}
		})
	}
}

type antigravityReloadTestStore struct {
	mu    sync.Mutex
	items []*Auth
}

func (s *antigravityReloadTestStore) List(_ context.Context) ([]*Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Auth, 0, len(s.items))
	for _, item := range s.items {
		if item != nil {
			out = append(out, item.Clone())
		}
	}
	return out, nil
}

func (s *antigravityReloadTestStore) Save(_ context.Context, auth *Auth) (string, error) {
	if auth == nil {
		return "", nil
	}
	return auth.ID, nil
}

func (s *antigravityReloadTestStore) Delete(_ context.Context, _ string) error {
	return nil
}

func TestManagerLoadCarriesForwardAICodeMetadataSuppression(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "load-carry-forward.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			authID := "load-carry-forward-" + mode
			svcOwner := NextAntigravitySuppressionOwnerID()
			t.Cleanup(func() {
				ClearAntigravityAICodeMetadataSuppressedOwner(svcOwner)
			})

			store := &antigravityReloadTestStore{
				items: []*Auth{
					{
						ID:       authID,
						Provider: "antigravity",
						Metadata: map[string]any{"refresh_token": "rt-load-carry-" + mode},
					},
				},
			}
			manager := NewManager(store, nil, nil)
			if errLoad := manager.Load(t.Context()); errLoad != nil {
				t.Fatalf("initial Manager.Load() error = %v", errLoad)
			}
			auth1, ok1 := manager.GetByID(authID)
			if !ok1 || auth1 == nil || auth1.RegistrationEpoch != 1 || auth1.AntigravityEnumRegistrationID() == 0 {
				t.Fatalf("initial loaded auth = (%+v, %v), want RegistrationEpoch=1 and non-zero AntigravityEnumRegistrationID", auth1, ok1)
			}

			staleMeta := &AntigravityAICodeCatalogMetadata{
				Experiences: map[string]string{"gemini-3-flash": "exp-load-carry"},
				SurfaceConfig: &AntigravityAICodeSurfaceConfig{
					AgentExperiences: &AntigravityAICodeExperienceGroup{
						ExperienceNames:   []string{"exp-load-carry"},
						DefaultExperience: "exp-load-carry",
					},
				},
				UserTier:         "g1-pro-tier",
				UserTierEndpoint: "https://daily-cloudcode-pa.sandbox.googleapis.com",
				ExperimentFlags: map[string]bool{
					AntigravityAICodeFlagUseJetskiEndpoint:  true,
					AntigravityAICodeFlagUsePreprodEndpoint: true,
				},
				FlagsLoaded: true,
			}
			if !manager.StoreAntigravityModelCatalogFull(
				t.Context(),
				auth1,
				map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
				nil,
				nil,
				nil,
				nil,
				staleMeta,
			) {
				t.Fatal("StoreAntigravityModelCatalogFull() = false")
			}

			baseline := SelectAntigravityModel(t.Context(), auth1, "gemini-3-flash", "", nil)
			if baseline.Enum != "MODEL_PLACEHOLDER_M18" || baseline.AICodeUserTier != "g1-pro-tier" || !baseline.AICodeJetskiEnabled {
				t.Fatalf("baseline selection = %+v, want MODEL_PLACEHOLDER_M18 with stale AICode metadata", baseline)
			}

			mgrID := manager.AntigravitySuppressionOwnerID()
			SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, auth1.RegistrationEpoch, authID, true)

			// Reload the existing credential in place: RegistrationEpoch advances 1 -> 2
			// while preserving the existing snapshot registration identity.
			if errReload := manager.Load(t.Context()); errReload != nil {
				t.Fatalf("reload Manager.Load() error = %v", errReload)
			}
			auth2, ok2 := manager.GetByID(authID)
			if !ok2 || auth2 == nil || auth2.RegistrationEpoch != 2 {
				t.Fatalf("reloaded auth2 = (%+v, %v), want RegistrationEpoch=2", auth2, ok2)
			}
			if auth2.antigravityEnumRegistration != auth1.antigravityEnumRegistration ||
				auth2.AntigravityEnumRegistrationID() != auth1.AntigravityEnumRegistrationID() {
				t.Fatalf("reloaded snapshot registration changed: got (%q, %d), want (%q, %d)", auth2.antigravityEnumRegistration, auth2.AntigravityEnumRegistrationID(), auth1.antigravityEnumRegistration, auth1.AntigravityEnumRegistrationID())
			}

			assertSuppressed := func(label string, target *Auth) {
				t.Helper()
				sel := SelectAntigravityModel(t.Context(), target, "gemini-3-flash", "", nil)
				if sel.Enum != "MODEL_PLACEHOLDER_M18" {
					t.Fatalf("%s: selection Enum = %q, want MODEL_PLACEHOLDER_M18", label, sel.Enum)
				}
				if sel.AICodeUserTier != "" ||
					sel.AICodeJetskiEnabled ||
					sel.AICodePreprodEnabled ||
					sel.AICodeFlagsLoaded ||
					len(sel.AICodeExperimentFlags) > 0 ||
					sel.AICodeSurfaceConfig != nil ||
					sel.AICodeExperience != "" {
					t.Fatalf("%s: SelectAntigravityModel leaked stale AICode metadata after in-place reload: %+v", label, sel)
				}
			}

			assertSuppressed("after reload 1->2", auth2)

			// Re-asserting suppression with the original epoch must not downgrade the carried-forward epoch.
			SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, auth1.RegistrationEpoch, authID, true)
			assertSuppressed("after re-asserting origin epoch", auth2)

			// Clearing with the original Service epoch (prevEpoch=1) must clear cleanly without leaking.
			SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, auth1.RegistrationEpoch, authID, false)
			if IsAntigravityAICodeMetadataSuppressed(authID) {
				t.Fatal("suppression leaked after clearing with origin epoch 1")
			}
			restored2 := SelectAntigravityModel(t.Context(), auth2, "gemini-3-flash", "", nil)
			if restored2.Enum != "MODEL_PLACEHOLDER_M18" || restored2.AICodeUserTier != "g1-pro-tier" || !restored2.AICodeJetskiEnabled {
				t.Fatalf("selection after clear(epoch 1) = %+v, want restored metadata", restored2)
			}

			// Suppress at epoch 2, reload again (2 -> 3), verify suppression carries forward,
			// then clear with the new epoch (3) and verify clean removal.
			SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, auth2.RegistrationEpoch, authID, true)
			if errReload2 := manager.Load(t.Context()); errReload2 != nil {
				t.Fatalf("second reload Manager.Load() error = %v", errReload2)
			}
			auth3, ok3 := manager.GetByID(authID)
			if !ok3 || auth3 == nil || auth3.RegistrationEpoch != 3 {
				t.Fatalf("reloaded auth3 = (%+v, %v), want RegistrationEpoch=3", auth3, ok3)
			}
			if auth3.antigravityEnumRegistration != auth1.antigravityEnumRegistration {
				t.Fatalf("second reload changed snapshot registration: got %q, want %q", auth3.antigravityEnumRegistration, auth1.antigravityEnumRegistration)
			}
			assertSuppressed("after reload 2->3", auth3)

			// A stale clear for an earlier epoch (1) must not wipe suppression armed at epoch 2.
			SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, auth1.RegistrationEpoch, authID, false)
			assertSuppressed("after stale clear(epoch 1)", auth3)

			// Clearing with the reloaded epoch (3) must clear cleanly without leaking.
			SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, auth3.RegistrationEpoch, authID, false)
			if IsAntigravityAICodeMetadataSuppressed(authID) {
				t.Fatal("suppression leaked after clearing with reloaded epoch 3")
			}
			restored3 := SelectAntigravityModel(t.Context(), auth3, "gemini-3-flash", "", nil)
			if restored3.Enum != "MODEL_PLACEHOLDER_M18" || restored3.AICodeUserTier != "g1-pro-tier" || !restored3.AICodeJetskiEnabled {
				t.Fatalf("selection after clear(epoch 3) = %+v, want restored metadata", restored3)
			}
		})
	}
}

func TestAdvanceAntigravityAICodeMetadataSuppressedForManager(t *testing.T) {
	const authID = "advance-suppression-range-auth"
	svcOwner := NextAntigravitySuppressionOwnerID()
	mgrID := NextAntigravitySuppressionOwnerID()
	t.Cleanup(func() {
		ClearAntigravityAICodeMetadataSuppressedOwner(svcOwner)
	})

	mkAuth := func(epoch uint64) *Auth {
		return &Auth{
			ID:                          authID,
			Provider:                    "antigravity",
			RegistrationEpoch:           epoch,
			antigravitySuppressionOwner: mgrID,
		}
	}

	SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, 1, authID, true)
	// Advance directly from epoch 1 to epoch 3 without adding duplicate tokens.
	AdvanceAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, 3, authID)

	antigravityAICodeSuppressedMu.RLock()
	tokenCount := len(antigravityAICodeSuppressedKeys[authID])
	antigravityAICodeSuppressedMu.RUnlock()
	if tokenCount != 1 {
		t.Fatalf("token count after advance = %d, want 1", tokenCount)
	}
	for _, epoch := range []uint64{1, 2, 3} {
		if !isAntigravityAICodeMetadataSuppressedForAuth(mkAuth(epoch)) {
			t.Fatalf("epoch %d not suppressed after advancing [1..3]", epoch)
		}
	}
	if isAntigravityAICodeMetadataSuppressedForAuth(mkAuth(4)) {
		t.Fatal("epoch 4 unexpectedly suppressed before advancing to 4")
	}

	// A delayed lower advance must not downgrade an already carried-forward upper bound.
	carryForwardAntigravityAICodeMetadataSuppression(mgrID, authID, 3, 4)
	AdvanceAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, 2, authID)
	if !isAntigravityAICodeMetadataSuppressedForAuth(mkAuth(4)) {
		t.Fatal("delayed advance(2) downgraded carried-forward epoch 4")
	}

	// Clearing at epoch 3 removes the single [1..4] token cleanly because origin epoch 1 <= 3.
	SetAntigravityAICodeMetadataSuppressedForManager(svcOwner, mgrID, 3, authID, false)
	if IsAntigravityAICodeMetadataSuppressed(authID) {
		t.Fatal("suppression leaked after clearing widened token")
	}
}

func TestAntigravityAICodeMendelCutoverFlagConstantsAndSelection(t *testing.T) {
	wantFlags := map[string]string{
		"jetski":            AntigravityAICodeFlagUseJetskiEndpoint,
		"preprod":           AntigravityAICodeFlagUsePreprodEndpoint,
		"traffic_migration": AntigravityAICodeFlagEnableInferenceTrafficMigration,
		"sign_out":          AntigravityAICodeFlagSignOutMissingAICodeScope,
		"mendel":            AntigravityAICodeFlagUseAICodeMendel,
		"fetch_licenses":    AntigravityAICodeFlagUseFetchLicenses,
		"shadow_models":     AntigravityAICodeFlagShadowCallAICodeModels,
		"shadow_licenses":   AntigravityAICodeFlagShadowCallAICodeFetchLicenses,
		"dark_launch_quota": AntigravityAICodeFlagDarkLaunchQuotaStatus,
	}
	expected := map[string]string{
		"jetski":            "use-aicode-jetski-endpoint",
		"preprod":           "use-aicode-preprod-endpoint",
		"traffic_migration": "enable-inference-traffic-migration",
		"sign_out":          "sign-out-missing-aicode-scope",
		"mendel":            "use-aicode-mendel",
		"fetch_licenses":    "use-aicode-fetch-licenses",
		"shadow_models":     "shadow-call-aicode-models",
		"shadow_licenses":   "shadow-call-aicode-fetch-licenses",
		"dark_launch_quota": "dark-launch-aicode-quota-status",
	}
	for k, want := range expected {
		if got := wantFlags[k]; got != want {
			t.Fatalf("flag %s = %q, want %q", k, got, want)
		}
	}

	var sel AntigravityModelSelection
	sel.applyAICodeMetadata(AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			AntigravityAICodeFlagEnableInferenceTrafficMigration: true,
			AntigravityAICodeFlagSignOutMissingAICodeScope:       true,
		},
		FlagsLoaded: true,
	})
	if !sel.AICodeTrafficMigrationEnabled || !sel.AICodeFlagsLoaded {
		t.Fatalf("applyAICodeMetadata() TrafficMigration=%v FlagsLoaded=%v, want true/true", sel.AICodeTrafficMigrationEnabled, sel.AICodeFlagsLoaded)
	}
	if !sel.AICodeExperimentFlags[AntigravityAICodeFlagSignOutMissingAICodeScope] {
		t.Fatal("expected sign-out-missing-aicode-scope flag preserved in AICodeExperimentFlags")
	}
}

func TestSelectAntigravityModelStaticGroupWebSearchFallback(t *testing.T) {
	models := map[string]string{
		"gemini-4-neon-low":    "MODEL_PLACEHOLDER_M534",
		"gemini-4-neon-high":   "MODEL_PLACEHOLDER_M532",
		"gemini-4-neon-xhigh":  "MODEL_PLACEHOLDER_M535",
		"claude-opus-5-5-low":  "MODEL_CLAUDE_LOW",
		"claude-opus-5-5-high": "MODEL_CLAUDE_HIGH",
	}
	groups := map[string]map[string]int{
		"gemini-4-neon":   {"low": 262144, "high": 262144, "xhigh": 262144},
		"claude-opus-5-5": {"low": 64000, "high": 64000},
	}

	for _, useKV := range []bool{false, true} {
		mode := "memory"
		if useKV {
			mode = "local-kv"
		}
		t.Run(mode, func(t *testing.T) {
			if useKV {
				path := filepath.Join(t.TempDir(), "state.db")
				if errCfg := kvstore.ConfigureLocal(true, path); errCfg != nil {
					t.Fatal(errCfg)
				}
				t.Cleanup(func() {
					_ = kvstore.ShutdownLocal()
				})
			} else {
				_ = kvstore.ShutdownLocal()
			}
			manager := NewManager(nil, nil, nil)
			auth := &Auth{
				ID:       "ag-static-group-ws-" + mode,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"refresh_token": "rt-" + mode,
					"project_id":    "proj-" + mode,
				},
			}
			registered, errRegister := manager.Register(t.Context(), auth)
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			if !manager.StoreAntigravityModelCatalog(t.Context(), registered, models, groups, nil) {
				t.Fatal("StoreAntigravityModelCatalog(nil webSearch) = false")
			}

			gotHigh := SelectAntigravityModel(t.Context(), registered, "gemini-4-neon-xhigh", "high", nil)
			if gotHigh.ID != "gemini-4-neon-high" || !gotHigh.WebSearch {
				t.Fatalf("SelectAntigravityModel(gemini-4-neon-xhigh, high) = %+v, want ID=gemini-4-neon-high WebSearch=true", gotHigh)
			}
			gotLow := SelectAntigravityModel(t.Context(), registered, "gemini-4-neon-xhigh", "low", nil)
			if gotLow.ID != "gemini-4-neon-low" || !gotLow.WebSearch {
				t.Fatalf("SelectAntigravityModel(gemini-4-neon-xhigh, low) = %+v, want ID=gemini-4-neon-low WebSearch=true", gotLow)
			}
			gotClaude := SelectAntigravityModel(t.Context(), registered, "claude-opus-5-5-high", "low", nil)
			if gotClaude.ID != "claude-opus-5-5-low" || gotClaude.WebSearch {
				t.Fatalf("SelectAntigravityModel(claude-opus-5-5-high, low) = %+v, want ID=claude-opus-5-5-low WebSearch=false", gotClaude)
			}

			if !manager.StoreAntigravityModelCatalog(t.Context(), registered, models, groups, map[string]bool{"gemini-4-neon-high": false}) {
				t.Fatal("StoreAntigravityModelCatalog(explicit false) = false")
			}
			gotVeto := SelectAntigravityModel(t.Context(), registered, "gemini-4-neon-xhigh", "high", nil)
			if gotVeto.ID != "gemini-4-neon-high" || gotVeto.WebSearch || !gotVeto.WebSearchExplicit {
				t.Fatalf("SelectAntigravityModel(explicit false) = %+v, want WebSearch=false WebSearchExplicit=true", gotVeto)
			}
			gotDirectSame := SelectAntigravityModel(t.Context(), registered, "gemini-4-neon-high", "high", nil)
			if gotDirectSame.ID != "gemini-4-neon-high" || gotDirectSame.WebSearch || !gotDirectSame.WebSearchExplicit {
				t.Fatalf("SelectAntigravityModel(direct same-level explicit false) = %+v, want WebSearch=false WebSearchExplicit=true", gotDirectSame)
			}
			gotDirectNoEffort := SelectAntigravityModel(t.Context(), registered, "gemini-4-neon-high", "", nil)
			if gotDirectNoEffort.ID != "gemini-4-neon-high" || gotDirectNoEffort.WebSearch || !gotDirectNoEffort.WebSearchExplicit {
				t.Fatalf("SelectAntigravityModel(direct no-effort explicit false) = %+v, want WebSearch=false WebSearchExplicit=true", gotDirectNoEffort)
			}

			// Deprecated reroute without thinking level resolves web search for the final target ID.
			depModels := map[string]string{
				"gemini-4-hydrogen-high":    "MODEL_PLACEHOLDER_M650",
				"gemini-4-neon-ultra-turbo": "MODEL_PLACEHOLDER_M539",
				"claude-opus-5-5-low":       "MODEL_CLAUDE_LOW",
			}
			depGroups := map[string]map[string]int{
				"gemini-4-neon": {"ultra-turbo": 262144},
			}
			depReroutes := map[string]string{
				"gemini-3.8-flash":    "gemini-4-hydrogen-high",
				"legacy-neon-custom":  "gemini-4-neon-ultra-turbo",
				"legacy-claude-alias": "claude-opus-5-5-low",
			}
			if !manager.StoreAntigravityModelCatalogWithDeprecations(t.Context(), registered, depModels, depGroups, nil, depReroutes, nil) {
				t.Fatal("StoreAntigravityModelCatalogWithDeprecations() = false")
			}
			gotReroute := SelectAntigravityModel(t.Context(), registered, "gemini-3.8-flash", "", nil)
			if gotReroute.ID != "gemini-4-hydrogen-high" || !gotReroute.WebSearch {
				t.Fatalf("SelectAntigravityModel(deprecated reroute to hydrogen-high) = %+v, want ID=gemini-4-hydrogen-high WebSearch=true", gotReroute)
			}
			gotCustomReroute := SelectAntigravityModel(t.Context(), registered, "legacy-neon-custom", "", nil)
			if gotCustomReroute.ID != "gemini-4-neon-ultra-turbo" || !gotCustomReroute.WebSearch {
				t.Fatalf("SelectAntigravityModel(deprecated reroute to grouped custom suffix) = %+v, want ID=gemini-4-neon-ultra-turbo WebSearch=true", gotCustomReroute)
			}
			gotClaudeReroute := SelectAntigravityModel(t.Context(), registered, "legacy-claude-alias", "", nil)
			if gotClaudeReroute.ID != "claude-opus-5-5-low" || gotClaudeReroute.WebSearch {
				t.Fatalf("SelectAntigravityModel(deprecated reroute to claude-opus-5-5-low) = %+v, want ID=claude-opus-5-5-low WebSearch=false", gotClaudeReroute)
			}
		})
	}
}

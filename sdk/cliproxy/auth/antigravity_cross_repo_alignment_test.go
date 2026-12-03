package auth

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestCrossRepoAlignmentHomeKVCapabilityFields(t *testing.T) {
	t.Run("Home KV snapshot parses midConversationDeveloperInstructionsModelIds and modelThinkingLevels", func(t *testing.T) {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "home-caps.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})

		client, active, errClient := kvstore.CurrentKVClient()
		if errClient != nil || !active {
			t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
		}

		homeScope := strings.Repeat("a", 64)
		for _, tc := range []struct {
			name    string
			authID  string
			payload string
		}{
			{
				name:   "camelCase_array_and_string_levels",
				authID: "home-caps-camel",
				payload: `{
					"scope": "` + homeScope + `",
					"models": {
						"gemini-3.1-pro-high": "MODEL_PLACEHOLDER_M37",
						"claude-opus-4-6-thinking": "MODEL_PLACEHOLDER_M26"
					},
					"midConversationDeveloperInstructionsModelIds": ["Gemini-3.1-Pro-High", "claude-opus-4-6-thinking"],
					"modelThinkingLevels": {
						"gemini-3.1-pro-high": "THINKING_LEVEL_MAX",
						"claude-opus-4-6-thinking": "EXTRA_HIGH"
					}
				}`,
			},
			{
				name:   "snake_case_object_and_numeric_levels",
				authID: "home-caps-snake",
				payload: `{
					"scope": "` + homeScope + `",
					"models": {
						"gemini-3.1-pro-high": "MODEL_PLACEHOLDER_M37",
						"claude-opus-4-6-thinking": "MODEL_PLACEHOLDER_M26"
					},
					"mid_conversation_developer_instructions_model_ids": {
						"gemini-3.1-pro-high": true,
						"claude-opus-4-6-thinking": false
					},
					"model_thinking_levels": {
						"gemini-3.1-pro-high": 6,
						"claude-opus-4-6-thinking": 5
					}
				}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				auth := &Auth{
					ID:       tc.authID,
					Provider: "antigravity",
					Attributes: map[string]string{
						AntigravityModelEnumHomeScopeAttribute: homeScope,
					},
					Metadata: map[string]any{"refresh_token": "rt-" + tc.authID},
				}
				key := antigravityModelEnumHomeKey + kvstore.HashKeyPart(auth.ID) + ":" + homeScope
				if written, errSet := client.KVSet(t.Context(), key, []byte(tc.payload), kvstore.KVSetOptions{PX: time.Minute}); errSet != nil || !written {
					t.Fatalf("KVSet() = (%v, %v), want (true, nil)", written, errSet)
				}

				caps, okCaps := LookupAntigravityModelCapabilities(t.Context(), auth)
				if !okCaps {
					t.Fatal("LookupAntigravityModelCapabilities() ok = false, want true")
				}
				if _, ok := caps.MidConversationDeveloperInstructionsModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("caps.MidConversationDeveloperInstructionsModelIDs = %v, want gemini-3.1-pro-high", caps.MidConversationDeveloperInstructionsModelIDs)
				}
				if got := caps.ModelThinkingLevels["gemini-3.1-pro-high"]; got != "max" {
					t.Fatalf("caps.ModelThinkingLevels[gemini-3.1-pro-high] = %q, want max", got)
				}
				if got := caps.ModelThinkingLevels["claude-opus-4-6-thinking"]; got != "xhigh" {
					t.Fatalf("caps.ModelThinkingLevels[claude-opus-4-6-thinking] = %q, want xhigh", got)
				}

				sel := SelectAntigravityModel(t.Context(), auth, "gemini-3.1-pro-high", "", nil)
				if !sel.MidConversationDeveloperInstructions {
					t.Fatal("sel.MidConversationDeveloperInstructions = false, want true")
				}
				if sel.ModelThinkingLevel != "max" {
					t.Fatalf("sel.ModelThinkingLevel = %q, want max", sel.ModelThinkingLevel)
				}
				if sel.ModelThinkingLevels["claude-opus-4-6-thinking"] != "xhigh" {
					t.Fatalf("sel.ModelThinkingLevels = %v, want claude-opus-4-6-thinking=xhigh", sel.ModelThinkingLevels)
				}
			})
		}
	})

	t.Run("Home KV snapshot parses numeric thinkingLevel 100 as xhigh", func(t *testing.T) {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "home-caps-100.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})

		client, active, errClient := kvstore.CurrentKVClient()
		if errClient != nil || !active {
			t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
		}

		homeScope := strings.Repeat("b", 64)
		auth := &Auth{
			ID:       "home-caps-100",
			Provider: "antigravity",
			Attributes: map[string]string{
				AntigravityModelEnumHomeScopeAttribute: homeScope,
			},
			Metadata: map[string]any{"refresh_token": "rt-home-caps-100"},
		}
		payload := `{
			"scope": "` + homeScope + `",
			"models": {
				"gemini-4-neon-xhigh": "MODEL_PLACEHOLDER_M535"
			},
			"modelThinkingLevels": {
				"gemini-4-neon-xhigh": 100
			}
		}`
		key := antigravityModelEnumHomeKey + kvstore.HashKeyPart(auth.ID) + ":" + homeScope
		if written, errSet := client.KVSet(t.Context(), key, []byte(payload), kvstore.KVSetOptions{PX: time.Minute}); errSet != nil || !written {
			t.Fatalf("KVSet() = (%v, %v), want (true, nil)", written, errSet)
		}

		caps, okCaps := LookupAntigravityModelCapabilities(t.Context(), auth)
		if !okCaps {
			t.Fatal("LookupAntigravityModelCapabilities() ok = false, want true")
		}
		if got := caps.ModelThinkingLevels["gemini-4-neon-xhigh"]; got != "xhigh" {
			t.Fatalf("caps.ModelThinkingLevels[gemini-4-neon-xhigh] = %q, want xhigh", got)
		}

		sel := SelectAntigravityModel(t.Context(), auth, "gemini-4-neon-xhigh", "", nil)
		if sel.ModelThinkingLevel != "xhigh" {
			t.Fatalf("sel.ModelThinkingLevel = %q, want xhigh", sel.ModelThinkingLevel)
		}
	})

	t.Run("local StoreAntigravityModelCatalogWithCapabilities round-trips in memory and local KV", func(t *testing.T) {
		for _, mode := range []string{"memory", "local-kv"} {
			t.Run(mode, func(t *testing.T) {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Fatal(errShutdown)
				}
				if mode == "local-kv" {
					if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "local-caps.db")); errConfigure != nil {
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
					ID:         "local-caps-" + mode,
					Provider:   "antigravity",
					Attributes: map[string]string{},
					Metadata:   map[string]any{"refresh_token": "rt-local-caps-" + mode},
				})
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}

				stored := manager.StoreAntigravityModelCatalogWithCapabilities(
					t.Context(),
					auth,
					map[string]string{"gemini-3.1-pro-high": "MODEL_PLACEHOLDER_M37"},
					nil,
					nil,
					nil,
					nil,
					nil,
					&AntigravityModelCatalogCapabilities{
						MidConversationDeveloperInstructionsModelIDs: map[string]struct{}{
							"Gemini-3.1-Pro-High": {},
						},
						ModelThinkingLevels: map[string]string{
							"Gemini-3.1-Pro-High": "THINKING_LEVEL_MAX",
						},
					},
				)
				if !stored {
					t.Fatal("StoreAntigravityModelCatalogWithCapabilities() = false, want true")
				}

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
					if got := doc.Get("modelThinkingLevels." + ojson.Escape("gemini-3.1-pro-high")).Str; got != "max" {
						t.Fatalf("KV modelThinkingLevels = %q, want max", got)
					}
					if !doc.Get("midConversationDeveloperInstructionsModelIds").IsArray() {
						t.Fatalf("KV midConversationDeveloperInstructionsModelIds = %s, want array", doc.Get("midConversationDeveloperInstructionsModelIds").Raw)
					}
				}

				caps, okCaps := manager.LookupAntigravityModelCapabilities(t.Context(), auth)
				if !okCaps {
					t.Fatal("LookupAntigravityModelCapabilities() ok = false, want true")
				}
				if _, ok := caps.MidConversationDeveloperInstructionsModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("MidConversationDeveloperInstructionsModelIDs = %v, want gemini-3.1-pro-high", caps.MidConversationDeveloperInstructionsModelIDs)
				}
				if caps.ModelThinkingLevels["gemini-3.1-pro-high"] != "max" {
					t.Fatalf("ModelThinkingLevels = %v, want max", caps.ModelThinkingLevels)
				}

				sel := SelectAntigravityModel(t.Context(), auth, "gemini-3.1-pro-high", "", nil)
				if !sel.MidConversationDeveloperInstructions || sel.ModelThinkingLevel != "max" {
					t.Fatalf("SelectAntigravityModel() midConv=%v level=%q, want (true, max)", sel.MidConversationDeveloperInstructions, sel.ModelThinkingLevel)
				}
			})
		}
	})
}

func TestAntigravityModelCatalogCapabilitiesFullRoundTrip(t *testing.T) {
	t.Run("Home KV snapshot parses adaptive/thoughtCirculation/deferredToolLoading/tieredModelIds in camelCase and snake_case", func(t *testing.T) {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "home-full-caps.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})

		client, active, errClient := kvstore.CurrentKVClient()
		if errClient != nil || !active {
			t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
		}

		homeScope := strings.Repeat("c", 64)
		for _, tc := range []struct {
			name    string
			authID  string
			payload string
		}{
			{
				name:   "camelCase",
				authID: "home-full-caps-camel",
				payload: `{
					"scope": "` + homeScope + `",
					"models": {
						"gemini-3.1-pro-high": "MODEL_PLACEHOLDER_M37"
					},
					"adaptiveThinkingModelIds": ["Gemini-3.1-Pro-High"],
					"thoughtCirculationModelIds": ["gemini-3.1-pro-high"],
					"deferredToolLoadingModelIds": ["GEMINI-3.1-PRO-HIGH"],
					"tieredModelIds": {
						"flashLite": ["gemini-3.1-flash-lite"],
						"flash": ["gemini-3-flash"],
						"pro": ["gemini-3.1-pro-high"]
					}
				}`,
			},
			{
				name:   "snake_case",
				authID: "home-full-caps-snake",
				payload: `{
					"scope": "` + homeScope + `",
					"models": {
						"gemini-3.1-pro-high": "MODEL_PLACEHOLDER_M37"
					},
					"adaptive_thinking_model_ids": {"gemini-3.1-pro-high": true},
					"thought_circulation_model_ids": {"gemini-3.1-pro-high": true},
					"deferred_tool_loading_model_ids": {"gemini-3.1-pro-high": true},
					"tiered_model_ids": {
						"flash_lite": ["gemini-3.1-flash-lite"],
						"flash": ["gemini-3-flash"],
						"pro": ["gemini-3.1-pro-high"]
					}
				}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				auth := &Auth{
					ID:       tc.authID,
					Provider: "antigravity",
					Attributes: map[string]string{
						AntigravityModelEnumHomeScopeAttribute: homeScope,
					},
					Metadata: map[string]any{"refresh_token": "rt-" + tc.authID},
				}
				key := antigravityModelEnumHomeKey + kvstore.HashKeyPart(auth.ID) + ":" + homeScope
				if written, errSet := client.KVSet(t.Context(), key, []byte(tc.payload), kvstore.KVSetOptions{PX: time.Minute}); errSet != nil || !written {
					t.Fatalf("KVSet() = (%v, %v), want (true, nil)", written, errSet)
				}

				caps, okCaps := LookupAntigravityModelCapabilities(t.Context(), auth)
				if !okCaps {
					t.Fatal("LookupAntigravityModelCapabilities() ok = false, want true")
				}
				if _, ok := caps.AdaptiveThinkingModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("AdaptiveThinkingModelIDs = %v, want gemini-3.1-pro-high", caps.AdaptiveThinkingModelIDs)
				}
				if _, ok := caps.ThoughtCirculationModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("ThoughtCirculationModelIDs = %v, want gemini-3.1-pro-high", caps.ThoughtCirculationModelIDs)
				}
				if _, ok := caps.DeferredToolLoadingModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("DeferredToolLoadingModelIDs = %v, want gemini-3.1-pro-high", caps.DeferredToolLoadingModelIDs)
				}
				if caps.TieredModelIDs == nil ||
					!slices.Equal(caps.TieredModelIDs.FlashLite, []string{"gemini-3.1-flash-lite"}) ||
					!slices.Equal(caps.TieredModelIDs.Flash, []string{"gemini-3-flash"}) ||
					!slices.Equal(caps.TieredModelIDs.Pro, []string{"gemini-3.1-pro-high"}) {
					t.Fatalf("TieredModelIDs = %#v, want populated flashLite/flash/pro", caps.TieredModelIDs)
				}

				sel := SelectAntigravityModel(t.Context(), auth, "gemini-3.1-pro-high", "", nil)
				if !sel.AdaptiveThinking || !sel.ThoughtCirculation || !sel.DeferredToolLoading {
					t.Fatalf("SelectAntigravityModel() flags adaptive=%v thoughtCirc=%v deferred=%v, want all true",
						sel.AdaptiveThinking, sel.ThoughtCirculation, sel.DeferredToolLoading)
				}
				if sel.TieredModelIDs == nil || !slices.Equal(sel.TieredModelIDs.Pro, []string{"gemini-3.1-pro-high"}) {
					t.Fatalf("sel.TieredModelIDs = %#v, want pro=[gemini-3.1-pro-high]", sel.TieredModelIDs)
				}
			})
		}
	})

	t.Run("StoreAntigravityModelCatalogWithCapabilities round-trips all fields in memory and local-kv", func(t *testing.T) {
		for _, mode := range []string{"memory", "local-kv"} {
			t.Run(mode, func(t *testing.T) {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Fatal(errShutdown)
				}
				if mode == "local-kv" {
					if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "local-full-caps.db")); errConfigure != nil {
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
					ID:       "local-full-caps-" + mode,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": "rt-local-full-caps-" + mode},
				})
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				stored := manager.StoreAntigravityModelCatalogWithCapabilities(
					t.Context(),
					auth,
					map[string]string{"gemini-3.1-pro-high": "MODEL_PLACEHOLDER_M37"},
					nil, nil, nil, nil, nil,
					&AntigravityModelCatalogCapabilities{
						AdaptiveThinkingModelIDs:    map[string]struct{}{"Gemini-3.1-Pro-High": {}},
						ThoughtCirculationModelIDs:  map[string]struct{}{"Gemini-3.1-Pro-High": {}},
						DeferredToolLoadingModelIDs: map[string]struct{}{"Gemini-3.1-Pro-High": {}},
						TieredModelIDs: &AntigravityTieredModelConfig{
							FlashLite: []string{"Gemini-3.1-Flash-Lite"},
							Flash:     []string{"Gemini-3-Flash"},
							Pro:       []string{"Gemini-3.1-Pro-High"},
						},
					},
				)
				if !stored {
					t.Fatal("StoreAntigravityModelCatalogWithCapabilities() = false, want true")
				}
				caps, okCaps := manager.LookupAntigravityModelCapabilities(t.Context(), auth)
				if !okCaps {
					t.Fatal("LookupAntigravityModelCapabilities() ok = false, want true")
				}
				if _, ok := caps.AdaptiveThinkingModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("AdaptiveThinkingModelIDs = %v", caps.AdaptiveThinkingModelIDs)
				}
				if _, ok := caps.ThoughtCirculationModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("ThoughtCirculationModelIDs = %v", caps.ThoughtCirculationModelIDs)
				}
				if _, ok := caps.DeferredToolLoadingModelIDs["gemini-3.1-pro-high"]; !ok {
					t.Fatalf("DeferredToolLoadingModelIDs = %v", caps.DeferredToolLoadingModelIDs)
				}
				if caps.TieredModelIDs == nil ||
					!slices.Equal(caps.TieredModelIDs.FlashLite, []string{"gemini-3.1-flash-lite"}) ||
					!slices.Equal(caps.TieredModelIDs.Flash, []string{"gemini-3-flash"}) ||
					!slices.Equal(caps.TieredModelIDs.Pro, []string{"gemini-3.1-pro-high"}) {
					t.Fatalf("TieredModelIDs = %#v", caps.TieredModelIDs)
				}
			})
		}
	})
}

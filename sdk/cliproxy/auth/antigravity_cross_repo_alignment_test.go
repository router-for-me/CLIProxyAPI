package auth

import (
	"path/filepath"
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

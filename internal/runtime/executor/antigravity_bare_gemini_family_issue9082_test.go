package executor

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityBareGeminiFamilyResolutionIssue9082(t *testing.T) {
	client := newFakeAntigravityKVClient()
	useFakeAntigravityKVClient(t, client, true, nil)

	auth := newIssue7865TestAuth("issue-9082-bare-resolution")
	scope := strings.Repeat("f", 64)
	auth.Metadata["disable_cooling"] = true
	auth.Attributes = map[string]string{cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope}
	key := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(auth.ID) + ":" + scope

	snapshotWithGroups := mustAntigravityJSON(t, map[string]any{
		"scope": scope,
		"models": map[string]string{
			"gemini-4-neon-low":       "MODEL_PLACEHOLDER_M534",
			"gemini-4-neon-medium":    "MODEL_PLACEHOLDER_M533",
			"gemini-4-neon-high":      "MODEL_PLACEHOLDER_M532",
			"gemini-4-neon-xhigh":     "MODEL_PLACEHOLDER_M535",
			"gemini-3.8-flash-tiered": "MODEL_PLACEHOLDER_M323",
		},
		"thinkingGroups": map[string]map[string]int{
			"gemini-4-neon": {"low": 65536, "medium": 65536, "high": 65536, "xhigh": 65536},
		},
	})

	snapshotWithoutGroups := mustAntigravityJSON(t, map[string]any{
		"scope": scope,
		"models": map[string]string{
			"gemini-4-neon-low":       "MODEL_PLACEHOLDER_M534",
			"gemini-4-neon-medium":    "MODEL_PLACEHOLDER_M533",
			"gemini-4-neon-high":      "MODEL_PLACEHOLDER_M532",
			"gemini-3.8-flash-tiered": "MODEL_PLACEHOLDER_M323",
		},
	})

	const agyHighPayload = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"HIGH"}}}`
	const agyLowPayload = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"LOW"}}}`
	const agyNoThinkingPayload = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	t.Run("grouped_bare_default_when_thinking_absent", func(t *testing.T) {
		client.values[key] = snapshotWithGroups
		got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-4-neon", sdktranslator.FormatGemini, agyNoThinkingPayload, antigravityStreamPath)
		assertAntigravityThinkingGroupRequest(t, got, "model", "gemini-4-neon-high", "MODEL_PLACEHOLDER_M532", "", 0)
	})

	t.Run("grouped_bare_honors_agy_high_and_low", func(t *testing.T) {
		client.values[key] = snapshotWithGroups
		gotHigh := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-4-neon", sdktranslator.FormatGemini, agyHighPayload, antigravityStreamPath)
		assertAntigravityThinkingGroupRequest(t, gotHigh, "model", "gemini-4-neon-high", "MODEL_PLACEHOLDER_M532", "HIGH", 65536)
		gotLow := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-4-neon", sdktranslator.FormatGemini, agyLowPayload, antigravityStreamPath)
		assertAntigravityThinkingGroupRequest(t, gotLow, "model", "gemini-4-neon-low", "MODEL_PLACEHOLDER_M534", "LOW", 65536)
	})

	t.Run("ungrouped_bare_resolves_requested_level_and_default", func(t *testing.T) {
		client.values[key] = snapshotWithoutGroups
		gotLow := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-4-neon", sdktranslator.FormatGemini, agyLowPayload, antigravityStreamPath)
		assertAntigravityThinkingGroupRequest(t, gotLow, "model", "gemini-4-neon-low", "MODEL_PLACEHOLDER_M534", "LOW", 0)
		gotDefault := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-4-neon", sdktranslator.FormatGemini, agyNoThinkingPayload, antigravityGeneratePath)
		assertAntigravityThinkingGroupRequest(t, gotDefault, "model", "gemini-4-neon-high", "MODEL_PLACEHOLDER_M532", "", 0)
	})

	t.Run("tiered_only_bare_family_falls_back_to_tiered", func(t *testing.T) {
		client.values[key] = snapshotWithGroups
		got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-3.8-flash", sdktranslator.FormatGemini, agyHighPayload, antigravityStreamPath)
		assertAntigravityThinkingGroupRequest(t, got, "model", "gemini-3.8-flash-tiered", "MODEL_PLACEHOLDER_M323", "HIGH", 0)
	})

	t.Run("excluded_default_falls_back_to_next_variant", func(t *testing.T) {
		client.values[key] = snapshotWithGroups
		cfg := &config.Config{
			OAuthExcludedModels: map[string][]string{
				"antigravity": {"gemini-4-neon-high"},
			},
		}
		got := captureAntigravityThinkingGroupRequest(t, cfg, auth, "gemini-4-neon", sdktranslator.FormatGemini, agyNoThinkingPayload, antigravityGeneratePath)
		assertAntigravityThinkingGroupRequest(t, got, "model", "gemini-4-neon-medium", "MODEL_PLACEHOLDER_M533", "", 0)
	})

	t.Run("count_tokens_bare_without_thinking_resolves_default", func(t *testing.T) {
		client.values[key] = snapshotWithGroups
		got := captureAntigravityThinkingGroupRequest(t, &config.Config{}, auth, "gemini-4-neon", sdktranslator.FormatGemini, agyNoThinkingPayload, antigravityCountTokensPath)
		assertAntigravityThinkingGroupRequest(t, got, "request.model", "models/gemini-4-neon-high", "", "", 0)
	})
}

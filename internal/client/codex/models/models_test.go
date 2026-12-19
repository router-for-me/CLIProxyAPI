package models

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestCodexClientModelsResponse_InputModalitiesFromRegistry(t *testing.T) {
	modelID := "mimo-v2.5-pro-codex-test"
	textOnlyModelID := "mimo-text-only-codex-test"
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient("codex-input-modalities-test", "openai-compatibility", []*registry.ModelInfo{
		{
			ID:                       modelID,
			Object:                   "model",
			OwnedBy:                  "mimo",
			Type:                     "openai-compatibility",
			DisplayName:              modelID,
			SupportedInputModalities: []string{"text", "image"},
		},
		{
			ID:                       textOnlyModelID,
			Object:                   "model",
			OwnedBy:                  "mimo",
			Type:                     "openai-compatibility",
			DisplayName:              textOnlyModelID,
			SupportedInputModalities: []string{"text"},
		},
		{
			ID:                       "mimo-mixed-modalities-codex-test",
			Object:                   "model",
			OwnedBy:                  "mimo",
			Type:                     "openai-compatibility",
			DisplayName:              "mimo-mixed-modalities-codex-test",
			SupportedInputModalities: []string{"text", "image", "audio", "video", "TEXT", "IMAGE"},
		},
		{
			ID:      "compat-image-only-codex-test",
			Object:  "model",
			OwnedBy: "mimo",
			Type:    registry.OpenAIImageModelType,
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient("codex-input-modalities-test")
	})

	openaiModels := modelRegistry.GetAvailableModels("openai")
	resp := BuildResponse(openaiModels, nil, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	var visionEntry map[string]any
	var textOnlyEntry map[string]any
	var mixedEntry map[string]any
	var imageEntry map[string]any
	for _, entry := range models {
		slug := stringModelValue(entry, "slug")
		switch slug {
		case modelID:
			visionEntry = entry
		case textOnlyModelID:
			textOnlyEntry = entry
		case "mimo-mixed-modalities-codex-test":
			mixedEntry = entry
		case "compat-image-only-codex-test":
			imageEntry = entry
		}
	}
	if visionEntry == nil {
		t.Fatalf("expected codex entry for %q", modelID)
	}
	modalities, ok := visionEntry["input_modalities"].([]any)
	if !ok || len(modalities) != 2 {
		t.Fatalf("input_modalities = %#v, want [text image]", visionEntry["input_modalities"])
	}
	if got, _ := modalities[0].(string); got != "text" {
		t.Fatalf("input_modalities[0] = %q, want text", got)
	}
	if got, _ := modalities[1].(string); got != "image" {
		t.Fatalf("input_modalities[1] = %q, want image", got)
	}
	if got, ok := visionEntry["supports_image_detail_original"].(bool); !ok || got {
		t.Fatalf("supports_image_detail_original = %#v, want false for non-Codex model", visionEntry["supports_image_detail_original"])
	}

	if textOnlyEntry == nil {
		t.Fatalf("expected codex entry for %q", textOnlyModelID)
	}
	textOnlyModalities, ok := textOnlyEntry["input_modalities"].([]any)
	if !ok || len(textOnlyModalities) != 1 {
		t.Fatalf("text-only input_modalities = %#v, want [text]", textOnlyEntry["input_modalities"])
	}
	if got, _ := textOnlyModalities[0].(string); got != "text" {
		t.Fatalf("text-only input_modalities[0] = %q, want text", got)
	}
	if _, exists := textOnlyEntry["supports_image_detail_original"]; exists {
		t.Fatalf("text-only model should not expose supports_image_detail_original: %#v", textOnlyEntry["supports_image_detail_original"])
	}

	if mixedEntry == nil {
		t.Fatal("expected codex entry for mixed-modalities model")
	}
	mixedModalities, ok := mixedEntry["input_modalities"].([]any)
	if !ok || len(mixedModalities) != 3 {
		t.Fatalf("mixed input_modalities = %#v, want [text image audio]", mixedEntry["input_modalities"])
	}
	if got, _ := mixedModalities[0].(string); got != "text" {
		t.Fatalf("mixed input_modalities[0] = %q, want text", got)
	}
	if got, _ := mixedModalities[1].(string); got != "image" {
		t.Fatalf("mixed input_modalities[1] = %q, want image", got)
	}
	if got, _ := mixedModalities[2].(string); got != "audio" {
		t.Fatalf("mixed input_modalities[2] = %q, want audio", got)
	}
	if got, ok := mixedEntry["supports_image_detail_original"].(bool); !ok || got {
		t.Fatalf("mixed supports_image_detail_original = %#v, want false for non-Codex model", mixedEntry["supports_image_detail_original"])
	}

	if imageEntry == nil {
		t.Fatal("expected codex entry for image-only compat model")
	}
	if got, _ := imageEntry["visibility"].(string); got != "hide" {
		t.Fatalf("image model visibility = %q, want hide", got)
	}
	if _, exists := imageEntry["input_modalities"]; exists {
		t.Fatalf("image endpoint model should not expose input_modalities from registry: %#v", imageEntry["input_modalities"])
	}
}

func TestCodexClientHidesSpeechModels(t *testing.T) {
	for _, id := range []string{"grok-tts", "grok-voice-tts-1.0", "xai/grok-tts"} {
		if !isCodexClientImageOrVideoModel(id) {
			t.Fatalf("%s should be hidden from the Codex chat catalog", id)
		}
	}
	if isCodexClientImageOrVideoModel("grok-4") {
		t.Fatal("grok-4 should stay visible")
	}
}

func TestCodexClientModelsResponse_DisplayName(t *testing.T) {
	for _, tc := range []struct {
		name, id, displayName, want string
	}{
		{"template", "gpt-5.5", "Configured Codex Name", "Configured Codex Name"},
		{"copilot fable", "claude-fable-5.2", "Claude Fable 5.2 (Copilot)", "Claude Fable 5.2 (Copilot)"},
		{"copilot mai", "mai-code-2", "MAI Code 2 (Copilot)", "MAI Code 2 (Copilot)"},
		{"catalog fallback", "mai-code-2", "", "MAI Code 2"},
		{"id fallback", "unknown-display-name-test", "", "unknown-display-name-test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := BuildResponseForClient([]map[string]any{{"id": tc.id, "display_name": tc.displayName}}, nil, false, "pi")
			models, ok := resp["models"].([]map[string]any)
			if !ok || len(models) != 1 {
				t.Fatalf("models = %#v, want one model", resp["models"])
			}
			if got := stringModelValue(models[0], "display_name"); got != tc.want {
				t.Errorf("display_name = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodexClientModelsResponse_RewritesTemplateMultiAgentVersionWhenEnabled(t *testing.T) {
	modelIDs := []string{"gpt-5.6-luna", "gpt-5.5"}
	resp := BuildResponse([]map[string]any{{"id": modelIDs[0]}, {"id": modelIDs[1]}}, nil, true)
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	for _, model := range models {
		if got := stringModelValue(model, "multi_agent_version"); got != "v2" {
			t.Errorf("%s multi_agent_version = %q, want v2", stringModelValue(model, "slug"), got)
		}
	}
}

func TestCodexClientModelsResponse_DisablesSearchToolForSynthesizedModels(t *testing.T) {
	resp := BuildResponse([]map[string]any{
		{"id": "custom-openai-compatible-model"},
		{"id": "gpt-5.5"},
	}, nil, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, model := range models {
		bySlug[stringModelValue(model, "slug")] = model
	}

	custom := bySlug["custom-openai-compatible-model"]
	if custom == nil {
		t.Fatal("expected synthesized custom model entry")
	}
	if got, ok := custom["supports_search_tool"].(bool); !ok || got {
		t.Fatalf("custom supports_search_tool = %#v, want false", custom["supports_search_tool"])
	}

	official := bySlug["gpt-5.5"]
	if official == nil {
		t.Fatal("expected official template model entry")
	}
	if got, ok := official["supports_search_tool"].(bool); !ok || !got {
		t.Fatalf("official supports_search_tool = %#v, want true", official["supports_search_tool"])
	}
}

func TestCodexClientModelsResponse_RequiresTemplateAndCodexProvidersForSearchTool(t *testing.T) {
	providers := map[string][]string{
		"new-codex-model": {"codex"},
		"gpt-5.5":         {"openai-compatible-deepseek"},
		"gpt-5.4":         {"codex", "xai"},
		"gpt-5.6-sol":     {"codex"},
	}
	resp := BuildResponse([]map[string]any{
		{"id": "new-codex-model"},
		{"id": "gpt-5.5"},
		{"id": "gpt-5.4"},
		{"id": "gpt-5.6-sol"},
	}, func(id string) []string {
		return providers[id]
	}, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, model := range models {
		bySlug[stringModelValue(model, "slug")] = model
	}

	if got, ok := bySlug["gpt-5.6-sol"]["supports_search_tool"].(bool); !ok || !got {
		t.Errorf("gpt-5.6-sol supports_search_tool = %#v, want true", bySlug["gpt-5.6-sol"]["supports_search_tool"])
	}
	for _, slug := range []string{"new-codex-model", "gpt-5.5", "gpt-5.4"} {
		if got, ok := bySlug[slug]["supports_search_tool"].(bool); !ok || got {
			t.Errorf("%s supports_search_tool = %#v, want false", slug, bySlug[slug]["supports_search_tool"])
		}
	}
}

var searchToolRouteProviders = map[string][]string{
	"claude-sonnet-4-5":     {"claude"},
	"gpt-5.5":               {"claude"},
	"claude-third-party":    {"claude"},
	"gpt-5.6-sol":           {"codex"},
	"claude-opus-mixed":     {"claude", "openai-compatibility"},
	"claude-and-codex":      {"claude", "codex"},
	"claude-unknown-route":  nil,
	"claude-on-antigravity": {"antigravity"},
}

func assertSupportsSearchTool(t *testing.T, resp map[string]any, want map[string]bool) {
	t.Helper()
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != len(want) {
		t.Fatalf("models = %#v, want %d entries", resp["models"], len(want))
	}
	for _, model := range models {
		slug := stringModelValue(model, "slug")
		if got, ok := model["supports_search_tool"].(bool); !ok || got != want[slug] {
			t.Errorf("%s supports_search_tool = %#v, want %v", slug, model["supports_search_tool"], want[slug])
		}
	}
}

func searchToolAvailableModels() []map[string]any {
	available := make([]map[string]any, 0, len(searchToolRouteProviders))
	for id := range searchToolRouteProviders {
		available = append(available, map[string]any{"id": id})
	}
	return available
}

func TestCodexClientModelsResponse_SearchToolRequiresRoutesThatCloseTheLoop(t *testing.T) {
	capability := func(id string) bool { return id == "claude-sonnet-4-5" || id == "gpt-5.5" }
	resp := BuildResponseForClientWithToolCapabilities(searchToolAvailableModels(), func(id string) []string { return searchToolRouteProviders[id] }, nil, nil, capability, false, "")
	assertSupportsSearchTool(t, resp, map[string]bool{
		"claude-sonnet-4-5":     true,
		"gpt-5.5":               true,
		"claude-third-party":    false,
		"gpt-5.6-sol":           true,
		"claude-opus-mixed":     false,
		"claude-and-codex":      false,
		"claude-unknown-route":  false,
		"claude-on-antigravity": false,
	})
}

// Without a native tool search capability, Claude routes keep the
// pre-tool-search catalog: only pure Codex template routes advertise search.
func TestCodexClientModelsResponse_ClaudeSearchToolNeedsCapability(t *testing.T) {
	resp := BuildResponseForClientWithToolCapabilities(searchToolAvailableModels(), func(id string) []string { return searchToolRouteProviders[id] }, nil, nil, nil, false, "")
	assertSupportsSearchTool(t, resp, map[string]bool{
		"claude-sonnet-4-5":     false,
		"gpt-5.5":               false,
		"claude-third-party":    false,
		"gpt-5.6-sol":           true,
		"claude-opus-mixed":     false,
		"claude-and-codex":      false,
		"claude-unknown-route":  false,
		"claude-on-antigravity": false,
	})
}

func TestCodexClientModes(t *testing.T) {
	for _, tc := range []struct {
		name, id, version string
		thinking          *registry.ThinkingSupport
		want              []string
	}{
		{"Astra", "gpt-6.3-astra", "0.177.1", nil, []string{"ultra", "persistent"}},
		{"before persistent budgets", "gpt-6.3-astra", "0.176.0", nil, []string{"ultra"}},
		{"legacy", "gpt-6.3-astra", "0.143.9", nil, nil},
		{"ultra only", "gpt-6.2-astra", "0.177.1", nil, []string{"ultra"}},
		{"fallback template", "no-declared-modes", "0.177.1", nil, nil},
		{"explicit levels", "gpt-6.3-astra", "0.177.1", &registry.ThinkingSupport{Levels: []string{"medium"}}, nil},
		{"explicit modes", "gpt-6.3-astra", "0.177.1", &registry.ThinkingSupport{Levels: []string{"medium"}, Modes: []string{"persistent", "unknown", "persistent"}}, []string{"persistent"}},
		{"compact fallback", "custom-mode-test", "0.177.1", &registry.ThinkingSupport{Levels: []string{"high"}, Modes: []string{"ultra", "persistent"}}, []string{"ultra"}},
		{"missing persistent metadata", "gpt-6.2-astra", "0.177.1", &registry.ThinkingSupport{Levels: []string{"high"}, Modes: []string{"persistent"}}, nil},
		{"instructions without budget", "gpt-6.1-sol", "0.177.1", &registry.ThinkingSupport{Levels: []string{"high"}, Modes: []string{"persistent"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := map[string]any{"id": tc.id}
			if tc.thinking != nil {
				model["thinking"] = tc.thinking
			}
			resp := BuildResponseForClient([]map[string]any{model}, nil, false, tc.version)
			entry := resp["models"].([]map[string]any)[0]
			var modes []string
			for _, value := range entry["supported_reasoning_levels"].([]any) {
				effort := value.(map[string]any)["effort"].(string)
				switch effort {
				case "ultra", "persistent":
					modes = append(modes, effort)
				case "unknown", "disabled":
					t.Fatalf("unexpected picker effort %q", effort)
				}
			}
			if !slices.Equal(modes, tc.want) || slices.Contains(modes, stringModelValue(entry, "default_reasoning_level")) {
				t.Fatalf("modes = %v, want %v, default = %v", modes, tc.want, entry["default_reasoning_level"])
			}
			if slices.Contains(modes, "persistent") {
				messages := entry["model_messages"].(map[string]any)
				if stringModelValue(messages, "persistent_instructions") == "" || messages["persistent_turn_budget"] == nil {
					t.Fatal("missing persistent template metadata")
				}
			}
		})
	}
}

func TestCodexClientModelsResponse_PreservesUltraReasoningEffort(t *testing.T) {
	resp := BuildResponse([]map[string]any{{"id": "gpt-5.6-sol"}}, nil, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	var sol map[string]any
	for _, entry := range models {
		if stringModelValue(entry, "slug") == "gpt-5.6-sol" {
			sol = entry
			break
		}
	}
	if sol == nil {
		t.Fatal("expected codex client entry for gpt-5.6-sol")
	}

	levels, ok := sol["supported_reasoning_levels"].([]any)
	if !ok {
		t.Fatalf("supported_reasoning_levels = %T, want []any", sol["supported_reasoning_levels"])
	}
	for _, rawLevel := range levels {
		level, ok := rawLevel.(map[string]any)
		if ok && stringModelValue(level, "effort") == "ultra" {
			return
		}
	}

	t.Fatalf("supported_reasoning_levels = %#v, want ultra", levels)
}

func TestCodexClientModelsResponse_FiltersMaxAndUltraForOlderClients(t *testing.T) {
	resp := BuildResponseForClient([]map[string]any{{"id": "gpt-5.6-sol"}}, nil, false, "0.137.0")
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	var sol map[string]any
	for _, entry := range models {
		if stringModelValue(entry, "slug") == "gpt-5.6-sol" {
			sol = entry
			break
		}
	}
	if sol == nil {
		t.Fatal("expected codex client entry for gpt-5.6-sol")
	}

	levels, ok := sol["supported_reasoning_levels"].([]any)
	if !ok {
		t.Fatalf("supported_reasoning_levels = %T, want []any", sol["supported_reasoning_levels"])
	}
	for _, rawLevel := range levels {
		level, ok := rawLevel.(map[string]any)
		if !ok {
			continue
		}
		effort := stringModelValue(level, "effort")
		if effort == "max" || effort == "ultra" {
			t.Fatalf("supported_reasoning_levels contains %q for older client 0.137.0: %#v", effort, levels)
		}
	}
}

func TestSupportsExtendedReasoningLevels(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{"", true},
		{"pi", true},
		{"latest", true},
		{"unknown", true},
		{"0.137.0", false},
		{"0.143.9", false},
		{"v0.137.0", false},
		{"0.137.0-beta.1", false},
		{"0.144.0", true},
		{"0.144.1", true},
		{"0.149.1", true},
		{"1.0.0", true},
		{"invalid", true},
	}
	for _, tt := range tests {
		if got := supportsExtendedReasoningLevels(tt.version); got != tt.want {
			t.Errorf("supportsExtendedReasoningLevels(%q) = %v, want %v", tt.version, got, tt.want)
		}
	}
}

func TestLoadCodexClientModelTemplatesRefreshesOnRevision(t *testing.T) {
	codexClientModelTemplatesMu.Lock()
	previousLoaded := codexClientModelTemplatesLoaded
	previousRevision := codexClientModelTemplatesRevision
	previousTemplates := codexClientModelTemplates
	previousDefault := codexClientDefaultTemplate
	previousErr := codexClientModelTemplatesErr
	codexClientModelTemplatesLoaded = false
	codexClientModelTemplatesMu.Unlock()
	t.Cleanup(func() {
		codexClientModelTemplatesMu.Lock()
		codexClientModelTemplatesLoaded = previousLoaded
		codexClientModelTemplatesRevision = previousRevision
		codexClientModelTemplates = previousTemplates
		codexClientDefaultTemplate = previousDefault
		codexClientModelTemplatesErr = previousErr
		codexClientModelTemplatesMu.Unlock()
	})

	first := []byte(`{"models":[{"slug":"gpt-5.5","display_name":"First"}]}`)
	templates, defaultTemplate, err := loadCodexClientModelTemplatesSnapshot(first, 100)
	if err != nil {
		t.Fatalf("load first snapshot: %v", err)
	}
	if got := stringModelValue(templates["gpt-5.5"], "display_name"); got != "First" {
		t.Fatalf("first display_name = %q, want First", got)
	}
	if got := stringModelValue(defaultTemplate, "display_name"); got != "First" {
		t.Fatalf("first default display_name = %q, want First", got)
	}

	second := []byte(`{"models":[{"slug":"gpt-5.5","display_name":"Second","supports_decisions":true,"supports_openai_grammar_tools":true}]}`)
	templates, defaultTemplate, err = loadCodexClientModelTemplatesSnapshot(second, 101)
	if err != nil {
		t.Fatalf("load second snapshot: %v", err)
	}
	if got := stringModelValue(templates["gpt-5.5"], "display_name"); got != "Second" {
		t.Fatalf("second display_name = %q, want Second", got)
	}
	if got := stringModelValue(defaultTemplate, "display_name"); got != "Second" {
		t.Fatalf("second default display_name = %q, want Second", got)
	}
	for _, template := range []map[string]any{templates["gpt-5.5"], defaultTemplate} {
		if _, exists := template["supports_decisions"]; exists {
			t.Fatal("template supplied route-dependent supports_decisions")
		}
		if _, exists := template["supports_openai_grammar_tools"]; exists {
			t.Fatal("template supplied route-dependent supports_openai_grammar_tools")
		}
	}

	templates, _, err = loadCodexClientModelTemplatesSnapshot(first, 101)
	if err != nil {
		t.Fatalf("reload cached revision: %v", err)
	}
	if got := stringModelValue(templates["gpt-5.5"], "display_name"); got != "Second" {
		t.Fatalf("cached display_name = %q, want Second", got)
	}

	withoutGPT55 := []byte(`{"models":[{"slug":"gpt-6.1-sol","display_name":"Fallback First"},{"slug":"gpt-5.6-sol","display_name":"Fallback Second"}]}`)
	_, defaultTemplate, err = loadCodexClientModelTemplatesSnapshot(withoutGPT55, 102)
	if err != nil {
		t.Fatalf("load snapshot without gpt-5.5: %v", err)
	}
	if got := stringModelValue(defaultTemplate, "slug"); got != "gpt-6.1-sol" {
		t.Fatalf("fallback default slug = %q, want gpt-6.1-sol", got)
	}
	if got := stringModelValue(defaultTemplate, "display_name"); got != "Fallback First" {
		t.Fatalf("fallback default display_name = %q, want Fallback First", got)
	}
}

func TestApplyCodexClientModelMetadataPreservesMultiAgentVersionWhenDisabled(t *testing.T) {
	entry := map[string]any{"multi_agent_version": "v1"}
	model := map[string]any{"id": "custom-model"}

	applyCodexClientModelMetadata(entry, "custom-model", model, false, "")
	if got := entry["multi_agent_version"]; got != "v1" {
		t.Fatalf("disabled multi_agent_version = %#v, want preserved v1", got)
	}

	applyCodexClientModelMetadata(entry, "custom-model", model, true, "")
	if got := entry["multi_agent_version"]; got != "v2" {
		t.Fatalf("enabled multi_agent_version = %#v, want v2", got)
	}
}

func TestCodexClientModelsResponseAppliesMaxContextLengthOverride(t *testing.T) {
	const wantOverride = 1048576
	// Non-template models inherit context windows from the catalog's
	// default template (currently the gpt-5.5 entry).
	_, defaultTemplate, errLoadTemplates := loadCodexClientModelTemplates()
	if errLoadTemplates != nil || defaultTemplate == nil {
		t.Fatalf("load codex client model templates: %v", errLoadTemplates)
	}
	wantDefaultContext := intModelValue(defaultTemplate, "context_window")
	wantDefaultMaxContext := intModelValue(defaultTemplate, "max_context_window")

	resp := BuildResponse([]map[string]any{
		{"id": "deepseek-v4-flash", "max_context_length": wantOverride},
		{"id": "deepseek-v4-pro"},
		{"id": "gpt-5.5", "max_context_length": wantOverride},
	}, nil, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, model := range models {
		bySlug[stringModelValue(model, "slug")] = model
	}

	for _, testCase := range []struct {
		slug           string
		wantContext    int
		wantMaxContext int
	}{
		{slug: "deepseek-v4-flash", wantContext: wantOverride, wantMaxContext: wantOverride},
		{slug: "deepseek-v4-pro", wantContext: wantDefaultContext, wantMaxContext: wantDefaultMaxContext},
		{slug: "gpt-5.5", wantContext: wantOverride, wantMaxContext: wantOverride},
	} {
		entry := bySlug[testCase.slug]
		if entry == nil {
			t.Fatalf("missing model %q", testCase.slug)
		}
		if got := intModelValue(entry, "context_window"); got != testCase.wantContext {
			t.Errorf("%s context_window = %d, want %d", testCase.slug, got, testCase.wantContext)
		}
		if got := intModelValue(entry, "max_context_window"); got != testCase.wantMaxContext {
			t.Errorf("%s max_context_window = %d, want %d", testCase.slug, got, testCase.wantMaxContext)
		}
	}
}

func TestCodexClientModelsResponseMapsMaxCompletionTokensToMaxTokens(t *testing.T) {
	const wantTemplateLimit = 64000
	const wantSynthesizedLimit = 32000

	resp := BuildResponse([]map[string]any{
		{"id": "gpt-5.5", "max_completion_tokens": wantTemplateLimit},
		{"id": "custom-output-limit-model", "max_completion_tokens": wantSynthesizedLimit},
	}, nil, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, model := range models {
		bySlug[stringModelValue(model, "slug")] = model
	}

	for _, testCase := range []struct {
		slug string
		want int
	}{
		{slug: "gpt-5.5", want: wantTemplateLimit},
		{slug: "custom-output-limit-model", want: wantSynthesizedLimit},
	} {
		entry := bySlug[testCase.slug]
		if entry == nil {
			t.Fatalf("missing model %q", testCase.slug)
		}
		if got := intModelValue(entry, "max_tokens"); got != testCase.want {
			t.Errorf("%s max_tokens = %d, want %d", testCase.slug, got, testCase.want)
		}
	}
}

func TestCodexClientModelsResponseUsesProvidedCapabilitiesForNewHomeModel(t *testing.T) {
	const modelID = "gemini-new-home-model-test"
	const wantContextWindow = 1048576

	resp := BuildResponse([]map[string]any{{
		"id":             modelID,
		"context_length": wantContextWindow,
		"thinking": &registry.ThinkingSupport{
			Levels: []string{"low", "medium", "high"},
		},
	}}, nil, false)
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v, want one model", resp["models"])
	}
	model := models[0]
	if got := intModelValue(model, "context_window"); got != wantContextWindow {
		t.Fatalf("context_window = %d, want %d", got, wantContextWindow)
	}
	if got := intModelValue(model, "max_context_window"); got != wantContextWindow {
		t.Fatalf("max_context_window = %d, want %d", got, wantContextWindow)
	}

	rawLevels, ok := model["supported_reasoning_levels"].([]any)
	if !ok || len(rawLevels) != 3 {
		t.Fatalf("supported_reasoning_levels = %#v, want low/medium/high", model["supported_reasoning_levels"])
	}
	for index, want := range []string{"low", "medium", "high"} {
		level, ok := rawLevels[index].(map[string]any)
		if !ok || stringModelValue(level, "effort") != want {
			t.Fatalf("supported_reasoning_levels[%d] = %#v, want %q", index, rawLevels[index], want)
		}
	}
}

func TestCodexClientModelsResponseDoesNotInheritUnsupportedReasoningLevels(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		thinking    registry.ThinkingSupport
		wantEfforts []string
		wantDefault string
	}{
		{name: "modern client", version: "0.144.0", thinking: registry.ThinkingSupport{Levels: []string{"max", "ultra"}}, wantEfforts: []string{"max", "ultra"}, wantDefault: "max"},
		{name: "legacy client with no compatible level", version: "0.143.9", thinking: registry.ThinkingSupport{Levels: []string{"max", "ultra"}}},
		{name: "legacy client with one compatible level", version: "0.143.9", thinking: registry.ThinkingSupport{Levels: []string{"high", "max"}}, wantEfforts: []string{"high"}, wantDefault: "high"},
		{
			name:    "budget-only model",
			version: "0.153.3",
			thinking: registry.ThinkingSupport{
				Min:            1024,
				Max:            64000,
				ZeroAllowed:    true,
				DynamicAllowed: true,
			},
		},
		{name: "empty levels", version: "0.153.3", thinking: registry.ThinkingSupport{Levels: []string{}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := BuildResponseForClient([]map[string]any{{
				"id":       "home-extended-reasoning-model-test",
				"thinking": &tt.thinking,
			}}, nil, false, tt.version)
			models, ok := resp["models"].([]map[string]any)
			if !ok || len(models) != 1 {
				t.Fatalf("models = %#v, want one model", resp["models"])
			}
			model := models[0]
			if len(tt.wantEfforts) == 0 {
				encodedLevels, errMarshal := json.Marshal(model["supported_reasoning_levels"])
				if errMarshal != nil {
					t.Fatalf("marshal supported_reasoning_levels: %v", errMarshal)
				}
				if string(encodedLevels) != "[]" {
					t.Fatalf("supported_reasoning_levels JSON = %s, want []", encodedLevels)
				}
				if _, exists := model["default_reasoning_level"]; exists {
					t.Fatalf("default_reasoning_level = %#v, want absent", model["default_reasoning_level"])
				}
				return
			}

			rawLevels, ok := model["supported_reasoning_levels"].([]any)
			if !ok || len(rawLevels) != len(tt.wantEfforts) {
				t.Fatalf("supported_reasoning_levels = %#v, want %v", model["supported_reasoning_levels"], tt.wantEfforts)
			}
			for index, want := range tt.wantEfforts {
				level, ok := rawLevels[index].(map[string]any)
				if !ok || stringModelValue(level, "effort") != want {
					t.Fatalf("supported_reasoning_levels[%d] = %#v, want %q", index, rawLevels[index], want)
				}
			}
			if got := stringModelValue(model, "default_reasoning_level"); got != tt.wantDefault {
				t.Fatalf("default_reasoning_level = %q, want %q", got, tt.wantDefault)
			}
		})
	}
}

func TestSanitizeCodexClientReasoningMetadataPreservesEmptyArray(t *testing.T) {
	tests := []struct {
		name    string
		version string
		levels  []any
	}{
		{name: "empty levels", version: "0.153.3", levels: []any{}},
		{name: "nil levels", version: "0.153.3"},
		{name: "legacy client with no compatible level", version: "0.143.9", levels: []any{map[string]any{"effort": "max"}, map[string]any{"effort": "ultra"}}},
		{name: "invalid levels", version: "0.153.3", levels: []any{nil, map[string]any{"effort": "unknown"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := map[string]any{
				"supported_reasoning_levels": tt.levels,
				"default_reasoning_level":    "max",
			}
			sanitizeCodexClientReasoningMetadata(entry, tt.version)

			encodedEntry, errMarshal := json.Marshal(entry)
			if errMarshal != nil {
				t.Fatalf("marshal model metadata: %v", errMarshal)
			}
			if got, want := string(encodedEntry), `{"supported_reasoning_levels":[]}`; got != want {
				t.Fatalf("model metadata JSON = %s, want %s", got, want)
			}
		})
	}
}

func TestCodexClientModelsResponse_PrefixedRouteInheritsCanonicalTemplate(t *testing.T) {
	resp := BuildResponseForClient([]map[string]any{{
		"id": "1/gpt-6-astra",
	}}, nil, false, "")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v, want one model", resp["models"])
	}
	model := models[0]
	if got := stringModelValue(model, "slug"); got != "1/gpt-6-astra" {
		t.Fatalf("slug = %q, want 1/gpt-6-astra", got)
	}
	if got := stringModelValue(model, "comp_hash"); got != "3000" {
		t.Fatalf("comp_hash = %q, want 3000", got)
	}
	if got := intModelValue(model, "max_context_window"); got != 872000 {
		t.Fatalf("max_context_window = %d, want 872000", got)
	}
}

func TestCodexClientModelsResponse_OAuthAliasesInheritCanonicalMetadata(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	clientID := "codex-oauth-alias-metadata-test-client"
	modelRegistry.RegisterClient(clientID, "codex", []*registry.ModelInfo{
		{
			ID:              "codex-main",
			MetadataModelID: "gpt-6-astra",
			DisplayName:     "GPT 6.0 Astra",
		},
		{
			ID:              "codex-compact",
			MetadataModelID: "gpt-6-astra",
			DisplayName:     "GPT 6.0 Astra",
		},
		{
			ID:              "codex-luna",
			MetadataModelID: "gpt-5.6-luna",
			DisplayName:     "GPT 5.6 Luna",
		},
		{
			ID:              "1/codex-main",
			MetadataModelID: "gpt-6-astra",
			DisplayName:     "Prefixed Astra Alias",
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(clientID)
	})

	availableModels := []map[string]any{
		{"id": "codex-main", "display_name": "GPT 6.0 Astra"},
		{"id": "codex-compact", "display_name": "GPT 6.0 Astra"},
		{"id": "codex-luna", "display_name": "GPT 5.6 Luna"},
		{"id": "1/codex-main", "display_name": "Prefixed Astra Alias"},
	}

	resp := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", resp["models"])
	}

	entries := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		entries[stringModelValue(entry, "slug")] = entry
	}

	for _, slug := range []string{"codex-main", "codex-compact", "1/codex-main"} {
		entry := entries[slug]
		if entry == nil {
			t.Fatalf("missing entry for %q", slug)
		}
		if got := stringModelValue(entry, "comp_hash"); got != "3000" {
			t.Errorf("%s comp_hash = %q, want 3000", slug, got)
		}
		if got := intModelValue(entry, "max_context_window"); got != 872000 {
			t.Errorf("%s max_context_window = %d, want 872000", slug, got)
		}
		if got, _ := entry["supports_search_tool"].(bool); !got {
			t.Errorf("%s supports_search_tool = %v, want true", slug, got)
		}
	}

	lunaEntry := entries["codex-luna"]
	if lunaEntry == nil {
		t.Fatal("missing entry for codex-luna")
	}
	if got := stringModelValue(lunaEntry, "comp_hash"); got != "3000" {
		t.Errorf("codex-luna comp_hash = %q, want 3000", got)
	}
	if got := intModelValue(lunaEntry, "max_context_window"); got != 872000 {
		t.Errorf("codex-luna max_context_window = %d, want 872000", got)
	}
	if got, _ := lunaEntry["supports_search_tool"].(bool); !got {
		t.Errorf("codex-luna supports_search_tool = %v, want true", got)
	}
}

func TestCodexClientModelsResponse_ExplicitRouteOverridesHonored(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	clientID := "codex-route-override-test-client"
	modelRegistry.RegisterClient(clientID, "codex", []*registry.ModelInfo{
		{
			ID:               "custom-sol",
			MetadataModelID:  "gpt-5.6-sol",
			DisplayName:      "Overridden Display Name",
			MaxContextLength: 123456,
			ExplicitThinking: true,
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "high"},
			},
		},
		{
			ID:               "custom-astra-explicit-no-ultra",
			MetadataModelID:  "gpt-6-astra",
			DisplayName:      "Astra Without Ultra",
			ExplicitThinking: true,
			Thinking: &registry.ThinkingSupport{
				// Levels equal registry default (low..max) but explicitly defined by user
				Levels: []string{"low", "medium", "high", "xhigh", "max"},
			},
		},
		{
			ID:               "gpt-6-astra",
			DisplayName:      "Direct Canonical With Explicit Thinking",
			ExplicitThinking: true,
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "high"},
			},
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(clientID)
	})

	availableModels := []map[string]any{
		{
			"id":                 "custom-sol",
			"display_name":       "Overridden Display Name",
			"max_context_length": 123456,
		},
		{
			"id":           "custom-astra-explicit-no-ultra",
			"display_name": "Astra Without Ultra",
		},
		{
			"id":           "gpt-6-astra",
			"display_name": "Direct Canonical With Explicit Thinking",
		},
	}

	resp := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 3 {
		t.Fatalf("models = %#v, want three models", resp["models"])
	}

	entries := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		entries[stringModelValue(entry, "slug")] = entry
	}

	entry := entries["custom-sol"]
	if entry == nil {
		t.Fatal("missing custom-sol")
	}
	if got := stringModelValue(entry, "slug"); got != "custom-sol" {
		t.Errorf("slug = %q, want custom-sol", got)
	}
	if got := stringModelValue(entry, "display_name"); got != "Overridden Display Name" {
		t.Errorf("display_name = %q, want Overridden Display Name", got)
	}
	if got := intModelValue(entry, "context_window"); got != 123456 {
		t.Errorf("context_window = %d, want 123456", got)
	}
	if got := intModelValue(entry, "max_context_window"); got != 123456 {
		t.Errorf("max_context_window = %d, want 123456", got)
	}
	if got := stringModelValue(entry, "comp_hash"); got != "3000" {
		t.Errorf("comp_hash = %q, want 3000 (inherited from gpt-5.6-sol)", got)
	}
	// Assert reasoning levels were overridden to [low, high]
	levels, okLevels := entry["supported_reasoning_levels"].([]any)
	if !okLevels || len(levels) != 2 {
		t.Fatalf("custom-sol supported_reasoning_levels = %#v, want [low, high]", entry["supported_reasoning_levels"])
	}
	if got := stringModelValue(entry, "default_reasoning_level"); got != "low" {
		t.Errorf("default_reasoning_level = %q, want low", got)
	}

	// Assert custom-astra-explicit-no-ultra has exactly the 5 explicit levels and NO ultra
	astraNoUltra := entries["custom-astra-explicit-no-ultra"]
	if astraNoUltra == nil {
		t.Fatal("missing custom-astra-explicit-no-ultra")
	}
	astraLevels, okAstraLevels := astraNoUltra["supported_reasoning_levels"].([]any)
	if !okAstraLevels || len(astraLevels) != 5 {
		t.Fatalf("custom-astra-explicit-no-ultra supported_reasoning_levels = %#v, want 5 levels", astraNoUltra["supported_reasoning_levels"])
	}
	for _, l := range astraLevels {
		lMap, _ := l.(map[string]any)
		if stringModelValue(lMap, "effort") == "ultra" {
			t.Error("custom-astra-explicit-no-ultra must not contain 'ultra' because user explicitly excluded it")
		}
	}

	// Assert direct canonical model gpt-6-astra also honors explicit thinking override
	directAstra := entries["gpt-6-astra"]
	if directAstra == nil {
		t.Fatal("missing direct gpt-6-astra entry")
	}
	directLevels, okDirectLevels := directAstra["supported_reasoning_levels"].([]any)
	if !okDirectLevels || len(directLevels) != 2 {
		t.Fatalf("direct gpt-6-astra supported_reasoning_levels = %#v, want [low, high]", directAstra["supported_reasoning_levels"])
	}
	if got := stringModelValue(directAstra, "default_reasoning_level"); got != "low" {
		t.Errorf("direct gpt-6-astra default_reasoning_level = %q, want low", got)
	}
}

func TestCodexClientModelsResponse_UnrelatedCustomProviderRetainsFallback(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	clientID := "codex-unrelated-custom-provider-test-client"
	modelRegistry.RegisterClient(clientID, "openai-compatibility", []*registry.ModelInfo{
		{
			ID:          "my-unrelated-custom-model",
			DisplayName: "Unrelated Model",
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(clientID)
	})

	availableModels := []map[string]any{
		{
			"id":           "my-unrelated-custom-model",
			"display_name": "Unrelated Model",
		},
	}

	resp := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v, want one model", resp["models"])
	}

	entry := models[0]
	if got := stringModelValue(entry, "slug"); got != "my-unrelated-custom-model" {
		t.Errorf("slug = %q, want my-unrelated-custom-model", got)
	}
	// The fallback clones the catalog's default template (currently the
	// gpt-5.5 entry); comp_hash is inherited from it verbatim.
	_, defaultTemplate, errLoadTemplates := loadCodexClientModelTemplates()
	if errLoadTemplates != nil || defaultTemplate == nil {
		t.Fatalf("load codex client model templates: %v", errLoadTemplates)
	}
	if got, want := stringModelValue(entry, "comp_hash"), stringModelValue(defaultTemplate, "comp_hash"); got != want {
		t.Errorf("comp_hash = %q, want %q (from generic fallback template)", got, want)
	}
	if got, _ := entry["supports_search_tool"].(bool); got {
		t.Errorf("supports_search_tool = %v, want false for non-template fallback", got)
	}
	// Fallback model without explicit modalities retains generic gpt-5.5 fallback modalities
	mods, okMods := entry["input_modalities"].([]any)
	if !okMods || len(mods) != 2 {
		t.Fatalf("unrelated model input_modalities = %#v, want generic [text image]", entry["input_modalities"])
	}
	if got, ok := entry["supports_image_detail_original"].(bool); !ok || got {
		t.Errorf("supports_image_detail_original = %#v, want false for generic fallback", entry["supports_image_detail_original"])
	}
}

func TestCodexClientModelsResponse_UnrelatedProviderCannotWidenSearchTool(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	clientID := "codex-unrelated-provider-widen-test-client"
	modelRegistry.RegisterClient(clientID, "openai-compatibility", []*registry.ModelInfo{
		{
			ID:              "custom-astra-on-openai-compat",
			MetadataModelID: "gpt-6-astra",
			DisplayName:     "Astra on OpenAI Compat",
			// OpenAI compatibility models get low/medium/high registered without ExplicitThinking
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high"},
			},
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(clientID)
	})

	availableModels := []map[string]any{
		{
			"id":           "custom-astra-on-openai-compat",
			"display_name": "Astra on OpenAI Compat",
		},
	}

	resp := BuildResponseForClientWithToolCapabilities(availableModels, modelRegistry.GetModelProviders, nil, func(string) bool { return true }, nil, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v, want one model", resp["models"])
	}

	entry := models[0]
	if got := stringModelValue(entry, "slug"); got != "custom-astra-on-openai-compat" {
		t.Errorf("slug = %q, want custom-astra-on-openai-compat", got)
	}
	// Inherited model metadata from canonical gpt-6-astra
	if got := stringModelValue(entry, "comp_hash"); got != "3000" {
		t.Errorf("comp_hash = %q, want 3000", got)
	}
	if got := intModelValue(entry, "max_context_window"); got != 872000 {
		t.Errorf("max_context_window = %d, want 872000", got)
	}
	// Protocol-level capabilities MUST be restricted for non-Codex providers
	if got, _ := entry["supports_search_tool"].(bool); got {
		t.Errorf("supports_search_tool = %v, want false because provider is openai-compatibility, not codex", got)
	}
	if got, _ := entry["prefer_websockets"].(bool); got {
		t.Errorf("prefer_websockets = %v, want false for non-Codex provider", got)
	}
	if value, present := entry["apply_patch_tool_type"]; !present || value != "freeform" {
		t.Errorf("apply_patch_tool_type = %#v (present %v), want freeform for bridged execution", value, present)
	}
	if tiers, okTiers := entry["service_tiers"].([]any); !okTiers || len(tiers) != 0 {
		t.Errorf("service_tiers = %#v, want empty array for non-Codex provider", entry["service_tiers"])
	}
	if got := stringModelValue(entry, "tool_mode"); got != "direct" {
		t.Errorf("tool_mode = %#v, want direct for non-Codex provider", entry["tool_mode"])
	}
	if got, ok := entry["use_responses_lite"].(bool); !ok || got {
		t.Errorf("use_responses_lite = %#v, want false for non-Codex provider", entry["use_responses_lite"])
	}
	if got, ok := entry["supports_reasoning_effort_updates"].(bool); !ok || got {
		t.Errorf("supports_reasoning_effort_updates = %#v, want false for non-Codex provider", entry["supports_reasoning_effort_updates"])
	}
	assertCodexNullableFieldCleared(t, entry, "upgrade")
	assertCodexNullableFieldCleared(t, entry, "availability_nux")
	// Reasoning levels must NOT be widened beyond provider's registered capabilities
	levels, okLevels := entry["supported_reasoning_levels"].([]any)
	if !okLevels || len(levels) != 3 {
		t.Fatalf("supported_reasoning_levels = %#v, want 3 levels restricted to provider", entry["supported_reasoning_levels"])
	}
	for _, l := range levels {
		lMap, _ := l.(map[string]any)
		effort := stringModelValue(lMap, "effort")
		if effort == "ultra" || effort == "max" || effort == "xhigh" {
			t.Errorf("non-Codex provider must not widen reasoning levels to %q", effort)
		}
	}
}

func TestCodexClientModelsResponse_MixedProvidersRestrictProtocolCapabilities(t *testing.T) {
	for _, tt := range []struct {
		name       string
		codexFirst bool
	}{
		{name: "codex_first_compat_second", codexFirst: true},
		{name: "compat_first_codex_second", codexFirst: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			modelRegistry := registry.GetGlobalRegistry()
			clientCodex := "codex-mixed-provider-client-codex-" + tt.name
			clientCompat := "codex-mixed-provider-client-compat-" + tt.name
			aliasName := "mixed-astra-alias-" + tt.name

			registerCodex := func() {
				modelRegistry.RegisterClient(clientCodex, "codex", []*registry.ModelInfo{
					{
						ID:              aliasName,
						MetadataModelID: "gpt-6-astra",
						DisplayName:     "Mixed Astra Alias",
					},
				})
			}
			registerCompat := func() {
				modelRegistry.RegisterClient(clientCompat, "openai-compatibility", []*registry.ModelInfo{
					{
						ID:              aliasName,
						MetadataModelID: "gpt-6-astra",
						DisplayName:     "Mixed Astra Alias",
						Thinking: &registry.ThinkingSupport{
							Levels: []string{"low", "medium", "high"},
						},
					},
				})
			}

			if tt.codexFirst {
				registerCodex()
				registerCompat()
			} else {
				registerCompat()
				registerCodex()
			}

			t.Cleanup(func() {
				modelRegistry.UnregisterClient(clientCodex)
				modelRegistry.UnregisterClient(clientCompat)
			})

			availableModels := []map[string]any{
				{"id": aliasName},
			}

			resp := BuildResponseForClientWithToolCapabilities(availableModels, modelRegistry.GetModelProviders, nil, func(string) bool { return true }, nil, false, "0.153.4")
			models, ok := resp["models"].([]map[string]any)
			if !ok || len(models) != 1 {
				t.Fatalf("models = %#v, want one model", resp["models"])
			}

			entry := models[0]
			// Inherited model metadata from canonical gpt-6-astra
			if got := stringModelValue(entry, "comp_hash"); got != "3000" {
				t.Errorf("comp_hash = %q, want 3000", got)
			}
			if got := intModelValue(entry, "max_context_window"); got != 872000 {
				t.Errorf("max_context_window = %d, want 872000", got)
			}
			// Protocol-level capabilities MUST be restricted because providers are mixed (not pure Codex)
			if got, _ := entry["supports_search_tool"].(bool); got {
				t.Errorf("supports_search_tool = %v, want false for mixed provider", got)
			}
			if got, _ := entry["prefer_websockets"].(bool); got {
				t.Errorf("prefer_websockets = %v, want false for mixed provider", got)
			}
			if value, present := entry["apply_patch_tool_type"]; !present || value != "freeform" {
				t.Errorf("apply_patch_tool_type = %#v (present %v), want freeform for bridged execution", value, present)
			}
			if tiers, okTiers := entry["service_tiers"].([]any); !okTiers || len(tiers) != 0 {
				t.Errorf("service_tiers = %#v, want empty array for mixed provider", entry["service_tiers"])
			}
			if got := stringModelValue(entry, "tool_mode"); got != "direct" {
				t.Errorf("tool_mode = %#v, want direct for mixed provider", entry["tool_mode"])
			}
			if got, ok := entry["use_responses_lite"].(bool); !ok || got {
				t.Errorf("use_responses_lite = %#v, want false for mixed provider", entry["use_responses_lite"])
			}
			if got, ok := entry["supports_reasoning_effort_updates"].(bool); !ok || got {
				t.Errorf("supports_reasoning_effort_updates = %#v, want false for mixed provider", entry["supports_reasoning_effort_updates"])
			}
			assertCodexNullableFieldCleared(t, entry, "upgrade")
			assertCodexNullableFieldCleared(t, entry, "availability_nux")
			// Reasoning levels must NOT be widened to ultra/max/xhigh regardless of registration order
			levels, okLevels := entry["supported_reasoning_levels"].([]any)
			if !okLevels || len(levels) != 3 {
				t.Fatalf("supported_reasoning_levels = %#v, want 3 levels restricted to mixed provider", entry["supported_reasoning_levels"])
			}
			for _, l := range levels {
				lMap, _ := l.(map[string]any)
				effort := stringModelValue(lMap, "effort")
				if effort == "ultra" || effort == "max" || effort == "xhigh" {
					t.Errorf("mixed provider must not widen reasoning levels to %q", effort)
				}
			}
		})
	}
}

func TestCodexClientModelsResponse_MixedProvidersIntersectCodexExplicitRestrictions(t *testing.T) {
	for _, tt := range []struct {
		name       string
		codexFirst bool
	}{
		{name: "codex_explicit_first", codexFirst: true},
		{name: "compat_first_codex_explicit_second", codexFirst: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			modelRegistry := registry.GetGlobalRegistry()
			clientCodex := "codex-explicit-client-" + tt.name
			clientCompat := "compat-client-" + tt.name
			aliasName := "intersect-explicit-alias-" + tt.name

			registerCodex := func() {
				modelRegistry.RegisterClient(clientCodex, "codex", []*registry.ModelInfo{
					{
						ID:               aliasName,
						MetadataModelID:  "gpt-6-astra",
						DisplayName:      "Astra Mixed Explicit",
						ExplicitThinking: true,
						Thinking: &registry.ThinkingSupport{
							// Codex explicitly restricted to low, high
							Levels: []string{"low", "high"},
						},
					},
				})
			}
			registerCompat := func() {
				modelRegistry.RegisterClient(clientCompat, "openai-compatibility", []*registry.ModelInfo{
					{
						ID:              aliasName,
						MetadataModelID: "gpt-6-astra",
						DisplayName:     "Astra Mixed Explicit",
						Thinking: &registry.ThinkingSupport{
							// Compat supports low, medium, high
							Levels: []string{"low", "medium", "high"},
						},
					},
				})
			}

			if tt.codexFirst {
				registerCodex()
				registerCompat()
			} else {
				registerCompat()
				registerCodex()
			}

			t.Cleanup(func() {
				modelRegistry.UnregisterClient(clientCodex)
				modelRegistry.UnregisterClient(clientCompat)
			})

			availableModels := []map[string]any{
				{"id": aliasName},
			}

			resp := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
			models, ok := resp["models"].([]map[string]any)
			if !ok || len(models) != 1 {
				t.Fatalf("models = %#v, want one model", resp["models"])
			}

			entry := models[0]
			// The intersection of [low, high] and [low, medium, high] is exactly [low, high]
			levels, okLevels := entry["supported_reasoning_levels"].([]any)
			if !okLevels || len(levels) != 2 {
				t.Fatalf("supported_reasoning_levels = %#v, want exactly 2 levels (low, high)", entry["supported_reasoning_levels"])
			}
			for _, l := range levels {
				lMap, _ := l.(map[string]any)
				effort := stringModelValue(lMap, "effort")
				if effort == "medium" || effort == "ultra" || effort == "max" || effort == "xhigh" {
					t.Errorf("mixed route must not contain %q because Codex explicitly excluded it", effort)
				}
			}
		})
	}
}

func TestCodexClientModelsResponse_DisjointModalitiesIntersectionDoesNotRestoreTemplate(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	clientA := "modalities-client-a"
	clientB := "modalities-client-b"
	clientC := "modalities-client-c"
	aliasName := "disjoint-modalities-alias"

	// Provider A supports text only
	modelRegistry.RegisterClient(clientA, "openai-compatibility", []*registry.ModelInfo{
		{
			ID:                       aliasName,
			MetadataModelID:          "gpt-6-astra",
			SupportedInputModalities: []string{"text"},
		},
	})
	// Provider B supports image only
	modelRegistry.RegisterClient(clientB, "custom-provider-b", []*registry.ModelInfo{
		{
			ID:                       aliasName,
			MetadataModelID:          "gpt-6-astra",
			SupportedInputModalities: []string{"image"},
		},
	})
	// Provider C supports audio only (3-provider test)
	modelRegistry.RegisterClient(clientC, "custom-provider-c", []*registry.ModelInfo{
		{
			ID:                       aliasName,
			MetadataModelID:          "gpt-6-astra",
			SupportedInputModalities: []string{"audio"},
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(clientA)
		modelRegistry.UnregisterClient(clientB)
		modelRegistry.UnregisterClient(clientC)
	})

	availableModels := []map[string]any{
		{"id": aliasName},
	}

	resp := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v, want one model", resp["models"])
	}

	entry := models[0]
	// Empty intersection must remain empty and NOT restore template's ["text", "image"]
	mods, okMods := entry["input_modalities"].([]any)
	if !okMods || len(mods) != 0 {
		t.Fatalf("disjoint input_modalities = %#v, want empty array []", entry["input_modalities"])
	}
	if got, _ := entry["supports_image_detail_original"].(bool); got {
		t.Errorf("supports_image_detail_original must be absent/false for disjoint modalities")
	}
}

func TestCodexClientModelsResponse_AudioOnlyModalitiesDoesNotRestoreTemplate(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	clientA := "audio-only-client"
	aliasName := "audio-only-astra-alias"
	videoAliasName := "video-only-astra-alias"

	modelRegistry.RegisterClient(clientA, "openai-compatibility", []*registry.ModelInfo{
		{
			ID:                       aliasName,
			MetadataModelID:          "gpt-6-astra",
			SupportedInputModalities: []string{"audio"},
		},
		{
			ID:                       videoAliasName,
			MetadataModelID:          "gpt-6-astra",
			SupportedInputModalities: []string{"video"},
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(clientA)
	})

	availableModels := []map[string]any{
		{"id": aliasName},
		{"id": videoAliasName},
	}

	resp := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 2 {
		t.Fatalf("models = %#v, want two models", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		bySlug[stringModelValue(entry, "slug")] = entry
	}

	audioEntry := bySlug[aliasName]
	mods, okMods := audioEntry["input_modalities"].([]any)
	if !okMods || len(mods) != 1 || mods[0] != "audio" {
		t.Fatalf("audio-only input_modalities = %#v, want [audio]", audioEntry["input_modalities"])
	}
	if got, _ := audioEntry["supports_image_detail_original"].(bool); got {
		t.Errorf("supports_image_detail_original must be absent/false for audio-only model")
	}

	videoEntry := bySlug[videoAliasName]
	mods, okMods = videoEntry["input_modalities"].([]any)
	if !okMods || len(mods) != 0 {
		t.Fatalf("video-only input_modalities = %#v, want empty array []", videoEntry["input_modalities"])
	}
	if got, _ := videoEntry["supports_image_detail_original"].(bool); got {
		t.Errorf("supports_image_detail_original must be absent/false for video-only model")
	}
}

func TestCodexClientModelsResponse_MixedProviderWithoutThinkingRestrictsReasoning(t *testing.T) {
	for _, tt := range []struct {
		name       string
		codexFirst bool
	}{
		{name: "codex_first_no_thinking_second", codexFirst: true},
		{name: "no_thinking_first_codex_second", codexFirst: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			modelRegistry := registry.GetGlobalRegistry()
			clientCodex := "codex-mixed-no-think-" + tt.name
			clientCompat := "compat-mixed-no-think-" + tt.name
			aliasName := "mixed-no-think-alias-" + tt.name

			registerCodex := func() {
				modelRegistry.RegisterClient(clientCodex, "codex", []*registry.ModelInfo{
					{
						ID:              aliasName,
						MetadataModelID: "gpt-6-astra",
						DisplayName:     "Mixed Astra Alias",
					},
				})
			}
			registerCompat := func() {
				modelRegistry.RegisterClient(clientCompat, "openai-compatibility", []*registry.ModelInfo{
					{
						ID:              aliasName,
						MetadataModelID: "gpt-6-astra",
						DisplayName:     "Mixed Astra Alias",
						// Compat provider does NOT support thinking (Thinking == nil)
						Thinking: nil,
					},
				})
			}

			if tt.codexFirst {
				registerCodex()
				registerCompat()
			} else {
				registerCompat()
				registerCodex()
			}

			t.Cleanup(func() {
				modelRegistry.UnregisterClient(clientCodex)
				modelRegistry.UnregisterClient(clientCompat)
			})

			availableModels := []map[string]any{
				{"id": aliasName},
			}

			resp := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
			models, ok := resp["models"].([]map[string]any)
			if !ok || len(models) != 1 {
				t.Fatalf("models = %#v, want one model", resp["models"])
			}

			entry := models[0]
			// Because compat provider does not support thinking, mixed route must NOT advertise reasoning levels
			levels, okLevels := entry["supported_reasoning_levels"].([]any)
			if !okLevels || len(levels) != 0 {
				t.Fatalf("supported_reasoning_levels = %#v, want empty array [] when one provider has no thinking support", entry["supported_reasoning_levels"])
			}
			if _, exists := entry["default_reasoning_level"]; exists {
				t.Fatalf("default_reasoning_level should be deleted when no reasoning levels supported")
			}
		})
	}
}

func TestCodexClientModelsResponse_OAuthAliasesInheritCompleteReasoningLevelsWithUltra(t *testing.T) {
	// Look up real Astra definition from registry
	realAstra := registry.LookupModelInfo("gpt-6-astra")
	if realAstra == nil {
		t.Fatal("expected gpt-6-astra in static/dynamic registry")
	}

	// Create alias and prefixed alias models that inherit real Astra's Thinking from registry
	codexMain := *realAstra
	codexMain.ID = "codex-main"
	codexMain.MetadataModelID = "gpt-6-astra"

	prefixedMain := *realAstra
	prefixedMain.ID = "1/codex-main"
	prefixedMain.MetadataModelID = "gpt-6-astra"

	modelRegistry := registry.GetGlobalRegistry()
	clientID := "codex-reasoning-levels-test-client"
	modelRegistry.RegisterClient(clientID, "codex", []*registry.ModelInfo{
		realAstra,
		&codexMain,
		&prefixedMain,
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(clientID)
	})

	availableModels := []map[string]any{
		{"id": "gpt-6-astra"},
		{"id": "codex-main"},
		{"id": "1/codex-main"},
	}

	// 1. Test for modern client version (0.153.4) which supports "ultra"
	respModern := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.153.4")
	modelsModern, ok := respModern["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", respModern["models"])
	}

	entriesModern := make(map[string]map[string]any, len(modelsModern))
	for _, entry := range modelsModern {
		entriesModern[stringModelValue(entry, "slug")] = entry
	}

	for _, slug := range []string{"gpt-6-astra", "codex-main", "1/codex-main"} {
		entry := entriesModern[slug]
		if entry == nil {
			t.Fatalf("missing modern entry for %q", slug)
		}
		rawLevels, okLevels := entry["supported_reasoning_levels"].([]any)
		if !okLevels {
			t.Fatalf("%s supported_reasoning_levels missing or wrong type: %#v", slug, entry["supported_reasoning_levels"])
		}
		hasUltra := false
		hasDescriptions := false
		for _, rawLevel := range rawLevels {
			levelMap, okMap := rawLevel.(map[string]any)
			if !okMap {
				continue
			}
			if stringModelValue(levelMap, "effort") == "ultra" {
				hasUltra = true
			}
			if stringModelValue(levelMap, "description") != "" {
				hasDescriptions = true
			}
		}
		if !hasUltra {
			t.Errorf("%s must support 'ultra' reasoning level on modern client (inherited from gpt-6-astra template)", slug)
		}
		if !hasDescriptions {
			t.Errorf("%s reasoning levels must retain rich descriptions from template", slug)
		}
	}

	// 2. Test for older client version (0.137.0) which does not support "ultra" or "max"
	respLegacy := BuildResponseForClient(availableModels, modelRegistry.GetModelProviders, false, "0.137.0")
	modelsLegacy, ok := respLegacy["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models type = %T, want []map[string]any", respLegacy["models"])
	}

	entriesLegacy := make(map[string]map[string]any, len(modelsLegacy))
	for _, entry := range modelsLegacy {
		entriesLegacy[stringModelValue(entry, "slug")] = entry
	}

	for _, slug := range []string{"gpt-6-astra", "codex-main", "1/codex-main"} {
		entry := entriesLegacy[slug]
		if entry == nil {
			t.Fatalf("missing legacy entry for %q", slug)
		}
		rawLevels, okLevels := entry["supported_reasoning_levels"].([]any)
		if !okLevels {
			t.Fatalf("%s legacy supported_reasoning_levels missing: %#v", slug, entry["supported_reasoning_levels"])
		}
		for _, rawLevel := range rawLevels {
			levelMap, okMap := rawLevel.(map[string]any)
			if !okMap {
				continue
			}
			effort := stringModelValue(levelMap, "effort")
			if effort == "ultra" || effort == "max" {
				t.Errorf("%s legacy client must filter out %q", slug, effort)
			}
		}
	}
}

func TestCodexClientModelsResponse_CPAWebSearchCapabilities(t *testing.T) {
	trueValue, falseValue := true, false
	capabilities := map[string]*bool{
		"supported-model":   &trueValue,
		"unsupported-model": &falseValue,
	}
	availableModels := []map[string]any{
		{"id": "supported-model"},
		{"id": "unsupported-model"},
		{"id": "unknown-model"},
	}

	resp := BuildResponseForClientWithCPACapabilities(availableModels, nil, func(id string) *bool {
		return capabilities[id]
	}, false, "cpa")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != len(availableModels) {
		t.Fatalf("models = %#v, want %d models", resp["models"], len(availableModels))
	}
	entries := make(map[string]map[string]any, len(models))
	for _, model := range models {
		entries[stringModelValue(model, "slug")] = model
	}
	assertCPAWebSearchCapability(t, entries["supported-model"], true, true)
	assertCPAWebSearchCapability(t, entries["unsupported-model"], false, true)
	assertCPAWebSearchCapability(t, entries["unknown-model"], false, false)
}

func TestCodexClientModelsResponse_CPAWebSearchCapabilitiesOnlyForCPAClient(t *testing.T) {
	capabilityLookup := func(string) *bool { value := true; return &value }
	for _, clientVersion := range []string{"", "0.153.4", "CPA", "cpa-preview"} {
		resp := BuildResponseForClientWithCPACapabilities([]map[string]any{{"id": "gpt-5.5"}}, nil, capabilityLookup, false, clientVersion)
		models, ok := resp["models"].([]map[string]any)
		if !ok || len(models) != 1 {
			t.Fatalf("client version %q models = %#v, want one model", clientVersion, resp["models"])
		}
		assertCPAWebSearchCapability(t, models[0], false, false)
	}
}

func assertCPAWebSearchCapability(t *testing.T, model map[string]any, want bool, wantPresent bool) {
	t.Helper()
	raw, present := model["cpa_capabilities"]
	if present != wantPresent {
		t.Fatalf("model %q cpa_capabilities presence = %v, want %v", stringModelValue(model, "slug"), present, wantPresent)
	}
	if !wantPresent {
		return
	}
	capabilities, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("model %q cpa_capabilities = %#v, want object", stringModelValue(model, "slug"), raw)
	}
	if got, ok := capabilities["web_search"].(bool); !ok || got != want {
		t.Fatalf("model %q web_search = %#v, want %v", stringModelValue(model, "slug"), capabilities["web_search"], want)
	}
}

func TestCodexClientModelsResponse_DevinDisplayName(t *testing.T) {
	availableModels := []map[string]any{
		// 1. Template Devin model with explicit display_name
		{
			"id":           "devin/gpt-6-astra",
			"display_name": "GPT-6 Astra",
		},
		// 2. Template Devin model without display_name (inherits the template's display_name)
		{
			"id": "devin/gpt-5.5",
		},
		// 3. Non-template Devin model
		{
			"id":           "devin/swe-2",
			"display_name": "SWE-2",
		},
		// 4. Non-Devin model (must NOT have (Devin) suffix)
		{
			"id":           "gpt-6-astra",
			"display_name": "GPT 6.0 Astra",
		},
		// 5. Standard non-Devin model
		{
			"id": "gpt-5.5",
		},
		// 6. Devin model that already has (Devin) suffix
		{
			"id":           "devin/swe-1-7",
			"display_name": "SWE-1.7 (Devin)",
		},
		// 7. Model identified via type: "devin"
		{
			"id":           "custom-devin-by-type",
			"display_name": "Custom Model",
			"type":         "devin",
		},
		// 8. Model identified via owned_by: "cognition"
		{
			"id":           "custom-devin-by-owned",
			"display_name": "Cognition Model",
			"owned_by":     "cognition",
		},
		// 9. Model identified via providersForModel
		{
			"id":           "provider-devin-model",
			"display_name": "Provider Model",
		},
		// 10. Channel-prefixed Devin model
		{
			"id":           "1/devin/swe-2",
			"display_name": "SWE-2",
		},
		// 11. Model with devin in substring but not a devin model
		{
			"id":           "my-devin-tool",
			"display_name": "My Devin Tool",
			"type":         "openai",
		},
		// 12. Channel prefixed model whose explicit provider is openai
		{
			"id":           "channel/swe-2",
			"display_name": "Channel SWE-2",
		},
	}

	providerLookup := func(id string) []string {
		if id == "provider-devin-model" {
			return []string{"devin"}
		}
		if id == "channel/swe-2" {
			return []string{"openai"}
		}
		return []string{"openai"}
	}

	resp := BuildResponseForClient(availableModels, providerLookup, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok {
		t.Fatalf("resp models type = %T, want []map[string]any", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, m := range models {
		slug := stringModelValue(m, "slug")
		bySlug[slug] = m
	}

	templates, _, errLoadTemplates := loadCodexClientModelTemplates()
	if errLoadTemplates != nil || templates["gpt-5.5"] == nil {
		t.Fatalf("load codex client model templates: %v", errLoadTemplates)
	}
	templateDisplayName := stringModelValue(templates["gpt-5.5"], "display_name")

	testCases := []struct {
		slug            string
		wantDisplayName string
	}{
		{"devin/gpt-6-astra", "GPT-6 Astra (Devin)"},
		{"devin/gpt-5.5", templateDisplayName + " (Devin)"},
		{"devin/swe-2", "SWE-2 (Devin)"},
		{"gpt-6-astra", "GPT 6.0 Astra"},
		{"gpt-5.5", templateDisplayName},
		{"devin/swe-1-7", "SWE-1.7 (Devin)"},
		{"custom-devin-by-type", "Custom Model (Devin)"},
		{"custom-devin-by-owned", "Cognition Model (Devin)"},
		{"provider-devin-model", "Provider Model (Devin)"},
		{"1/devin/swe-2", "SWE-2 (Devin)"},
		{"my-devin-tool", "My Devin Tool"},
		{"channel/swe-2", "Channel SWE-2"},
	}

	for _, tc := range testCases {
		entry, exists := bySlug[tc.slug]
		if !exists {
			t.Errorf("model %q not found in response", tc.slug)
			continue
		}
		got := stringModelValue(entry, "display_name")
		if got != tc.wantDisplayName {
			t.Errorf("model %q display_name = %q, want %q", tc.slug, got, tc.wantDisplayName)
		}
	}
}

func TestMarshalCompactJSONIsSingleLine(t *testing.T) {
	body, errMarshal := MarshalCompact(map[string]any{
		"models": []any{
			map[string]any{"slug": "demo", "description": "line1\nline2 <tag>"},
		},
	})
	if errMarshal != nil {
		t.Fatalf("MarshalCompact: %v", errMarshal)
	}
	if bytes.Contains(body, []byte("\n")) {
		t.Fatalf("expected one JSON line, got %s", body)
	}
	if !bytes.Contains(body, []byte("<tag>")) {
		t.Fatalf("expected unescaped tag, got %s", body)
	}
	if !bytes.Contains(body, []byte(`line1\nline2`)) {
		t.Fatalf("expected escaped newline inside the string, got %s", body)
	}
}

func TestMarshalCompactDeduplicatesBaseInstructionsAtOneMiB(t *testing.T) {
	const instructions = "You are Codex <tag>"
	cases := []struct {
		name     string
		target   map[string]any
		size     int
		wantBase any
	}{
		{"below limit keeps identical", templateEntry(instructions, instructions), codexClientCatalogMaxBytes - 1, instructions},
		{"at limit clears identical", templateEntry(instructions, instructions), codexClientCatalogMaxBytes, ""},
		{"above limit clears identical", templateEntry(instructions, instructions), codexClientCatalogMaxBytes + 1, ""},
		{"trailing space differs", templateEntry(instructions, instructions+" "), codexClientCatalogMaxBytes, instructions},
		{"trailing newline differs", templateEntry(instructions+"\n", instructions), codexClientCatalogMaxBytes, instructions + "\n"},
		{"empty base", templateEntry("", ""), codexClientCatalogMaxBytes, ""},
		{"missing base", map[string]any{"slug": "first", "model_messages": map[string]any{"instructions_template": instructions}}, codexClientCatalogMaxBytes, nil},
		{"missing template", map[string]any{"slug": "first", "base_instructions": instructions}, codexClientCatalogMaxBytes, instructions},
		{"non-string template", map[string]any{"slug": "first", "base_instructions": instructions, "model_messages": map[string]any{"instructions_template": 7}}, codexClientCatalogMaxBytes, instructions},
		{"non-string base", map[string]any{"slug": "first", "base_instructions": []any{instructions}, "model_messages": map[string]any{"instructions_template": instructions}}, codexClientCatalogMaxBytes, []any{instructions}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := paddedCatalog(t, tc.target, tc.size)
			before, errBefore := json.Marshal(payload)
			if errBefore != nil {
				t.Fatalf("marshal payload: %v", errBefore)
			}
			raw := encodeCatalogForTest(t, payload)
			if len(raw) != tc.size {
				t.Fatalf("fixture size = %d, want %d", len(raw), tc.size)
			}

			body, errMarshal := MarshalCompact(payload)
			if errMarshal != nil {
				t.Fatalf("MarshalCompact: %v", errMarshal)
			}

			after, errAfter := json.Marshal(payload)
			if errAfter != nil {
				t.Fatalf("marshal payload: %v", errAfter)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("MarshalCompact mutated the caller payload")
			}
			if bytes.Contains(body, []byte("\n")) || !bytes.Contains(body, []byte("<tag>")) {
				t.Fatalf("expected single-line JSON with unescaped HTML")
			}
			var decoded struct {
				Models []map[string]any `json:"models"`
			}
			if errUnmarshal := json.Unmarshal(body, &decoded); errUnmarshal != nil {
				t.Fatalf("decode body: %v", errUnmarshal)
			}
			if len(decoded.Models) != 2 || decoded.Models[0]["slug"] != "first" || decoded.Models[1]["slug"] != "pad" {
				t.Fatalf("model order changed")
			}
			first := decoded.Models[0]
			gotBase, hasBase := first["base_instructions"]
			if tc.wantBase == nil {
				if hasBase {
					t.Fatalf("base_instructions appeared: %v", gotBase)
				}
			} else if fmt.Sprint(gotBase) != fmt.Sprint(tc.wantBase) {
				t.Fatalf("base_instructions = %q, want %q", gotBase, tc.wantBase)
			}
			gotMessages, _ := json.Marshal(first["model_messages"])
			wantMessages, _ := json.Marshal(tc.target["model_messages"])
			if !bytes.Equal(gotMessages, wantMessages) {
				t.Fatalf("model_messages = %s, want %s", gotMessages, wantMessages)
			}
			if first["description"] != "keep <tag> metadata" {
				t.Fatalf("description = %v", first["description"])
			}
			if fmt.Sprint(gotBase) == fmt.Sprint(tc.target["base_instructions"]) && !bytes.Equal(body, raw) {
				t.Fatal("expected unchanged catalog bytes")
			}
		})
	}
}

func templateEntry(base, template string) map[string]any {
	return map[string]any{
		"slug":              "first",
		"base_instructions": base,
		"model_messages":    map[string]any{"instructions_template": template},
	}
}

func paddedCatalog(t *testing.T, target map[string]any, size int) map[string]any {
	t.Helper()
	target["description"] = "keep <tag> metadata"
	pad := map[string]any{"slug": "pad", "padding": ""}
	payload := map[string]any{"models": []any{target, pad}}
	pad["padding"] = strings.Repeat("x", size-len(encodeCatalogForTest(t, payload)))
	return payload
}

func encodeCatalogForTest(t *testing.T, payload any) []byte {
	t.Helper()
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if errEncode := encoder.Encode(payload); errEncode != nil {
		t.Fatalf("encode: %v", errEncode)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func TestMarshalCompactKeepsLiveSizedCatalogBelowOneMiB(t *testing.T) {
	ids := []string{
		"gpt-6.3-astra",
		"gpt-6.2-astra",
		"gpt-6.2-sol",
		"gpt-6.1-terra",
		"gpt-6.1-sol",
		"gpt-6-astra",
		"gpt-6-sol",
		"gpt-6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"codex-auto-review",
		"gpt-6-chat-thinking",
	}
	for index := 0; index < 60; index++ {
		ids = append(ids, fmt.Sprintf("custom-model-%d", index))
	}
	available := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		available = append(available, map[string]any{"id": id})
	}

	resp := BuildResponseForClient(available, nil, false, "")
	raw := encodeCatalogForTest(t, resp)
	body, errMarshal := MarshalCompact(resp)
	if errMarshal != nil {
		t.Fatalf("MarshalCompact: %v", errMarshal)
	}
	t.Logf("catalog bytes before deduplication = %d, after = %d", len(raw), len(body))
	if len(body) >= codexClientCatalogMaxBytes {
		t.Fatalf("catalog size = %d bytes, want < 1MiB", len(body))
	}

	var decoded struct {
		Models []map[string]any `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(body, &decoded); errUnmarshal != nil {
		t.Fatalf("decode body: %v", errUnmarshal)
	}
	var astra map[string]any
	for _, entry := range decoded.Models {
		if entry["slug"] == "gpt-6.3-astra" {
			astra = entry
		}
	}
	if astra == nil {
		t.Fatal("gpt-6.3-astra missing from catalog")
	}
	if astra["base_instructions"] != "" {
		t.Fatalf("gpt-6.3-astra base_instructions length = %d, want empty", len(fmt.Sprint(astra["base_instructions"])))
	}
	messages, _ := astra["model_messages"].(map[string]any)
	if len(stringModelValue(messages, "instructions_template")) < 1000 {
		t.Fatal("gpt-6.3-astra lost its instructions_template")
	}
}

func TestCodexClientModelsResponse_NonTemplateCatalogStaysWithinOneMiB(t *testing.T) {
	ids := []string{
		"gpt-6-astra",
		"gpt-6-sol",
		"gpt-6-luna",
		"gpt-reserve",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"gpt-5.5",
		"codex-auto-review",
	}
	for index := 0; index < 120; index++ {
		ids = append(ids, fmt.Sprintf("custom-model-%d", index))
	}
	available := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		available = append(available, map[string]any{"id": id})
	}

	resp := BuildResponseForClient(available, nil, false, "")
	body, errMarshal := MarshalCompact(resp)
	if errMarshal != nil {
		t.Fatalf("marshal catalog: %v", errMarshal)
	}
	if bytes.Contains(body, []byte("\n")) {
		t.Fatal("expected Codex client catalog JSON to be a single line")
	}
	if len(body) >= 1<<20 {
		t.Fatalf("catalog size = %d bytes, want < 1MiB", len(body))
	}

	entries, _ := resp["models"].([]map[string]any)
	var templateModel, customModel map[string]any
	for _, entry := range entries {
		switch stringModelValue(entry, "slug") {
		case "gpt-5.5":
			templateModel = entry
		case "custom-model-0":
			customModel = entry
		}
	}
	if templateModel == nil || customModel == nil {
		t.Fatal("expected both template and custom models")
	}
	if len(stringModelValue(templateModel, "base_instructions")) < 1000 {
		t.Fatal("expected official template models to keep their full instructions")
	}
	if stringModelValue(customModel, "base_instructions") != codexClientFallbackInstructions {
		t.Fatalf("custom base_instructions = %q", stringModelValue(customModel, "base_instructions"))
	}
}

func TestCodexClientModelsResponse_PreservesForkTemplateInstructions(t *testing.T) {
	ids := []string{"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra"}
	available := []map[string]any{{"id": ids[0]}, {"id": ids[1]}, {"id": ids[2]}}
	catalog := BuildResponseForClient(available, nil, false, "")
	entries, _ := catalog["models"].([]map[string]any)
	bySlug := make(map[string]map[string]any, len(entries))
	for _, entry := range entries {
		bySlug[stringModelValue(entry, "slug")] = entry
	}
	for _, id := range ids {
		if len(stringModelValue(bySlug[id], "base_instructions")) < 1000 {
			t.Errorf("Codex template %s lost its full instructions", id)
		}
	}

	templates, _, errLoad := loadCodexClientModelTemplates()
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	native := templates["gpt-6.3-astra"]
	astra := bySlug["gpt-6.3-astra"]
	if native == nil || astra == nil {
		t.Fatalf("gpt-6.3-astra native = %v, response = %v", native != nil, astra != nil)
	}
	if astra["base_instructions"] != native["base_instructions"] {
		t.Error("gpt-6.3-astra base_instructions differ from the native record")
	}
	gotMessages, errGot := json.Marshal(astra["model_messages"])
	wantMessages, errWant := json.Marshal(native["model_messages"])
	if errGot != nil || errWant != nil {
		t.Fatalf("marshal model_messages: %v, %v", errGot, errWant)
	}
	if !bytes.Equal(gotMessages, wantMessages) {
		t.Error("gpt-6.3-astra model_messages differ from the native record")
	}
	if got := fmt.Sprint(astra["context_window"]); got != "272000" {
		t.Errorf("gpt-6.3-astra context_window = %s, want 272000", got)
	}
	if got := fmt.Sprint(astra["max_context_window"]); got != "872000" {
		t.Errorf("gpt-6.3-astra max_context_window = %s, want 872000", got)
	}
}

func TestCodexClientModelsResponse_GatesPersistentReasoningByClientVersion(t *testing.T) {
	allLevels := []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}
	tests := []struct {
		version     string
		wantEfforts []string
	}{
		{version: "", wantEfforts: allLevels},
		{version: "cpa", wantEfforts: allLevels},
		{version: "0.177.1", wantEfforts: allLevels},
		{version: "0.180.0", wantEfforts: allLevels},
		{version: "0.177.0", wantEfforts: allLevels[:6]},
		{version: "0.169.0", wantEfforts: allLevels[:6]},
		{version: "0.143.9", wantEfforts: allLevels[:4]},
	}
	sources := []struct {
		name  string
		model map[string]any
	}{
		{name: "native template", model: map[string]any{"id": "gpt-6.3-astra"}},
		{name: "thinking metadata", model: map[string]any{"id": "gpt-6.3-astra", "thinking": &registry.ThinkingSupport{Levels: allLevels[:5], Modes: allLevels[5:]}}},
	}

	for _, source := range sources {
		for _, tt := range tests {
			t.Run(source.name+"/"+tt.version, func(t *testing.T) {
				resp := BuildResponseForClient([]map[string]any{source.model}, nil, false, tt.version)
				models, _ := resp["models"].([]map[string]any)
				var entry map[string]any
				for _, model := range models {
					if stringModelValue(model, "slug") == source.model["id"] {
						entry = model
					}
				}
				if entry == nil {
					t.Fatalf("models = %#v, want %s", resp["models"], source.model["id"])
				}
				rawLevels, _ := entry["supported_reasoning_levels"].([]any)
				efforts := make([]string, 0, len(rawLevels))
				for _, rawLevel := range rawLevels {
					level, _ := rawLevel.(map[string]any)
					effort := stringModelValue(level, "effort")
					efforts = append(efforts, effort)
					if effort == "persistent" && source.model["thinking"] != nil && stringModelValue(level, "description") != "Keep working on long-running tasks" {
						t.Errorf("persistent description = %q", stringModelValue(level, "description"))
					}
				}
				if fmt.Sprint(efforts) != fmt.Sprint(tt.wantEfforts) {
					t.Fatalf("efforts = %v, want %v", efforts, tt.wantEfforts)
				}
				defaultLevel := stringModelValue(entry, "default_reasoning_level")
				found := false
				for _, effort := range efforts {
					found = found || effort == defaultLevel
				}
				if !found {
					t.Fatalf("default_reasoning_level = %q, want one of %v", defaultLevel, efforts)
				}
			})
		}
	}
}

func TestSanitizeCodexClientReasoningMetadataReplacesUnsupportedPersistentDefault(t *testing.T) {
	entry := map[string]any{
		"supported_reasoning_levels": []any{
			map[string]any{"effort": "max"},
			map[string]any{"effort": "ultra"},
			map[string]any{"effort": "persistent"},
		},
		"default_reasoning_level": "persistent",
	}
	sanitizeCodexClientReasoningMetadata(entry, "0.177.0")

	encodedEntry, errMarshal := json.Marshal(entry)
	if errMarshal != nil {
		t.Fatalf("marshal model metadata: %v", errMarshal)
	}
	if got, want := string(encodedEntry), `{"default_reasoning_level":"max","supported_reasoning_levels":[{"effort":"max"},{"effort":"ultra"}]}`; got != want {
		t.Fatalf("model metadata JSON = %s, want %s", got, want)
	}
}

func assertCodexNullableFieldCleared(t *testing.T, entry map[string]any, key string) {
	t.Helper()
	value, exists := entry[key]
	if !exists {
		t.Errorf("%s must be present and null so Codex can decode the catalog", key)
		return
	}
	if value != nil {
		t.Errorf("%s = %#v, want null", key, value)
	}
}

func TestCodexClientModelsResponse_DoesNotLeakResponsesLiteOrCodeModeToNonCodexRoutes_Issue6769(t *testing.T) {
	_, revision := registry.GetCodexClientModelsSnapshot()
	codexClientModelTemplatesMu.Lock()
	previousLoaded := codexClientModelTemplatesLoaded
	previousRevision := codexClientModelTemplatesRevision
	previousTemplates := codexClientModelTemplates
	previousDefault := codexClientDefaultTemplate
	previousErr := codexClientModelTemplatesErr
	codexClientModelTemplatesLoaded = false
	codexClientModelTemplatesMu.Unlock()
	t.Cleanup(func() {
		codexClientModelTemplatesMu.Lock()
		codexClientModelTemplatesLoaded = previousLoaded
		codexClientModelTemplatesRevision = previousRevision
		codexClientModelTemplates = previousTemplates
		codexClientDefaultTemplate = previousDefault
		codexClientModelTemplatesErr = previousErr
		codexClientModelTemplatesMu.Unlock()
	})

	// Simulate a post-retirement catalog where the first/default template (gpt-6.1-sol)
	// advertises code_mode_only, use_responses_lite, and supports_reasoning_effort_updates.
	snapshot := []byte(`{"models":[{
		"slug":"gpt-6.1-sol",
		"display_name":"GPT-6.1-Sol",
		"description":"Latest workhorse model.",
		"base_instructions":"Full instructions",
		"minimal_client_version":"0.153.0",
		"visibility":"list",
		"context_window":500000,
		"max_context_window":872000,
		"priority":0,
		"default_reasoning_level":"low",
		"supported_reasoning_levels":[{"effort":"low","description":"Fast"}],
		"prefer_websockets":true,
		"apply_patch_tool_type":"freeform",
		"tool_mode":"code_mode_only",
		"use_responses_lite":true,
		"supports_reasoning_effort_updates":true,
		"supports_search_tool":true,
		"service_tiers":[{"id":"priority"}],
		"upgrade":null,
		"availability_nux":{"message":"nux"}
	}]}`)
	if _, _, errLoad := loadCodexClientModelTemplatesSnapshot(snapshot, revision); errLoad != nil {
		t.Fatalf("loadCodexClientModelTemplatesSnapshot: %v", errLoad)
	}

	available := []map[string]any{
		{"id": "gpt-6.1-sol"},
		{"id": "kimi-k3"},
		{"id": "muse-wonder-1.0"},
	}
	providers := map[string][]string{
		"gpt-6.1-sol":     {"codex"},
		"kimi-k3":         {"kimi"},
		"muse-wonder-1.0": {"meta"},
	}

	resp := BuildResponseForClient(available, func(id string) []string {
		return providers[id]
	}, false, "0.163.0-alpha.10.2")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 3 {
		t.Fatalf("models = %#v, want 3 entries", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		bySlug[stringModelValue(entry, "slug")] = entry
	}

	native := bySlug["gpt-6.1-sol"]
	if native == nil {
		t.Fatal("missing gpt-6.1-sol entry")
	}
	if got := stringModelValue(native, "tool_mode"); got != "code_mode_only" {
		t.Errorf("gpt-6.1-sol tool_mode = %#v, want code_mode_only", native["tool_mode"])
	}
	if got, ok := native["use_responses_lite"].(bool); !ok || !got {
		t.Errorf("gpt-6.1-sol use_responses_lite = %#v, want true", native["use_responses_lite"])
	}
	if got, ok := native["supports_reasoning_effort_updates"].(bool); !ok || !got {
		t.Errorf("gpt-6.1-sol supports_reasoning_effort_updates = %#v, want true", native["supports_reasoning_effort_updates"])
	}

	for _, slug := range []string{"kimi-k3", "muse-wonder-1.0"} {
		entry := bySlug[slug]
		if entry == nil {
			t.Fatalf("missing %s entry", slug)
		}
		if got := stringModelValue(entry, "tool_mode"); got != "direct" {
			t.Errorf("%s tool_mode = %#v, want direct", slug, entry["tool_mode"])
		}
		if got, ok := entry["use_responses_lite"].(bool); !ok || got {
			t.Errorf("%s use_responses_lite = %#v, want false", slug, entry["use_responses_lite"])
		}
		if got, ok := entry["supports_reasoning_effort_updates"].(bool); !ok || got {
			t.Errorf("%s supports_reasoning_effort_updates = %#v, want false", slug, entry["supports_reasoning_effort_updates"])
		}
	}
}

func TestCodexClientModelsResponse_DoesNotAdvertiseImageDetailOriginalForClaudeOrNonCodexRoutes_Issue7209(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	claudeClientID := "codex-claude-image-detail-original-test"
	codexClientID := "codex-native-image-detail-original-test"
	claudeAlias := "claude-backed-astra-issue7209"
	mixedAlias := "mixed-claude-codex-astra-issue7209"

	modelRegistry.RegisterClient(claudeClientID, "claude", []*registry.ModelInfo{
		{
			ID:                       "claude-opus-5-5",
			DisplayName:              "Claude Opus 5.5",
			SupportedInputModalities: []string{"text", "image"},
		},
		{
			ID:                       "claude-sonnet-5-5",
			DisplayName:              "Claude Sonnet 5.5",
			SupportedInputModalities: []string{"text", "image"},
		},
		{
			ID:                       "claude-haiku-5-5",
			DisplayName:              "Claude Haiku 5.5",
			SupportedInputModalities: []string{"text", "image"},
		},
		{
			ID:                       "claude-fable-5-1",
			DisplayName:              "Claude Fable 5.1",
			SupportedInputModalities: []string{"text", "image"},
		},
		{
			ID:                       claudeAlias,
			MetadataModelID:          "gpt-6-astra",
			DisplayName:              "Claude Backed Astra",
			SupportedInputModalities: []string{"text", "image"},
		},
		{
			ID:                       mixedAlias,
			MetadataModelID:          "gpt-6-astra",
			DisplayName:              "Mixed Claude Codex Astra",
			SupportedInputModalities: []string{"text", "image"},
		},
	})
	modelRegistry.RegisterClient(codexClientID, "codex", []*registry.ModelInfo{
		{
			ID:              "gpt-6-astra",
			MetadataModelID: "gpt-6-astra",
			DisplayName:     "GPT 6.0 Astra",
		},
		{
			ID:              mixedAlias,
			MetadataModelID: "gpt-6-astra",
			DisplayName:     "Mixed Claude Codex Astra",
		},
	})
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(claudeClientID)
		modelRegistry.UnregisterClient(codexClientID)
	})

	available := []map[string]any{
		{"id": "gpt-6-astra"},
		{"id": "claude-opus-5-5"},
		{"id": "claude-sonnet-5-5"},
		{"id": "claude-haiku-5-5"},
		{"id": "claude-fable-5-1"},
		{"id": claudeAlias},
		{"id": mixedAlias},
	}

	resp := BuildResponseForClient(available, modelRegistry.GetModelProviders, false, "0.166.0")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != len(available) {
		t.Fatalf("models = %#v, want %d entries", resp["models"], len(available))
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		bySlug[stringModelValue(entry, "slug")] = entry
	}

	native := bySlug["gpt-6-astra"]
	if native == nil {
		t.Fatal("missing gpt-6-astra entry")
	}
	if got, ok := native["supports_image_detail_original"].(bool); !ok || !got {
		t.Errorf("gpt-6-astra supports_image_detail_original = %#v, want true", native["supports_image_detail_original"])
	}

	for _, slug := range []string{
		"claude-opus-5-5",
		"claude-sonnet-5-5",
		"claude-haiku-5-5",
		"claude-fable-5-1",
		claudeAlias,
		mixedAlias,
	} {
		entry := bySlug[slug]
		if entry == nil {
			t.Fatalf("missing %s entry", slug)
		}
		modalities, okMods := entry["input_modalities"].([]any)
		if !okMods || !hasImageModality(modalities) {
			t.Errorf("%s input_modalities = %#v, want image modality preserved", slug, entry["input_modalities"])
		}
		if got, ok := entry["supports_image_detail_original"].(bool); !ok || got {
			t.Errorf("%s supports_image_detail_original = %#v, want false", slug, entry["supports_image_detail_original"])
		}
	}
}

func TestCodexClientModelsResponse_FallbackFiltersAudioFromDefaultTemplate(t *testing.T) {
	_, revision := registry.GetCodexClientModelsSnapshot()
	codexClientModelTemplatesMu.Lock()
	previousLoaded := codexClientModelTemplatesLoaded
	previousRevision := codexClientModelTemplatesRevision
	previousTemplates := codexClientModelTemplates
	previousDefault := codexClientDefaultTemplate
	previousErr := codexClientModelTemplatesErr
	codexClientModelTemplatesLoaded = false
	codexClientModelTemplatesMu.Unlock()
	t.Cleanup(func() {
		codexClientModelTemplatesMu.Lock()
		codexClientModelTemplatesLoaded = previousLoaded
		codexClientModelTemplatesRevision = previousRevision
		codexClientModelTemplates = previousTemplates
		codexClientDefaultTemplate = previousDefault
		codexClientModelTemplatesErr = previousErr
		codexClientModelTemplatesMu.Unlock()
	})

	snapshot := []byte(`{"models":[{
		"slug":"gpt-5.5",
		"display_name":"GPT-6.2-Sol",
		"description":"Fast model.",
		"base_instructions":"Full instructions",
		"minimal_client_version":"0.166.0",
		"visibility":"list",
		"context_window":500000,
		"max_context_window":872000,
		"priority":2,
		"default_reasoning_level":"low",
		"supported_reasoning_levels":[{"effort":"low","description":"Fast"}],
		"input_modalities":["text","image","audio"],
		"supports_image_detail_original":true,
		"service_tiers":[{"id":"priority"}]
	}]}`)
	if _, _, errLoad := loadCodexClientModelTemplatesSnapshot(snapshot, revision); errLoad != nil {
		t.Fatalf("loadCodexClientModelTemplatesSnapshot: %v", errLoad)
	}

	// Verify with an older client version (< 0.166.0) that non-template fallback models
	// decouple minimal_client_version from the donor template and filter donor audio modality.
	resp := BuildResponseForClient([]map[string]any{
		{"id": "custom-audio-filter-model"},
	}, nil, false, "0.153.4")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 1 {
		t.Fatalf("models = %#v, want 1 entry", resp["models"])
	}

	mods, okMods := models[0]["input_modalities"].([]any)
	if !okMods || len(mods) != 2 || mods[0] != "text" || mods[1] != "image" {
		t.Fatalf("fallback input_modalities = %#v, want [text image]", models[0]["input_modalities"])
	}
	if got := stringModelValue(models[0], "minimal_client_version"); got != "0.124.0" {
		t.Fatalf("fallback minimal_client_version = %q, want 0.124.0", got)
	}
	if cmp, okCmp := compareDottedVersions(stringModelValue(models[0], "minimal_client_version"), "0.153.4"); !okCmp || cmp > 0 {
		t.Fatalf("fallback minimal_client_version = %q must remain compatible with older client 0.153.4", models[0]["minimal_client_version"])
	}
}

func TestCodexClientModelsResponse_FallbackSetsSupportedInAPIAndVisibility(t *testing.T) {
	_, revision := registry.GetCodexClientModelsSnapshot()
	codexClientModelTemplatesMu.Lock()
	previousLoaded := codexClientModelTemplatesLoaded
	previousRevision := codexClientModelTemplatesRevision
	previousTemplates := codexClientModelTemplates
	previousDefault := codexClientDefaultTemplate
	previousErr := codexClientModelTemplatesErr
	codexClientModelTemplatesLoaded = false
	codexClientModelTemplatesMu.Unlock()
	t.Cleanup(func() {
		codexClientModelTemplatesMu.Lock()
		codexClientModelTemplatesLoaded = previousLoaded
		codexClientModelTemplatesRevision = previousRevision
		codexClientModelTemplates = previousTemplates
		codexClientDefaultTemplate = previousDefault
		codexClientModelTemplatesErr = previousErr
		codexClientModelTemplatesMu.Unlock()
	})

	snapshot := []byte(`{"models":[{
		"slug":"gpt-5.5",
		"display_name":"GPT-6 Chat Thinking",
		"description":"Hidden non-API template.",
		"base_instructions":"Full instructions",
		"minimal_client_version":"0.144.0",
		"visibility":"hide",
		"supported_in_api":false,
		"context_window":272000,
		"max_context_window":272000,
		"priority":1,
		"default_reasoning_level":"medium",
		"supported_reasoning_levels":[{"effort":"medium","description":"Medium"}],
		"input_modalities":["text","image"],
		"supports_image_detail_original":true,
		"service_tiers":[]
	}]}`)
	if _, _, errLoad := loadCodexClientModelTemplatesSnapshot(snapshot, revision); errLoad != nil {
		t.Fatalf("loadCodexClientModelTemplatesSnapshot: %v", errLoad)
	}

	resp := BuildResponseForClient([]map[string]any{
		{"id": "deepseek-v4.1-flash"},
		{"id": "gpt-image-2"},
	}, nil, false, "0.171.0")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 2 {
		t.Fatalf("models = %#v, want 2 entries", resp["models"])
	}

	bySlug := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		bySlug[stringModelValue(entry, "slug")] = entry
	}

	thirdParty, okThirdParty := bySlug["deepseek-v4.1-flash"]
	if !okThirdParty {
		t.Fatalf("missing deepseek-v4.1-flash entry: %#v", bySlug)
	}
	if supported, okSupported := thirdParty["supported_in_api"].(bool); !okSupported || !supported {
		t.Errorf("deepseek-v4.1-flash supported_in_api = %#v, want true", thirdParty["supported_in_api"])
	}
	if vis := stringModelValue(thirdParty, "visibility"); vis != "list" {
		t.Errorf("deepseek-v4.1-flash visibility = %q, want list", vis)
	}

	imageModel, okImage := bySlug["gpt-image-2"]
	if !okImage {
		t.Fatalf("missing gpt-image-2 entry: %#v", bySlug)
	}
	if vis := stringModelValue(imageModel, "visibility"); vis != "hide" {
		t.Errorf("gpt-image-2 visibility = %q, want hide", vis)
	}
}

func TestCodexClientModelsResponse_NamedTemplateFiltersUnsupportedModalities(t *testing.T) {
	_, revision := registry.GetCodexClientModelsSnapshot()
	codexClientModelTemplatesMu.Lock()
	previousLoaded := codexClientModelTemplatesLoaded
	previousRevision := codexClientModelTemplatesRevision
	previousTemplates := codexClientModelTemplates
	previousDefault := codexClientDefaultTemplate
	previousErr := codexClientModelTemplatesErr
	codexClientModelTemplatesLoaded = false
	codexClientModelTemplatesMu.Unlock()
	t.Cleanup(func() {
		codexClientModelTemplatesMu.Lock()
		codexClientModelTemplatesLoaded = previousLoaded
		codexClientModelTemplatesRevision = previousRevision
		codexClientModelTemplates = previousTemplates
		codexClientDefaultTemplate = previousDefault
		codexClientModelTemplatesErr = previousErr
		codexClientModelTemplatesMu.Unlock()
	})

	snapshot := []byte(`{"models":[{
		"slug":"gpt-5.5",
		"display_name":"GPT-5.5",
		"description":"Default template.",
		"minimal_client_version":"0.124.0",
		"visibility":"list",
		"context_window":272000,
		"priority":1,
		"default_reasoning_level":"low",
		"supported_reasoning_levels":[{"effort":"low","description":"Fast"}],
		"input_modalities":["text","image"],
		"supports_image_detail_original":true
	},{
		"slug":"audio-vision-model",
		"display_name":"Audio Vision",
		"description":"Named template that lists audio.",
		"minimal_client_version":"0.124.0",
		"visibility":"list",
		"context_window":272000,
		"priority":2,
		"default_reasoning_level":"low",
		"supported_reasoning_levels":[{"effort":"low","description":"Fast"}],
		"input_modalities":["text","image","audio"],
		"supports_image_detail_original":true
	},{
		"slug":"audio-text-model",
		"display_name":"Audio Text",
		"description":"Named template that lists audio without image.",
		"minimal_client_version":"0.124.0",
		"visibility":"list",
		"context_window":272000,
		"priority":3,
		"default_reasoning_level":"low",
		"supported_reasoning_levels":[{"effort":"low","description":"Fast"}],
		"input_modalities":["text","audio"],
		"supports_image_detail_original":true
	},{
		"slug":"audio-only-model",
		"display_name":"Audio Only",
		"description":"Named template that lists only unsupported modalities.",
		"minimal_client_version":"0.124.0",
		"visibility":"list",
		"context_window":272000,
		"priority":4,
		"default_reasoning_level":"low",
		"supported_reasoning_levels":[{"effort":"low","description":"Fast"}],
		"input_modalities":["audio"],
		"supports_image_detail_original":true
	}]}`)
	if _, _, errLoad := loadCodexClientModelTemplatesSnapshot(snapshot, revision); errLoad != nil {
		t.Fatalf("loadCodexClientModelTemplatesSnapshot: %v", errLoad)
	}

	resp := BuildResponseForClient([]map[string]any{
		{"id": "audio-vision-model"},
		{"id": "audio-text-model"},
		{"id": "audio-only-model"},
	}, func(string) []string { return []string{"codex"} }, false, "0.167.1")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 3 {
		t.Fatalf("models = %#v, want 3 entries", resp["models"])
	}
	bySlug := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		bySlug[stringModelValue(entry, "slug")] = entry
	}

	vision := bySlug["audio-vision-model"]
	mods, okMods := vision["input_modalities"].([]any)
	if !okMods || len(mods) != 2 || mods[0] != "text" || mods[1] != "image" {
		t.Fatalf("audio-vision-model input_modalities = %#v, want [text image]", vision["input_modalities"])
	}
	if vision["supports_image_detail_original"] != true {
		t.Fatalf("audio-vision-model supports_image_detail_original = %#v, want true", vision["supports_image_detail_original"])
	}

	textOnly := bySlug["audio-text-model"]
	mods, okMods = textOnly["input_modalities"].([]any)
	if !okMods || len(mods) != 1 || mods[0] != "text" {
		t.Fatalf("audio-text-model input_modalities = %#v, want [text]", textOnly["input_modalities"])
	}
	if _, present := textOnly["supports_image_detail_original"]; present {
		t.Fatalf("audio-text-model supports_image_detail_original = %#v, want absent", textOnly["supports_image_detail_original"])
	}

	audioOnly := bySlug["audio-only-model"]
	mods, okMods = audioOnly["input_modalities"].([]any)
	if !okMods || len(mods) != 0 {
		t.Fatalf("audio-only-model input_modalities = %#v, want []", audioOnly["input_modalities"])
	}
	if _, present := audioOnly["supports_image_detail_original"]; present {
		t.Fatalf("audio-only-model supports_image_detail_original = %#v, want absent", audioOnly["supports_image_detail_original"])
	}
}

func TestCodexClientModelsResponse_EmbeddedGPT62SolAndGPT55OmitAudio(t *testing.T) {
	resp := BuildResponseForClient([]map[string]any{
		{"id": "gpt-6.2-sol"},
		{"id": "gpt-5.5"},
	}, func(string) []string { return []string{"codex"} }, false, "0.167.1")
	models, ok := resp["models"].([]map[string]any)
	if !ok || len(models) != 2 {
		t.Fatalf("models = %#v, want 2 entries", resp["models"])
	}
	bySlug := make(map[string]map[string]any, len(models))
	for _, entry := range models {
		bySlug[stringModelValue(entry, "slug")] = entry
	}
	for _, slug := range []string{"gpt-6.2-sol", "gpt-5.5"} {
		entry, exists := bySlug[slug]
		if !exists {
			t.Fatalf("missing %s entry", slug)
		}
		mods, okMods := entry["input_modalities"].([]any)
		if !okMods || len(mods) != 2 || mods[0] != "text" || mods[1] != "image" {
			t.Fatalf("%s input_modalities = %#v, want [text image]", slug, entry["input_modalities"])
		}
		if entry["supports_image_detail_original"] != true {
			t.Fatalf("%s supports_image_detail_original = %#v, want true", slug, entry["supports_image_detail_original"])
		}
	}
}

func TestCodexClientModelsResponse_InputModalitiesControlledByModelsJSON(t *testing.T) {
	assertModalities := func(t *testing.T, entry map[string]any, want ...string) {
		t.Helper()
		mods, okMods := entry["input_modalities"].([]any)
		if !okMods || len(mods) != len(want) {
			t.Fatalf("slug %q input_modalities = %#v, want %v", stringModelValue(entry, "slug"), entry["input_modalities"], want)
		}
		for i, wantMod := range want {
			if got, _ := mods[i].(string); got != wantMod {
				t.Fatalf("slug %q input_modalities[%d] = %q, want %q", stringModelValue(entry, "slug"), i, got, wantMod)
			}
		}
	}

	t.Run("embedded models.json enables audio for gpt-6.3-astra and gemini while keeping gpt-6.2-sol text+image", func(t *testing.T) {
		for _, providersFn := range []ProvidersForModelFunc{
			nil,
			func(id string) []string {
				if id == "gemini-2.5-pro" {
					return []string{"gemini"}
				}
				return []string{"codex"}
			},
		} {
			resp := BuildResponseForClient([]map[string]any{
				{"id": "gpt-6.3-astra"},
				{"id": "gpt-6.2-sol"},
				{"id": "gemini-2.5-pro"},
			}, providersFn, false, "0.177.4")
			models, ok := resp["models"].([]map[string]any)
			if !ok || len(models) != 3 {
				t.Fatalf("models = %#v, want 3 entries", resp["models"])
			}
			bySlug := make(map[string]map[string]any, len(models))
			for _, entry := range models {
				bySlug[stringModelValue(entry, "slug")] = entry
			}

			astra := bySlug["gpt-6.3-astra"]
			assertModalities(t, astra, "text", "image", "audio")
			if astra["supports_image_detail_original"] != true {
				t.Fatalf("gpt-6.3-astra supports_image_detail_original = %#v, want true", astra["supports_image_detail_original"])
			}

			sol := bySlug["gpt-6.2-sol"]
			assertModalities(t, sol, "text", "image")
			if sol["supports_image_detail_original"] != true {
				t.Fatalf("gpt-6.2-sol supports_image_detail_original = %#v, want true", sol["supports_image_detail_original"])
			}

			gemini := bySlug["gemini-2.5-pro"]
			assertModalities(t, gemini, "text", "image", "audio")
			if got, okBool := gemini["supports_image_detail_original"].(bool); !okBool || got {
				t.Fatalf("gemini-2.5-pro supports_image_detail_original = %#v, want false", gemini["supports_image_detail_original"])
			}
		}
	})

	t.Run("registered codex model modalities override template both ways", func(t *testing.T) {
		modelRegistry := registry.GetGlobalRegistry()
		clientID := "codex-modalities-override-test"
		modelRegistry.RegisterClient(clientID, "codex", []*registry.ModelInfo{
			{
				ID:                       "gpt-6.3-astra",
				SupportedInputModalities: []string{"text", "image"},
			},
			{
				ID:                       "gpt-6.2-sol",
				SupportedInputModalities: []string{"text", "image", "audio"},
			},
		})
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(clientID)
		})

		resp := BuildResponseForClient([]map[string]any{
			{"id": "gpt-6.3-astra"},
			{"id": "gpt-6.2-sol"},
		}, modelRegistry.GetModelProviders, false, "0.177.4")
		models := resp["models"].([]map[string]any)
		bySlug := make(map[string]map[string]any, len(models))
		for _, entry := range models {
			bySlug[stringModelValue(entry, "slug")] = entry
		}

		assertModalities(t, bySlug["gpt-6.3-astra"], "text", "image")
		assertModalities(t, bySlug["gpt-6.2-sol"], "text", "image", "audio")
	})

	t.Run("mixed codex and non-codex routes intersect modalities and avoid audio leak", func(t *testing.T) {
		modelRegistry := registry.GetGlobalRegistry()
		codexClient := "codex-audio-mixed-codex"
		copilotClient := "codex-audio-mixed-copilot"
		compatClient := "codex-audio-mixed-compat"
		aliasNoMods := "gpt-6.3-astra"

		modelRegistry.RegisterClient(codexClient, "codex", []*registry.ModelInfo{
			{
				ID:                       aliasNoMods,
				SupportedInputModalities: []string{"text", "image", "audio"},
			},
		})
		modelRegistry.RegisterClient(copilotClient, "copilot", []*registry.ModelInfo{
			{
				ID:                       aliasNoMods,
				SupportedInputModalities: []string{"text", "image"},
			},
		})
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(codexClient)
			modelRegistry.UnregisterClient(copilotClient)
		})

		resp := BuildResponseForClient([]map[string]any{{"id": aliasNoMods}}, modelRegistry.GetModelProviders, false, "0.177.4")
		entry := resp["models"].([]map[string]any)[0]
		assertModalities(t, entry, "text", "image")
		if got, okBool := entry["supports_image_detail_original"].(bool); !okBool || got {
			t.Fatalf("mixed route supports_image_detail_original = %#v, want false", entry["supports_image_detail_original"])
		}

		modelRegistry.UnregisterClient(copilotClient)
		modelRegistry.RegisterClient(compatClient, "openai-compatibility", []*registry.ModelInfo{
			{ID: aliasNoMods},
		})
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(compatClient)
		})

		respCompat := BuildResponseForClient([]map[string]any{{"id": aliasNoMods}}, modelRegistry.GetModelProviders, false, "0.177.4")
		entryCompat := respCompat["models"].([]map[string]any)[0]
		assertModalities(t, entryCompat, "text", "image")
	})

	t.Run("model payload supportedInputModalities controls Home catalog entries", func(t *testing.T) {
		resp := BuildResponseForClient([]map[string]any{
			{"id": "gpt-6.3-astra", "supportedInputModalities": []string{"text", "image"}},
			{"id": "gpt-6.2-sol", "supportedInputModalities": []string{"text", "image", "audio"}},
		}, nil, false, "0.177.4")
		models := resp["models"].([]map[string]any)
		bySlug := make(map[string]map[string]any, len(models))
		for _, entry := range models {
			bySlug[stringModelValue(entry, "slug")] = entry
		}

		assertModalities(t, bySlug["gpt-6.3-astra"], "text", "image")
		assertModalities(t, bySlug["gpt-6.2-sol"], "text", "image", "audio")
	})

	t.Run("undeclared codex template route constrains mixed compat audio", func(t *testing.T) {
		modelRegistry := registry.GetGlobalRegistry()
		codexClient := "codex-undeclared-gpt55"
		compatClient := "compat-audio-gpt55"
		modelRegistry.RegisterClient(codexClient, "codex", []*registry.ModelInfo{
			{ID: "gpt-5.5"},
		})
		modelRegistry.RegisterClient(compatClient, "openai-compatibility", []*registry.ModelInfo{
			{
				ID:                       "gpt-5.5",
				ExplicitInputModalities:  true,
				SupportedInputModalities: []string{"text", "image", "audio"},
			},
		})
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(codexClient)
			modelRegistry.UnregisterClient(compatClient)
		})

		resp := BuildResponseForClient([]map[string]any{{"id": "gpt-5.5"}}, modelRegistry.GetModelProviders, false, "0.177.4")
		entry := resp["models"].([]map[string]any)[0]
		assertModalities(t, entry, "text", "image")
	})

	t.Run("mixed alias uses per-route metadata ID regardless of registration order", func(t *testing.T) {
		for _, tt := range []struct {
			name       string
			codexFirst bool
		}{
			{name: "codex_first", codexFirst: true},
			{name: "compat_first", codexFirst: false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				modelRegistry := registry.GetGlobalRegistry()
				aliasID := "mixed-meta-order-alias-" + tt.name
				codexClient := "codex-meta-order-" + tt.name
				compatClient := "compat-meta-order-" + tt.name

				regCodex := func() {
					modelRegistry.RegisterClient(codexClient, "codex", []*registry.ModelInfo{
						{ID: aliasID, MetadataModelID: "gpt-6.2-sol"},
					})
				}
				regCompat := func() {
					modelRegistry.RegisterClient(compatClient, "openai-compatibility", []*registry.ModelInfo{
						{
							ID:                       aliasID,
							MetadataModelID:          "gpt-6.3-astra",
							ExplicitInputModalities:  true,
							SupportedInputModalities: []string{"text", "image", "audio"},
						},
					})
				}

				if tt.codexFirst {
					regCodex()
					regCompat()
				} else {
					regCompat()
					regCodex()
				}
				t.Cleanup(func() {
					modelRegistry.UnregisterClient(codexClient)
					modelRegistry.UnregisterClient(compatClient)
				})

				resp := BuildResponseForClient([]map[string]any{{"id": aliasID}}, modelRegistry.GetModelProviders, false, "0.177.4")
				entry := resp["models"].([]map[string]any)[0]
				assertModalities(t, entry, "text", "image")
			})
		}
	})

	t.Run("dynamic non-template registration without modalities falls back to channel models.json", func(t *testing.T) {
		modelRegistry := registry.GetGlobalRegistry()
		clientID := "gemini-apikey-dynamic-no-mods"
		modelRegistry.RegisterClient(clientID, "gemini", []*registry.ModelInfo{
			{
				ID:              "gemini-2.5-pro",
				MetadataModelID: "gemini-2.5-pro",
			},
		})
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(clientID)
		})

		resp := BuildResponseForClient([]map[string]any{{"id": "gemini-2.5-pro"}}, modelRegistry.GetModelProviders, false, "0.177.4")
		entry := resp["models"].([]map[string]any)[0]
		assertModalities(t, entry, "text", "image", "audio")
	})

	t.Run("codex route without MetadataModelID never borrows another route metadataID", func(t *testing.T) {
		for _, tt := range []struct {
			name       string
			codexFirst bool
		}{
			{name: "codex_first", codexFirst: true},
			{name: "compat_first", codexFirst: false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				modelRegistry := registry.GetGlobalRegistry()
				codexClient := "codex-no-meta-" + tt.name
				compatClient := "compat-astra-meta-" + tt.name

				regCodex := func() {
					modelRegistry.RegisterClient(codexClient, "codex", []*registry.ModelInfo{
						{ID: "gpt-5.5"},
					})
				}
				regCompat := func() {
					modelRegistry.RegisterClient(compatClient, "openai-compatibility", []*registry.ModelInfo{
						{
							ID:                       "gpt-5.5",
							MetadataModelID:          "gpt-6.3-astra",
							ExplicitInputModalities:  true,
							SupportedInputModalities: []string{"text", "image", "audio"},
						},
					})
				}

				if tt.codexFirst {
					regCodex()
					regCompat()
				} else {
					regCompat()
					regCodex()
				}
				t.Cleanup(func() {
					modelRegistry.UnregisterClient(codexClient)
					modelRegistry.UnregisterClient(compatClient)
				})

				resp := BuildResponseForClient([]map[string]any{{"id": "gpt-5.5"}}, modelRegistry.GetModelProviders, false, "0.177.4")
				entry := resp["models"].([]map[string]any)[0]
				assertModalities(t, entry, "text", "image")
			})
		}
	})

	t.Run("static provider lookup stays channel-scoped without dynamic registration", func(t *testing.T) {
		resp := BuildResponseForClient(
			[]map[string]any{{"id": "gpt-6.3-astra"}},
			func(string) []string { return []string{"codex", "copilot"} },
			false,
			"0.177.4",
		)
		entry := resp["models"].([]map[string]any)[0]
		assertModalities(t, entry, "text", "image")
	})

	t.Run("non-template empty fallback baseline still constrains undeclared providers", func(t *testing.T) {
		modelRegistry := registry.GetGlobalRegistry()
		audioClient := "non-template-empty-base-audio"
		undeclaredClient := "non-template-empty-base-undeclared"
		modelID := "custom-non-template-empty-base"

		modelRegistry.RegisterClient(audioClient, "openai-compatibility", []*registry.ModelInfo{
			{
				ID:                       modelID,
				ExplicitInputModalities:  true,
				SupportedInputModalities: []string{"text", "image", "audio"},
			},
		})
		modelRegistry.RegisterClient(undeclaredClient, "custom-undeclared-provider", []*registry.ModelInfo{
			{ID: modelID},
		})
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(audioClient)
			modelRegistry.UnregisterClient(undeclaredClient)
		})

		resolved, okResolved := resolveNonTemplateInputModalities(modelID, nil, modelRegistry.GetModelProviders, nil)
		if !okResolved || len(resolved) != 0 {
			t.Fatalf("resolveNonTemplateInputModalities = (%#v, %v), want ([], true)", resolved, okResolved)
		}
	})
}

package registry

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
)

func TestCodexConfigurationUpdateCapability(t *testing.T) {
	// Counterexample: present in every tier without support_configuration_update.
	const incapableModelID = "gpt-5.6-luna"
	for _, tier := range []struct {
		name    string
		models  func() []*ModelInfo
		capable []string
	}{
		{name: "free", models: GetCodexFreeModels, capable: []string{"gpt-6-luna"}},
		{name: "team", models: GetCodexTeamModels, capable: []string{"gpt-6-astra", "gpt-6-sol", "gpt-6-luna"}},
		{name: "plus", models: GetCodexPlusModels, capable: []string{"gpt-6-astra", "gpt-6-sol", "gpt-6-luna"}},
		{name: "pro", models: GetCodexProModels, capable: []string{"gpt-6-astra", "gpt-6-sol", "gpt-6-luna"}},
	} {
		t.Run(tier.name, func(t *testing.T) {
			byID := make(map[string]*ModelInfo)
			for _, info := range tier.models() {
				if info != nil {
					byID[info.ID] = info
				}
			}
			for _, id := range append([]string{incapableModelID}, tier.capable...) {
				info := byID[id]
				if info == nil {
					t.Errorf("%s is missing", id)
					continue
				}
				want := id != incapableModelID
				if info.SupportConfigurationUpdate != want {
					t.Errorf("%s configuration_update = %v, want %v", id, info.SupportConfigurationUpdate, want)
				}
				if cloned := cloneModelInfo(info); cloned.SupportConfigurationUpdate != want {
					t.Errorf("%s clone configuration_update = %v, want %v", id, cloned.SupportConfigurationUpdate, want)
				}
				raw, errMarshal := json.Marshal(info)
				if errMarshal != nil {
					t.Fatal(errMarshal)
				}
				if strings.Contains(string(raw), "support_configuration_update") || strings.Contains(string(raw), "SupportConfigurationUpdate") {
					t.Errorf("%s exposed configuration_update capability: %s", id, raw)
				}
			}
		})
	}

	for _, tt := range []struct {
		name string
		raw  string
		want bool
	}{
		{name: "true", raw: `{"id":"test","support_configuration_update":true}`, want: true},
		{name: "false", raw: `{"id":"test","support_configuration_update":false}`},
		{name: "absent", raw: `{"id":"test"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info := ModelInfo{SupportConfigurationUpdate: true}
			if errUnmarshal := json.Unmarshal([]byte(tt.raw), &info); errUnmarshal != nil {
				t.Fatal(errUnmarshal)
			}
			if info.SupportConfigurationUpdate != tt.want {
				t.Errorf("capability = %v, want %v", info.SupportConfigurationUpdate, tt.want)
			}
		})
	}
}

func TestModelTableDecisionsDeclaration(t *testing.T) {
	model := LookupStaticModelInfoByChannel("gpt-6-luna-decisions", "copilot")
	if model == nil || !model.SupportsDecisions {
		t.Fatal("missing Decisions declaration in the Copilot model table")
	}
	raw, err := json.Marshal(model)
	if err != nil || strings.Contains(string(raw), "supports_decisions") {
		t.Fatalf("ordinary model serialization: %s, %v", raw, err)
	}
	before := *model
	before.SupportsDecisions = false
	if !modelSectionChanged([]*ModelInfo{&before}, []*ModelInfo{model}) {
		t.Fatal("catalog refresh ignored the Decisions declaration")
	}
}

func TestGetStaticModelDefinitionsByChannelSupportsGeminiInteractions(t *testing.T) {
	models := GetStaticModelDefinitionsByChannel("gemini-interactions")
	if len(models) == 0 {
		t.Fatal("GetStaticModelDefinitionsByChannel(gemini-interactions) returned no models")
	}
}

func TestGetStaticModelDefinitionsByChannelSupportsKimiAndKimiAI(t *testing.T) {
	for _, channel := range []string{"kimi", "kimi-ai", "kimi.ai", "kimi.com"} {
		models := GetStaticModelDefinitionsByChannel(channel)
		if len(models) == 0 {
			t.Fatalf("GetStaticModelDefinitionsByChannel(%s) returned no models", channel)
		}
	}
}

func TestModelOverrideHeadersFromEmbeddedModels(t *testing.T) {
	const wantUA = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"
	got := ModelOverrideHeaders("gpt-5.6-luna")
	if got == nil {
		t.Fatal("ModelOverrideHeaders(gpt-5.6-luna) = nil, want headers")
	}
	if got["user-agent"] != wantUA {
		t.Fatalf("user-agent = %q, want %q", got["user-agent"], wantUA)
	}
	if got := ModelOverrideHeaders("gpt-5.4"); got != nil {
		t.Fatalf("ModelOverrideHeaders(gpt-5.4) = %#v, want nil", got)
	}
}

func TestGeminiVertexModelsUseFlashLiteReleaseID(t *testing.T) {
	const releaseID = "gemini-3.1-flash-lite"
	const previewID = releaseID + "-preview"

	for _, model := range GetGeminiVertexModels() {
		if model == nil {
			continue
		}
		if model.ID == previewID {
			t.Fatalf("Vertex model ID = %q, want release ID %q", model.ID, releaseID)
		}
		if model.ID == releaseID {
			return
		}
	}

	t.Fatalf("Vertex models do not contain %q", releaseID)
}

func TestWithXAIBuiltinsIncludesImage20(t *testing.T) {
	models := WithXAIBuiltins(nil)
	for _, model := range models {
		if model != nil && model.ID == xaiBuiltinImage20ModelID {
			if model.Created != 1786060800 {
				t.Fatalf("created = %d, want 1786060800 (2026-08-07)", model.Created)
			}
			return
		}
	}
	t.Fatalf("expected xAI builtin model %s", xaiBuiltinImage20ModelID)
}

func TestWithXAIBuiltinsIncludesSpeechModels(t *testing.T) {
	models := WithXAIBuiltins(nil)
	found := map[string]*ModelInfo{}
	for _, model := range models {
		if model == nil {
			continue
		}
		if model.ID == xaiBuiltinSpeechModelID || model.ID == xaiBuiltinSpeechVoiceModelID {
			found[model.ID] = model
		}
	}
	for _, id := range []string{xaiBuiltinSpeechModelID, xaiBuiltinSpeechVoiceModelID} {
		model := found[id]
		if model == nil {
			t.Fatalf("expected xAI builtin model %s", id)
		}
		if model.OwnedBy != "xai" || model.Type != "xai" {
			t.Fatalf("%s owned_by/type = %s/%s, want xai/xai", id, model.OwnedBy, model.Type)
		}
	}
}

func TestWithXAIBuiltinsIncludesVideo15GAAndPreviewAlias(t *testing.T) {
	models := WithXAIBuiltins(nil)
	foundGA := false
	foundPreviewAlias := false

	for _, model := range models {
		if model == nil {
			continue
		}
		if model.ID == xaiBuiltinVideo15ModelID {
			foundGA = true
		}
		if model.ID == xaiBuiltinVideo15PreviewID {
			foundPreviewAlias = true
		}
	}

	if !foundGA {
		t.Fatalf("expected xAI builtin model %s", xaiBuiltinVideo15ModelID)
	}
	if !foundPreviewAlias {
		t.Fatalf("expected xAI builtin compatibility alias %s", xaiBuiltinVideo15PreviewID)
	}
}

func TestGetXAIModelsPreservesVideo15LiteAfterCatalogRefresh(t *testing.T) {
	const liteID = "grok-imagine-video-1.5-lite"
	original := getModels()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})

	refreshed := *original
	remoteModel := &ModelInfo{ID: "refreshed-xai-model", OwnedBy: "xai", Type: "xai", DisplayName: "Refreshed model"}
	refreshed.XAI = []*ModelInfo{remoteModel}
	payload, err := json.Marshal(&refreshed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishCatalogBytes(payload); err != nil {
		t.Fatalf("publish catalog without Lite: %v", err)
	}

	models := GetXAIModels()
	foundLite, foundRemote := false, false
	for _, model := range models {
		if model.ID == liteID {
			foundLite = true
			if model.OwnedBy != "xai" || model.Type != "xai" ||
				!reflect.DeepEqual(model.SupportedInputModalities, []string{"text", "image"}) ||
				!reflect.DeepEqual(model.SupportedOutputModalities, []string{"video"}) {
				t.Fatalf("Lite lost xAI video capabilities after catalog refresh: %#v", model)
			}
		}
		if model.ID == remoteModel.ID {
			foundRemote = true
			if !reflect.DeepEqual(model, remoteModel) {
				t.Fatalf("refreshed model = %#v, want %#v", model, remoteModel)
			}
		}
	}
	if !foundLite || !foundRemote {
		t.Fatalf("catalog lost Lite or refreshed model: Lite=%v, refreshed=%v", foundLite, foundRemote)
	}

	const clientID = "test-xai-lite-catalog-refresh"
	registryRef := GetGlobalRegistry()
	registryRef.RegisterClient(clientID, "xai", models)
	t.Cleanup(func() { registryRef.UnregisterClient(clientID) })
	if !registryRef.ClientSupportsModel(clientID, liteID) {
		t.Fatal("xAI credential registration lost Lite support after catalog refresh")
	}
	if providers := registryRef.GetModelProviders(liteID); !reflect.DeepEqual(providers, []string{"xai"}) {
		t.Fatalf("Lite providers = %v, want [xai]", providers)
	}
}

func TestWithXAIBuiltinsReplacesVideo15LiteWithoutMutatingCatalog(t *testing.T) {
	const liteID = "grok-imagine-video-1.5-lite"
	stale := &ModelInfo{ID: liteID, DisplayName: "Stale Lite", SupportedInputModalities: []string{"text"}}
	duplicate := &ModelInfo{ID: " GROK-IMAGINE-VIDEO-1.5-LITE ", DisplayName: "Duplicate Lite"}
	custom := &ModelInfo{ID: "custom-xai-model", DisplayName: "Custom model"}
	input := []*ModelInfo{stale, custom, duplicate}
	for range 2 {
		models := WithXAIBuiltins(input)
		liteCount := 0
		foundCustom := false
		for _, model := range models {
			if strings.EqualFold(strings.TrimSpace(model.ID), liteID) {
				liteCount++
				if model.ID != liteID || model.DisplayName != "Grok Imagine Video 1.5 Lite" ||
					!reflect.DeepEqual(model.SupportedInputModalities, []string{"text", "image"}) {
					t.Fatalf("Lite builtin did not replace stale metadata: %#v", model)
				}
				model.SupportedInputModalities[0] = "mutated"
			}
			if model.ID == custom.ID {
				foundCustom = reflect.DeepEqual(model, custom)
			}
		}
		if liteCount != 1 || !foundCustom {
			t.Fatalf("Lite count = %d, custom preserved = %v, want 1 and true", liteCount, foundCustom)
		}
	}
	if input[0] != stale || input[1] != custom || input[2] != duplicate ||
		stale.DisplayName != "Stale Lite" || !reflect.DeepEqual(stale.SupportedInputModalities, []string{"text"}) ||
		duplicate.ID != " GROK-IMAGINE-VIDEO-1.5-LITE " || duplicate.DisplayName != "Duplicate Lite" {
		t.Fatal("builtin merge mutated the input catalog")
	}
}

func TestAntigravityWebSearchModelForRequiresRequestedModelCapability(t *testing.T) {
	registryRef := GetGlobalRegistry()
	registryRef.RegisterClient("test-antigravity-websearch-route", "antigravity", []*ModelInfo{
		{ID: "gemini-route-test"},
		{ID: "gemini-web-search-test", SupportsWebSearch: true},
	})
	registryRef.RegisterClient("test-gemini-websearch-route", "gemini", []*ModelInfo{
		{ID: "gemini-cross-provider-route"},
		{ID: "gemini-cross-provider-search", SupportsWebSearch: true},
	})
	t.Cleanup(func() {
		registryRef.UnregisterClient("test-antigravity-websearch-route")
		registryRef.UnregisterClient("test-gemini-websearch-route")
	})

	if got := AntigravityWebSearchModelFor("gemini-route-test"); got != "" {
		t.Fatalf("route model without web search support should not get fallback model, got %q", got)
	}
	if got := AntigravityWebSearchModelFor("gemini-route-test(high)"); got != "" {
		t.Fatalf("suffix route model without web search support should not get fallback model, got %q", got)
	}
	if got := AntigravityWebSearchModelFor("gemini-web-search-test"); got != "gemini-web-search-test" {
		t.Fatalf("AntigravityWebSearchModelFor capable model = %q, want itself", got)
	}
	if got := AntigravityWebSearchModelFor("gemini-cross-provider-route"); got != "" {
		t.Fatalf("cross-provider model should not get Antigravity web search model, got %q", got)
	}
	if got := AntigravityWebSearchModelFor("unknown-model"); got != "" {
		t.Fatalf("unknown model should not get Antigravity web search model, got %q", got)
	}
}

func TestAntigravityStaticThinkingVariantSupportsWebSearch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		group   string
		modelID string
		levels  []string
		want    bool
	}{
		{name: "neon low inherits from neon xhigh", group: "gemini-4-neon", modelID: "gemini-4-neon-low", levels: []string{"low", "medium", "high", "xhigh"}, want: true},
		{name: "neon high inherits without xhigh listed", group: "gemini-4-neon", modelID: "gemini-4-neon-high", levels: []string{"low", "high"}, want: true},
		{name: "hydrogen low inherits from hydrogen xhigh", group: "gemini-4-hydrogen", modelID: "gemini-4-hydrogen-low", want: true},
		{name: "carbon medium inherits from carbon high", group: "gemini-4-carbon", modelID: "gemini-4-carbon-medium", want: true},
		{name: "argon low inherits from argon high", group: "gemini-4-argon", modelID: "gemini-4-argon-low", want: true},
		{name: "flash 3.8 low inherits from flash 3.8 high", group: "gemini-3.8-flash", modelID: "gemini-3.8-flash-low", want: true},
		{name: "claude opus 5.5 low does not inherit", group: "claude-opus-5-5", modelID: "claude-opus-5-5-low", want: false},
		{name: "claude sonnet 5.5 low does not inherit", group: "claude-sonnet-5-5", modelID: "claude-sonnet-5-5-low", want: false},
		{name: "synthetic group does not inherit", group: "gemini-review", modelID: "gemini-review-low", want: false},
		{name: "non-thinking image and lite suffixes do not match unrelated group", group: "gemini-3.1-flash", modelID: "gemini-3.1-flash-low", levels: []string{"low", "high"}, want: false},
		{name: "empty group returns false", group: "", modelID: "gemini-4-neon-high", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AntigravityStaticThinkingVariantSupportsWebSearch(tc.group, tc.modelID, tc.levels...); got != tc.want {
				t.Fatalf("AntigravityStaticThinkingVariantSupportsWebSearch(%q, %q, %v) = %v, want %v", tc.group, tc.modelID, tc.levels, got, tc.want)
			}
		})
	}

	disabled := false
	enabled := true
	customCatalog := []*ModelInfo{
		{ID: "gemini-custom-xhigh", SupportsWebSearch: true, NativeCapabilities: &NativeCapabilities{WebSearch: &enabled}},
		{ID: "gemini-custom-low", NativeCapabilities: &NativeCapabilities{WebSearch: &disabled}},
	}
	if antigravityStaticThinkingVariantSupportsWebSearch(customCatalog, "gemini-custom", "gemini-custom-low") {
		t.Fatal("explicit static web_search=false on target variant should veto group inheritance")
	}
	if !antigravityStaticThinkingVariantSupportsWebSearch(customCatalog, "gemini-custom", "gemini-custom-high") {
		t.Fatal("sibling variant without explicit veto should inherit group web search")
	}
	reversedCatalog := []*ModelInfo{customCatalog[1], customCatalog[0]}
	if antigravityStaticThinkingVariantSupportsWebSearch(reversedCatalog, "gemini-custom", "gemini-custom-low") {
		t.Fatal("explicit static web_search=false veto must be order-independent")
	}
	customLevelCatalog := []*ModelInfo{
		{ID: "gemini-custom-ultra-turbo", SupportsWebSearch: true},
	}
	if antigravityStaticThinkingVariantSupportsWebSearch(customLevelCatalog, "gemini-custom", "gemini-custom-low") {
		t.Fatal("non-canonical suffix without matching memberLevels should not match group")
	}
	if !antigravityStaticThinkingVariantSupportsWebSearch(customLevelCatalog, "gemini-custom", "gemini-custom-low", "ultra-turbo", "low") {
		t.Fatal("declared custom memberLevel should allow group inheritance")
	}

	for _, tc := range []struct {
		modelID string
		want    bool
	}{
		{"gemini-4-neon-high", true},
		{"gemini-4-neon-low", true},
		{"gemini-4-neon-high(high)", true},
		{"gemini-4-hydrogen-medium", true},
		{"gemini-4-neon-extra_high", false},
		{"gemini-4-neon-thinking_level_high", false},
		{"claude-opus-5-5-low", false},
		{"gemini-3.1-flash-low", false},
		{"gemini-3.1-flash-lite", false},
		{"gemini-review-low", false},
	} {
		if got := AntigravityStaticCatalogVariantSupportsWebSearch(tc.modelID); got != tc.want {
			t.Fatalf("AntigravityStaticCatalogVariantSupportsWebSearch(%q) = %v, want %v", tc.modelID, got, tc.want)
		}
	}

	for _, tc := range []struct {
		modelID string
		want    bool
	}{
		{"gemini-4-carbon-high", true},
		{"gemini-4-hydrogen-high", true},
		{"gemini-3.5-flash-lite", true},
		{"gemini-4-neon-extra_high", false},
		{"claude-opus-5-5-high", false},
		{"claude-opus-5-5-low", false},
		{"gemini-review-low", false},
	} {
		if got := AntigravityStaticModelOrVariantSupportsWebSearch(tc.modelID); got != tc.want {
			t.Fatalf("AntigravityStaticModelOrVariantSupportsWebSearch(%q) = %v, want %v", tc.modelID, got, tc.want)
		}
	}
	if antigravityStaticModelOrVariantSupportsWebSearch(customCatalog, "gemini-custom-low") {
		t.Fatal("explicit static web_search=false should stay false in AntigravityStaticModelOrVariantSupportsWebSearch")
	}
}

func TestValidateModelsCatalog_Meta(t *testing.T) {
	valid := &staticModelsJSON{
		Meta: []*ModelInfo{
			{ID: "muse-spark-1.3"},
		},
	}
	if err := validateModelsCatalog(valid); err != nil {
		t.Fatalf("expected valid Meta catalog to pass, got: %v", err)
	}

	withNull := &staticModelsJSON{
		Meta: []*ModelInfo{nil},
	}
	if err := validateModelsCatalog(withNull); err == nil {
		t.Fatal("expected error for Meta section with null model, got nil")
	}

	withEmptyID := &staticModelsJSON{
		Meta: []*ModelInfo{{ID: " "}},
	}
	if err := validateModelsCatalog(withEmptyID); err == nil {
		t.Fatal("expected error for Meta section with empty model id, got nil")
	}

	withDuplicate := &staticModelsJSON{
		Meta: []*ModelInfo{
			{ID: "muse-spark-1.3"},
			{ID: "muse-spark-1.3"},
		},
	}
	if err := validateModelsCatalog(withDuplicate); err == nil {
		t.Fatal("expected error for Meta section with duplicate model id, got nil")
	}
}

func TestWithCodexBuiltinsIncludesImage25And26Models(t *testing.T) {
	models := WithCodexBuiltins(nil)
	expectedModels := map[string]string{
		"gpt-image-2.5-flare":    "GPT Image 2.5 Flare",
		"gpt-image-2.5-sunburst": "GPT Image 2.5 Sunburst",
		"gpt-image-2.5":          "GPT Image 2.5",
		"gpt-image-2.6-flare":    "GPT Image 2.6 Flare",
		"gpt-image-2.6-sunburst": "GPT Image 2.6 Sunburst",
		"gpt-image-2.6":          "GPT Image 2.6",
	}

	found := make(map[string]*ModelInfo)
	for _, model := range models {
		if model != nil {
			if _, ok := expectedModels[model.ID]; ok {
				found[model.ID] = model
			}
		}
	}

	for id, wantDisplayName := range expectedModels {
		model, ok := found[id]
		if !ok {
			t.Fatalf("expected builtin model %s in WithCodexBuiltins", id)
		}
		if model.DisplayName != wantDisplayName {
			t.Errorf("model %s DisplayName = %q, want %q", id, model.DisplayName, wantDisplayName)
		}
		if model.Object != "model" {
			t.Errorf("model %s Object = %q, want model", id, model.Object)
		}
		if model.OwnedBy != "openai" {
			t.Errorf("model %s OwnedBy = %q, want openai", id, model.OwnedBy)
		}
		if model.Type != "openai" {
			t.Errorf("model %s Type = %q, want openai", id, model.Type)
		}
		if model.Version != id {
			t.Errorf("model %s Version = %q, want %q", id, model.Version, id)
		}
		if model.Created != 1704067200 {
			t.Errorf("model %s Created = %d, want 1704067200", id, model.Created)
		}
	}
}

func TestGetDevinModelsFallback(t *testing.T) {
	devinModels := GetDevinModels()
	if len(devinModels) == 0 {
		t.Fatal("GetDevinModels() returned empty list")
	}

	foundSWE2 := false
	foundFable := false
	foundGemini38 := false
	foundGrok46 := false
	foundDeepSeekV4Flash := false
	foundDeepSeekV41Flash := false
	for _, m := range devinModels {
		if m != nil && m.ID == "swe-2" {
			foundSWE2 = true
			if m.Type != "devin" {
				t.Errorf("swe-2 Type = %q, want devin", m.Type)
			}
		}
		if m != nil && m.ID == "claude-fable-5-1" {
			foundFable = true
		}
		if m != nil && m.ID == "gemini-3-8-flash" {
			foundGemini38 = true
			if m.OwnedBy != "google" {
				t.Errorf("gemini-3-8-flash OwnedBy = %q, want google", m.OwnedBy)
			}
		}
		if m != nil && m.ID == "grok-4-6" {
			foundGrok46 = true
			if m.OwnedBy != "xai" {
				t.Errorf("grok-4-6 OwnedBy = %q, want xai", m.OwnedBy)
			}
		}
		if m != nil && m.ID == "deepseek-v4-flash" {
			foundDeepSeekV4Flash = true
			if m.OwnedBy != "deepseek" {
				t.Errorf("deepseek-v4-flash OwnedBy = %q, want deepseek", m.OwnedBy)
			}
		}
		if m != nil && m.ID == "deepseek-v4-1-flash-1017" {
			foundDeepSeekV41Flash = true
			if m.OwnedBy != "deepseek" {
				t.Errorf("deepseek-v4-1-flash-1017 OwnedBy = %q, want deepseek", m.OwnedBy)
			}
		}
	}
	if !foundSWE2 {
		t.Error("expected swe-2 in GetDevinModels()")
	}
	if !foundFable {
		t.Error("expected claude-fable-5-1 in GetDevinModels()")
	}
	if !foundGemini38 {
		t.Error("expected gemini-3-8-flash in GetDevinModels()")
	}
	if !foundGrok46 {
		t.Error("expected grok-4-6 in GetDevinModels()")
	}
	if !foundDeepSeekV4Flash {
		t.Error("expected deepseek-v4-flash in GetDevinModels()")
	}
	if !foundDeepSeekV41Flash {
		t.Error("expected deepseek-v4-1-flash-1017 in GetDevinModels()")
	}

	byChannel := GetStaticModelDefinitionsByChannel("devin")
	if len(byChannel) == 0 {
		t.Fatal("GetStaticModelDefinitionsByChannel(\"devin\") returned empty list")
	}

	info := LookupStaticModelInfo("devin/swe-2")
	if info == nil {
		t.Fatal("LookupStaticModelInfo(\"devin/swe-2\") = nil, want valid model")
	}
	if info.DisplayName != "SWE-2" {
		t.Errorf("info.DisplayName = %q, want SWE-2", info.DisplayName)
	}
}

func TestGeminiEmbeddingBuiltinsAreListedForGeminiAndAIStudio(t *testing.T) {
	wantMethods := []string{"embedContent", "batchEmbedContents"}
	for _, tt := range []struct {
		name   string
		models func() []*ModelInfo
		want   bool
	}{
		{name: "gemini", models: GetGeminiModels, want: true},
		{name: "aistudio", models: GetAIStudioModels, want: true},
		{name: "vertex", models: GetGeminiVertexModels},
	} {
		t.Run(tt.name, func(t *testing.T) {
			byID := make(map[string]*ModelInfo)
			for _, info := range tt.models() {
				if info != nil {
					byID[info.ID] = info
				}
			}
			for _, id := range []string{geminiEmbedding001ModelID, geminiEmbedding2ModelID} {
				info := byID[id]
				if info == nil {
					if tt.want {
						t.Fatalf("%s is missing", id)
					}
					continue
				}
				if !tt.want {
					t.Fatalf("%s must not be advertised in this channel", id)
				}
				if !reflect.DeepEqual(info.SupportedGenerationMethods, wantMethods) {
					t.Errorf("%s supportedGenerationMethods = %v, want %v", id, info.SupportedGenerationMethods, wantMethods)
				}
				if info.Name != "models/"+id {
					t.Errorf("%s name = %q, want %q", id, info.Name, "models/"+id)
				}
				if info.Thinking != nil {
					t.Errorf("%s must not inherit thinking metadata", id)
				}
				if info.OutputTokenLimit != 0 {
					t.Errorf("%s must not advertise an output token limit, got %d", id, info.OutputTokenLimit)
				}
			}
		})
	}
}

func TestGetGoogleUltraModelsThinkingLevels(t *testing.T) {
	wantByID := map[string][]string{
		"gemini-4-hydrogen": {"low", "medium", "high", "xhigh"},
		"gemini-4-neon":     {"low", "medium", "high", "xhigh"},
		"gemini-4-carbon":   {"low", "medium", "high"},
	}
	for _, suite := range []struct {
		name   string
		models []*ModelInfo
	}{
		{name: "catalog", models: GetGoogleUltraModels()},
		{name: "fallback", models: defaultGoogleUltraModels()},
	} {
		t.Run(suite.name, func(t *testing.T) {
			byID := make(map[string]*ModelInfo, len(suite.models))
			for _, m := range suite.models {
				if m != nil {
					byID[m.ID] = m
				}
			}
			for id, wantLevels := range wantByID {
				model := byID[id]
				if model == nil || model.Thinking == nil {
					t.Fatalf("missing google-ultra model or thinking metadata for %s", id)
				}
				if len(model.Thinking.Levels) != len(wantLevels) {
					t.Fatalf("%s levels = %v, want %v", id, model.Thinking.Levels, wantLevels)
				}
				for i, wantLevel := range wantLevels {
					if model.Thinking.Levels[i] != wantLevel {
						t.Fatalf("%s levels[%d] = %q, want %q (all=%v)", id, i, model.Thinking.Levels[i], wantLevel, model.Thinking.Levels)
					}
				}
			}
		})
	}
}

func TestWithGeminiEmbeddingBuiltinsReplacesCatalogEntries(t *testing.T) {
	remote := []*ModelInfo{{ID: geminiEmbedding001ModelID, Object: "model", Type: "gemini"}}
	merged := WithGeminiEmbeddingBuiltins(remote)

	count := 0
	for _, info := range merged {
		if info != nil && info.ID == geminiEmbedding001ModelID {
			count++
			if len(info.SupportedGenerationMethods) == 0 {
				t.Error("builtin entry must replace the remote definition")
			}
		}
	}
	if count != 1 {
		t.Fatalf("found %d entries for %s, want 1", count, geminiEmbedding001ModelID)
	}
}

func TestGeminiEmbeddingBuiltinsSurviveCatalogRefresh(t *testing.T) {
	modelsCatalogStore.mu.Lock()
	original := modelsCatalogStore.data
	modelsCatalogStore.mu.Unlock()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})

	// A refreshed catalog without any embedding definitions must not drop the built-ins.
	catalog := []byte(`{"gemini":[{"id":"gemini-2.5-pro","object":"model","type":"gemini"}]}`)
	if _, errPublish := publishCatalogBytes(catalog); errPublish != nil {
		t.Fatalf("publishCatalogBytes() error = %v", errPublish)
	}

	byID := make(map[string]struct{})
	for _, info := range GetGeminiModels() {
		if info != nil {
			byID[info.ID] = struct{}{}
		}
	}
	for _, id := range []string{geminiEmbedding001ModelID, geminiEmbedding2ModelID} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("%s disappeared after catalog refresh", id)
		}
	}
}

func TestGeminiDecisionBuiltinIsListedForGeminiAndAIStudioOnly(t *testing.T) {
	for _, tt := range []struct {
		name   string
		models func() []*ModelInfo
		want   bool
	}{
		{name: "gemini", models: GetGeminiModels, want: true},
		{name: "aistudio", models: GetAIStudioModels, want: true},
		{name: "vertex", models: GetGeminiVertexModels},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var found *ModelInfo
			for _, info := range tt.models() {
				if info != nil && info.ID == geminiDecision1ModelID {
					found = info
				}
			}
			if !tt.want {
				if found != nil {
					t.Fatalf("%s must not be advertised in this channel", geminiDecision1ModelID)
				}
				return
			}
			if found == nil {
				t.Fatalf("%s is missing", geminiDecision1ModelID)
			}
			if !reflect.DeepEqual(found.SupportedGenerationMethods, []string{"decisions"}) {
				t.Errorf("supportedGenerationMethods = %v, want [decisions]", found.SupportedGenerationMethods)
			}
			if found.Name != "models/"+geminiDecision1ModelID {
				t.Errorf("name = %q, want %q", found.Name, "models/"+geminiDecision1ModelID)
			}
			if found.Type != "gemini" || found.OwnedBy != "google" {
				t.Errorf("type/ownedBy = %q/%q, want gemini/google", found.Type, found.OwnedBy)
			}
			if found.Thinking != nil {
				t.Error("decision entry must not inherit thinking metadata")
			}
			if found.OutputTokenLimit != 0 {
				t.Errorf("decision entry must not advertise an output token limit, got %d", found.OutputTokenLimit)
			}
		})
	}
}

func TestWithGeminiDecisionBuiltinsReplacesCatalogEntry(t *testing.T) {
	remote := []*ModelInfo{{ID: geminiDecision1ModelID, Object: "model", Type: "gemini"}}
	merged := WithGeminiDecisionBuiltins(remote)

	count := 0
	for _, info := range merged {
		if info != nil && info.ID == geminiDecision1ModelID {
			count++
			if len(info.SupportedGenerationMethods) == 0 {
				t.Error("builtin entry must replace the remote definition")
			}
		}
	}
	if count != 1 {
		t.Fatalf("found %d entries for %s, want 1", count, geminiDecision1ModelID)
	}
}

func TestGeminiDecisionBuiltinSurvivesCatalogRefresh(t *testing.T) {
	modelsCatalogStore.mu.Lock()
	original := modelsCatalogStore.data
	modelsCatalogStore.mu.Unlock()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = original
		modelsCatalogStore.mu.Unlock()
	})

	catalog := []byte(`{"gemini":[{"id":"gemini-2.5-pro","object":"model","type":"gemini"}],"aistudio":[{"id":"gemini-2.5-flash","object":"model","type":"gemini"}]}`)
	if _, errPublish := publishCatalogBytes(catalog); errPublish != nil {
		t.Fatalf("publishCatalogBytes() error = %v", errPublish)
	}

	for name, models := range map[string]func() []*ModelInfo{"gemini": GetGeminiModels, "aistudio": GetAIStudioModels} {
		found := false
		for _, info := range models() {
			if info != nil && info.ID == geminiDecision1ModelID {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: %s disappeared after catalog refresh", name, geminiDecision1ModelID)
		}
	}
}

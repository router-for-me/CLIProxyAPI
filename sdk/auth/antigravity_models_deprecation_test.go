package auth

import (
	"slices"
	"testing"
	"time"
)

func TestParseAntigravityDeprecatedModelReroutes(t *testing.T) {
	t.Run("parses deprecatedModelIds, resolves case-insensitively and transitively, clones cleanly, and round-trips persistence", func(t *testing.T) {
		body := []byte(`{
			"models": {
				"gemini-4-hydrogen-high": {"model": "MODEL_PLACEHOLDER_M650"},
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M660"}
			},
			"deprecatedModelIds": {
				"gemini-3.8-flash": {
					"newModelId": "gemini-4-hydrogen-high",
					"oldModelEnum": "MODEL_PLACEHOLDER_M18",
					"newModelEnum": "MODEL_PLACEHOLDER_M650"
				},
				"claude-sonnet-4-5": {
					"newModelId": "gemini-3.8-flash",
					"oldModelEnum": "MODEL_CLAUDE_4_5",
					"newModelEnum": "MODEL_PLACEHOLDER_M18"
				},
				"self-loop-model": {
					"newModelId": "self-loop-model",
					"newModelEnum": "MODEL_SELF"
				},
				"cycle-a": {
					"newModelId": "cycle-b",
					"newModelEnum": "MODEL_B"
				},
				"cycle-b": {
					"newModelId": "cycle-a",
					"newModelEnum": "MODEL_A"
				}
			}
		}`)

		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}

		// Direct lookup (case-insensitive + trimmed).
		newID, newEnum, found := hints.ResolveDeprecatedModel("  GEMINI-3.8-FLASH ")
		if !found || newID != "gemini-4-hydrogen-high" || newEnum != "MODEL_PLACEHOLDER_M650" {
			t.Fatalf("ResolveDeprecatedModel(gemini-3.8-flash) = (%q, %q, %v), want (gemini-4-hydrogen-high, MODEL_PLACEHOLDER_M650, true)", newID, newEnum, found)
		}

		// Multi-hop transitive lookup: claude-sonnet-4-5 -> gemini-3.8-flash -> gemini-4-hydrogen-high.
		hopID, hopEnum, hopFound := hints.ResolveDeprecatedModel("claude-sonnet-4-5")
		if !hopFound || hopID != "gemini-4-hydrogen-high" || hopEnum != "MODEL_PLACEHOLDER_M650" {
			t.Fatalf("ResolveDeprecatedModel(claude-sonnet-4-5) = (%q, %q, %v), want (gemini-4-hydrogen-high, MODEL_PLACEHOLDER_M650, true)", hopID, hopEnum, hopFound)
		}

		// Self-reroute and 2-node cycles must fail safely without infinite loop.
		if id, enum, okSelf := hints.ResolveDeprecatedModel("self-loop-model"); okSelf || id != "" || enum != "" {
			t.Fatalf("self-reroute should be rejected, got (%q, %q, %v)", id, enum, okSelf)
		}
		if id, enum, okCycle := hints.ResolveDeprecatedModel("cycle-a"); okCycle || id != "" || enum != "" {
			t.Fatalf("cycle-a should be rejected, got (%q, %q, %v)", id, enum, okCycle)
		}

		// Non-deprecated active model returns false.
		if id, enum, okActive := hints.ResolveDeprecatedModel("gemini-4-carbon-high"); okActive || id != "" || enum != "" {
			t.Fatalf("active model should not reroute, got (%q, %q, %v)", id, enum, okActive)
		}

		// Clone() must deep copy maps so mutating clone does not affect original.
		cloned := hints.Clone()
		cloned.DeprecatedModelReroutes["gemini-3.8-flash"] = "mutated"
		cloned.DeprecatedModelEnums["gemini-3.8-flash"] = "MUTATED_ENUM"
		origID, origEnum, origFound := hints.ResolveDeprecatedModel("gemini-3.8-flash")
		if !origFound || origID != "gemini-4-hydrogen-high" || origEnum != "MODEL_PLACEHOLDER_M650" {
			t.Fatalf("Clone() mutation leaked into original: (%q, %q, %v)", origID, origEnum, origFound)
		}

		// Persistence round-trip.
		hints.UpdatedAt = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
		hints.ExpiresAt = hints.UpdatedAt.Add(3 * time.Hour)
		serialized := BuildPersistedAntigravityCapabilityHints("proj-1", AntigravityModelBaseURLDaily, hints)
		if serialized == nil {
			t.Fatal("BuildPersistedAntigravityCapabilityHints() returned nil")
		}
		meta := map[string]any{AntigravityPersistedHintsMetaKey: serialized}
		parsed, okParse := ParsePersistedAntigravityCapabilityHints(meta, "proj-1", AntigravityModelBaseURLDaily)
		if !okParse {
			t.Fatal("ParsePersistedAntigravityCapabilityHints() = false, want true")
		}
		pID, pEnum, pFound := parsed.ResolveDeprecatedModel("gemini-3.8-flash")
		if !pFound || pID != "gemini-4-hydrogen-high" || pEnum != "MODEL_PLACEHOLDER_M650" {
			t.Fatalf("persisted ResolveDeprecatedModel(gemini-3.8-flash) = (%q, %q, %v), want (gemini-4-hydrogen-high, MODEL_PLACEHOLDER_M650, true)", pID, pEnum, pFound)
		}
	})

	t.Run("falls back to ModelEnums when deprecated entry omits newModelEnum", func(t *testing.T) {
		body := []byte(`{
			"models": {
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M660"}
			},
			"deprecatedModelIds": {
				"opus-4.6": {"newModelId": "gemini-4-carbon-high"}
			}
		}`)
		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}
		gotID, gotEnum, found := hints.ResolveDeprecatedModel("opus-4.6")
		if !found || gotID != "gemini-4-carbon-high" || gotEnum != "MODEL_PLACEHOLDER_M660" {
			t.Fatalf("ResolveDeprecatedModel(opus-4.6) = (%q, %q, %v), want (gemini-4-carbon-high, MODEL_PLACEHOLDER_M660, true)", gotID, gotEnum, found)
		}
	})

	t.Run("rejects malformed non-object deprecatedModelIds", func(t *testing.T) {
		if _, ok := ParseAntigravityModelCapabilityHints([]byte(`{"models":{},"deprecatedModelIds":["bad"]}`)); ok {
			t.Fatal("expected false for non-object deprecatedModelIds")
		}
	})
}

func TestSynthesizeAntigravityOrchestratorModels(t *testing.T) {
	t.Run("synthesizes orchestrator and worker models when base models exist", func(t *testing.T) {
		body := []byte(`{
			"models": {
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M660"},
				"gemini-4-hydrogen-high": {"model": "MODEL_PLACEHOLDER_M650"}
			},
			"webSearchModelIds": ["gemini-4-carbon-high", "gemini-4-hydrogen-high"]
		}`)

		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}

		wantModels := map[string]string{
			"gemini-pro-orchestrator":        "MODEL_PLACEHOLDER_M667",
			"gemini-pro-orchestrator-g1-pro": "MODEL_PLACEHOLDER_M667",
			"gemini-flash-worker-agy":        "MODEL_PLACEHOLDER_M669",
		}
		for id, wantEnum := range wantModels {
			if _, exists := hints.ModelIDs[id]; !exists {
				t.Fatalf("synthesized model %q missing from ModelIDs", id)
			}
			if gotEnum := hints.ModelEnums[id]; gotEnum != wantEnum {
				t.Fatalf("ModelEnums[%q] = %q, want %q", id, gotEnum, wantEnum)
			}
			if _, ws := hints.WebSearchModelIDs[id]; !ws {
				t.Fatalf("synthesized model %q did not inherit WebSearchModelIDs from base model", id)
			}
		}
	})

	t.Run("synthesizes only carbon orchestrators when hydrogen is absent", func(t *testing.T) {
		body := []byte(`{
			"models": {
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M660"}
			}
		}`)
		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}
		if _, exists := hints.ModelIDs["gemini-pro-orchestrator"]; !exists {
			t.Fatal("expected gemini-pro-orchestrator")
		}
		if _, exists := hints.ModelIDs["gemini-pro-orchestrator-g1-pro"]; !exists {
			t.Fatal("expected gemini-pro-orchestrator-g1-pro")
		}
		if _, exists := hints.ModelIDs["gemini-flash-worker-agy"]; exists {
			t.Fatal("did not expect gemini-flash-worker-agy when gemini-4-hydrogen-high is absent")
		}
	})

	t.Run("does not synthesize when neither base model is present", func(t *testing.T) {
		body := []byte(`{
			"models": {
				"gemini-3-flash": {"model": "MODEL_PLACEHOLDER_M18"}
			}
		}`)
		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}
		for _, id := range []string{"gemini-pro-orchestrator", "gemini-pro-orchestrator-g1-pro", "gemini-flash-worker-agy"} {
			if _, exists := hints.ModelIDs[id]; exists {
				t.Fatalf("unexpected synthesized model %q when base models are absent", id)
			}
		}
	})

	t.Run("preserves explicit upstream enum for orchestrator model", func(t *testing.T) {
		body := []byte(`{
			"models": {
				"gemini-4-carbon-high": {"model": "MODEL_PLACEHOLDER_M660"},
				"gemini-pro-orchestrator-g1-pro": {"model": "MODEL_CUSTOM_G1_PRO"}
			}
		}`)
		hints, ok := ParseAntigravityModelCapabilityHints(body)
		if !ok {
			t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
		}
		if got := hints.ModelEnums["gemini-pro-orchestrator-g1-pro"]; got != "MODEL_CUSTOM_G1_PRO" {
			t.Fatalf("explicit upstream enum overwritten: got %q, want MODEL_CUSTOM_G1_PRO", got)
		}
		if got := hints.ModelEnums["gemini-pro-orchestrator"]; got != "MODEL_PLACEHOLDER_M667" {
			t.Fatalf("gemini-pro-orchestrator enum = %q, want MODEL_PLACEHOLDER_M667", got)
		}
	})
}

func TestAntigravityModelCapabilityHintsNewCapabilitiesCloneAndPersistence(t *testing.T) {
	body := []byte(`{
		"models": {
			"gemini-4-carbon-high": {
				"model": "MODEL_PLACEHOLDER_M660",
				"supportsAdaptiveThinking": true,
				"supportsThoughtCirculation": true
			},
			"claude-sonnet-4-6": {
				"model": "MODEL_CLAUDE_4_6",
				"supportsAdaptiveThinking": true,
				"supportsDeferredToolLoading": true
			},
			"gemini-3-flash": {
				"model": "MODEL_PLACEHOLDER_M18"
			}
		}
	}`)

	hints, ok := ParseAntigravityModelCapabilityHints(body)
	if !ok {
		t.Fatal("ParseAntigravityModelCapabilityHints() = false, want true")
	}
	if _, okAdaptive := hints.AdaptiveThinkingModelIDs["gemini-4-carbon-high"]; !okAdaptive {
		t.Fatal("missing gemini-4-carbon-high in AdaptiveThinkingModelIDs")
	}
	if _, okAdaptive := hints.AdaptiveThinkingModelIDs["claude-sonnet-4-6"]; !okAdaptive {
		t.Fatal("missing claude-sonnet-4-6 in AdaptiveThinkingModelIDs")
	}
	if _, okCirc := hints.ThoughtCirculationModelIDs["gemini-4-carbon-high"]; !okCirc {
		t.Fatal("missing gemini-4-carbon-high in ThoughtCirculationModelIDs")
	}
	if _, okDeferred := hints.DeferredToolLoadingModelIDs["claude-sonnet-4-6"]; !okDeferred {
		t.Fatal("missing claude-sonnet-4-6 in DeferredToolLoadingModelIDs")
	}

	hints.AICodeExperiences = map[string]string{"gemini-4-carbon-high": "exp-carbon"}
	hints.AICodeSurfaceConfig = &AICodeSurfaceConfig{
		AgentExperiences: &AICodeExperienceGroup{
			ExperienceNames:   []string{"exp-carbon"},
			DefaultExperience: "exp-carbon",
		},
	}
	hints.AICodeUserTier = "g1-pro-tier"
	hints.AICodeExperimentFlags = map[string]bool{"use-aicode-jetski-endpoint": true}
	hints.AICodeFlagsLoaded = true

	// Clone deep-copies all new maps and pointers.
	cloned := hints.Clone()
	cloned.AdaptiveThinkingModelIDs["mutated"] = struct{}{}
	cloned.ThoughtCirculationModelIDs["mutated"] = struct{}{}
	cloned.DeferredToolLoadingModelIDs["mutated"] = struct{}{}
	cloned.AICodeExperiences["gemini-4-carbon-high"] = "mutated"
	cloned.AICodeSurfaceConfig.AgentExperiences.DefaultExperience = "mutated"
	cloned.AICodeExperimentFlags["use-aicode-jetski-endpoint"] = false

	if _, leaked := hints.AdaptiveThinkingModelIDs["mutated"]; leaked {
		t.Fatal("Clone() leaked AdaptiveThinkingModelIDs")
	}
	if _, leaked := hints.ThoughtCirculationModelIDs["mutated"]; leaked {
		t.Fatal("Clone() leaked ThoughtCirculationModelIDs")
	}
	if _, leaked := hints.DeferredToolLoadingModelIDs["mutated"]; leaked {
		t.Fatal("Clone() leaked DeferredToolLoadingModelIDs")
	}
	if hints.AICodeExperiences["gemini-4-carbon-high"] != "exp-carbon" {
		t.Fatal("Clone() leaked AICodeExperiences")
	}
	if hints.AICodeSurfaceConfig.AgentExperiences.DefaultExperience != "exp-carbon" {
		t.Fatal("Clone() leaked AICodeSurfaceConfig")
	}
	if !hints.AICodeExperimentFlags["use-aicode-jetski-endpoint"] {
		t.Fatal("Clone() leaked AICodeExperimentFlags")
	}

	// Persistence round-trip with sorted slices.
	serialized := BuildPersistedAntigravityCapabilityHints("proj-cap", AntigravityModelBaseURLDaily, hints)
	if serialized == nil {
		t.Fatal("BuildPersistedAntigravityCapabilityHints() returned nil")
	}
	gotAdaptiveAny, okKey := serialized["adaptiveThinkingModelIds"].([]any)
	if !okKey {
		t.Fatalf("adaptiveThinkingModelIds missing or wrong type: %#v", serialized["adaptiveThinkingModelIds"])
	}
	gotAdaptive := make([]string, len(gotAdaptiveAny))
	for i, v := range gotAdaptiveAny {
		gotAdaptive[i], _ = v.(string)
	}
	if !slices.Equal(gotAdaptive, []string{"claude-sonnet-4-6", "gemini-4-carbon-high"}) {
		t.Fatalf("adaptiveThinkingModelIds = %v, want sorted slice", gotAdaptive)
	}

	meta := map[string]any{AntigravityPersistedHintsMetaKey: serialized}
	parsed, okParse := ParsePersistedAntigravityCapabilityHints(meta, "proj-cap", AntigravityModelBaseURLDaily)
	if !okParse {
		t.Fatal("ParsePersistedAntigravityCapabilityHints() = false, want true")
	}
	if _, exists := parsed.AdaptiveThinkingModelIDs["gemini-4-carbon-high"]; !exists {
		t.Fatal("persisted AdaptiveThinkingModelIDs lost gemini-4-carbon-high")
	}
	if _, exists := parsed.ThoughtCirculationModelIDs["gemini-4-carbon-high"]; !exists {
		t.Fatal("persisted ThoughtCirculationModelIDs lost gemini-4-carbon-high")
	}
	if _, exists := parsed.DeferredToolLoadingModelIDs["claude-sonnet-4-6"]; !exists {
		t.Fatal("persisted DeferredToolLoadingModelIDs lost claude-sonnet-4-6")
	}
	if parsed.AICodeUserTier != "g1-pro-tier" || !parsed.AICodeFlagsLoaded || !parsed.AICodeExperimentFlags["use-aicode-jetski-endpoint"] {
		t.Fatalf("persisted AICode fields lost: %+v", parsed)
	}
	if parsed.AICodeSurfaceConfig == nil || parsed.AICodeSurfaceConfig.DefaultExperienceForRequestType("agent") != "exp-carbon" {
		t.Fatalf("persisted AICodeSurfaceConfig lost: %+v", parsed.AICodeSurfaceConfig)
	}

	// Empty capability sets must be omitted on persistence.
	minHints := AntigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{"gemini-3-flash": {}},
	}
	minSerialized := BuildPersistedAntigravityCapabilityHints("proj-min", AntigravityModelBaseURLDaily, minHints)
	for _, omittedKey := range []string{"adaptiveThinkingModelIds", "thoughtCirculationModelIds", "deferredToolLoadingModelIds"} {
		if _, present := minSerialized[omittedKey]; present {
			t.Fatalf("empty capability field %q should be omitted", omittedKey)
		}
	}
}

func TestMergeAICodeConfigIntoCapabilityHints(t *testing.T) {
	base := AntigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-4-carbon-high": {},
		},
		ModelEnums: map[string]string{
			"gemini-4-carbon-high": "MODEL_V1INTERNAL_RICHER",
		},
		WebSearchModelIDs: map[string]struct{}{
			"gemini-4-carbon-high": {},
		},
		ThinkingGroups: map[string]map[string]int{
			"gemini-4-carbon": {"high": 65536},
		},
		DeprecatedModelReroutes: map[string]string{
			"old-model": "gemini-4-carbon-high",
		},
		DeprecatedModelEnums: map[string]string{
			"old-model": "MODEL_V1INTERNAL_RICHER",
		},
		AICodeExperiences: map[string]string{
			"gemini-4-carbon-high": "stale-experience",
		},
	}

	t.Run("merges experiences, models, capabilities, surface config, flags, and tier without clobbering v1internal metadata", func(t *testing.T) {
		flagTrue := true
		flagFalse := false
		cfg := &AICodeConfigResponse{
			ExperimentFlags: []AICodeExperimentFlag{
				{Name: "use-aicode-jetski-endpoint", BoolValue: &flagTrue},
				{Name: "use-aicode-preprod-endpoint", BoolValue: &flagFalse},
			},
			AvailableExperiences: []AICodeExperience{
				{
					Name:                "chat-gemini-4-carbon-high",
					ClientModelEnumName: "MODEL_AICODE_FALLBACK",
					Model: AICodeConfigModel{
						ModelID:           "gemini-4-carbon-high",
						SupportedFeatures: []string{"SEARCH_AS_A_TOOL"},
					},
				},
				{
					Name:     "disabled-exp",
					Disabled: true,
					Model:    AICodeConfigModel{ModelID: "disabled-model"},
				},
			},
			AvailableModels: []AICodeConfigModel{
				{
					ModelID:                     "gemini-aicode-only",
					SupportedFeatures:           []string{"SEARCH_AS_A_TOOL"},
					SupportsAdaptiveThinking:    true,
					SupportsThoughtCirculation:  true,
					SupportsDeferredToolLoading: true,
				},
				{
					ModelID:  "disabled-avail-model",
					Disabled: true,
				},
			},
			SurfaceConfig: &AICodeSurfaceConfig{
				AgentExperiences: &AICodeExperienceGroup{DefaultExperience: "chat-gemini-4-carbon-high"},
			},
		}
		licenses := &AICodeLicensesResponse{
			Licenses: []AICodeLicense{{UserTier: "g1-ultra-tier"}},
		}

		merged := MergeAICodeConfigIntoCapabilityHints(base, cfg, licenses, false)

		// Must not clobber existing v1internal richer metadata.
		if merged.ModelEnums["gemini-4-carbon-high"] != "MODEL_V1INTERNAL_RICHER" {
			t.Fatalf("existing ModelEnum clobbered: got %q", merged.ModelEnums["gemini-4-carbon-high"])
		}
		if merged.ThinkingGroups["gemini-4-carbon"]["high"] != 65536 {
			t.Fatalf("ThinkingGroups clobbered: %+v", merged.ThinkingGroups)
		}
		if merged.DeprecatedModelReroutes["old-model"] != "gemini-4-carbon-high" {
			t.Fatalf("DeprecatedModelReroutes clobbered: %+v", merged.DeprecatedModelReroutes)
		}

		// Must merge new model, capabilities, experiences, flags, surfaceConfig, tier.
		if _, exists := merged.ModelIDs["gemini-aicode-only"]; !exists {
			t.Fatal("missing merged model gemini-aicode-only")
		}
		if _, exists := merged.ModelIDs["disabled-model"]; exists {
			t.Fatal("disabled experience model should be skipped")
		}
		if _, exists := merged.ModelIDs["disabled-avail-model"]; exists {
			t.Fatal("disabled available model should be skipped")
		}
		if _, okWS := merged.WebSearchModelIDs["gemini-aicode-only"]; !okWS {
			t.Fatal("SEARCH_AS_A_TOOL should populate WebSearchModelIDs")
		}
		if _, okAT := merged.AdaptiveThinkingModelIDs["gemini-aicode-only"]; !okAT {
			t.Fatal("missing AdaptiveThinkingModelIDs for gemini-aicode-only")
		}
		if _, okTC := merged.ThoughtCirculationModelIDs["gemini-aicode-only"]; !okTC {
			t.Fatal("missing ThoughtCirculationModelIDs for gemini-aicode-only")
		}
		if _, okDT := merged.DeferredToolLoadingModelIDs["gemini-aicode-only"]; !okDT {
			t.Fatal("missing DeferredToolLoadingModelIDs for gemini-aicode-only")
		}
		if merged.AICodeExperiences["gemini-4-carbon-high"] != "chat-gemini-4-carbon-high" {
			t.Fatalf("AICodeExperiences = %+v", merged.AICodeExperiences)
		}
		if _, hasDisabled := merged.AICodeExperiences["disabled-model"]; hasDisabled {
			t.Fatal("disabled experience must not be in AICodeExperiences")
		}
		if !merged.AICodeFlagsLoaded || !merged.AICodeExperimentFlags["use-aicode-jetski-endpoint"] || merged.AICodeExperimentFlags["use-aicode-preprod-endpoint"] {
			t.Fatalf("unexpected AICodeExperimentFlags: loaded=%v flags=%+v", merged.AICodeFlagsLoaded, merged.AICodeExperimentFlags)
		}
		if merged.AICodeSurfaceConfig == nil || merged.AICodeSurfaceConfig.DefaultExperienceForRequestType("agent") != "chat-gemini-4-carbon-high" {
			t.Fatalf("unexpected AICodeSurfaceConfig: %+v", merged.AICodeSurfaceConfig)
		}
		if merged.AICodeUserTier != "g1-ultra-tier" {
			t.Fatalf("AICodeUserTier = %q, want g1-ultra-tier", merged.AICodeUserTier)
		}
		// Ensure base was not mutated.
		if _, leaked := base.ModelIDs["gemini-aicode-only"]; leaked {
			t.Fatal("MergeAICodeConfigIntoCapabilityHints mutated base.ModelIDs")
		}
	})

	t.Run("allowAuthoritativeEmpty revokes stale cached models when cfg has zero models and experiences", func(t *testing.T) {
		emptyCfg := &AICodeConfigResponse{}
		merged := MergeAICodeConfigIntoCapabilityHints(base, emptyCfg, nil, true)
		if merged.ModelIDs == nil || len(merged.ModelIDs) != 0 {
			t.Fatalf("expected non-nil empty ModelIDs on authoritative empty, got %#v", merged.ModelIDs)
		}
		if len(merged.ModelEnums) != 0 || len(merged.WebSearchModelIDs) != 0 || len(merged.ThinkingGroups) != 0 || len(merged.DeprecatedModelReroutes) != 0 || len(merged.DeprecatedModelEnums) != 0 || len(merged.AICodeExperiences) != 0 {
			t.Fatalf("authoritative empty failed to revoke stale catalog fields: %+v", merged)
		}
		if !merged.AICodeFlagsLoaded {
			t.Fatal("AICodeFlagsLoaded should be true when cfg != nil")
		}
	})

	t.Run("allowAuthoritativeEmpty=false preserves base models when cfg has zero models and experiences", func(t *testing.T) {
		emptyCfg := &AICodeConfigResponse{}
		merged := MergeAICodeConfigIntoCapabilityHints(base, emptyCfg, nil, false)
		if _, exists := merged.ModelIDs["gemini-4-carbon-high"]; !exists {
			t.Fatal("base models should be preserved when allowAuthoritativeEmpty is false")
		}
	})

	t.Run("experience with model.disabled=true does not leak into ModelToExperience or AICodeExperiences", func(t *testing.T) {
		const rawCfg = `{
			"availableExperiences": [
				{
					"name": "exp-active",
					"model": {"modelId": "gemini-active", "disabled": false},
					"surfaceConfig": {"disabled": false}
				},
				{
					"name": "exp-model-disabled",
					"model": {"modelId": "gemini-model-disabled", "disabled": true},
					"surfaceConfig": {"disabled": false}
				}
			]
		}`
		cfg, ok := ParseAICodeConfig([]byte(rawCfg))
		if !ok || cfg == nil {
			t.Fatal("ParseAICodeConfig failed")
		}
		if _, leaked := cfg.ModelToExperience["gemini-model-disabled"]; leaked {
			t.Fatalf("ParseAICodeConfig leaked model.disabled=true into ModelToExperience: %+v", cfg.ModelToExperience)
		}
		if cfg.ModelToExperience["gemini-active"] != "exp-active" {
			t.Fatalf("expected active experience in ModelToExperience, got %+v", cfg.ModelToExperience)
		}

		// Even if caller manually includes a disabled mapping in ModelToExperience, Merge must filter it out.
		cfg.ModelToExperience["gemini-model-disabled"] = "exp-model-disabled"
		merged := MergeAICodeConfigIntoCapabilityHints(base, cfg, nil, false)
		if _, leaked := merged.AICodeExperiences["gemini-model-disabled"]; leaked {
			t.Fatalf("MergeAICodeConfigIntoCapabilityHints leaked disabled model into AICodeExperiences: %+v", merged.AICodeExperiences)
		}
		if _, leaked := merged.ModelIDs["gemini-model-disabled"]; leaked {
			t.Fatalf("MergeAICodeConfigIntoCapabilityHints leaked disabled model into ModelIDs: %+v", merged.ModelIDs)
		}
		if merged.AICodeExperiences["gemini-active"] != "exp-active" {
			t.Fatalf("expected active experience in merged AICodeExperiences: %+v", merged.AICodeExperiences)
		}
	})

	t.Run("all experiences disabled replaces stale AICodeExperiences with empty map without wiping v1internal metadata", func(t *testing.T) {
		cfg := &AICodeConfigResponse{
			AvailableExperiences: []AICodeExperience{
				{
					Name:     "disabled-surface-exp",
					Disabled: true,
					Model:    AICodeConfigModel{ModelID: "gemini-4-carbon-high"},
				},
				{
					Name:     "disabled-model-exp",
					Disabled: false,
					Model:    AICodeConfigModel{ModelID: "gemini-disabled-m", Disabled: true},
				},
			},
		}
		merged := MergeAICodeConfigIntoCapabilityHints(base, cfg, nil, false)
		if merged.AICodeExperiences == nil || len(merged.AICodeExperiences) != 0 {
			t.Fatalf("expected empty non-nil AICodeExperiences clearing stale mappings, got %#v", merged.AICodeExperiences)
		}
		// Independent v1internal metadata must stay intact.
		if _, exists := merged.ModelIDs["gemini-4-carbon-high"]; !exists {
			t.Fatal("v1internal ModelIDs should remain intact when all experiences are disabled")
		}
		if merged.ModelEnums["gemini-4-carbon-high"] != "MODEL_V1INTERNAL_RICHER" {
			t.Fatalf("v1internal ModelEnums wiped: %+v", merged.ModelEnums)
		}
		if merged.ThinkingGroups["gemini-4-carbon"]["high"] != 65536 {
			t.Fatalf("v1internal ThinkingGroups wiped: %+v", merged.ThinkingGroups)
		}
		if merged.DeprecatedModelReroutes["old-model"] != "gemini-4-carbon-high" {
			t.Fatalf("v1internal DeprecatedModelReroutes wiped: %+v", merged.DeprecatedModelReroutes)
		}
	})

	t.Run("disabled experiences are filtered out of merged AICodeSurfaceConfig without mutating input", func(t *testing.T) {
		cfg := &AICodeConfigResponse{
			AvailableExperiences: []AICodeExperience{
				{
					Name:     "exp-agent-disabled",
					Disabled: true,
					Model:    AICodeConfigModel{ModelID: "gemini-agent-disabled"},
				},
				{
					Name:     "exp-model-disabled",
					Disabled: false,
					Model:    AICodeConfigModel{ModelID: "gemini-model-disabled", Disabled: true},
				},
				{
					Name:     "exp-agent-enabled",
					Disabled: false,
					Model:    AICodeConfigModel{ModelID: "gemini-agent-enabled"},
				},
			},
			SurfaceConfig: &AICodeSurfaceConfig{
				AgentExperiences: &AICodeExperienceGroup{
					ExperienceNames:   []string{"exp-agent-disabled", "exp-agent-enabled", "exp-model-disabled"},
					DefaultExperience: "exp-agent-disabled",
				},
				WebSearchExperiences: &AICodeExperienceGroup{
					ExperienceNames:   []string{"exp-model-disabled"},
					DefaultExperience: "exp-model-disabled",
				},
			},
		}

		merged := MergeAICodeConfigIntoCapabilityHints(base, cfg, nil, false)
		if got := merged.AICodeSurfaceConfig.DefaultExperienceForRequestType("agent"); got == "exp-agent-disabled" || got == "exp-model-disabled" || got != "" {
			t.Fatalf("DefaultExperienceForRequestType(agent) = %q, want empty (disabled experiences must be excluded)", got)
		}
		if merged.AICodeSurfaceConfig == nil || merged.AICodeSurfaceConfig.AgentExperiences == nil {
			t.Fatalf("expected non-nil AgentExperiences retaining enabled experience, got %+v", merged.AICodeSurfaceConfig)
		}
		if len(merged.AICodeSurfaceConfig.AgentExperiences.ExperienceNames) != 1 || merged.AICodeSurfaceConfig.AgentExperiences.ExperienceNames[0] != "exp-agent-enabled" {
			t.Fatalf("AgentExperiences.ExperienceNames = %v, want [exp-agent-enabled]", merged.AICodeSurfaceConfig.AgentExperiences.ExperienceNames)
		}
		if merged.AICodeSurfaceConfig.AgentExperiences.DefaultExperience != "" {
			t.Fatalf("AgentExperiences.DefaultExperience = %q, want empty", merged.AICodeSurfaceConfig.AgentExperiences.DefaultExperience)
		}
		if merged.AICodeSurfaceConfig.WebSearchExperiences != nil {
			t.Fatalf("WebSearchExperiences = %+v, want nil when all entries are disabled", merged.AICodeSurfaceConfig.WebSearchExperiences)
		}

		// Verify cfg.SurfaceConfig was NOT mutated in place.
		if cfg.SurfaceConfig.AgentExperiences.DefaultExperience != "exp-agent-disabled" {
			t.Fatalf("cfg.SurfaceConfig.AgentExperiences.DefaultExperience mutated to %q", cfg.SurfaceConfig.AgentExperiences.DefaultExperience)
		}
		if len(cfg.SurfaceConfig.AgentExperiences.ExperienceNames) != 3 {
			t.Fatalf("cfg.SurfaceConfig.AgentExperiences.ExperienceNames mutated to %v", cfg.SurfaceConfig.AgentExperiences.ExperienceNames)
		}
		if cfg.SurfaceConfig.WebSearchExperiences == nil || cfg.SurfaceConfig.WebSearchExperiences.DefaultExperience != "exp-model-disabled" {
			t.Fatalf("cfg.SurfaceConfig.WebSearchExperiences mutated to %+v", cfg.SurfaceConfig.WebSearchExperiences)
		}

		// Unrelated v1internal model metadata must stay intact.
		if _, exists := merged.ModelIDs["gemini-4-carbon-high"]; !exists {
			t.Fatal("v1internal ModelIDs should remain intact")
		}
		if merged.ModelEnums["gemini-4-carbon-high"] != "MODEL_V1INTERNAL_RICHER" {
			t.Fatalf("v1internal ModelEnums wiped: %+v", merged.ModelEnums)
		}
	})

	t.Run("allowAuthoritativeEmpty revokes stale models when all v1alpha models and experiences are disabled", func(t *testing.T) {
		cfg := &AICodeConfigResponse{
			AvailableExperiences: []AICodeExperience{
				{
					Name:     "disabled-exp-only",
					Disabled: true,
					Model:    AICodeConfigModel{ModelID: "gemini-disabled-exp"},
				},
			},
			AvailableModels: []AICodeConfigModel{
				{
					ModelID:  "gemini-disabled-avail",
					Disabled: true,
				},
			},
			SurfaceConfig: &AICodeSurfaceConfig{
				AgentExperiences: &AICodeExperienceGroup{
					ExperienceNames:   []string{"disabled-exp-only"},
					DefaultExperience: "disabled-exp-only",
				},
			},
		}
		for _, tc := range []struct {
			name string
			in   AntigravityModelCapabilityHints
		}{
			{name: "empty_base", in: AntigravityModelCapabilityHints{}},
			{name: "stale_base", in: base},
		} {
			t.Run(tc.name, func(t *testing.T) {
				merged := MergeAICodeConfigIntoCapabilityHints(tc.in, cfg, nil, true)
				if merged.ModelIDs == nil || len(merged.ModelIDs) != 0 {
					t.Fatalf("expected non-nil empty ModelIDs when all v1alpha items disabled, got %#v", merged.ModelIDs)
				}
				if len(merged.ModelEnums) != 0 || len(merged.ThinkingGroups) != 0 || len(merged.AICodeExperiences) != 0 {
					t.Fatalf("expected stale catalog metadata cleared, got %+v", merged)
				}
				if merged.AICodeSurfaceConfig != nil {
					t.Fatalf("expected disabled experience filtered from AICodeSurfaceConfig, got %+v", merged.AICodeSurfaceConfig)
				}
				if !merged.AICodeFlagsLoaded {
					t.Fatal("expected AICodeFlagsLoaded=true")
				}
			})
		}
	})

	t.Run("explicit empty licenses response clears stale AICodeUserTier", func(t *testing.T) {
		baseWithTier := base.Clone()
		baseWithTier.AICodeUserTier = "g1-pro-tier"
		cfg := &AICodeConfigResponse{}
		emptyLicenses := &AICodeLicensesResponse{Licenses: []AICodeLicense{}}
		merged := MergeAICodeConfigIntoCapabilityHints(baseWithTier, cfg, emptyLicenses, false)
		if merged.AICodeUserTier != "" {
			t.Fatalf("AICodeUserTier = %q, want empty after explicit empty licenses response", merged.AICodeUserTier)
		}
	})
}

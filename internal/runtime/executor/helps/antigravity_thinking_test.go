package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCapAntigravityMaxOutputTokensDoc_ClaudeMinBudget(t *testing.T) {
	t.Run("strips_thinkingConfig_when_clamped_below_1024", func(t *testing.T) {
		tests := []struct {
			name    string
			payload string
			limit   int
			wantMax int64
		}{
			{
				name:    "camelCase_maxOutputTokens_1024",
				payload: `{"request":{"generationConfig":{"maxOutputTokens":1024,"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true}}}}`,
				limit:   64000,
				wantMax: 1024,
			},
			{
				name:    "snake_case_max_output_tokens_512",
				payload: `{"request":{"generationConfig":{"max_output_tokens":512,"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true}}}}`,
				limit:   64000,
				wantMax: 512,
			},
			{
				name:    "limit_1_with_snake_case_thinking_budget",
				payload: `{"request":{"generationConfig":{"thinkingConfig":{"thinking_budget":2048,"include_thoughts":true}}}}`,
				limit:   1,
				wantMax: 1,
			},
			{
				name:    "limit_1024_with_snake_case_thinking_config",
				payload: `{"request":{"generationConfig":{"thinking_config":{"thinking_budget":2048,"include_thoughts":true}}}}`,
				limit:   1024,
				wantMax: 1024,
			},
			{
				name:    "existing_budget_already_below_1024",
				payload: `{"request":{"generationConfig":{"maxOutputTokens":1024,"thinkingConfig":{"thinkingBudget":512,"includeThoughts":true}}}}`,
				limit:   64000,
				wantMax: 1024,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				doc := ojson.NewDocString(tc.payload)
				CapAntigravityMaxOutputTokensDoc(doc, tc.limit, true)

				if got := doc.Get("request.generationConfig.maxOutputTokens").Int(); got != tc.wantMax {
					t.Fatalf("maxOutputTokens = %d, want %d; body=%s", got, tc.wantMax, doc.String())
				}
				if doc.Get("request.generationConfig.max_output_tokens").Exists() {
					t.Fatalf("max_output_tokens should be deleted; body=%s", doc.String())
				}
				if tcNode := doc.Get("request.generationConfig.thinkingConfig"); tcNode.Exists() {
					t.Fatalf("expected thinkingConfig to be deleted when Claude budget < 1024, got %s; body=%s", tcNode.Raw, doc.String())
				}
				if tcSnake := doc.Get("request.generationConfig.thinking_config"); tcSnake.Exists() {
					t.Fatalf("expected thinking_config to be deleted when Claude budget < 1024, got %s; body=%s", tcSnake.Raw, doc.String())
				}
			})
		}
	})

	t.Run("boundary_1025_clamps_to_1024", func(t *testing.T) {
		doc := ojson.NewDocString(`{"request":{"generationConfig":{"maxOutputTokens":1025,"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true}}}}`)
		CapAntigravityMaxOutputTokensDoc(doc, 64000, true)

		if got := doc.Get("request.generationConfig.maxOutputTokens").Int(); got != 1025 {
			t.Fatalf("maxOutputTokens = %d, want 1025; body=%s", got, doc.String())
		}
		if got := doc.Get("request.generationConfig.thinkingConfig.thinkingBudget").Int(); got != 1024 {
			t.Fatalf("thinkingBudget = %d, want 1024; body=%s", got, doc.String())
		}
		if include := doc.Get("request.generationConfig.thinkingConfig.includeThoughts"); !include.Exists() || !include.Bool() {
			t.Fatalf("includeThoughts = %s, want true; body=%s", include.Raw, doc.String())
		}
	})

	t.Run("preserves_non_numeric_dynamic_level_and_non_claude", func(t *testing.T) {
		t.Run("non_numeric_budget_untouched", func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"generationConfig":{"maxOutputTokens":512,"thinkingConfig":{"thinkingBudget":"2048","includeThoughts":true}}}}`)
			CapAntigravityMaxOutputTokensDoc(doc, 64000, true)

			got := doc.Get("request.generationConfig.thinkingConfig.thinkingBudget")
			if !got.Exists() || got.Type != ojson.String || got.String() != "2048" {
				t.Fatalf("expected string thinkingBudget to remain untouched, got type=%v raw=%s; body=%s", got.Type, got.Raw, doc.String())
			}
		})

		t.Run("dynamic_budget_negative_one_preserved", func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"generationConfig":{"maxOutputTokens":512,"thinkingConfig":{"thinkingBudget":-1,"includeThoughts":true}}}}`)
			CapAntigravityMaxOutputTokensDoc(doc, 64000, true)

			got := doc.Get("request.generationConfig.thinkingConfig.thinkingBudget")
			if !got.Exists() || got.Type != ojson.Number || got.Int() != -1 {
				t.Fatalf("expected dynamic thinkingBudget -1 to remain preserved, got %s; body=%s", got.Raw, doc.String())
			}
		})

		t.Run("thinking_level_without_budget_preserved", func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"generationConfig":{"maxOutputTokens":512,"thinkingConfig":{"thinkingLevel":"LOW","includeThoughts":true}}}}`)
			CapAntigravityMaxOutputTokensDoc(doc, 64000, true)

			if got := doc.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "LOW" {
				t.Fatalf("thinkingLevel = %q, want LOW; body=%s", got, doc.String())
			}
		})

		t.Run("non_claude_model_untouched", func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"generationConfig":{"maxOutputTokens":512,"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true}}}}`)
			CapAntigravityMaxOutputTokensDoc(doc, 64000, false)

			if got := doc.Get("request.generationConfig.thinkingConfig.thinkingBudget").Int(); got != 2048 {
				t.Fatalf("thinkingBudget = %d, want 2048; body=%s", got, doc.String())
			}
		})
	})

	t.Run("canonicalizes_snake_case_generation_config_without_duplication", func(t *testing.T) {
		t.Run("claude_sub_1024_strips_thinking_and_deduplicates", func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"generation_config":{"max_output_tokens":512,"temperature":0.2,"thinking_config":{"thinking_budget":2048,"include_thoughts":true}}}}`)
			CapAntigravityMaxOutputTokensDoc(doc, 64000, true)

			if doc.Get("request.generation_config").Exists() {
				t.Fatalf("expected request.generation_config to be canonicalized away; body=%s", doc.String())
			}
			if doc.Get("request.generationConfig.max_output_tokens").Exists() {
				t.Fatalf("expected max_output_tokens to be deleted; body=%s", doc.String())
			}
			if got := doc.Get("request.generationConfig.maxOutputTokens").Int(); got != 512 {
				t.Fatalf("maxOutputTokens = %d, want 512; body=%s", got, doc.String())
			}
			if got := doc.Get("request.generationConfig.temperature").Float(); got != 0.2 {
				t.Fatalf("temperature = %v, want 0.2; body=%s", got, doc.String())
			}
			if doc.Get("request.generationConfig.thinkingConfig").Exists() || doc.Get("request.generationConfig.thinking_config").Exists() {
				t.Fatalf("expected thinking config stripped when budget < 1024; body=%s", doc.String())
			}
		})

		t.Run("merges_both_containers_without_duplication", func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"generationConfig":{"temperature":0.4},"generation_config":{"max_output_tokens":2048,"top_p":0.9,"thinking_config":{"thinking_budget":4096}}}}`)
			CapAntigravityMaxOutputTokensDoc(doc, 64000, true)

			if doc.Get("request.generation_config").Exists() {
				t.Fatalf("expected request.generation_config to be merged and deleted; body=%s", doc.String())
			}
			if got := doc.Get("request.generationConfig.maxOutputTokens").Int(); got != 2048 {
				t.Fatalf("maxOutputTokens = %d, want 2048; body=%s", got, doc.String())
			}
			if got := doc.Get("request.generationConfig.temperature").Float(); got != 0.4 {
				t.Fatalf("temperature = %v, want 0.4; body=%s", got, doc.String())
			}
			if got := doc.Get("request.generationConfig.top_p").Float(); got != 0.9 {
				t.Fatalf("top_p = %v, want 0.9; body=%s", got, doc.String())
			}
			if got := doc.Get("request.generationConfig.thinking_config.thinking_budget").Int(); got != 2047 {
				t.Fatalf("thinking_budget = %d, want 2047; body=%s", got, doc.String())
			}
		})
	})
}

func TestSelectAntigravityRequestModel_CountTokensReroutesDeprecatedWithoutThinkingLevel(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       "ag-count-tokens-dep-select",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "token-count-dep",
			"project_id":   "project-count-dep",
		},
	}
	stored := cliproxyauth.StoreAntigravityModelCatalogWithDeprecations(
		t.Context(),
		auth,
		map[string]string{"gemini-4-hydrogen-high": "MODEL_PLACEHOLDER_M650"},
		nil,
		nil,
		map[string]string{"gemini-3.8-flash": "gemini-4-hydrogen-high"},
		map[string]string{"gemini-3.8-flash": "MODEL_PLACEHOLDER_M650"},
	)
	if !stored {
		t.Fatal("StoreAntigravityModelCatalogWithDeprecations() = false")
	}

	got := SelectAntigravityRequestModel(t.Context(), nil, auth, "gemini-3.8-flash", "gemini-3.8-flash", "openai", []byte(`{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`), true)
	if got.Level != "" {
		t.Fatalf("Level = %q, want empty", got.Level)
	}
	if got.ID != "gemini-4-hydrogen-high" || got.Enum != "MODEL_PLACEHOLDER_M650" {
		t.Fatalf("SelectAntigravityRequestModel(countTokens=true) = %+v, want ID=gemini-4-hydrogen-high Enum=MODEL_PLACEHOLDER_M650", got.AntigravityModelSelection)
	}
}

func TestApplyAntigravityRequestThinkingDoc_PreservesThinkingConfigFlags(t *testing.T) {
	tests := []struct {
		name            string
		sourceFormat    sdktranslator.Format
		reqPayload      string
		docPayload      string
		model           AntigravityRequestModel
		wantLevel       string
		wantInclude     *bool
		wantRawThoughts bool
		wantEnable      bool
	}{
		{
			name:         "snake_case_thinking_config_true_flags",
			sourceFormat: sdktranslator.FormatAntigravity,
			reqPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_thoughts":true,"include_raw_thoughts":true,"enable_thinking":true}}}}`,
			docPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_thoughts":true,"include_raw_thoughts":true,"enable_thinking":true}}}}`,
			model: AntigravityRequestModel{
				AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
					ID:              "gemini-4-carbon-high",
					MaxOutputTokens: 65536,
				},
				Level: thinking.LevelHigh,
			},
			wantLevel:       "HIGH",
			wantInclude:     boolPtr(true),
			wantRawThoughts: true,
			wantEnable:      true,
		},
		{
			name:         "snake_case_thinking_config_explicit_false_flags",
			sourceFormat: sdktranslator.FormatAntigravity,
			reqPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_thoughts":false,"include_raw_thoughts":false,"enable_thinking":false}}}}`,
			docPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_thoughts":false,"include_raw_thoughts":false,"enable_thinking":false}}}}`,
			model: AntigravityRequestModel{
				AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
					ID:              "gemini-4-carbon-high",
					MaxOutputTokens: 65536,
				},
				Level: thinking.LevelHigh,
			},
			wantLevel:       "HIGH",
			wantInclude:     boolPtr(false),
			wantRawThoughts: false,
			wantEnable:      false,
		},
		{
			name:         "snake_case_thinking_config_camel_inner_flags_without_include_thoughts",
			sourceFormat: sdktranslator.FormatAntigravity,
			reqPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinkingLevel":"HIGH","includeRawThoughts":true,"enableThinking":true}}}}`,
			docPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinkingLevel":"HIGH","includeRawThoughts":true,"enableThinking":true}}}}`,
			model: AntigravityRequestModel{
				AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
					ID:              "gemini-4-carbon-high",
					MaxOutputTokens: 65536,
				},
				Level: thinking.LevelHigh,
			},
			wantLevel:       "HIGH",
			wantRawThoughts: true,
			wantEnable:      true,
		},
		{
			name:         "gemini_source_format_with_snake_case_thinking_config",
			sourceFormat: sdktranslator.FormatGemini,
			reqPayload:   `{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_thoughts":true,"include_raw_thoughts":true,"enable_thinking":true}}}`,
			docPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_thoughts":true,"include_raw_thoughts":true,"enable_thinking":true}}}}`,
			model: AntigravityRequestModel{
				AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
					ID:              "gemini-4-carbon-high",
					MaxOutputTokens: 65536,
				},
				Level: thinking.LevelHigh,
			},
			wantLevel:       "HIGH",
			wantInclude:     boolPtr(true),
			wantRawThoughts: true,
			wantEnable:      true,
		},
		{
			name:         "empty_level_with_positive_max_output_tokens_falls_back_to_body_thinking_config",
			sourceFormat: sdktranslator.FormatAntigravity,
			reqPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_raw_thoughts":true,"enable_thinking":true}}}}`,
			docPayload:   `{"request":{"generationConfig":{"thinking_config":{"thinking_level":"HIGH","include_raw_thoughts":true,"enable_thinking":true}}}}`,
			model: AntigravityRequestModel{
				AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
					ID:              "gemini-4-carbon-high",
					MaxOutputTokens: 65536,
				},
				Level: "",
			},
			wantLevel:       "HIGH",
			wantRawThoughts: true,
			wantEnable:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.docPayload)
			req := cliproxyexecutor.Request{
				Model:   tc.model.ID,
				Payload: []byte(tc.reqPayload),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:    tc.sourceFormat,
				OriginalRequest: []byte(tc.reqPayload),
			}
			if errApply := ApplyAntigravityRequestThinkingDoc(doc, req, opts, tc.model); errApply != nil {
				t.Fatalf("ApplyAntigravityRequestThinkingDoc() error = %v", errApply)
			}
			if doc.Get("request.generationConfig.thinking_config").Exists() {
				t.Fatalf("expected request.generationConfig.thinking_config to be removed; body=%s", doc.String())
			}
			if gotLevel := doc.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); gotLevel != tc.wantLevel {
				t.Fatalf("thinkingLevel = %q, want %q; body=%s", gotLevel, tc.wantLevel, doc.String())
			}
			if tc.wantInclude != nil {
				include := doc.Get("request.generationConfig.thinkingConfig.includeThoughts")
				wantType := ojson.False
				if *tc.wantInclude {
					wantType = ojson.True
				}
				if include.Type != wantType {
					t.Fatalf("includeThoughts = %q (type=%v), want %v; body=%s", include.Raw, include.Type, *tc.wantInclude, doc.String())
				}
			}
			rawThoughts := doc.Get("request.generationConfig.thinkingConfig.includeRawThoughts")
			wantRawType := ojson.False
			if tc.wantRawThoughts {
				wantRawType = ojson.True
			}
			if rawThoughts.Type != wantRawType {
				t.Fatalf("includeRawThoughts = %q (type=%v), want %v; body=%s", rawThoughts.Raw, rawThoughts.Type, tc.wantRawThoughts, doc.String())
			}
			enableThinking := doc.Get("request.generationConfig.thinkingConfig.enableThinking")
			wantEnableType := ojson.False
			if tc.wantEnable {
				wantEnableType = ojson.True
			}
			if enableThinking.Type != wantEnableType {
				t.Fatalf("enableThinking = %q (type=%v), want %v; body=%s", enableThinking.Raw, enableThinking.Type, tc.wantEnable, doc.String())
			}
		})
	}
}

func TestAntigravityRequestModelTranslationModelInfoExplicitVetoPrecedence(t *testing.T) {
	disabled := false
	enabled := true
	homeDisabled := &registry.ModelInfo{
		ID:                 "gemini-4-neon-high",
		ContextLength:      1048576,
		SupportsWebSearch:  false,
		NativeCapabilities: &registry.NativeCapabilities{WebSearch: &disabled},
	}
	homeEnabled := &registry.ModelInfo{
		ID:                 "gemini-4-neon-high",
		ContextLength:      1048576,
		SupportsWebSearch:  true,
		NativeCapabilities: &registry.NativeCapabilities{WebSearch: &enabled},
	}

	// Snapshot true + Home explicit false on same direct target -> Home veto wins.
	snapTrue := AntigravityRequestModel{
		AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
			ID:                "gemini-4-neon-high",
			WebSearch:         true,
			WebSearchExplicit: true,
		},
	}
	reqHomeVeto := cliproxyexecutor.Request{
		Model:    "gemini-4-neon-high",
		Metadata: map[string]any{"cliproxy.resolved_home_model_info": homeDisabled},
	}
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude} {
		info := snapTrue.TranslationModelInfo(reqHomeVeto, "gemini-4-neon-high", format)
		if info == nil || info.SupportsWebSearch || info.NativeCapabilities == nil || info.NativeCapabilities.WebSearch == nil || *info.NativeCapabilities.WebSearch {
			t.Fatalf("format=%s snapshot=true home=false -> %+v, want explicit false veto", format, info)
		}
		if format != sdktranslator.FormatClaude && info.ContextLength != 1048576 {
			t.Fatalf("format=%s lost preserved ModelInfo fields: %+v", format, info)
		}
	}

	// Snapshot explicit false + Home true on same direct target -> Snapshot veto wins.
	snapFalse := AntigravityRequestModel{
		AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
			ID:                "gemini-4-neon-high",
			WebSearch:         false,
			WebSearchExplicit: true,
		},
	}
	reqHomeEnabled := cliproxyexecutor.Request{
		Model:    "gemini-4-neon-high",
		Metadata: map[string]any{"cliproxy.resolved_home_model_info": homeEnabled},
	}
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude} {
		info := snapFalse.TranslationModelInfo(reqHomeEnabled, "gemini-4-neon-high", format)
		if info == nil || info.SupportsWebSearch || info.NativeCapabilities == nil || info.NativeCapabilities.WebSearch == nil || *info.NativeCapabilities.WebSearch {
			t.Fatalf("format=%s snapshot=false home=true -> %+v, want explicit false veto", format, info)
		}
	}
	// Snapshot absent (WebSearchExplicit=false) + Home explicit false on same direct target -> Home veto wins.
	snapAbsent := AntigravityRequestModel{
		AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
			ID:                "gemini-4-neon-high",
			WebSearch:         false,
			WebSearchExplicit: false,
		},
	}
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude} {
		info := snapAbsent.TranslationModelInfo(reqHomeVeto, "gemini-4-neon-high", format)
		if info == nil || info.SupportsWebSearch || info.NativeCapabilities == nil || info.NativeCapabilities.WebSearch == nil || *info.NativeCapabilities.WebSearch {
			t.Fatalf("format=%s snapshot=absent home=false -> %+v, want explicit false veto", format, info)
		}
	}
	// Ensure Home ModelInfo was not mutated in place.
	if !homeEnabled.SupportsWebSearch || !*homeEnabled.NativeCapabilities.WebSearch {
		t.Fatal("ResolvedModelInfo was mutated in place")
	}
}

func TestApplyAntigravityRequestThinkingDoc_BareGeminiTieredStaticValidationIssue9082(t *testing.T) {
	model := AntigravityRequestModel{
		AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
			ID:                 "gemini-3.8-flash-tiered",
			BareGeminiResolved: true,
		},
		Level: thinking.LevelXHigh,
	}
	payloadXHigh := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}`)
	docXHigh := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}}`)
	// Cross-protocol Gemini -> Antigravity clamps unsupported XHIGH to static max HIGH (does not pass XHIGH through).
	reqXHigh := cliproxyexecutor.Request{Model: "gemini-3.8-flash", Payload: payloadXHigh}
	optsXHigh := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: payloadXHigh}
	if errApply := ApplyAntigravityRequestThinkingDoc(docXHigh, reqXHigh, optsXHigh, model); errApply != nil {
		t.Fatalf("ApplyAntigravityRequestThinkingDoc(gemini->antigravity, XHIGH) error = %v", errApply)
	}
	if got := docXHigh.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
		t.Fatalf("clamped thinkingLevel = %q, want HIGH; body=%s", got, docXHigh.String())
	}

	// Same-protocol Antigravity -> Antigravity rejects unsupported XHIGH against static [low, medium, high].
	payloadSameProto := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}}`)
	docSameProto := ojson.NewDoc(payloadSameProto)
	reqSameProto := cliproxyexecutor.Request{Model: "gemini-3.8-flash", Payload: payloadSameProto}
	optsSameProto := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, OriginalRequest: payloadSameProto}
	if errApply := ApplyAntigravityRequestThinkingDoc(docSameProto, reqSameProto, optsSameProto, model); errApply == nil {
		t.Fatalf("ApplyAntigravityRequestThinkingDoc(antigravity->antigravity, XHIGH) = nil, want validation error; body=%s", docSameProto.String())
	}

	modelHigh := model
	modelHigh.Level = thinking.LevelHigh
	payloadHigh := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`)
	docHigh := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}}`)
	reqHigh := cliproxyexecutor.Request{Model: "gemini-3.8-flash", Payload: payloadHigh}
	optsHigh := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: payloadHigh}
	if errApply := ApplyAntigravityRequestThinkingDoc(docHigh, reqHigh, optsHigh, modelHigh); errApply != nil {
		t.Fatalf("ApplyAntigravityRequestThinkingDoc(gemini-3.8-flash-tiered, HIGH) error = %v", errApply)
	}
	if got := docHigh.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
		t.Fatalf("thinkingLevel = %q, want HIGH; body=%s", got, docHigh.String())
	}

	// Suffix-only on bare model (no thinkingConfig in body) preserves suffix level.
	payloadNoBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	docSuffixOnly := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	reqSuffixOnly := cliproxyexecutor.Request{Model: "gemini-3.8-flash(high)", Payload: payloadNoBody}
	optsSuffixOnly := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: payloadNoBody}
	if errApply := ApplyAntigravityRequestThinkingDoc(docSuffixOnly, reqSuffixOnly, optsSuffixOnly, modelHigh); errApply != nil {
		t.Fatalf("ApplyAntigravityRequestThinkingDoc(suffix-only high) error = %v", errApply)
	}
	if got := docSuffixOnly.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
		t.Fatalf("suffix-only thinkingLevel = %q, want HIGH; body=%s", got, docSuffixOnly.String())
	}

	// Suffix overrides conflicting body thinkingLevel (suffix=low beats body=HIGH).
	modelLow := model
	modelLow.Level = thinking.LevelLow
	docSuffixWins := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}}`)
	reqSuffixWins := cliproxyexecutor.Request{Model: "gemini-3.8-flash(low)", Payload: payloadHigh}
	optsSuffixWins := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: payloadHigh}
	if errApply := ApplyAntigravityRequestThinkingDoc(docSuffixWins, reqSuffixWins, optsSuffixWins, modelLow); errApply != nil {
		t.Fatalf("ApplyAntigravityRequestThinkingDoc(suffix low vs body HIGH) error = %v", errApply)
	}
	if got := docSuffixWins.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "LOW" {
		t.Fatalf("suffix-override thinkingLevel = %q, want LOW; body=%s", got, docSuffixWins.String())
	}
}

func TestApplyAntigravityRequestThinkingDocWebSearchKeepsCallerThinking(t *testing.T) {
	tests := []struct {
		name      string
		reqModel  string
		payload   string
		level     thinking.ThinkingLevel
		wantLevel string
	}{
		{
			name:      "claude_output_config_effort_without_model_suffix",
			reqModel:  "gemini-4-neon",
			payload:   `{"model":"gemini-4-neon","output_config":{"effort":"high"},"messages":[{"role":"user","content":"q"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
			level:     thinking.LevelHigh,
			wantLevel: "HIGH",
		},
		{
			name:      "claude_effort_unsupported_by_search_model_is_normalized",
			reqModel:  "gemini-4-neon",
			payload:   `{"model":"gemini-4-neon","output_config":{"effort":"xhigh"},"messages":[{"role":"user","content":"q"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
			level:     thinking.LevelXHigh,
			wantLevel: "HIGH",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"model":"gemini-3.5-flash-lite","requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"q"}]}]}}`)
			payload := []byte(tc.payload)
			req := cliproxyexecutor.Request{Model: tc.reqModel, Payload: payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload}
			model := AntigravityRequestModel{
				AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{ID: "gemini-3.5-flash-lite"},
				Level:                     tc.level,
			}
			if errApply := ApplyAntigravityRequestThinkingDoc(doc, req, opts, model); errApply != nil {
				t.Fatalf("ApplyAntigravityRequestThinkingDoc() error = %v", errApply)
			}
			if got := doc.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != tc.wantLevel {
				t.Fatalf("thinkingLevel = %q, want %q; body=%s", got, tc.wantLevel, doc.String())
			}
		})
	}
}

func TestTranslationModelInfoNonExplicitVariantDoesNotVetoWebSearch(t *testing.T) {
	model := AntigravityRequestModel{
		AntigravityModelSelection: cliproxyauth.AntigravityModelSelection{
			ID:                "gemini-4-neon-low",
			WebSearch:         false,
			WebSearchExplicit: false,
		},
	}
	info := model.TranslationModelInfo(cliproxyexecutor.Request{}, "gemini-4-neon", sdktranslator.FormatOpenAIResponse)
	if info == nil || info.NativeCapabilities != nil && info.NativeCapabilities.WebSearch != nil {
		t.Fatalf("non-explicit variant must not report an explicit web-search capability: %+v", info)
	}
	explicit := model
	explicit.WebSearchExplicit = true
	explicitInfo := explicit.TranslationModelInfo(cliproxyexecutor.Request{}, "gemini-4-neon", sdktranslator.FormatClaude)
	if explicitInfo == nil || explicitInfo.NativeCapabilities == nil || explicitInfo.NativeCapabilities.WebSearch == nil || *explicitInfo.NativeCapabilities.WebSearch {
		t.Fatalf("explicit negative must report false: %+v", explicitInfo)
	}
}

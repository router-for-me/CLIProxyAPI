package thinking_test

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/antigravity"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/codex"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/gemini"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/openai"
)

func TestApplyThinking_NonThinkingModelStripsBlankAndNullEffortFields(t *testing.T) {
	t.Run("codex_strips_blank_effort_and_preserves_other_reasoning_fields", func(t *testing.T) {
		model := &registry.ModelInfo{ID: "gpt-no-thinking", Type: "codex"}
		body := []byte(`{"reasoning":{"effort":"   ","other":7}}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "codex", "codex", "codex", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if ojson.GetBytes(out, "reasoning.effort").Exists() {
			t.Fatalf("expected reasoning.effort to be stripped; body=%s", out)
		}
		if got := ojson.GetBytes(out, "reasoning.other").Int(); got != 7 {
			t.Fatalf("reasoning.other = %d, want 7; body=%s", got, out)
		}
	})

	t.Run("codex_strips_null_effort_and_drops_empty_reasoning", func(t *testing.T) {
		model := &registry.ModelInfo{ID: "gpt-no-thinking", Type: "codex"}
		body := []byte(`{"reasoning":{"effort":null},"input":"hi"}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "codex", "codex", "codex", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if ojson.GetBytes(out, "reasoning").Exists() {
			t.Fatalf("expected empty reasoning object to be stripped; body=%s", out)
		}
		if got := ojson.GetBytes(out, "input").String(); got != "hi" {
			t.Fatalf("input = %q, want hi; body=%s", got, out)
		}
	})

	t.Run("openai_strips_null_and_blank_reasoning_effort", func(t *testing.T) {
		model := &registry.ModelInfo{ID: "gpt-no-thinking", Type: "openai"}
		for _, raw := range []string{
			`{"reasoning_effort":null,"messages":[]}`,
			`{"reasoning_effort":"   ","messages":[]}`,
		} {
			body := []byte(raw)
			out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "openai", "openai", "openai", model)
			if errApply != nil {
				t.Fatalf("ApplyThinkingWithModelInfo(%s) error = %v", raw, errApply)
			}
			if ojson.GetBytes(out, "reasoning_effort").Exists() {
				t.Fatalf("expected reasoning_effort to be stripped for %s; body=%s", raw, out)
			}
		}
	})

	t.Run("claude_strips_null_budget_thinking_object", func(t *testing.T) {
		model := &registry.ModelInfo{ID: "claude-no-thinking", Type: "claude"}
		body := []byte(`{"thinking":{"budget_tokens":null},"messages":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "claude", "claude", "claude", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if ojson.GetBytes(out, "thinking").Exists() {
			t.Fatalf("expected thinking to be stripped; body=%s", out)
		}
	})
}

func TestApplyThinking_UserDefinedModelPreservesCustomLevelCasing(t *testing.T) {
	t.Run("openai_user_defined_preserves_custom_vendor_level", func(t *testing.T) {
		model := &registry.ModelInfo{ID: "custom-openai-vendor", Type: "openai", UserDefined: true}
		body := []byte(`{"reasoning_effort":"VendorFast","messages":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "openai", "openai", "openai", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if got := ojson.GetBytes(out, "reasoning_effort").String(); got != "VendorFast" {
			t.Fatalf("reasoning_effort = %q, want VendorFast; body=%s", got, out)
		}
	})

	t.Run("codex_user_defined_preserves_custom_vendor_level", func(t *testing.T) {
		model := &registry.ModelInfo{ID: "custom-codex-vendor", Type: "codex", UserDefined: true}
		body := []byte(`{"reasoning":{"effort":"VendorFast"},"input":"hi"}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "codex", "codex", "codex", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if got := ojson.GetBytes(out, "reasoning.effort").String(); got != "VendorFast" {
			t.Fatalf("reasoning.effort = %q, want VendorFast; body=%s", got, out)
		}
	})

	t.Run("gemini_user_defined_preserves_custom_vendor_level", func(t *testing.T) {
		model := &registry.ModelInfo{ID: "custom-gemini-vendor", Type: "gemini", UserDefined: true}
		body := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"VendorFast"}}}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "gemini", "gemini", "gemini", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if got := ojson.GetBytes(out, "generationConfig.thinkingConfig.thinkingLevel").String(); got != "VendorFast" {
			t.Fatalf("thinkingLevel = %q, want VendorFast; body=%s", got, out)
		}
	})
}

func TestApplyThinking_NullAndCaseInsensitiveEndToEnd(t *testing.T) {
	t.Run("codex_null_and_blank_effort_passthrough_without_400", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "gpt-codex-level",
			Type: "codex",
			Thinking: &registry.ThinkingSupport{
				ZeroAllowed:    true,
				DynamicAllowed: true,
				Levels:         []string{"low", "medium", "high"},
			},
		}
		for _, raw := range []string{
			`{"reasoning":{"effort":null},"input":"hi"}`,
			`{"reasoning":{"effort":"   "},"input":"hi"}`,
		} {
			body := []byte(raw)
			if _, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "codex", "codex", "codex", model); errApply != nil {
				t.Fatalf("ApplyThinkingWithModelInfo(%s) unexpected error = %v", raw, errApply)
			}
		}
	})

	t.Run("claude_enabled_with_null_budget_does_not_disable_thinking", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "claude-budget-model",
			Type: "claude",
			Thinking: &registry.ThinkingSupport{
				Min:            1024,
				Max:            32768,
				ZeroAllowed:    true,
				DynamicAllowed: true,
			},
		}
		body := []byte(`{"thinking":{"type":"enabled","budget_tokens":null},"messages":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "claude", "claude", "claude", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if got := ojson.GetBytes(out, "thinking.type").String(); got != "enabled" {
			t.Fatalf("thinking.type = %q, want enabled; body=%s", got, out)
		}
	})
}

func TestApplyThinking_GeminiNumericProtoJSONLevel(t *testing.T) {
	t.Run("gemini_level_model_maps_numeric_enum_to_canonical_string", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "gemini-test-level",
			Type: "gemini",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"minimal", "low", "medium", "high"},
			},
		}
		body := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":3}},"contents":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "gemini", "gemini", "gemini", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		got := ojson.GetBytes(out, "generationConfig.thinkingConfig.thinkingLevel")
		if got.Type != ojson.String || got.String() != "high" {
			t.Fatalf("thinkingLevel = (%v, %q), want (String, %q); body=%s", got.Type, got.Raw, "high", out)
		}
	})

	t.Run("gemini_budget_only_model_converts_numeric_enum_to_budget", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "gemini-test-budget",
			Type: "gemini",
			Thinking: &registry.ThinkingSupport{
				Min:            1024,
				Max:            32768,
				ZeroAllowed:    true,
				DynamicAllowed: true,
			},
		}
		body := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":3}},"contents":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "gemini", "gemini", "gemini", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if ojson.GetBytes(out, "generationConfig.thinkingConfig.thinkingLevel").Exists() {
			t.Fatalf("expected thinkingLevel to be replaced by thinkingBudget; body=%s", out)
		}
		if got := ojson.GetBytes(out, "generationConfig.thinkingConfig.thinkingBudget").Int(); got != 24576 {
			t.Fatalf("thinkingBudget = %d, want 24576; body=%s", got, out)
		}
	})

	t.Run("antigravity_level_model_maps_numeric_100_snake_case_to_XHIGH", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "gemini-4-neon-test",
			Type: "antigravity",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh"},
			},
		}
		body := []byte(`{"request":{"generation_config":{"thinking_config":{"thinking_level":100}},"contents":[]}}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "antigravity", "antigravity", "antigravity", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		got := ojson.GetBytes(out, "request.generationConfig.thinkingConfig.thinkingLevel")
		if got.Type != ojson.String || got.String() != "XHIGH" {
			t.Fatalf("thinkingLevel = (%v, %q), want (String, %q); body=%s", got.Type, got.Raw, "XHIGH", out)
		}
	})

	t.Run("gemini_zero_unspecified_falls_back_to_thinkingBudget", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "gemini-test-level",
			Type: "gemini",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"minimal", "low", "medium", "high"},
			},
		}
		body := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":0,"thinkingBudget":8192}},"contents":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "gemini", "gemini", "gemini", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		got := ojson.GetBytes(out, "generationConfig.thinkingConfig.thinkingLevel")
		if got.Type != ojson.String || got.String() != "medium" {
			t.Fatalf("thinkingLevel = (%v, %q), want (String, %q); body=%s", got.Type, got.Raw, "medium", out)
		}
	})

	t.Run("gemini_snake_case_with_sibling_params_merges_into_single_generationConfig", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "gemini-test-level",
			Type: "gemini",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"minimal", "low", "medium", "high"},
			},
		}
		body := []byte(`{"generation_config":{"temperature":0.7,"thinking_config":{"thinking_level":3}},"contents":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "gemini", "gemini", "gemini", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if ojson.GetBytes(out, "generation_config").Exists() {
			t.Fatalf("expected duplicate generation_config container to be removed; body=%s", out)
		}
		if temp := ojson.GetBytes(out, "generationConfig.temperature"); temp.Type != ojson.Number || temp.Float() != 0.7 {
			t.Fatalf("generationConfig.temperature = (%v, %q), want (Number, 0.7); body=%s", temp.Type, temp.Raw, out)
		}
		got := ojson.GetBytes(out, "generationConfig.thinkingConfig.thinkingLevel")
		if got.Type != ojson.String || got.String() != "high" {
			t.Fatalf("thinkingLevel = (%v, %q), want (String, %q); body=%s", got.Type, got.Raw, "high", out)
		}
	})

	t.Run("gemini_snake_case_merge_preserves_canonical_precedence_and_non_object_reset", func(t *testing.T) {
		model := &registry.ModelInfo{
			ID:   "gemini-test-level",
			Type: "gemini",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"minimal", "low", "medium", "high"},
			},
		}
		body := []byte(`{"generationConfig":{"temperature":0.2},"generation_config":{"temperature":0.9,"top_p":0.8,"thinking_config":{"thinking_level":3}},"contents":[]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, model.ID, "gemini", "gemini", "gemini", model)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		if ojson.GetBytes(out, "generation_config").Exists() {
			t.Fatalf("expected duplicate generation_config container to be removed; body=%s", out)
		}
		if temp := ojson.GetBytes(out, "generationConfig.temperature"); temp.Type != ojson.Number || temp.Float() != 0.2 {
			t.Fatalf("generationConfig.temperature = (%v, %q), want canonical 0.2; body=%s", temp.Type, temp.Raw, out)
		}
		if topP := ojson.GetBytes(out, "generationConfig.top_p"); topP.Type != ojson.Number || topP.Float() != 0.8 {
			t.Fatalf("generationConfig.top_p = (%v, %q), want merged 0.8; body=%s", topP.Type, topP.Raw, out)
		}
		got := ojson.GetBytes(out, "generationConfig.thinkingConfig.thinkingLevel")
		if got.Type != ojson.String || got.String() != "high" {
			t.Fatalf("thinkingLevel = (%v, %q), want (String, %q); body=%s", got.Type, got.Raw, "high", out)
		}

		nonObjBody := []byte(`{"generationConfig":null,"generation_config":{"temperature":0.6,"thinking_config":{"thinking_level":2}},"contents":[]}`)
		outNonObj, errNonObj := thinking.ApplyThinkingWithModelInfo(nonObjBody, nonObjBody, model.ID, "gemini", "gemini", "gemini", model)
		if errNonObj != nil {
			t.Fatalf("ApplyThinkingWithModelInfo(non-object) error = %v", errNonObj)
		}
		if ojson.GetBytes(outNonObj, "generation_config").Exists() {
			t.Fatalf("expected duplicate generation_config container to be removed; body=%s", outNonObj)
		}
		if temp := ojson.GetBytes(outNonObj, "generationConfig.temperature"); temp.Type != ojson.Number || temp.Float() != 0.6 {
			t.Fatalf("generationConfig.temperature = (%v, %q), want 0.6; body=%s", temp.Type, temp.Raw, outNonObj)
		}
		gotNonObj := ojson.GetBytes(outNonObj, "generationConfig.thinkingConfig.thinkingLevel")
		if gotNonObj.Type != ojson.String || gotNonObj.String() != "medium" {
			t.Fatalf("thinkingLevel = (%v, %q), want (String, %q); body=%s", gotNonObj.Type, gotNonObj.Raw, "medium", outNonObj)
		}
	})
}

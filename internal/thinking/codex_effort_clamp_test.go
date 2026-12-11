package thinking_test

import (
	"errors"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
	codexthinking "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/codex"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/gemini"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/interactions"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/openai"
)

func TestPersistentLevelParsingAndConversions(t *testing.T) {
	lvl, ok := thinking.ParseLevelSuffix("persistent")
	if !ok || lvl != thinking.LevelPersistent {
		t.Fatalf("ParseLevelSuffix(persistent) = (%q, %v), want (%q, true)", lvl, ok, thinking.LevelPersistent)
	}
	if _, okUltra := thinking.ParseLevelSuffix("ultra"); okUltra {
		t.Fatalf("ParseLevelSuffix(ultra) = true, want false")
	}

	budget, okBudget := thinking.ConvertLevelToBudget("persistent")
	if !okBudget || budget != 128000 {
		t.Fatalf("ConvertLevelToBudget(persistent) = (%d, %v), want (128000, true)", budget, okBudget)
	}

	if got, okClaude := thinking.MapToClaudeEffort("persistent", true); !okClaude || got != "max" {
		t.Fatalf("MapToClaudeEffort(persistent, true) = (%q, %v), want (max, true)", got, okClaude)
	}
	if got, okClaude := thinking.MapToClaudeEffort("persistent", false); !okClaude || got != "high" {
		t.Fatalf("MapToClaudeEffort(persistent, false) = (%q, %v), want (high, true)", got, okClaude)
	}
	if got, okClaude := thinking.MapToClaudeEffort("ultra", true); !okClaude || got != "max" {
		t.Fatalf("MapToClaudeEffort(ultra, true) = (%q, %v), want (max, true)", got, okClaude)
	}

	for _, tc := range []struct {
		in      string
		want    string
		clamped bool
	}{
		{in: "persistent", want: "max", clamped: true},
		{in: " PERSISTENT ", want: "max", clamped: true},
		{in: "ultra", want: "max", clamped: true},
		{in: "Ultra", want: "max", clamped: true},
		{in: "max", want: "max", clamped: false},
		{in: "xhigh", want: "xhigh", clamped: false},
	} {
		got, clamped := thinking.NormalizeCodexUpstreamEffort(tc.in)
		if got != tc.want || clamped != tc.clamped {
			t.Fatalf("NormalizeCodexUpstreamEffort(%q) = (%q, %v), want (%q, %v)", tc.in, got, clamped, tc.want, tc.clamped)
		}
	}
}

func TestCodexClampsClientOnlyPersistentAndUltraEfforts(t *testing.T) {
	t.Run("unregistered model clamps responses, chat, and suffix persistent to max", func(t *testing.T) {
		respBody := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"persistent"},"input":"hi"}`)
		outResp, errResp := thinking.ApplyThinking(respBody, "gpt-6.3-astra", "openai-response", "codex", "codex")
		if errResp != nil {
			t.Fatalf("ApplyThinking(responses persistent) error = %v", errResp)
		}
		if got := ojson.GetBytes(outResp, "reasoning.effort").String(); got != "max" {
			t.Fatalf("responses reasoning.effort = %q, want max; body=%s", got, outResp)
		}

		chatBody := []byte(`{"model":"gpt-6.3-astra","reasoning_effort":"persistent","messages":[{"role":"user","content":"hi"}]}`)
		outChat, errChat := thinking.ApplyThinking(chatBody, "gpt-6.3-astra", "openai", "codex", "codex")
		if errChat != nil {
			t.Fatalf("ApplyThinking(chat persistent) error = %v", errChat)
		}
		if got := ojson.GetBytes(outChat, "reasoning.effort").String(); got != "max" {
			t.Fatalf("chat->codex reasoning.effort = %q, want max; body=%s", got, outChat)
		}

		suffixBody := []byte(`{"model":"gpt-6.3-astra(persistent)","input":"hi"}`)
		outSuffix, errSuffix := thinking.ApplyThinking(suffixBody, "gpt-6.3-astra(persistent)", "openai-response", "codex", "codex")
		if errSuffix != nil {
			t.Fatalf("ApplyThinking(suffix persistent) error = %v", errSuffix)
		}
		if got := ojson.GetBytes(outSuffix, "reasoning.effort").String(); got != "max" {
			t.Fatalf("suffix reasoning.effort = %q, want max; body=%s", got, outSuffix)
		}
	})

	t.Run("registered max-capable model clamps top-level and configuration_update ultra/persistent to max", func(t *testing.T) {
		modelInfo := &registry.ModelInfo{
			ID:                         "gpt-6.2-astra",
			Type:                       "codex",
			SupportConfigurationUpdate: true,
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh", "max"},
			},
		}
		body := []byte(`{"model":"gpt-6.2-astra","reasoning":{"effort":"ultra"},"input":[{"type":"configuration_update","reasoning":{"effort":"persistent"}},{"role":"user","content":"hi"}]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "gpt-6.2-astra", "openai-response", "codex", "codex", modelInfo)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo error = %v", errApply)
		}
		if got := ojson.GetBytes(out, "reasoning.effort").String(); got != "max" {
			t.Fatalf("reasoning.effort = %q, want max; body=%s", got, out)
		}
		if got := ojson.GetBytes(out, "input.0.reasoning.effort").String(); got != "max" {
			t.Fatalf("input.0.reasoning.effort = %q, want max; body=%s", got, out)
		}
	})

	t.Run("registered model listing persistent in catalog levels still clamps wire effort to max", func(t *testing.T) {
		modelInfo := &registry.ModelInfo{
			ID:                         "gpt-6.3-astra",
			Type:                       "codex",
			SupportConfigurationUpdate: true,
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh", "max", "persistent"},
			},
		}
		body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"persistent"},"input":[{"type":"configuration_update","reasoning":{"effort":"persistent"}},{"role":"user","content":"hi"}]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "gpt-6.3-astra", "openai-response", "codex", "codex", modelInfo)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo error = %v", errApply)
		}
		if got := ojson.GetBytes(out, "reasoning.effort").String(); got != "max" {
			t.Fatalf("reasoning.effort = %q, want max; body=%s", got, out)
		}
		if got := ojson.GetBytes(out, "input.0.reasoning.effort").String(); got != "max" {
			t.Fatalf("input.0.reasoning.effort = %q, want max; body=%s", got, out)
		}
	})

	t.Run("non-max Codex model still rejects persistent and ultra", func(t *testing.T) {
		modelInfo := &registry.ModelInfo{
			ID:                         "gpt-5.4",
			Type:                       "codex",
			SupportConfigurationUpdate: true,
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high", "xhigh"},
			},
		}
		for _, effort := range []string{"persistent", "ultra"} {
			body := []byte(`{"model":"gpt-5.4","reasoning":{"effort":"` + effort + `"},"input":[{"role":"user","content":"hi"}]}`)
			_, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "gpt-5.4", "openai-response", "codex", "codex", modelInfo)
			var thinkingErr *thinking.ThinkingError
			if !errors.As(errApply, &thinkingErr) || thinkingErr.Code != thinking.ErrLevelNotSupported {
				t.Fatalf("effort %q error = %v, want ThinkingError(%s)", effort, errApply, thinking.ErrLevelNotSupported)
			}
		}
	})

	t.Run("direct codex applier clamps ultra and persistent for user-defined models", func(t *testing.T) {
		applier := codexthinking.NewApplier()
		for _, level := range []thinking.ThinkingLevel{thinking.LevelPersistent, thinking.ThinkingLevel("ultra")} {
			doc := ojson.NewDocString(`{"model":"custom-model","input":"hi"}`)
			if errApply := applier.ApplyDoc(doc, thinking.ThinkingConfig{Mode: thinking.ModeLevel, Level: level}, nil); errApply != nil {
				t.Fatalf("ApplyDoc(%q) error = %v", level, errApply)
			}
			if got := doc.Get("reasoning.effort").String(); got != "max" {
				t.Fatalf("ApplyDoc(%q) reasoning.effort = %q, want max", level, got)
			}
		}
	})

	t.Run("cross-provider codex persistent and ultra downgrade cleanly to Claude, Gemini, and Interactions", func(t *testing.T) {
		claudeModel := &registry.ModelInfo{
			ID:   "claude-opus-5-5",
			Type: "claude",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high", "max"},
			},
		}
		geminiModel := &registry.ModelInfo{
			ID:   "gemini-3-pro",
			Type: "gemini",
			Thinking: &registry.ThinkingSupport{
				Levels: []string{"low", "medium", "high"},
			},
		}
		for _, effort := range []string{"persistent", "ultra"} {
			src := []byte(`{"model":"claude-opus-5-5","reasoning":{"effort":"` + effort + `"},"input":"hi"}`)
			claudeOut, errClaude := thinking.ApplyThinkingWithModelInfo([]byte(`{"model":"claude-opus-5-5"}`), src, "claude-opus-5-5", "openai-response", "claude", "claude", claudeModel)
			if errClaude != nil {
				t.Fatalf("codex->claude (%s) error = %v", effort, errClaude)
			}
			if got := ojson.GetBytes(claudeOut, "output_config.effort").String(); got != "max" {
				t.Fatalf("codex->claude (%s) output_config.effort = %q, want max; body=%s", effort, got, claudeOut)
			}

			geminiSrc := []byte(`{"model":"gemini-3-pro","reasoning":{"effort":"` + effort + `"},"input":"hi"}`)
			geminiOut, errGemini := thinking.ApplyThinkingWithModelInfo([]byte(`{"model":"gemini-3-pro"}`), geminiSrc, "gemini-3-pro", "openai-response", "gemini", "gemini", geminiModel)
			if errGemini != nil {
				t.Fatalf("codex->gemini (%s) error = %v", effort, errGemini)
			}
			if got := ojson.GetBytes(geminiOut, "generationConfig.thinkingConfig.thinkingLevel").String(); got != "high" {
				t.Fatalf("codex->gemini (%s) thinkingLevel = %q, want high; body=%s", effort, got, geminiOut)
			}

			interOut, errInter := thinking.ApplyThinkingWithModelInfo([]byte(`{"model":"gemini-3-pro"}`), geminiSrc, "gemini-3-pro", "openai-response", "interactions", "interactions", geminiModel)
			if errInter != nil {
				t.Fatalf("codex->interactions (%s) error = %v", effort, errInter)
			}
			if got := ojson.GetBytes(interOut, "generation_config.thinking_level").String(); got != "high" {
				t.Fatalf("codex->interactions (%s) thinking_level = %q, want high; body=%s", effort, got, interOut)
			}
		}
	})
}

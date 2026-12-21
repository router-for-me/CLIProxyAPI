package executor

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestClaude56ModelPredicates(t *testing.T) {
	cases := []struct {
		model      string
		wantOpus   bool
		wantSonnet bool
	}{
		{model: "claude-opus-5-6", wantOpus: true},
		{model: "claude-opus-5-6-20261221", wantOpus: true},
		{model: "claude-opus-5-6[1m]", wantOpus: true},
		{model: "anthropic/claude-opus-5-6", wantOpus: true},
		{model: "claude-sonnet-5-6", wantSonnet: true},
		{model: "claude-sonnet-5-6-20261221", wantSonnet: true},
		{model: "claude-sonnet-5-6[1m]", wantSonnet: true},
		{model: "anthropic/claude-sonnet-5-6", wantSonnet: true},
		{model: "claude-opus-5-60"},
		{model: "claude-sonnet-5-60"},
		{model: "claude-opus-5-5"},
		{model: "claude-sonnet-5-5"},
		{model: "claude-haiku-5-5"},
	}
	for _, tc := range cases {
		if got := isClaudeOpus56Model(tc.model); got != tc.wantOpus {
			t.Fatalf("isClaudeOpus56Model(%q) = %t, want %t", tc.model, got, tc.wantOpus)
		}
		if got := isClaudeSonnet56Model(tc.model); got != tc.wantSonnet {
			t.Fatalf("isClaudeSonnet56Model(%q) = %t, want %t", tc.model, got, tc.wantSonnet)
		}
		if !tc.wantOpus && !tc.wantSonnet {
			continue
		}
		if isClaudeSonnet5Model(tc.model) {
			t.Fatalf("isClaudeSonnet5Model(%q) = true, want false", tc.model)
		}
		if !isClaudePreservedThinkingModel(tc.model) {
			t.Fatalf("isClaudePreservedThinkingModel(%q) = false, want true", tc.model)
		}
		if !claudeModelUsesProgressDisplay(tc.model) {
			t.Fatalf("claudeModelUsesProgressDisplay(%q) = false, want true", tc.model)
		}
		if !claudeModelHasPerTurnEffort(tc.model) {
			t.Fatalf("claudeModelHasPerTurnEffort(%q) = false, want true", tc.model)
		}
		if !claudeModelHasPerTurnTiming(tc.model) {
			t.Fatalf("claudeModelHasPerTurnTiming(%q) = false, want true", tc.model)
		}
		if !claudeThinkingTypeAcceptsBlockBinding(tc.model, "adaptive") {
			t.Fatalf("claudeThinkingTypeAcceptsBlockBinding(%q, adaptive) = false, want true", tc.model)
		}
		for _, thinkingType := range []string{"enabled", "disabled", "between_tools"} {
			if claudeThinkingTypeAcceptsBlockBinding(tc.model, thinkingType) {
				t.Fatalf("claudeThinkingTypeAcceptsBlockBinding(%q, %s) = true, want false", tc.model, thinkingType)
			}
		}
	}

	for _, model := range []string{"claude-sonnet-5", "claude-sonnet-5-20260401", "claude-sonnet-5[1m]"} {
		if !isClaudeSonnet5Model(model) {
			t.Fatalf("isClaudeSonnet5Model(%q) = false, want true", model)
		}
		if isClaudeSonnet56Model(model) {
			t.Fatalf("isClaudeSonnet56Model(%q) = true, want false", model)
		}
	}
}

func TestClaude56CLIBetas(t *testing.T) {
	const constants = "claude-code-20250219,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,context-management-2025-06-27,prompt-caching-scope-2026-01-05"
	const want = constants + ",per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,tool-provenance-2026-10-26," +
		"thinking-token-count-2026-05-13,mid-conversation-system-clear-at-2026-08-21,effort-2025-11-24,thinking-binding-controls-2026-08-01"

	for _, model := range []string{
		"claude-opus-5-6",
		"claude-opus-5-6-20261221",
		"claude-opus-5-6[1m]",
		"claude-sonnet-5-6",
		"claude-sonnet-5-6-20261221",
		"claude-sonnet-5-6[1m]",
	} {
		if got := claudeCodeCLIBetas([]byte(`{"model":"`+model+`"}`), nil, false); got != want {
			t.Fatalf("claudeCodeCLIBetas(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestClaude56ThinkingOnlyAdaptiveAcceptsBlockBinding(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		for _, tc := range []struct {
			name        string
			thinking    string
			wantBinding bool
		}{
			{name: "adaptive", thinking: `{"type":"adaptive"}`, wantBinding: true},
			{name: "enabled", thinking: `{"type":"enabled","budget_tokens":2048}`, wantBinding: false},
			{name: "disabled", thinking: `{"type":"disabled"}`, wantBinding: false},
			{name: "between_tools", thinking: `{"type":"between_tools"}`, wantBinding: false},
		} {
			t.Run(model+"_"+tc.name, func(t *testing.T) {
				payload := []byte(`{"model":"` + model + `","thinking":` + tc.thinking + `, "messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"earlier","signature":"` + preservedThinkingTestSignature + `"}]},{"role":"user","content":"continue"}]}`)
				seenBody, _ := runClaudeExecutorCapture(t, nil, "", false, model, payload)
				hasBinding := ojson.GetBytes(seenBody, "thinking.block_binding").Exists()
				if hasBinding != tc.wantBinding {
					t.Fatalf("thinking.block_binding exists = %t, want %t; body=%s", hasBinding, tc.wantBinding, seenBody)
				}
			})
		}
	}
}

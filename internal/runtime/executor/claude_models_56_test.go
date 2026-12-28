package executor

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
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

func claude56SignedThinkingDoc(t *testing.T, model, thinking string) *ojson.Doc {
	t.Helper()
	doc := ojson.NewDoc(preservedThinkingReplayPayload(model))
	if errSet := doc.SetRaw("thinking", thinking); errSet != nil {
		t.Fatal(errSet)
	}
	return doc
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
				doc := claude56SignedThinkingDoc(t, model, tc.thinking)
				if got := applyClaudePreservedThinkingBindingDoc(doc); got != tc.wantBinding {
					t.Fatalf("applyClaudePreservedThinkingBindingDoc() = %t, want %t; body=%s", got, tc.wantBinding, doc.String())
				}
				if !tc.wantBinding {
					if got := doc.Get("thinking").Raw; got != tc.thinking {
						t.Fatalf("thinking = %s, want unchanged %s", got, tc.thinking)
					}
					return
				}
				if got := doc.Get("thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
					t.Fatalf("thinking.block_binding.prefix_mismatch_behavior = %q, want drop_block", got)
				}
			})
		}
	}
}

func TestClaude56ThinkingNormalizesBeforeBlockBinding(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		t.Run(model, func(t *testing.T) {
			clientID := t.Name()
			reg.RegisterClient(clientID, "claude", []*registry.ModelInfo{{
				ID:   model,
				Type: "claude",
				Thinking: &registry.ThinkingSupport{
					Levels:         []string{"low", "medium", "high", "xhigh", "max"},
					ZeroAllowed:    false,
					DynamicAllowed: true,
				},
			}})
			t.Cleanup(func() { reg.UnregisterClient(clientID) })

			for _, tc := range []struct {
				name       string
				thinking   string
				wantEffort string
			}{
				{name: "enabled", thinking: `{"type":"enabled","budget_tokens":2048}`, wantEffort: "medium"},
				{name: "disabled", thinking: `{"type":"disabled"}`, wantEffort: "low"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					doc := claude56SignedThinkingDoc(t, model, tc.thinking)
					body, _ := runClaudeExecutorCapture(t, nil, "", false, model, doc.Bytes())
					thinking := ojson.GetBytes(body, "thinking")
					if got := thinking.Get("type").String(); got != "adaptive" {
						t.Fatalf("thinking.type = %q, want adaptive; body=%s", got, body)
					}
					if got := ojson.GetBytes(body, "output_config.effort").String(); got != tc.wantEffort {
						t.Fatalf("output_config.effort = %q, want %q; body=%s", got, tc.wantEffort, body)
					}
					if thinking.Get("budget_tokens").Exists() {
						t.Fatalf("unexpected thinking.budget_tokens; body=%s", body)
					}
					if got := thinking.Get("block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
						t.Fatalf("thinking.block_binding.prefix_mismatch_behavior = %q, want drop_block; body=%s", got, body)
					}
				})
			}
		})
	}
}

func TestClaude56DefaultFingerprintBaselineMeets21354(t *testing.T) {
	// Anthropic rejects these models for Claude Code releases before 2.1.354.
	version := helps.DefaultClaudeVersion(context.Background(), nil)
	if patch, ok := helps.ParseClaudeCodeVersion(defaultClaudeUserAgent()); !ok || patch < 354 {
		t.Fatalf("DefaultClaudeVersion() = %q, want 2.1.354 or newer", version)
	}

	const userText = "hello 5.6"
	wantFP := computeFingerprint(userText, version)
	wantBillingPrefix := "x-anthropic-billing-header: cc_version=" + version + "." + wantFP + "; cc_entrypoint=cli;"

	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		t.Run(model, func(t *testing.T) {
			payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"` + userText + `"}]}`)
			body, headers := runClaudeExecutorCapture(t, nil, "always", false, model, payload)

			if got, want := headers.Get("User-Agent"), defaultClaudeUserAgent(); got != want {
				t.Fatalf("User-Agent = %q, want %q", got, want)
			}
			gotBilling := ojson.GetBytes(body, "system.0.text").String()
			if !strings.HasPrefix(gotBilling, wantBillingPrefix) {
				t.Fatalf("system.0.text = %q, want prefix %q", gotBilling, wantBillingPrefix)
			}
		})
	}

	// Ensure existing native Claude Code 2.1.351 clients remain accepted under a newer baseline.
	nativeHeaders := http.Header{
		"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219"},
	}
	nativePayload := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000000\",\"account_uuid\":\"\",\"session_id\":\"11111111-2222-4333-8444-555555555555\"}"}}`)
	if det := helps.DetectClaudeCodeRequest(nativeHeaders, nativePayload, false); !det.Confirmed {
		t.Fatalf("DetectClaudeCodeRequest(2.1.351) confirmed = false, want true to preserve 2.1.321+ compatibility")
	}
}

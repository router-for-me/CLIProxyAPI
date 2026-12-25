package helps

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestResolveDevinServiceTier(t *testing.T) {
	for _, tc := range []struct{ model, tier, want string }{
		{"gpt-6-astra(high)", "default", "gpt-6-astra-high"},
		{"gpt-6-astra(high)", "auto", "gpt-6-astra-high"},
		{"gpt-5.5", "priority", "gpt-5-5-low-priority"},
		{"gpt-6-astra(high)", "fast", "gpt-6-astra-high-priority"},
		{"claude-opus-5-5(max)", "fast", "claude-opus-5-5-max-fast"},
		{"swe-2-1(high)", "fast", "swe-2-1-high-lightning"},
		{"swe-2-1(high-fast)", "fast", "swe-2-1-high-lightning"},
		{"swe-2-1(high-fast)", "priority", "swe-2-1-high-lightning"},
		{"swe-2-1-priority", "fast", ""},
		{"swe-2-lightning", "fast", "swe-2-high-lightning"},
		{"swe-1-7", "fast", ""},
		{"claude-sonnet-5-5", "fast", ""},
		{"claude-sonnet-5-5(high-fast)", "priority", ""},
		{"claude-sonnet-5-5(high-fast)", "", "claude-sonnet-5-5-high-fast"},
		{"gpt-5-4-mini(high)", "fast", ""},
		{"gpt-5-4-mini(high-fast)", "fast", ""},
		{"gpt-6-astra-high-priority", "fast", "gpt-6-astra-high-priority"},
		{"swe-2-low-lightning", "priority", ""},
		{"claude-opus-5(high-fast)", "priority", "claude-opus-5-high-fast"},
		{"swe-2-1-priority", "", "swe-2-1-priority"},
		{"swe-2-1-priority", "default", "swe-2-1-priority"},
		{"swe-2-1-priority", "priority", ""},
		{"swe-2-1-high-priority", "priority", ""},
		{"swe-2-1", "ultrafast", ""},
		{"swe-2-flash(max)", "priority", "swe-2-flash-max-lightning"},
		{"swe-2(low)", "priority", "swe-2-medium-lightning"},
		{"swe-2-lightning", "priority", "swe-2-high-lightning"},
		{"claude-opus-5(high-fast)", "default", ""},
		{"gpt-6-astra", "ultrafast", ""},
		{"gemini-4-carbon", "priority", ""},
		{"swe-2", "flex", ""},
	} {
		t.Run(tc.model+"/"+tc.tier, func(t *testing.T) {
			uid := ResolveDevinChatModelUID(tc.model, "", 0)
			got, err := ResolveDevinServiceTier(uid, tc.tier)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("UID = %q, err = %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestDevinFastThinkingLevels(t *testing.T) {
	for _, tc := range []struct{ model, level, want string }{
		{"gpt-6-3-astra(high-fast)", "low", "gpt-6-3-astra-high-priority"},
		{"gpt-5-5", "fast", "gpt-5-5-low-priority"},
		{"gpt-5-5", "max-fast", "gpt-5-5-xhigh-priority"},
		{"swe-2-1(fast)", "low", "swe-2-1-high-lightning"},
		{"swe-2-1", "low-fast", "swe-2-1-low-lightning"},
		{"swe-2-flash:max-fast", "", "swe-2-flash-max-lightning"},
		{"swe-2-lightning", "medium-fast", "swe-2-medium-lightning"},
	} {
		t.Run(tc.model+"/"+tc.level, func(t *testing.T) {
			if uid := ResolveDevinChatModelUID("devin/"+tc.model, tc.level, 0); uid != tc.want {
				t.Fatalf("UID = %q, want %q", uid, tc.want)
			}
		})
	}
}

func TestResolveDevinChatModelUID(t *testing.T) {
	tests := []struct {
		name          string
		rawModel      string
		thinkingLevel string
		budgetTokens  int
		want          string
	}{
		{
			name:     "direct full UID unchanged",
			rawModel: "claude-fable-5-1-max",
			want:     "claude-fable-5-1-max",
		},
		{
			name:     "direct swe-2-flash-high unchanged",
			rawModel: "swe-2-flash-high",
			want:     "swe-2-flash-high",
		},
		{
			name:          "swe-2-flash default to high when no effort",
			rawModel:      "swe-2-flash",
			thinkingLevel: "",
			want:          "swe-2-flash-high",
		},
		{
			name:          "swe-2-flash with medium effort",
			rawModel:      "swe-2-flash",
			thinkingLevel: "medium",
			want:          "swe-2-flash-medium",
		},
		{
			name:          "swe-2-flash with max effort suffix",
			rawModel:      "swe-2-flash(max)",
			thinkingLevel: "",
			want:          "swe-2-flash-max",
		},
		{
			name:          "devin/swe-2-flash with colon medium",
			rawModel:      "devin/swe-2-flash:medium",
			thinkingLevel: "",
			want:          "swe-2-flash-medium",
		},
		{
			name:          "zero suffix overrides body effort and budget",
			rawModel:      "devin/MODEL_GPT_5_2(0)",
			thinkingLevel: "high",
			budgetTokens:  32768,
			want:          "MODEL_GPT_5_2_NONE",
		},
		{
			name:     "direct swe-2-high unchanged",
			rawModel: "swe-2-high",
			want:     "swe-2-high",
		},
		{
			name:          "swe-2 default to high when no effort",
			rawModel:      "swe-2",
			thinkingLevel: "",
			want:          "swe-2-high",
		},
		{
			name:          "swe-2 clamp minimal to medium",
			rawModel:      "swe-2",
			thinkingLevel: "minimal",
			want:          "swe-2-medium",
		},
		{
			name:          "swe-2 clamp low to medium",
			rawModel:      "swe-2",
			thinkingLevel: "low",
			want:          "swe-2-medium",
		},
		{
			name:          "swe-2 with xhigh maps to high on a tie",
			rawModel:      "swe-2",
			thinkingLevel: "xhigh",
			want:          "swe-2-high",
		},
		{
			name:          "swe-2 request max",
			rawModel:      "swe-2",
			thinkingLevel: "max",
			want:          "swe-2-max",
		},
		{
			name:          "swe-2 suffix overrides body thinkingLevel",
			rawModel:      "swe-2(max)",
			thinkingLevel: "medium",
			want:          "swe-2-max",
		},
		{
			name:          "swe-2 numeric suffix overrides body effort and prefers the lower level on ties",
			rawModel:      "swe-2(32768)",
			thinkingLevel: "max",
			want:          "swe-2-high",
		},
		{
			name:         "fable-5-1 budget tokens maps to max",
			rawModel:     "claude-fable-5-1",
			budgetTokens: 64000,
			want:         "claude-fable-5-1-max",
		},
		{
			name:         "fable-5-1 budget tokens maps to medium",
			rawModel:     "claude-fable-5-1",
			budgetTokens: 2048,
			want:         "claude-fable-5-1-medium",
		},
		{
			name:          "fable-5-1 with xhigh",
			rawModel:      "claude-fable-5-1",
			thinkingLevel: "xhigh",
			want:          "claude-fable-5-1-xhigh",
		},
		{
			name:          "astra with suffix in parenthesis",
			rawModel:      "gpt-6-astra(high)",
			thinkingLevel: "",
			want:          "gpt-6-astra-high",
		},
		{
			name:          "glm-5-3 clamps medium to low on a tie",
			rawModel:      "glm-5-3",
			thinkingLevel: "medium",
			want:          "glm-5-3-low",
		},
		{
			name:          "glm-5-3 adaptive body effort chooses the lower tied level",
			rawModel:      "glm-5-3",
			thinkingLevel: "adaptive",
			want:          "glm-5-3-low",
		},
		{
			name:          "devin prefix glm-5-3-flash default high",
			rawModel:      "devin/glm-5-3-flash",
			thinkingLevel: "",
			want:          "glm-5-3-flash-high",
		},
		{
			name:          "devin prefix glm-5-3-flash with low suffix",
			rawModel:      "devin/glm-5-3-flash:low",
			thinkingLevel: "",
			want:          "glm-5-3-flash-low",
		},
		{
			name:          "devin prefix glm-5-3-flash with max suffix",
			rawModel:      "devin/glm-5-3-flash(max)",
			thinkingLevel: "",
			want:          "glm-5-3-flash-max",
		},
		{
			name:          "devin prefix gpt-5-6-sol with none suffix",
			rawModel:      "devin/gpt-5-6-sol:none",
			thinkingLevel: "",
			want:          "gpt-5-6-sol-none",
		},
		{
			name:          "devin prefix gpt-5-6-sol with body none effort",
			rawModel:      "devin/gpt-5-6-sol",
			thinkingLevel: "none",
			want:          "gpt-5-6-sol-none",
		},
		{
			name:          "devin prefix gpt-5-6-terra with none suffix",
			rawModel:      "devin/gpt-5-6-terra:none",
			thinkingLevel: "",
			want:          "gpt-5-6-terra-none",
		},
		{
			name:          "devin prefix nemotron-3-ultra with none suffix",
			rawModel:      "devin/nemotron-3-ultra:none",
			thinkingLevel: "",
			want:          "nemotron-3-ultra-none",
		},
		{
			name:          "glm-5-2 default maps to glm-5-2",
			rawModel:      "devin/glm-5-2",
			thinkingLevel: "high",
			want:          "glm-5-2",
		},
		{
			name:          "glm-5-2 with none effort maps to glm-5-2-none",
			rawModel:      "devin/glm-5-2:none",
			thinkingLevel: "",
			want:          "glm-5-2-none",
		},
		{
			name:          "glm-5-2 suffix max maps to max",
			rawModel:      "devin/glm-5-2(max)",
			thinkingLevel: "",
			want:          "glm-5-2-max",
		},
		{
			name:          "devin prefix lowercase swe-2",
			rawModel:      "devin/swe-2",
			thinkingLevel: "",
			want:          "swe-2-high",
		},
		{
			name:          "Devin prefix capitalized swe-2 with suffix",
			rawModel:      "Devin/swe-2(max)",
			thinkingLevel: "",
			want:          "swe-2-max",
		},
		{
			name:          "devin prefix claude-fable-5-1",
			rawModel:      "devin/claude-fable-5-1",
			thinkingLevel: "",
			want:          "claude-fable-5-1-medium",
		},
		{
			name:          "Devin prefix gpt-6-astra with suffix",
			rawModel:      "Devin/gpt-6-astra(high)",
			thinkingLevel: "",
			want:          "gpt-6-astra-high",
		},
		{
			name:          "devin prefix direct effort UID",
			rawModel:      "devin/swe-2-high",
			thinkingLevel: "",
			want:          "swe-2-high",
		},
		{
			name:          "devin prefix gemini-3-8-flash default high",
			rawModel:      "devin/gemini-3-8-flash",
			thinkingLevel: "",
			want:          "gemini-3-8-flash-high",
		},
		{
			name:          "devin prefix gemini-3.8-flash with low suffix",
			rawModel:      "devin/gemini-3.8-flash(low)",
			thinkingLevel: "",
			want:          "gemini-3-8-flash-low",
		},
		{
			name:          "devin prefix grok-4-6 default high",
			rawModel:      "devin/grok-4-6",
			thinkingLevel: "",
			want:          "grok-4-6-high",
		},
		{
			name:          "devin prefix grok-4.6 with xhigh suffix",
			rawModel:      "devin/grok-4.6:xhigh",
			thinkingLevel: "",
			want:          "grok-4-6-xhigh",
		},
		{
			name:          "devin prefix deepseek-v4-flash default high",
			rawModel:      "devin/deepseek-v4-flash",
			thinkingLevel: "",
			want:          "deepseek-v4-flash-high",
		},
		{
			name:          "devin prefix deepseek-v4.1-flash-1017 with max suffix",
			rawModel:      "devin/deepseek-v4.1-flash-1017(max)",
			thinkingLevel: "",
			want:          "deepseek-v4-1-flash-1017-max",
		},
		{
			name:          "swe-1-7 default maps to swe-1-7",
			rawModel:      "devin/swe-1-7",
			thinkingLevel: "",
			want:          "swe-1-7",
		},
		{
			name:          "swe-1-7 with medium maps to swe-1-7-medium",
			rawModel:      "devin/swe-1-7:medium",
			thinkingLevel: "",
			want:          "swe-1-7-medium",
		},
		{
			name:          "claude-haiku-4-5 maps to MODEL_PRIVATE_11",
			rawModel:      "devin/claude-haiku-4-5",
			thinkingLevel: "",
			want:          "MODEL_PRIVATE_11",
		},
		{
			name:          "claude-sonnet-4-5 non-thinking maps to MODEL_PRIVATE_2",
			rawModel:      "devin/claude-sonnet-4-5",
			thinkingLevel: "",
			want:          "MODEL_PRIVATE_2",
		},
		{
			name:          "claude-sonnet-4-5 thinking maps to MODEL_PRIVATE_3",
			rawModel:      "devin/claude-sonnet-4-5:high",
			thinkingLevel: "",
			want:          "MODEL_PRIVATE_3",
		},
		{
			name:          "gpt-4-1 maps to MODEL_CHAT_GPT_4_1_2025_04_14",
			rawModel:      "devin/gpt-4-1",
			thinkingLevel: "",
			want:          "MODEL_CHAT_GPT_4_1_2025_04_14",
		},
		{
			name:          "gemini-3-flash alias maps to gemini-3-8-flash-high",
			rawModel:      "devin/gemini-3-flash",
			thinkingLevel: "",
			want:          "gemini-3-8-flash-high",
		},
		{
			name:          "gpt-5-6-luna default maps to low",
			rawModel:      "devin/gpt-5-6-luna",
			thinkingLevel: "",
			want:          "gpt-5-6-luna-low",
		},
		{
			name:          "gpt-5-6-luna with high suffix",
			rawModel:      "devin/gpt-5-6-luna(high)",
			thinkingLevel: "",
			want:          "gpt-5-6-luna-high",
		},
		{
			name:          "gpt-5-6-luna with none suffix",
			rawModel:      "devin/gpt-5-6-luna:none",
			thinkingLevel: "",
			want:          "gpt-5-6-luna-none",
		},
		{
			name:          "gpt-5-6-sol default maps to low",
			rawModel:      "devin/gpt-5-6-sol",
			thinkingLevel: "",
			want:          "gpt-5-6-sol-low",
		},
		{
			name:          "gpt-5-6-terra default maps to low",
			rawModel:      "devin/gpt-5-6-terra",
			thinkingLevel: "",
			want:          "gpt-5-6-terra-low",
		},
		{
			name:          "gpt-5-5 default maps to low",
			rawModel:      "devin/gpt-5-5",
			thinkingLevel: "",
			want:          "gpt-5-5-low",
		},
		{
			name:          "gpt-5-4 default maps to low",
			rawModel:      "devin/gpt-5-4",
			thinkingLevel: "",
			want:          "gpt-5-4-low",
		},
		{
			name:          "gpt-5-4-mini default maps to medium",
			rawModel:      "devin/gpt-5-4-mini",
			thinkingLevel: "",
			want:          "gpt-5-4-mini-medium",
		},
		{
			name:          "gpt-5-3-codex removed upstream resolves bare",
			rawModel:      "devin/gpt-5-3-codex",
			thinkingLevel: "",
			want:          "gpt-5-3-codex",
		},
		{
			name:          "claude-opus-5 default maps to medium",
			rawModel:      "devin/claude-opus-5",
			thinkingLevel: "",
			want:          "claude-opus-5-medium",
		},
		{
			name:          "claude-opus-4-8 default maps to medium",
			rawModel:      "devin/claude-opus-4-8",
			thinkingLevel: "",
			want:          "claude-opus-4-8-medium",
		},
		{
			name:          "claude-opus-5-5 with high-fast suffix maps to high-fast",
			rawModel:      "devin/claude-opus-5-5(high-fast)",
			thinkingLevel: "",
			want:          "claude-opus-5-5-high-fast",
		},
		{
			name:          "claude-opus-5-5 with max-fast suffix maps to max-fast",
			rawModel:      "devin/claude-opus-5-5(max-fast)",
			thinkingLevel: "",
			want:          "claude-opus-5-5-max-fast",
		},
		{
			name:          "claude-opus-5-5 with body high-fast effort maps to high-fast",
			rawModel:      "devin/claude-opus-5-5",
			thinkingLevel: "high-fast",
			want:          "claude-opus-5-5-high-fast",
		},
		{
			name:          "claude-opus-5-5 with fast suffix maps to default effort fast",
			rawModel:      "devin/claude-opus-5-5(fast)",
			thinkingLevel: "",
			want:          "claude-opus-5-5-medium-fast",
		},
		{
			name:          "claude-opus-5-5 with body fast effort maps to default effort fast",
			rawModel:      "devin/claude-opus-5-5",
			thinkingLevel: "fast",
			want:          "claude-opus-5-5-medium-fast",
		},
		{
			name:          "claude-opus-5-5 with high suffix still maps to high",
			rawModel:      "devin/claude-opus-5-5(high)",
			thinkingLevel: "",
			want:          "claude-opus-5-5-high",
		},
		{
			name:          "claude-haiku-4-5 with high-fast suffix still maps to private alias",
			rawModel:      "devin/claude-haiku-4-5(high-fast)",
			thinkingLevel: "",
			want:          "MODEL_PRIVATE_11",
		},
		{
			name:          "swe-2-lightning with high-fast suffix still maps to high-lightning",
			rawModel:      "devin/swe-2-lightning(high-fast)",
			thinkingLevel: "",
			want:          "swe-2-high-lightning",
		},
		{
			name:          "claude-opus-4-7 default maps to medium",
			rawModel:      "devin/claude-opus-4-7",
			thinkingLevel: "",
			want:          "claude-opus-4-7-medium",
		},
		{
			name:          "claude-sonnet-5 default maps to medium",
			rawModel:      "devin/claude-sonnet-5",
			thinkingLevel: "",
			want:          "claude-sonnet-5-medium",
		},
		{
			name:          "gemini-3-7-flash default maps to high",
			rawModel:      "devin/gemini-3-7-flash",
			thinkingLevel: "",
			want:          "gemini-3-7-flash-high",
		},
		{
			name:          "gemini-3-6-flash default maps to high",
			rawModel:      "devin/gemini-3-6-flash",
			thinkingLevel: "",
			want:          "gemini-3-6-flash-high",
		},
		{
			name:          "gemini-3-5-flash default maps to high",
			rawModel:      "devin/gemini-3-5-flash",
			thinkingLevel: "",
			want:          "gemini-3-5-flash-high",
		},
		{
			name:          "deepseek-v4-pro default maps to high",
			rawModel:      "devin/deepseek-v4-pro",
			thinkingLevel: "",
			want:          "deepseek-v4-pro-high",
		},
		{
			name:          "grok-4-5 removed upstream resolves bare",
			rawModel:      "devin/grok-4-5",
			thinkingLevel: "",
			want:          "grok-4-5",
		},
		{
			name:          "kimi-k3 default maps to high",
			rawModel:      "devin/kimi-k3",
			thinkingLevel: "",
			want:          "kimi-k3-high",
		},
		{
			name:          "nemotron-3-ultra default maps to high",
			rawModel:      "devin/nemotron-3-ultra",
			thinkingLevel: "",
			want:          "nemotron-3-ultra-high",
		},
		{
			name:          "swe-1-6 default maps to swe-1-6",
			rawModel:      "devin/swe-1-6",
			thinkingLevel: "",
			want:          "swe-1-6",
		},
		{
			name:          "swe-1-6 with fast maps to swe-1-6-fast",
			rawModel:      "devin/swe-1-6:fast",
			thinkingLevel: "",
			want:          "swe-1-6-fast",
		},
		{
			name:          "swe-1-6-slow default maps to swe-1-6-slow",
			rawModel:      "devin/swe-1-6-slow",
			thinkingLevel: "",
			want:          "swe-1-6-slow",
		},
		{
			name:          "swe-1-6-slow without prefix maps to swe-1-6-slow",
			rawModel:      "swe-1-6-slow",
			thinkingLevel: "",
			want:          "swe-1-6-slow",
		},
		{
			name:          "swe-1-6-slow with low maps to swe-1-6-slow",
			rawModel:      "devin/swe-1-6-slow:low",
			thinkingLevel: "",
			want:          "swe-1-6-slow",
		},
		{
			name:          "swe-1-6-slow with high maps to swe-1-6-slow",
			rawModel:      "devin/swe-1-6-slow:high",
			thinkingLevel: "",
			want:          "swe-1-6-slow",
		},
		{
			name:          "kimi-k2-6 default maps to kimi-k2-6",
			rawModel:      "devin/kimi-k2-6",
			thinkingLevel: "",
			want:          "kimi-k2-6",
		},
		{
			name:          "kimi-k2-7 default maps to kimi-k2-7",
			rawModel:      "devin/kimi-k2-7",
			thinkingLevel: "",
			want:          "kimi-k2-7",
		},
		{
			name:          "claude-opus-4-6 default maps to claude-opus-4-6",
			rawModel:      "devin/claude-opus-4-6",
			thinkingLevel: "",
			want:          "claude-opus-4-6",
		},
		{
			name:          "claude-sonnet-4-6 default maps to claude-sonnet-4-6",
			rawModel:      "devin/claude-sonnet-4-6",
			thinkingLevel: "",
			want:          "claude-sonnet-4-6",
		},
		{
			name:          "claude-opus-4-6 with none maps to claude-opus-4-6",
			rawModel:      "devin/claude-opus-4-6",
			thinkingLevel: "none",
			want:          "claude-opus-4-6",
		},
		{
			name:          "claude-opus-4-6 with high maps to claude-opus-4-6-thinking",
			rawModel:      "devin/claude-opus-4-6",
			thinkingLevel: "high",
			want:          "claude-opus-4-6-thinking",
		},
		{
			name:          "claude-opus-4-6 with auto suffix maps to claude-opus-4-6-thinking",
			rawModel:      "devin/claude-opus-4-6(auto)",
			thinkingLevel: "",
			want:          "claude-opus-4-6-thinking",
		},
		{
			name:          "claude-sonnet-4-6 with none maps to claude-sonnet-4-6",
			rawModel:      "devin/claude-sonnet-4-6",
			thinkingLevel: "none",
			want:          "claude-sonnet-4-6",
		},
		{
			name:          "claude-sonnet-4-6 with high maps to claude-sonnet-4-6-thinking",
			rawModel:      "devin/claude-sonnet-4-6",
			thinkingLevel: "high",
			want:          "claude-sonnet-4-6-thinking",
		},
		{
			name:          "claude-sonnet-4-6 with auto suffix maps to claude-sonnet-4-6-thinking",
			rawModel:      "devin/claude-sonnet-4-6(auto)",
			thinkingLevel: "",
			want:          "claude-sonnet-4-6-thinking",
		},
		{
			name:          "claude-opus-4-6-1m default maps to claude-opus-4-6-1m",
			rawModel:      "devin/claude-opus-4-6-1m",
			thinkingLevel: "",
			want:          "claude-opus-4-6-1m",
		},
		{
			name:          "claude-opus-4-6-1m with none maps to claude-opus-4-6-1m",
			rawModel:      "devin/claude-opus-4-6-1m",
			thinkingLevel: "none",
			want:          "claude-opus-4-6-1m",
		},
		{
			name:          "claude-opus-4-6-1m with high maps to claude-opus-4-6-thinking-1m",
			rawModel:      "devin/claude-opus-4-6-1m",
			thinkingLevel: "high",
			want:          "claude-opus-4-6-thinking-1m",
		},
		{
			name:          "claude-opus-4-6-1m with auto suffix maps to claude-opus-4-6-thinking-1m",
			rawModel:      "devin/claude-opus-4-6-1m(auto)",
			thinkingLevel: "",
			want:          "claude-opus-4-6-thinking-1m",
		},
		{
			name:          "claude-sonnet-4-6-1m default maps to claude-sonnet-4-6-1m",
			rawModel:      "devin/claude-sonnet-4-6-1m",
			thinkingLevel: "",
			want:          "claude-sonnet-4-6-1m",
		},
		{
			name:          "claude-sonnet-4-6-1m with none maps to claude-sonnet-4-6-1m",
			rawModel:      "devin/claude-sonnet-4-6-1m",
			thinkingLevel: "none",
			want:          "claude-sonnet-4-6-1m",
		},
		{
			name:          "claude-sonnet-4-6-1m with high maps to claude-sonnet-4-6-thinking-1m",
			rawModel:      "devin/claude-sonnet-4-6-1m",
			thinkingLevel: "high",
			want:          "claude-sonnet-4-6-thinking-1m",
		},
		{
			name:          "claude-sonnet-4-6-1m with auto suffix maps to claude-sonnet-4-6-thinking-1m",
			rawModel:      "devin/claude-sonnet-4-6-1m(auto)",
			thinkingLevel: "",
			want:          "claude-sonnet-4-6-thinking-1m",
		},
		{
			name:          "glm-5-2-1m default maps to glm-5-2-1m",
			rawModel:      "devin/glm-5-2-1m",
			thinkingLevel: "",
			want:          "glm-5-2-1m",
		},
		{
			name:          "glm-5-2-1m with high maps to glm-5-2-1m",
			rawModel:      "devin/glm-5-2-1m",
			thinkingLevel: "high",
			want:          "glm-5-2-1m",
		},
		{
			name:          "glm-5-2-1m with none maps to glm-5-2-none-1m",
			rawModel:      "devin/glm-5-2-1m",
			thinkingLevel: "none",
			want:          "glm-5-2-none-1m",
		},
		{
			name:          "glm-5-2-1m with max maps to glm-5-2-max-1m",
			rawModel:      "devin/glm-5-2-1m",
			thinkingLevel: "max",
			want:          "glm-5-2-max-1m",
		},
		{
			name:          "MODEL_GPT_5_2 default maps to MODEL_GPT_5_2_LOW",
			rawModel:      "devin/MODEL_GPT_5_2",
			thinkingLevel: "",
			want:          "MODEL_GPT_5_2_LOW",
		},
		{
			name:          "MODEL_GPT_5_2 with none maps to MODEL_GPT_5_2_NONE",
			rawModel:      "devin/MODEL_GPT_5_2",
			thinkingLevel: "none",
			want:          "MODEL_GPT_5_2_NONE",
		},
		{
			name:          "MODEL_GPT_5_2 with medium maps to MODEL_GPT_5_2_MEDIUM",
			rawModel:      "devin/MODEL_GPT_5_2",
			thinkingLevel: "medium",
			want:          "MODEL_GPT_5_2_MEDIUM",
		},
		{
			name:          "MODEL_GPT_5_2 with high maps to MODEL_GPT_5_2_HIGH",
			rawModel:      "devin/MODEL_GPT_5_2",
			thinkingLevel: "high",
			want:          "MODEL_GPT_5_2_HIGH",
		},
		{
			name:          "MODEL_GPT_5_2 with xhigh maps to MODEL_GPT_5_2_XHIGH",
			rawModel:      "devin/MODEL_GPT_5_2",
			thinkingLevel: "xhigh",
			want:          "MODEL_GPT_5_2_XHIGH",
		},
		{
			name:          "MODEL_GOOGLE_GEMINI_3_0_FLASH default maps to HIGH",
			rawModel:      "devin/MODEL_GOOGLE_GEMINI_3_0_FLASH",
			thinkingLevel: "",
			want:          "MODEL_GOOGLE_GEMINI_3_0_FLASH_HIGH",
		},
		{
			name:          "MODEL_GOOGLE_GEMINI_3_0_FLASH with minimal maps to MINIMAL",
			rawModel:      "devin/MODEL_GOOGLE_GEMINI_3_0_FLASH",
			thinkingLevel: "minimal",
			want:          "MODEL_GOOGLE_GEMINI_3_0_FLASH_MINIMAL",
		},
		{
			name:          "MODEL_GOOGLE_GEMINI_3_0_FLASH with low maps to LOW",
			rawModel:      "devin/MODEL_GOOGLE_GEMINI_3_0_FLASH",
			thinkingLevel: "low",
			want:          "MODEL_GOOGLE_GEMINI_3_0_FLASH_LOW",
		},
		{
			name:          "MODEL_GOOGLE_GEMINI_3_0_FLASH with medium maps to MEDIUM",
			rawModel:      "devin/MODEL_GOOGLE_GEMINI_3_0_FLASH",
			thinkingLevel: "medium",
			want:          "MODEL_GOOGLE_GEMINI_3_0_FLASH_MEDIUM",
		},
		{
			name:          "MODEL_GOOGLE_GEMINI_3_0_FLASH with high maps to HIGH",
			rawModel:      "devin/MODEL_GOOGLE_GEMINI_3_0_FLASH",
			thinkingLevel: "high",
			want:          "MODEL_GOOGLE_GEMINI_3_0_FLASH_HIGH",
		},
		{
			name:          "MODEL_CLAUDE_4_5_OPUS default maps to MODEL_CLAUDE_4_5_OPUS",
			rawModel:      "devin/MODEL_CLAUDE_4_5_OPUS",
			thinkingLevel: "",
			want:          "MODEL_CLAUDE_4_5_OPUS",
		},
		{
			name:          "MODEL_CLAUDE_4_5_OPUS with high maps to MODEL_CLAUDE_4_5_OPUS_THINKING",
			rawModel:      "devin/MODEL_CLAUDE_4_5_OPUS",
			thinkingLevel: "high",
			want:          "MODEL_CLAUDE_4_5_OPUS_THINKING",
		},
		{
			name:          "swe-2-lightning default maps to swe-2-high-lightning",
			rawModel:      "devin/swe-2-lightning",
			thinkingLevel: "",
			want:          "swe-2-high-lightning",
		},
		{
			name:          "swe-2-lightning with medium suffix maps to swe-2-medium-lightning",
			rawModel:      "devin/swe-2-lightning(medium)",
			thinkingLevel: "",
			want:          "swe-2-medium-lightning",
		},
		{
			name:          "swe-2-lightning with colon max maps to swe-2-max-lightning",
			rawModel:      "devin/swe-2-lightning:max",
			thinkingLevel: "",
			want:          "swe-2-max-lightning",
		},
		{
			name:          "swe-2-lightning body effort maps to swe-2-medium-lightning",
			rawModel:      "devin/swe-2-lightning",
			thinkingLevel: "medium",
			want:          "swe-2-medium-lightning",
		},
		{
			name:          "swe-2-lightning suffix overrides body effort",
			rawModel:      "devin/swe-2-lightning(max)",
			thinkingLevel: "medium",
			want:          "swe-2-max-lightning",
		},
		{
			name:          "swe-2-high-lightning direct UID passes through",
			rawModel:      "devin/swe-2-high-lightning",
			thinkingLevel: "",
			want:          "swe-2-high-lightning",
		},
		{
			name:          "swe-2-medium-lightning direct UID passes through",
			rawModel:      "devin/swe-2-medium-lightning",
			thinkingLevel: "",
			want:          "swe-2-medium-lightning",
		},
		{
			name:          "swe-2-high-lightning with suffix still passes through complete UID",
			rawModel:      "devin/swe-2-high-lightning(max)",
			thinkingLevel: "",
			want:          "swe-2-high-lightning",
		},
		{
			name:          "swe-2-lightning clamps unsupported effort",
			rawModel:      "devin/swe-2-lightning(low)",
			thinkingLevel: "",
			want:          "swe-2-medium-lightning",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveDevinChatModelUID(tt.rawModel, tt.thinkingLevel, tt.budgetTokens)
			if got != tt.want {
				t.Errorf("ResolveDevinChatModelUID(%q, %q, %d) = %q, want %q", tt.rawModel, tt.thinkingLevel, tt.budgetTokens, got, tt.want)
			}
		})
	}
}

func TestResolveDevinChatModelUID_AutoEffort(t *testing.T) {
	for _, tc := range []struct{ model, want string }{
		{"gpt-6-sol", "gpt-6-sol-medium"},
		{"swe-2", "swe-2-medium"},
		{"swe-2-lightning", "swe-2-medium-lightning"},
		{"swe-1-7", "swe-1-7-medium"},
		{"glm-5-3", "glm-5-3-low"},
		{"deepseek-v4-flash", "deepseek-v4-flash-high"},
		// Bare glm-5-2 / glm-5-2-1m is the upstream "high" tier, so auto clamps medium -> high.
		{"glm-5-2", "glm-5-2"},
		{"glm-5-2-1m", "glm-5-2-1m"},
		{"MODEL_GPT_5_2", "MODEL_GPT_5_2_MEDIUM"},
		{"kimi-k2-6", "kimi-k2-6"},
	} {
		for _, suffix := range []string{"(auto)", "(-1)"} {
			model := "devin/" + tc.model + suffix
			t.Run(model, func(t *testing.T) {
				if got := ResolveDevinChatModelUID(model, "max", 64000); got != tc.want {
					t.Errorf("upstream UID = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

func allowsBareDevinThinkingUID(baseID, effort string) bool {
	switch baseID {
	case "swe-1-7", "swe-1-6-slow":
		return true
	case "glm-5-2", "glm-5-2-1m":
		// Bare UID is the upstream "high" tier; only none and max carry suffixes.
		return effort != "none" && effort != "max"
	case "model_claude_4_5_opus",
		"claude-opus-4-6", "claude-opus-4-6-1m",
		"claude-sonnet-4-6", "claude-sonnet-4-6-1m":
		// Bare UID is the non-thinking variant; enabled efforts carry a thinking suffix.
		return effort == "" || effort == "none"
	default:
		return false
	}
}

func TestResolveDevinChatModelUID_AllCatalogModels(t *testing.T) {
	models := registry.GetDevinModels()
	if len(models) == 0 {
		t.Fatal("GetDevinModels() returned empty list")
	}

	testEfforts := []string{"", "none", "low", "medium", "high", "xhigh", "max"}
	for _, m := range models {
		baseID := strings.TrimPrefix(m.ID, "devin/")
		for _, eff := range testEfforts {
			resolved := ResolveDevinChatModelUID("devin/"+baseID, eff, 0)
			if resolved == "" {
				t.Errorf("model %q with effort %q resolved to empty string", baseID, eff)
			}
			fast, errFast := ResolveDevinServiceTier(resolved, "fast")
			priority, errPriority := ResolveDevinServiceTier(resolved, "priority")
			if fast != priority || (errFast == nil) != (errPriority == nil) {
				t.Errorf("%q: fast = %q (%v), priority = %q (%v)", resolved, fast, errFast, priority, errPriority)
			}
			// If model defines thinking levels, resolved UID must have an effort suffix
			if m.Thinking != nil && len(m.Thinking.Levels) > 0 {
				if !HasDevinEffortSuffix(resolved) && !allowsBareDevinThinkingUID(baseID, eff) {
					t.Errorf("thinking model %q with effort %q resolved to bare UID %q without effort suffix", baseID, eff, resolved)
				}
			}
		}
	}
}

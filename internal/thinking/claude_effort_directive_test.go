package thinking_test

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
)

func TestClaudeEffortDirective(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "no messages", body: `{"output_config":{"effort":"low"}}`, want: ""},
		{name: "no directive", body: `{"messages":[{"role":"user","content":"hi"}]}`, want: ""},
		{
			name: "last directive wins",
			body: `{"messages":[{"role":"system","content":[],"output_config":{"effort":"medium"}},` +
				`{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{"effort":" HIGH "}}]}`,
			want: "high",
		},
		{
			name: "empty directive is ignored",
			body: `{"messages":[{"role":"system","content":[],"output_config":{"effort":"max"}},` +
				`{"role":"system","content":[],"output_config":{"effort":""}}]}`,
			want: "max",
		},
		{name: "non-system output_config is ignored", body: `{"messages":[{"role":"user","content":"hi","output_config":{"effort":"high"}}]}`, want: ""},
		{name: "invalid json", body: `{`, want: ""},
		{name: "disabled thinking ignores directives", body: `{"thinking":{"type":"disabled"},"messages":[{"role":"system","content":[],"output_config":{"effort":"high"}}]}`, want: ""},
		{name: "between_tools thinking ignores directives", body: `{"thinking":{"type":"between_tools"},"messages":[{"role":"system","content":[],"output_config":{"effort":"high"}}]}`, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := thinking.ClaudeEffortDirective([]byte(tc.body)); got != tc.want {
				t.Fatalf("ClaudeEffortDirective() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClaudeUsageEffortPrefersDirective(t *testing.T) {
	const directives = `"messages":[{"role":"system","content":[],"output_config":{"effort":"low"}},{"role":"user","content":"hi"},` +
		`{"role":"system","content":[],"output_config":{"effort":"high"}}]`
	for _, tc := range []struct {
		name  string
		body  string
		model string
		want  string
	}{
		{
			name:  "directive overrides top-level placeholder",
			body:  `{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},` + directives + `}`,
			model: "claude-opus-5-5",
			want:  "high",
		},
		{
			name:  "last non-empty directive wins and is normalized",
			body:  `{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"system","content":[],"output_config":{"effort":"medium"}},{"role":"user","content":"hi"},{"role":"system","content":[],"output_config":{"effort":" HIGH "}},{"role":"system","content":[],"output_config":{"effort":"   "}}]}`,
			model: "claude-haiku-5-5",
			want:  "high",
		},
		{
			name:  "non-system output_config does not override top-level effort",
			body:  `{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi","output_config":{"effort":"high"}}]}`,
			model: "claude-opus-5-5",
			want:  "low",
		},
		{
			name:  "top-level effort without directives",
			body:  `{"thinking":{"type":"adaptive"},"output_config":{"effort":"medium"},"messages":[{"role":"user","content":"hi"}]}`,
			model: "claude-opus-5-5",
			want:  "medium",
		},
		{
			name:  "disabled thinking stays none",
			body:  `{"thinking":{"type":"disabled"},` + directives + `}`,
			model: "claude-opus-5-5",
			want:  "none",
		},
		{
			name:  "between_tools thinking stays none",
			body:  `{"thinking":{"type":"between_tools"},` + directives + `}`,
			model: "claude-opus-5-5",
			want:  "none",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := thinking.ExtractReasoningEffort([]byte(tc.body), "claude", tc.model); got != tc.want {
				t.Fatalf("ExtractReasoningEffort() = %q, want %q", got, tc.want)
			}
			if got := thinking.ExtractTranslatedReasoningEffort([]byte(tc.body), "claude"); got != tc.want {
				t.Fatalf("ExtractTranslatedReasoningEffort() = %q, want %q", got, tc.want)
			}
		})
	}

	// A model suffix still wins for the client-requested effort.
	body := `{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},` + directives + `}`
	if got := thinking.ExtractReasoningEffort([]byte(body), "claude", "claude-opus-5-5(medium)"); got != "medium" {
		t.Fatalf("ExtractReasoningEffort() with suffix = %q, want medium", got)
	}
}

func TestClaudeEffortDirectiveOverrideCleanup(t *testing.T) {
	info := &registry.ModelInfo{
		ID: "claude-opus-4-6",
		Thinking: &registry.ThinkingSupport{
			Levels:      []string{"low", "medium", "high", "max"},
			ZeroAllowed: true,
		},
	}

	t.Run("bare effort-only system message dropped completely", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			msg  string
		}{
			{name: "empty array content", msg: `{"role":"system","content":[],"output_config":{"effort":"high"}}`},
			{name: "empty string content", msg: `{"role":"system","content":"","output_config":{"effort":"high"}}`},
			{name: "missing content", msg: `{"role":"system","output_config":{"effort":"high"}}`},
			{name: "null content", msg: `{"role":"SYSTEM","content":null,"output_config":{"effort":"high"}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"work"},` + tc.msg + `]}`)
				out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "claude-opus-4-6(medium)", "claude", "claude", "claude", info)
				if errApply != nil {
					t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
				}
				if got := ojson.GetBytes(out, "output_config.effort").String(); got != "medium" {
					t.Fatalf("output_config.effort = %q, want medium; body=%s", got, out)
				}
				msgs := ojson.GetBytes(out, "messages").Array()
				if len(msgs) != 1 || msgs[0].Get("role").String() != "user" {
					t.Fatalf("expected bare system directive to be dropped; got %s", out)
				}
			})
		}
	})

	t.Run("system message with text content kept minus effort", func(t *testing.T) {
		body := []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"work"},{"role":"system","content":"continue carefully","output_config":{"effort":"high"}}]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "claude-opus-4-6(medium)", "claude", "claude", "claude", info)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		msgs := ojson.GetBytes(out, "messages").Array()
		if len(msgs) != 2 {
			t.Fatalf("expected 2 messages, got %d: %s", len(msgs), out)
		}
		if msgs[1].Get("content").String() != "continue carefully" {
			t.Fatalf("system content changed: %s", out)
		}
		if msgs[1].Get("output_config").Exists() {
			t.Fatalf("expected empty output_config to be removed: %s", out)
		}
	})

	t.Run("system message with extra output_config keys preserves them", func(t *testing.T) {
		body := []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"work"},{"role":"system","content":[],"output_config":{"effort":"high","format":{"type":"json_schema"}}},{"role":"system","content":"note","output_config":{"effort":"max","task":"verify"}}]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "claude-opus-4-6(medium)", "claude", "claude", "claude", info)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		msgs := ojson.GetBytes(out, "messages").Array()
		if len(msgs) != 3 {
			t.Fatalf("expected 3 messages, got %d: %s", len(msgs), out)
		}
		if msgs[1].Get("output_config.effort").Exists() || msgs[1].Get("output_config.format.type").String() != "json_schema" {
			t.Fatalf("messages[1] extra output_config not preserved: %s", out)
		}
		if msgs[2].Get("output_config.effort").Exists() || msgs[2].Get("output_config.task").String() != "verify" {
			t.Fatalf("messages[2] extra output_config not preserved: %s", out)
		}
	})

	t.Run("multiple directives deleted backwards cleanly", func(t *testing.T) {
		body := []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[` +
			`{"role":"system","content":[],"output_config":{"effort":"low"}},` +
			`{"role":"user","content":"first"},` +
			`{"role":"system","content":"keep me","output_config":{"effort":"medium"}},` +
			`{"role":"assistant","content":"reply"},` +
			`{"role":"system","content":"","output_config":{"effort":"high"}},` +
			`{"role":"user","content":"second","output_config":{"effort":"max"}},` +
			`{"role":"system","output_config":{"effort":"high"}}` +
			`]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "claude-opus-4-6(none)", "claude", "claude", "claude", info)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		msgs := ojson.GetBytes(out, "messages").Array()
		if len(msgs) != 4 {
			t.Fatalf("expected 4 remaining messages, got %d: %s", len(msgs), out)
		}
		if msgs[0].Get("content").String() != "first" ||
			msgs[1].Get("content").String() != "keep me" ||
			msgs[1].Get("output_config").Exists() ||
			msgs[2].Get("content").String() != "reply" ||
			msgs[3].Get("content").String() != "second" ||
			msgs[3].Get("output_config.effort").String() != "max" {
			t.Fatalf("unexpected remaining messages: %s", out)
		}
	})

	t.Run("non-overridden requests preserved", func(t *testing.T) {
		body := []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"work"},{"role":"system","content":[],"output_config":{"effort":"high"}}]}`)
		out, errApply := thinking.ApplyThinkingWithModelInfo(body, body, "claude-opus-4-6", "claude", "claude", "claude", info)
		if errApply != nil {
			t.Fatalf("ApplyThinkingWithModelInfo() error = %v", errApply)
		}
		msgs := ojson.GetBytes(out, "messages").Array()
		if len(msgs) != 2 || msgs[1].Get("output_config.effort").String() != "high" {
			t.Fatalf("non-overridden native request modified: %s", out)
		}
	})
}

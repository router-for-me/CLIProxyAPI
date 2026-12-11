package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestAntigravityAGYPromptTemplateDigest(t *testing.T) {
	if got := AntigravityAGYPromptTemplateDigest(); got != AntigravityAGYPromptTemplateSHA256 {
		t.Fatalf("template digest = %q, want %q; update the fixture and the constant together", got, AntigravityAGYPromptTemplateSHA256)
	}
}

func TestRenderAntigravityAGYSystemPromptMatchesCapture(t *testing.T) {
	capture := AntigravityAGYCapturePromptText()
	start := strings.Index(capture, "<System Prompt>\n")
	end := strings.Index(capture, "\n</System Prompt>")
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("capture is missing the System Prompt block")
	}
	body := capture[start+len("<System Prompt>\n") : end]

	got := RenderAntigravityAGYSystemPrompt(body, []AntigravityAGYMCPServer{{Name: "docs", Tools: []string{"read"}, Lazy: true}})
	if got != capture {
		t.Fatalf("rendered prompt differs from capture.\nwant:\n%s\ngot:\n%s", capture, got)
	}
	if again := RenderAntigravityAGYSystemPrompt(body, []AntigravityAGYMCPServer{{Name: "docs", Tools: []string{"read"}, Lazy: true}}); again != got {
		t.Fatalf("renderer is not deterministic")
	}
	if strings.Contains(got, "<user_information>") {
		t.Fatalf("rendered prompt must not include <user_information>")
	}
}

func TestApplyAntigravityAGYSystemPromptDocJoinsAllTextParts(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"systemInstruction":{"role":"user","parts":[{"text":"first"},{"text":"second"}]}}}`)
	if !ApplyAntigravityAGYSystemPromptDoc(doc, nil) {
		t.Fatal("expected the apply to change the document")
	}
	text := doc.Get("request.systemInstruction.parts.0.text").String()
	if !strings.Contains(text, "<System Prompt>\nfirst\nsecond\n</System Prompt>") {
		t.Fatalf("all system text parts must be preserved: %s", text)
	}
}

func TestApplyAntigravityAGYSystemPromptDoc(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"systemInstruction":{"role":"user","parts":[{"text":"You are a test agent."}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	if !ApplyAntigravityAGYSystemPromptDoc(doc, []AntigravityAGYMCPServer{{Name: "tools", Tools: []string{"read", "write"}}}) {
		t.Fatal("expected the first apply to change the document")
	}
	if got := doc.Get("request.systemInstruction.role").String(); got != "user" {
		t.Fatalf("systemInstruction.role = %q, want user", got)
	}
	text := doc.Get("request.systemInstruction.parts.0.text").String()
	for _, want := range []string{
		"<System Prompt>\nYou are a test agent.\n</System Prompt>",
		"# tools\nEager:\nread\nwrite",
		"<communication_style>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered prompt is missing %q: %s", want, text)
		}
	}
	if ApplyAntigravityAGYSystemPromptDoc(doc, []AntigravityAGYMCPServer{{Name: "tools", Tools: []string{"read", "write"}}}) {
		t.Fatal("second apply should be idempotent")
	}
}

// The system instruction may arrive under the nested or the flat key, in
// camelCase or in its snake_case alias, all of which the request path
// preserves. The envelope must wrap the caller's text whichever spelling it
// uses, and must leave no second spelling of the same field behind.
func TestApplyAntigravityAGYSystemPromptAcceptsInstructionAliases(t *testing.T) {
	for _, tc := range []struct{ name, request string }{
		{name: "nested_camel", request: `{"request":{"systemInstruction":{"parts":[{"text":"You are a reader."}]}}}`},
		{name: "nested_snake", request: `{"request":{"system_instruction":{"parts":[{"text":"You are a reader."}]}}`},
		{name: "flat_camel", request: `{"systemInstruction":{"parts":[{"text":"You are a reader."}]}}`},
		{name: "flat_snake", request: `{"system_instruction":{"parts":[{"text":"You are a reader."}]}}`},
		{name: "nested_wins_over_flat_snake", request: `{"request":{"systemInstruction":{"parts":[{"text":"Nested text."}]},"system_instruction":{"parts":[{"text":"Stale nested alias."}]}},"system_instruction":{"parts":[{"text":"Flat text."}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.request)
			if !ApplyAntigravityAGYSystemPromptDocWithSuffix(doc, nil, "") {
				t.Fatalf("the envelope was not rendered for %s", tc.request)
			}
			rendered := doc.Get("request.systemInstruction.parts.0.text").String()
			want := "You are a reader."
			if tc.name == "nested_wins_over_flat_snake" {
				want = "Nested text."
			}
			// The caller's text must sit inside the System Prompt block, which
			// the official template follows with its own sections.
			if !strings.HasPrefix(rendered, "<System Prompt>\n"+want+"\n</System Prompt>") {
				t.Fatalf("the caller's text %q is not wrapped by the System Prompt block: %.160q", want, rendered)
			}
			for _, stale := range []string{"request.system_instruction", "systemInstruction", "system_instruction"} {
				if doc.Get(stale).Exists() {
					t.Fatalf("a superseded spelling %q is still on the request: %s", stale, doc.String())
				}
			}
		})
	}
}

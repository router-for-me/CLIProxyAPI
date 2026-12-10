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

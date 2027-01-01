package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeModelRejectsAssistantPrefill(t *testing.T) {
	supported := []string{
		"claude-sonnet-4-5",
		"claude-sonnet-4-5-20250929",
		"claude-sonnet-4-5-thinking",
		"claude-sonnet-4-5(high)",
		"claude-haiku-4-5",
		"claude-haiku-4-5@20251001",
		"claude-opus-4-5@20251101",
		"claude-opus-4-5-thinking",
		"claude-sonnet-4-20250514",
		"claude-opus-4@20250514",
		"claude-3-7-sonnet-20250219",
	}
	for _, model := range supported {
		if ClaudeModelRejectsAssistantPrefill(model) {
			t.Errorf("ClaudeModelRejectsAssistantPrefill(%q) = true, want false", model)
		}
	}

	rejected := []string{
		"claude-sonnet-4-6",
		"claude-sonnet-4-6@default",
		"claude-opus-4-6-thinking",
		"claude-opus-4-6@default",
		"claude-opus-4-8@default",
		"claude-opus-5-5-high",
		"claude-sonnet-5-5-medium",
		"claude-haiku-5-5",
		"claude-fable-5",
		"anthropic/claude-opus-4-6[1m]",
	}
	for _, model := range rejected {
		if !ClaudeModelRejectsAssistantPrefill(model) {
			t.Errorf("ClaudeModelRejectsAssistantPrefill(%q) = false, want true", model)
		}
	}
}

func TestGeminiAndAntigravityModelSupportsAssistantPrefill(t *testing.T) {
	geminiSupported := []string{
		"gemini-2.5-flash",
		"gemini-2.5-flash-lite",
		"gemini-2.5-pro",
		"gemini-2.5-pro(low)",
		"gemini-for-google-2p5-pro",
		"gemini-3-flash",
		"gemini-3-flash-preview",
		"gemini-3-pro-preview",
		"gemini-3.1-pro-low",
		"gemini-3.1-pro-high",
		"gemini-3.1-flash-lite",
		"gemini-3.5-flash",
		"gemini-3.5-flash-low",
		"gemini-3.5-flash-extra-low",
	}
	for _, model := range geminiSupported {
		if !GeminiModelSupportsAssistantPrefill(model) {
			t.Errorf("GeminiModelSupportsAssistantPrefill(%q) = false, want true", model)
		}
	}

	geminiUnsupported := []string{
		"gemini-3.5-flash-lite",
		"gemini-3.6-flash",
		"gemini-3.6-flash-low",
		"gemini-3.7-flash",
		"gemini-3.8-flash-high",
		"gemini-4-argon-high",
		"gemini-4-carbon-high",
		"gemini-4-hydrogen-xhigh",
		"gemini-4-neon-high",
		"gemini-helium-high",
		"gemini-2.5-flash-image-preview",
		"gemini-pro-agent",
	}
	for _, model := range geminiUnsupported {
		if GeminiModelSupportsAssistantPrefill(model) {
			t.Errorf("GeminiModelSupportsAssistantPrefill(%q) = true, want false", model)
		}
	}

	antigravitySupported := []string{
		"tab_flash_lite_preview",
		"tab_jump_flash_lite_preview",
		"paper-volcano-eap",
		"gemini-3.1-flash-image",
		"gemini-nano-banana-3",
		"gpt-oss-120b-medium",
		"glm-5.2-fp8",
		"claude-sonnet-4-5",
		"claude-opus-4-5-thinking",
	}
	for _, model := range antigravitySupported {
		if !AntigravityModelSupportsAssistantPrefill(model) {
			t.Errorf("AntigravityModelSupportsAssistantPrefill(%q) = false, want true", model)
		}
	}

	antigravityUnsupported := []string{
		"gemini-2.5-flash",
		"gemini-3-flash",
		"gemini-3.8-flash-high",
		"gemini-4-carbon-high",
		"gemini-helium-high",
		"claude-sonnet-4-6",
		"claude-opus-4-6-thinking",
		"claude-opus-5-5-high",
	}
	for _, model := range antigravityUnsupported {
		if AntigravityModelSupportsAssistantPrefill(model) {
			t.Errorf("AntigravityModelSupportsAssistantPrefill(%q) = true, want false", model)
		}
	}
}

func TestEnsureGeminiPrefillAwareBoundaryUserContentDoc(t *testing.T) {
	t.Run("preserves valid text prefill tail when allowed", func(t *testing.T) {
		doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"text":"{\"ok\":"}]}]}}`)
		if EnsureGeminiPrefillAwareBoundaryUserContentDoc(doc, "request.contents", true) {
			t.Fatalf("unexpected mutation on valid prefill tail: %s", doc.String())
		}
		contents := doc.Get("request.contents").Array()
		if len(contents) != 2 || contents[1].Get("role").String() != "model" {
			t.Fatalf("prefill tail altered: %s", doc.String())
		}
	})

	t.Run("appends empty user when prefill disallowed", func(t *testing.T) {
		doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"text":"{\"ok\":"}]}]}}`)
		if !EnsureGeminiPrefillAwareBoundaryUserContentDoc(doc, "request.contents", false) {
			t.Fatal("expected trailing empty user turn when allowPrefill=false")
		}
		contents := doc.Get("request.contents").Array()
		if len(contents) != 3 || contents[2].Get("role").String() != "user" {
			t.Fatalf("expected trailing user turn: %s", doc.String())
		}
	})

	t.Run("still appends empty user on unanswered trailing functionCall even when prefill allowed", func(t *testing.T) {
		doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"functionCall":{"name":"run","args":{}}}]}]}}`)
		if !EnsureGeminiPrefillAwareBoundaryUserContentDoc(doc, "request.contents", true) {
			t.Fatal("expected trailing empty user turn on unanswered functionCall")
		}
		contents := doc.Get("request.contents").Array()
		if len(contents) != 3 || contents[2].Get("role").String() != "user" {
			t.Fatalf("expected trailing user turn: %s", doc.String())
		}
	})
}

func TestStripAntigravityThinkingForUnsignedClaudePrefillDoc(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"generationConfig":{"maxOutputTokens":4096,"thinkingConfig":{"thinkingBudget":2048}},"contents":[{"role":"user","parts":[{"text":"JSON"}]},{"role":"model","parts":[{"text":"{"}]}]}}`)
	if !StripAntigravityThinkingForUnsignedClaudePrefillDoc("claude-sonnet-4-5-thinking", doc) {
		t.Fatal("expected thinkingConfig to be stripped for unsigned Claude 4.5 prefill")
	}
	if doc.Get("request.generationConfig.thinkingConfig").Exists() {
		t.Fatalf("thinkingConfig still exists: %s", doc.String())
	}
	if doc.Get("request.generationConfig.maxOutputTokens").Int() != 4096 {
		t.Fatalf("maxOutputTokens lost: %s", doc.String())
	}

	signedDoc := ojson.NewDocString(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingBudget":2048}},"contents":[{"role":"user","parts":[{"text":"JSON"}]},{"role":"model","parts":[{"thought":true,"text":"plan","thoughtSignature":"Es0Bvalid"},{"text":"{"}]}]}}`)
	if StripAntigravityThinkingForUnsignedClaudePrefillDoc("claude-sonnet-4-5-thinking", signedDoc) {
		t.Fatalf("signed thought prefill should retain thinkingConfig: %s", signedDoc.String())
	}
}

func TestOpenAIChatPrefillStitching(t *testing.T) {
	origReq := []byte(`{"messages":[{"role":"user","content":"JSON"},{"role":"assistant","content":"{\"k\": ","prefix":true}]}`)
	nonStreamResp := []byte(`{"id":"1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"123}"},"finish_reason":"stop"}]}`)
	merged := EnsureOpenAIChatPrefillPrefix(origReq, nonStreamResp)
	if got := ojson.GetBytes(merged, "choices.0.message.content").String(); got != `{"k": 123}` {
		t.Fatalf("EnsureOpenAIChatPrefillPrefix = %q, want %q", got, `{"k": 123}`)
	}

	stitcher := NewOpenAIChatPrefillStreamStitcher(sdktranslator.FormatOpenAI, origReq)
	if stitcher == nil {
		t.Fatal("expected non-nil stitcher")
	}
	c1 := stitcher.Apply([][]byte{[]byte(`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`)})
	if ojson.GetBytes(c1[0], "choices.0.delta.content").Exists() {
		t.Fatalf("role-only chunk should not receive content yet: %s", c1[0])
	}
	c2 := stitcher.Apply([][]byte{[]byte(`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"123}"},"finish_reason":null}]}`)})
	if got := ojson.GetBytes(c2[0], "choices.0.delta.content").String(); got != `{"k": 123}` {
		t.Fatalf("first text delta = %q, want %q", got, `{"k": 123}`)
	}
}

package responses

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityResponsesWebSearchFallsBackToRequestModelSupport(t *testing.T) {
	const model = "gemini-request-scoped-web-search"
	input := []byte(`{"input":"Find public information","tools":[{"type":"web_search"}]}`)
	caps := &registry.NativeCapabilities{}
	info := &registry.ModelInfo{ID: model, SupportsWebSearch: true, NativeCapabilities: caps}
	convert := func() sdktranslator.RequestEnvelope {
		return ConvertOpenAIResponsesRequestEnvelopeToAntigravity(t.Context(), sdktranslator.RequestEnvelope{Model: model, Body: input, ModelInfo: info})
	}
	out := convert()
	if out.Err != nil || ojson.GetBytesNoCopy(out.Body, "requestType").String() != "web_search" {
		t.Fatalf("request-scoped search capability was ignored: %v; %s", out.Err, out.Body)
	}
	veto := false
	caps.WebSearch = &veto
	out = convert()
	if out.Err != nil || ojson.GetBytesNoCopy(out.Body, "requestType").String() == "web_search" {
		t.Fatalf("explicit capability veto was ignored: %v; %s", out.Err, out.Body)
	}
}

func TestAntigravityResponsesJoinsUserTurnsAfterRemovingUnsignedThought(t *testing.T) {
	const input = `{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"unsigned history","thought":true}]},{"role":"user","parts":[{"text":"second"}]}]}`
	body := rewriteOpenAIResponsesReasoningForAntigravityClaude("claude-sonnet-4-5", []byte(input))
	turns := ojson.GetBytesNoCopy(body, "contents").Array()
	if len(turns) != 1 || turns[0].Get("parts.0.text").String() != "first" || turns[0].Get("parts.1.text").String() != "second" || strings.Contains(string(body), "unsigned history") {
		t.Fatalf("did not safely normalize adjacent user turns: %s", body)
	}
}

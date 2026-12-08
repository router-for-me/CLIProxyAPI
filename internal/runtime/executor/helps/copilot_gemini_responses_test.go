package helps

import (
	"bytes"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/gemini"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotGeminiTranslatorIsolation(t *testing.T) {
	const source = `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup","callId":"client-id"}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","callId":"client-id","response":{"result":"ok"}}}]}]}`
	raw := []byte(source)
	responses := CopilotTranslationRegistry(translator.FormatGemini, translator.FormatOpenAIResponse)
	for _, tc := range []struct {
		registry                 *translator.Registry
		target                   translator.Format
		callPath, resultPath, id string
	}{
		{translator.Default(), translator.FormatOpenAI, "messages.0.tool_calls.0.id", "messages.1.tool_call_id", "client-id"},
		{translator.Default(), translator.FormatCodex, "input.0.call_id", "input.1.call_id", "call_gemini_0000000000000001"},
		{responses, translator.FormatOpenAIResponse, "input.0.call_id", "input.1.call_id", "client-id"},
	} {
		t.Run(tc.target.String(), func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				result := tc.registry.TranslateRequestEnvelope(t.Context(), translator.FormatGemini, tc.target, translator.RequestEnvelope{
					Format: translator.FormatGemini, Model: "gpt-5.1-codex", Body: raw, Stream: stream,
				})
				if result.Err != nil {
					t.Fatal(result.Err)
				}
				out := ojson.ParseBytes(result.Body)
				if out.Get(tc.callPath).String() != tc.id || out.Get(tc.resultPath).String() != tc.id {
					t.Fatalf("expected both tool IDs to be %q, got %s", tc.id, result.Body)
				}
				if tc.target == translator.FormatCodex {
					if out.Get("stream").Type != ojson.True || out.Get("store").Type != ojson.False || out.Get("parallel_tool_calls").Type != ojson.True ||
						out.Get("include").Raw != `["reasoning.encrypted_content"]` || out.Get("reasoning.effort").String() != "medium" {
						t.Fatalf("unexpected Codex defaults: %s", result.Body)
					}
				} else if tc.target == translator.FormatOpenAIResponse {
					if !out.Get("stream").Exists() || out.Get("stream").Bool() != stream || out.Get("store").Exists() ||
						out.Get("parallel_tool_calls").Exists() || out.Get("include").Exists() || out.Get("reasoning").Exists() {
						t.Fatalf("unexpected Copilot Responses defaults: %s", result.Body)
					}
				}
				if !bytes.Equal(raw, []byte(source)) {
					t.Fatal("translation mutated the caller's Gemini transcript")
				}
			}
		})
	}
}

func TestCopilotGeminiResponsesToolResults(t *testing.T) {
	const generated = "call_gemini_0000000000000001"
	for _, tc := range []struct {
		name, calls, results string
		wantIDs              string
	}{
		{"result alias only", `{"functionCall":{"name":"lookup"}}`, `{"functionResponse":{"name":"lookup","callId":"alias"}}`, generated},
		{"conflicting alias", `{"functionCall":{"id":"original","callId":"alias","name":"lookup"}}`, `{"functionResponse":{"callId":"alias","name":"lookup"}}`, "original"},
		{"canonical ID wins", `{"function_call":{"id":"original","call_id":"snake","callId":"alias","name":"lookup"}}`, `{"function_response":{"call_id":"original","callId":"alias","name":"lookup"}}`, "original"},
		{"reversed names", `{"functionCall":{"name":"read","id":"a"}},{"functionCall":{"name":"write","id":"b"}}`, `{"functionResponse":{"name":"write","callId":"other-b"}},{"functionResponse":{"name":"read","callId":"other-a"}}`, "b,a"},
		{"reversed without IDs", `{"functionCall":{"name":"read","id":"a"}},{"functionCall":{"name":"write","id":"b"}}`, `{"functionResponse":{"name":"write"}},{"functionResponse":{"name":"read"}}`, "b,a"},
		{"repeated names in order", `{"functionCall":{"name":"read","id":"a"}},{"functionCall":{"name":"write","id":"b"}},{"functionCall":{"name":"read","id":"c"}}`, `{"functionResponse":{"name":"write"}},{"functionResponse":{"name":"read"}},{"functionResponse":{"name":"read"}}`, "b,a,c"},
		{"unknown name without ID", `{"functionCall":{"name":"read","id":"a"}}`, `{"functionResponse":{"name":"other"}}`, ""},
		{"reversed explicit aliases", `{"function_call":{"name":"read","callId":"a"}},{"function_call":{"name":"read","callId":"b"}}`, `{"function_response":{"name":"read","callId":"b"}},{"function_response":{"name":"read","callId":"a"}}`, "b,a"},
		{"ambiguous alias", `{"functionCall":{"name":"read","id":"a"}},{"functionCall":{"name":"read","id":"b"}}`, `{"functionResponse":{"name":"read","callId":"unknown"}}`, ""},
		{"standalone result", "", `{"functionResponse":{"name":"lookup","callId":"standalone"}}`, "standalone"},
		{"media precedes tool on the same part", `{"inline_data":{"mime_type":"image/png","data":"YQ=="},"functionCall":{"name":"lookup"}},{"fileData":{"fileUri":"gs://bucket/file"},"functionCall":{"name":"lookup"}},{"functionCall":{"name":"lookup"}}`, `{"functionResponse":{"name":"lookup","callId":"alias"}}`, generated},
		{"escaped tool alias", `{"function_call":{"name":"lookup","call\u0049d":"wire"}}`, `{"function_response":{"name":"lookup","call\u0049d":"wire"}}`, "wire"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"contents":[{"role":"model","parts":[` + tc.calls + `]},{"role":"user","parts":[` + tc.results + `]}]}`)
			wire, err := convertCopilotGeminiRequestToResponses("gpt-5.1-codex", body, false)
			if tc.wantIDs == "" {
				if err == nil || !strings.Contains(err.Error(), "matching call IDs") {
					t.Fatalf("expected a request for matching call IDs, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, item := range ojson.GetBytesNoCopy(wire, "input").Array() {
				if item.Get("type").String() == "function_call_output" {
					ids = append(ids, item.Get("call_id").String())
				}
			}
			if strings.Join(ids, ",") != tc.wantIDs {
				t.Fatalf("result IDs = %v, want %s", ids, tc.wantIDs)
			}
		})
	}
}

func TestCopilotGeminiResponsesServiceTierKeepsCodexUltrafastOffWire(t *testing.T) {
	for _, tc := range []struct {
		body, wantTier string
		wantExists     bool
	}{
		{`{"service_tier":"ultrafast","contents":[]}`, "", false},
		{`{"service_tier":"fast","contents":[]}`, "priority", true},
		{`{"service_tier":"priority","contents":[]}`, "priority", true},
		{`{"service_tier":"default","contents":[]}`, "", false},
	} {
		wire, errConvert := convertCopilotGeminiRequestToResponses("gpt-5.1-codex", []byte(tc.body), false)
		if errConvert != nil {
			t.Fatalf("convertCopilotGeminiRequestToResponses(%s) error = %v", tc.body, errConvert)
		}
		tier := ojson.GetBytesNoCopy(wire, "service_tier")
		if tier.Exists() != tc.wantExists || tier.String() != tc.wantTier {
			t.Errorf("%s: service_tier = %s (exists %v), want %q (exists %v); wire=%s", tc.body, tier.Raw, tier.Exists(), tc.wantTier, tc.wantExists, wire)
		}
	}
}
func TestCopilotGeminiResponsesExplicitEffort(t *testing.T) {
	for _, tc := range []struct{ body, effort string }{
		{`{}`, ""},
		{`{"generationConfig":{"thinkingConfig":{"includeThoughts":true}}}`, ""},
		{`{"generation_config":{"thinking_config":{"thinking_budget":-2}}}`, ""},
		{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`, "medium"},
		{`{"generation_config":{"thinking_level":"medium"}}`, "medium"},
		{`{"generationConfig":{"thinkingConfig":{"thinkingBudget":8192}}}`, "medium"},
		{`{"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`, "none"},
		{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}`, "high"},
	} {
		wire, err := convertCopilotGeminiRequestToResponses("gpt-5.1-codex", []byte(tc.body), false)
		if err != nil {
			t.Fatal(err)
		}
		if effort := ojson.GetBytesNoCopy(wire, "reasoning.effort"); effort.String() != tc.effort || effort.Exists() != (tc.effort != "") {
			t.Errorf("%s: reasoning.effort = %s, want %q", tc.body, effort.Raw, tc.effort)
		}
	}
}

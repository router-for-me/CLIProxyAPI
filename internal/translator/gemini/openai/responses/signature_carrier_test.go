package responses

import (
	"context"
	"github.com/MoeForge/moego/base64"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestGeminiResponsesCarrierRoundTrip(t *testing.T) {
	for _, testCase := range []struct {
		direction  string
		targetKind string
	}{
		{geminiResponsesCarrierNext, geminiResponsesCarrierText},
		{geminiResponsesCarrierPrevious, geminiResponsesCarrierFunction},
		{geminiResponsesCarrierStandalone, geminiResponsesCarrierAny},
	} {
		encoded := encodeGeminiResponsesCarrier(testResponsesGeminiThoughtSignature, testCase.direction, testCase.targetKind)
		signature, direction, targetKind, marked, ok := decodeGeminiResponsesCarrier(encoded)
		if !marked || !ok || signature != testResponsesGeminiThoughtSignature || direction != testCase.direction || targetKind != testCase.targetKind {
			t.Fatalf("carrier round-trip = %q/%q/%q marked=%v ok=%v", signature, direction, targetKind, marked, ok)
		}
	}
}

func TestNormalizeGeminiResponsesCarriersDropsMalformedEnvelope(t *testing.T) {
	items := ojson.Parse(`[{"type":"reasoning","encrypted_content":"` + geminiResponsesCarrierPrefix + `previous:text:not-base64!","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"safe"}]}]`).Array()
	normalized, hasCarrier := normalizeGeminiResponsesCarriers(items)
	if hasCarrier || len(normalized) != 1 || normalized[0].Get("type").String() != "message" || strings.Contains(normalized[0].Raw, geminiResponsesCarrierPrefix) {
		t.Fatalf("malformed carrier was preserved: %v", normalized)
	}
}

func TestConvertOpenAIResponsesRequestToGemini_DecodesCarrierForAliasModel(t *testing.T) {
	carrier := encodeGeminiResponsesCarrier(testResponsesGeminiThoughtSignature, geminiResponsesCarrierNext, geminiResponsesCarrierText)
	request := []byte(`{"model":"alias-without-provider-name","input":[{"type":"reasoning","encrypted_content":"` + carrier + `","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}`)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
	part := ojson.GetBytesNoCopy(translated, "contents.0.parts.0")
	if part.Get("text").String() != "answer" || part.Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || strings.Contains(string(translated), geminiResponsesCarrierPrefix) {
		t.Fatalf("alias model did not decode carrier: %s", translated)
	}
}

func TestGeminiResponsesWrappedUUIDFunctionSignatureRoundTrip(t *testing.T) {
	const providerUUID = "e24830a7-5cd6-42fe-998b-ee539e72b9c3"
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte(providerUUID))
	outer := protowire.AppendTag(nil, 2, protowire.BytesType)
	outer = protowire.AppendBytes(outer, inner)
	signature := base64.StdEncoding.EncodeToString(outer)

	providerResponse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"` + signature + `","functionCall":{"id":"native-call","name":"run","args":{"command":"true"}}}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"wrapped-uuid"}}`
	var state any
	chunks := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash", []byte(`{"model":"alias-without-provider-name"}`), nil, []byte(providerResponse), &state)
	clientItems := make([]string, 0, 2)
	callID := ""
	for _, chunk := range chunks {
		event, data := parseSSEEvent(t, chunk)
		if event != "response.output_item.done" {
			continue
		}
		item := data.Get("item")
		switch item.Get("type").String() {
		case "reasoning":
			decoded, direction, targetKind, marked, ok := decodeGeminiResponsesCarrier(item.Get("encrypted_content").String())
			if !marked || !ok || decoded != signature || direction != geminiResponsesCarrierNext || targetKind != geminiResponsesCarrierFunction {
				t.Fatalf("provider signature carrier = marked:%v ok:%v direction:%q target:%q", marked, ok, direction, targetKind)
			}
			clientItems = append(clientItems, item.Raw)
		case "function_call":
			callID = item.Get("call_id").String()
			clientItems = append(clientItems, item.Raw)
		}
	}
	if len(clientItems) != 2 || callID == "" {
		t.Fatalf("Responses client items = %v, call ID present=%v", clientItems, callID != "")
	}
	clientItems = append(clientItems, `{"type":"function_call_output","call_id":`+strconv.Quote(callID)+`,"output":"ok"}`)
	request := []byte(`{"model":"alias-without-provider-name","input":[` + strings.Join(clientItems, ",") + `]}`)

	translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
	var functionPart ojson.Result
	ojson.GetBytesNoCopy(translated, "contents").ForEach(func(_, content ojson.Result) bool {
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if part.Get("functionCall").Exists() {
				functionPart = part
				return false
			}
			return true
		})
		return !functionPart.Exists()
	})
	if !functionPart.Exists() || functionPart.Get("functionCall.name").String() != "run" || functionPart.Get("functionCall.args.command").String() != "true" {
		t.Fatalf("function carrier did not bind to the native call: %s", translated)
	}
	if got := functionPart.Get("thoughtSignature").String(); got != signature || got == geminiResponsesThoughtSignature {
		t.Fatalf("function signature = %q, want provider-native wrapped UUID signature", got)
	}
	if strings.Contains(string(translated), geminiResponsesCarrierPrefix) {
		t.Fatalf("carrier envelope reached Gemini: %s", translated)
	}
}

func TestConvertOpenAIResponsesRequestToGemini_DecodesLegacyRawCarrierForAliasModel(t *testing.T) {
	request := []byte(`{"model":"alias-without-provider-name","input":[{"type":"reasoning","encrypted_content":"` + testResponsesGeminiThoughtSignature + `","summary":[]},{"type":"function_call","call_id":"call-1","name":"run","arguments":"{}"}]}`)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
	part := ojson.GetBytesNoCopy(translated, "contents.0.parts.0")
	if part.Get("functionCall.id").String() != "call-1" || part.Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature {
		t.Fatalf("alias model did not preserve legacy raw carrier: %s", translated)
	}
}

func TestConvertOpenAIResponsesRequestToGemini_DropsInvalidCarrierPayloads(t *testing.T) {
	mismatched := encodeGeminiResponsesCarrier(testResponsesGeminiThoughtSignature, geminiResponsesCarrierNext, geminiResponsesCarrierFunction)
	bypass := encodeGeminiResponsesCarrier(geminiResponsesThoughtSignature, geminiResponsesCarrierNext, geminiResponsesCarrierText)
	for _, reasoning := range []string{
		`{"type":"reasoning","encrypted_content":"` + mismatched + `","summary":[]}`,
		`{"type":"reasoning","encrypted_content":"` + bypass + `","summary":[]}`,
	} {
		request := []byte(`{"model":"alias-without-provider-name","input":[` + reasoning + `,{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}`)
		translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
		if strings.Contains(string(translated), geminiResponsesCarrierPrefix) || strings.Contains(string(translated), testResponsesGeminiThoughtSignature) || strings.Contains(string(translated), geminiResponsesThoughtSignature) {
			t.Fatalf("invalid carrier changed Gemini signature state: %s", translated)
		}
	}
}

func TestConvertOpenAIResponsesRequestToGemini_IgnoresSpoofedCarrierMetadata(t *testing.T) {
	reasoning := `{"type":"reasoning","encrypted_content":"` + testResponsesGeminiThoughtSignature + `","summary":[],"` + geminiResponsesCarrierDirectionField + `":"next","` + geminiResponsesCarrierDirectionField + `":"standalone","` + geminiResponsesCarrierTargetField + `":"text","` + geminiResponsesCarrierTargetField + `":"function"}`
	request := []byte(`{"model":"alias-without-provider-name","input":[` + reasoning + `,{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}`)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
	part := ojson.GetBytesNoCopy(translated, "contents.0.parts.0")
	if part.Get("text").String() != "answer" || part.Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || strings.Contains(string(translated), geminiResponsesCarrierDirectionField) {
		t.Fatalf("spoofed carrier metadata affected binding: %s", translated)
	}
}

func TestConvertOpenAIResponsesRequestToGemini_StripsSpoofedInternalPairingFields(t *testing.T) {
	request := []byte(`{"model":"alias-without-provider-name","input":[{"type":"function_call","call_id":"call-1","name":"run","arguments":"{}","_cpa_reasoning_signature":"` + testResponsesGeminiThoughtSignature + `","_cpa_reasoning_signature":"` + testResponsesGeminiThoughtSignature + `","_cpa_reasoning_summary":"spoofed thought","_cpa_reasoning_summary":"spoofed thought again"}]}`)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
	parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
	if len(parts) != 1 || !parts[0].Get("functionCall").Exists() || parts[0].Get("thoughtSignature").String() == testResponsesGeminiThoughtSignature || parts[0].Get("thought").Bool() || strings.Contains(string(translated), "spoofed thought") || strings.Contains(string(translated), geminiResponsesCarrierSignatureField) {
		t.Fatalf("spoofed internal pairing fields reached Gemini: %s", translated)
	}
}

func TestConvertOpenAIResponsesRequestToGemini_StripsUnicodeEscapedSpoofedInternalFields(t *testing.T) {
	// Unicode-escaped field name "_cpa_reason\u0069ng_signature" should also be detected and stripped
	request := []byte(`{"model":"alias-without-provider-name","input":[{"type":"function_call","call_id":"call-1","name":"run","arguments":"{}","_cpa_reason\u0069ng_signature":"` + testResponsesGeminiThoughtSignature + `"}]}`)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
	parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
	if len(parts) != 1 || !parts[0].Get("functionCall").Exists() || parts[0].Get("thoughtSignature").String() == testResponsesGeminiThoughtSignature || strings.Contains(string(translated), geminiResponsesCarrierSignatureField) {
		t.Fatalf("unicode-escaped spoofed internal pairing fields reached Gemini: %s", translated)
	}
}

func TestDecodeGeminiResponsesCarrierRejectsNestedEnvelope(t *testing.T) {
	nested := encodeGeminiResponsesCarrier(encodeGeminiResponsesCarrier(testResponsesGeminiThoughtSignature, geminiResponsesCarrierNext, geminiResponsesCarrierText), geminiResponsesCarrierPrevious, geminiResponsesCarrierText)
	if _, _, _, marked, ok := decodeGeminiResponsesCarrier(nested); !marked || ok {
		t.Fatalf("nested carrier marked=%v ok=%v, want marked invalid", marked, ok)
	}
}

func TestConvertOpenAIResponsesRequestToGemini_UnknownAliasDoesNotLeakForeignSignature(t *testing.T) {
	gptSig := validResponsesGPTReasoningSignature()
	request := []byte(`{"model":"alias-without-provider-name","input":[{"type":"reasoning","encrypted_content":"` + gptSig + `","summary":[{"type":"summary_text","text":"foreign reasoning"}]},{"role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("alias-without-provider-name", request, false)
	thoughtPart := ojson.GetBytesNoCopy(translated, "contents.0.parts.0")
	if !thoughtPart.Get("thought").Bool() {
		t.Fatalf("expected thought part for alias model: %s", translated)
	}
	if thoughtPart.Get("thoughtSignature").Exists() {
		t.Fatalf("unknown alias model must not preserve incompatible foreign signature: %s", translated)
	}
}

func TestGeminiResponsesServerSideToolSignatureNotEmittedOrReboundToFunctionCall(t *testing.T) {
	makeGeminiSig := func(tag string) string {
		inner := protowire.AppendTag(nil, 1, protowire.BytesType)
		inner = protowire.AppendBytes(inner, []byte(tag))
		outer := protowire.AppendTag(nil, 2, protowire.BytesType)
		outer = protowire.AppendBytes(outer, inner)
		return base64.StdEncoding.EncodeToString(outer)
	}
	toolCallSig := makeGeminiSig("11111111-1111-4111-8111-111111111111")
	toolRespSig := makeGeminiSig("22222222-2222-4222-8222-222222222222")
	detachedSig := makeGeminiSig("33333333-3333-4333-8333-333333333333")

	t.Run("nonstream_toolCall_and_toolResponse_do_not_emit_detached_carriers_or_bind_functionCall", func(t *testing.T) {
		upstream := []byte(`{"candidates":[{"content":{"role":"model","parts":[` +
			`{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["latest linux kernel"]}},"thoughtSignature":"` + toolCallSig + `"},` +
			`{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}},` +
			`{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"}` +
			`]},"finishReason":"STOP"}],"responseId":"resp_9372_nonstream"}`)

		resp := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", []byte(`{"model":"gemini-4-neon"}`), nil, upstream, nil)
		outputs := ojson.GetBytesNoCopy(resp, "output").Array()
		clientItems := make([]string, 0, len(outputs)+1)
		for _, item := range outputs {
			if item.Get("type").String() == "reasoning" {
				t.Fatalf("server-side tool signatures must not emit detached reasoning carrier: %s", resp)
			}
			clientItems = append(clientItems, item.Raw)
		}
		if len(clientItems) != 1 || ojson.Parse(clientItems[0]).Get("type").String() != "function_call" {
			t.Fatalf("unexpected Turn 1 output items: %s", resp)
		}

		clientItems = append(clientItems, `{"type":"function_call_output","call_id":"call_687","output":"6.8.0"}`)
		turn2Req := []byte(`{"model":"gemini-4-neon","input":[` + strings.Join(clientItems, ",") + `]}`)
		translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-4-neon", turn2Req, false)
		gotSig := ojson.GetBytesNoCopy(translated, "contents.0.parts.0.thoughtSignature").String()
		if gotSig != geminiResponsesThoughtSignature {
			t.Fatalf("replayed functionCall thoughtSignature = %q, want bypass %q; translated=%s", gotSig, geminiResponsesThoughtSignature, translated)
		}
	})

	t.Run("stream_with_preceding_thought_and_server_side_tool_does_not_bind_tool_signature_to_functionCall", func(t *testing.T) {
		chunks := []string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"planning"}]}}],"responseId":"resp_9372_stream"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["latest linux kernel"]}},"thoughtSignature":"` + toolCallSig + `"}]}}],"responseId":"resp_9372_stream"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}}]}}],"responseId":"resp_9372_stream"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"},{"text":"","thoughtSignature":"` + detachedSig + `"}]},"finishReason":"STOP"}],"responseId":"resp_9372_stream"}`,
			"[DONE]",
		}
		var state any
		var completed ojson.Result
		for _, rawChunk := range chunks {
			for _, out := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-4-neon", []byte(`{"model":"gemini-4-neon"}`), nil, []byte(rawChunk), &state) {
				ev, data := parseSSEEvent(t, out)
				if ev == "response.completed" {
					completed = data
				}
			}
		}
		if !completed.Exists() {
			t.Fatal("expected response.completed event")
		}
		outputs := completed.Get("response.output").Array()
		clientItems := make([]string, 0, len(outputs)+1)
		for _, item := range outputs {
			if item.Get("type").String() == "reasoning" && item.Get("encrypted_content").String() != "" {
				t.Fatalf("server-side tool signature leaked into reasoning item encrypted_content: %s", item.Raw)
			}
			clientItems = append(clientItems, item.Raw)
		}
		clientItems = append(clientItems, `{"type":"function_call_output","call_id":"call_687","output":"6.8.0"}`)
		turn2Req := []byte(`{"model":"gemini-4-neon","input":[` + strings.Join(clientItems, ",") + `]}`)
		translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-4-neon", turn2Req, false)
		var fcPart ojson.Result
		ojson.GetBytesNoCopy(translated, "contents").ForEach(func(_, content ojson.Result) bool {
			content.Get("parts").ForEach(func(_, part ojson.Result) bool {
				if part.Get("functionCall").Exists() {
					fcPart = part
					return false
				}
				return true
			})
			return !fcPart.Exists()
		})
		if !fcPart.Exists() {
			t.Fatalf("expected functionCall in translated request: %s", translated)
		}
		if gotSig := fcPart.Get("thoughtSignature").String(); gotSig != geminiResponsesThoughtSignature {
			t.Fatalf("replayed functionCall thoughtSignature = %q, want bypass %q; translated=%s", gotSig, geminiResponsesThoughtSignature, translated)
		}
	})

	t.Run("stream_leading_toolCall_followed_by_detached_signature_does_not_bind_functionCall", func(t *testing.T) {
		chunks := []string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"}]}}],"responseId":"resp_9372_stream_lead"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"` + detachedSig + `"}]}}],"responseId":"resp_9372_stream_lead"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}}]},"finishReason":"STOP"}],"responseId":"resp_9372_stream_lead"}`,
			"[DONE]",
		}
		var state any
		var completed ojson.Result
		for _, rawChunk := range chunks {
			for _, out := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-4-neon", []byte(`{"model":"gemini-4-neon"}`), nil, []byte(rawChunk), &state) {
				ev, data := parseSSEEvent(t, out)
				if ev == "response.completed" {
					completed = data
				}
			}
		}
		if !completed.Exists() {
			t.Fatal("expected response.completed event")
		}
		for _, item := range completed.Get("response.output").Array() {
			if item.Get("type").String() == "reasoning" {
				t.Fatalf("post-toolCall detached signature must not emit reasoning carrier: %s", item.Raw)
			}
		}
	})

	t.Run("nonstream_leading_detached_or_duplicate_tool_signature_does_not_rebind_functionCall", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			parts string
		}{
			{
				name: "same_leading_sig_before_toolCall",
				parts: `{"text":"","thoughtSignature":"` + toolCallSig + `"},` +
					`{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"},` +
					`{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}}`,
			},
			{
				name: "distinct_leading_sig_before_toolCall",
				parts: `{"text":"","thoughtSignature":"` + detachedSig + `"},` +
					`{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"},` +
					`{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}}`,
			},
			{
				name: "duplicate_toolCall_sig_after_functionCall",
				parts: `{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"},` +
					`{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}},` +
					`{"text":"","thoughtSignature":"` + toolCallSig + `"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				upstream := []byte(`{"candidates":[{"content":{"role":"model","parts":[` + tc.parts + `]},"finishReason":"STOP"}],"responseId":"resp_9372_` + tc.name + `"}`)
				resp := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", []byte(`{"model":"gemini-4-neon"}`), nil, upstream, nil)
				outputs := ojson.GetBytesNoCopy(resp, "output").Array()
				clientItems := make([]string, 0, len(outputs)+1)
				for _, item := range outputs {
					if item.Get("type").String() == "reasoning" {
						t.Fatalf("unexpected reasoning carrier in Turn 1 output: %s", resp)
					}
					clientItems = append(clientItems, item.Raw)
				}
				clientItems = append(clientItems, `{"type":"function_call_output","call_id":"call_687","output":"6.8.0"}`)
				turn2Req := []byte(`{"model":"gemini-4-neon","input":[` + strings.Join(clientItems, ",") + `]}`)
				translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-4-neon", turn2Req, false)
				gotSig := ojson.GetBytesNoCopy(translated, "contents.0.parts.0.thoughtSignature").String()
				if gotSig != geminiResponsesThoughtSignature {
					t.Fatalf("replayed functionCall thoughtSignature = %q, want bypass %q; translated=%s", gotSig, geminiResponsesThoughtSignature, translated)
				}
			})
		}
	})

	t.Run("null_server_side_tool_field_does_not_drop_supported_text_part", func(t *testing.T) {
		upstream := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"visible","toolCall":null}]},"finishReason":"STOP"}],"responseId":"resp_9372_null"}`)
		resp := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", []byte(`{"model":"gemini-4-neon"}`), nil, upstream, nil)
		if got := ojson.GetBytesNoCopy(resp, "output.0.content.0.text").String(); got != "visible" {
			t.Fatalf("output text = %q, want visible; resp=%s", got, resp)
		}
	})
}

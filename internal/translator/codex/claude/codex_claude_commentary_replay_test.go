package claude

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// The internal commentary marker is an implementation contract between the
// Codex-to-Claude response translator and the Claude-to-Codex request
// translator. It must never be forwarded to an upstream as a signature.
const testCommentaryMarkerSignature = codexCommentarySignatureMarker

func TestConvertCodexResponseToClaudeNonStream_CommentaryCarriesInternalMarker(t *testing.T) {
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5","output":[
		{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"COMMENTARY_SENTINEL"}]},
		{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"FINAL_SENTINEL"}]}
	],"usage":{"input_tokens":1,"output_tokens":1}}}`)
	var param any
	out := ConvertCodexResponseToClaudeNonStream(context.Background(), "", []byte(`{"messages":[]}`), nil, raw, &param)
	content := ojson.GetBytesNoCopy(out, "content").Array()
	if len(content) != 2 {
		t.Fatalf("expected 2 content blocks, got %s", out)
	}
	if content[0].Get("type").String() != "thinking" || content[0].Get("thinking").String() != "COMMENTARY_SENTINEL" {
		t.Fatalf("commentary should be a thinking block, got %s", content[0].Raw)
	}
	if got := content[0].Get("signature").String(); got != testCommentaryMarkerSignature {
		t.Fatalf("commentary thinking block signature = %q, want internal marker %q", got, testCommentaryMarkerSignature)
	}
	if content[1].Get("type").String() != "text" || content[1].Get("text").String() != "FINAL_SENTINEL" {
		t.Fatalf("final_answer should be a text block, got %s", content[1].Raw)
	}
}

func TestConvertCodexResponseToClaude_StreamCommentaryCarriesInternalMarker(t *testing.T) {
	chunks := [][]byte{
		[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5"}}`),
		[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"commentary"}}`),
		[]byte(`data: {"type":"response.content_part.added","part":{"type":"output_text"}}`),
		[]byte(`data: {"type":"response.output_text.delta","delta":"COMMENTARY_SENTINEL"}`),
		[]byte(`data: {"type":"response.content_part.done","part":{"type":"output_text","text":"COMMENTARY_SENTINEL"}}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"COMMENTARY_SENTINEL"}]}}`),
		[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"final_answer"}}`),
		[]byte(`data: {"type":"response.output_text.delta","delta":"FINAL_SENTINEL"}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"FINAL_SENTINEL"}]}}`),
		[]byte(`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1}}}`),
	}
	got := collectCodexClaudeBlocks(t, chunks)
	if len(got.thinking) != 1 || got.thinking[0] != "COMMENTARY_SENTINEL" {
		t.Fatalf("commentary should be one thinking block, got %q", got.thinking)
	}
	if len(got.signatures) != 1 || got.signatures[0] != testCommentaryMarkerSignature {
		t.Fatalf("commentary should carry exactly the internal marker signature, got %v", got.signatures)
	}
	if len(got.text) != 1 || got.text[0] != "FINAL_SENTINEL" {
		t.Fatalf("final_answer should be the only text block, got %q", got.text)
	}
}

func TestConvertClaudeRequestToCodex_CommentaryMarkerRestoresCommentaryMessage(t *testing.T) {
	payload := []byte(`{"model":"gpt-6.1-sol","max_tokens":128,"messages":[
		{"role":"user","content":"First turn"},
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"COMMENTARY_SENTINEL","signature":"` + testCommentaryMarkerSignature + `"},
			{"type":"text","text":"FINAL_SENTINEL"}
		]},
		{"role":"user","content":"Next turn"}
	]}`)

	for _, stream := range []bool{false, true} {
		result, errConvert := ConvertClaudeRequestToCodex("gpt-6.1-sol", payload, stream)
		if errConvert != nil {
			t.Fatalf("stream=%v: conversion error: %v", stream, errConvert)
		}
		if strings.Contains(string(result), testCommentaryMarkerSignature) {
			t.Fatalf("stream=%v: internal marker leaked into upstream request: %s", stream, result)
		}
		inputs := ojson.GetBytesNoCopy(result, "input").Array()
		if len(inputs) != 4 {
			t.Fatalf("stream=%v: got %d input items, want 4: %s", stream, len(inputs), result)
		}
		commentary := inputs[1]
		if commentary.Get("type").String() != "message" || commentary.Get("role").String() != "assistant" || commentary.Get("phase").String() != "commentary" {
			t.Fatalf("stream=%v: second input should be an assistant commentary message, got %s", stream, commentary.Raw)
		}
		if got := commentary.Get("content.0.type").String(); got != "output_text" {
			t.Fatalf("stream=%v: commentary content type = %q, want output_text", stream, got)
		}
		if got := commentary.Get("content.0.text").String(); got != "COMMENTARY_SENTINEL" {
			t.Fatalf("stream=%v: commentary text = %q, want COMMENTARY_SENTINEL", stream, got)
		}
		if inputs[0].Get("phase").Exists() || inputs[3].Get("phase").Exists() {
			t.Fatalf("stream=%v: user messages must not carry phase: %s", stream, result)
		}
		final := inputs[2]
		if final.Get("type").String() != "message" || final.Get("role").String() != "assistant" || final.Get("phase").String() != "final_answer" {
			t.Fatalf("stream=%v: third input should be a final_answer assistant message, got %s", stream, final.Raw)
		}
		if got := final.Get("content.0.text").String(); got != "FINAL_SENTINEL" {
			t.Fatalf("stream=%v: final text = %q, want FINAL_SENTINEL", stream, got)
		}
		for _, item := range inputs {
			if item.Get("type").String() == "reasoning" {
				t.Fatalf("stream=%v: commentary must not become a reasoning item: %s", stream, result)
			}
		}
	}
}

func TestConvertClaudeRequestToCodex_CommentaryMarkerBeforeToolUseSurvivesToolRoundTrip(t *testing.T) {
	payload := []byte(`{"model":"gpt-6.1-sol","messages":[
		{"role":"user","content":"First turn"},
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"COMMENTARY_SENTINEL","signature":"` + testCommentaryMarkerSignature + `"},
			{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}
		]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}
	]}`)

	result, errConvert := ConvertClaudeRequestToCodex("gpt-6.1-sol", payload, false)
	if errConvert != nil {
		t.Fatalf("conversion error: %v", errConvert)
	}
	if strings.Contains(string(result), testCommentaryMarkerSignature) {
		t.Fatalf("internal marker leaked into upstream request: %s", result)
	}
	inputs := ojson.GetBytesNoCopy(result, "input").Array()
	if len(inputs) != 4 {
		t.Fatalf("got %d input items, want 4: %s", len(inputs), result)
	}
	if inputs[1].Get("phase").String() != "commentary" || inputs[1].Get("content.0.text").String() != "COMMENTARY_SENTINEL" {
		t.Fatalf("commentary message missing before tool call: %s", result)
	}
	if inputs[2].Get("type").String() != "function_call" {
		t.Fatalf("third input should be function_call, got %s", inputs[2].Raw)
	}
	if inputs[3].Get("type").String() != "function_call_output" {
		t.Fatalf("fourth input should be function_call_output, got %s", inputs[3].Raw)
	}
}

func TestConvertClaudeRequestToCodex_CommentaryMarkerRoundTripFromResponse(t *testing.T) {
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5","output":[
		{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"COMMENTARY_SENTINEL"}]},
		{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"FINAL_SENTINEL"}]}
	],"usage":{"input_tokens":1,"output_tokens":1}}}`)
	var param any
	claudeResponse := ConvertCodexResponseToClaudeNonStream(context.Background(), "", []byte(`{"messages":[]}`), nil, raw, &param)
	content := ojson.GetBytesNoCopy(claudeResponse, "content").Raw

	replay := []byte(`{"model":"gpt-6.1-sol","messages":[{"role":"user","content":"First turn"},{"role":"assistant","content":` + content + `},{"role":"user","content":"Next turn"}]}`)
	result, errConvert := ConvertClaudeRequestToCodex("gpt-6.1-sol", replay, false)
	if errConvert != nil {
		t.Fatalf("conversion error: %v", errConvert)
	}
	if !strings.Contains(string(result), "COMMENTARY_SENTINEL") || !strings.Contains(string(result), "FINAL_SENTINEL") {
		t.Fatalf("round trip lost assistant history: %s", result)
	}
	if strings.Contains(string(result), testCommentaryMarkerSignature) {
		t.Fatalf("internal marker leaked into upstream request: %s", result)
	}
	inputs := ojson.GetBytesNoCopy(result, "input").Array()
	if len(inputs) != 4 {
		t.Fatalf("got %d input items, want 4: %s", len(inputs), result)
	}
	if inputs[1].Get("phase").String() != "commentary" {
		t.Fatalf("round trip lost commentary phase: %s", inputs[1].Raw)
	}
	if inputs[2].Get("phase").String() != "final_answer" {
		t.Fatalf("round trip lost final_answer phase: %s", inputs[2].Raw)
	}
}

func TestConvertClaudeRequestToCodex_AssistantTextPhaseInference(t *testing.T) {
	t.Run("plain assistant string and array text close with final_answer", func(t *testing.T) {
		payload := []byte(`{"model":"gpt-6.2-sol","max_tokens":128,"messages":[
			{"role":"user","content":"Turn 1"},
			{"role":"assistant","content":"String reply"},
			{"role":"user","content":"Turn 2"},
			{"role":"assistant","content":[{"type":"text","text":"Array reply"}]},
			{"role":"user","content":"Turn 3"}
		]}`)
		result, errConvert := ConvertClaudeRequestToCodex("gpt-6.2-sol", payload, false)
		if errConvert != nil {
			t.Fatalf("conversion error: %v", errConvert)
		}
		inputs := ojson.GetBytesNoCopy(result, "input").Array()
		if len(inputs) != 5 {
			t.Fatalf("got %d input items, want 5: %s", len(inputs), result)
		}
		for _, idx := range []int{0, 2, 4} {
			if inputs[idx].Get("phase").Exists() {
				t.Fatalf("user input[%d] must not carry phase: %s", idx, inputs[idx].Raw)
			}
		}
		for _, idx := range []int{1, 3} {
			if got := inputs[idx].Get("phase").String(); got != "final_answer" {
				t.Fatalf("assistant input[%d].phase = %q, want final_answer: %s", idx, got, inputs[idx].Raw)
			}
		}
	})

	t.Run("preamble text before tool_use reasoning or commentary uses commentary phase", func(t *testing.T) {
		sig := validCodexReasoningSignature()
		payload := []byte(`{"model":"gpt-6.2-astra","messages":[
			{"role":"user","content":"Check repo"},
			{"role":"assistant","content":[
				{"type":"text","text":"Before reasoning"},
				{"type":"thinking","thinking":"r","signature":"` + sig + `"},
				{"type":"text","text":"Before commentary"},
				{"type":"thinking","thinking":"Relayed commentary","signature":"` + testCommentaryMarkerSignature + `"},
				{"type":"text","text":"Before tool"},
				{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"pwd"}},
				{"type":"text","text":"Closing text"}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}
		]}`)
		result, errConvert := ConvertClaudeRequestToCodex("gpt-6.2-astra", payload, false)
		if errConvert != nil {
			t.Fatalf("conversion error: %v", errConvert)
		}
		inputs := ojson.GetBytesNoCopy(result, "input").Array()
		// user, msg(Before reasoning), reasoning, msg(Before commentary), msg(Relayed commentary), msg(Before tool), function_call, msg(Closing text), function_call_output
		if len(inputs) != 9 {
			t.Fatalf("got %d input items, want 9: %s", len(inputs), result)
		}
		wantPhases := map[int]string{
			1: "commentary",
			3: "commentary",
			4: "commentary",
			5: "commentary",
			7: "final_answer",
		}
		for idx, want := range wantPhases {
			if got := inputs[idx].Get("phase").String(); got != want {
				t.Fatalf("input[%d].phase = %q, want %q: %s", idx, got, want, inputs[idx].Raw)
			}
		}
	})

	t.Run("trailing dropped foreign thinking does not demote final_answer", func(t *testing.T) {
		payload := []byte(`{"model":"gpt-6.2-sol","messages":[
			{"role":"user","content":"Hi"},
			{"role":"assistant","content":[
				{"type":"text","text":"Done"},
				{"type":"thinking","thinking":"claude thought","signature":"EqoBCkgIARABGAIqQ"}
			]},
			{"role":"user","content":"Next"}
		]}`)
		result, errConvert := ConvertClaudeRequestToCodex("gpt-6.2-sol", payload, false)
		if errConvert != nil {
			t.Fatalf("conversion error: %v", errConvert)
		}
		inputs := ojson.GetBytesNoCopy(result, "input").Array()
		if len(inputs) != 3 {
			t.Fatalf("got %d input items, want 3: %s", len(inputs), result)
		}
		if got := inputs[1].Get("phase").String(); got != "final_answer" {
			t.Fatalf("assistant input[1].phase = %q, want final_answer: %s", got, inputs[1].Raw)
		}
	})

	t.Run("no-output tool_search_tool_result and unknown tool_reference do not demote final_answer", func(t *testing.T) {
		payload := []byte(`{"model":"gpt-6.2-sol","messages":[
			{"role":"user","content":"Hi"},
			{"role":"assistant","content":[
				{"type":"text","text":"Done"},
				{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[]}},
				{"type":"tool_reference","tool_name":"UnknownDeferredTool"}
			]}
		]}`)
		result, errConvert := ConvertClaudeRequestToCodex("gpt-6.2-sol", payload, false)
		if errConvert != nil {
			t.Fatalf("conversion error: %v", errConvert)
		}
		inputs := ojson.GetBytesNoCopy(result, "input").Array()
		if len(inputs) != 2 {
			t.Fatalf("got %d input items, want 2: %s", len(inputs), result)
		}
		if got := inputs[1].Get("phase").String(); got != "final_answer" {
			t.Fatalf("assistant input[1].phase = %q, want final_answer: %s", got, inputs[1].Raw)
		}
	})

	t.Run("consecutive split assistant messages demote earlier text to commentary", func(t *testing.T) {
		payload := []byte(`{"model":"gpt-6.2-sol","messages":[
			{"role":"user","content":"Run checks"},
			{"role":"assistant","content":[{"type":"text","text":"Let me check first."}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]},
			{"role":"assistant","content":[{"type":"text","text":"Part one"}]},
			{"role":"assistant","content":[{"type":"text","text":"Final part"}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"foreign","signature":"EqoBCkgIARABGAIqQ"}]},
			{"role":"user","content":"Thanks"}
		]}`)
		result, errConvert := ConvertClaudeRequestToCodex("gpt-6.2-sol", payload, false)
		if errConvert != nil {
			t.Fatalf("conversion error: %v", errConvert)
		}
		inputs := ojson.GetBytesNoCopy(result, "input").Array()
		// user, commentary("Let me check first."), function_call, function_call_output, commentary("Part one"), final_answer("Final part"), user
		if len(inputs) != 7 {
			t.Fatalf("got %d input items, want 7: %s", len(inputs), result)
		}
		if got := inputs[1].Get("phase").String(); got != "commentary" {
			t.Fatalf("split preamble input[1].phase = %q, want commentary: %s", got, inputs[1].Raw)
		}
		if got := inputs[4].Get("phase").String(); got != "commentary" {
			t.Fatalf("split first text input[4].phase = %q, want commentary: %s", got, inputs[4].Raw)
		}
		if got := inputs[5].Get("phase").String(); got != "final_answer" {
			t.Fatalf("split closing text input[5].phase = %q, want final_answer: %s", got, inputs[5].Raw)
		}
	})

	t.Run("non-GPT responses targets do not receive inferred phase while GPT and aliases do", func(t *testing.T) {
		payload := []byte(`{"model":"placeholder","messages":[
			{"role":"user","content":"Hi"},
			{"role":"assistant","content":[{"type":"text","text":"Answer"}]},
			{"role":"user","content":"Next"}
		]}`)
		for _, tc := range []struct {
			name string
			fn   func() ([]byte, error)
		}{
			{
				name: "codex grok",
				fn:   func() ([]byte, error) { return ConvertClaudeRequestToCodex("grok-4.5", payload, false) },
			},
			{
				name: "codex meta muse",
				fn:   func() ([]byte, error) { return ConvertClaudeRequestToCodex("muse-spark-1.3", payload, false) },
			},
			{
				name: "codex kimi",
				fn:   func() ([]byte, error) { return ConvertClaudeRequestToCodex("kimi-k2.5", payload, false) },
			},
			{
				name: "generic responses unknown model",
				fn:   func() ([]byte, error) { return ConvertClaudeRequestToResponses("my-unknown-model", payload, false) },
			},
		} {
			result, errConvert := tc.fn()
			if errConvert != nil {
				t.Fatalf("%s conversion error: %v", tc.name, errConvert)
			}
			inputs := ojson.GetBytesNoCopy(result, "input").Array()
			if inputs[1].Get("phase").Exists() {
				t.Fatalf("%s must not receive inferred assistant phase: %s", tc.name, inputs[1].Raw)
			}
		}
		for _, tc := range []struct {
			name string
			fn   func() ([]byte, error)
		}{
			{
				name: "codex gpt",
				fn:   func() ([]byte, error) { return ConvertClaudeRequestToCodex("gpt-6.2-sol", payload, false) },
			},
			{
				name: "responses gpt",
				fn:   func() ([]byte, error) { return ConvertClaudeRequestToResponses("gpt-6.2-sol", payload, false) },
			},
			{
				name: "codex unmapped deployment alias",
				fn:   func() ([]byte, error) { return ConvertClaudeRequestToCodex("my-deployment", payload, false) },
			},
		} {
			result, errConvert := tc.fn()
			if errConvert != nil {
				t.Fatalf("%s conversion error: %v", tc.name, errConvert)
			}
			inputs := ojson.GetBytesNoCopy(result, "input").Array()
			if got := inputs[1].Get("phase").String(); got != "final_answer" {
				t.Fatalf("%s assistant phase = %q, want final_answer: %s", tc.name, got, inputs[1].Raw)
			}
		}
	})
}

func TestConvertClaudeRequestToCodexWithCompat_CommentaryMarkerRestoresTextNotReasoning(t *testing.T) {
	payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"COMMENTARY_SENTINEL","signature":"` + testCommentaryMarkerSignature + `"}]}]}`)

	result, errConvert := ConvertClaudeRequestToCodexWithCompat("deepseek-v4", payload, false)
	if errConvert != nil {
		t.Fatalf("conversion error: %v", errConvert)
	}
	if strings.Contains(string(result), testCommentaryMarkerSignature) {
		t.Fatalf("internal marker leaked into upstream request: %s", result)
	}
	inputs := ojson.GetBytesNoCopy(result, "input").Array()
	if len(inputs) != 1 {
		t.Fatalf("got %d input items, want 1: %s", len(inputs), result)
	}
	if inputs[0].Get("type").String() != "message" || inputs[0].Get("phase").String() != "commentary" || inputs[0].Get("content.0.text").String() != "COMMENTARY_SENTINEL" {
		t.Fatalf("compat replay should restore a commentary message, got %s", inputs[0].Raw)
	}
}

package gemini

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestConvertCodexResponseToGemini_IncompleteTerminal(t *testing.T) {
	ctx := context.Background()
	terminal := []byte(`{"type":"response.incomplete","response":{"id":"resp_1","model":"gpt-5.5","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)

	var param any
	streamOut := ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", nil, nil, append([]byte("data: "), terminal...), &param)
	if len(streamOut) != 1 {
		t.Fatalf("expected 1 streaming terminal chunk, got %d", len(streamOut))
	}
	if got := ojson.GetBytesNoCopy(streamOut[0], "candidates.0.finishReason").String(); got != "MAX_TOKENS" {
		t.Fatalf("stream finishReason = %q, want MAX_TOKENS; payload=%s", got, streamOut[0])
	}

	nonStreamOut := ConvertCodexResponseToGeminiNonStream(ctx, "gemini-2.5-pro", nil, nil, terminal, nil)
	if got := ojson.GetBytesNoCopy(nonStreamOut, "candidates.0.finishReason").String(); got != "MAX_TOKENS" {
		t.Fatalf("non-stream finishReason = %q, want MAX_TOKENS; payload=%s", got, nonStreamOut)
	}
}

func TestConvertCodexResponseToGemini_StreamEmptyOutputUsesOutputItemDoneMessageFallback(t *testing.T) {
	ctx := context.Background()
	originalRequest := []byte(`{"tools":[]}`)
	var param any

	chunks := [][]byte{
		[]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]},\"output_index\":0}"),
		[]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}"),
	}

	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(outputs, ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, chunk, &param)...)
	}

	found := false
	for _, out := range outputs {
		if ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.text").String() == "ok" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected fallback content from response.output_item.done message; outputs=%q", outputs)
	}
}

func TestConvertCodexResponseToGemini_StreamPartialImageEmitsInlineData(t *testing.T) {
	ctx := context.Background()
	originalRequest := []byte(`{"tools":[]}`)
	var param any

	chunk := []byte(`data: {"type":"response.image_generation_call.partial_image","item_id":"ig_123","output_format":"png","partial_image_b64":"aGVsbG8=","partial_image_index":0}`)
	out := ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, chunk, &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.inlineData.data").String()
	if got != "aGVsbG8=" {
		t.Fatalf("expected inlineData.data %q, got %q; chunk=%s", "aGVsbG8=", got, string(out[0]))
	}

	gotMime := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.inlineData.mimeType").String()
	if gotMime != "image/png" {
		t.Fatalf("expected inlineData.mimeType %q, got %q; chunk=%s", "image/png", gotMime, string(out[0]))
	}

	out = ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, chunk, &param)
	if len(out) != 0 {
		t.Fatalf("expected duplicate image chunk to be suppressed, got %d", len(out))
	}
}

func TestConvertCodexResponseToGemini_StreamImageGenerationCallDoneEmitsInlineData(t *testing.T) {
	ctx := context.Background()
	originalRequest := []byte(`{"tools":[]}`)
	var param any

	out := ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, []byte(`data: {"type":"response.image_generation_call.partial_image","item_id":"ig_123","output_format":"png","partial_image_b64":"aGVsbG8=","partial_image_index":0}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	out = ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, []byte(`data: {"type":"response.output_item.done","item":{"id":"ig_123","type":"image_generation_call","output_format":"png","result":"aGVsbG8="}}`), &param)
	if len(out) != 0 {
		t.Fatalf("expected output_item.done to be suppressed when identical to last partial image, got %d", len(out))
	}

	out = ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, []byte(`data: {"type":"response.output_item.done","item":{"id":"ig_123","type":"image_generation_call","output_format":"jpeg","result":"Ymll"}}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	got := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.inlineData.data").String()
	if got != "Ymll" {
		t.Fatalf("expected inlineData.data %q, got %q; chunk=%s", "Ymll", got, string(out[0]))
	}

	gotMime := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0.inlineData.mimeType").String()
	if gotMime != "image/jpeg" {
		t.Fatalf("expected inlineData.mimeType %q, got %q; chunk=%s", "image/jpeg", gotMime, string(out[0]))
	}
}

func TestConvertCodexResponseToGemini_NonStreamImageGenerationCallAddsInlineDataPart(t *testing.T) {
	ctx := context.Background()
	originalRequest := []byte(`{"tools":[]}`)

	raw := []byte(`{"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"usage":{"input_tokens":1,"output_tokens":1},"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]},{"type":"image_generation_call","output_format":"png","result":"aGVsbG8="}]}}`)
	out := ConvertCodexResponseToGeminiNonStream(ctx, "gemini-2.5-pro", originalRequest, nil, raw, nil)

	got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.1.inlineData.data").String()
	if got != "aGVsbG8=" {
		t.Fatalf("expected inlineData.data %q, got %q; chunk=%s", "aGVsbG8=", got, string(out))
	}

	gotMime := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.1.inlineData.mimeType").String()
	if gotMime != "image/png" {
		t.Fatalf("expected inlineData.mimeType %q, got %q; chunk=%s", "image/png", gotMime, string(out))
	}
}

func TestConvertCodexResponseToGemini_StreamPreservesFunctionCallID(t *testing.T) {
	ctx := context.Background()
	originalRequest := []byte(`{"tools":[]}`)
	var param any

	out := ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_gateway","name":"lookup","arguments":"{\"query\":\"status\"}"}}`), &param)
	if len(out) != 0 {
		t.Fatalf("expected function call output to be buffered, got %d chunks", len(out))
	}

	out = ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", originalRequest, nil, []byte(`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1}}}`), &param)
	if len(out) == 0 {
		t.Fatal("expected buffered function call to be emitted on completion")
	}

	got := ""
	for _, chunk := range out {
		if value := ojson.GetBytesNoCopy(chunk, "candidates.0.content.parts.0.functionCall.id").String(); value != "" {
			got = value
			break
		}
	}
	if got != "call_gateway" {
		t.Fatalf("expected functionCall.id %q, got %q; chunks=%q", "call_gateway", got, out)
	}
}

func TestConvertCodexResponseToGemini_ReasoningThoughtSignature(t *testing.T) {
	ctx := context.Background()
	signature := testGeminiMetaThoughtSignature()

	t.Run("non-stream summary carries signature", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-spark-1.3","created_at":1,"usage":{"input_tokens":1,"output_tokens":2},"output":[{"type":"reasoning","encrypted_content":"` + signature + `","summary":[{"type":"summary_text","text":"thinking summary"}]},{"type":"message","content":[{"type":"output_text","text":"answer"}]}]}}`)
		out := ConvertCodexResponseToGeminiNonStream(ctx, "muse-spark-1.3", nil, nil, raw, nil)
		part := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0")
		if !part.Get("thought").Bool() || part.Get("text").String() != "thinking summary" {
			t.Fatalf("part.0 = %s, want thought summary part; payload=%s", part.Raw, out)
		}
		if got := part.Get("thoughtSignature").String(); got != encodeGeminiCodexThoughtSignature(signature) {
			t.Fatalf("thoughtSignature is not the carrier-encoded Meta signature; payload=%s", out)
		}
		// The Gemini wire form must survive an official-SDK-style []byte
		// JSON decode (standard base64), and unwrap back to the raw signature.
		var sdkPart struct {
			ThoughtSignature []byte `json:"thoughtSignature"`
		}
		if err := json.Unmarshal([]byte(part.Raw), &sdkPart); err != nil {
			t.Fatalf("SDK []byte decode of thoughtSignature failed: %v", err)
		}
		if got := decodeGeminiCodexThoughtSignature(part.Get("thoughtSignature").String()); got != signature {
			t.Fatalf("carrier round-trip = %q, want raw Meta signature", got)
		}
		if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.1.text").String(); got != "answer" {
			t.Fatalf("part.1 text = %q, want answer; payload=%s", got, out)
		}
	})

	t.Run("non-stream empty summary still carries signature", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-spark-1.3","created_at":1,"usage":{"input_tokens":1,"output_tokens":2},"output":[{"type":"reasoning","encrypted_content":"` + signature + `","summary":[]},{"type":"message","content":[{"type":"output_text","text":"answer"}]}]}}`)
		out := ConvertCodexResponseToGeminiNonStream(ctx, "muse-spark-1.3", nil, nil, raw, nil)
		part := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0")
		if !part.Get("thought").Bool() || part.Get("thoughtSignature").String() != encodeGeminiCodexThoughtSignature(signature) {
			t.Fatalf("part.0 = %s, want empty thought carrier with signature; payload=%s", part.Raw, out)
		}
	})

	t.Run("stream signature attaches to next text part", func(t *testing.T) {
		var param any
		done := []byte(`data: {"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"` + signature + `","summary":[]}}`)
		if out := ConvertCodexResponseToGemini(ctx, "muse-spark-1.3", nil, nil, done, &param); len(out) != 0 {
			t.Fatalf("reasoning done emitted %d chunks before a visible carrier, want 0", len(out))
		}
		out := ConvertCodexResponseToGemini(ctx, "muse-spark-1.3", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"answer"}`), &param)
		if len(out) != 1 {
			t.Fatalf("text delta emitted %d chunks, want 1", len(out))
		}
		part := ojson.GetBytesNoCopy(out[0], "candidates.0.content.parts.0")
		if part.Get("text").String() != "answer" || part.Get("thoughtSignature").String() != encodeGeminiCodexThoughtSignature(signature) {
			t.Fatalf("text part = %s, want answer with Meta thoughtSignature", part.Raw)
		}
	})
}

func TestConvertCodexResponseToGemini_StreamMultipleFunctionCallsKeepSignatureAndOrder(t *testing.T) {
	ctx := context.Background()
	signature := testGeminiMetaThoughtSignature()
	var param any
	var outputs [][]byte
	events := [][]byte{
		[]byte(`data: {"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"` + signature + `","summary":[]}}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_a","name":"alpha","arguments":"{}"}}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_b","name":"beta","arguments":"{}"}}`),
		[]byte(`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1}}}`),
	}
	for _, event := range events {
		outputs = append(outputs, ConvertCodexResponseToGemini(ctx, "muse-spark-1.3", nil, nil, event, &param)...)
	}
	var names []string
	signatureOnAlpha := false
	for _, chunk := range outputs {
		for _, part := range ojson.GetBytesNoCopy(chunk, "candidates.0.content.parts").Array() {
			name := part.Get("functionCall.name").String()
			if name == "" {
				continue
			}
			names = append(names, name)
			if name == "alpha" && decodeGeminiCodexThoughtSignature(part.Get("thoughtSignature").String()) == signature {
				signatureOnAlpha = true
			}
		}
	}
	if len(names) != 2 || names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("function calls = %v, want [alpha beta] in order; outputs=%q", names, outputs)
	}
	if !signatureOnAlpha {
		t.Fatalf("first function call lost the pending Meta thoughtSignature; outputs=%q", outputs)
	}
}

func TestConvertCodexResponseToGeminiNonStream_MultiSummaryRoundTrip(t *testing.T) {
	ctx := context.Background()
	signature := testGeminiMetaThoughtSignature()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_multi","model":"muse-spark-1.3","created_at":1,"usage":{"input_tokens":1,"output_tokens":2},"output":[{"type":"reasoning","encrypted_content":"` + signature + `","summary":[{"type":"summary_text","text":"step A"},{"type":"summary_text","text":"step B"}]},{"type":"message","content":[{"type":"output_text","text":"final answer"}]}]}}`)
	geminiOut := ConvertCodexResponseToGeminiNonStream(ctx, "muse-spark-1.3", nil, nil, raw, nil)

	partsRaw := ojson.GetBytesNoCopy(geminiOut, "candidates.0.content.parts").Raw
	reqPayload := []byte(`{"model":"muse-spark-1.3","contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":` + partsRaw + `},{"role":"user","parts":[{"text":"next"}]}]}`)
	codexIn, _ := ConvertGeminiRequestToCodex("deployment-alias", reqPayload, false)

	reasoning := ojson.GetBytesNoCopy(codexIn, "input.1")
	if reasoning.Get("type").String() != "reasoning" || reasoning.Get("encrypted_content").String() != signature {
		t.Fatalf("round-trip reasoning item = %s, want Meta signature", reasoning.Raw)
	}
	summaries := reasoning.Get("summary").Array()
	if len(summaries) != 2 || summaries[0].Get("text").String() != "step A" || summaries[1].Get("text").String() != "step B" {
		t.Fatalf("round-trip summaries = %s, want [step A, step B]", reasoning.Get("summary").Raw)
	}

	// Streaming done-only reasoning item without prior deltas must still emit
	// its summary thought parts and attach the signature to the next text delta.
	var streamParam any
	doneOnly := []byte(`data: {"type":"response.output_item.done","item":{"id":"rs_done_only","type":"reasoning","encrypted_content":"` + signature + `","summary":[{"type":"summary_text","text":"done-only thought"}]}}`)
	doneChunks := ConvertCodexResponseToGemini(ctx, "muse-spark-1.3", nil, nil, doneOnly, &streamParam)
	if len(doneChunks) != 1 || !ojson.GetBytesNoCopy(doneChunks[0], "candidates.0.content.parts.0.thought").Bool() || ojson.GetBytesNoCopy(doneChunks[0], "candidates.0.content.parts.0.text").String() != "done-only thought" {
		t.Fatalf("done-only reasoning chunks = %q, want thought summary chunk", doneChunks)
	}
	textChunks := ConvertCodexResponseToGemini(ctx, "muse-spark-1.3", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"visible"}`), &streamParam)
	if len(textChunks) != 1 || decodeGeminiCodexThoughtSignature(ojson.GetBytesNoCopy(textChunks[0], "candidates.0.content.parts.0.thoughtSignature").String()) != signature {
		t.Fatalf("text chunk after done-only reasoning = %q, want carrier signature", textChunks)
	}

	// Two consecutive streamed reasoning items must flush the first item's
	// signature before the second item's thought deltas so each reasoning item
	// keeps its own summary on replay.
	sig2 := signature + "." + strings.Repeat("Zy9", 21)[:62]
	var consecutiveParam any
	var streamedParts []string
	for _, ev := range [][]byte{
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_1","delta":"first summary"}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","encrypted_content":"` + signature + `","summary":[{"type":"summary_text","text":"first summary"}]}}`),
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_2","delta":"second summary"}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"id":"rs_2","type":"reasoning","encrypted_content":"` + sig2 + `","summary":[{"type":"summary_text","text":"second summary"}]}}`),
		[]byte(`data: {"type":"response.output_text.delta","delta":"answer"}`),
	} {
		for _, chunk := range ConvertCodexResponseToGemini(ctx, "muse-spark-1.3", nil, nil, ev, &consecutiveParam) {
			for _, p := range ojson.GetBytesNoCopy(chunk, "candidates.0.content.parts").Array() {
				streamedParts = append(streamedParts, p.Raw)
			}
		}
	}
	replayReq := []byte(`{"model":"muse-spark-1.3","contents":[{"role":"user","parts":[{"text":"q"}]},{"role":"model","parts":[` + strings.Join(streamedParts, ",") + `]},{"role":"user","parts":[{"text":"next"}]}]}`)
	replayCodex, _ := ConvertGeminiRequestToCodex("muse-spark-1.3", replayReq, false)
	if ojson.GetBytesNoCopy(replayCodex, "input.1.summary.0.text").String() != "first summary" || ojson.GetBytesNoCopy(replayCodex, "input.2.summary.0.text").String() != "second summary" {
		t.Fatalf("replayed consecutive reasoning items = %s, want separate summaries", replayCodex)
	}

	// Whitespace-only and space-padded thought chunks must round-trip without
	// trimming inter-word spaces.
	var wsParam any
	var wsParts []string
	for _, ev := range [][]byte{
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_ws","delta":"Hello"}`),
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_ws","delta":" "}`),
		[]byte(`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_ws","delta":"world"}`),
		[]byte(`data: {"type":"response.output_item.done","item":{"id":"rs_ws","type":"reasoning","encrypted_content":"` + signature + `","summary":[]}}`),
		[]byte(`data: {"type":"response.output_text.delta","delta":"ok"}`),
	} {
		for _, chunk := range ConvertCodexResponseToGemini(ctx, "muse-spark-1.3", nil, nil, ev, &wsParam) {
			for _, p := range ojson.GetBytesNoCopy(chunk, "candidates.0.content.parts").Array() {
				wsParts = append(wsParts, p.Raw)
			}
		}
	}
	wsReplayReq := []byte(`{"model":"muse-spark-1.3","contents":[{"role":"user","parts":[{"text":"q"}]},{"role":"model","parts":[` + strings.Join(wsParts, ",") + `]},{"role":"user","parts":[{"text":"next"}]}]}`)
	wsReplayCodex, _ := ConvertGeminiRequestToCodex("muse-spark-1.3", wsReplayReq, false)
	wsSummaries := ojson.GetBytesNoCopy(wsReplayCodex, "input.1.summary").Array()
	if len(wsSummaries) != 3 || wsSummaries[0].Get("text").String()+wsSummaries[1].Get("text").String()+wsSummaries[2].Get("text").String() != "Hello world" {
		t.Fatalf("whitespace thought chunks round-trip = %s, want ['Hello',' ','world']", ojson.GetBytesNoCopy(wsReplayCodex, "input.1.summary").Raw)
	}
}

func TestConvertCodexResponseToGeminiNonStreamPreservesFunctionCallID(t *testing.T) {
	ctx := context.Background()
	originalRequest := []byte(`{"tools":[]}`)

	raw := []byte(`{"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"usage":{"input_tokens":1,"output_tokens":1},"output":[{"type":"function_call","call_id":"call_gateway","name":"lookup","arguments":"{\"query\":\"status\"}"}]}}`)
	out := ConvertCodexResponseToGeminiNonStream(ctx, "gemini-2.5-pro", originalRequest, nil, raw, nil)

	got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionCall.id").String()
	if got != "call_gateway" {
		t.Fatalf("expected functionCall.id %q, got %q; chunk=%s", "call_gateway", got, string(out))
	}
}

func TestConvertCodexResponseToGemini_CompletedTerminalSetsStop(t *testing.T) {
	var param any
	terminal := []byte(`{"type":"response.completed","response":{"id":"r1","status":"completed","usage":{"input_tokens":3,"output_tokens":1}}}`)
	out := ConvertCodexResponseToGemini(context.Background(), "gpt-test", nil, nil, append([]byte("data: "), terminal...), &param)
	if len(out) != 1 || ojson.GetBytesNoCopy(out[0], "candidates.0.finishReason").String() != "STOP" {
		t.Fatalf("want one chunk with finishReason STOP, got %q", out)
	}
}

func TestConvertCodexResponseToGemini_RefusalStreamAndNonStream(t *testing.T) {
	const refusalText = "I'm sorry, but I can't help with that request."
	ctx := context.Background()

	t.Run("streamed_refusal_delta_no_duplicate", func(t *testing.T) {
		var param any
		events := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.refusal.delta","output_index":0,"item_id":"msg_1","delta":"I'm sorry, but I can't help with that request."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		var texts []string
		for _, ev := range events {
			for _, out := range ConvertCodexResponseToGemini(ctx, "muse-ember-1.0", nil, nil, ev, &param) {
				for _, part := range ojson.GetBytesNoCopy(out, "candidates.0.content.parts").Array() {
					if txt := part.Get("text").String(); txt != "" {
						texts = append(texts, txt)
					}
				}
			}
		}
		if got := strings.Join(texts, ""); got != refusalText {
			t.Fatalf("stream text = %q, want %q", got, refusalText)
		}
	})

	t.Run("done_only_refusal_fallback", func(t *testing.T) {
		var param any
		events := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		var texts []string
		for _, ev := range events {
			for _, out := range ConvertCodexResponseToGemini(ctx, "muse-ember-1.0", nil, nil, ev, &param) {
				for _, part := range ojson.GetBytesNoCopy(out, "candidates.0.content.parts").Array() {
					if txt := part.Get("text").String(); txt != "" {
						texts = append(texts, txt)
					}
				}
			}
		}
		if got := strings.Join(texts, ""); got != refusalText {
			t.Fatalf("done-only stream text = %q, want %q", got, refusalText)
		}
	})

	t.Run("empty_refusal_delta_does_not_suppress_done_fallback", func(t *testing.T) {
		var param any
		events := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.refusal.delta","output_index":0,"item_id":"msg_1","delta":""}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		var texts []string
		for _, ev := range events {
			for _, out := range ConvertCodexResponseToGemini(ctx, "muse-ember-1.0", nil, nil, ev, &param) {
				for _, part := range ojson.GetBytesNoCopy(out, "candidates.0.content.parts").Array() {
					if txt := part.Get("text").String(); txt != "" {
						texts = append(texts, txt)
					}
				}
			}
		}
		if got := strings.Join(texts, ""); got != refusalText {
			t.Fatalf("empty-delta fallback stream text = %q, want %q", got, refusalText)
		}
	})

	t.Run("nonstream_refusal", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-ember-1.0","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}]}}`)
		out := ConvertCodexResponseToGeminiNonStream(ctx, "muse-ember-1.0", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.text").String(); got != refusalText {
			t.Fatalf("nonstream text = %q, want %q; body=%s", got, refusalText, out)
		}
	})

	t.Run("nonstream_empty_refusal_falls_back_to_text", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-ember-1.0","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"","text":"I'm sorry, but I can't help with that request."}]}]}}`)
		out := ConvertCodexResponseToGeminiNonStream(ctx, "muse-ember-1.0", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.text").String(); got != refusalText {
			t.Fatalf("nonstream fallback text = %q, want %q; body=%s", got, refusalText, out)
		}
	})
}

func TestConvertCodexResponseToGemini_StreamFunctionCallsOmitPrematureFinishReason(t *testing.T) {
	ctx := context.Background()

	t.Run("parallel_function_calls_completed", func(t *testing.T) {
		var param any
		var outputs [][]byte
		events := [][]byte{
			[]byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_a","name":"alpha","arguments":"{\"x\":1}"}}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_b","name":"beta","arguments":"{\"y\":2}"}}`),
			[]byte(`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":2}}}`),
		}
		for _, ev := range events {
			outputs = append(outputs, ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", nil, nil, ev, &param)...)
		}
		if len(outputs) != 3 {
			t.Fatalf("got %d chunks, want 3; outputs=%q", len(outputs), outputs)
		}
		for i := 0; i < 2; i++ {
			if fr := ojson.GetBytesNoCopy(outputs[i], "candidates.0.finishReason"); fr.Exists() {
				t.Fatalf("function_call chunk %d unexpectedly set finishReason=%q; payload=%s", i, fr.String(), outputs[i])
			}
		}
		if got := ojson.GetBytesNoCopy(outputs[2], "candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("terminal chunk finishReason = %q, want STOP; payload=%s", got, outputs[2])
		}
	})

	t.Run("function_call_then_incomplete_max_tokens", func(t *testing.T) {
		var param any
		var outputs [][]byte
		events := [][]byte{
			[]byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_a","name":"alpha","arguments":"{\"x\":1}"}}`),
			[]byte(`data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1,"output_tokens":2}}}`),
		}
		for _, ev := range events {
			outputs = append(outputs, ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", nil, nil, ev, &param)...)
		}
		if len(outputs) != 2 {
			t.Fatalf("got %d chunks, want 2; outputs=%q", len(outputs), outputs)
		}
		if fr := ojson.GetBytesNoCopy(outputs[0], "candidates.0.finishReason"); fr.Exists() {
			t.Fatalf("function_call chunk unexpectedly set finishReason=%q before incomplete terminal; payload=%s", fr.String(), outputs[0])
		}
		if got := ojson.GetBytesNoCopy(outputs[1], "candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("terminal chunk finishReason = %q, want MAX_TOKENS; payload=%s", got, outputs[1])
		}
	})
}

func TestConvertCodexResponseToGemini_InvalidOrTruncatedFunctionCallArguments(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		rawArgs  string
		wantArgs string
	}{
		{
			name:     "truncated_object",
			rawArgs:  `{"query":"trunc`,
			wantArgs: `{}`,
		},
		{
			name:     "trailing_garbage",
			rawArgs:  `{"query":"ok"} trailing`,
			wantArgs: `{}`,
		},
		{
			name:     "non_object_array",
			rawArgs:  `[1,2]`,
			wantArgs: `{}`,
		},
		{
			name:     "whitespace_padded_valid_object",
			rawArgs:  `  {"query":"ok"}  `,
			wantArgs: `{"query":"ok"}`,
		},
	}

	for _, tc := range cases {
		t.Run("stream_"+tc.name, func(t *testing.T) {
			itemDoc := ojson.NewDocString(`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"lookup","arguments":""}}`)
			_ = itemDoc.Set("item.arguments", tc.rawArgs)

			var param any
			var outputs [][]byte
			outputs = append(outputs, ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", nil, nil, append([]byte("data: "), itemDoc.Bytes()...), &param)...)
			outputs = append(outputs, ConvertCodexResponseToGemini(ctx, "gemini-2.5-pro", nil, nil, []byte(`data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1,"output_tokens":2}}}`), &param)...)
			if len(outputs) != 2 {
				t.Fatalf("got %d chunks, want 2; outputs=%q", len(outputs), outputs)
			}
			if !ojson.ValidBytes(outputs[0]) {
				t.Fatalf("stream chunk is not valid JSON: %s", outputs[0])
			}
			if got := ojson.GetBytesNoCopy(outputs[0], "candidates.0.content.parts.0.functionCall.args").Raw; got != tc.wantArgs {
				t.Fatalf("stream functionCall.args = %s, want %s; payload=%s", got, tc.wantArgs, outputs[0])
			}
		})

		t.Run("nonstream_"+tc.name, func(t *testing.T) {
			respDoc := ojson.NewDocString(`{"type":"response.incomplete","response":{"id":"resp_1","created_at":1700000000,"incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1,"output_tokens":2},"output":[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":""}]}}`)
			_ = respDoc.Set("response.output.0.arguments", tc.rawArgs)

			out := ConvertCodexResponseToGeminiNonStream(ctx, "gemini-2.5-pro", nil, nil, respDoc.Bytes(), nil)
			if !ojson.ValidBytes(out) {
				t.Fatalf("non-stream response is not valid JSON: %s", out)
			}
			if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionCall.args").Raw; got != tc.wantArgs {
				t.Fatalf("non-stream functionCall.args = %s, want %s; payload=%s", got, tc.wantArgs, out)
			}
		})
	}
}

func TestConvertCodexResponseToGemini_RestoresShortenedNameFromSnakeCaseDeclarations_Issue8098(t *testing.T) {
	ctx := context.Background()
	prefix := strings.Repeat("a", 65)
	tool1 := prefix + "_first"
	tool2 := prefix + "_second"

	origReqDoc := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	_ = origReqDoc.Set("tools.0.function_declarations.0.name", tool1)
	_ = origReqDoc.Set("tools.0.function_declarations.1.name", tool2)
	origReq := origReqDoc.Bytes()

	shortMap := buildShortNameMap([]string{tool1, tool2})
	short2 := shortMap[tool2]

	respDoc := ojson.NewDocString(`{"type":"response.completed","response":{"id":"resp_1","created_at":1700000000,"usage":{"input_tokens":1,"output_tokens":2},"output":[{"type":"function_call","call_id":"call_1","name":"","arguments":"{}"}]}}`)
	_ = respDoc.Set("response.output.0.name", short2)

	out := ConvertCodexResponseToGeminiNonStream(ctx, "gemini-2.5-pro", origReq, nil, respDoc.Bytes(), nil)
	if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionCall.name").String(); got != tool2 {
		t.Fatalf("functionCall.name = %q, want %q; out=%s", got, tool2, out)
	}
}

func TestConvertCodexResponseToGemini_UsageMetadataCachedAndReasoningTokens(t *testing.T) {
	ctx := context.Background()

	assertUsage := func(t *testing.T, payload []byte, wantPrompt, wantCandidates, wantTotal, wantCached, wantThoughts int64) {
		t.Helper()
		if got := ojson.GetBytesNoCopy(payload, "usageMetadata.promptTokenCount").Int(); got != wantPrompt {
			t.Fatalf("promptTokenCount = %d, want %d; payload=%s", got, wantPrompt, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "usageMetadata.candidatesTokenCount").Int(); got != wantCandidates {
			t.Fatalf("candidatesTokenCount = %d, want %d; payload=%s", got, wantCandidates, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "usageMetadata.totalTokenCount").Int(); got != wantTotal {
			t.Fatalf("totalTokenCount = %d, want %d; payload=%s", got, wantTotal, payload)
		}
		cachedRes := ojson.GetBytesNoCopy(payload, "usageMetadata.cachedContentTokenCount")
		if wantCached > 0 {
			if !cachedRes.Exists() || cachedRes.Int() != wantCached {
				t.Fatalf("cachedContentTokenCount = %s (exists=%v), want %d; payload=%s", cachedRes.Raw, cachedRes.Exists(), wantCached, payload)
			}
		} else if cachedRes.Exists() {
			t.Fatalf("expected cachedContentTokenCount omitted, got %s; payload=%s", cachedRes.Raw, payload)
		}
		thoughtsRes := ojson.GetBytesNoCopy(payload, "usageMetadata.thoughtsTokenCount")
		if wantThoughts > 0 {
			if !thoughtsRes.Exists() || thoughtsRes.Int() != wantThoughts {
				t.Fatalf("thoughtsTokenCount = %s (exists=%v), want %d; payload=%s", thoughtsRes.Raw, thoughtsRes.Exists(), wantThoughts, payload)
			}
		} else if thoughtsRes.Exists() {
			t.Fatalf("expected thoughtsTokenCount omitted, got %s; payload=%s", thoughtsRes.Raw, payload)
		}
	}

	tests := []struct {
		name           string
		eventType      string
		usageJSON      string
		wantPrompt     int64
		wantCandidates int64
		wantTotal      int64
		wantCached     int64
		wantThoughts   int64
	}{
		{
			name:           "cached_read_and_reasoning_tokens",
			eventType:      "response.completed",
			usageJSON:      `{"input_tokens":34539,"input_tokens_details":{"cached_tokens":34304,"cache_write_tokens":235},"output_tokens":401,"output_tokens_details":{"reasoning_tokens":120},"total_tokens":34940}`,
			wantPrompt:     34539,
			wantCandidates: 281,
			wantTotal:      34940,
			wantCached:     34304,
			wantThoughts:   120,
		},
		{
			name:           "cached_read_with_zero_reasoning_and_cache_write_ignored",
			eventType:      "response.completed",
			usageJSON:      `{"input_tokens":15000,"input_tokens_details":{"cached_tokens":12000,"cache_write_tokens":3000},"output_tokens":250,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":15250}`,
			wantPrompt:     15000,
			wantCandidates: 250,
			wantTotal:      15250,
			wantCached:     12000,
			wantThoughts:   0,
		},
		{
			name:           "cache_write_only_does_not_populate_cached_content",
			eventType:      "response.completed",
			usageJSON:      `{"input_tokens":12000,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":12000},"output_tokens":100,"total_tokens":12100}`,
			wantPrompt:     12000,
			wantCandidates: 100,
			wantTotal:      12100,
			wantCached:     0,
			wantThoughts:   0,
		},
		{
			name:           "incomplete_all_output_tokens_are_reasoning",
			eventType:      "response.incomplete",
			usageJSON:      `{"input_tokens":5000,"input_tokens_details":{"cached_tokens":4096},"output_tokens":1024,"output_tokens_details":{"reasoning_tokens":1024}}`,
			wantPrompt:     5000,
			wantCandidates: 0,
			wantTotal:      6024,
			wantCached:     4096,
			wantThoughts:   1024,
		},
		{
			name:           "reasoning_exceeds_output_floors_candidates_at_zero",
			eventType:      "response.completed",
			usageJSON:      `{"input_tokens":100,"output_tokens":10,"output_tokens_details":{"reasoning_tokens":25}}`,
			wantPrompt:     100,
			wantCandidates: 0,
			wantTotal:      125,
			wantCached:     0,
			wantThoughts:   25,
		},
		{
			name:           "explicit_total_tokens_takes_precedence_over_sum",
			eventType:      "response.completed",
			usageJSON:      `{"input_tokens":100,"output_tokens":40,"output_tokens_details":{"reasoning_tokens":10},"total_tokens":155}`,
			wantPrompt:     100,
			wantCandidates: 30,
			wantTotal:      155,
			wantCached:     0,
			wantThoughts:   10,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"type":"` + tc.eventType + `","response":{"id":"resp_usage","created_at":1700000000,"incomplete_details":{"reason":"max_output_tokens"},"usage":` + tc.usageJSON + `,"output":[]}}`)

			var param any
			streamOut := ConvertCodexResponseToGemini(ctx, "gpt-6.2-astra", nil, nil, append([]byte("data: "), payload...), &param)
			if len(streamOut) != 1 {
				t.Fatalf("expected 1 stream chunk, got %d", len(streamOut))
			}
			assertUsage(t, streamOut[0], tc.wantPrompt, tc.wantCandidates, tc.wantTotal, tc.wantCached, tc.wantThoughts)

			nonStreamOut := ConvertCodexResponseToGeminiNonStream(ctx, "gpt-6.2-astra", nil, nil, payload, nil)
			if len(nonStreamOut) == 0 {
				t.Fatalf("expected non-empty non-stream response")
			}
			assertUsage(t, nonStreamOut, tc.wantPrompt, tc.wantCandidates, tc.wantTotal, tc.wantCached, tc.wantThoughts)
		})
	}

	t.Run("null_or_missing_usage_omits_token_counts", func(t *testing.T) {
		for _, payload := range [][]byte{
			[]byte(`{"type":"response.completed","response":{"id":"resp_null","usage":null,"output":[]}}`),
			[]byte(`{"type":"response.completed","response":{"id":"resp_missing","output":[]}}`),
		} {
			var param any
			streamOut := ConvertCodexResponseToGemini(ctx, "gpt-6.2-astra", nil, nil, append([]byte("data: "), payload...), &param)
			if len(streamOut) != 1 {
				t.Fatalf("expected 1 stream chunk, got %d", len(streamOut))
			}
			for _, out := range [][]byte{
				streamOut[0],
				ConvertCodexResponseToGeminiNonStream(ctx, "gpt-6.2-astra", nil, nil, payload, nil),
			} {
				for _, field := range []string{
					"usageMetadata.promptTokenCount",
					"usageMetadata.candidatesTokenCount",
					"usageMetadata.totalTokenCount",
					"usageMetadata.cachedContentTokenCount",
					"usageMetadata.thoughtsTokenCount",
				} {
					if ojson.GetBytesNoCopy(out, field).Exists() {
						t.Fatalf("expected %s omitted when usage is null/missing; payload=%s", field, out)
					}
				}
			}
		}
	})
}

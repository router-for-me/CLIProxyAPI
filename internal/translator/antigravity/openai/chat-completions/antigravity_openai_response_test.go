package chat_completions

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestFinishReasonToolCallsNotOverwritten(t *testing.T) {
	ctx := context.Background()
	var param any

	// Chunk 1: Contains functionCall - should set SawToolCall = true
	chunk1 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"list_files","args":{"path":"."}}}]}}]}}`)
	result1 := ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk1, &param)

	// Verify chunk1 has no finish_reason (null)
	if len(result1) != 1 {
		t.Fatalf("Expected 1 result from chunk1, got %d", len(result1))
	}
	fr1 := ojson.GetBytesNoCopy(result1[0], "choices.0.finish_reason")
	if fr1.Exists() && fr1.String() != "" && fr1.Type.String() != "Null" {
		t.Errorf("Expected finish_reason to be null in chunk1, got: %v", fr1.String())
	}

	// Chunk 2: Contains finishReason STOP + usage (final chunk, no functionCall)
	// This simulates what the upstream sends AFTER the tool call chunk
	chunk2 := []byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20,"totalTokenCount":30}}}`)
	result2 := ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk2, &param)

	// Verify chunk2 has finish_reason: "tool_calls" (not "stop")
	if len(result2) != 1 {
		t.Fatalf("Expected 1 result from chunk2, got %d", len(result2))
	}
	fr2 := ojson.GetBytesNoCopy(result2[0], "choices.0.finish_reason").String()
	if fr2 != "tool_calls" {
		t.Errorf("Expected finish_reason 'tool_calls', got: %s", fr2)
	}

	// Verify native_finish_reason is lowercase upstream value
	nfr2 := ojson.GetBytesNoCopy(result2[0], "choices.0.native_finish_reason").String()
	if nfr2 != "stop" {
		t.Errorf("Expected native_finish_reason 'stop', got: %s", nfr2)
	}
}

func TestFinishReasonStopForNormalText(t *testing.T) {
	ctx := context.Background()
	var param any

	// Chunk 1: Text content only
	chunk1 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Hello world"}]}}]}}`)
	ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk1, &param)

	// Chunk 2: Final chunk with STOP
	chunk2 := []byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)
	result2 := ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk2, &param)

	// Verify finish_reason is "stop" (no tool calls were made)
	fr := ojson.GetBytesNoCopy(result2[0], "choices.0.finish_reason").String()
	if fr != "stop" {
		t.Errorf("Expected finish_reason 'stop', got: %s", fr)
	}
}

func TestFinishReasonMaxTokens(t *testing.T) {
	ctx := context.Background()
	var param any

	// Chunk 1: Text content
	chunk1 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Hello"}]}}]}}`)
	ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk1, &param)

	// Chunk 2: Final chunk with MAX_TOKENS
	chunk2 := []byte(`{"response":{"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":100,"totalTokenCount":110}}}`)
	result2 := ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk2, &param)

	// Verify finish_reason is "length" (the OpenAI value for an output token limit)
	fr := ojson.GetBytesNoCopy(result2[0], "choices.0.finish_reason").String()
	if fr != "length" {
		t.Errorf("Expected finish_reason 'length', got: %s", fr)
	}
	// Verify native_finish_reason preserves the upstream value
	nfr := ojson.GetBytesNoCopy(result2[0], "choices.0.native_finish_reason").String()
	if nfr != "max_tokens" {
		t.Errorf("Expected native_finish_reason 'max_tokens', got: %s", nfr)
	}
}

func TestToolCallTakesPriorityOverMaxTokens(t *testing.T) {
	ctx := context.Background()
	var param any

	// Chunk 1: Contains functionCall
	chunk1 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"test","args":{}}}]}}]}}`)
	ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk1, &param)

	// Chunk 2: Final chunk with MAX_TOKENS (but we had a tool call, so tool_calls should win)
	chunk2 := []byte(`{"response":{"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":100,"totalTokenCount":110}}}`)
	result2 := ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk2, &param)

	// Verify finish_reason is "tool_calls" (takes priority over upstream MAX_TOKENS)
	fr := ojson.GetBytesNoCopy(result2[0], "choices.0.finish_reason").String()
	if fr != "tool_calls" {
		t.Errorf("Expected finish_reason 'tool_calls', got: %s", fr)
	}
}

func TestNoFinishReasonOnIntermediateChunks(t *testing.T) {
	ctx := context.Background()
	var param any

	// Chunk 1: Text content (no finish reason, no usage)
	chunk1 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Hello"}]}}]}}`)
	result1 := ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk1, &param)

	// Verify no finish_reason on intermediate chunk
	fr1 := ojson.GetBytesNoCopy(result1[0], "choices.0.finish_reason")
	if fr1.Exists() && fr1.String() != "" && fr1.Type.String() != "Null" {
		t.Errorf("Expected no finish_reason on intermediate chunk, got: %v", fr1)
	}

	// Chunk 2: More text (no finish reason, no usage)
	chunk2 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":" world"}]}}]}}`)
	result2 := ConvertAntigravityResponseToOpenAI(ctx, "model", nil, nil, chunk2, &param)

	// Verify no finish_reason on intermediate chunk
	fr2 := ojson.GetBytesNoCopy(result2[0], "choices.0.finish_reason")
	if fr2.Exists() && fr2.String() != "" && fr2.Type.String() != "Null" {
		t.Errorf("Expected no finish_reason on intermediate chunk, got: %v", fr2)
	}
}

func TestConvertAntigravityResponseToOpenAICompletionTokensIncludeThoughts(t *testing.T) {
	tests := []struct {
		name       string
		chunk      string
		wantOutput int64
	}{
		{
			name:       "candidates and thoughts",
			chunk:      `{"response":{"usageMetadata":{"promptTokenCount":16,"candidatesTokenCount":5,"thoughtsTokenCount":42,"totalTokenCount":63}}}`,
			wantOutput: 47,
		},
		{
			name:       "thoughts without candidates",
			chunk:      `{"response":{"usageMetadata":{"promptTokenCount":16,"thoughtsTokenCount":42,"totalTokenCount":58}}}`,
			wantOutput: 42,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			result := ConvertAntigravityResponseToOpenAI(context.Background(), "model", nil, nil, []byte(tt.chunk), &param)
			if len(result) != 1 {
				t.Fatalf("expected 1 result, got %d", len(result))
			}
			completionTokens := ojson.GetBytesNoCopy(result[0], "usage.completion_tokens")
			if !completionTokens.Exists() || completionTokens.Int() != tt.wantOutput {
				t.Fatalf("completion_tokens = %s, want present with value %d. Output: %s", completionTokens.Raw, tt.wantOutput, result[0])
			}
			if got := ojson.GetBytesNoCopy(result[0], "usage.completion_tokens_details.reasoning_tokens").Int(); got != 42 {
				t.Fatalf("reasoning_tokens = %d, want 42. Output: %s", got, result[0])
			}
			promptTokens := ojson.GetBytesNoCopy(result[0], "usage.prompt_tokens").Int()
			totalTokens := ojson.GetBytesNoCopy(result[0], "usage.total_tokens").Int()
			if promptTokens+completionTokens.Int() != totalTokens {
				t.Fatalf("prompt_tokens + completion_tokens = %d, total_tokens = %d", promptTokens+completionTokens.Int(), totalTokens)
			}
		})
	}
}

func TestConvertAntigravityResponseToOpenAI_SynthesizesStopOnUsageChunkWhenFinishReasonOmitted(t *testing.T) {
	ctx := context.Background()
	var param any

	// Pure thinking chunk with usageMetadata but NO finishReason (reproducing real Antigravity upstream logs).
	// Usage alone does not make a chunk terminal: upstream can keep streaming after it.
	chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"Analyzing..."}]}}],"usageMetadata":{"promptTokenCount":100,"totalTokenCount":150,"thoughtsTokenCount":50},"modelVersion":"gemini-3.7-flash","responseId":"resp-999"}}`)
	result := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, chunk, &param)
	if len(result) != 1 {
		t.Fatalf("expected 1 result from chunk, got %d", len(result))
	}
	if fr := ojson.GetBytesNoCopy(result[0], "choices.0.finish_reason").String(); fr != "" {
		t.Fatalf("usage chunk without finishReason must not be terminal, got %q", fr)
	}

	// The terminal chunk is synthesized on [DONE] instead.
	done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(done) != 1 {
		t.Fatalf("expected 1 synthesized terminal chunk on [DONE], got %d", len(done))
	}
	if fr := ojson.GetBytesNoCopy(done[0], "choices.0.finish_reason").String(); fr != "stop" {
		t.Fatalf("terminal finish_reason = %q, want stop", fr)
	}
}

func TestConvertAntigravityResponseToOpenAI_PreservesFilteredUsageUntilDone(t *testing.T) {
	ctx := context.Background()
	var param any

	// Mirrors a payload already processed by FilterSSEUsageMetadata, which renames
	// non-terminal usage to cpaUsageMetadata. It is inlined so this package keeps no
	// dependency on the executor helpers; the executor tests cover the real filter.
	filtered := []byte(`{"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"Thinking..."}]}}],"modelVersion":"gemini-3.7-flash","responseId":"resp-filtered","cpaUsageMetadata":{"promptTokenCount":100,"totalTokenCount":150,"thoughtsTokenCount":50}}}`)
	result := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, filtered, &param)
	if len(result) != 1 {
		t.Fatalf("expected 1 intermediate result, got %d", len(result))
	}
	if usage := ojson.GetBytesNoCopy(result[0], "usage"); usage.Exists() {
		t.Fatalf("intermediate filtered usage should not be emitted: %s", usage.Raw)
	}
	if finishReason := ojson.GetBytesNoCopy(result[0], "choices.0.finish_reason"); finishReason.String() != "" {
		t.Fatalf("intermediate finish_reason = %q, want null", finishReason.String())
	}

	done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(done) != 1 {
		t.Fatalf("expected 1 synthetic terminal result, got %d", len(done))
	}
	if finishReason := ojson.GetBytesNoCopy(done[0], "choices.0.finish_reason").String(); finishReason != "stop" {
		t.Fatalf("terminal finish_reason = %q, want stop", finishReason)
	}
	if got := ojson.GetBytesNoCopy(done[0], "usage.prompt_tokens").Int(); got != 100 {
		t.Fatalf("terminal prompt_tokens = %d, want 100", got)
	}
	if got := ojson.GetBytesNoCopy(done[0], "usage.total_tokens").Int(); got != 150 {
		t.Fatalf("terminal total_tokens = %d, want 150", got)
	}
}

func TestConvertAntigravityResponseToOpenAI_SynthesizesStopOnDoneWhenFinishReasonAndUsageOmitted(t *testing.T) {
	ctx := context.Background()
	var param any

	// Intermediate text chunk without finishReason or usage
	chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Partial output"}]}}],"modelVersion":"gemini-3.7-flash","responseId":"resp-888"}}`)
	result := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, chunk, &param)
	if len(result) != 1 {
		t.Fatalf("expected 1 result from chunk, got %d", len(result))
	}
	fr1 := ojson.GetBytesNoCopy(result[0], "choices.0.finish_reason")
	if fr1.Exists() && fr1.String() != "" && fr1.Type.String() != "Null" {
		t.Fatalf("expected finish_reason to be null on intermediate chunk, got %v", fr1)
	}

	// [DONE] without prior finishReason or usage -> synthesizes final chunk with finish_reason: "stop"
	done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(done) != 1 {
		t.Fatalf("expected 1 result on [DONE], got %d", len(done))
	}
	frDone := ojson.GetBytesNoCopy(done[0], "choices.0.finish_reason").String()
	if frDone != "stop" {
		t.Fatalf("expected finish_reason 'stop' on [DONE], got %q", frDone)
	}
	if mv := ojson.GetBytesNoCopy(done[0], "model").String(); mv != "gemini-3.7-flash" {
		t.Fatalf("expected model 'gemini-3.7-flash', got %q", mv)
	}
	if rid := ojson.GetBytesNoCopy(done[0], "id").String(); rid != "resp-888" {
		t.Fatalf("expected id 'resp-888', got %q", rid)
	}
}

func TestConvertAntigravityResponseToOpenAI_DoesNotFinalizeEmptyUpstreamStream(t *testing.T) {
	ctx := context.Background()
	var param any

	// A 200 response whose body carried no response chunk must not be reported as
	// a successful empty completion.
	done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(done) != 0 {
		t.Fatalf("empty stream must not synthesize a terminal chunk, got %d results: %s", len(done), done[0])
	}
}

func TestConvertAntigravityResponseToOpenAI_ResponseFreeEventDoesNotStartStream(t *testing.T) {
	ctx := context.Background()
	var param any

	// A JSON keepalive or malformed envelope carries no candidates and no usage,
	// so it must not make an otherwise empty stream look complete.
	for _, chunk := range [][]byte{
		[]byte(`{}`),
		[]byte(`{"response":{}}`),
		[]byte(`{"response":{"candidates":[]}}`),
		[]byte(`{"response":{"candidates":[],"usageMetadata":{}}}`),
	} {
		ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, chunk, &param)
	}
	done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	if len(done) != 0 {
		t.Fatalf("response-free events must not synthesize a terminal chunk, got %d results: %s", len(done), done[0])
	}
}

func TestConvertAntigravityResponseToOpenAI_UsesEmptyObjectWhenFunctionArgsAreOmitted(t *testing.T) {
	ctx := context.Background()
	var param any
	chunk := []byte(`{"response":{"responseId":"resp_1","candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"get_current_time"}}]}}]}}`)

	outputs := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param)
	if len(outputs) != 1 {
		t.Fatalf("output count = %d, want 1; output=%s", len(outputs), outputs)
	}
	if got := ojson.GetBytesNoCopy(outputs[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != "{}" {
		t.Fatalf("function.arguments = %q, want valid empty JSON object %q; output=%s", got, "{}", outputs[0])
	}
}

func TestConvertAntigravityResponseToOpenAI_PreservesArgumentsAfterStreamingToolStart(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"get_value","willContinue":true}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","args":{"value":1}}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
	}

	var arguments strings.Builder
	for _, chunk := range chunks {
		for _, output := range ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param) {
			arguments.WriteString(ojson.GetBytesNoCopy(output, "choices.0.delta.tool_calls.0.function.arguments").String())
		}
	}
	if got := arguments.String(); got != `{"value":1}` {
		t.Fatalf("concatenated function.arguments = %q, want valid JSON %q", got, `{"value":1}`)
	}
}

func TestConvertAntigravityResponseToOpenAI_ContinuesUnnamedFunctionCallAtActiveIndex(t *testing.T) {
	ctx := context.Background()
	var param any

	firstChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"write_file","args":{"path":"a.txt"}}}]}}]}}`)
	firstOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, firstChunk, &param)
	if len(firstOutput) != 1 {
		t.Fatalf("first chunk count = %d, want 1; output=%s", len(firstOutput), firstOutput)
	}
	if got := ojson.GetBytesNoCopy(firstOutput[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != `{"path":"a.txt"}` {
		t.Fatalf("first chunk arguments = %q, want %q; output=%s", got, `{"path":"a.txt"}`, firstOutput[0])
	}

	continuationChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"content":"hello"}}}]}}]}}`)
	continuationOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, continuationChunk, &param)
	if len(continuationOutput) != 1 {
		t.Fatalf("continuation chunk count = %d, want 1; output=%s", len(continuationOutput), continuationOutput)
	}

	toolCall := ojson.GetBytesNoCopy(continuationOutput[0], "choices.0.delta.tool_calls.0")
	if got := toolCall.Get("index").Int(); got != 0 {
		t.Fatalf("continuation index = %d, want 0; output=%s", got, continuationOutput[0])
	}
	if id := toolCall.Get("id"); id.Exists() {
		t.Fatalf("continuation must omit id, got %s; output=%s", id.Raw, continuationOutput[0])
	}
	if name := toolCall.Get("function.name"); name.Exists() {
		t.Fatalf("continuation must omit function.name, got %s; output=%s", name.Raw, continuationOutput[0])
	}
	if got := toolCall.Get("function.arguments").String(); got != `{"content":"hello"}` {
		t.Fatalf("continuation arguments = %q, want %q; output=%s", got, `{"content":"hello"}`, continuationOutput[0])
	}

	textChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"done"}]}}]}}`)
	textOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, textChunk, &param)
	if len(textOutput) != 1 {
		t.Fatalf("text chunk count = %d, want 1; output=%s", len(textOutput), textOutput)
	}
	if tcText := ojson.GetBytesNoCopy(textOutput[0], "choices.0.delta.tool_calls"); tcText.Exists() {
		t.Fatalf("text chunk must not emit extra tool_calls for closed call, got: %s", tcText.Raw)
	}

	terminalChunk := []byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)
	terminalOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, terminalChunk, &param)
	if len(terminalOutput) != 1 {
		t.Fatalf("terminal chunk count = %d, want 1; output=%s", len(terminalOutput), terminalOutput)
	}
	if tcFinal := ojson.GetBytesNoCopy(terminalOutput[0], "choices.0.delta.tool_calls"); tcFinal.Exists() {
		t.Fatalf("terminal chunk must not emit extra tool_calls for closed call, got: %s", tcFinal.Raw)
	}
}

func TestConvertAntigravityResponseToOpenAI_UsesUpstreamIDForUnnamedContinuation(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_a","name":"first","args":{"value":1}}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_b","name":"second","args":{"value":2}}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_a","args":{"extra":3}}}]}}]}}`),
	}

	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(outputs, ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param)...)
	}
	if len(outputs) != 3 {
		t.Fatalf("output count = %d, want 3", len(outputs))
	}
	continuation := ojson.GetBytesNoCopy(outputs[2], "choices.0.delta.tool_calls.0")
	if got := continuation.Get("index").Int(); got != 0 {
		t.Fatalf("continuation index = %d, want index 0 from upstream call_a; output=%s", got, outputs[2])
	}
	if id := continuation.Get("id"); id.Exists() {
		t.Fatalf("continuation must omit id, got %s", id.Raw)
	}
	if name := continuation.Get("function.name"); name.Exists() {
		t.Fatalf("continuation must omit function.name, got %s", name.Raw)
	}
	if got := continuation.Get("function.arguments").String(); got != `{"extra":3}` {
		t.Fatalf("continuation arguments = %q, want %q", got, `{"extra":3}`)
	}
}

func TestConvertAntigravityResponseToOpenAI_ContinuesStreamingFunctionCallAtActiveIndex(t *testing.T) {
	ctx := context.Background()
	var param any

	firstChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"write_file","args":{"path":"a.txt"},"willContinue":true}}]}}]}}`)
	firstOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, firstChunk, &param)
	if len(firstOutput) != 1 {
		t.Fatalf("first chunk count = %d, want 1; output=%s", len(firstOutput), firstOutput)
	}

	continuationChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"content":"hello"}}}]}}]}}`)
	continuationOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, continuationChunk, &param)
	if len(continuationOutput) != 1 {
		t.Fatalf("continuation chunk count = %d, want 1; output=%s", len(continuationOutput), continuationOutput)
	}

	toolCall := ojson.GetBytesNoCopy(continuationOutput[0], "choices.0.delta.tool_calls.0")
	if got := toolCall.Get("index").Int(); got != 0 {
		t.Fatalf("continuation index = %d, want 0; output=%s", got, continuationOutput[0])
	}
	if id := toolCall.Get("id"); id.Exists() {
		t.Fatalf("continuation must omit id, got %s; output=%s", id.Raw, continuationOutput[0])
	}
	if name := toolCall.Get("function.name"); name.Exists() {
		t.Fatalf("continuation must omit function.name, got %s; output=%s", name.Raw, continuationOutput[0])
	}
	if got := toolCall.Get("function.arguments").String(); got != `,"content":"hello"` {
		t.Fatalf("continuation arguments = %q, want %q; output=%s", got, `,"content":"hello"`, continuationOutput[0])
	}

	textChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"done"}]}}]}}`)
	textOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, textChunk, &param)
	if len(textOutput) != 1 {
		t.Fatalf("text chunk count = %d, want 1; output=%s", len(textOutput), textOutput)
	}
	textCalls := ojson.GetBytesNoCopy(textOutput[0], "choices.0.delta.tool_calls")
	if got := textCalls.Array()[0].Get("function.arguments").String(); got != "}" {
		t.Fatalf("text transition argument delta = %q, want closing brace; output=%s", got, textOutput[0])
	}

	terminalChunk := []byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)
	terminalOutput := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, terminalChunk, &param)
	if len(terminalOutput) != 1 {
		t.Fatalf("terminal chunk count = %d, want 1; output=%s", len(terminalOutput), terminalOutput)
	}

	var argumentFragments strings.Builder
	for _, output := range append(firstOutput, append(continuationOutput, append(textOutput, terminalOutput...)...)...) {
		argumentFragments.WriteString(ojson.GetBytesNoCopy(output, "choices.0.delta.tool_calls.0.function.arguments").String())
	}
	if got := argumentFragments.String(); got != `{"path":"a.txt","content":"hello"}` {
		t.Fatalf("concatenated arguments = %q, want valid merged JSON %q", got, `{"path":"a.txt","content":"hello"}`)
	}
}

func TestConvertAntigravityResponseToOpenAI_UsesUpstreamIDForStreamingContinuation(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_a","name":"first","args":{"value":1},"willContinue":true}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_b","name":"second","args":{"value":2},"willContinue":true}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_a","args":{"extra":3}}}]}}]}}`),
	}

	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(outputs, ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param)...)
	}
	continuation := ojson.GetBytesNoCopy(outputs[2], "choices.0.delta.tool_calls.0")
	if got := continuation.Get("index").Int(); got != 0 {
		t.Fatalf("continuation index = %d, want index 0 from upstream call_a; output=%s", got, outputs[2])
	}
	if id := continuation.Get("id"); id.Exists() {
		t.Fatalf("continuation must omit id, got %s", id.Raw)
	}
	if name := continuation.Get("function.name"); name.Exists() {
		t.Fatalf("continuation must omit function.name, got %s", name.Raw)
	}
	if got := continuation.Get("function.arguments").String(); got != `,"extra":3` {
		t.Fatalf("continuation arguments = %q, want %q", got, `,"extra":3`)
	}
}

func TestConvertAntigravityResponseToOpenAI_SingleChunkPartialArgs(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"Paris"}]}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
	}

	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(outputs, ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param)...)
	}
	if len(outputs) != 2 {
		t.Fatalf("output count = %d, want 2", len(outputs))
	}
	call := ojson.GetBytesNoCopy(outputs[0], "choices.0.delta.tool_calls.0")
	if got := call.Get("index").Int(); got != 0 {
		t.Fatalf("index = %d, want 0; output=%s", got, outputs[0])
	}
	if got := call.Get("function.name").String(); got != "get_weather" {
		t.Fatalf("function.name = %q, want get_weather; output=%s", got, outputs[0])
	}
	if got := call.Get("function.arguments").String(); got != `{"city":"Paris"}` {
		t.Fatalf("function.arguments = %q, want %q; output=%s", got, `{"city":"Paris"}`, outputs[0])
	}
	if tcFinal := ojson.GetBytesNoCopy(outputs[1], "choices.0.delta.tool_calls"); tcFinal.Exists() {
		t.Fatalf("terminal chunk must not emit extra tool_calls after completed single-chunk partialArgs, got: %s", tcFinal.Raw)
	}
}

func TestConvertAntigravityResponseToOpenAI_MultiChunkPartialArgs(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.city","stringValue":"York"}],"willContinue":false}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
	}

	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(outputs, ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param)...)
	}
	if len(outputs) != 3 {
		t.Fatalf("output count = %d, want 3", len(outputs))
	}
	cont := ojson.GetBytesNoCopy(outputs[1], "choices.0.delta.tool_calls.0")
	if got := cont.Get("index").Int(); got != 0 {
		t.Fatalf("continuation index = %d, want 0; output=%s", got, outputs[1])
	}
	if id := cont.Get("id"); id.Exists() {
		t.Fatalf("continuation must omit id, got %s", id.Raw)
	}
	if name := cont.Get("function.name"); name.Exists() {
		t.Fatalf("continuation must omit function.name, got %s", name.Raw)
	}
	if tcFinal := ojson.GetBytesNoCopy(outputs[2], "choices.0.delta.tool_calls"); tcFinal.Exists() {
		t.Fatalf("terminal chunk must not emit extra tool_calls after completed partialArgs, got: %s", tcFinal.Raw)
	}

	var arguments strings.Builder
	for _, output := range outputs {
		for _, call := range ojson.GetBytesNoCopy(output, "choices.0.delta.tool_calls").Array() {
			arguments.WriteString(call.Get("function.arguments").String())
		}
	}
	if got := arguments.String(); got != `{"city":"New York"}` {
		t.Fatalf("concatenated partialArgs arguments = %q, want %q", got, `{"city":"New York"}`)
	}
}

func TestConvertAntigravityResponseToOpenAI_RepeatedNamePartialArgsContinuation(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"York"}],"willContinue":false}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
	}

	var arguments strings.Builder
	for _, chunk := range chunks {
		for _, output := range ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param) {
			for _, call := range ojson.GetBytesNoCopy(output, "choices.0.delta.tool_calls").Array() {
				if gotIdx := call.Get("index").Int(); gotIdx != 0 {
					t.Fatalf("tool call index = %d, want 0; output=%s", gotIdx, output)
				}
				arguments.WriteString(call.Get("function.arguments").String())
			}
		}
	}
	if got := arguments.String(); got != `{"city":"New York"}` {
		t.Fatalf("concatenated arguments = %q, want %q", got, `{"city":"New York"}`)
	}
}

func TestConvertAntigravityResponseToOpenAI_ParallelCompleteToolCallsEmitOnceWithoutDuplicatedIndices(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_time","args":{"tz":"UTC"}}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_time","args":{"tz":"America/Santiago"}}},{"functionCall":{"name":"get_time","args":{"tz":"Asia/Tokyo"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
	}

	var indices []int64
	var arguments []string
	for _, chunk := range chunks {
		for _, output := range ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-flash", nil, nil, chunk, &param) {
			for _, call := range ojson.GetBytesNoCopy(output, "choices.0.delta.tool_calls").Array() {
				indices = append(indices, call.Get("index").Int())
				arguments = append(arguments, call.Get("function.arguments").String())
			}
		}
	}

	wantIndices := []int64{0, 1, 2}
	if len(indices) != len(wantIndices) {
		t.Fatalf("stream tool indices = %v, want %v", indices, wantIndices)
	}
	for i, want := range wantIndices {
		if indices[i] != want {
			t.Fatalf("stream tool indices = %v, want %v", indices, wantIndices)
		}
	}
	wantArgs := []string{`{"tz":"UTC"}`, `{"tz":"America/Santiago"}`, `{"tz":"Asia/Tokyo"}`}
	if len(arguments) != len(wantArgs) {
		t.Fatalf("tool arguments = %v, want %v", arguments, wantArgs)
	}
	for i, want := range wantArgs {
		if arguments[i] != want {
			t.Fatalf("tool arguments = %v, want %v", arguments, wantArgs)
		}
	}
}

func TestConvertAntigravityResponseToOpenAI_SingleCompleteToolCallInTerminalChunkEmitsSingleDelta(t *testing.T) {
	ctx := context.Background()
	var param any
	chunk := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_time","args":{"tz":"UTC"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)

	outputs := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-flash", nil, nil, chunk, &param)
	if len(outputs) != 2 {
		t.Fatalf("output count = %d, want 2 (payload + terminal); outputs=%s", len(outputs), outputs)
	}
	calls := ojson.GetBytesNoCopy(outputs[0], "choices.0.delta.tool_calls").Array()
	if len(calls) != 1 {
		t.Fatalf("delta.tool_calls count = %d, want 1; output=%s", len(calls), outputs[0])
	}
	if gotIdx := calls[0].Get("index").Int(); gotIdx != 0 {
		t.Fatalf("tool call index = %d, want 0; output=%s", gotIdx, outputs[0])
	}
	if gotArgs := calls[0].Get("function.arguments").String(); gotArgs != `{"tz":"UTC"}` {
		t.Fatalf("function.arguments = %q, want %q; output=%s", gotArgs, `{"tz":"UTC"}`, outputs[0])
	}
	if tcFinal := ojson.GetBytesNoCopy(outputs[1], "choices.0.delta.tool_calls"); tcFinal.Exists() {
		t.Fatalf("terminal chunk must not emit delta.tool_calls, got: %s", outputs[1])
	}
	if got := ojson.GetBytesNoCopy(outputs[1], "choices.0.finish_reason").String(); got != "tool_calls" {
		t.Fatalf("terminal finish_reason = %q, want tool_calls; output=%s", got, outputs[1])
	}
}

func TestConvertAntigravityResponseToOpenAI_StreamingToolCallExplicitWillContinueFalseClosesImmediately(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"write_file","args":{"path":"a.txt"},"willContinue":true}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","args":{"content":"hello"},"willContinue":false}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
	}

	var outputs [][]byte
	for _, chunk := range chunks {
		outputs = append(outputs, ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param)...)
	}
	if len(outputs) != 3 {
		t.Fatalf("output count = %d, want 3", len(outputs))
	}
	if tcFinal := ojson.GetBytesNoCopy(outputs[2], "choices.0.delta.tool_calls"); tcFinal.Exists() {
		t.Fatalf("terminal chunk must not emit extra tool_calls after willContinue=false, got: %s", tcFinal.Raw)
	}
	var arguments strings.Builder
	for _, output := range outputs {
		for _, call := range ojson.GetBytesNoCopy(output, "choices.0.delta.tool_calls").Array() {
			if gotIdx := call.Get("index").Int(); gotIdx != 0 {
				t.Fatalf("tool call index = %d, want 0; output=%s", gotIdx, output)
			}
			arguments.WriteString(call.Get("function.arguments").String())
		}
	}
	if got := arguments.String(); got != `{"path":"a.txt","content":"hello"}` {
		t.Fatalf("concatenated arguments = %q, want %q", got, `{"path":"a.txt","content":"hello"}`)
	}
}

func TestConvertAntigravityResponseToOpenAI_StreamingToolStartWithoutContinuationClosesToEmptyObject(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"get_value","willContinue":true}}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
	}

	var arguments strings.Builder
	for _, chunk := range chunks {
		for _, output := range ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.8-flash-high", nil, nil, chunk, &param) {
			for _, call := range ojson.GetBytesNoCopy(output, "choices.0.delta.tool_calls").Array() {
				if gotIdx := call.Get("index").Int(); gotIdx != 0 {
					t.Fatalf("tool call index = %d, want 0; output=%s", gotIdx, output)
				}
				arguments.WriteString(call.Get("function.arguments").String())
			}
		}
	}
	if got := arguments.String(); got != `{}` {
		t.Fatalf("concatenated arguments = %q, want %q", got, `{}`)
	}
}

func TestConvertAntigravityResponseToOpenAI_ClosedCompleteToolCallIgnoresEmptySeparatorPart(t *testing.T) {
	ctx := context.Background()
	var param any
	firstChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"get_time","args":{"tz":"UTC"}}}]}}]}}`)
	firstOutputs := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-flash", nil, nil, firstChunk, &param)
	if len(firstOutputs) != 1 {
		t.Fatalf("first chunk output count = %d, want 1", len(firstOutputs))
	}

	separatorChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{}}]}}]}}`)
	separatorOutputs := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-flash", nil, nil, separatorChunk, &param)
	if len(separatorOutputs) != 0 {
		t.Fatalf("empty separator chunk must emit no delta, got %d outputs: %s", len(separatorOutputs), separatorOutputs[0])
	}
}

func TestConvertAntigravityResponseToOpenAINonStreamRestoresDisambiguatedName(t *testing.T) {
	first := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build"
	second := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build_logs"
	original := []byte(`{"tools":[
		{"type":"function","function":{"name":"` + first + `"}},
		{"type":"function","function":{"name":"` + second + `"}}
	]}`)
	mapped := util.SanitizedFunctionNameMap(original)[second]
	responseJSON := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"` + mapped + `","args":{}}}]}}]}}`)

	output := ConvertAntigravityResponseToOpenAINonStream(context.Background(), "gemini-3-flash", original, nil, responseJSON, nil)
	if got := ojson.GetBytesNoCopy(output, "choices.0.message.tool_calls.0.function.name").String(); got != second {
		t.Fatalf("function.name = %q, want %q. Output: %s", got, second, output)
	}
}

func TestConvertAntigravityResponseToOpenAINonStream_DoesNotRemapRestoredCollidingName(t *testing.T) {
	original := []byte(`{"tools":[
		{"type":"function","function":{"name":"mcp/search"}},
		{"type":"function","function":{"name":"mcp_search"}}
	]}`)
	mapped := util.SanitizedFunctionNameMap(original)["mcp_search"]
	responseJSON := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"` + mapped + `","args":{"q":"test"}}}]}}]}}`)

	output := ConvertAntigravityResponseToOpenAINonStream(context.Background(), "gemini-3-flash", original, nil, responseJSON, nil)
	if got := ojson.GetBytesNoCopy(output, "choices.0.message.tool_calls.0.function.name").String(); got != "mcp_search" {
		t.Fatalf("function.name = %q, want %q. Output: %s", got, "mcp_search", output)
	}
}

func TestConvertAntigravityResponseToOpenAINonStream_DoesNotDoubleRestoreChainedAlias(t *testing.T) {
	// Build a 3-tool chain where the third tool's original name equals the
	// disambiguated upstream alias assigned to the first tool.
	twoTools := []byte(`{"tools":[
		{"type":"function","function":{"name":"mcp/search"}},
		{"type":"function","function":{"name":"mcp_search"}}
	]}`)
	firstAlias := util.SanitizedFunctionNameMap(twoTools)["mcp/search"]
	if firstAlias == "" || firstAlias == "mcp/search" {
		t.Fatalf("expected disambiguated alias for mcp/search, got %q", firstAlias)
	}

	original := []byte(`{"tools":[
		{"type":"function","function":{"name":"mcp/search"}},
		{"type":"function","function":{"name":"mcp_search"}},
		{"type":"function","function":{"name":"` + firstAlias + `"}}
	]}`)
	forward := util.SanitizedFunctionNameMap(original)
	if forward["mcp/search"] != firstAlias {
		t.Fatalf("forward[mcp/search] = %q, want %q", forward["mcp/search"], firstAlias)
	}
	thirdMapped := forward[firstAlias]
	if thirdMapped == "" || thirdMapped == firstAlias {
		t.Fatalf("expected disambiguated upstream name for third tool %q, got %q", firstAlias, thirdMapped)
	}

	responseJSON := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"` + thirdMapped + `","args":{"q":"test"}}}]}}]}}`)
	output := ConvertAntigravityResponseToOpenAINonStream(context.Background(), "gemini-3-flash", original, nil, responseJSON, nil)
	if got := ojson.GetBytesNoCopy(output, "choices.0.message.tool_calls.0.function.name").String(); got != firstAlias {
		t.Fatalf("function.name = %q, want %q. Output: %s", got, firstAlias, output)
	}
}

func TestConvertAntigravityResponseToOpenAINonStreamIncludesReasoningContent(t *testing.T) {
	ctx := context.Background()
	responseJSON := []byte(`{
		"response": {
			"candidates": [{
				"index": 0,
				"content": {
					"parts": [
						{"text": "I need to multiply 17 by 24.", "thought": true},
						{"text": "408", "thoughtSignature": "sig-final-answer"}
					]
				},
				"finishReason": "STOP"
			}],
			"usageMetadata": {
				"promptTokenCount": 16,
				"candidatesTokenCount": 3,
				"thoughtsTokenCount": 42,
				"totalTokenCount": 61
			},
			"modelVersion": "gemini-3.1-pro-low",
			"responseId": "resp-reasoning"
		}
	}`)

	output := ConvertAntigravityResponseToOpenAINonStream(ctx, "gemini-3.1-pro-low", nil, nil, responseJSON, nil)
	if got := ojson.GetBytesNoCopy(output, "choices.0.message.reasoning_content").String(); got != "I need to multiply 17 by 24." {
		t.Fatalf("reasoning_content = %q, want thought text. Output: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "choices.0.message.content").String(); got != "408" {
		t.Fatalf("content = %q, want final answer. Output: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "usage.completion_tokens_details.reasoning_tokens").Int(); got != 42 {
		t.Fatalf("reasoning_tokens = %d, want 42. Output: %s", got, output)
	}
}

func TestConvertAntigravityResponseToOpenAI_NonStopFinishReasonsMapToContentFilter(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		upstreamReason string
		wantNative     string
	}{
		{upstreamReason: "MALFORMED_RESPONSE", wantNative: "malformed_response"},
		{upstreamReason: "MALFORMED_FUNCTION_CALL", wantNative: "malformed_function_call"},
		{upstreamReason: "SAFETY", wantNative: "safety"},
		{upstreamReason: "RECITATION", wantNative: "recitation"},
	} {
		t.Run(tc.upstreamReason, func(t *testing.T) {
			var param any
			chunk := []byte(`{"response":{"candidates":[{"content":{"role":"model"},"finishReason":"` + tc.upstreamReason + `"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`)
			out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-argon", nil, nil, chunk, &param)
			if len(out) != 1 {
				t.Fatalf("expected 1 chunk, got %d", len(out))
			}
			if got := ojson.GetBytesNoCopy(out[0], "choices.0.finish_reason").String(); got != "content_filter" {
				t.Fatalf("finish_reason = %q, want content_filter; payload=%s", got, out[0])
			}
			if got := ojson.GetBytesNoCopy(out[0], "choices.0.native_finish_reason").String(); got != tc.wantNative {
				t.Fatalf("native_finish_reason = %q, want %q; payload=%s", got, tc.wantNative, out[0])
			}
		})
	}
}

func TestConvertAntigravityResponseToOpenAI_OmitToolCallsWhenAbsentInStreamingDelta(t *testing.T) {
	ctx := context.Background()
	var param any

	// 1. Text chunk: delta must omit tool_calls entirely instead of emitting "tool_calls": null.
	textChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Hello world"}]}}]}}`)
	textResults := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.5-flash-lite", nil, nil, textChunk, &param)
	if len(textResults) != 1 {
		t.Fatalf("expected 1 result, got %d", len(textResults))
	}
	if tc := ojson.GetBytesNoCopy(textResults[0], "choices.0.delta.tool_calls"); tc.Exists() {
		t.Fatalf("choices.0.delta.tool_calls must not exist in text-only chunk, got: %s (type: %s)", tc.Raw, tc.Type)
	}

	// 2. Reasoning chunk: delta must omit tool_calls entirely.
	thoughtChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"thinking...","thought":true}]}}]}}`)
	thoughtResults := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.5-flash-lite", nil, nil, thoughtChunk, &param)
	if len(thoughtResults) != 1 {
		t.Fatalf("expected 1 result, got %d", len(thoughtResults))
	}
	if tc := ojson.GetBytesNoCopy(thoughtResults[0], "choices.0.delta.tool_calls"); tc.Exists() {
		t.Fatalf("choices.0.delta.tool_calls must not exist in reasoning chunk, got: %s (type: %s)", tc.Raw, tc.Type)
	}

	// 3. Tool call chunk: delta must emit tool_calls as an array.
	toolChunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"get_weather","args":{"city":"Beijing"}}}]}}]}}`)
	toolResults := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.5-flash-lite", nil, nil, toolChunk, &param)
	if len(toolResults) != 1 {
		t.Fatalf("expected 1 result, got %d", len(toolResults))
	}
	tc := ojson.GetBytesNoCopy(toolResults[0], "choices.0.delta.tool_calls")
	if !tc.Exists() || !tc.IsArray() || len(tc.Array()) != 1 {
		t.Fatalf("choices.0.delta.tool_calls must be an array with 1 call, got: %s", tc.Raw)
	}
	if gotName := tc.Array()[0].Get("function.name").String(); gotName != "get_weather" {
		t.Fatalf("function.name = %q, want get_weather", gotName)
	}
	if gotArgs := tc.Array()[0].Get("function.arguments").String(); gotArgs != `{"city":"Beijing"}` {
		t.Fatalf("function.arguments = %q, want {\"city\":\"Beijing\"}", gotArgs)
	}

	// 4. Final chunk with finishReason and usage: delta must omit tool_calls.
	finalChunk := []byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)
	finalResults := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.5-flash-lite", nil, nil, finalChunk, &param)
	if len(finalResults) != 1 {
		t.Fatalf("expected 1 result, got %d", len(finalResults))
	}
	if tcFinal := ojson.GetBytesNoCopy(finalResults[0], "choices.0.delta.tool_calls"); tcFinal.Exists() {
		t.Fatalf("choices.0.delta.tool_calls must not exist in final chunk, got: %s (type: %s)", tcFinal.Raw, tcFinal.Type)
	}

	// 5. Synthesized DONE terminal chunk: delta must omit tool_calls.
	var doneParam any
	ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.5-flash-lite", nil, nil, textChunk, &doneParam)
	doneResults := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.5-flash-lite", nil, nil, []byte("[DONE]"), &doneParam)
	if len(doneResults) == 1 {
		if tcDone := ojson.GetBytesNoCopy(doneResults[0], "choices.0.delta.tool_calls"); tcDone.Exists() {
			t.Fatalf("choices.0.delta.tool_calls must not exist in synthesized DONE chunk, got: %s (type: %s)", tcDone.Raw, tcDone.Type)
		}
	}
}

func TestConvertAntigravityResponseToOpenAI_MultiPartThoughtAndTrailingSignature(t *testing.T) {
	ctx := context.Background()

	t.Run("thought followed by empty-text thoughtSignature part", func(t *testing.T) {
		var param any
		chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"Analyzing the request..."},{"thought":true,"text":"","thoughtSignature":"EjQK..."}]}}]}}`)
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.1-pro", nil, nil, chunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.reasoning_content").String(); got != "Analyzing the request..." {
			t.Fatalf("delta.reasoning_content = %q, want %q; payload=%s", got, "Analyzing the request...", out[0])
		}
		if content := ojson.GetBytesNoCopy(out[0], "choices.0.delta.content"); content.Type != ojson.Null {
			t.Fatalf("delta.content = %s (type %v), want null; payload=%s", content.Raw, content.Type, out[0])
		}
		if role := ojson.GetBytesNoCopy(out[0], "choices.0.delta.role").String(); role != "assistant" {
			t.Fatalf("delta.role = %q, want assistant; payload=%s", role, out[0])
		}
	})

	t.Run("thought followed by non-thought empty-text thoughtSignature part", func(t *testing.T) {
		var param any
		chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"Analyzing the request..."},{"text":"","thoughtSignature":"EjQK..."}]}}]}}`)
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.1-pro", nil, nil, chunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.reasoning_content").String(); got != "Analyzing the request..." {
			t.Fatalf("delta.reasoning_content = %q, want %q; payload=%s", got, "Analyzing the request...", out[0])
		}
		if content := ojson.GetBytesNoCopy(out[0], "choices.0.delta.content"); content.Type != ojson.Null {
			t.Fatalf("delta.content = %s (type %v), want null; payload=%s", content.Raw, content.Type, out[0])
		}
	})

	t.Run("visible text followed by empty-text thoughtSignature part", func(t *testing.T) {
		var param any
		chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Final answer"},{"text":"","thoughtSignature":"EjQK..."}]}}]}}`)
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.1-pro", nil, nil, chunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.content").String(); got != "Final answer" {
			t.Fatalf("delta.content = %q, want %q; payload=%s", got, "Final answer", out[0])
		}
		if reasoning := ojson.GetBytesNoCopy(out[0], "choices.0.delta.reasoning_content"); reasoning.Type != ojson.Null {
			t.Fatalf("delta.reasoning_content = %s (type %v), want null; payload=%s", reasoning.Raw, reasoning.Type, out[0])
		}
	})

	t.Run("multiple thought parts and multiple text parts in same chunk", func(t *testing.T) {
		var param any
		chunk := []byte(`{"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"Step 1. "},{"thought":true,"text":"Step 2."},{"text":"Hello "},{"text":"world"}]}}]}}`)
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.1-pro", nil, nil, chunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.reasoning_content").String(); got != "Step 1. Step 2." {
			t.Fatalf("delta.reasoning_content = %q, want %q; payload=%s", got, "Step 1. Step 2.", out[0])
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.content").String(); got != "Hello world" {
			t.Fatalf("delta.content = %q, want %q; payload=%s", got, "Hello world", out[0])
		}
	})
}

func TestConvertAntigravityResponseToOpenAI_SignatureOnlyEmptyTextDoesNotStartStreamOrEmitNullDelta(t *testing.T) {
	ctx := context.Background()
	var param any

	chunk := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"opaque-sig","text":""}]}}],"cpaUsageMetadata":{"promptTokenCount":378515,"cachedContentTokenCount":376466,"totalTokenCount":378515},"modelVersion":"gemini-4-hydrogen","responseId":"resp-7536"}}`)
	out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-hydrogen", nil, nil, chunk, &param)
	if len(out) != 0 {
		t.Fatalf("signature-only empty-text chunk with filtered usage must not emit all-null delta, got %d chunk(s): %s", len(out), out[0])
	}
	done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-hydrogen", nil, nil, []byte("[DONE]"), &param)
	if len(done) != 0 {
		t.Fatalf("signature-only empty-text stream must not synthesize stop on [DONE], got %d chunk(s): %s", len(done), done[0])
	}
}

func TestConvertAntigravityResponseToOpenAI_NullToolAndNonTerminalFinishDoNotStartStream(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name  string
		chunk string
	}{
		{
			name:  "null functionCall empty part",
			chunk: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"","functionCall":null}]}}],"cpaUsageMetadata":{"promptTokenCount":50,"totalTokenCount":50}}}`,
		},
		{
			name:  "FINISH_REASON_UNSPECIFIED without content",
			chunk: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
		},
		{
			name:  "finishReason zero string without content",
			chunk: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"0"}]}}`,
		},
		{
			name:  "CONTINUATION without content",
			chunk: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"CONTINUATION"}]}}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte(tt.chunk), &param)
			if done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param); len(done) != 0 {
				t.Fatalf("%s must not synthesize terminal chunk on [DONE], got %d chunk(s): %s", tt.name, len(done), done[0])
			}
		})
	}
}

func TestConvertAntigravityResponseToOpenAI_SnakeCaseFinishReasonPreservedOnDone(t *testing.T) {
	ctx := context.Background()
	var param any

	chunk := []byte(`{"response":{"candidates":[{"finish_reason":"MAX_TOKENS"}]}}`)
	first := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, chunk, &param)
	done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3.7-flash", nil, nil, []byte("[DONE]"), &param)
	all := append(first, done...)
	if len(all) != 1 {
		t.Fatalf("expected exactly 1 terminal chunk, got %d", len(all))
	}
	if got := ojson.GetBytesNoCopy(all[0], "choices.0.finish_reason").String(); got != "length" {
		t.Fatalf("terminal finish_reason = %q, want length; payload=%s", got, all[0])
	}
	if got := ojson.GetBytesNoCopy(all[0], "choices.0.native_finish_reason").String(); got != "max_tokens" {
		t.Fatalf("terminal native_finish_reason = %q, want max_tokens; payload=%s", got, all[0])
	}
}

func TestConvertAntigravityResponseToOpenAI_SkipsThoughtInlineDataImages(t *testing.T) {
	ctx := context.Background()

	t.Run("streaming drops thought draft image and keeps deliverable image at index 0", func(t *testing.T) {
		var param any

		thoughtImgChunk := []byte(`{"response":{"candidates":[{"index":0,"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlRfSU1BR0U="}}]}}],"cpaUsageMetadata":{"promptTokenCount":12},"modelVersion":"gemini-3-pro-image","responseId":"resp_ag_7566"}}`)
		if out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-pro-image", nil, nil, thoughtImgChunk, &param); len(out) != 0 {
			t.Fatalf("standalone thought inlineData chunk must not emit delta, got %d chunk(s): %s", len(out), out[0])
		}

		finalChunk := []byte(`{"response":{"candidates":[{"index":0,"content":{"role":"model","parts":[{"thought":true,"text":"Refining."},{"thought":true,"inline_data":{"mime_type":"image/png","data":"RFJBRlRfMg=="}},{"inlineData":{"mimeType":"image/png","data":"RklOQUxfSU1BR0U="},"thoughtSignature":"EjQKDg=="}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":1120,"thoughtsTokenCount":584,"totalTokenCount":1716},"modelVersion":"gemini-3-pro-image","responseId":"resp_ag_7566"}}`)
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-pro-image", nil, nil, finalChunk, &param)
		if len(out) != 2 {
			t.Fatalf("finalChunk count = %d, want 2 (payload + terminal)", len(out))
		}
		images := ojson.GetBytesNoCopy(out[0], "choices.0.delta.images").Array()
		if len(images) != 1 {
			t.Fatalf("len(delta.images) = %d, want 1; payload=%s", len(images), out[0])
		}
		if got := images[0].Get("index").Int(); got != 0 {
			t.Fatalf("delta.images[0].index = %d, want 0; payload=%s", got, out[0])
		}
		if got := images[0].Get("image_url.url").String(); got != "data:image/png;base64,RklOQUxfSU1BR0U=" {
			t.Fatalf("delta.images[0].image_url.url = %q, want deliverable image URL; payload=%s", got, out[0])
		}
		if got := ojson.GetBytesNoCopy(out[1], "choices.0.finish_reason").String(); got != "stop" {
			t.Fatalf("terminal finish_reason = %q, want stop; payload=%s", got, out[1])
		}
	})

	t.Run("non-streaming delegates and skips thought draft image", func(t *testing.T) {
		raw := []byte(`{"response":{"candidates":[{"index":0,"content":{"role":"model","parts":[{"thought":true,"text":"Drafting."},{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlRfSU1BR0U="}},{"inlineData":{"mimeType":"image/png","data":"RklOQUxfSU1BR0U="}}]},"finishReason":"STOP"}]}}`)
		out := ConvertAntigravityResponseToOpenAINonStream(ctx, "gemini-3-pro-image", nil, nil, raw, nil)
		images := ojson.GetBytesNoCopy(out, "choices.0.message.images").Array()
		if len(images) != 1 {
			t.Fatalf("len(message.images) = %d, want 1; payload=%s", len(images), out)
		}
		if got := images[0].Get("image_url.url").String(); got != "data:image/png;base64,RklOQUxfSU1BR0U=" {
			t.Fatalf("message.images[0].image_url.url = %q, want deliverable image URL; payload=%s", got, out)
		}
	})

	t.Run("thought-only image chunk without output tokens does not start stream on DONE", func(t *testing.T) {
		var param any
		chunk := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlRfSU1BR0U="}}]}}],"cpaUsageMetadata":{"promptTokenCount":12,"totalTokenCount":12},"modelVersion":"gemini-3-pro-image","responseId":"resp_ag_empty"}}`)
		if out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-pro-image", nil, nil, chunk, &param); len(out) != 0 {
			t.Fatalf("expected 0 chunks for thought-only image, got %d: %s", len(out), out[0])
		}
		if done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-3-pro-image", nil, nil, []byte("[DONE]"), &param); len(done) != 0 {
			t.Fatalf("thought-only image stream must not synthesize stop on [DONE], got %d: %s", len(done), done[0])
		}
	})
}

func TestConvertAntigravityResponseToOpenAI_SeparatesDeltaPayloadFromTerminalFinishReason(t *testing.T) {
	ctx := context.Background()

	assertNoChunkMixesDeltaAndFinishReason := func(t *testing.T, chunks [][]byte) {
		t.Helper()
		for i, chunk := range chunks {
			fr := ojson.GetBytesNoCopy(chunk, "choices.0.finish_reason")
			if !fr.Exists() || fr.Type == ojson.Null || fr.String() == "" {
				continue
			}
			delta := ojson.GetBytesNoCopy(chunk, "choices.0.delta")
			if content := delta.Get("content"); content.Exists() && content.Type != ojson.Null {
				t.Fatalf("chunk %d mixes finish_reason=%q with delta.content=%s: %s", i, fr.String(), content.Raw, chunk)
			}
			if reasoning := delta.Get("reasoning_content"); reasoning.Exists() && reasoning.Type != ojson.Null {
				t.Fatalf("chunk %d mixes finish_reason=%q with delta.reasoning_content=%s: %s", i, fr.String(), reasoning.Raw, chunk)
			}
			if toolCalls := delta.Get("tool_calls"); toolCalls.Exists() && toolCalls.Type != ojson.Null {
				t.Fatalf("chunk %d mixes finish_reason=%q with delta.tool_calls=%s: %s", i, fr.String(), toolCalls.Raw, chunk)
			}
			if images := delta.Get("images"); images.Exists() && images.Type != ojson.Null {
				t.Fatalf("chunk %d mixes finish_reason=%q with delta.images=%s: %s", i, fr.String(), images.Raw, chunk)
			}
		}
	}

	t.Run("parallel tool calls in terminal frame", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"responseId":"resp_8039","modelVersion":"gemini-4-neon","createTime":"2026-11-23T00:00:00Z","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"read","args":{"path":"A"}}}]}}]}}`)
		chunk2 := []byte(`{"response":{"responseId":"resp_8039","modelVersion":"gemini-4-neon","createTime":"2026-11-23T00:00:00Z","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_b","name":"read","args":{"path":"B"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}}`)

		out1 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk1, &param)
		out2 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk2, &param)
		done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, []byte("[DONE]"), &param)
		if len(done) != 0 {
			t.Fatalf("expected 0 chunks on [DONE] after terminal frame, got %d: %q", len(done), done)
		}
		if len(out2) != 2 {
			t.Fatalf("expected terminal tool-call frame to split into 2 chunks, got %d: %q", len(out2), out2)
		}

		all := append(append([][]byte(nil), out1...), out2...)
		assertNoChunkMixesDeltaAndFinishReason(t, all)

		if fr := ojson.GetBytesNoCopy(out2[0], "choices.0.finish_reason"); fr.Exists() && fr.Type != ojson.Null {
			t.Fatalf("payload chunk finish_reason = %s, want null; payload=%s", fr.Raw, out2[0])
		}
		if usage := ojson.GetBytesNoCopy(out2[0], "usage"); usage.Exists() {
			t.Fatalf("payload chunk must not carry usage: %s", out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[0], "choices.0.delta.tool_calls.0.index").Int(); got != 1 {
			t.Fatalf("second tool call index = %d, want 1; payload=%s", got, out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != `{"path":"B"}` {
			t.Fatalf("second tool call arguments = %q, want %q; payload=%s", got, `{"path":"B"}`, out2[0])
		}

		if got := ojson.GetBytesNoCopy(out2[1], "choices.0.delta").Raw; got != "{}" {
			t.Fatalf("terminal chunk delta = %s, want {}; payload=%s", got, out2[1])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "choices.0.finish_reason").String(); got != "tool_calls" {
			t.Fatalf("terminal finish_reason = %q, want tool_calls; payload=%s", got, out2[1])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "choices.0.native_finish_reason").String(); got != "stop" {
			t.Fatalf("terminal native_finish_reason = %q, want stop; payload=%s", got, out2[1])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "usage.total_tokens").Int(); got != 16 {
			t.Fatalf("terminal usage.total_tokens = %d, want 16; payload=%s", got, out2[1])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "id").String(); got != "resp_8039" {
			t.Fatalf("terminal id = %q, want resp_8039; payload=%s", got, out2[1])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "model").String(); got != "gemini-4-neon" {
			t.Fatalf("terminal model = %q, want gemini-4-neon; payload=%s", got, out2[1])
		}
	})

	t.Run("streaming tool call close on terminal frame", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"responseId":"resp_close","modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"read","args":{"path":"A"},"willContinue":true}}]}}]}}`)
		chunk2 := []byte(`{"response":{"responseId":"resp_close","modelVersion":"gemini-4-neon","candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)

		out1 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk1, &param)
		out2 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk2, &param)
		if len(out2) != 2 {
			t.Fatalf("expected closing tool-call terminal frame to split into 2 chunks, got %d: %q", len(out2), out2)
		}
		assertNoChunkMixesDeltaAndFinishReason(t, append(append([][]byte(nil), out1...), out2...))
		if got := ojson.GetBytesNoCopy(out2[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != "}" {
			t.Fatalf("closing delta arguments = %q, want %q; payload=%s", got, "}", out2[0])
		}
		if usage := ojson.GetBytesNoCopy(out2[0], "usage"); usage.Exists() {
			t.Fatalf("closing delta chunk must not carry usage: %s", out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "choices.0.delta").Raw; got != "{}" {
			t.Fatalf("terminal delta = %s, want {}; payload=%s", got, out2[1])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "choices.0.finish_reason").String(); got != "tool_calls" {
			t.Fatalf("terminal finish_reason = %q, want tool_calls; payload=%s", got, out2[1])
		}
		if got := ojson.GetBytesNoCopy(out2[1], "usage.total_tokens").Int(); got != 15 {
			t.Fatalf("terminal usage.total_tokens = %d, want 15; payload=%s", got, out2[1])
		}
	})

	t.Run("streaming tool call close on DONE synthesis", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"responseId":"resp_done_close","modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"read","args":{"path":"A"},"willContinue":true}}]}}],"cpaUsageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`)

		out1 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk1, &param)
		done := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, []byte("[DONE]"), &param)
		if len(done) != 2 {
			t.Fatalf("expected [DONE] with open streaming tool call to emit 2 chunks, got %d: %q", len(done), done)
		}
		assertNoChunkMixesDeltaAndFinishReason(t, append(append([][]byte(nil), out1...), done...))
		if got := ojson.GetBytesNoCopy(done[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != "}" {
			t.Fatalf("closing delta arguments = %q, want %q; payload=%s", got, "}", done[0])
		}
		if usage := ojson.GetBytesNoCopy(done[0], "usage"); usage.Exists() {
			t.Fatalf("closing delta chunk must not carry usage: %s", done[0])
		}
		if got := ojson.GetBytesNoCopy(done[1], "choices.0.delta").Raw; got != "{}" {
			t.Fatalf("terminal delta = %s, want {}; payload=%s", got, done[1])
		}
		if got := ojson.GetBytesNoCopy(done[1], "choices.0.finish_reason").String(); got != "tool_calls" {
			t.Fatalf("terminal finish_reason = %q, want tool_calls; payload=%s", got, done[1])
		}
		if got := ojson.GetBytesNoCopy(done[1], "usage.total_tokens").Int(); got != 14 {
			t.Fatalf("terminal usage.total_tokens = %d, want 14; payload=%s", got, done[1])
		}
	})

	t.Run("text payload on terminal frame", func(t *testing.T) {
		var param any
		chunk := []byte(`{"response":{"responseId":"resp_text","modelVersion":"gemini-4-neon","candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}`)

		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk, &param)
		if len(out) != 2 {
			t.Fatalf("expected terminal text frame to split into 2 chunks, got %d: %q", len(out), out)
		}
		assertNoChunkMixesDeltaAndFinishReason(t, out)
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.content").String(); got != "hello" {
			t.Fatalf("payload delta.content = %q, want hello; payload=%s", got, out[0])
		}
		if usage := ojson.GetBytesNoCopy(out[0], "usage"); usage.Exists() {
			t.Fatalf("payload chunk must not carry usage: %s", out[0])
		}
		if got := ojson.GetBytesNoCopy(out[1], "choices.0.delta").Raw; got != "{}" {
			t.Fatalf("terminal delta = %s, want {}; payload=%s", got, out[1])
		}
		if got := ojson.GetBytesNoCopy(out[1], "choices.0.finish_reason").String(); got != "stop" {
			t.Fatalf("terminal finish_reason = %q, want stop; payload=%s", got, out[1])
		}
		if got := ojson.GetBytesNoCopy(out[1], "usage.total_tokens").Int(); got != 7 {
			t.Fatalf("terminal usage.total_tokens = %d, want 7; payload=%s", got, out[1])
		}
	})

	t.Run("empty text part on terminal frame stays single clean terminal chunk", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}}`)
		chunk2 := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":1,"totalTokenCount":6}}}`)

		_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk1, &param)
		out2 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk2, &param)
		if len(out2) != 1 {
			t.Fatalf("expected empty-text terminal frame to emit 1 chunk, got %d: %q", len(out2), out2)
		}
		assertNoChunkMixesDeltaAndFinishReason(t, out2)
		if got := ojson.GetBytesNoCopy(out2[0], "choices.0.finish_reason").String(); got != "stop" {
			t.Fatalf("terminal finish_reason = %q, want stop; payload=%s", got, out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[0], "choices.0.delta").Raw; got != "{}" {
			t.Fatalf("terminal delta = %s, want {}; payload=%s", got, out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[0], "usage.total_tokens").Int(); got != 6 {
			t.Fatalf("terminal usage.total_tokens = %d, want 6; payload=%s", got, out2[0])
		}
	})

	t.Run("separate non-payload terminal frame uses empty delta", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"responseId":"resp_sep","modelVersion":"gemini-4-neon","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"read","args":{"path":"A"}}}]}}]}}`)
		chunk2 := []byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`)

		_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk1, &param)
		out2 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk2, &param)
		if len(out2) != 1 {
			t.Fatalf("expected 1 terminal chunk, got %d: %q", len(out2), out2)
		}
		if got := ojson.GetBytesNoCopy(out2[0], "choices.0.delta").Raw; got != "{}" {
			t.Fatalf("terminal delta = %s, want {}; payload=%s", got, out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[0], "choices.0.finish_reason").String(); got != "tool_calls" {
			t.Fatalf("terminal finish_reason = %q, want tool_calls; payload=%s", got, out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[0], "id").String(); got != "resp_sep" {
			t.Fatalf("terminal id = %q, want resp_sep; payload=%s", got, out2[0])
		}
		if got := ojson.GetBytesNoCopy(out2[0], "model").String(); got != "gemini-4-neon" {
			t.Fatalf("terminal model = %q, want gemini-4-neon; payload=%s", got, out2[0])
		}
	})

	t.Run("duplicate terminal frame does not emit second finish_reason", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"responseId":"resp_dup","modelVersion":"gemini-4-neon","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"read","args":{"path":"A"}}}]}}]}}`)
		chunk2 := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_b","name":"read","args":{"path":"B"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}}`)
		chunk3 := []byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}}`)

		_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk1, &param)
		out2 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk2, &param)
		out3 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk3, &param)
		if len(out2) != 2 {
			t.Fatalf("expected 2 chunks from first terminal frame, got %d: %q", len(out2), out2)
		}
		if len(out3) != 0 {
			t.Fatalf("expected 0 chunks from duplicate terminal frame, got %d: %q", len(out3), out3)
		}
	})

	t.Run("terminal frame omitting responseId and modelVersion preserves cached metadata on both split chunks", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"responseId":"resp_cached","modelVersion":"gemini-4-neon","createTime":"2026-11-23T00:00:00Z","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"read","args":{"path":"A"}}}]}}]}}`)
		chunk2 := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_b","name":"read","args":{"path":"B"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}}`)

		_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk1, &param)
		out2 := ConvertAntigravityResponseToOpenAI(ctx, "gemini-4-neon", nil, nil, chunk2, &param)
		if len(out2) != 2 {
			t.Fatalf("expected 2 chunks, got %d: %q", len(out2), out2)
		}
		for i, chunk := range out2 {
			if got := ojson.GetBytesNoCopy(chunk, "id").String(); got != "resp_cached" {
				t.Fatalf("chunk %d id = %q, want resp_cached; payload=%s", i, got, chunk)
			}
			if got := ojson.GetBytesNoCopy(chunk, "model").String(); got != "gemini-4-neon" {
				t.Fatalf("chunk %d model = %q, want gemini-4-neon; payload=%s", i, got, chunk)
			}
		}
	})
}

func TestConvertAntigravityResponseToOpenAI_NullOrEmptyFinishReasonDoesNotClobberCachedReason(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name           string
		upstreamReason string
		trailingRaw    string
		wantFinish     string
		wantNative     string
	}{
		{name: "safety_trailing_empty", upstreamReason: "SAFETY", trailingRaw: `""`, wantFinish: "content_filter", wantNative: "safety"},
		{name: "safety_trailing_null", upstreamReason: "SAFETY", trailingRaw: "null", wantFinish: "content_filter", wantNative: "safety"},
		{name: "safety_trailing_whitespace", upstreamReason: "SAFETY", trailingRaw: `"   "`, wantFinish: "content_filter", wantNative: "safety"},
		{name: "recitation_trailing_empty", upstreamReason: "RECITATION", trailingRaw: `""`, wantFinish: "content_filter", wantNative: "recitation"},
		{name: "max_tokens_trailing_empty", upstreamReason: "MAX_TOKENS", trailingRaw: `""`, wantFinish: "length", wantNative: "max_tokens"},
		{name: "max_tokens_trailing_null", upstreamReason: "MAX_TOKENS", trailingRaw: "null", wantFinish: "length", wantNative: "max_tokens"},
		{name: "lowercase_max_tokens_trailing_null", upstreamReason: "max_tokens", trailingRaw: "null", wantFinish: "length", wantNative: "max_tokens"},
	}

	for _, tc := range cases {
		t.Run("trailing_usage_"+tc.name, func(t *testing.T) {
			var param any
			chunk1 := []byte(`{"response":{"responseId":"resp_8186","modelVersion":"claude-opus-5-5","candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"` + tc.upstreamReason + `"}]}}`)
			chunk2 := []byte(`{"response":{"responseId":"resp_8186","modelVersion":"claude-opus-5-5","candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":` + tc.trailingRaw + `}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)

			_ = ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, chunk1, &param)
			out2 := ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, chunk2, &param)
			if len(out2) != 1 {
				t.Fatalf("output count = %d, want 1; outputs=%q", len(out2), out2)
			}
			if got := ojson.GetBytesNoCopy(out2[0], "choices.0.finish_reason").String(); got != tc.wantFinish {
				t.Fatalf("finish_reason = %q, want %q; payload=%s", got, tc.wantFinish, out2[0])
			}
			if got := ojson.GetBytesNoCopy(out2[0], "choices.0.native_finish_reason").String(); got != tc.wantNative {
				t.Fatalf("native_finish_reason = %q, want %q; payload=%s", got, tc.wantNative, out2[0])
			}
			if got := ojson.GetBytesNoCopy(out2[0], "usage.total_tokens").Int(); got != 15 {
				t.Fatalf("usage.total_tokens = %d, want 15; payload=%s", got, out2[0])
			}

			done := ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, []byte("[DONE]"), &param)
			if len(done) != 0 {
				t.Fatalf("DONE output count = %d, want 0 after terminal chunk; outputs=%q", len(done), done)
			}
		})
	}

	t.Run("empty_null_and_whitespace_finishReason_preserve_cached_reason_until_DONE", func(t *testing.T) {
		var param any
		chunk1 := []byte(`{"response":{"responseId":"resp_8186_done","modelVersion":"claude-opus-5-5","candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"SAFETY"}]}}`)
		chunk2 := []byte(`{"response":{"candidates":[{"finishReason":""}],"cpaUsageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`)
		chunk3 := []byte(`{"response":{"candidates":[{"finishReason":null}]}}`)
		chunk4 := []byte(`{"response":{"candidates":[{"finishReason":"   "}]}}`)

		_ = ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, chunk1, &param)
		_ = ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, chunk2, &param)
		_ = ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, chunk3, &param)
		_ = ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, chunk4, &param)

		done := ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, []byte("[DONE]"), &param)
		if len(done) != 1 {
			t.Fatalf("DONE output count = %d, want 1; outputs=%q", len(done), done)
		}
		if got := ojson.GetBytesNoCopy(done[0], "choices.0.finish_reason").String(); got != "content_filter" {
			t.Fatalf("DONE finish_reason = %q, want %q; payload=%s", got, "content_filter", done[0])
		}
		if got := ojson.GetBytesNoCopy(done[0], "choices.0.native_finish_reason").String(); got != "safety" {
			t.Fatalf("DONE native_finish_reason = %q, want %q; payload=%s", got, "safety", done[0])
		}
		if got := ojson.GetBytesNoCopy(done[0], "usage.total_tokens").Int(); got != 15 {
			t.Fatalf("DONE usage.total_tokens = %d, want 15; payload=%s", got, done[0])
		}
	})

	t.Run("blank_or_null_finishReason_with_usage_does_not_finalize_prematurely", func(t *testing.T) {
		for _, rawFinish := range []string{`""`, "null", `"   "`} {
			var param any
			chunk := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":` + rawFinish + `}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}`)
			out := ConvertAntigravityResponseToOpenAI(ctx, "claude-opus-5-5", nil, nil, chunk, &param)
			if len(out) != 1 {
				t.Fatalf("finishReason=%s: output count = %d, want 1; outputs=%q", rawFinish, len(out), out)
			}
			if fr := ojson.GetBytesNoCopy(out[0], "choices.0.finish_reason"); fr.Type != ojson.Null {
				t.Fatalf("finishReason=%s: finish_reason = %s, want null; payload=%s", rawFinish, fr.Raw, out[0])
			}
		}
	})
}

func TestConvertAntigravityResponseToOpenAI_PinsSanitizedNameMapPerStream(t *testing.T) {
	ctx := context.Background()
	reqWithRenamedTool := []byte(`{"model":"gemini-2.5-pro","tools":[{"type":"function","function":{"name":"mcp/search"}}]}`)
	reqWithoutRenamedTool := []byte(`{"model":"gemini-2.5-pro","tools":[{"type":"function","function":{"name":"plain_tool"}}]}`)
	textChunk := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"thinking"}]}}]}}`)
	toolCallChunk := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"mcp_search","args":{"q":"test"}}}]}}]}}`)

	t.Run("reuses_non_nil_map_across_chunks", func(t *testing.T) {
		var param any
		_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, textChunk, &param)
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-2.5-pro", nil, nil, toolCallChunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk output, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.tool_calls.0.function.name").String(); got != "mcp/search" {
			t.Fatalf("restored tool name = %q, want %q", got, "mcp/search")
		}
	})

	t.Run("caches_nil_map_when_no_tool_renamed", func(t *testing.T) {
		var param any
		_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-2.5-pro", reqWithoutRenamedTool, nil, textChunk, &param)
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, toolCallChunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk output, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.tool_calls.0.function.name").String(); got != "mcp_search" {
			t.Fatalf("tool name = %q, want %q (must not rebuild nil SanitizedNameMap on later chunks)", got, "mcp_search")
		}
	})

	t.Run("preserves_prepopulated_map", func(t *testing.T) {
		var param any = &convertCliResponseToOpenAIChatParams{
			SanitizedNameMap: map[string]string{"mcp_search": "custom/search"},
		}
		out := ConvertAntigravityResponseToOpenAI(ctx, "gemini-2.5-pro", reqWithRenamedTool, nil, toolCallChunk, &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 chunk output, got %d", len(out))
		}
		if got := ojson.GetBytesNoCopy(out[0], "choices.0.delta.tool_calls.0.function.name").String(); got != "custom/search" {
			t.Fatalf("prepopulated tool name = %q, want %q", got, "custom/search")
		}
	})
}

func TestConvertAntigravityResponseToOpenAI_SanitizedNameMapAllocationsBoundedPerStream(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"model":"gemini-2.5-pro","tools":[`)
	for i := 0; i < 32; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"type":"function","function":{"name":"tool_%02d"}}`, i)
	}
	b.WriteString(`]}`)
	req := []byte(b.String())

	const chunks = 100
	ctx := context.Background()
	chunk := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"delta"}]}}]}}`)

	runStream := func(origReq []byte) {
		var param any
		for i := 0; i < chunks; i++ {
			_ = ConvertAntigravityResponseToOpenAI(ctx, "gemini-2.5-pro", origReq, nil, chunk, &param)
		}
	}

	baselineAllocs := testing.AllocsPerRun(5, func() { runStream(nil) })
	withToolsAllocs := testing.AllocsPerRun(5, func() { runStream(req) })
	extraAllocs := withToolsAllocs - baselineAllocs
	// Resolving the 32-tool map once adds ~60 allocs per stream;
	// rebuilding it per chunk over 100 chunks adds ~5,800 allocs.
	if extraAllocs > 500 {
		t.Fatalf("extra allocs across %d chunks = %.0f (baseline=%.0f, withTools=%.0f), want <= 500", chunks, extraAllocs, baselineAllocs, withToolsAllocs)
	}
}

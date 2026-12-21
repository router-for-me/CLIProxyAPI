package chat_completions

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
)

func TestConvertOpenAIResponseToInteractionsStreamUsageOnlyTerminalChunk(t *testing.T) {
	var param any
	finishRaw := []byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	usageRaw := []byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)
	doneRaw := []byte(`data: [DONE]`)

	finishOut := ConvertOpenAIResponseToInteractions(context.Background(), "gpt-test", nil, nil, finishRaw, &param)
	usageOut := ConvertOpenAIResponseToInteractions(context.Background(), "gpt-test", nil, nil, usageRaw, &param)
	doneOut := ConvertOpenAIResponseToInteractions(context.Background(), "gpt-test", nil, nil, doneRaw, &param)

	if got := countInteractionsEvents(finishOut, "interaction.completed"); got != 0 {
		t.Fatalf("finish interaction.completed count = %d, want 0", got)
	}
	if got := countInteractionsEvents(usageOut, "interaction.completed"); got != 1 {
		t.Fatalf("usage interaction.completed count = %d, want 1", got)
	}
	if got := countInteractionsEvents(doneOut, "interaction.completed"); got != 0 {
		t.Fatalf("done interaction.completed count = %d, want 0", got)
	}
	if got := countInteractionsEvents(doneOut, "done"); got != 1 {
		t.Fatalf("done event count = %d, want 1", got)
	}
	payload := findInteractionsEventPayload(usageOut, "interaction.completed")
	if got := ojson.GetBytesNoCopy(payload, "interaction.usage.total_input_tokens").Int(); got != 3 {
		t.Fatalf("total_input_tokens = %d, want 3. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "interaction.usage.total_output_tokens").Int(); got != 4 {
		t.Fatalf("total_output_tokens = %d, want 4. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "interaction.usage.total_tokens").Int(); got != 7 {
		t.Fatalf("total_tokens = %d, want 7. Payload: %s", got, string(payload))
	}
}

func TestConvertOpenAIResponseToInteractionsCompletesOnDoneWithoutUsage(t *testing.T) {
	var param any
	finishRaw := []byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	doneRaw := []byte(`data: [DONE]`)

	finishOut := ConvertOpenAIResponseToInteractions(context.Background(), "gpt-test", nil, nil, finishRaw, &param)
	doneOut := ConvertOpenAIResponseToInteractions(context.Background(), "gpt-test", nil, nil, doneRaw, &param)

	if got := countInteractionsEvents(finishOut, "interaction.completed"); got != 0 {
		t.Fatalf("finish interaction.completed count = %d, want 0", got)
	}
	if got := countInteractionsEvents(doneOut, "interaction.completed"); got != 1 {
		t.Fatalf("done interaction.completed count = %d, want 1", got)
	}
	if got := countInteractionsEvents(doneOut, "done"); got != 1 {
		t.Fatalf("done event count = %d, want 1", got)
	}
}

func TestConvertOpenAIResponseToInteractionsStreamNullFinishReasonKeepsStepOpen(t *testing.T) {
	var param any
	chunks := [][]byte{
		[]byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{"content":"hel"},"finish_reason":null}]}`),
		[]byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`),
		[]byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
	}

	var out [][]byte
	for _, chunk := range chunks {
		out = append(out, ConvertOpenAIResponseToInteractions(context.Background(), "gpt-test", nil, nil, chunk, &param)...)
	}

	if got := countInteractionsEvents(out, "step.start"); got != 1 {
		t.Fatalf("step.start count = %d, want 1. Output: %s", got, string(bytes.Join(out, nil)))
	}
	if got := countInteractionsEvents(out, "step.stop"); got != 1 {
		t.Fatalf("step.stop count = %d, want 1. Output: %s", got, string(bytes.Join(out, nil)))
	}
}

func TestConvertOpenAIResponseToInteractionsStreamCreatedUsesChunkIdentity(t *testing.T) {
	var param any
	raw := []byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`)
	out := ConvertOpenAIResponseToInteractions(context.Background(), "", nil, nil, raw, &param)
	payload := findInteractionsEventPayload(out, "interaction.created")
	if got := ojson.GetBytesNoCopy(payload, "interaction.id").String(); got != "chatcmpl_1" {
		t.Fatalf("interaction.id = %q, want chatcmpl_1. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "interaction.model").String(); got != "gpt-test" {
		t.Fatalf("interaction.model = %q, want gpt-test. Payload: %s", got, string(payload))
	}
}

func TestConvertOpenAIResponseToInteractionsNonStreamDirectToolCall(t *testing.T) {
	raw := []byte(`{"id":"chatcmpl_1","model":"gpt-test","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)
	out := ConvertOpenAIResponseToInteractionsNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "steps.0.type").String(); got != "function_call" {
		t.Fatalf("step type = %q, want function_call. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "steps.0.id").String(); got != "call_1" {
		t.Fatalf("id = %q, want call_1. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "steps.0.call_id").Exists() {
		t.Fatalf("steps.0 should not have call_id parameter. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "steps.0.arguments.q").String(); got != "x" {
		t.Fatalf("arguments.q = %q, want x. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponseToInteractionsStreamToolCall(t *testing.T) {
	var param any
	raw := []byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":null}]}`)
	out := ConvertOpenAIResponseToInteractions(context.Background(), "gpt-test", nil, nil, raw, &param)
	payload := findInteractionsEventPayload(out, "step.start")
	if got := ojson.GetBytesNoCopy(payload, "step.type").String(); got != "function_call" {
		t.Fatalf("step.type = %q, want function_call. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "step.id").String(); got != "call_1" {
		t.Fatalf("step.id = %q, want call_1. Payload: %s", got, string(payload))
	}
	if ojson.GetBytesNoCopy(payload, "step.call_id").Exists() {
		t.Fatalf("step.call_id must be omitted in stream. Payload: %s", string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "step.name").String(); got != "lookup" {
		t.Fatalf("step.name = %q, want lookup. Payload: %s", got, string(payload))
	}
}

func TestConvertInteractionsResponseToOpenAIStreamToolCall(t *testing.T) {
	var param any
	chunks := [][]byte{
		[]byte(`data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"gemini-3.1-flash-lite"}}`),
		[]byte(`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"get_weather","arguments":{}}}`),
		[]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"location\":\"北京\"}"}}`),
		[]byte(`data: {"event_type":"step.stop","index":0}`),
		[]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"requires_action","usage":{"total_input_tokens":2,"total_output_tokens":3,"total_tokens":5}}}`),
	}
	var out [][]byte
	for _, chunk := range chunks {
		out = append(out, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-3.1-flash-lite", nil, nil, chunk, &param)...)
	}
	toolStart := findOpenAIChatChunk(out, "choices.0.delta.tool_calls.0.function.name")
	if got := ojson.GetBytesNoCopy(toolStart, "choices.0.delta.tool_calls.0.id").String(); got != "call_1" {
		t.Fatalf("tool call id = %q, want call_1. Payload: %s", got, string(toolStart))
	}
	if got := ojson.GetBytesNoCopy(toolStart, "choices.0.delta.tool_calls.0.function.name").String(); got != "get_weather" {
		t.Fatalf("tool name = %q, want get_weather. Payload: %s", got, string(toolStart))
	}
	toolArgs := findOpenAIChatChunkValue(out, "choices.0.delta.tool_calls.0.function.arguments", `{"location":"北京"}`)
	if got := ojson.GetBytesNoCopy(toolArgs, "choices.0.delta.tool_calls.0.function.arguments").String(); got != `{"location":"北京"}` {
		t.Fatalf("tool args = %q, want location JSON. Payload: %s", got, string(toolArgs))
	}
	completed := findOpenAIChatChunkValue(out, "choices.0.finish_reason", "tool_calls")
	if got := ojson.GetBytesNoCopy(completed, "choices.0.finish_reason").String(); got != "tool_calls" {
		t.Fatalf("finish_reason = %q, want tool_calls. Payload: %s", got, string(completed))
	}
	if got := ojson.GetBytesNoCopy(completed, "usage.prompt_tokens").Int(); got != 2 {
		t.Fatalf("prompt_tokens = %d, want 2. Payload: %s", got, string(completed))
	}
}

func TestConvertInteractionsResponseToOpenAIStreamFinishMetadataUsage(t *testing.T) {
	var param any
	out := ConvertInteractionsResponseToOpenAI(context.Background(), "gpt-test", nil, nil, []byte(`data: {"event_type":"finish","metadata":{"total_usage":{"total_input_tokens":2,"total_output_tokens":6,"total_thought_tokens":3,"total_cached_tokens":1,"total_tokens":11}}}`), &param)
	completed := findOpenAIChatChunkValue(out, "choices.0.finish_reason", "stop")
	if len(completed) == 0 {
		t.Fatalf("completion chunk not found")
	}
	if got := ojson.GetBytesNoCopy(completed, "usage.prompt_tokens").Int(); got != 2 {
		t.Fatalf("prompt_tokens = %d, want 2. Payload: %s", got, string(completed))
	}
	if got := ojson.GetBytesNoCopy(completed, "usage.completion_tokens").Int(); got != 9 {
		t.Fatalf("completion_tokens = %d, want 9. Payload: %s", got, string(completed))
	}
	if got := ojson.GetBytesNoCopy(completed, "usage.completion_tokens_details.reasoning_tokens").Int(); got != 3 {
		t.Fatalf("reasoning_tokens = %d, want 3. Payload: %s", got, string(completed))
	}
	if got := ojson.GetBytesNoCopy(completed, "usage.prompt_tokens_details.cached_tokens").Int(); got != 1 {
		t.Fatalf("cached_tokens = %d, want 1. Payload: %s", got, string(completed))
	}
	if got := ojson.GetBytesNoCopy(completed, "usage.total_tokens").Int(); got != 11 {
		t.Fatalf("total_tokens = %d, want 11. Payload: %s", got, string(completed))
	}
}

func TestConvertInteractionsResponseToOpenAIUsageThoughtTokens(t *testing.T) {
	tests := []struct {
		name           string
		usageJSON      string
		wantCompletion int64
		wantReasoning  int64
	}{
		{
			name:           "separate native Interactions usage with total_tokens",
			usageJSON:      `{"total_tokens":530,"total_input_tokens":62,"total_output_tokens":171,"total_thought_tokens":297}`,
			wantCompletion: 468,
			wantReasoning:  297,
		},
		{
			name:           "separate native Interactions usage without total_tokens",
			usageJSON:      `{"total_input_tokens":62,"total_output_tokens":171,"total_thought_tokens":297}`,
			wantCompletion: 468,
			wantReasoning:  297,
		},
		{
			name:           "inclusive bridged usage with total_tokens does not double count",
			usageJSON:      `{"total_tokens":25,"input_tokens":15,"total_input_tokens":15,"output_tokens":10,"total_output_tokens":10,"reasoning_tokens":4,"total_thought_tokens":4}`,
			wantCompletion: 10,
			wantReasoning:  4,
		},
		{
			name:           "inclusive bridged usage without total_tokens does not double count",
			usageJSON:      `{"input_tokens":15,"output_tokens":10,"reasoning_tokens":4}`,
			wantCompletion: 10,
			wantReasoning:  4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(`{"id":"i1","model":"gemini-4-neon","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":` + tt.usageJSON + `}`)
			out := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "gemini-4-neon", nil, nil, raw, nil)
			if got := ojson.GetBytesNoCopy(out, "usage.completion_tokens").Int(); got != tt.wantCompletion {
				t.Fatalf("completion_tokens = %d, want %d. Output: %s", got, tt.wantCompletion, string(out))
			}
			if got := ojson.GetBytesNoCopy(out, "usage.completion_tokens_details.reasoning_tokens").Int(); got != tt.wantReasoning {
				t.Fatalf("reasoning_tokens = %d, want %d. Output: %s", got, tt.wantReasoning, string(out))
			}
		})
	}
}

func TestConvertInteractionsResponseToOpenAINonStreamToolCall(t *testing.T) {
	raw := []byte(`{"id":"i1","model":"gemini-3.1-flash-lite","steps":[{"type":"function_call","id":"call_1","name":"get_weather","arguments":{"location":"北京"}}],"usage":{"total_input_tokens":2,"total_output_tokens":3,"total_tokens":5}}`)
	out := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "gemini-3.1-flash-lite", nil, nil, raw, nil)
	if content := ojson.GetBytesNoCopy(out, "choices.0.message.content"); content.Type != ojson.Null {
		t.Fatalf("message.content = %s (type %v), want null. Output: %s", content.Raw, content.Type, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.id").String(); got != "call_1" {
		t.Fatalf("tool call id = %q, want call_1. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.function.name").String(); got != "get_weather" {
		t.Fatalf("tool name = %q, want get_weather. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.function.arguments").String(); got != `{"location":"北京"}` {
		t.Fatalf("tool args = %q, want location JSON. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.finish_reason").String(); got != "tool_calls" {
		t.Fatalf("finish_reason = %q, want tool_calls. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsResponseToOpenAINonStreamToolCallPreservesContent(t *testing.T) {
	raw := []byte(`{"id":"i1","model":"gemini-3.1-flash-lite","steps":[{"type":"model_output","content":[{"type":"text","text":"Let me check the weather."}]},{"type":"function_call","id":"call_1","name":"get_weather","arguments":{"location":"北京"}}],"usage":{"total_input_tokens":2,"total_output_tokens":3,"total_tokens":5}}`)
	out := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "gemini-3.1-flash-lite", nil, nil, raw, nil)
	content := ojson.GetBytesNoCopy(out, "choices.0.message.content")
	if content.Type != ojson.String || content.String() != "Let me check the weather." {
		t.Fatalf("message.content = %s (type %v), want %q. Output: %s", content.Raw, content.Type, "Let me check the weather.", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.id").String(); got != "call_1" {
		t.Fatalf("tool call id = %q, want call_1. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.function.name").String(); got != "get_weather" {
		t.Fatalf("tool name = %q, want get_weather. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.function.arguments").String(); got != `{"location":"北京"}` {
		t.Fatalf("tool args = %q, want location JSON. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.finish_reason").String(); got != "tool_calls" {
		t.Fatalf("finish_reason = %q, want tool_calls. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsResponseToOpenAINonStream_PreservesEnvironmentID(t *testing.T) {
	raw := []byte(`{"id":"i1","model":"antigravity-preview-05-2026","environment_id":"env_chat123","steps":[{"type":"model_output","content":[{"type":"text","text":"hello"}]}],"usage":{"total_tokens":5}}`)
	out := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "antigravity-preview-05-2026", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "environment_id").String(); got != "env_chat123" {
		t.Fatalf("environment_id = %q, want env_chat123. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsResponseToOpenAIStream_PreservesEnvironmentID(t *testing.T) {
	var param any
	chunk := []byte(`data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"antigravity-preview-05-2026","environment_id":"env_chat_stream456"}}`)
	out := ConvertInteractionsResponseToOpenAI(context.Background(), "antigravity-preview-05-2026", nil, nil, chunk, &param)
	if len(out) == 0 {
		t.Fatalf("no output chunks generated")
	}
	if got := ojson.GetBytesNoCopy(out[0], "environment_id").String(); got != "env_chat_stream456" {
		t.Fatalf("environment_id = %q, want env_chat_stream456. Chunk: %s", got, string(out[0]))
	}
}

func TestConvertInteractionsResponseToOpenAINonStreamRestoresAntigravityToolName(t *testing.T) {
	raw := []byte(`{"id":"i1","model":"antigravity-preview-05-2026","steps":[{"type":"function_call","id":"call_1","name":"external_read_file","arguments":{"path":"/etc/hosts"}}],"usage":{"total_input_tokens":2,"total_output_tokens":3,"total_tokens":5}}`)
	out := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "antigravity-preview-05-2026", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.tool_calls.0.function.name").String(); got != "read_file" {
		t.Fatalf("tool name = %q, want read_file (restored from external_read_file). Output: %s", got, string(out))
	}
}

func TestConvertInteractionsResponseToOpenAIStreamRestoresAntigravityToolName(t *testing.T) {
	var param any
	chunks := [][]byte{
		[]byte(`data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"antigravity-preview-05-2026"}}`),
		[]byte(`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"external_read_file","arguments":{}}}`),
		[]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"path\":\"/etc/hosts\"}"}}`),
		[]byte(`data: {"event_type":"step.stop","index":0}`),
		[]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"requires_action"}}`),
	}
	var out [][]byte
	for _, chunk := range chunks {
		out = append(out, ConvertInteractionsResponseToOpenAI(context.Background(), "antigravity-preview-05-2026", nil, nil, chunk, &param)...)
	}
	toolStart := findOpenAIChatChunk(out, "choices.0.delta.tool_calls.0.function.name")
	if got := ojson.GetBytesNoCopy(toolStart, "choices.0.delta.tool_calls.0.function.name").String(); got != "read_file" {
		t.Fatalf("stream tool name = %q, want read_file (restored from external_read_file). Payload: %s", got, string(toolStart))
	}
}

func TestConvertInteractionsResponseToOpenAIPreservesNonCollidingAndNonAntigravityNames(t *testing.T) {
	rawNonColliding := []byte(`{"id":"i1","model":"antigravity-preview-05-2026","steps":[{"type":"function_call","id":"call_1","name":"external_lookup","arguments":{"q":"test"}}]}`)
	outNonColliding := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "antigravity-preview-05-2026", nil, nil, rawNonColliding, nil)
	if got := ojson.GetBytesNoCopy(outNonColliding, "choices.0.message.tool_calls.0.function.name").String(); got != "external_lookup" {
		t.Fatalf("tool name = %q, want external_lookup (preserved). Output: %s", got, string(outNonColliding))
	}

	rawNonAnti := []byte(`{"id":"i2","model":"gemini-3.1-flash-lite","steps":[{"type":"function_call","id":"call_2","name":"external_read_file","arguments":{"path":"/etc/hosts"}}]}`)
	outNonAnti := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "gemini-3.1-flash-lite", nil, nil, rawNonAnti, nil)
	if got := ojson.GetBytesNoCopy(outNonAnti, "choices.0.message.tool_calls.0.function.name").String(); got != "external_read_file" {
		t.Fatalf("tool name = %q, want external_read_file (preserved for non-antigravity). Output: %s", got, string(outNonAnti))
	}
}

func findInteractionsEventPayload(events [][]byte, eventType string) []byte {
	for _, event := range events {
		payload := interactionsSSEPayload(event)
		if interactionsEventName(event, payload) == eventType {
			return payload
		}
	}
	return nil
}

func countInteractionsEvents(events [][]byte, eventType string) int {
	count := 0
	for _, event := range events {
		payload := interactionsSSEPayload(event)
		if interactionsEventName(event, payload) == eventType {
			count++
		}
	}
	return count
}

func interactionsEventName(event, payload []byte) string {
	if eventType := ojson.GetBytesNoCopy(payload, "event_type").String(); eventType != "" {
		return eventType
	}
	const prefix = "event: "
	lineEnd := bytes.IndexByte(event, '\n')
	if lineEnd < 0 || !bytes.HasPrefix(event, []byte(prefix)) {
		return ""
	}
	return string(event[len(prefix):lineEnd])
}

func interactionsSSEPayload(event []byte) []byte {
	const prefix = "\ndata: "
	idx := bytes.Index(event, []byte(prefix))
	if idx < 0 {
		return nil
	}
	return event[idx+len(prefix):]
}

func findOpenAIChatChunk(chunks [][]byte, path string) []byte {
	for _, chunk := range chunks {
		if ojson.GetBytesNoCopy(chunk, path).Exists() {
			return chunk
		}
	}
	return nil
}

func findOpenAIChatChunkValue(chunks [][]byte, path, want string) []byte {
	for _, chunk := range chunks {
		if ojson.GetBytesNoCopy(chunk, path).String() == want {
			return chunk
		}
	}
	return nil
}

func TestConvertInteractionsResponseToOpenAIStreamToolCall_ContiguousZeroBasedIndex(t *testing.T) {
	var param any
	chunks := [][]byte{
		[]byte(`data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"devin/swe-2"}}`),
		// Step 0: thought
		[]byte(`data: {"event_type":"step.start","index":0,"step":{"type":"thought"}}`),
		[]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"planning..."}}`),
		[]byte(`data: {"event_type":"step.stop","index":0}`),
		// Step 1: model_output
		[]byte(`data: {"event_type":"step.start","index":1,"step":{"type":"model_output"}}`),
		[]byte(`data: {"event_type":"step.delta","index":1,"delta":{"type":"text","text":"I will call tool."}}`),
		[]byte(`data: {"event_type":"step.stop","index":1}`),
		// Step 2: function_call 1 (step index = 2, tool call index should be 0)
		[]byte(`data: {"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_first","name":"write_file","arguments":{}}}`),
		[]byte(`data: {"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"path\":\"a\"}"}}`),
		[]byte(`data: {"event_type":"step.stop","index":2}`),
		// Step 3: function_call 2 (step index = 3, tool call index should be 1)
		[]byte(`data: {"event_type":"step.start","index":3,"step":{"type":"function_call","id":"call_second","name":"read_file","arguments":{}}}`),
		[]byte(`data: {"event_type":"step.delta","index":3,"delta":{"type":"arguments_delta","arguments":"{\"path\":\"b\"}"}}`),
		[]byte(`data: {"event_type":"step.stop","index":3}`),
		[]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"completed"}}`),
		[]byte(`data: [DONE]`),
	}

	var out [][]byte
	for _, chunk := range chunks {
		out = append(out, ConvertInteractionsResponseToOpenAI(context.Background(), "devin/swe-2", nil, nil, chunk, &param)...)
	}

	// Find the start chunk for call_first
	var firstToolStart []byte
	var secondToolStart []byte
	for _, chunk := range out {
		if ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0.id").String() == "call_first" {
			firstToolStart = chunk
		}
		if ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0.id").String() == "call_second" {
			secondToolStart = chunk
		}
	}

	if firstToolStart == nil {
		t.Fatalf("call_first chunk not found")
	}
	if got := ojson.GetBytesNoCopy(firstToolStart, "choices.0.delta.tool_calls.0.index").Int(); got != 0 {
		t.Fatalf("first tool call index = %d, want 0 (0-based contiguous index). Payload: %s", got, string(firstToolStart))
	}

	if secondToolStart == nil {
		t.Fatalf("call_second chunk not found")
	}
	if got := ojson.GetBytesNoCopy(secondToolStart, "choices.0.delta.tool_calls.0.index").Int(); got != 1 {
		t.Fatalf("second tool call index = %d, want 1 (0-based contiguous index). Payload: %s", got, string(secondToolStart))
	}
}

func TestConvertInteractionsResponseToOpenAIStream_IncompleteFinishReasonLength(t *testing.T) {
	var param any
	chunks := [][]byte{
		[]byte(`data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"devin/swe-2"}}`),
		[]byte(`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_1","name":"write_file"}}`),
		[]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"path\":\"a\""}}`),
		[]byte(`data: {"event_type":"step.stop","index":0}`),
		[]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"incomplete","finish_reason":"length"}}`),
		[]byte(`data: [DONE]`),
	}

	var out [][]byte
	for _, chunk := range chunks {
		out = append(out, ConvertInteractionsResponseToOpenAI(context.Background(), "devin/swe-2", nil, nil, chunk, &param)...)
	}

	finishChunk := findOpenAIChatChunkValue(out, "choices.0.finish_reason", "length")
	if finishChunk == nil {
		t.Fatalf("expected finish_reason 'length' for truncated stream, got chunks: %s", string(bytes.Join(out, []byte("\n"))))
	}
}

func TestConvertInteractionsResponseToOpenAI_ContentFilterFinishReason(t *testing.T) {
	// 1. Stream
	var param any
	chunks := [][]byte{
		[]byte(`data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"devin/swe-2"}}`),
		[]byte(`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`),
		[]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"blocked"}}`),
		[]byte(`data: {"event_type":"step.stop","index":0}`),
		[]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"i1","status":"incomplete","finish_reason":"content_filter"}}`),
		[]byte(`data: [DONE]`),
	}
	var out [][]byte
	for _, chunk := range chunks {
		out = append(out, ConvertInteractionsResponseToOpenAI(context.Background(), "devin/swe-2", nil, nil, chunk, &param)...)
	}
	finishChunk := findOpenAIChatChunkValue(out, "choices.0.finish_reason", "content_filter")
	if finishChunk == nil {
		t.Fatalf("expected finish_reason 'content_filter' for stream, got: %s", string(bytes.Join(out, []byte("\n"))))
	}

	// 2. Non-stream
	raw := []byte(`{"id":"i1","model":"devin/swe-2","status":"incomplete","finish_reason":"content_filter","steps":[{"type":"model_output","content":[{"type":"text","text":"blocked"}]}]}`)
	outNonStream := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "devin/swe-2", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(outNonStream, "choices.0.finish_reason").String(); got != "content_filter" {
		t.Fatalf("finish_reason = %q, want content_filter. Output: %s", got, string(outNonStream))
	}
}

func TestConvertInteractionsResponseToOpenAI_ResponseFailed(t *testing.T) {
	tests := []struct {
		name     string
		payload  string
		wantMsg  string
		wantCode string
	}{
		{
			name:     "response_failed_top_level",
			payload:  `data: {"event_type":"response.failed","error":{"message":"devin upstream error (permission_denied): Unable to process request due to an MCP configuration issue.","code":"403"}}`,
			wantMsg:  "permission_denied",
			wantCode: "403",
		},
		{
			name:     "interaction_failed_nested",
			payload:  `data: {"event_type":"interaction.failed","interaction":{"error":{"message":"rate limit exceeded","code":"429"}}}`,
			wantMsg:  "rate limit exceeded",
			wantCode: "429",
		},
		{
			name:     "fallback_defaults",
			payload:  `data: {"event_type":"response.failed"}`,
			wantMsg:  "upstream error occurred",
			wantCode: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			events := ConvertInteractionsResponseToOpenAI(context.Background(), "devin/kimi-k3", nil, nil, []byte(tt.payload), &param)
			if len(events) == 0 {
				t.Fatalf("expected non-empty events for %s, got 0", tt.name)
			}
			errorMsg := ojson.GetBytesNoCopy(events[0], "error.message").String()
			if !strings.Contains(errorMsg, tt.wantMsg) {
				t.Fatalf("expected error.message containing %q, got: %s", tt.wantMsg, string(events[0]))
			}
			if tt.wantCode != "" {
				if gotCode := ojson.GetBytesNoCopy(events[0], "error.code").String(); gotCode != tt.wantCode {
					t.Fatalf("expected error.code %q, got: %s", tt.wantCode, string(events[0]))
				}
			}
		})
	}
}

func TestConvertInteractionsResponseToOpenAINonStreamThoughtSummary(t *testing.T) {
	raw := []byte(`{"id":"i_summary","model":"gemini-4-neon","status":"completed","steps":[{"type":"thought","summary":[{"type":"text","text":"reasoning summary"}]},{"type":"model_output","content":[{"type":"text","text":"final answer"}]}]}`)
	out := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "gemini-4-neon", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String(); got != "reasoning summary" {
		t.Fatalf("reasoning_content = %q, want reasoning summary. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != "final answer" {
		t.Fatalf("content = %q, want final answer. Output: %s", got, string(out))
	}
}

func TestInteractionsChatToolSignatureRoundTripNonStream(t *testing.T) {
	sig := signaturetest.GeminiTinkEnvelope(13)
	cases := []struct {
		name  string
		steps string
	}{
		{
			name:  "preceding_thought_signature",
			steps: `{"type":"thought","signature":"` + sig + `","summary":[{"type":"text","text":"plan"}]},{"type":"function_call","id":"call_a","name":"list_dir","arguments":{"path":"/tmp"}},{"type":"function_call","id":"call_b","name":"read_file","arguments":{"path":"/tmp/a"}}`,
		},
		{
			name:  "thought_then_text_then_function_call",
			steps: `{"type":"thought","signature":"` + sig + `"},{"type":"model_output","content":[{"type":"text","text":"Checking."}]},{"type":"function_call","id":"call_a","name":"list_dir","arguments":{"path":"/tmp"}},{"type":"function_call","id":"call_b","name":"read_file","arguments":{"path":"/tmp/a"}}`,
		},
		{
			name:  "inline_function_call_signature",
			steps: `{"type":"function_call","id":"call_a","signature":"` + sig + `","name":"list_dir","arguments":{"path":"/tmp"}},{"type":"function_call","id":"call_b","name":"read_file","arguments":{"path":"/tmp/a"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			respRaw := []byte(`{"id":"i1","model":"gemini-4-neon","steps":[` + tc.steps + `]}`)
			chat := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "gemini-4-neon", nil, nil, respRaw, nil)
			msg := ojson.GetBytesNoCopy(chat, "choices.0.message")
			if got := msg.Get("tool_calls.0.extra_content.google.thought_signature").String(); got != sig {
				t.Fatalf("tool_calls.0 signature = %q, want %q. Output: %s", got, sig, string(chat))
			}
			if msg.Get("tool_calls.1.extra_content.google.thought_signature").Exists() {
				t.Fatalf("tool_calls.1 must not inherit signature. Output: %s", string(chat))
			}

			followup := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"check"},` + msg.Raw + `,{"role":"tool","tool_call_id":"call_a","content":"ok"},{"role":"tool","tool_call_id":"call_b","content":"ok"}]}`)
			body, errConvert := ConvertOpenAIRequestToInteractions("gemini-4-neon", followup, false)
			if errConvert != nil {
				t.Fatalf("ConvertOpenAIRequestToInteractions() error = %v", errConvert)
			}
			foundSignedThought := false
			inputs := ojson.GetBytesNoCopy(body, "input").Array()
			for i := 0; i < len(inputs)-1; i++ {
				if inputs[i].Get("type").String() == "thought" &&
					inputs[i].Get("signature").String() == sig &&
					inputs[i+1].Get("type").String() == "function_call" &&
					inputs[i+1].Get("id").String() == "call_a" {
					foundSignedThought = true
					break
				}
			}
			if !foundSignedThought {
				t.Fatalf("expected signed thought step immediately before function_call call_a. Body: %s", string(body))
			}

			// Bypass placeholder must never be replayed as a genuine Gemini thought step.
			placeholder := bytes.ReplaceAll(followup, []byte(sig), []byte("skip_thought_signature_validator"))
			placeholderBody, errPlaceholder := ConvertOpenAIRequestToInteractions("gemini-4-neon", placeholder, false)
			if errPlaceholder != nil {
				t.Fatalf("ConvertOpenAIRequestToInteractions(placeholder) error = %v", errPlaceholder)
			}
			for _, item := range ojson.GetBytesNoCopy(placeholderBody, "input").Array() {
				if item.Get("type").String() == "thought" && item.Get("signature").Exists() {
					t.Fatalf("placeholder signature must not produce signed thought step: %s", string(placeholderBody))
				}
			}

			// Devin and Antigravity models must not replay Google AI Ultra protobuf-field-2 signatures.
			for _, foreignModel := range []string{"devin/gemini-4-neon", "antigravity-preview-05-2026"} {
				foreignBody, errForeign := ConvertOpenAIRequestToInteractions(foreignModel, followup, false)
				if errForeign != nil {
					t.Fatalf("ConvertOpenAIRequestToInteractions(%s) error = %v", foreignModel, errForeign)
				}
				for _, item := range ojson.GetBytesNoCopy(foreignBody, "input").Array() {
					if item.Get("type").String() == "thought" && item.Get("signature").Exists() {
						t.Fatalf("foreign model %s must not emit Google Ultra signed thought: %s", foreignModel, string(foreignBody))
					}
				}
			}
		})
	}
}

func TestInteractionsChatToolSignatureStreamAndInlineArguments(t *testing.T) {
	sigA, sigB := signaturetest.GeminiTinkEnvelope(21), signaturetest.GeminiTinkEnvelope(22)

	t.Run("delta_signature_inline_args_and_late_tool_signature", func(t *testing.T) {
		var param any
		var chunks [][]byte
		events := []string{
			`data: {"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon"}}`,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"checking"}}}`,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_a","name":"list_dir","arguments":{"path":"/tmp"}}}`,
			`data: {"event_type":"step.stop","index":1}`,
			`data: {"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_b","name":"lookup","arguments":{}}}`,
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"step.stop","index":2,"step":{"signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action"}}`,
		}
		for _, ev := range events {
			chunks = append(chunks, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &param)...)
		}
		sigsByIndex := make(map[int][]string)
		var callAArgs strings.Builder
		for _, chunk := range chunks {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if !call.Exists() {
				continue
			}
			idx := int(call.Get("index").Int())
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				sigsByIndex[idx] = append(sigsByIndex[idx], sig)
			}
			if idx == 0 {
				callAArgs.WriteString(call.Get("function.arguments").String())
			}
		}
		if len(sigsByIndex[0]) != 1 || sigsByIndex[0][0] != sigA || len(sigsByIndex[1]) != 1 || sigsByIndex[1][0] != sigB {
			t.Fatalf("signatures by index = %v, want {0:[sigA], 1:[sigB]}. Chunks: %s", sigsByIndex, string(bytes.Join(chunks, []byte("\n"))))
		}
		if callAArgs.String() != `{"path":"/tmp"}` {
			t.Fatalf("call_a streamed inline arguments = %q, want {\"path\":\"/tmp\"}", callAArgs.String())
		}
	})

	t.Run("unindexed_after_stopped_model_output_and_completed_fallback", func(t *testing.T) {
		var param any
		var chunks [][]byte
		events := []string{
			`data: {"event_type":"step.start","step":{"type":"model_output"}}`,
			`data: {"event_type":"step.delta","delta":{"type":"text","text":"intro"}}`,
			`data: {"event_type":"step.stop"}`,
			`data: {"event_type":"step.delta","delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"step.start","step":{"type":"function_call","id":"call_1","name":"list_dir","arguments":{"path":"/tmp"}}}`,
			`data: {"event_type":"step.stop"}`,
			`data: {"event_type":"step.start","step":{"type":"function_call","id":"call_2","name":"read_file","arguments":{"path":"/tmp/x"}}}`,
			`data: {"event_type":"step.stop"}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"function_call","id":"call_2","signature":"` + sigB + `","name":"read_file","arguments":{"path":"/tmp/x"}}]}}`,
		}
		for _, ev := range events {
			chunks = append(chunks, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &param)...)
		}
		sigsByIndex := make(map[int][]string)
		for _, chunk := range chunks {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				idx := int(call.Get("index").Int())
				sigsByIndex[idx] = append(sigsByIndex[idx], sig)
			}
		}
		if len(sigsByIndex[0]) != 1 || sigsByIndex[0][0] != sigA || len(sigsByIndex[1]) != 1 || sigsByIndex[1][0] != sigB {
			t.Fatalf("signatures by index = %v, want {0:[sigA], 1:[sigB]}. Chunks: %s", sigsByIndex, string(bytes.Join(chunks, []byte("\n"))))
		}
	})

	t.Run("late_tool_own_signature_overrides_inherited_thought_signature", func(t *testing.T) {
		var param any
		var chunks [][]byte
		events := []string{
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_1","name":"list_dir","arguments":{"path":"/tmp"}}}`,
			`data: {"event_type":"step.delta","index":1,"delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"step.stop","index":1,"step":{"signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action"}}`,
		}
		for _, ev := range events {
			chunks = append(chunks, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &param)...)
		}
		var emittedSigs []string
		for _, chunk := range chunks {
			if sig := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0.extra_content.google.thought_signature").String(); sig != "" {
				emittedSigs = append(emittedSigs, sig)
			}
		}
		// Client concatenating signature deltas must receive ONLY the tool's own sigB (never sigA+sigB).
		if len(emittedSigs) != 1 || emittedSigs[0] != sigB {
			t.Fatalf("emittedSigs = %v, want [sigB] only (must not emit sigA then sigB). Chunks: %s", emittedSigs, string(bytes.Join(chunks, []byte("\n"))))
		}
		// Verify the reassembled signature round-trips cleanly back into Interactions Turn 2.
		turn2Req := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"list_dir","arguments":"{\"path\":\"/tmp\"}"},"extra_content":{"google":{"thought_signature":"` + strings.Join(emittedSigs, "") + `"}}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"}]}`)
		turn2Out, errTurn2 := ConvertOpenAIRequestToInteractions("gemini-4-neon", turn2Req, false)
		if errTurn2 != nil {
			t.Fatalf("Turn 2 replay failed: %v", errTurn2)
		}
		if got := ojson.GetBytesNoCopy(turn2Out, "input.1.signature").String(); got != sigB {
			t.Fatalf("Turn 2 input.1.signature = %q, want sigB. Output: %s", got, string(turn2Out))
		}
	})

	t.Run("completed_snapshot_only_tool_and_mismatched_call_id_isolation", func(t *testing.T) {
		// A: tool_call appears only in interaction.completed without step.start.
		var paramA any
		chunksA := ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(`data: {"event_type":"interaction.completed","interaction":{"id":"i_snap","status":"requires_action","steps":[{"type":"thought","signature":"`+sigA+`"},{"type":"function_call","id":"call_snap","name":"list_dir","arguments":{"path":"/tmp"}}]}}`), &paramA)
		if findOpenAIChatChunkValue(chunksA, "choices.0.finish_reason", "tool_calls") == nil {
			t.Fatalf("expected finish_reason=tool_calls for snapshot-only tool call. Chunks: %s", string(bytes.Join(chunksA, []byte("\n"))))
		}
		var snapID, snapSig string
		var snapArgs strings.Builder
		for _, chunk := range chunksA {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if id := call.Get("id").String(); id != "" {
				snapID = id
			}
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				snapSig = sig
			}
			snapArgs.WriteString(call.Get("function.arguments").String())
		}
		if snapID != "call_snap" || snapSig != sigA || snapArgs.String() != `{"path":"/tmp"}` {
			t.Fatalf("snapshot-only tool = (id=%q sig=%q args=%q), want (call_snap, sigA, {\"path\":\"/tmp\"})", snapID, snapSig, snapArgs.String())
		}

		// B: call_A streamed, partial snapshot has only call_B -> call_A must not receive call_B's signature.
		var paramB any
		var chunksB [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_A","name":"list_dir","arguments":{"path":"/a"}}}`,
			`data: {"event_type":"step.stop","index":0}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"thought","signature":"` + sigB + `"},{"type":"function_call","id":"call_B","name":"read_file","arguments":{"path":"/b"}}]}}`,
		} {
			chunksB = append(chunksB, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramB)...)
		}
		for _, chunk := range chunksB {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if !call.Exists() {
				continue
			}
			if call.Get("index").Int() == 0 && call.Get("extra_content.google.thought_signature").String() != "" {
				t.Fatalf("call_A (index 0) must not inherit mismatched call_B signature. Chunk: %s", string(chunk))
			}
		}
		if findOpenAIChatChunkValue(chunksB, "choices.0.delta.tool_calls.0.id", "call_B") == nil {
			t.Fatalf("expected unstreamed call_B to be emitted. Chunks: %s", string(bytes.Join(chunksB, []byte("\n"))))
		}

		// C: streamed thought_signature followed by unsigned snapshot-only function_call must inherit streamed sig.
		var paramC any
		var chunksC [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"function_call","id":"call_C","name":"list_dir","arguments":{"path":"/c"}}]}}`,
		} {
			chunksC = append(chunksC, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramC)...)
		}
		var gotSigC string
		for _, chunk := range chunksC {
			if sig := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0.extra_content.google.thought_signature").String(); sig != "" {
				gotSigC = sig
			}
		}
		if gotSigC != sigA {
			t.Fatalf("snapshot-only call_C signature = %q, want streamed sigA. Chunks: %s", gotSigC, string(bytes.Join(chunksC, []byte("\n"))))
		}

		// D: streamed unsigned call_A followed by streamed thought_signature(sigB) and snapshot [call_A, call_B]
		// must NOT let already-streamed call_A steal sigB from snapshot-only call_B.
		var paramD any
		var chunksD [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_A","name":"list_dir","arguments":{"path":"/a"}}}`,
			`data: {"event_type":"step.stop","index":0}`,
			`data: {"event_type":"step.delta","index":1,"delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"function_call","id":"call_A","name":"list_dir","arguments":{"path":"/a"}},{"type":"function_call","id":"call_B","name":"read_file","arguments":{"path":"/b"}}]}}`,
		} {
			chunksD = append(chunksD, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramD)...)
		}
		dSigs := make(map[int]string)
		for _, chunk := range chunksD {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				dSigs[int(call.Get("index").Int())] = sig
			}
		}
		if dSigs[0] != "" || dSigs[1] != sigB {
			t.Fatalf("streamed trailing sig stolen by call_A: sigsByIndex=%v, want {1:sigB}. Chunks: %s", dSigs, string(bytes.Join(chunksD, []byte("\n"))))
		}

		// E: streamed thought_signature(sigA) followed by snapshot [thought(sigA), call_B, call_C]
		// must attach sigA ONLY to call_B and must NOT leak streamedTrailingSig onto call_C.
		var paramE any
		var chunksE [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"thought","signature":"` + sigA + `"},{"type":"function_call","id":"call_B","name":"b","arguments":{}},{"type":"function_call","id":"call_C","name":"c","arguments":{}}]}}`,
		} {
			chunksE = append(chunksE, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramE)...)
		}
		eSigs := make(map[int]string)
		for _, chunk := range chunksE {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				eSigs[int(call.Get("index").Int())] = sig
			}
		}
		if eSigs[0] != sigA || eSigs[1] != "" {
			t.Fatalf("duplicate streamedTrailingSig leaked onto call_C: sigsByIndex=%v, want {0:sigA}. Chunks: %s", eSigs, string(bytes.Join(chunksE, []byte("\n"))))
		}

		// F: streamed thought_signature(sigB) at index 2 followed by snapshot [thought(sigA), call_A, thought(unsigned), call_B]
		// must give sigA to call_A AND preserve streamedTrailingSig (sigB) for unsigned call_B.
		var paramF any
		var chunksF [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"thought","signature":"` + sigA + `"},{"type":"function_call","id":"call_A","name":"a","arguments":{}},{"type":"thought","summary":[{"type":"text","text":"step 2"}]},{"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksF = append(chunksF, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramF)...)
		}
		fSigs := make(map[int]string)
		for _, chunk := range chunksF {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				fSigs[int(call.Get("index").Int())] = sig
			}
		}
		if fSigs[0] != sigA || fSigs[1] != sigB {
			t.Fatalf("snapshot sigA wiped distinct streamed sigB: sigsByIndex=%v, want {0:sigA, 1:sigB}. Chunks: %s", fSigs, string(bytes.Join(chunksF, []byte("\n"))))
		}

		// G: streamed thought_signature(sigA) at index 0 followed by snapshot [thought(unsigned), call_A(ownSig: sigB), call_B(unsigned)]
		// must let call_A use ownSig (sigB) and consume index-0 sigA so it does NOT leak onto call_B.
		var paramG any
		var chunksG [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"thought","summary":[{"type":"text","text":"step 0"}]},{"type":"function_call","id":"call_A","name":"a","signature":"` + sigB + `","arguments":{}},{"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksG = append(chunksG, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramG)...)
		}
		gSigs := make(map[int]string)
		for _, chunk := range chunksG {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				gSigs[int(call.Get("index").Int())] = sig
			}
		}
		if gSigs[0] != sigB || gSigs[1] != "" {
			t.Fatalf("superseded index-0 sigA leaked onto call_B: sigsByIndex=%v, want {0:sigB}. Chunks: %s", gSigs, string(bytes.Join(chunksG, []byte("\n"))))
		}

		// H: shifted partial snapshot [call_B, call_C] after streamed 0:model_output + 1:thought_signature(sigA)
		// must attach sigA to call_B (index 0), NOT skip call_B to attach sigA to call_C.
		var paramH any
		var chunksH [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"intro"}}`,
			`data: {"event_type":"step.stop","index":0}`,
			`data: {"event_type":"step.delta","index":1,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"function_call","id":"call_B","name":"b","arguments":{}},{"type":"function_call","id":"call_C","name":"c","arguments":{}}]}}`,
		} {
			chunksH = append(chunksH, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramH)...)
		}
		hSigs := make(map[int]string)
		for _, chunk := range chunksH {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				hSigs[int(call.Get("index").Int())] = sig
			}
		}
		if hSigs[0] != sigA || hSigs[1] != "" {
			t.Fatalf("shifted partial snapshot misassigned sigA: sigsByIndex=%v, want {0:sigA}. Chunks: %s", hSigs, string(bytes.Join(chunksH, []byte("\n"))))
		}

		// I: step.start(index=2, thought) followed by unindexed step.delta(thought_signature: sigB)
		// must retain step index 2 and bind sigB to snapshot[2] thought for call_B, not let call_A consume it.
		var paramI any
		var chunksI [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.start","index":2,"step":{"type":"thought"}}`,
			`data: {"event_type":"step.delta","delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"thought","signature":"` + sigA + `"},{"type":"function_call","id":"call_A","name":"a","arguments":{}},{"type":"thought","summary":[{"type":"text","text":"step 2"}]},{"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksI = append(chunksI, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramI)...)
		}
		iSigs := make(map[int]string)
		for _, chunk := range chunksI {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				iSigs[int(call.Get("index").Int())] = sig
			}
		}
		if iSigs[0] != sigA || iSigs[1] != sigB {
			t.Fatalf("unindexed delta on indexed thought lost binding: sigsByIndex=%v, want {0:sigA, 1:sigB}. Chunks: %s", iSigs, string(bytes.Join(chunksI, []byte("\n"))))
		}

		// J: streamed index-0 thought_signature(sigA) with partial snapshot [call_A(index=1), thought(index=2, unsigned), call_B(index=3)]
		// must NOT bind index-0 sigA to conflicting explicit index-2 thought; sigA belongs to call_A.
		var paramJ any
		var chunksJ [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"index":1,"type":"function_call","id":"call_A","name":"a","arguments":{}},{"index":2,"type":"thought","summary":[{"type":"text","text":"step 2"}]},{"index":3,"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksJ = append(chunksJ, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramJ)...)
		}
		jSigs := make(map[int]string)
		for _, chunk := range chunksJ {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				jSigs[int(call.Get("index").Int())] = sig
			}
		}
		if jSigs[0] != sigA || jSigs[1] != "" {
			t.Fatalf("unique unsigned thought overrode conflicting explicit index: sigsByIndex=%v, want {0:sigA}. Chunks: %s", jSigs, string(bytes.Join(chunksJ, []byte("\n"))))
		}

		// K: thought_summary(index=2) followed by unindexed thought_signature(sigB) with two unsigned thoughts in snapshot
		// must preserve explicit index 2 and attach sigB to call_B, not call_A.
		var paramK any
		var chunksK [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_summary","text":"step 2"}}`,
			`data: {"event_type":"step.delta","delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"thought","summary":[{"type":"text","text":"step 0"}]},{"type":"function_call","id":"call_A","name":"a","arguments":{}},{"type":"thought","summary":[{"type":"text","text":"step 2"}]},{"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksK = append(chunksK, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramK)...)
		}
		kSigs := make(map[int]string)
		for _, chunk := range chunksK {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				kSigs[int(call.Get("index").Int())] = sig
			}
		}
		if kSigs[0] != "" || kSigs[1] != sigB {
			t.Fatalf("indexed thought_summary + unindexed sig lost index 2: sigsByIndex=%v, want {1:sigB}. Chunks: %s", kSigs, string(bytes.Join(chunksK, []byte("\n"))))
		}

		// L: streamed index-1 thought_signature(sigA) with partial snapshot [call_A(index=2), thought(index=3), call_B(index=4)]
		// must NOT match stepArr[1] (explicit index 3 != 1); sigA belongs to call_A(index=2).
		var paramL any
		var chunksL [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":1,"delta":{"type":"thought_signature","signature":"` + sigA + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"index":2,"type":"function_call","id":"call_A","name":"a","arguments":{}},{"index":3,"type":"thought","summary":[{"type":"text","text":"step 3"}]},{"index":4,"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksL = append(chunksL, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramL)...)
		}
		lSigs := make(map[int]string)
		for _, chunk := range chunksL {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				lSigs[int(call.Get("index").Int())] = sig
			}
		}
		if lSigs[0] != sigA || lSigs[1] != "" {
			t.Fatalf("positional match bypassed explicit index conflict: sigsByIndex=%v, want {0:sigA}. Chunks: %s", lSigs, string(bytes.Join(chunksL, []byte("\n"))))
		}

		// M: streamed index-2 thought_signature(sigB) with snapshot [call_A(index=0), thought(index=1), call_B(index=3)]
		// must NOT let earlier call_A(index=0) consume sigB; sigB belongs to call_B(index=3).
		var paramM any
		var chunksM [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"index":0,"type":"function_call","id":"call_A","name":"a","arguments":{}},{"index":1,"type":"thought","summary":[{"type":"text","text":"step 1"}]},{"index":3,"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksM = append(chunksM, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramM)...)
		}
		mSigs := make(map[int]string)
		for _, chunk := range chunksM {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				mSigs[int(call.Get("index").Int())] = sig
			}
		}
		if mSigs[0] != "" || mSigs[1] != sigB {
			t.Fatalf("earlier call_A(index=0) consumed later sigB(index=2): sigsByIndex=%v, want {1:sigB}. Chunks: %s", mSigs, string(bytes.Join(chunksM, []byte("\n"))))
		}

		// N: mixed-index snapshot [call_A(unindexed), model_output(index=1), thought(index=3), call_B(index=4)]
		// with streamed index-2 thought_signature(sigB): call_A precedes index 1 so it must NOT consume sigB; call_B gets sigB.
		var paramN any
		var chunksN [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"function_call","id":"call_A","name":"a","arguments":{}},{"index":1,"type":"model_output","content":[{"type":"text","text":"mid"}]},{"index":3,"type":"thought","summary":[{"type":"text","text":"step 3"}]},{"index":4,"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksN = append(chunksN, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramN)...)
		}
		nSigs := make(map[int]string)
		for _, chunk := range chunksN {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				nSigs[int(call.Get("index").Int())] = sig
			}
		}
		if nSigs[0] != "" || nSigs[1] != sigB {
			t.Fatalf("unindexed earlier call_A before index=1 consumed index=2 sigB: sigsByIndex=%v, want {1:sigB}. Chunks: %s", nSigs, string(bytes.Join(chunksN, []byte("\n"))))
		}

		// O: [call_A(unindexed), model_output(unindexed), thought(index=3), call_B(index=4)] with streamed index-2 sigB:
		// integer monotonicity proves index(call_A) <= 3-2 = 1 < 2, so call_A must NOT consume sigB; call_B gets sigB.
		var paramO any
		var chunksO [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + sigB + `"}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"function_call","id":"call_A","name":"a","arguments":{}},{"type":"model_output","content":[{"type":"text","text":"mid"}]},{"index":3,"type":"thought","summary":[{"type":"text","text":"step 3"}]},{"index":4,"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}`,
		} {
			chunksO = append(chunksO, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramO)...)
		}
		oSigs := make(map[int]string)
		for _, chunk := range chunksO {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get("extra_content.google.thought_signature").String(); sig != "" {
				oSigs[int(call.Get("index").Int())] = sig
			}
		}
		if oSigs[0] != "" || oSigs[1] != sigB {
			t.Fatalf("distance-bounded earlier call_A consumed index=2 sigB: sigsByIndex=%v, want {1:sigB}. Chunks: %s", oSigs, string(bytes.Join(chunksO, []byte("\n"))))
		}
	})

	t.Run("zero_arg_tool_and_late_completed_arguments", func(t *testing.T) {
		// 1. Truly zero-arg tool emits valid "{}".
		var param any
		var chunks [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_ping","name":"ping","arguments":{}}}`,
			`data: {"event_type":"step.stop","index":0}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action"}}`,
		} {
			chunks = append(chunks, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &param)...)
		}
		var args strings.Builder
		for _, chunk := range chunks {
			args.WriteString(ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0.function.arguments").String())
		}
		if args.String() != "{}" {
			t.Fatalf("zero-arg streamed arguments = %q, want {}", args.String())
		}

		// 2. Placeholder arguments:{} at start/stop must NOT shadow real arguments delivered in interaction.completed.
		var paramLate any
		var chunksLate [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_late","name":"list_dir","arguments":{}}}`,
			`data: {"event_type":"step.stop","index":0}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","steps":[{"type":"function_call","id":"call_late","name":"list_dir","arguments":{"path":"/tmp"}}]}}`,
		} {
			chunksLate = append(chunksLate, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramLate)...)
		}
		var argsLate strings.Builder
		for _, chunk := range chunksLate {
			argsLate.WriteString(ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0.function.arguments").String())
		}
		if argsLate.String() != `{"path":"/tmp"}` {
			t.Fatalf("late completed arguments = %q, want {\"path\":\"/tmp\"}", argsLate.String())
		}

		// 3. Cleanly stopped zero-arg tool A must still emit "{}" even when a subsequent tool B truncates on max_tokens.
		var paramTrunc any
		var chunksTrunc [][]byte
		for _, ev := range []string{
			`data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_ping","name":"ping","arguments":{}}}`,
			`data: {"event_type":"step.stop","index":0,"step":{"arguments":{}}}`,
			`data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_trunc","name":"write_file","arguments":{}}}`,
			`data: {"event_type":"interaction.completed","interaction":{"status":"incomplete","finish_reason":"max_tokens"}}`,
		} {
			chunksTrunc = append(chunksTrunc, ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(ev), &paramTrunc)...)
		}
		argsByIdx := make(map[int]*strings.Builder)
		for _, chunk := range chunksTrunc {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if !call.Exists() {
				continue
			}
			idx := int(call.Get("index").Int())
			if argsByIdx[idx] == nil {
				argsByIdx[idx] = &strings.Builder{}
			}
			argsByIdx[idx].WriteString(call.Get("function.arguments").String())
		}
		if argsByIdx[0] == nil || argsByIdx[0].String() != "{}" {
			t.Fatalf("stopped zero-arg call_ping arguments = %q, want {}", argsByIdx[0])
		}
		if argsByIdx[1] != nil && argsByIdx[1].String() != "" {
			t.Fatalf("unstopped truncated call_trunc should not synthesize {}, got %q", argsByIdx[1].String())
		}
	})
}

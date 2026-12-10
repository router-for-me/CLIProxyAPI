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
	if got := ojson.GetBytesNoCopy(completed, "usage.completion_tokens").Int(); got != 6 {
		t.Fatalf("completion_tokens = %d, want 6. Payload: %s", got, string(completed))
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

func TestInteractionsChatToolSignatureRoundTrip(t *testing.T) {
	sig := signaturetest.GeminiTinkEnvelope(13)
	for _, first := range []string{
		`{"type":"thought","signature":"` + sig + `"},{"type":"function_call",`,
		`{"type":"function_call","signature":"` + sig + `",`,
	} {
		response := []byte(`{"steps":[` + first + `"id":"a","name":"web_search","arguments":{}},{"type":"function_call","id":"b","name":"lookup","arguments":{}}]}`)
		chat := ConvertInteractionsResponseToOpenAINonStream(context.Background(), "gemini-4-neon", nil, nil, response, nil)
		message := ojson.GetBytesNoCopy(chat, "choices.0.message")
		if message.Get("tool_calls.0."+chatToolSignaturePath).String() != sig || message.Get("tool_calls.1."+chatToolSignaturePath).Exists() {
			t.Fatal("expected only the first Chat tool call to carry the signature")
		}
		followup := []byte(`{"messages":[` + message.Raw + `,{"role":"tool","tool_call_id":"a","content":"ok"},{"role":"tool","tool_call_id":"b","content":"ok"}]}`)
		body, err := ConvertOpenAIRequestToInteractions("gemini-4-neon", followup, false)
		input := ojson.GetBytesNoCopy(body, "input")
		if err != nil || input.Get("#.type").Raw != `["thought","function_call","function_call","function_result","function_result"]` || input.Get("0.signature").String() != sig || input.Get("1.id").String() != "a" {
			t.Fatalf("unexpected replay: %s, %v", body, err)
		}
		foreign, err := ConvertOpenAIRequestToInteractions("gemini-4-neon", bytes.ReplaceAll(followup, []byte(sig), []byte("skip_thought_signature_validator")), false)
		if err != nil || ojson.GetBytesNoCopy(foreign, "input.0.type").String() != "function_call" {
			t.Fatal("must not replay a placeholder as a genuine signature")
		}
	}
}

func TestInteractionsChatStreamToolSignatures(t *testing.T) {
	a, b := signaturetest.GeminiTinkEnvelope(21), signaturetest.GeminiTinkEnvelope(22)
	var param any
	var signatures []string
	for _, event := range []string{
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + a + `"}}`,
		`{"event_type":"step.start","index":1,"step":{"type":"function_call","id":"a","name":"web_search"}}`,
		`{"event_type":"step.start","index":2,"step":{"type":"function_call","id":"b","name":"lookup"}}`,
		`{"event_type":"step.start","index":3,"step":{"type":"function_call","id":"c","name":"other"}}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + b + `"}}`,
		`{"event_type":"step.stop","index":2,"step":{"signature":"` + b + `"}}`,
	} {
		for _, chunk := range ConvertInteractionsResponseToOpenAI(context.Background(), "gemini-4-neon", nil, nil, []byte(event), &param) {
			call := ojson.GetBytesNoCopy(chunk, "choices.0.delta.tool_calls.0")
			if sig := call.Get(chatToolSignaturePath).String(); sig != "" {
				signatures = append(signatures, call.Get("index").Raw+":"+sig)
			}
		}
	}
	if len(signatures) != 2 || signatures[0] != "0:"+a || signatures[1] != "1:"+b {
		t.Fatal("expected exactly one signature delta per signed call, indexed by Chat tool call")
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

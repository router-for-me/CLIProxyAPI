package responses

import (
	"bytes"
	"context"
	"fmt"
	"github.com/MoeForge/moego/base64"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertInteractionsResponseToOpenAIResponsesNonStream(t *testing.T) {
	raw := []byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	out := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gpt-test", []byte(`{"model":"gpt-test"}`), nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "output.0.content.0.text").String(); got != "ok" {
		t.Fatalf("response text = %q, want ok. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.total_tokens").Int(); got != 3 {
		t.Fatalf("usage.total_tokens = %d, want 3. Output: %s", got, string(out))
	}
}

func TestInteractionsResponsesGeneratedItemIDsDoNotCollideAcrossResponses(t *testing.T) {
	seen := make(map[string]bool)
	for _, tc := range []struct {
		name       string
		req        []byte
		step       string
		delta      string
		deltaEvent string
	}{
		{"reasoning", nil, `{"type":"thought"}`, `{"type":"thought_summary","text":"thinking"}`, "response.reasoning_summary_text.delta"},
		{"message", nil, `{"type":"model_output"}`, `{"type":"text","text":"ready"}`, "response.output_text.delta"},
		{"function", nil, `{"type":"function_call","name":"exec_command","arguments":{}}`, `{"type":"arguments_delta","arguments":"{\"cmd\":\"pwd\"}"}`, "response.function_call_arguments.delta"},
		{"apply_patch", []byte(patchRequest), `{"type":"function_call","name":"functions__apply_patch"}`, `{"type":"arguments_delta","arguments":"{\"input\":\"pq\"}"}`, "response.custom_tool_call_input.delta"},
	} {
		for response := 0; response < 2; response++ {
			var param any
			var events [][]byte
			for _, raw := range []string{
				fmt.Sprintf(`{"event_type":"interaction.created","interaction":{"id":"interaction_%s_%d"}}`, tc.name, response),
				fmt.Sprintf(`{"event_type":"step.start","index":0,"step":%s}`, tc.step),
				fmt.Sprintf(`{"event_type":"step.delta","index":0,"delta":%s}`, tc.delta),
				`{"event_type":"step.stop","index":0}`,
				`{"event_type":"interaction.completed","interaction":{"status":"completed"}}`,
			} {
				events = append(events, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/gpt-6-1-sol", tc.req, nil, []byte(raw), &param)...)
			}
			id := ojson.GetBytesNoCopy(findResponsesEventPayload(events, "response.output_item.added"), "item.id").String()
			if id == "" || seen[id] {
				t.Fatalf("%s response %d generated duplicate or empty item ID %q", tc.name, response, id)
			}
			seen[id] = true
			for _, check := range []struct{ event, path string }{
				{tc.deltaEvent, "item_id"},
				{"response.output_item.done", "item.id"},
				{"response.completed", "response.output.0.id"},
			} {
				if got := ojson.GetBytesNoCopy(findResponsesEventPayload(events, check.event), check.path).String(); got != id {
					t.Fatalf("%s response %d %s item ID = %q, want %q", tc.name, response, check.event, got, id)
				}
			}
		}
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStream(t *testing.T) {
	var param any
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`event: interaction.created
data: {"interaction":{"id":"interaction_1","model":"source-model"},"event_type":"interaction.created"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"content":{"text":"thinking","type":"text"},"type":"thought_summary"},"event_type":"step.delta"}

`),
		[]byte(`event: step.delta
data: {"index":1,"delta":{"text":"I will call a tool.","type":"text"},"event_type":"step.delta"}

`),
		[]byte(`event: step.start
data: {"index":2,"step":{"id":"call_1","type":"function_call","name":"get_weather","arguments":{}},"event_type":"step.start"}

`),
		[]byte(`event: step.delta
data: {"index":2,"delta":{"arguments":"{\"location\":\"北京\"}","type":"arguments_delta"},"event_type":"step.delta"}

`),
		[]byte(`event: step.stop
data: {"index":2,"event_type":"step.stop"}

`),
		[]byte(`event: interaction.completed
data: {"interaction":{"id":"interaction_1","status":"completed","usage":{"total_tokens":399,"total_input_tokens":123,"total_cached_tokens":5,"total_output_tokens":36,"total_thought_tokens":240},"created":"2026-07-06T06:01:35Z","object":"interaction","model":"gpt-test"},"event_type":"interaction.completed"}

`),
		[]byte(`event: done
data: [DONE]

`),
	} {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", []byte(`{"model":"gpt-test"}`), nil, raw, &param)...)
	}

	if payload := findResponsesEventPayload(out, "response.output_text.delta"); ojson.GetBytesNoCopy(payload, "delta").String() != "I will call a tool." {
		t.Fatalf("output_text delta payload = %s", string(payload))
	}
	if payload := findResponsesEventPayload(out, "response.function_call_arguments.delta"); ojson.GetBytesNoCopy(payload, "delta").String() != `{"location":"北京"}` {
		t.Fatalf("function args delta payload = %s", string(payload))
	}
	argumentsDonePayload := findResponsesEventPayload(out, "response.function_call_arguments.done")
	if got := ojson.GetBytesNoCopy(argumentsDonePayload, "item_id").String(); got != "call_1" {
		t.Fatalf("function args done item_id = %q, want call_1. Payload: %s", got, string(argumentsDonePayload))
	}
	if got := ojson.GetBytesNoCopy(argumentsDonePayload, "arguments").String(); got != `{"location":"北京"}` {
		t.Fatalf("function args done arguments = %q, want full arguments. Payload: %s", got, string(argumentsDonePayload))
	}
	createdPayload := findResponsesEventPayload(out, "response.created")
	if got := ojson.GetBytesNoCopy(createdPayload, "response.model").String(); got != "gpt-test" {
		t.Fatalf("response.created models = %q, want gpt-test", got)
	}
	completedPayload := findResponsesEventPayload(out, "response.completed")
	if got := ojson.GetBytesNoCopy(completedPayload, "response.usage.output_tokens").Int(); got != 276 {
		t.Fatalf("output_tokens = %d, want 276. Payload: %s", got, string(completedPayload))
	}
	if got := ojson.GetBytesNoCopy(completedPayload, "response.usage.total_tokens").Int(); got != 399 {
		t.Fatalf("total_tokens = %d, want 399. Payload: %s", got, string(completedPayload))
	}
	if got := ojson.GetBytesNoCopy(completedPayload, "response.usage.output_tokens_details.reasoning_tokens").Int(); got != 240 {
		t.Fatalf("reasoning_tokens = %d, want 240. Payload: %s", got, string(completedPayload))
	}
	if got := strings.Join(responsesEventNames(out), ","); !strings.Contains(got, "response.completed") {
		t.Fatalf("events = %s, want response.completed", got)
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamFunctionCallStartArguments(t *testing.T) {
	var param any
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`event: step.start
data: {"index":0,"step":{"id":"call_1","type":"function_call","name":"lookup","arguments":{"q":"x"}},"event_type":"step.start"}

`),
		[]byte(`event: step.stop
data: {"index":0,"event_type":"step.stop"}

`),
	} {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", nil, nil, raw, &param)...)
	}

	gotEvents := strings.Join(responsesEventNames(out), ",")
	wantEvents := "response.output_item.added,response.function_call_arguments.delta,response.function_call_arguments.done,response.output_item.done"
	if gotEvents != wantEvents {
		t.Fatalf("events = %s, want %s", gotEvents, wantEvents)
	}
	if payload := findResponsesEventPayload(out, "response.function_call_arguments.delta"); ojson.GetBytesNoCopy(payload, "delta").String() != `{"q":"x"}` {
		t.Fatalf("function args delta = %s", string(payload))
	}
	if payload := findResponsesEventPayload(out, "response.function_call_arguments.done"); ojson.GetBytesNoCopy(payload, "arguments").String() != `{"q":"x"}` {
		t.Fatalf("function args done = %s", string(payload))
	}
	if payload := findResponsesEventPayload(out, "response.output_item.done"); ojson.GetBytesNoCopy(payload, "item.arguments").String() != `{"q":"x"}` {
		t.Fatalf("output item done = %s", string(payload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamFunctionCallEmptyArguments(t *testing.T) {
	var param any
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`event: step.start
data: {"index":0,"step":{"id":"call_1","type":"function_call","name":"lookup","arguments":{}},"event_type":"step.start"}

`),
		[]byte(`event: step.stop
data: {"index":0,"event_type":"step.stop"}

`),
		[]byte(`event: interaction.completed
data: {"interaction":{"id":"interaction_1","status":"completed","model":"gpt-test"},"event_type":"interaction.completed"}

`),
	} {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", nil, nil, raw, &param)...)
	}

	gotEvents := strings.Join(responsesEventNames(out), ",")
	wantEvents := "response.output_item.added,response.function_call_arguments.done,response.output_item.done,response.completed"
	if gotEvents != wantEvents {
		t.Fatalf("events = %s, want %s", gotEvents, wantEvents)
	}
	if payload := findResponsesEventPayload(out, "response.function_call_arguments.done"); ojson.GetBytesNoCopy(payload, "arguments").String() != "{}" {
		t.Fatalf("function args done = %s", string(payload))
	}
	if payload := findResponsesEventPayload(out, "response.output_item.done"); ojson.GetBytesNoCopy(payload, "item.arguments").String() != "{}" {
		t.Fatalf("output item done = %s", string(payload))
	}
	if payload := findResponsesEventPayload(out, "response.completed"); ojson.GetBytesNoCopy(payload, "response.output.0.arguments").String() != "{}" {
		t.Fatalf("completed output = %s", string(payload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamFunctionCallEventsAreIdempotent(t *testing.T) {
	var param any
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`event: step.start
data: {"index":0,"step":{"id":"call_1","type":"function_call","name":"lookup","arguments":{"q":"x"}},"event_type":"step.start"}

`),
		[]byte(`event: step.start
data: {"index":0,"step":{"id":"call_1","type":"function_call","name":"lookup","arguments":{"q":"x"}},"event_type":"step.start"}

`),
		[]byte(`event: step.stop
data: {"index":0,"event_type":"step.stop"}

`),
		[]byte(`event: step.stop
data: {"index":0,"event_type":"step.stop"}

`),
	} {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", nil, nil, raw, &param)...)
	}

	gotEvents := strings.Join(responsesEventNames(out), ",")
	wantEvents := "response.output_item.added,response.function_call_arguments.delta,response.function_call_arguments.done,response.output_item.done"
	if gotEvents != wantEvents {
		t.Fatalf("events = %s, want %s", gotEvents, wantEvents)
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamModelOutputDoneIncludesText(t *testing.T) {
	var param any
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`event: step.start
data: {"index":0,"step":{"id":"msg_1","type":"model_output"},"event_type":"step.start"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"text":"hello","type":"text"},"event_type":"step.delta"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"text":" world","type":"text"},"event_type":"step.delta"}

`),
		[]byte(`event: step.stop
data: {"index":0,"event_type":"step.stop"}

`),
	} {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", []byte(`{"model":"gpt-test"}`), nil, raw, &param)...)
	}

	if payload := findResponsesEventPayload(out, "response.output_text.done"); ojson.GetBytesNoCopy(payload, "text").String() != "hello world" {
		t.Fatalf("output_text done payload = %s", string(payload))
	}
	if payload := findResponsesEventPayload(out, "response.content_part.done"); ojson.GetBytesNoCopy(payload, "part.text").String() != "hello world" {
		t.Fatalf("content_part done payload = %s", string(payload))
	}
	if payload := findResponsesEventPayload(out, "response.output_item.done"); ojson.GetBytesNoCopy(payload, "item.content.0.text").String() != "hello world" {
		t.Fatalf("output_item done payload = %s", string(payload))
	}
}

func testGPTResponsesReasoningSignature() string {
	payload := make([]byte, 1+8+16+16+32)
	payload[0] = 0x80
	payload[8] = 1
	for i := 9; i < len(payload); i++ {
		payload[i] = byte(i)
	}
	return base64.URLEncoding.EncodeToString(payload)
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamReasoningSummaryLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		signed bool
	}{
		{name: "single_frame", chunks: []string{"thinking"}},
		{name: "multiple_frames_late_signature", chunks: []string{"think", " carefully"}, signed: true},
		{name: "signature_only", signed: true},
		{name: "empty_summary", chunks: []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var param any
			var out [][]byte
			send := func(raw string) [][]byte {
				frames := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/swe-2", nil, nil, []byte("data: "+raw+"\n\n"), &param)
				out = append(out, frames...)
				return frames
			}
			send(`{"index":3,"step":{"id":"reasoning_3","type":"thought"},"event_type":"step.start"}`)
			for i, chunk := range tc.chunks {
				field := fmt.Sprintf(`"text":%q`, chunk)
				if i%2 == 0 {
					field = fmt.Sprintf(`"content":{"type":"text","text":%q}`, chunk)
				}
				frames := send(`{"index":3,"delta":{"type":"thought_summary",` + field + `},"event_type":"step.delta"}`)
				if got := strings.Join(responsesEventNames(frames), ","); got != "response.reasoning_summary_text.delta" || len(frames) != 1 {
					t.Fatalf("frame %d events = %s, want exactly one immediate summary delta", i, got)
				}
				payload := findResponsesEventPayload(frames, "response.reasoning_summary_text.delta")
				if got := ojson.GetBytesNoCopy(payload, "delta"); !got.Exists() || got.String() != chunk {
					t.Fatalf("frame %d delta = %s, want %q", i, payload, chunk)
				}
			}
			signature := ""
			if tc.signed {
				signature = testGPTResponsesReasoningSignature()
				for _, value := range []string{signature, ""} {
					if frames := send(`{"index":3,"delta":{"type":"thought_signature","signature":"` + value + `"},"event_type":"step.delta"}`); len(frames) != 0 {
						t.Fatalf("signature emitted events: %s", responsesEventNames(frames))
					}
				}
			}
			send(`{"index":3,"event_type":"step.stop"}`)
			send(`{"interaction":{"id":"interaction_1","status":"completed"},"event_type":"interaction.completed"}`)
			wantNames := []string{"response.output_item.added", "response.reasoning_summary_part.added"}
			for range tc.chunks {
				wantNames = append(wantNames, "response.reasoning_summary_text.delta")
			}
			wantNames = append(wantNames, "response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.output_item.done", "response.completed")
			if got := strings.Join(responsesEventNames(out), ","); got != strings.Join(wantNames, ",") || len(out) != len(wantNames) {
				t.Fatalf("events = %s, want %s", got, strings.Join(wantNames, ","))
			}
			var previousSequence int64
			for i, frame := range out {
				payload := findResponsesEventPayload([][]byte{frame}, wantNames[i])
				sequence := ojson.GetBytesNoCopy(payload, "sequence_number")
				if !sequence.Exists() || (i > 0 && sequence.Int() != previousSequence+1) {
					t.Fatalf("invalid sequence: %s", payload)
				}
				previousSequence = sequence.Int()
				if wantNames[i] == "response.completed" {
					continue
				}
				if index := ojson.GetBytesNoCopy(payload, "output_index"); !index.Exists() || index.Int() != 3 {
					t.Fatalf("invalid output_index: %s", payload)
				}
				idPath := "item.id"
				if strings.HasPrefix(wantNames[i], "response.reasoning_summary_") {
					idPath = "item_id"
					if index := ojson.GetBytesNoCopy(payload, "summary_index"); !index.Exists() || index.Int() != 0 {
						t.Fatalf("invalid summary_index: %s", payload)
					}
				}
				if id := ojson.GetBytesNoCopy(payload, idPath); !id.Exists() || id.String() != "reasoning_3" {
					t.Fatalf("invalid item identity: %s", payload)
				}
			}
			text := strings.Join(tc.chunks, "")
			for _, check := range []struct{ event, path, want string }{
				{"response.output_item.added", "item.status", "in_progress"},
				{"response.reasoning_summary_part.added", "part.type", "summary_text"},
				{"response.reasoning_summary_part.added", "part.text", ""},
				{"response.reasoning_summary_text.done", "text", text},
				{"response.reasoning_summary_part.done", "part.type", "summary_text"},
				{"response.reasoning_summary_part.done", "part.text", text},
				{"response.output_item.done", "item.type", "reasoning"},
				{"response.output_item.done", "item.status", "completed"},
				{"response.output_item.done", "item.summary.0.type", "summary_text"},
				{"response.output_item.done", "item.summary.0.text", text},
				{"response.output_item.done", "item.encrypted_content", signature},
			} {
				payload := findResponsesEventPayload(out, check.event)
				if got := ojson.GetBytesNoCopy(payload, check.path); !got.Exists() || got.String() != check.want {
					t.Errorf("%s %s = %s, want %q", check.event, check.path, payload, check.want)
				}
			}
			done := ojson.GetBytesNoCopy(findResponsesEventPayload(out, "response.output_item.done"), "item")
			completed := ojson.GetBytesNoCopy(findResponsesEventPayload(out, "response.completed"), "response.output")
			if len(done.Get("summary").Array()) != 1 || len(completed.Array()) != 1 || done.Raw != completed.Get("0").Raw {
				t.Fatalf("terminal reasoning items differ or summary count is wrong: done=%s completed=%s", done.Raw, completed.Raw)
			}
		})
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamPreservesThoughtSignature(t *testing.T) {
	var param any
	signature := testGPTResponsesReasoningSignature()
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`event: step.start
data: {"index":0,"step":{"type":"thought"},"event_type":"step.start"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"content":{"text":"thinking","type":"text"},"type":"thought_summary"},"event_type":"step.delta"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"signature":"","type":"thought_signature"},"event_type":"step.delta"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"signature":"` + signature + `","type":"thought_signature"},"event_type":"step.delta"}

`),
		[]byte(`event: step.stop
data: {"index":0,"event_type":"step.stop"}

`),
		[]byte(`event: interaction.completed
data: {"interaction":{"id":"interaction_1","status":"completed","object":"interaction","model":"gpt-test"},"event_type":"interaction.completed"}

`),
	} {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", []byte(`{"model":"gpt-test"}`), nil, raw, &param)...)
	}

	if got := strings.Join(responsesEventNames(out), ","); strings.Contains(got, "response.output_text.delta") {
		t.Fatalf("events = %s, did not expect output_text delta for thought signature", got)
	}
	donePayload := findResponsesEventPayload(out, "response.output_item.done")
	if got := ojson.GetBytesNoCopy(donePayload, "item.encrypted_content").String(); got != signature {
		t.Fatalf("done encrypted_content = %q, want %q. Payload: %s", got, signature, string(donePayload))
	}
	if got := ojson.GetBytesNoCopy(donePayload, "item.summary.0.text").String(); got != "thinking" {
		t.Fatalf("done summary = %q, want thinking. Payload: %s", got, string(donePayload))
	}
	completedPayload := findResponsesEventPayload(out, "response.completed")
	if got := ojson.GetBytesNoCopy(completedPayload, "response.output.0.encrypted_content").String(); got != signature {
		t.Fatalf("completed encrypted_content = %q, want %q. Payload: %s", got, signature, string(completedPayload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamDropsForeignThoughtSignature(t *testing.T) {
	var param any
	foreignSignature := "foreign-gemini-signature"
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`event: step.start
data: {"index":0,"step":{"type":"thought"},"event_type":"step.start"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"content":{"text":"thinking","type":"text"},"type":"thought_summary"},"event_type":"step.delta"}

`),
		[]byte(`event: step.delta
data: {"index":0,"delta":{"signature":"` + foreignSignature + `","type":"thought_signature"},"event_type":"step.delta"}

`),
		[]byte(`event: step.stop
data: {"index":0,"event_type":"step.stop"}

`),
		[]byte(`event: interaction.completed
data: {"interaction":{"id":"interaction_1","status":"completed","object":"interaction","model":"gpt-test"},"event_type":"interaction.completed"}

`),
	} {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", []byte(`{"model":"gpt-test"}`), nil, raw, &param)...)
	}

	donePayload := findResponsesEventPayload(out, "response.output_item.done")
	if got := ojson.GetBytesNoCopy(donePayload, "item.encrypted_content").String(); got != "" {
		t.Fatalf("done encrypted_content = %q, want empty for foreign signature. Payload: %s", got, string(donePayload))
	}
	if got := ojson.GetBytesNoCopy(donePayload, "item.summary.0.text").String(); got != "thinking" {
		t.Fatalf("done summary = %q, want thinking. Payload: %s", got, string(donePayload))
	}
	completedPayload := findResponsesEventPayload(out, "response.completed")
	if got := ojson.GetBytesNoCopy(completedPayload, "response.output.0.encrypted_content").String(); got != "" {
		t.Fatalf("completed encrypted_content = %q, want empty for foreign signature. Payload: %s", got, string(completedPayload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesNonStreamThoughtSignature(t *testing.T) {
	validSig := testGPTResponsesReasoningSignature()
	rawValid := []byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"thought","signature":"` + validSig + `","content":[{"type":"text","text":"thinking"}]}],"usage":{"total_tokens":1}}`)
	outValid := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gpt-test", []byte(`{"model":"gpt-test"}`), nil, rawValid, nil)
	if got := ojson.GetBytesNoCopy(outValid, "output.0.encrypted_content").String(); got != validSig {
		t.Fatalf("valid encrypted_content = %q, want %q. Output: %s", got, validSig, string(outValid))
	}
	if got := ojson.GetBytesNoCopy(outValid, "output.0.summary.0.text").String(); got != "thinking" {
		t.Fatalf("summary = %q, want thinking. Output: %s", got, string(outValid))
	}

	rawForeign := []byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"thought","thought_signature":"foreign-gemini-signature","content":[{"type":"text","text":"thinking"}]}],"usage":{"total_tokens":1}}`)
	outForeign := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gpt-test", []byte(`{"model":"gpt-test"}`), nil, rawForeign, nil)
	if got := ojson.GetBytesNoCopy(outForeign, "output.0.encrypted_content").String(); got != "" {
		t.Fatalf("foreign encrypted_content = %q, want empty. Output: %s", got, string(outForeign))
	}
	if got := ojson.GetBytesNoCopy(outForeign, "output.0.summary.0.text").String(); got != "thinking" {
		t.Fatalf("summary = %q, want thinking. Output: %s", got, string(outForeign))
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsNonStreamFunctionCall(t *testing.T) {
	raw := []byte(`{"id":"resp_1","output":[{"type":"function_call","name":"lookup","call_id":"call_1","arguments":{"q":"x"}}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	out := ConvertOpenAIResponsesResponseToInteractionsNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "steps.0.type").String(); got != "function_call" {
		t.Fatalf("step type = %q, want function_call", got)
	}
	if got := ojson.GetBytesNoCopy(out, "steps.0.name").String(); got != "lookup" {
		t.Fatalf("name = %q, want lookup", got)
	}
	if got := ojson.GetBytesNoCopy(out, "steps.0.call_id").String(); got != "call_1" {
		t.Fatalf("call_id = %q, want call_1", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsNonStreamFunctionCallStringArgs(t *testing.T) {
	raw := []byte(`{"id":"resp_1","output":[{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{\"q\":\"x\"}"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	out := ConvertOpenAIResponsesResponseToInteractionsNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "steps.0.type").String(); got != "function_call" {
		t.Fatalf("step type = %q, want function_call", got)
	}
	if got := ojson.GetBytesNoCopy(out, "steps.0.arguments.q").String(); got != "x" {
		t.Fatalf("arguments.q = %q, want x", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsNonStreamUsageDetails(t *testing.T) {
	raw := []byte(`{"id":"resp_1","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":11,"output_tokens":13,"total_tokens":24,"input_tokens_details":{"cached_tokens":5},"output_tokens_details":{"reasoning_tokens":7}}}`)
	out := ConvertOpenAIResponsesResponseToInteractionsNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "id").String(); got != "resp_1" {
		t.Fatalf("id = %q, want resp_1. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.input_tokens").Int(); got != 11 {
		t.Fatalf("usage.input_tokens = %d, want 11. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.output_tokens").Int(); got != 13 {
		t.Fatalf("usage.output_tokens = %d, want 13. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.reasoning_tokens").Int(); got != 7 {
		t.Fatalf("usage.reasoning_tokens = %d, want 7. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "usage.cached_tokens").Int(); got != 5 {
		t.Fatalf("usage.cached_tokens = %d, want 5. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamFunctionCallCallID(t *testing.T) {
	var param any
	raw := []byte(`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"call_stream_1","name":"lookup","arguments":"{\"q\":\"x\"}"}}`)
	out := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, raw, &param)
	payload := findInteractionsStepDeltaPayload(out)
	if len(payload) == 0 {
		t.Fatalf("step.delta payload not found")
	}
	startPayload := findInteractionsEventPayload(out, "step.start")
	if got := ojson.GetBytesNoCopy(startPayload, "step.id").String(); got != "call_stream_1" {
		t.Fatalf("step.id = %q, want call_stream_1", got)
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.arguments").String(); got != `{"q":"x"}` {
		t.Fatalf("delta.arguments = %q, want JSON string", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamSkipsDoneArgumentsAfterDelta(t *testing.T) {
	var param any
	deltaRaw := []byte(`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","call_id":"call_1","delta":"{\"q\":\"x\"}"}`)
	deltaOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, deltaRaw, &param)
	payload := findInteractionsStepDeltaPayload(deltaOut)
	if len(payload) == 0 {
		t.Fatalf("delta step.delta payload not found")
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.arguments").String(); got != `{"q":"x"}` {
		t.Fatalf("delta.arguments = %q, want JSON string. Payload: %s", got, string(payload))
	}

	doneRaw := []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"x\"}"}}`)
	doneOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, doneRaw, &param)
	if got := countInteractionsEventType(doneOut, "step.delta"); got != 0 {
		t.Fatalf("done step.delta count = %d, want 0", got)
	}
	if got := countInteractionsEventType(doneOut, "step.stop"); got != 1 {
		t.Fatalf("done step.stop count = %d, want 1", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamSkipsDoneTextAfterDelta(t *testing.T) {
	var param any
	deltaRaw := []byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hi"}`)
	deltaOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, deltaRaw, &param)
	payload := findInteractionsStepDeltaPayload(deltaOut)
	if len(payload) == 0 {
		t.Fatalf("delta step.delta payload not found")
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.text").String(); got != "hi" {
		t.Fatalf("delta.text = %q, want hi. Payload: %s", got, string(payload))
	}

	doneRaw := []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"hi"}]}}`)
	doneOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, doneRaw, &param)
	if got := countInteractionsEventType(doneOut, "step.delta"); got != 0 {
		t.Fatalf("done step.delta count = %d, want 0", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamSkipsDoneTextAfterUnkeyedDelta(t *testing.T) {
	var param any
	deltaRaw := []byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"delta":"hi"}`)
	deltaOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, deltaRaw, &param)
	payload := findInteractionsStepDeltaPayload(deltaOut)
	if len(payload) == 0 {
		t.Fatalf("delta step.delta payload not found")
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.text").String(); got != "hi" {
		t.Fatalf("delta.text = %q, want hi. Payload: %s", got, string(payload))
	}

	doneRaw := []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"hi"}]}}`)
	doneOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, doneRaw, &param)
	if got := countInteractionsEventType(doneOut, "step.delta"); got != 0 {
		t.Fatalf("done step.delta count = %d, want 0", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamCompletedOutputFallback(t *testing.T) {
	var param any
	raw := []byte(`{"type":"response.completed","response":{"output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"final"}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	out := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, raw, &param)
	payload := findInteractionsStepDeltaPayload(out)
	if len(payload) == 0 {
		t.Fatalf("fallback step.delta payload not found")
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.text").String(); got != "final" {
		t.Fatalf("delta.text = %q, want final. Payload: %s", got, string(payload))
	}
	if got := countInteractionsEventType(out, "interaction.completed"); got != 1 {
		t.Fatalf("interaction.completed count = %d, want 1", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamEmitsDone(t *testing.T) {
	var param any
	completedRaw := []byte(`{"type":"response.completed","response":{"output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	completedOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, completedRaw, &param)
	doneOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, []byte(`data: [DONE]`), &param)

	if got := countInteractionsEventType(completedOut, "interaction.completed"); got != 1 {
		t.Fatalf("completed interaction.completed count = %d, want 1", got)
	}
	if got := countInteractionsEventType(completedOut, "done"); got != 1 {
		t.Fatalf("completed done count = %d, want 1", got)
	}
	if got := countInteractionsEventType(doneOut, "interaction.completed"); got != 0 {
		t.Fatalf("done interaction.completed count = %d, want 0", got)
	}
	if got := countInteractionsEventType(doneOut, "done"); got != 0 {
		t.Fatalf("done event count = %d, want 0", got)
	}
	if payload := findInteractionsEventPayload(completedOut, "done"); string(payload) != "[DONE]" {
		t.Fatalf("done payload = %q, want [DONE]", string(payload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamFinishMetadataUsage(t *testing.T) {
	var param any
	out := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gpt-test", nil, nil, []byte(`data: {"event_type":"finish","metadata":{"total_usage":{"total_input_tokens":2,"total_output_tokens":6,"total_thought_tokens":3,"total_cached_tokens":1,"total_tokens":11}}}`), &param)
	payload := findResponsesEventPayload(out, "response.completed")
	if len(payload) == 0 {
		t.Fatalf("response.completed payload not found")
	}
	if got := ojson.GetBytesNoCopy(payload, "response.usage.input_tokens").Int(); got != 2 {
		t.Fatalf("input_tokens = %d, want 2. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "response.usage.output_tokens").Int(); got != 9 {
		t.Fatalf("output_tokens = %d, want 9. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "response.usage.output_tokens_details.reasoning_tokens").Int(); got != 3 {
		t.Fatalf("reasoning_tokens = %d, want 3. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "response.usage.input_tokens_details.cached_tokens").Int(); got != 1 {
		t.Fatalf("cached_tokens = %d, want 1. Payload: %s", got, string(payload))
	}
	if got := ojson.GetBytesNoCopy(payload, "response.usage.total_tokens").Int(); got != 11 {
		t.Fatalf("total_tokens = %d, want 11. Payload: %s", got, string(payload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesUsageThoughtTokens(t *testing.T) {
	tests := []struct {
		name          string
		usageJSON     string
		wantOutput    int64
		wantReasoning int64
		wantTotal     int64
	}{
		{
			name:          "separate native Interactions usage with total_tokens",
			usageJSON:     `{"total_tokens":530,"total_input_tokens":62,"total_output_tokens":171,"total_thought_tokens":297}`,
			wantOutput:    468,
			wantReasoning: 297,
			wantTotal:     530,
		},
		{
			name:          "separate native Interactions usage without total_tokens",
			usageJSON:     `{"total_input_tokens":62,"total_output_tokens":171,"total_thought_tokens":297}`,
			wantOutput:    468,
			wantReasoning: 297,
			wantTotal:     530,
		},
		{
			name:          "inclusive bridged usage with total_tokens does not double count",
			usageJSON:     `{"total_tokens":25,"input_tokens":15,"total_input_tokens":15,"output_tokens":10,"total_output_tokens":10,"reasoning_tokens":4,"total_thought_tokens":4}`,
			wantOutput:    10,
			wantReasoning: 4,
			wantTotal:     25,
		},
		{
			name:          "inclusive bridged usage without total_tokens does not double count",
			usageJSON:     `{"input_tokens":15,"output_tokens":10,"reasoning_tokens":4}`,
			wantOutput:    10,
			wantReasoning: 4,
			wantTotal:     25,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(`{"id":"i1","model":"gemini-4-neon","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":` + tt.usageJSON + `}`)
			out := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", nil, nil, raw, nil)
			if got := ojson.GetBytesNoCopy(out, "usage.output_tokens").Int(); got != tt.wantOutput {
				t.Fatalf("output_tokens = %d, want %d. Output: %s", got, tt.wantOutput, string(out))
			}
			if got := ojson.GetBytesNoCopy(out, "usage.output_tokens_details.reasoning_tokens").Int(); got != tt.wantReasoning {
				t.Fatalf("reasoning_tokens = %d, want %d. Output: %s", got, tt.wantReasoning, string(out))
			}
			if got := ojson.GetBytesNoCopy(out, "usage.total_tokens").Int(); got != tt.wantTotal {
				t.Fatalf("total_tokens = %d, want %d. Output: %s", got, tt.wantTotal, string(out))
			}
		})
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamCreatedThenDelta(t *testing.T) {
	var param any
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`{"type":"response.created","response":{"id":"resp_1","model":"gpt-test"}}`),
		[]byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hi"}`),
	} {
		out = append(out, ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, raw, &param)...)
	}

	got := strings.Join(interactionsEventNames(out), ",")
	want := "interaction.created,interaction.status_update,step.start,step.delta"
	if got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	payload := findInteractionsEventPayload(out, "interaction.status_update")
	if gotID := ojson.GetBytesNoCopy(payload, "interaction_id").String(); gotID != "resp_1" {
		t.Fatalf("interaction_id = %q, want resp_1. Payload: %s", gotID, string(payload))
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamCompletesAfterSteps(t *testing.T) {
	var param any
	var out [][]byte
	for _, raw := range [][]byte{
		[]byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"我将调用工具。"}`),
		[]byte(`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"weather\"}"}}`),
		[]byte(`{"type":"response.completed","response":{"output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`),
	} {
		out = append(out, ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, raw, &param)...)
	}

	got := strings.Join(interactionsEventNames(out), ",")
	want := "interaction.created,interaction.status_update,step.start,step.delta,step.stop,step.start,step.delta,step.stop,interaction.completed,done"
	if got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	completedPayload := findInteractionsEventPayload(out, "interaction.completed")
	if gotTokens := ojson.GetBytesNoCopy(completedPayload, "interaction.usage.total_tokens").Int(); gotTokens != 3 {
		t.Fatalf("total_tokens = %d, want 3. Payload: %s", gotTokens, string(completedPayload))
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsStreamSkipsCompletedTextAfterUnkeyedDelta(t *testing.T) {
	var param any
	deltaRaw := []byte(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"delta":"final"}`)
	deltaOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, deltaRaw, &param)
	payload := findInteractionsStepDeltaPayload(deltaOut)
	if len(payload) == 0 {
		t.Fatalf("delta step.delta payload not found")
	}
	if got := ojson.GetBytesNoCopy(payload, "delta.text").String(); got != "final" {
		t.Fatalf("delta.text = %q, want final. Payload: %s", got, string(payload))
	}

	raw := []byte(`{"type":"response.completed","response":{"output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"final"}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	out := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, raw, &param)
	if got := countInteractionsEventType(out, "step.delta"); got != 0 {
		t.Fatalf("completed step.delta count = %d, want 0", got)
	}
	if got := countInteractionsEventType(out, "interaction.completed"); got != 1 {
		t.Fatalf("interaction.completed count = %d, want 1", got)
	}
}

func TestConvertOpenAIResponsesResponseToInteractionsIncompleteTerminal(t *testing.T) {
	t.Run("NonStream", func(t *testing.T) {
		raw := []byte(`{"id":"resp_1","status":"incomplete","output":[{"type":"message","content":[{"type":"output_text","text":"partial"}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
		out := ConvertOpenAIResponsesResponseToInteractionsNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "status").String(); got != "incomplete" {
			t.Fatalf("status = %q, want incomplete. Output: %s", got, string(out))
		}
		if gotText := ojson.GetBytesNoCopy(out, "steps.0.content.0.text").String(); gotText != "partial" {
			t.Fatalf("step text = %q, want partial. Output: %s", gotText, string(out))
		}
		if gotTokens := ojson.GetBytesNoCopy(out, "usage.total_tokens").Int(); gotTokens != 3 {
			t.Fatalf("total_tokens = %d, want 3. Output: %s", gotTokens, string(out))
		}
	})

	t.Run("Stream", func(t *testing.T) {
		var param any
		raw := []byte(`{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"partial"}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
		out := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, raw, &param)
		if got := countInteractionsEventType(out, "interaction.completed"); got != 1 {
			t.Fatalf("interaction.completed count = %d, want 1", got)
		}
		if got := countInteractionsEventType(out, "done"); got != 1 {
			t.Fatalf("done count = %d, want 1", got)
		}
		deltaPayload := findInteractionsStepDeltaPayload(out)
		if gotText := ojson.GetBytesNoCopy(deltaPayload, "delta.text").String(); gotText != "partial" {
			t.Fatalf("delta.text = %q, want partial. Payload: %s", gotText, string(deltaPayload))
		}
		completedPayload := findInteractionsEventPayload(out, "interaction.completed")
		if got := ojson.GetBytesNoCopy(completedPayload, "interaction.status").String(); got != "incomplete" {
			t.Fatalf("interaction.status = %q, want incomplete. Payload: %s", got, string(completedPayload))
		}
		if gotTokens := ojson.GetBytesNoCopy(completedPayload, "interaction.usage.total_tokens").Int(); gotTokens != 3 {
			t.Fatalf("total_tokens = %d, want 3. Payload: %s", gotTokens, string(completedPayload))
		}

		doneOut := ConvertOpenAIResponsesResponseToInteractions(context.Background(), "gpt-test", nil, nil, []byte(`data: [DONE]`), &param)
		if got := countInteractionsEventType(doneOut, "interaction.completed"); got != 0 {
			t.Fatalf("subsequent done interaction.completed count = %d, want 0", got)
		}
		if got := countInteractionsEventType(doneOut, "done"); got != 0 {
			t.Fatalf("subsequent done event count = %d, want 0", got)
		}
	})

	t.Run("CompletedControl", func(t *testing.T) {
		raw := []byte(`{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
		out := ConvertOpenAIResponsesResponseToInteractionsNonStream(context.Background(), "gpt-test", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "status").String(); got != "completed" {
			t.Fatalf("status = %q, want completed. Output: %s", got, string(out))
		}
	})
}

func findInteractionsStepDeltaPayload(events [][]byte) []byte {
	return findInteractionsEventPayload(events, "step.delta")
}

func findInteractionsEventPayload(events [][]byte, eventType string) []byte {
	for _, event := range events {
		payload := ssePayload(event)
		if interactionsEventName(event, payload) == eventType {
			return payload
		}
	}
	return nil
}

func ssePayload(event []byte) []byte {
	const prefix = "\ndata: "
	idx := bytes.Index(event, []byte(prefix))
	if idx < 0 {
		return nil
	}
	return bytes.TrimRight(event[idx+len(prefix):], "\r\n")
}

func countInteractionsEventType(events [][]byte, eventType string) int {
	count := 0
	for _, event := range events {
		payload := ssePayload(event)
		if interactionsEventName(event, payload) == eventType {
			count++
		}
	}
	return count
}

func interactionsEventNames(events [][]byte) []string {
	names := make([]string, 0, len(events))
	for _, event := range events {
		payload := ssePayload(event)
		if name := interactionsEventName(event, payload); name != "" {
			names = append(names, name)
		}
	}
	return names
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

func findResponsesEventPayload(events [][]byte, eventType string) []byte {
	for _, event := range events {
		payload := ssePayload(event)
		if ojson.GetBytesNoCopy(payload, "type").String() == eventType {
			return payload
		}
	}
	return nil
}

func responsesEventNames(events [][]byte) []string {
	names := make([]string, 0, len(events))
	for _, event := range events {
		payload := ssePayload(event)
		if name := ojson.GetBytesNoCopy(payload, "type").String(); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func TestConvertInteractionsResponseToOpenAIResponsesNonStream_PreservesEnvironmentID(t *testing.T) {
	raw := []byte(`{"id":"interaction_1","object":"interaction","environment_id":"env_abc123","status":"completed","steps":[{"type":"model_output","content":[{"text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	out := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "antigravity-preview-05-2026", []byte(`{"model":"antigravity-preview-05-2026"}`), nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "environment_id").String(); got != "env_abc123" {
		t.Fatalf("environment_id = %q, want env_abc123. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStream_PreservesEnvironmentID(t *testing.T) {
	var param any
	var out [][]byte
	rawEvents := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"interaction_1\",\"environment_id\":\"env_stream123\",\"model\":\"antigravity-preview-05-2026\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"interaction_1\",\"environment_id\":\"env_stream123\",\"status\":\"completed\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}
	for _, raw := range rawEvents {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "antigravity-preview-05-2026", []byte(`{"model":"antigravity-preview-05-2026"}`), nil, raw, &param)...)
	}

	createdPayload := findResponsesEventPayload(out, "response.created")
	if got := ojson.GetBytesNoCopy(createdPayload, "response.environment_id").String(); got != "env_stream123" {
		t.Fatalf("response.created environment_id = %q, want env_stream123. Payload: %s", got, string(createdPayload))
	}
	completedPayload := findResponsesEventPayload(out, "response.completed")
	if got := ojson.GetBytesNoCopy(completedPayload, "response.environment_id").String(); got != "env_stream123" {
		t.Fatalf("response.completed environment_id = %q, want env_stream123. Payload: %s", got, string(completedPayload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesNonStreamRestoresAntigravityToolName(t *testing.T) {
	raw := []byte(`{
		"id":"interaction_1",
		"model":"antigravity-preview-05-2026",
		"steps":[
			{"type":"function_call","id":"call_1","name":"external_read_file","arguments":{"path":"/etc/hosts"}}
		]
	}`)
	out := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "antigravity-preview-05-2026", []byte(`{"model":"antigravity-preview-05-2026"}`), nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "output.0.name").String(); got != "read_file" {
		t.Fatalf("output.0.name = %q, want read_file. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamRestoresAntigravityToolName(t *testing.T) {
	var param any
	var out [][]byte
	rawEvents := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"interaction_1\",\"model\":\"antigravity-preview-05-2026\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"function_call\",\"id\":\"call_1\",\"name\":\"external_read_file\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte("event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"path\\\":\\\"/etc/hosts\\\"}\"},\"event_type\":\"step.delta\"}\n\n"),
		[]byte("event: step.stop\ndata: {\"index\":0,\"event_type\":\"step.stop\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"interaction_1\",\"status\":\"completed\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}
	for _, raw := range rawEvents {
		out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "antigravity-preview-05-2026", []byte(`{"model":"antigravity-preview-05-2026"}`), nil, raw, &param)...)
	}

	addedPayload := findResponsesEventPayload(out, "response.output_item.added")
	if got := ojson.GetBytesNoCopy(addedPayload, "item.name").String(); got != "read_file" {
		t.Fatalf("stream item.name = %q, want read_file. Payload: %s", got, string(addedPayload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesPreservesNonCollidingAndNonAntigravityNames(t *testing.T) {
	// 1. Antigravity model with non-colliding external_ name: external_lookup must NOT be stripped.
	rawNonColliding := []byte(`{
		"id":"interaction_1",
		"model":"antigravity-preview-05-2026",
		"steps":[
			{"type":"function_call","id":"call_1","name":"external_lookup","arguments":{"q":"test"}}
		]
	}`)
	outNonColliding := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "antigravity-preview-05-2026", []byte(`{"model":"antigravity-preview-05-2026"}`), nil, rawNonColliding, nil)
	if got := ojson.GetBytesNoCopy(outNonColliding, "output.0.name").String(); got != "external_lookup" {
		t.Fatalf("output.0.name = %q, want external_lookup (preserved). Output: %s", got, string(outNonColliding))
	}

	// 2. Non-antigravity model with external_read_file: must NOT be stripped.
	rawNonAnti := []byte(`{
		"id":"interaction_2",
		"model":"gemini-3.1-flash-lite",
		"steps":[
			{"type":"function_call","id":"call_2","name":"external_read_file","arguments":{"path":"/etc/hosts"}}
		]
	}`)
	outNonAnti := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.1-flash-lite", []byte(`{"model":"gemini-3.1-flash-lite"}`), nil, rawNonAnti, nil)
	if got := ojson.GetBytesNoCopy(outNonAnti, "output.0.name").String(); got != "external_read_file" {
		t.Fatalf("output.0.name = %q, want external_read_file (preserved for non-antigravity). Output: %s", got, string(outNonAnti))
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_PreservesHTMLCharactersInToolCallArguments(t *testing.T) {
	command := `gh issue view 5802 --json number,title,body,url,state,labels,assignees 2>&1 | head -100`

	// 1. Non-stream test: function_call with 2>&1
	rawNonStream := []byte(fmt.Sprintf(`{
		"id":"interaction_test",
		"model":"devin/swe-2",
		"steps":[
			{"type":"function_call","id":"bash_1","name":"bash","arguments":{"command":%q,"timeout":60}}
		]
	}`, command))
	outNonStream := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "devin/swe-2", nil, nil, rawNonStream, nil)
	outNonStreamStr := string(outNonStream)
	if strings.Contains(outNonStreamStr, `\u003e`) || strings.Contains(outNonStreamStr, `\u0026`) {
		t.Fatalf("non-stream output contains escaped HTML characters: %s", outNonStreamStr)
	}
	if !strings.Contains(outNonStreamStr, "2>&1") {
		t.Fatalf("non-stream output should contain '2>&1': %s", outNonStreamStr)
	}

	// 2. Stream test: function_call delta and done with 2>&1
	var param any
	var outStream [][]byte
	rawEvents := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"interaction_test\",\"model\":\"devin/swe-2\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: step.start\ndata: {\"index\":1,\"step\":{\"type\":\"function_call\",\"id\":\"bash_1\",\"name\":\"bash\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte(fmt.Sprintf("event: step.delta\ndata: {\"index\":1,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"command\\\":\\\"%s\\\",\\\"timeout\\\":60}\"},\"event_type\":\"step.delta\"}\n\n", command)),
		[]byte("event: step.stop\ndata: {\"index\":1,\"event_type\":\"step.stop\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"interaction_test\",\"status\":\"completed\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}
	for _, raw := range rawEvents {
		outStream = append(outStream, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/swe-2", nil, nil, raw, &param)...)
	}

	for _, frame := range outStream {
		frameStr := string(frame)
		if strings.Contains(frameStr, `\u003e`) || strings.Contains(frameStr, `\u0026`) {
			t.Fatalf("stream frame contains escaped HTML characters: %s", frameStr)
		}
	}

	donePayload := findResponsesEventPayload(outStream, "response.function_call_arguments.done")
	if donePayload == nil {
		t.Fatalf("missing response.function_call_arguments.done event")
	}
	if !strings.Contains(string(donePayload), "2>&1") {
		t.Fatalf("function_call_arguments.done should contain '2>&1': %s", string(donePayload))
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_LogReplayTwoToolCalls(t *testing.T) {
	// Replay the exact scenario from the log with separated tool calls:
	// Step 0: thought
	// Step 1: title_0 (title: Triage issue 5802)
	// Step 2: bash_1 (gh issue view ... 2>&1 | head -100)
	command := `gh issue view 5802 --json number,title,body,url,state,labels,assignees 2>&1 | head -100`

	var param any
	var outStream [][]byte
	rawEvents := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"interaction_69c3126a-ab3\",\"model\":\"devin/swe-2\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"thought\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte("event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"thought_summary\",\"text\":\"I need to triage GitHub issue 5802.\"},\"event_type\":\"step.delta\"}\n\n"),
		[]byte("event: step.stop\ndata: {\"index\":0,\"event_type\":\"step.stop\"}\n\n"),
		// Tool call 1: title
		[]byte("event: step.start\ndata: {\"index\":1,\"step\":{\"type\":\"function_call\",\"id\":\"title_0\",\"call_id\":\"title_0\",\"name\":\"title\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte("event: step.delta\ndata: {\"index\":1,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"title\\\": \\\"Triage issue 5802\\\"}\"},\"event_type\":\"step.delta\"}\n\n"),
		[]byte("event: step.stop\ndata: {\"index\":1,\"event_type\":\"step.stop\"}\n\n"),
		// Tool call 2: bash
		[]byte("event: step.start\ndata: {\"index\":2,\"step\":{\"type\":\"function_call\",\"id\":\"bash_1\",\"call_id\":\"bash_1\",\"name\":\"bash\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte(fmt.Sprintf("event: step.delta\ndata: {\"index\":2,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"command\\\": \\\"%s\\\", \\\"timeout\\\": 60}\"},\"event_type\":\"step.delta\"}\n\n", command)),
		[]byte("event: step.stop\ndata: {\"index\":2,\"event_type\":\"step.stop\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"interaction_69c3126a-ab3\",\"status\":\"completed\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}

	for _, raw := range rawEvents {
		outStream = append(outStream, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/swe-2", nil, nil, raw, &param)...)
	}

	for _, frame := range outStream {
		frameStr := string(frame)
		if strings.Contains(frameStr, `\u003e`) || strings.Contains(frameStr, `\u0026`) {
			t.Fatalf("stream frame contains escaped HTML characters: %s", frameStr)
		}
	}

	completedPayload := findResponsesEventPayload(outStream, "response.completed")
	if completedPayload == nil {
		t.Fatalf("missing response.completed event")
	}

	outputItems := ojson.GetBytesNoCopy(completedPayload, "response.output").Array()
	if len(outputItems) != 3 {
		t.Fatalf("expected 3 output items (thought, title, bash), got %d: %s", len(outputItems), string(completedPayload))
	}

	titleItem := outputItems[1]
	if titleItem.Get("name").String() != "title" || titleItem.Get("call_id").String() != "title_0" {
		t.Errorf("title item mismatch: %s", titleItem.Raw)
	}
	if titleItem.Get("arguments").String() != `{"title": "Triage issue 5802"}` {
		t.Errorf("title arguments = %s", titleItem.Get("arguments").String())
	}

	bashItem := outputItems[2]
	if bashItem.Get("name").String() != "bash" || bashItem.Get("call_id").String() != "bash_1" {
		t.Errorf("bash item mismatch: %s", bashItem.Raw)
	}
	if !strings.Contains(bashItem.Get("arguments").String(), "2>&1") {
		t.Errorf("bash arguments should contain '2>&1': %s", bashItem.Get("arguments").String())
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_FunctionCallHasStatus(t *testing.T) {
	// 1. Stream test: function_call added/done and response.completed items must carry status
	var param any
	rawEvents := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"i1\",\"model\":\"devin/swe-2\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"function_call\",\"id\":\"call_1\",\"call_id\":\"call_1\",\"name\":\"write_file\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte("event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"path\\\":\\\"/tmp/test\\\"}\"},\"event_type\":\"step.delta\"}\n\n"),
		[]byte("event: step.stop\ndata: {\"index\":0,\"event_type\":\"step.stop\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"i1\",\"status\":\"completed\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}

	var outStream [][]byte
	for _, raw := range rawEvents {
		outStream = append(outStream, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/swe-2", nil, nil, raw, &param)...)
	}

	addedPayload := findResponsesEventPayload(outStream, "response.output_item.added")
	if addedPayload == nil {
		t.Fatalf("missing response.output_item.added")
	}
	if got := ojson.GetBytesNoCopy(addedPayload, "item.status").String(); got != "in_progress" {
		t.Fatalf("added item.status = %q, want in_progress. Payload: %s", got, string(addedPayload))
	}

	donePayload := findResponsesEventPayload(outStream, "response.output_item.done")
	if donePayload == nil {
		t.Fatalf("missing response.output_item.done")
	}
	if got := ojson.GetBytesNoCopy(donePayload, "item.status").String(); got != "completed" {
		t.Fatalf("done item.status = %q, want completed. Payload: %s", got, string(donePayload))
	}

	completedPayload := findResponsesEventPayload(outStream, "response.completed")
	if completedPayload == nil {
		t.Fatalf("missing response.completed")
	}
	if got := ojson.GetBytesNoCopy(completedPayload, "response.output.0.status").String(); got != "completed" {
		t.Fatalf("completed response.output.0.status = %q, want completed. Payload: %s", got, string(completedPayload))
	}

	// 2. Non-stream test: function_call output item must carry status: completed
	rawNonStream := []byte(`{
		"id":"i1",
		"model":"devin/swe-2",
		"steps":[
			{"type":"function_call","id":"call_1","name":"write_file","arguments":{"path":"/tmp/test"}}
		]
	}`)
	outNonStream := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "devin/swe-2", nil, nil, rawNonStream, nil)
	if got := ojson.GetBytesNoCopy(outNonStream, "output.0.status").String(); got != "completed" {
		t.Fatalf("non-stream output.0.status = %q, want completed. Output: %s", got, string(outNonStream))
	}

	// 3. Truncation test: stream with incomplete/length produces response.incomplete
	var paramTrunc any
	rawTruncEvents := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"i2\",\"model\":\"devin/swe-2\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"function_call\",\"id\":\"call_2\",\"name\":\"write_file\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte("event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"path\\\":\\\"/tmp/t\"},\"event_type\":\"step.delta\"}\n\n"),
		[]byte("event: step.stop\ndata: {\"index\":0,\"event_type\":\"step.stop\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"i2\",\"status\":\"incomplete\",\"finish_reason\":\"length\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}
	var outTruncStream [][]byte
	for _, raw := range rawTruncEvents {
		outTruncStream = append(outTruncStream, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/swe-2", nil, nil, raw, &paramTrunc)...)
	}

	incompletePayload := findResponsesEventPayload(outTruncStream, "response.incomplete")
	if incompletePayload == nil {
		t.Fatalf("expected response.incomplete event for truncated stream")
	}
	if got := ojson.GetBytesNoCopy(incompletePayload, "response.status").String(); got != "incomplete" {
		t.Fatalf("response.status = %q, want incomplete", got)
	}
	if got := ojson.GetBytesNoCopy(incompletePayload, "response.incomplete_details.reason").String(); got != "max_output_tokens" {
		t.Fatalf("response.incomplete_details.reason = %q, want max_output_tokens", got)
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_ContentFilterIncomplete(t *testing.T) {
	// 1. Stream
	var param any
	rawStream := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"i_cf\",\"model\":\"devin/swe-2\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"model_output\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte("event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"blocked\"},\"event_type\":\"step.delta\"}\n\n"),
		[]byte("event: step.stop\ndata: {\"index\":0,\"event_type\":\"step.stop\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"i_cf\",\"status\":\"incomplete\",\"finish_reason\":\"content_filter\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}
	var outStream [][]byte
	for _, raw := range rawStream {
		outStream = append(outStream, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/swe-2", nil, nil, raw, &param)...)
	}
	incompletePayload := findResponsesEventPayload(outStream, "response.incomplete")
	if incompletePayload == nil {
		t.Fatalf("expected response.incomplete for content_filter")
	}
	if got := ojson.GetBytesNoCopy(incompletePayload, "response.incomplete_details.reason").String(); got != "content_filter" {
		t.Fatalf("incomplete_details.reason = %q, want content_filter. Payload: %s", got, string(incompletePayload))
	}

	// 2. Non-stream
	rawNonStream := []byte(`{
		"id":"i_cf",
		"model":"devin/swe-2",
		"status":"incomplete",
		"finish_reason":"content_filter",
		"steps":[{"type":"model_output","content":[{"type":"text","text":"blocked"}]}]
	}`)
	outNonStream := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "devin/swe-2", nil, nil, rawNonStream, nil)
	if got := ojson.GetBytesNoCopy(outNonStream, "status").String(); got != "incomplete" {
		t.Fatalf("non-stream status = %q, want incomplete", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "incomplete_details.reason").String(); got != "content_filter" {
		t.Fatalf("non-stream incomplete_details.reason = %q, want content_filter", got)
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_MissingUsageDefaultsToZeros(t *testing.T) {
	// 1. Stream with no usage in interaction.completed
	var param any
	rawStream := [][]byte{
		[]byte("event: interaction.created\ndata: {\"interaction\":{\"id\":\"i_nousage\",\"model\":\"devin/swe-2\"},\"event_type\":\"interaction.created\"}\n\n"),
		[]byte("event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"model_output\"},\"event_type\":\"step.start\"}\n\n"),
		[]byte("event: step.delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"hello\"},\"event_type\":\"step.delta\"}\n\n"),
		[]byte("event: step.stop\ndata: {\"index\":0,\"event_type\":\"step.stop\"}\n\n"),
		[]byte("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"i_nousage\",\"status\":\"completed\"},\"event_type\":\"interaction.completed\"}\n\n"),
		[]byte("event: done\ndata: [DONE]\n\n"),
	}
	var outStream [][]byte
	for _, raw := range rawStream {
		outStream = append(outStream, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/swe-2", nil, nil, raw, &param)...)
	}
	completedPayload := findResponsesEventPayload(outStream, "response.completed")
	if completedPayload == nil {
		t.Fatalf("missing response.completed")
	}
	if !ojson.GetBytesNoCopy(completedPayload, "response.usage.input_tokens").Exists() {
		t.Fatalf("expected usage.input_tokens to exist. Payload: %s", string(completedPayload))
	}
	if got := ojson.GetBytesNoCopy(completedPayload, "response.usage.input_tokens").Int(); got != 0 {
		t.Fatalf("usage.input_tokens = %d, want 0", got)
	}
	if !ojson.GetBytesNoCopy(completedPayload, "response.usage.output_tokens").Exists() {
		t.Fatalf("expected usage.output_tokens to exist")
	}
	if !ojson.GetBytesNoCopy(completedPayload, "response.usage.total_tokens").Exists() {
		t.Fatalf("expected usage.total_tokens to exist")
	}

	// 2. Non-stream with no usage
	rawNonStream := []byte(`{
		"id":"i_nousage",
		"model":"devin/swe-2",
		"status":"completed",
		"steps":[{"type":"model_output","content":[{"type":"text","text":"hello"}]}]
	}`)
	outNonStream := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "devin/swe-2", nil, nil, rawNonStream, nil)
	if !ojson.GetBytesNoCopy(outNonStream, "usage.input_tokens").Exists() {
		t.Fatalf("expected non-stream usage.input_tokens to exist. Output: %s", string(outNonStream))
	}
	if !ojson.GetBytesNoCopy(outNonStream, "usage.output_tokens").Exists() {
		t.Fatalf("expected non-stream usage.output_tokens to exist")
	}
	if !ojson.GetBytesNoCopy(outNonStream, "usage.total_tokens").Exists() {
		t.Fatalf("expected non-stream usage.total_tokens to exist")
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_RestoresNamespaceAndCustomTool(t *testing.T) {
	origRequest := []byte(`{
		"model": "devin/gemini-3-7-flash",
		"tools": [
			{
				"type": "namespace",
				"name": "multi_agent_v1",
				"tools": [
					{"type": "function", "name": "close_agent", "description": "Close an agent"}
				]
			},
			{
				"type": "namespace",
				"name": "functions",
				"tools": [
					{"type": "custom", "name": "exec", "description": "Run custom command"}
				]
			}
		]
	}`)

	// Test NonStream
	rawNonStream := []byte(`{
		"id": "resp_1",
		"steps": [
			{
				"type": "function_call",
				"id": "call_1",
				"name": "multi_agent_v1__close_agent",
				"arguments": {"target": "agent_1"}
			},
			{
				"type": "function_call",
				"id": "call_2",
				"name": "functions__exec",
				"arguments": {"input": "echo hi"}
			}
		]
	}`)

	outNonStream := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "devin/gemini-3-7-flash", origRequest, nil, rawNonStream, nil)

	// Item 0: multi_agent_v1__close_agent -> name: "close_agent", namespace: "multi_agent_v1", type: "function_call"
	if got := ojson.GetBytesNoCopy(outNonStream, "output.0.name").String(); got != "close_agent" {
		t.Errorf("output.0.name = %q, want close_agent", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "output.0.namespace").String(); got != "multi_agent_v1" {
		t.Errorf("output.0.namespace = %q, want multi_agent_v1", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "output.0.type").String(); got != "function_call" {
		t.Errorf("output.0.type = %q, want function_call", got)
	}

	// Item 1: functions__exec -> name: "exec", namespace: "functions", type: "custom_tool_call"
	if got := ojson.GetBytesNoCopy(outNonStream, "output.1.name").String(); got != "exec" {
		t.Errorf("output.1.name = %q, want exec", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "output.1.namespace").String(); got != "functions" {
		t.Errorf("output.1.namespace = %q, want functions", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "output.1.type").String(); got != "custom_tool_call" {
		t.Errorf("output.1.type = %q, want custom_tool_call", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "output.1.input").String(); got != "echo hi" {
		t.Errorf("output.1.input = %q, want echo hi", got)
	}
	if ojson.GetBytesNoCopy(outNonStream, "output.1.arguments").Exists() {
		t.Errorf("output.1.arguments should not exist for custom_tool_call")
	}

	// Test Stream
	var param any
	streamChunk := []byte(`{"event_type":"step.start","index":0,"step":{"type":"function_call","call_id":"call_1","name":"multi_agent_v1__close_agent","arguments":"{\"target\":\"agent_1\"}"}}`)
	events := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/gemini-3-7-flash", origRequest, nil, streamChunk, &param)
	foundAdded := false
	for _, ev := range events {
		evStr := string(ev)
		if strings.Contains(evStr, "response.output_item.added") {
			foundAdded = true
			data := strings.TrimPrefix(evStr, "data: ")
			if got := ojson.Get(data, "item.name").String(); got != "close_agent" {
				t.Errorf("stream item.name = %q, want close_agent", got)
			}
			if got := ojson.Get(data, "item.namespace").String(); got != "multi_agent_v1" {
				t.Errorf("stream item.namespace = %q, want multi_agent_v1", got)
			}
			if got := ojson.Get(data, "item.type").String(); got != "function_call" {
				t.Errorf("stream item.type = %q, want function_call", got)
			}
		}
	}
	if !foundAdded {
		t.Fatalf("expected response.output_item.added event in stream")
	}

	// Test Stream done
	doneChunk := []byte(`{"event_type":"step.stop","index":0}`)
	eventsDone := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/gemini-3-7-flash", origRequest, nil, doneChunk, &param)
	foundDone := false
	for _, ev := range eventsDone {
		evStr := string(ev)
		if strings.Contains(evStr, "response.output_item.done") {
			foundDone = true
			data := strings.TrimPrefix(evStr, "data: ")
			if got := ojson.Get(data, "item.name").String(); got != "close_agent" {
				t.Errorf("stream done item.name = %q, want close_agent", got)
			}
			if got := ojson.Get(data, "item.namespace").String(); got != "multi_agent_v1" {
				t.Errorf("stream done item.namespace = %q, want multi_agent_v1", got)
			}
		}
	}
	if !foundDone {
		t.Fatalf("expected response.output_item.done event in stream")
	}

	// Test Stream Custom Tool (start -> delta -> stop sequence)
	var paramCustom any
	streamCustomStart := []byte(`{"event_type":"step.start","index":0,"step":{"type":"function_call","call_id":"call_2","name":"functions__exec"}}`)
	eventsStart := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/gemini-3-7-flash", origRequest, nil, streamCustomStart, &paramCustom)
	foundCustomAdded := false
	for _, ev := range eventsStart {
		evStr := string(ev)
		if strings.Contains(evStr, "response.output_item.added") {
			foundCustomAdded = true
			data := strings.TrimPrefix(evStr, "data: ")
			if got := ojson.Get(data, "item.type").String(); got != "custom_tool_call" {
				t.Errorf("custom stream item.type = %q, want custom_tool_call", got)
			}
			if got := ojson.Get(data, "item.name").String(); got != "exec" {
				t.Errorf("custom stream item.name = %q, want exec", got)
			}
			if got := ojson.Get(data, "item.namespace").String(); got != "functions" {
				t.Errorf("custom stream item.namespace = %q, want functions", got)
			}
		}
		if strings.Contains(evStr, "response.custom_tool_call_input.done") {
			t.Fatalf("custom_tool_call_input.done should not be emitted on step.start")
		}
	}
	if !foundCustomAdded {
		t.Fatalf("expected response.output_item.added for custom tool")
	}

	streamCustomDelta := []byte(`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"input\":\"pwd\"}"}}`)
	eventsDelta := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/gemini-3-7-flash", origRequest, nil, streamCustomDelta, &paramCustom)
	for _, ev := range eventsDelta {
		if strings.Contains(string(ev), "response.function_call_arguments") {
			t.Fatalf("function_call_arguments events should not be emitted for custom tool")
		}
	}

	streamCustomStop := []byte(`{"event_type":"step.stop","index":0}`)
	eventsStop := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/gemini-3-7-flash", origRequest, nil, streamCustomStop, &paramCustom)
	customInputDoneCount := 0
	customItemDoneCount := 0
	for _, ev := range eventsStop {
		evStr := string(ev)
		if strings.Contains(evStr, "response.custom_tool_call_input.done") {
			customInputDoneCount++
			data := strings.TrimPrefix(evStr, "data: ")
			if got := ojson.Get(data, "input").String(); got != "pwd" {
				t.Errorf("custom stream input = %q, want pwd", got)
			}
		}
		if strings.Contains(evStr, "response.output_item.done") {
			customItemDoneCount++
			data := strings.TrimPrefix(evStr, "data: ")
			if got := ojson.Get(data, "item.input").String(); got != "pwd" {
				t.Errorf("custom stream done item.input = %q, want pwd", got)
			}
			if got := ojson.Get(data, "item.type").String(); got != "custom_tool_call" {
				t.Errorf("custom stream done item.type = %q, want custom_tool_call", got)
			}
		}
	}
	if customInputDoneCount != 1 {
		t.Fatalf("expected exactly 1 response.custom_tool_call_input.done, got %d", customInputDoneCount)
	}
	if customItemDoneCount != 1 {
		t.Fatalf("expected exactly 1 response.output_item.done, got %d", customItemDoneCount)
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_AntigravityCustomToolRestoresNameAndType(t *testing.T) {
	origRequest := []byte(`{
		"model": "antigravity-preview-05-2026",
		"tools": [
			{"type": "custom", "name": "read_file", "description": "Read a file"}
		]
	}`)
	rawNonStream := []byte(`{
		"id": "resp_anti_custom",
		"steps": [
			{
				"type": "function_call",
				"id": "call_1",
				"name": "external_read_file",
				"arguments": {"input": "/path/to/file"}
			}
		]
	}`)

	outNonStream := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "antigravity-preview-05-2026", origRequest, nil, rawNonStream, nil)
	if got := ojson.GetBytesNoCopy(outNonStream, "output.0.type").String(); got != "custom_tool_call" {
		t.Fatalf("output.0.type = %q, want custom_tool_call", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "output.0.name").String(); got != "read_file" {
		t.Fatalf("output.0.name = %q, want read_file", got)
	}
	if got := ojson.GetBytesNoCopy(outNonStream, "output.0.input").String(); got != "/path/to/file" {
		t.Fatalf("output.0.input = %q, want /path/to/file", got)
	}
	if ojson.GetBytesNoCopy(outNonStream, "output.0.arguments").Exists() {
		t.Fatalf("output.0.arguments unexpectedly exists for custom_tool_call")
	}

	// Test Stream (start -> delta -> stop)
	var param any
	streamChunk := []byte(`{"event_type":"step.start","index":0,"step":{"type":"function_call","call_id":"call_1","name":"external_read_file"}}`)
	eventsStart := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "antigravity-preview-05-2026", origRequest, nil, streamChunk, &param)
	foundAdded := false
	for _, ev := range eventsStart {
		evStr := string(ev)
		if strings.Contains(evStr, "response.output_item.added") {
			foundAdded = true
			data := strings.TrimPrefix(evStr, "data: ")
			if got := ojson.Get(data, "item.type").String(); got != "custom_tool_call" {
				t.Fatalf("stream item.type = %q, want custom_tool_call", got)
			}
			if got := ojson.Get(data, "item.name").String(); got != "read_file" {
				t.Fatalf("stream item.name = %q, want read_file", got)
			}
		}
		if strings.Contains(evStr, "response.custom_tool_call_input.done") {
			t.Fatalf("custom_tool_call_input.done should not be emitted on step.start")
		}
	}
	if !foundAdded {
		t.Fatalf("expected response.output_item.added event")
	}

	streamDelta := []byte(`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"input\":\"/path/to/file\"}"}}`)
	_ = ConvertInteractionsResponseToOpenAIResponses(context.Background(), "antigravity-preview-05-2026", origRequest, nil, streamDelta, &param)

	streamStop := []byte(`{"event_type":"step.stop","index":0}`)
	eventsStop := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "antigravity-preview-05-2026", origRequest, nil, streamStop, &param)
	customDoneCount := 0
	for _, ev := range eventsStop {
		evStr := string(ev)
		if strings.Contains(evStr, "response.custom_tool_call_input.done") {
			customDoneCount++
			data := strings.TrimPrefix(evStr, "data: ")
			if got := ojson.Get(data, "input").String(); got != "/path/to/file" {
				t.Fatalf("stream custom_tool_call_input.done = %q, want /path/to/file", got)
			}
		}
	}
	if customDoneCount != 1 {
		t.Fatalf("expected exactly 1 response.custom_tool_call_input.done event on step.stop, got %d", customDoneCount)
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_ResponseFailed(t *testing.T) {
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
			payload:  `data: {"event_type":"interaction.failed","interaction":{"error":{"message":"service unavailable","code":"503"}}}`,
			wantMsg:  "service unavailable",
			wantCode: "503",
		},
		{
			name:     "fallback_defaults",
			payload:  `data: {"event_type":"response.failed"}`,
			wantMsg:  "upstream execution failed",
			wantCode: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			events := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/kimi-k3", nil, nil, []byte(tt.payload), &param)
			if len(events) == 0 {
				t.Fatalf("expected non-empty events for %s, got 0", tt.name)
			}
			payload := findResponsesEventPayload(events, "response.failed")
			if len(payload) == 0 {
				t.Fatalf("expected response.failed event payload, got: %s", string(bytes.Join(events, []byte("\n"))))
			}
			if got := ojson.GetBytesNoCopy(payload, "response.status").String(); got != "failed" {
				t.Fatalf("response.status = %q, want failed", got)
			}
			if got := ojson.GetBytesNoCopy(payload, "response.error.message").String(); !strings.Contains(got, tt.wantMsg) {
				t.Fatalf("response.error.message = %q, want containing %q", got, tt.wantMsg)
			}
			if tt.wantCode != "" {
				if got := ojson.GetBytesNoCopy(payload, "response.error.code").String(); got != tt.wantCode {
					t.Fatalf("response.error.code = %q, want %q", got, tt.wantCode)
				}
			}
		})
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_PreservesIDAndSeqOnFailure(t *testing.T) {
	var param any
	createdChunk := []byte(`data: {"event_type":"interaction.created","interaction":{"id":"interaction_test_id","model":"devin/kimi-k3"}}`)
	failedChunk := []byte(`data: {"event_type":"response.failed","error":{"message":"permission denied","code":"403"}}`)

	eventsCreated := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/kimi-k3", nil, nil, createdChunk, &param)
	if len(eventsCreated) == 0 {
		t.Fatalf("expected response.created event")
	}
	createdPayload := findResponsesEventPayload(eventsCreated, "response.created")
	if gotID := ojson.GetBytesNoCopy(createdPayload, "response.id").String(); gotID != "interaction_test_id" {
		t.Fatalf("created response.id = %q, want interaction_test_id", gotID)
	}
	if seq := ojson.GetBytesNoCopy(createdPayload, "sequence_number").Int(); seq != 1 {
		t.Fatalf("created sequence_number = %d, want 1", seq)
	}

	eventsFailed := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "devin/kimi-k3", nil, nil, failedChunk, &param)
	if len(eventsFailed) == 0 {
		t.Fatalf("expected response.failed event")
	}
	failedPayload := findResponsesEventPayload(eventsFailed, "response.failed")
	if gotID := ojson.GetBytesNoCopy(failedPayload, "response.id").String(); gotID != "interaction_test_id" {
		t.Fatalf("failed response.id = %q, want interaction_test_id", gotID)
	}
	if seq := ojson.GetBytesNoCopy(failedPayload, "sequence_number").Int(); seq != 2 {
		t.Fatalf("failed sequence_number = %d, want 2", seq)
	}
}

func TestConvertInteractionsResponseToOpenAIResponsesStreamGeminiThoughtSignatureVariants(t *testing.T) {
	const geminiSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="

	findReasoningDone := func(events [][]byte) []byte {
		var latest []byte
		for _, raw := range events {
			payload := findResponsesEventPayload([][]byte{raw}, "response.output_item.done")
			if len(payload) > 0 && ojson.GetBytesNoCopy(payload, "item.type").String() == "reasoning" {
				latest = payload
			}
		}
		return latest
	}

	t.Run("step_delta_without_start_or_stop", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"interaction.created","interaction":{"id":"int_1","model":"gemini-4-neon"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"planning title"}}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","thought_signature":"` + geminiSig + `"}}`,
			`{"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"title","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_1","status":"requires_action","model":"gemini-4-neon"}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		donePayload := findReasoningDone(out)
		if len(donePayload) == 0 {
			t.Fatalf("missing response.output_item.done for reasoning. Events: %s", strings.Join(responsesEventNames(out), ","))
		}
		if got := ojson.GetBytesNoCopy(donePayload, "item.encrypted_content").String(); got != geminiSig {
			t.Fatalf("done encrypted_content = %q, want geminiSig", got)
		}
		if got := ojson.GetBytesNoCopy(donePayload, "item.summary.0.text").String(); got != "planning title" {
			t.Fatalf("done summary = %q, want planning title", got)
		}
		completed := findResponsesEventPayload(out, "response.completed")
		if got := ojson.GetBytesNoCopy(completed, "response.output.0.type").String(); got != "reasoning" {
			t.Fatalf("completed output.0.type = %q, want reasoning. Payload: %s", got, string(completed))
		}
		if got := ojson.GetBytesNoCopy(completed, "response.output.0.encrypted_content").String(); got != geminiSig {
			t.Fatalf("completed output.0.encrypted_content mismatch. Payload: %s", string(completed))
		}
		if got := ojson.GetBytesNoCopy(completed, "response.output.1.type").String(); got != "function_call" {
			t.Fatalf("completed output.1.type = %q, want function_call. Payload: %s", got, string(completed))
		}
	})

	t.Run("thought_signature_on_step_start_without_stop", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"type":"thought","signature":"` + geminiSig + `","summary":[{"type":"text","text":"inline summary"}]}}`,
			`{"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"title","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_2","status":"requires_action","model":"gemini-4-neon"}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		donePayload := findReasoningDone(out)
		if got := ojson.GetBytesNoCopy(donePayload, "item.encrypted_content").String(); got != geminiSig {
			t.Fatalf("done encrypted_content = %q, want geminiSig", got)
		}
		if got := ojson.GetBytesNoCopy(donePayload, "item.summary.0.text").String(); got != "inline summary" {
			t.Fatalf("done summary = %q, want inline summary", got)
		}
	})

	t.Run("thought_only_in_interaction_completed_steps", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"title","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_3","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","signature":"` + geminiSig + `","summary":[{"type":"text","text":"from completed"}]},{"type":"function_call","id":"call_1","name":"title","arguments":{"title":"Overview"}}]}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		donePayload := findReasoningDone(out)
		if got := ojson.GetBytesNoCopy(donePayload, "item.encrypted_content").String(); got != geminiSig {
			t.Fatalf("done encrypted_content = %q, want geminiSig", got)
		}
		completed := findResponsesEventPayload(out, "response.completed")
		if got := ojson.GetBytesNoCopy(completed, "response.output.0.encrypted_content").String(); got != geminiSig {
			t.Fatalf("completed output.0.encrypted_content mismatch. Payload: %s", string(completed))
		}
		if got := ojson.GetBytesNoCopy(completed, "response.output.0.summary.0.text").String(); got != "from completed" {
			t.Fatalf("completed output.0.summary.0.text = %q, want from completed", got)
		}
	})

	t.Run("signature_attached_to_function_call_step_emits_single_reasoning_done", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"thinking"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_4","status":"requires_action","model":"gemini-4-neon"}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		reasoningDoneCount := 0
		for _, raw := range out {
			payload := findResponsesEventPayload([][]byte{raw}, "response.output_item.done")
			if len(payload) > 0 && ojson.GetBytesNoCopy(payload, "item.type").String() == "reasoning" {
				reasoningDoneCount++
			}
		}
		if reasoningDoneCount != 1 {
			t.Fatalf("reasoning output_item.done count = %d, want 1. Events: %s", reasoningDoneCount, strings.Join(responsesEventNames(out), ","))
		}
		donePayload := findReasoningDone(out)
		if got := ojson.GetBytesNoCopy(donePayload, "item.encrypted_content").String(); got != geminiSig {
			t.Fatalf("late reasoning done encrypted_content = %q, want geminiSig", got)
		}
		completed := findResponsesEventPayload(out, "response.completed")
		if got := ojson.GetBytesNoCopy(completed, "response.output.0.encrypted_content").String(); got != geminiSig {
			t.Fatalf("completed output.0.encrypted_content mismatch. Payload: %s", string(completed))
		}
	})

	assertDoneMatchesCompleted := func(t *testing.T, out [][]byte) []ojson.Result {
		t.Helper()
		completed := findResponsesEventPayload(out, "response.completed")
		if len(completed) == 0 {
			t.Fatalf("missing response.completed event")
		}
		items := ojson.GetBytesNoCopy(completed, "response.output").Array()
		doneCount := 0
		for _, raw := range out {
			payload := findResponsesEventPayload([][]byte{raw}, "response.output_item.done")
			if len(payload) == 0 {
				continue
			}
			doneCount++
			outIdx := int(ojson.GetBytesNoCopy(payload, "output_index").Int())
			if outIdx < 0 || outIdx >= len(items) {
				t.Fatalf("output_item.done output_index=%d out of range [0,%d): %s", outIdx, len(items), string(payload))
			}
			if gotID, wantID := ojson.GetBytesNoCopy(payload, "item.id").String(), items[outIdx].Get("id").String(); gotID != wantID {
				t.Fatalf("output_item.done[%d].item.id = %q, want completed output[%d].id = %q", outIdx, gotID, outIdx, wantID)
			}
			if ojson.GetBytesNoCopy(payload, "item.type").String() == "reasoning" {
				if gotSummary, wantSummary := ojson.GetBytesNoCopy(payload, "item.summary.0.text").String(), items[outIdx].Get("summary.0.text").String(); gotSummary != wantSummary {
					t.Fatalf("reasoning done[%d] summary = %q, want completed summary %q", outIdx, gotSummary, wantSummary)
				}
				if gotEnc, wantEnc := ojson.GetBytesNoCopy(payload, "item.encrypted_content").String(), items[outIdx].Get("encrypted_content").String(); gotEnc != wantEnc {
					t.Fatalf("reasoning done[%d] encrypted_content = %q, want completed %q", outIdx, gotEnc, wantEnc)
				}
			}
		}
		if doneCount != len(items) {
			t.Fatalf("output_item.done count = %d, want %d", doneCount, len(items))
		}
		return items
	}

	t.Run("function_call_at_index_zero_with_signature_and_second_call_preserves_order_and_indices", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"id":"call_0","type":"function_call","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"read","arguments":{"path":"README.md"}}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5","status":"requires_action","model":"gemini-4-neon"}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		items := assertDoneMatchesCompleted(t, out)
		if len(items) != 3 {
			t.Fatalf("completed output len = %d, want 3 (reasoning + 2 function_calls)", len(items))
		}
		if items[0].Get("type").String() != "reasoning" || items[0].Get("encrypted_content").String() != geminiSig {
			t.Fatalf("output[0] = %s, want reasoning with geminiSig", items[0].Raw)
		}
		if items[1].Get("type").String() != "function_call" || items[1].Get("call_id").String() != "call_0" {
			t.Fatalf("output[1] = %s, want call_0", items[1].Raw)
		}
		if items[2].Get("type").String() != "function_call" || items[2].Get("call_id").String() != "call_1" {
			t.Fatalf("output[2] = %s, want call_1", items[2].Raw)
		}
	})

	t.Run("completed_thought_step_before_streamed_call_preserves_canonical_order", func(t *testing.T) {
		// Case A: call_A carried signature on step.start AND completed.steps lists [thought(sig, summary="checked"), call_A].
		var paramA any
		var outA [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"id":"call_A","type":"function_call","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5a","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","signature":"` + geminiSig + `","summary":[{"type":"text","text":"checked"}]},{"id":"call_A","type":"function_call","name":"title","arguments":{"title":"Overview"}}]}}`,
		} {
			outA = append(outA, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &paramA)...)
		}
		itemsA := assertDoneMatchesCompleted(t, outA)
		if len(itemsA) != 2 || itemsA[0].Get("type").String() != "reasoning" || itemsA[0].Get("encrypted_content").String() != geminiSig || itemsA[0].Get("summary.0.text").String() != "checked" || itemsA[1].Get("call_id").String() != "call_A" {
			t.Fatalf("Case A output order/summary mismatch: %v", itemsA)
		}

		// Case B: call_A streamed at index 1 without signature AND completed.steps supplies [thought(sig), call_A].
		// Slot 0 is free, so streamed output_index and response.completed.output both match [reasoning(0), call_A(1)].
		var paramB any
		var outB [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":1,"step":{"id":"call_A","type":"function_call","name":"title","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5b","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","id":"th_0","signature":"` + geminiSig + `","summary":[{"type":"text","text":"from completed"}]},{"id":"call_A","type":"function_call","name":"title","arguments":{"title":"Overview"}}]}}`,
		} {
			outB = append(outB, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &paramB)...)
		}
		itemsB := assertDoneMatchesCompleted(t, outB)
		if len(itemsB) != 2 || itemsB[0].Get("type").String() != "reasoning" || itemsB[0].Get("encrypted_content").String() != geminiSig || itemsB[0].Get("summary.0.text").String() != "from completed" || itemsB[1].Get("call_id").String() != "call_A" {
			t.Fatalf("Case B output mismatch: %v", itemsB)
		}

		// Case C: Unstreamed function_call with inline signature appearing only in interaction.completed.steps.
		var paramC any
		var outC [][]byte
		outC = append(outC, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte(`data: {"event_type":"interaction.completed","interaction":{"id":"int_5c","status":"requires_action","model":"gemini-4-neon","steps":[{"id":"call_only","type":"function_call","name":"title","signature":"`+geminiSig+`","arguments":{"title":"Overview"}}]}}`+"\n\n"), &paramC)...)
		itemsC := assertDoneMatchesCompleted(t, outC)
		if len(itemsC) != 2 {
			t.Fatalf("Case C output len = %d, want 2 ([reasoning, function_call])", len(itemsC))
		}
		if itemsC[0].Get("type").String() != "reasoning" || itemsC[0].Get("encrypted_content").String() != geminiSig {
			t.Fatalf("Case C output[0] = %s, want reasoning with geminiSig", itemsC[0].Raw)
		}
		if itemsC[1].Get("type").String() != "function_call" || itemsC[1].Get("call_id").String() != "call_only" || itemsC[1].Get("arguments").String() != `{"title":"Overview"}` {
			t.Fatalf("Case C output[1] = %s, want call_only with arguments", itemsC[1].Raw)
		}

		// Case D: Only call_B (index 2) was streamed; completed.steps has [thought(sig), call_A, call_B].
		// thought(sig) must precede unstreamed call_A rather than jumping ahead onto call_B.
		var paramD any
		var outD [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":2,"step":{"id":"call_B","type":"function_call","name":"read","arguments":{"path":"README.md"}}}`,
			`{"event_type":"step.stop","index":2}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5d","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","id":"th_d","signature":"` + geminiSig + `","summary":[{"type":"text","text":"plan A then B"}]},{"id":"call_A","type":"function_call","name":"title","arguments":{"title":"Overview"}},{"id":"call_B","type":"function_call","name":"read","arguments":{"path":"README.md"}}]}}`,
		} {
			outD = append(outD, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &paramD)...)
		}
		itemsD := assertDoneMatchesCompleted(t, outD)
		if len(itemsD) != 3 {
			t.Fatalf("Case D output len = %d, want 3 ([thought, call_A, call_B])", len(itemsD))
		}
		if itemsD[0].Get("type").String() != "reasoning" || itemsD[0].Get("encrypted_content").String() != geminiSig {
			t.Fatalf("Case D output[0] = %s, want reasoning before call_A", itemsD[0].Raw)
		}
		if itemsD[1].Get("type").String() != "function_call" || itemsD[1].Get("call_id").String() != "call_A" {
			t.Fatalf("Case D output[1] = %s, want call_A", itemsD[1].Raw)
		}
		if itemsD[2].Get("type").String() != "function_call" || itemsD[2].Get("call_id").String() != "call_B" {
			t.Fatalf("Case D output[2] = %s, want call_B", itemsD[2].Raw)
		}

		// Case E: Ordinary function_call started with only id on step.start; completed.steps supplies name, arguments, and signature.
		var paramE any
		var outE [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"id":"call_late","type":"function_call"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5e","status":"requires_action","model":"gemini-4-neon","steps":[{"id":"call_late","type":"function_call","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Late"}}]}}`,
		} {
			outE = append(outE, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &paramE)...)
		}
		itemsE := assertDoneMatchesCompleted(t, outE)
		if len(itemsE) != 2 {
			t.Fatalf("Case E output len = %d, want 2 ([reasoning, call_late])", len(itemsE))
		}
		if itemsE[0].Get("type").String() != "reasoning" || itemsE[0].Get("encrypted_content").String() != geminiSig {
			t.Fatalf("Case E output[0] = %s, want reasoning with geminiSig", itemsE[0].Raw)
		}
		if itemsE[1].Get("type").String() != "function_call" || itemsE[1].Get("name").String() != "title" || itemsE[1].Get("arguments").String() != `{"title":"Late"}` {
			t.Fatalf("Case E output[1] = %s, want completed call_late with name and arguments", itemsE[1].Raw)
		}

		// Case F: Documented live-streaming causality exception — call_0 is announced live at output_index=0
		// before its signature arrives on step.stop. Streaming cannot retroactively rewrite output_index=0,
		// so the synthetic reasoning streams on the next free output_index while response.completed.output
		// preserves canonical [reasoning(sig), function_call(call_0)] order for multi-turn Gemini replay.
		var paramF any
		var outF [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"id":"call_0","type":"function_call","name":"title","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":0,"step":{"type":"function_call","signature":"` + geminiSig + `"}}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5f","status":"requires_action","model":"gemini-4-neon"}}`,
		} {
			outF = append(outF, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &paramF)...)
		}
		doneF := findReasoningDone(outF)
		if got := ojson.GetBytesNoCopy(doneF, "item.encrypted_content").String(); got != geminiSig {
			t.Fatalf("Case F reasoning done encrypted_content = %q, want geminiSig", got)
		}
		if got := ojson.GetBytesNoCopy(doneF, "output_index").Int(); got != 1 {
			t.Fatalf("Case F reasoning done output_index = %d, want 1", got)
		}
		var callDoneOutIdx int64 = -1
		for _, raw := range outF {
			payload := findResponsesEventPayload([][]byte{raw}, "response.output_item.done")
			if len(payload) > 0 && ojson.GetBytesNoCopy(payload, "item.type").String() == "function_call" {
				callDoneOutIdx = ojson.GetBytesNoCopy(payload, "output_index").Int()
			}
		}
		if callDoneOutIdx != 0 {
			t.Fatalf("Case F call done output_index = %d, want 0", callDoneOutIdx)
		}
		completedF := findResponsesEventPayload(outF, "response.completed")
		itemsF := ojson.GetBytesNoCopy(completedF, "response.output").Array()
		if len(itemsF) != 2 || itemsF[0].Get("type").String() != "reasoning" || itemsF[0].Get("encrypted_content").String() != geminiSig || itemsF[1].Get("call_id").String() != "call_0" {
			t.Fatalf("Case F completed output mismatch: %s", string(completedF))
		}

		// Case G: Already-announced ordinary function_call without streamed arguments receives arguments only in interaction.completed.steps.
		var paramG any
		var outG [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"id":"call_added","type":"function_call","name":"title"}}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5g","status":"requires_action","model":"gemini-4-neon","steps":[{"id":"call_added","type":"function_call","name":"title","arguments":{"title":"Late"}}]}}`,
		} {
			outG = append(outG, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &paramG)...)
		}
		argsDoneG := findResponsesEventPayload(outG, "response.function_call_arguments.done")
		if got := ojson.GetBytesNoCopy(argsDoneG, "arguments").String(); got != `{"title":"Late"}` {
			t.Fatalf("Case G function_call_arguments.done = %q, want %q", got, `{"title":"Late"}`)
		}
		itemsG := assertDoneMatchesCompleted(t, outG)
		if len(itemsG) != 1 || itemsG[0].Get("arguments").String() != `{"title":"Late"}` {
			t.Fatalf("Case G completed output mismatch: %v", itemsG)
		}

		// Case G2: Already-announced ordinary function_call with partial streamed arguments delta receives the full snapshot in interaction.completed.steps.
		var paramG2 any
		var outG2 [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"id":"call_partial","type":"function_call","name":"title"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"title\":"}}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_5g2","status":"requires_action","model":"gemini-4-neon","steps":[{"id":"call_partial","type":"function_call","name":"title","arguments":{"title":"Late"}}]}}`,
		} {
			outG2 = append(outG2, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &paramG2)...)
		}
		var deltaConcatG2 strings.Builder
		for _, raw := range outG2 {
			payload := findResponsesEventPayload([][]byte{raw}, "response.function_call_arguments.delta")
			if len(payload) > 0 {
				deltaConcatG2.WriteString(ojson.GetBytesNoCopy(payload, "delta").String())
			}
		}
		if got := deltaConcatG2.String(); got != `{"title":"Late"}` {
			t.Fatalf("Case G2 concatenated argument deltas = %q, want %q", got, `{"title":"Late"}`)
		}
		argsDoneG2 := findResponsesEventPayload(outG2, "response.function_call_arguments.done")
		if got := ojson.GetBytesNoCopy(argsDoneG2, "arguments").String(); got != `{"title":"Late"}` {
			t.Fatalf("Case G2 function_call_arguments.done = %q, want %q", got, `{"title":"Late"}`)
		}
		itemsG2 := assertDoneMatchesCompleted(t, outG2)
		if len(itemsG2) != 1 || itemsG2[0].Get("arguments").String() != `{"title":"Late"}` {
			t.Fatalf("Case G2 completed output mismatch: %v", itemsG2)
		}

		// Case H: Completed-only sequence [thought(S), call_A, thought(S), call_B] keeps both thoughts separated by call_A.
		var paramH any
		var outH [][]byte
		outH = append(outH, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte(`data: {"event_type":"interaction.completed","interaction":{"id":"int_5h","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","signature":"`+geminiSig+`","summary":[{"type":"text","text":"step 1"}]},{"id":"call_A","type":"function_call","name":"title","arguments":{"title":"A"}},{"type":"thought","signature":"`+geminiSig+`","summary":[{"type":"text","text":"step 2"}]},{"id":"call_B","type":"function_call","name":"read","arguments":{"path":"README.md"}}]}}`+"\n\n"), &paramH)...)
		itemsH := assertDoneMatchesCompleted(t, outH)
		if len(itemsH) != 4 {
			t.Fatalf("Case H output len = %d, want 4 ([thought, call_A, thought, call_B])", len(itemsH))
		}
		if itemsH[0].Get("type").String() != "reasoning" || itemsH[0].Get("encrypted_content").String() != geminiSig || itemsH[0].Get("summary.0.text").String() != "step 1" {
			t.Fatalf("Case H output[0] mismatch: %s", itemsH[0].Raw)
		}
		if itemsH[1].Get("type").String() != "function_call" || itemsH[1].Get("call_id").String() != "call_A" {
			t.Fatalf("Case H output[1] mismatch: %s", itemsH[1].Raw)
		}
		if itemsH[2].Get("type").String() != "reasoning" || itemsH[2].Get("encrypted_content").String() != geminiSig || itemsH[2].Get("summary.0.text").String() != "step 2" {
			t.Fatalf("Case H output[2] mismatch: %s", itemsH[2].Raw)
		}
		if itemsH[3].Get("type").String() != "function_call" || itemsH[3].Get("call_id").String() != "call_B" {
			t.Fatalf("Case H output[3] mismatch: %s", itemsH[3].Raw)
		}
	})

	t.Run("same_signature_across_model_output_boundary_not_deduplicated", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"type":"thought","id":"th_0","signature":"` + geminiSig + `"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"first"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"step.start","index":1,"step":{"type":"model_output","id":"msg_1"}}`,
			`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"middle"}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"step.start","index":2,"step":{"id":"call_2","type":"function_call","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":2}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_same_sig_boundary","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","id":"th_0","signature":"` + geminiSig + `","summary":[{"type":"text","text":"first"}]},{"type":"model_output","id":"msg_1","content":[{"type":"text","text":"middle"}]},{"id":"call_2","type":"function_call","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Overview"}}]}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		items := assertDoneMatchesCompleted(t, out)
		if len(items) != 4 {
			t.Fatalf("same-sig boundary output len = %d, want 4 ([thought, message, reasoning(sig), call]). Items: %v", len(items), items)
		}
		if items[0].Get("type").String() != "reasoning" || items[0].Get("encrypted_content").String() != geminiSig || items[0].Get("summary.0.text").String() != "first" {
			t.Fatalf("output[0] mismatch: %s", items[0].Raw)
		}
		if items[2].Get("type").String() != "reasoning" || items[2].Get("encrypted_content").String() != geminiSig || items[2].Get("summary.0.text").String() != "" {
			t.Fatalf("output[2] should be call-adjacent reasoning with sig and empty summary, got: %s", items[2].Raw)
		}
		if items[3].Get("type").String() != "function_call" || items[3].Get("call_id").String() != "call_2" {
			t.Fatalf("output[3] mismatch: %s", items[3].Raw)
		}
	})

	t.Run("unsigned_thought_flushed_before_model_output_and_not_crossed_by_later_call_signature", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"type":"thought","id":"th_0"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"initial thought"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"step.start","index":1,"step":{"type":"model_output","id":"msg_1"}}`,
			`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"calling tool"}}`,
			`{"event_type":"step.stop","index":1}`,
			`{"event_type":"step.start","index":2,"step":{"id":"call_2","type":"function_call","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Overview"}}}`,
			`{"event_type":"step.stop","index":2}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_boundary","status":"requires_action","model":"gemini-4-neon"}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		items := assertDoneMatchesCompleted(t, out)
		if len(items) != 4 {
			t.Fatalf("boundary output len = %d, want 4 ([thought, message, reasoning(sig), call]). Items: %v", len(items), items)
		}
		if items[0].Get("type").String() != "reasoning" || items[0].Get("encrypted_content").String() != "" {
			t.Fatalf("output[0] should remain unsigned thought, got %s", items[0].Raw)
		}
		if items[1].Get("type").String() != "message" {
			t.Fatalf("output[1] = %s, want message", items[1].Raw)
		}
		if items[2].Get("type").String() != "reasoning" || items[2].Get("encrypted_content").String() != geminiSig {
			t.Fatalf("output[2] = %s, want signed reasoning immediately before call", items[2].Raw)
		}
		if items[3].Get("type").String() != "function_call" || items[3].Get("call_id").String() != "call_2" {
			t.Fatalf("output[3] = %s, want call_2", items[3].Raw)
		}
	})

	t.Run("stopped_signed_thought_ignores_late_deltas_and_keeps_done_completed_consistent", func(t *testing.T) {
		const otherSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGd="
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"type":"thought","id":"th_done"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"plan"}}`,
			`{"event_type":"step.stop","index":0,"step":{"type":"thought","signature":"` + geminiSig + `"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":" late"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + otherSig + `"}}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_immutable","status":"completed","model":"gemini-4-neon","steps":[{"type":"thought","id":"th_done","signature":"` + geminiSig + `","summary":[{"type":"text","text":"plan complete"}]}]}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		names := responsesEventNames(out)
		doneSeen := false
		for _, name := range names {
			if name == "response.output_item.done" {
				doneSeen = true
			} else if doneSeen && name == "response.reasoning_summary_text.delta" {
				t.Fatalf("unexpected reasoning delta after output_item.done: %s", strings.Join(names, ","))
			}
		}
		items := assertDoneMatchesCompleted(t, out)
		if len(items) != 1 || items[0].Get("summary.0.text").String() != "plan" || items[0].Get("encrypted_content").String() != geminiSig {
			t.Fatalf("expected immutable done/completed summary and signature, got %v", items)
		}
	})

	t.Run("signature_delta_before_summary_delta_emits_added_before_text_delta", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + geminiSig + `"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"plan"}}`,
			`{"event_type":"step.stop","index":0,"step":{"type":"thought","summary":[{"type":"text","text":"plan complete"}]}}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_6","status":"completed","model":"gemini-4-neon"}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		names := responsesEventNames(out)
		addedIdx, deltaIdx := -1, -1
		for i, name := range names {
			if name == "response.output_item.added" && addedIdx == -1 {
				addedIdx = i
			}
			if name == "response.reasoning_summary_text.delta" && deltaIdx == -1 {
				deltaIdx = i
			}
		}
		if addedIdx == -1 || deltaIdx == -1 || addedIdx >= deltaIdx {
			t.Fatalf("expected output_item.added before reasoning_summary_text.delta, got events: %s", strings.Join(names, ","))
		}
		donePayload := findReasoningDone(out)
		if got := ojson.GetBytesNoCopy(donePayload, "item.summary.0.text").String(); got != "plan complete" {
			t.Fatalf("done summary = %q, want %q. Payload: %s", got, "plan complete", string(donePayload))
		}
	})

	t.Run("apply_patch_step_start_preserves_signature_before_call_id_finalization", func(t *testing.T) {
		var param any
		var out [][]byte
		for _, raw := range []string{
			`{"event_type":"step.start","index":0,"step":{"id":"item_patch_0","type":"function_call","name":"functions__apply_patch","signature":"` + geminiSig + `","arguments":{"input":"*** Begin Patch\n*** End Patch\n"}}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"int_7","status":"requires_action","model":"gemini-4-neon"}}`,
		} {
			out = append(out, ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", []byte(patchRequest), nil, []byte("data: "+raw+"\n\n"), &param)...)
		}
		completed := findResponsesEventPayload(out, "response.completed")
		items := ojson.GetBytesNoCopy(completed, "response.output").Array()
		if len(items) != 2 {
			t.Fatalf("completed output len = %d, want 2 (reasoning + custom_tool_call). Payload: %s", len(items), string(completed))
		}
		if items[0].Get("type").String() != "reasoning" || items[0].Get("encrypted_content").String() != geminiSig {
			t.Fatalf("output[0] = %s, want reasoning with geminiSig", items[0].Raw)
		}
		if items[1].Get("type").String() != "custom_tool_call" {
			t.Fatalf("output[1] = %s, want custom_tool_call", items[1].Raw)
		}
	})
}

func TestConvertInteractionsResponseToOpenAIResponsesNonStreamGeminiThoughtSummaryAndFunctionSignature(t *testing.T) {
	const geminiSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="
	tink := append([]byte{0x01, 0x8f, 0x3d, 0x6b, 0x5f}, bytes.Repeat([]byte{0x5a}, 64)...)
	secondSig := base64.StdEncoding.EncodeToString(tink)

	rawSummary := []byte(`{"id":"int_ns_1","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","signature":"` + geminiSig + `","summary":[{"type":"text","text":"checked project"}]},{"type":"function_call","id":"call_1","name":"title","arguments":{"title":"Overview"}}]}`)
	outSummary := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", nil, nil, rawSummary, nil)
	if got := ojson.GetBytesNoCopy(outSummary, "output.0.type").String(); got != "reasoning" {
		t.Fatalf("output.0.type = %q, want reasoning. Output: %s", got, string(outSummary))
	}
	if got := ojson.GetBytesNoCopy(outSummary, "output.0.encrypted_content").String(); got != geminiSig {
		t.Fatalf("output.0.encrypted_content mismatch. Output: %s", string(outSummary))
	}
	if got := ojson.GetBytesNoCopy(outSummary, "output.0.summary.0.text").String(); got != "checked project" {
		t.Fatalf("output.0.summary.0.text = %q, want checked project. Output: %s", got, string(outSummary))
	}

	rawFuncSig := []byte(`{"id":"int_ns_2","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"function_call","id":"call_1","name":"title","signature":"` + geminiSig + `","arguments":{"title":"Overview"}}]}`)
	outFuncSig := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", nil, nil, rawFuncSig, nil)
	if got := ojson.GetBytesNoCopy(outFuncSig, "output.0.type").String(); got != "reasoning" {
		t.Fatalf("output.0.type = %q, want reasoning. Output: %s", got, string(outFuncSig))
	}
	if got := ojson.GetBytesNoCopy(outFuncSig, "output.0.encrypted_content").String(); got != geminiSig {
		t.Fatalf("output.0.encrypted_content mismatch. Output: %s", string(outFuncSig))
	}
	if got := ojson.GetBytesNoCopy(outFuncSig, "output.1.type").String(); got != "function_call" {
		t.Fatalf("output.1.type = %q, want function_call. Output: %s", got, string(outFuncSig))
	}

	// Distinct signatures on a preceding thought and a following function_call must both be preserved.
	rawDistinct := []byte(`{"id":"int_ns_3","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","signature":"` + geminiSig + `","summary":[{"type":"text","text":"first"}]},{"type":"function_call","id":"call_1","name":"title","signature":"` + secondSig + `","arguments":{"title":"Overview"}}]}`)
	outDistinct := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", nil, nil, rawDistinct, nil)
	if got := ojson.GetBytesNoCopy(outDistinct, "output.#").Int(); got != 3 {
		t.Fatalf("distinct sig output len = %d, want 3. Output: %s", got, string(outDistinct))
	}
	if got := ojson.GetBytesNoCopy(outDistinct, "output.0.encrypted_content").String(); got != geminiSig {
		t.Fatalf("output.0.encrypted_content mismatch. Output: %s", string(outDistinct))
	}
	if got := ojson.GetBytesNoCopy(outDistinct, "output.1.encrypted_content").String(); got != secondSig {
		t.Fatalf("output.1.encrypted_content mismatch. Output: %s", string(outDistinct))
	}
}

func TestConvertInteractionsResponseToOpenAIResponses_EmptyIDAndNonStreamFunctionCallID(t *testing.T) {
	t.Run("non_stream_empty_response_id_and_missing_call_id", func(t *testing.T) {
		raw := []byte(`{"id":"","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"function_call","id":"call_explicit","name":"list_dir","arguments":{"path":"/tmp"}},{"type":"function_call","name":"ping","arguments":{}}]}`)
		out := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", nil, nil, raw, nil)
		if respID := ojson.GetBytesNoCopy(out, "id").String(); !strings.HasPrefix(respID, "resp_") {
			t.Fatalf("non-stream response id = %q, want non-empty resp_* fallback. Output: %s", respID, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "output.0.id").String(); got != "call_explicit" {
			t.Fatalf("output.0.id = %q, want call_explicit. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "output.0.call_id").String(); got != "call_explicit" {
			t.Fatalf("output.0.call_id = %q, want call_explicit. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "output.1.id").String(); got == "" {
			t.Fatalf("output.1.id must not be empty when upstream omits id. Output: %s", string(out))
		}
		callID1 := ojson.GetBytesNoCopy(out, "output.1.call_id").String()
		if callID1 == "" {
			t.Fatalf("output.1.call_id must not be empty when upstream omits call_id. Output: %s", string(out))
		}
		// A second non-stream response omitting id/call_id must generate a distinct fallback call_id to prevent cross-turn collisions.
		out2 := ConvertInteractionsResponseToOpenAIResponsesNonStream(context.Background(), "gemini-4-neon", nil, nil, raw, nil)
		callID2 := ojson.GetBytesNoCopy(out2, "output.1.call_id").String()
		if callID2 == "" || callID2 == callID1 {
			t.Fatalf("cross-turn fallback call_ids collided: first=%q second=%q", callID1, callID2)
		}
	})

	t.Run("stream_empty_interaction_id_stability_and_late_id_continuation", func(t *testing.T) {
		// A: upstream omits ID on both created and completed (e.g. Google Ultra store=false) ->
		// stable resp_local_* ID is NOT forwarded as previous_interaction_id.
		var paramEmpty any
		eventsCreatedA := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte(`data: {"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon"}}`), &paramEmpty)
		eventsCompletedA := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte(`data: {"event_type":"interaction.completed","interaction":{"id":"","status":"completed","model":"gemini-4-neon"}}`), &paramEmpty)
		createdIDA := ojson.GetBytesNoCopy(findResponsesEventPayload(eventsCreatedA, "response.created"), "response.id").String()
		completedIDA := ojson.GetBytesNoCopy(findResponsesEventPayload(eventsCompletedA, "response.completed"), "response.id").String()
		if !strings.HasPrefix(createdIDA, "resp_local_") || completedIDA != createdIDA {
			t.Fatalf("empty-ID stream ids = (%q, %q), want matching resp_local_*", createdIDA, completedIDA)
		}
		turn2Empty, errEmpty := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", []byte(`{"model":"gemini-4-neon","previous_response_id":"`+createdIDA+`","input":"follow up"}`), false)
		if errEmpty != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions(empty) error = %v", errEmpty)
		}
		if ojson.GetBytesNoCopy(turn2Empty, "previous_interaction_id").Exists() {
			t.Fatalf("unmapped synthetic response ID must not become previous_interaction_id. Output: %s", string(turn2Empty))
		}

		// B: upstream omits ID on created, supplies real ID on completed ->
		// stream keeps ONE stable resp_local_* ID AND Turn 2 continuation resolves it to the real upstream ID.
		var paramLate any
		eventsCreatedB := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte(`data: {"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon"}}`), &paramLate)
		eventsCompletedB := ConvertInteractionsResponseToOpenAIResponses(context.Background(), "gemini-4-neon", nil, nil, []byte(`data: {"event_type":"interaction.completed","interaction":{"id":"int_late_id","status":"completed","model":"gemini-4-neon"}}`), &paramLate)
		createdIDB := ojson.GetBytesNoCopy(findResponsesEventPayload(eventsCreatedB, "response.created"), "response.id").String()
		completedIDB := ojson.GetBytesNoCopy(findResponsesEventPayload(eventsCompletedB, "response.completed"), "response.id").String()
		if !strings.HasPrefix(createdIDB, "resp_local_") || completedIDB != createdIDB {
			t.Fatalf("late-ID stream ids = (%q, %q), want matching resp_local_*", createdIDB, completedIDB)
		}
		turn2Late, errLate := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", []byte(`{"model":"gemini-4-neon","previous_response_id":"`+createdIDB+`","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`), false)
		if errLate != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions(late) error = %v", errLate)
		}
		if got := ojson.GetBytesNoCopy(turn2Late, "previous_interaction_id").String(); got != "int_late_id" {
			t.Fatalf("previous_interaction_id = %q, want int_late_id resolved from late completed ID. Output: %s", got, string(turn2Late))
		}

		// C: if a synthetic local ID is unmapped/evicted and Turn 2 sends an orphan function_call_output
		// relying on server-side continuation, fail fast with a 400 error instead of forwarding an orphan result.
		_, errOrphan := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", []byte(`{"model":"gemini-4-neon","previous_response_id":"resp_local_evicted_id","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`), false)
		if errOrphan == nil {
			t.Fatalf("expected 400 error for unmapped synthetic previous_response_id with orphan function_call_output, got nil")
		}
		if sc, ok := errOrphan.(interface{ StatusCode() int }); !ok || sc.StatusCode() != 400 {
			t.Fatalf("errOrphan = %T (%v), want 400 status error", errOrphan, errOrphan)
		}
	})
}

package responses

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func parseOpenAIResponsesSSEEvent(t *testing.T, chunk []byte) (string, ojson.Result) {
	t.Helper()

	lines := strings.Split(string(chunk), "\n")
	if len(lines) < 2 {
		t.Fatalf("unexpected SSE chunk: %q", chunk)
	}

	event := strings.TrimSpace(strings.TrimPrefix(lines[0], "event:"))
	dataLine := strings.TrimSpace(strings.TrimPrefix(lines[1], "data:"))
	if !ojson.Valid(dataLine) {
		t.Fatalf("invalid SSE data JSON: %q", dataLine)
	}
	return event, ojson.Parse(dataLine)
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_ResponseCompletedWaitsForDone(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"gpt-5.4","tool_choice":"auto","parallel_tool_calls":true}`)

	tests := []struct {
		name           string
		in             []string
		doneInputIndex int // Index in tt.in where the terminal [DONE] chunk arrives and response.completed must be emitted.
		hasUsage       bool
		inputTokens    int64
		outputTokens   int64
		totalTokens    int64
	}{
		{
			// A provider may send finish_reason first and only attach usage in a later chunk (e.g. Vertex AI),
			// so response.completed must wait for [DONE] to include that usage.
			name: "late usage after finish reason",
			in: []string{
				`data: {"id":"resp_late_usage","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_late_usage","type":"function","function":{"name":"read","arguments":""}}]},"finish_reason":null}]}`,
				`data: {"id":"resp_late_usage","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"filePath\":\"C:\\\\repo\\\\README.md\"}"}}]},"finish_reason":"tool_calls"}]}`,
				`data: {"id":"resp_late_usage","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`,
				`data: [DONE]`,
			},
			doneInputIndex: 3,
			hasUsage:       true,
			inputTokens:    11,
			outputTokens:   7,
			totalTokens:    18,
		},
		{
			// When usage arrives on the same chunk as finish_reason, we still expect a
			// single response.completed event and it should remain deferred until [DONE].
			name: "usage on finish reason chunk",
			in: []string{
				`data: {"id":"resp_usage_same_chunk","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_usage_same_chunk","type":"function","function":{"name":"read","arguments":""}}]},"finish_reason":null}]}`,
				`data: {"id":"resp_usage_same_chunk","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"filePath\":\"C:\\\\repo\\\\README.md\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":13,"completion_tokens":5,"total_tokens":18}}`,
				`data: [DONE]`,
			},
			doneInputIndex: 2,
			hasUsage:       true,
			inputTokens:    13,
			outputTokens:   5,
			totalTokens:    18,
		},
		{
			name: "no finish reason",
			in: []string{
				`data: {"id":"resp_no_finish_reason","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`,
				`data: [DONE]`,
			},
			doneInputIndex: 1,
			hasUsage:       false,
		},
		{
			// An OpenAI-compatible streams from a buggy server might never send usage, so response.completed should
			// still wait for [DONE] but omit the usage object entirely.
			name: "no usage chunk",
			in: []string{
				`data: {"id":"resp_no_usage","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_no_usage","type":"function","function":{"name":"read","arguments":""}}]},"finish_reason":null}]}`,
				`data: {"id":"resp_no_usage","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"filePath\":\"C:\\\\repo\\\\README.md\"}"}}]},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			},
			doneInputIndex: 2,
			hasUsage:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			completedCount := 0
			completedInputIndex := -1
			var createdData ojson.Result
			var inProgressData ojson.Result
			var completedData ojson.Result

			// Reuse converter state across input lines to simulate one streaming response.
			var param any

			for i, line := range tt.in {
				// One upstream chunk can emit multiple downstream SSE events.
				for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param) {
					event, data := parseOpenAIResponsesSSEEvent(t, chunk)
					if event == "response.created" {
						createdData = data
						continue
					}
					if event == "response.in_progress" {
						inProgressData = data
						continue
					}
					if event != "response.completed" {
						continue
					}

					completedCount++
					completedInputIndex = i
					completedData = data
					if i < tt.doneInputIndex {
						t.Fatalf("unexpected early response.completed on input index %d", i)
					}
				}
			}

			if completedCount != 1 {
				t.Fatalf("expected exactly 1 response.completed event, got %d", completedCount)
			}
			if completedInputIndex != tt.doneInputIndex {
				t.Fatalf("expected response.completed on terminal [DONE] chunk at input index %d, got %d", tt.doneInputIndex, completedInputIndex)
			}
			if got := createdData.Get("response.model").String(); got != "gpt-5.4" {
				t.Fatalf("response.created models = %q, want gpt-5.4", got)
			}
			if got := inProgressData.Get("response.model").String(); got != "gpt-5.4" {
				t.Fatalf("response.in_progress models = %q, want gpt-5.4", got)
			}

			// Missing upstream usage should stay omitted in the final completed event.
			if !tt.hasUsage {
				if completedData.Get("response.usage").Exists() {
					t.Fatalf("expected response.completed to omit usage when none was provided, got %s", completedData.Get("response.usage").Raw)
				}
				return
			}

			// When usage is present, the final response.completed event must preserve the usage values.
			if got := completedData.Get("response.usage.input_tokens").Int(); got != tt.inputTokens {
				t.Fatalf("unexpected response.usage.input_tokens: got %d want %d", got, tt.inputTokens)
			}
			if got := completedData.Get("response.usage.output_tokens").Int(); got != tt.outputTokens {
				t.Fatalf("unexpected response.usage.output_tokens: got %d want %d", got, tt.outputTokens)
			}
			if got := completedData.Get("response.usage.total_tokens").Int(); got != tt.totalTokens {
				t.Fatalf("unexpected response.usage.total_tokens: got %d want %d", got, tt.totalTokens)
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_FinalizesOpenMessageAtStreamEnd(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"gpt-5.4"}`)
	tests := []struct {
		name  string
		chunk string
	}{
		{
			name:  "missing finish reason",
			chunk: `data: {"id":"resp_missing_finish_reason","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`,
		},
		{
			name:  "null finish reason",
			chunk: `data: {"id":"resp_null_finish_reason","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			var events []string
			var textDone ojson.Result
			var partDone ojson.Result
			var itemDone ojson.Result
			var completed ojson.Result

			for _, line := range []string{tt.chunk, `data: [DONE]`} {
				for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param) {
					event, data := parseOpenAIResponsesSSEEvent(t, chunk)
					events = append(events, event)
					switch event {
					case "response.output_text.done":
						textDone = data
					case "response.content_part.done":
						partDone = data
					case "response.output_item.done":
						itemDone = data
					case "response.completed":
						completed = data
					}
				}
			}

			wantEvents := []string{
				"response.created",
				"response.in_progress",
				"response.output_item.added",
				"response.content_part.added",
				"response.output_text.delta",
				"response.output_text.done",
				"response.content_part.done",
				"response.output_item.done",
				"response.completed",
			}
			if len(events) != len(wantEvents) {
				t.Fatalf("events = %v, want %v", events, wantEvents)
			}
			for i := range wantEvents {
				if events[i] != wantEvents[i] {
					t.Fatalf("event %d = %q, want %q; events = %v", i, events[i], wantEvents[i], events)
				}
			}
			if got := textDone.Get("text").String(); got != "hello" {
				t.Fatalf("output_text.done text = %q, want hello", got)
			}
			if got := partDone.Get("part.text").String(); got != "hello" {
				t.Fatalf("content_part.done text = %q, want hello", got)
			}
			if got := itemDone.Get("item.content.0.text").String(); got != "hello" {
				t.Fatalf("output_item.done text = %q, want hello", got)
			}
			if got := completed.Get("response.status").String(); got != "completed" {
				t.Fatalf("response.completed status = %q, want completed", got)
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_MultipleToolCallsRemainSeparate(t *testing.T) {
	in := []string{
		`data: {"id":"resp_test","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_read","type":"function","function":{"name":"read","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_test","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"filePath\":\"C:\\\\repo\",\"limit\":400,\"offset\":1}"}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_test","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":1,"id":"call_glob","type":"function","function":{"name":"glob","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_test","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":1,"function":{"arguments":"{\"path\":\"C:\\\\repo\",\"pattern\":\"*.{yml,yaml}\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_test","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":"tool_calls"}],"usage":{"completion_tokens":10,"total_tokens":20,"prompt_tokens":10}}`,
		`data: [DONE]`,
	}

	request := []byte(`{"model":"gpt-5.4","tool_choice":"auto","parallel_tool_calls":true}`)

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param)...)
	}

	addedNames := map[string]string{}
	doneArgs := map[string]string{}
	doneNames := map[string]string{}
	outputItems := map[string]ojson.Result{}

	for _, chunk := range out {
		ev, data := parseOpenAIResponsesSSEEvent(t, chunk)
		switch ev {
		case "response.output_item.added":
			if data.Get("item.type").String() != "function_call" {
				continue
			}
			addedNames[data.Get("item.call_id").String()] = data.Get("item.name").String()
		case "response.output_item.done":
			if data.Get("item.type").String() != "function_call" {
				continue
			}
			callID := data.Get("item.call_id").String()
			doneArgs[callID] = data.Get("item.arguments").String()
			doneNames[callID] = data.Get("item.name").String()
		case "response.completed":
			output := data.Get("response.output")
			for _, item := range output.Array() {
				if item.Get("type").String() == "function_call" {
					outputItems[item.Get("call_id").String()] = item
				}
			}
		}
	}

	if len(addedNames) != 2 {
		t.Fatalf("expected 2 function_call added events, got %d", len(addedNames))
	}
	if len(doneArgs) != 2 {
		t.Fatalf("expected 2 function_call done events, got %d", len(doneArgs))
	}

	if addedNames["call_read"] != "read" {
		t.Fatalf("unexpected added name for call_read: %q", addedNames["call_read"])
	}
	if addedNames["call_glob"] != "glob" {
		t.Fatalf("unexpected added name for call_glob: %q", addedNames["call_glob"])
	}

	if !ojson.Valid(doneArgs["call_read"]) {
		t.Fatalf("invalid JSON args for call_read: %q", doneArgs["call_read"])
	}
	if !ojson.Valid(doneArgs["call_glob"]) {
		t.Fatalf("invalid JSON args for call_glob: %q", doneArgs["call_glob"])
	}
	if strings.Contains(doneArgs["call_read"], "}{") {
		t.Fatalf("call_read args were concatenated: %q", doneArgs["call_read"])
	}
	if strings.Contains(doneArgs["call_glob"], "}{") {
		t.Fatalf("call_glob args were concatenated: %q", doneArgs["call_glob"])
	}

	if doneNames["call_read"] != "read" {
		t.Fatalf("unexpected done name for call_read: %q", doneNames["call_read"])
	}
	if doneNames["call_glob"] != "glob" {
		t.Fatalf("unexpected done name for call_glob: %q", doneNames["call_glob"])
	}

	if got := ojson.Get(doneArgs["call_read"], "filePath").String(); got != `C:\repo` {
		t.Fatalf("unexpected filePath for call_read: %q", got)
	}
	if got := ojson.Get(doneArgs["call_glob"], "path").String(); got != `C:\repo` {
		t.Fatalf("unexpected path for call_glob: %q", got)
	}
	if got := ojson.Get(doneArgs["call_glob"], "pattern").String(); got != "*.{yml,yaml}" {
		t.Fatalf("unexpected pattern for call_glob: %q", got)
	}

	if len(outputItems) != 2 {
		t.Fatalf("expected 2 function_call items in response.output, got %d", len(outputItems))
	}
	if outputItems["call_read"].Get("name").String() != "read" {
		t.Fatalf("unexpected response.output name for call_read: %q", outputItems["call_read"].Get("name").String())
	}
	if outputItems["call_glob"].Get("name").String() != "glob" {
		t.Fatalf("unexpected response.output name for call_glob: %q", outputItems["call_glob"].Get("name").String())
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_MultiChoiceToolCallsUseDistinctOutputIndexes(t *testing.T) {
	in := []string{
		`data: {"id":"resp_multi_choice","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_choice0","type":"function","function":{"name":"glob","arguments":""}}]},"finish_reason":null},{"index":1,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_choice1","type":"function","function":{"name":"read","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_multi_choice","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"C:\\\\repo\",\"pattern\":\"*.go\"}"}}]},"finish_reason":null},{"index":1,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"filePath\":\"C:\\\\repo\\\\README.md\",\"limit\":20,\"offset\":1}"}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_multi_choice","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":"tool_calls"},{"index":1,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":"tool_calls"}],"usage":{"completion_tokens":10,"total_tokens":20,"prompt_tokens":10}}`,
		`data: [DONE]`,
	}

	request := []byte(`{"model":"gpt-5.4","tool_choice":"auto","parallel_tool_calls":true}`)

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param)...)
	}

	type fcEvent struct {
		outputIndex int64
		name        string
		arguments   string
	}

	added := map[string]fcEvent{}
	done := map[string]fcEvent{}

	for _, chunk := range out {
		ev, data := parseOpenAIResponsesSSEEvent(t, chunk)
		switch ev {
		case "response.output_item.added":
			if data.Get("item.type").String() != "function_call" {
				continue
			}
			callID := data.Get("item.call_id").String()
			added[callID] = fcEvent{
				outputIndex: data.Get("output_index").Int(),
				name:        data.Get("item.name").String(),
			}
		case "response.output_item.done":
			if data.Get("item.type").String() != "function_call" {
				continue
			}
			callID := data.Get("item.call_id").String()
			done[callID] = fcEvent{
				outputIndex: data.Get("output_index").Int(),
				name:        data.Get("item.name").String(),
				arguments:   data.Get("item.arguments").String(),
			}
		}
	}

	if len(added) != 2 {
		t.Fatalf("expected 2 function_call added events, got %d", len(added))
	}
	if len(done) != 2 {
		t.Fatalf("expected 2 function_call done events, got %d", len(done))
	}

	if added["call_choice0"].name != "glob" {
		t.Fatalf("unexpected added name for call_choice0: %q", added["call_choice0"].name)
	}
	if added["call_choice1"].name != "read" {
		t.Fatalf("unexpected added name for call_choice1: %q", added["call_choice1"].name)
	}
	if added["call_choice0"].outputIndex == added["call_choice1"].outputIndex {
		t.Fatalf("expected distinct output indexes for different choices, both got %d", added["call_choice0"].outputIndex)
	}

	if !ojson.Valid(done["call_choice0"].arguments) {
		t.Fatalf("invalid JSON args for call_choice0: %q", done["call_choice0"].arguments)
	}
	if !ojson.Valid(done["call_choice1"].arguments) {
		t.Fatalf("invalid JSON args for call_choice1: %q", done["call_choice1"].arguments)
	}
	if done["call_choice0"].outputIndex == done["call_choice1"].outputIndex {
		t.Fatalf("expected distinct done output indexes for different choices, both got %d", done["call_choice0"].outputIndex)
	}
	if done["call_choice0"].name != "glob" {
		t.Fatalf("unexpected done name for call_choice0: %q", done["call_choice0"].name)
	}
	if done["call_choice1"].name != "read" {
		t.Fatalf("unexpected done name for call_choice1: %q", done["call_choice1"].name)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_MixedMessageAndToolUseDistinctOutputIndexes(t *testing.T) {
	in := []string{
		`data: {"id":"resp_mixed","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello","reasoning_content":null,"tool_calls":null},"finish_reason":null},{"index":1,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_choice1","type":"function","function":{"name":"read","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_mixed","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":"stop"},{"index":1,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"filePath\":\"C:\\\\repo\\\\README.md\",\"limit\":20,\"offset\":1}"}}]},"finish_reason":"tool_calls"}],"usage":{"completion_tokens":10,"total_tokens":20,"prompt_tokens":10}}`,
		`data: [DONE]`,
	}

	request := []byte(`{"model":"gpt-5.4","tool_choice":"auto","parallel_tool_calls":true}`)

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param)...)
	}

	var messageOutputIndex int64 = -1
	var toolOutputIndex int64 = -1

	for _, chunk := range out {
		ev, data := parseOpenAIResponsesSSEEvent(t, chunk)
		if ev != "response.output_item.added" {
			continue
		}
		switch data.Get("item.type").String() {
		case "message":
			if data.Get("item.id").String() == "msg_resp_mixed_0" {
				messageOutputIndex = data.Get("output_index").Int()
			}
		case "function_call":
			if data.Get("item.call_id").String() == "call_choice1" {
				toolOutputIndex = data.Get("output_index").Int()
			}
		}
	}

	if messageOutputIndex < 0 {
		t.Fatal("did not find message output index")
	}
	if toolOutputIndex < 0 {
		t.Fatal("did not find tool output index")
	}
	if messageOutputIndex == toolOutputIndex {
		t.Fatalf("expected distinct output indexes for message and tool call, both got %d", messageOutputIndex)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_CompletedOmitsTopLevelOutputText(t *testing.T) {
	in := []string{
		`data: {"id":"resp_output_text","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello ","reasoning_content":null,"tool_calls":null},"finish_reason":null}]}`,
		`data: {"id":"resp_output_text","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":"world","reasoning_content":null,"tool_calls":null},"finish_reason":"stop"}],"usage":{"completion_tokens":2,"total_tokens":4,"prompt_tokens":2}}`,
		`data: [DONE]`,
	}

	request := []byte(`{"model":"gpt-5.4"}`)

	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param) {
			ev, data := parseOpenAIResponsesSSEEvent(t, chunk)
			if ev == "response.completed" {
				completed = data
			}
		}
	}

	if !completed.Exists() {
		t.Fatal("expected response.completed event")
	}
	if completed.Get("response.output_text").Exists() {
		t.Fatalf("response.output_text should be omitted to match native Responses output: %s", completed.Get("response.output_text").Raw)
	}
	if got := completed.Get("response.output.0.content.0.text").String(); got != "hello world" {
		t.Fatalf("response.output text = %q, want %q", got, "hello world")
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_ToolCallCompletedOmitsTopLevelOutputText(t *testing.T) {
	in := []string{
		`data: {"id":"resp_tool_output_text","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":"I will call the weather tool.","reasoning_content":null,"tool_calls":null},"finish_reason":null}]}`,
		`data: {"id":"resp_tool_output_text","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_tool_output_text","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"location\":\"北京\",\"unit\":\"celsius\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"completion_tokens":10,"total_tokens":20,"prompt_tokens":10}}`,
		`data: [DONE]`,
	}

	request := []byte(`{"model":"gpt-5.4","tool_choice":"auto","parallel_tool_calls":true}`)

	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param) {
			ev, data := parseOpenAIResponsesSSEEvent(t, chunk)
			if ev == "response.completed" {
				completed = data
			}
		}
	}

	if !completed.Exists() {
		t.Fatal("expected response.completed event")
	}
	if completed.Get("response.output_text").Exists() {
		t.Fatalf("response.output_text should be omitted to match native Responses output: %s", completed.Get("response.output_text").Raw)
	}
	if got := completed.Get("response.output.0.content.0.text").String(); got != "I will call the weather tool." {
		t.Fatalf("response output text = %q, want %q", got, "I will call the weather tool.")
	}
	if got := completed.Get("response.output.1.arguments").String(); !strings.Contains(got, "北京") {
		t.Fatalf("response function call arguments = %q, want Beijing argument", got)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_FunctionCallDoneAndCompletedOutputStayAscending(t *testing.T) {
	in := []string{
		`data: {"id":"resp_order","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_glob","type":"function","function":{"name":"glob","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_order","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"C:\\\\repo\",\"pattern\":\"*.go\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_order","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":1,"id":"call_read","type":"function","function":{"name":"read","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_order","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":1,"function":{"arguments":"{\"filePath\":\"C:\\\\repo\\\\README.md\",\"limit\":20,\"offset\":1}"}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_order","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":"tool_calls"}],"usage":{"completion_tokens":10,"total_tokens":20,"prompt_tokens":10}}`,
		`data: [DONE]`,
	}

	request := []byte(`{"model":"gpt-5.4","tool_choice":"auto","parallel_tool_calls":true}`)

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", request, request, []byte(line), &param)...)
	}

	var doneIndexes []int64
	var completedOrder []string

	for _, chunk := range out {
		ev, data := parseOpenAIResponsesSSEEvent(t, chunk)
		switch ev {
		case "response.output_item.done":
			if data.Get("item.type").String() == "function_call" {
				doneIndexes = append(doneIndexes, data.Get("output_index").Int())
			}
		case "response.completed":
			for _, item := range data.Get("response.output").Array() {
				if item.Get("type").String() == "function_call" {
					completedOrder = append(completedOrder, item.Get("call_id").String())
				}
			}
		}
	}

	if len(doneIndexes) != 2 {
		t.Fatalf("expected 2 function_call done indexes, got %d", len(doneIndexes))
	}
	if doneIndexes[0] >= doneIndexes[1] {
		t.Fatalf("expected ascending done output indexes, got %v", doneIndexes)
	}
	if len(completedOrder) != 2 {
		t.Fatalf("expected 2 function_call items in completed output, got %d", len(completedOrder))
	}
	if completedOrder[0] != "call_glob" || completedOrder[1] != "call_read" {
		t.Fatalf("unexpected completed function_call order: %v", completedOrder)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_OmitsTopLevelOutputText(t *testing.T) {
	request := []byte(`{"model":"gpt-5.4"}`)
	raw := []byte(`{"id":"chatcmpl_output_text","object":"chat.completion","created":1773896263,"model":"model","choices":[{"index":0,"message":{"role":"assistant","content":"ping"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)

	resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "model", request, request, raw, nil)
	data := util.ParseGJSONBytesNoCopy(resp)

	if data.Get("output_text").Exists() {
		t.Fatalf("output_text should be omitted to match native Responses output: %s", resp)
	}
	if got := data.Get("output.0.content.0.text").String(); got != "ping" {
		t.Fatalf("output text = %q, want %q; response=%s", got, "ping", resp)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_RestoresNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"deepseek-v4-flash",
		"tools":[
			{
				"type":"namespace",
				"name":"mcp__test_mcp__",
				"tools":[{"type":"function","name":"add_numbers","parameters":{"type":"object","properties":{}}}]
			}
		]
	}`)
	chunks := []string{
		`data: {"id":"chatcmpl_namespace_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_ns","type":"function","function":{"name":"mcp__test_mcp__add_numbers","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_namespace_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":3,\"b\":5}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}

	var param any
	var added ojson.Result
	var done ojson.Result
	var completed ojson.Result
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", originalRequest, nil, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				if data.Get("item.type").String() == "function_call" {
					added = data
				}
			case "response.output_item.done":
				if data.Get("item.type").String() == "function_call" {
					done = data
				}
			case "response.completed":
				completed = data
			}
		}
	}

	for _, tc := range []struct {
		label string
		got   ojson.Result
	}{
		{"added", added},
		{"done", done},
	} {
		if !tc.got.Exists() {
			t.Fatalf("expected function_call %s event", tc.label)
		}
		if got := tc.got.Get("item.name").String(); got != "add_numbers" {
			t.Fatalf("%s item.name = %q, want add_numbers", tc.label, got)
		}
		if got := tc.got.Get("item.namespace").String(); got != "mcp__test_mcp__" {
			t.Fatalf("%s item.namespace = %q, want mcp__test_mcp__", tc.label, got)
		}
	}
	if !completed.Exists() {
		t.Fatal("expected response.completed event")
	}
	if got := completed.Get("response.output.0.name").String(); got != "add_numbers" {
		t.Fatalf("completed output name = %q, want add_numbers", got)
	}
	if got := completed.Get("response.output.0.namespace").String(); got != "mcp__test_mcp__" {
		t.Fatalf("completed output namespace = %q, want mcp__test_mcp__", got)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_RestoresNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"deepseek-v4-flash",
		"tools":[
			{
				"type":"namespace",
				"name":"mcp__test_mcp__",
				"tools":[{"type":"function","name":"add_numbers","parameters":{"type":"object","properties":{}}}]
			}
		]
	}`)
	raw := []byte(`{"id":"chatcmpl_namespace_nonstream","object":"chat.completion","created":1773896263,"model":"model","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_ns","type":"function","function":{"name":"mcp__test_mcp__add_numbers","arguments":"{\"a\":3,\"b\":5}"}}]},"finish_reason":"tool_calls"}]}`)

	resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "model", originalRequest, nil, raw, nil)
	data := util.ParseGJSONBytesNoCopy(resp)

	if got := data.Get("output.0.name").String(); got != "add_numbers" {
		t.Fatalf("non-stream output name = %q, want add_numbers; response=%s", got, resp)
	}
	if got := data.Get("output.0.namespace").String(); got != "mcp__test_mcp__" {
		t.Fatalf("non-stream output namespace = %q, want mcp__test_mcp__; response=%s", got, resp)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_RestoresCappedNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"deepseek-v4-flash",
		"tools":[
			{
				"type":"namespace",
				"name":"mcp__codex_apps__codex_document_control",
				"tools":[{"type":"function","name":"_execute_document_command","parameters":{"type":"object"}}]
			}
		]
	}`)
	// The 66-char flattened name is capped to 64 chars.
	chatName := capResponsesChatToolName("mcp__codex_apps__codex_document_control___execute_document_command")
	chunks := []string{
		`data: {"id":"chatcmpl_capped_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_capped","type":"function","function":{"name":"` + chatName + `","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_capped_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"cmd\":\"run\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}

	var param any
	var added ojson.Result
	var done ojson.Result
	var completed ojson.Result
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", originalRequest, nil, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				if data.Get("item.type").String() == "function_call" {
					added = data
				}
			case "response.output_item.done":
				if data.Get("item.type").String() == "function_call" {
					done = data
				}
			case "response.completed":
				completed = data
			}
		}
	}

	for _, tc := range []struct {
		label string
		got   ojson.Result
	}{
		{"added", added},
		{"done", done},
	} {
		if !tc.got.Exists() {
			t.Fatalf("expected function_call %s event", tc.label)
		}
		if got := tc.got.Get("item.name").String(); got != "_execute_document_command" {
			t.Fatalf("%s item.name = %q, want _execute_document_command", tc.label, got)
		}
		if got := tc.got.Get("item.namespace").String(); got != "mcp__codex_apps__codex_document_control" {
			t.Fatalf("%s item.namespace = %q, want mcp__codex_apps__codex_document_control", tc.label, got)
		}
	}
	if !completed.Exists() {
		t.Fatal("expected response.completed event")
	}
	if got := completed.Get("response.output.0.name").String(); got != "_execute_document_command" {
		t.Fatalf("completed output name = %q, want _execute_document_command", got)
	}
	if got := completed.Get("response.output.0.namespace").String(); got != "mcp__codex_apps__codex_document_control" {
		t.Fatalf("completed output namespace = %q, want mcp__codex_apps__codex_document_control", got)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_RestoresCappedNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"deepseek-v4-flash",
		"tools":[
			{
				"type":"namespace",
				"name":"mcp__codex_apps__codex_document_control",
				"tools":[{"type":"function","name":"_execute_document_command","parameters":{"type":"object"}}]
			}
		]
	}`)
	chatName := capResponsesChatToolName("mcp__codex_apps__codex_document_control___execute_document_command")
	raw := []byte(`{"id":"chatcmpl_capped_nonstream","object":"chat.completion","created":1773896263,"model":"model","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_capped","type":"function","function":{"name":"` + chatName + `","arguments":"{\"cmd\":\"run\"}"}}]},"finish_reason":"tool_calls"}]}`)

	resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "model", originalRequest, nil, raw, nil)
	data := util.ParseGJSONBytesNoCopy(resp)

	if got := data.Get("output.0.name").String(); got != "_execute_document_command" {
		t.Fatalf("non-stream output name = %q, want _execute_document_command; response=%s", got, resp)
	}
	if got := data.Get("output.0.namespace").String(); got != "mcp__codex_apps__codex_document_control" {
		t.Fatalf("non-stream output namespace = %q, want mcp__codex_apps__codex_document_control; response=%s", got, resp)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_CustomToolNameArrivesLate(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gpt-5.4",
		"tools":[{"type":"custom","name":"exec"}]
	}`)
	chunks := []string{
		`data: {"id":"chatcmpl_custom_late_name","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_exec","type":"function","function":{"arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_custom_late_name","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"exec","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_custom_late_name","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"input\":\"pwd\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}

	var param any
	var added ojson.Result
	var inputDone ojson.Result
	var itemDone ojson.Result
	var completed ojson.Result
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", originalRequest, nil, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				if data.Get("item.call_id").String() == "call_exec" {
					added = data
				}
			case "response.custom_tool_call_input.done":
				inputDone = data
			case "response.output_item.done":
				if data.Get("item.call_id").String() == "call_exec" {
					itemDone = data
				}
			case "response.completed":
				completed = data
			case "response.function_call_arguments.delta", "response.function_call_arguments.done":
				t.Fatalf("unexpected function call event %q: %s", event, chunk)
			}
		}
	}

	for _, tc := range []struct {
		label string
		got   ojson.Result
		path  string
	}{
		{"added", added, "item"},
		{"done", itemDone, "item"},
		{"completed", completed, "response.output.0"},
	} {
		if !tc.got.Exists() {
			t.Fatalf("expected %s event", tc.label)
		}
		if got := tc.got.Get(tc.path + ".type").String(); got != "custom_tool_call" {
			t.Fatalf("%s type = %q, want custom_tool_call", tc.label, got)
		}
		if got := tc.got.Get(tc.path + ".id").String(); got != "ctc_call_exec" {
			t.Fatalf("%s id = %q, want ctc_call_exec", tc.label, got)
		}
		if got := tc.got.Get(tc.path + ".name").String(); got != "exec" {
			t.Fatalf("%s name = %q, want exec", tc.label, got)
		}
	}
	if got := inputDone.Get("item_id").String(); got != "ctc_call_exec" {
		t.Fatalf("custom input done item_id = %q, want ctc_call_exec", got)
	}
	if got := inputDone.Get("input").String(); got != "pwd" {
		t.Fatalf("custom input done input = %q, want pwd", got)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_CustomToolNameAndIDAreMissing(t *testing.T) {
	originalRequest := []byte(`{"model":"gpt-5.4","tools":[{"type":"custom","name":"exec"}]}`)
	chunks := []string{
		`data: {"id":"chatcmpl_custom_missing_fields","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"arguments":"{\"input\":\"pwd\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}

	var param any
	var added ojson.Result
	var done ojson.Result
	var completed ojson.Result
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", originalRequest, nil, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				added = data
			case "response.output_item.done":
				done = data
			case "response.completed":
				completed = data
			}
		}
	}

	wantCallID := "call_chatcmpl_custom_missing_fields_0_0"
	for _, tc := range []struct {
		label string
		got   ojson.Result
		path  string
	}{
		{"added", added, "item"},
		{"done", done, "item"},
		{"completed", completed, "response.output.0"},
	} {
		if got := tc.got.Get(tc.path + ".type").String(); got != "custom_tool_call" {
			t.Fatalf("%s type = %q, want custom_tool_call", tc.label, got)
		}
		if got := tc.got.Get(tc.path + ".id").String(); got != "ctc_"+wantCallID {
			t.Fatalf("%s id = %q, want %q", tc.label, got, "ctc_"+wantCallID)
		}
		if got := tc.got.Get(tc.path + ".call_id").String(); got != wantCallID {
			t.Fatalf("%s call_id = %q, want %q", tc.label, got, wantCallID)
		}
		if got := tc.got.Get(tc.path + ".name").String(); got != "exec" {
			t.Fatalf("%s name = %q, want exec", tc.label, got)
		}
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_ToolCallIDMayArriveLateOrBeMissing(t *testing.T) {
	tests := []struct {
		name       string
		chunks     []string
		wantCallID string
	}{
		{
			name: "late id",
			chunks: []string{
				`data: {"id":"chatcmpl_late_id","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"read","arguments":"{\"file"}}]},"finish_reason":null}]}`,
				`data: {"id":"chatcmpl_late_id","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_late","function":{"arguments":"Path\":\"README.md\"}"}}]},"finish_reason":"tool_calls"}]}`,
			},
			wantCallID: "call_late",
		},
		{
			name: "missing id",
			chunks: []string{
				`data: {"id":"chatcmpl_missing_id","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"read","arguments":"{\"filePath\":\"README.md\"}"}}]},"finish_reason":"tool_calls"}]}`,
			},
			wantCallID: "call_chatcmpl_missing_id_0_0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			var events []string
			var added ojson.Result
			var argsDelta ojson.Result
			var argsDone ojson.Result
			var itemDone ojson.Result
			for _, line := range append(tt.chunks, `data: [DONE]`) {
				for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", nil, nil, []byte(line), &param) {
					event, data := parseOpenAIResponsesSSEEvent(t, chunk)
					events = append(events, event)
					switch event {
					case "response.output_item.added":
						added = data
					case "response.function_call_arguments.delta":
						argsDelta = data
					case "response.function_call_arguments.done":
						argsDone = data
					case "response.output_item.done":
						itemDone = data
					}
				}
			}

			wantItemID := "fc_" + tt.wantCallID
			if got := added.Get("item.id").String(); got != wantItemID {
				t.Fatalf("added item id = %q, want %q; events=%v", got, wantItemID, events)
			}
			if got := added.Get("item.call_id").String(); got != tt.wantCallID {
				t.Fatalf("added call id = %q, want %q", got, tt.wantCallID)
			}
			if got := argsDelta.Get("item_id").String(); got != wantItemID {
				t.Fatalf("arguments delta item id = %q, want %q", got, wantItemID)
			}
			if got := argsDelta.Get("delta").String(); got != `{"filePath":"README.md"}` {
				t.Fatalf("arguments delta = %q, want full buffered arguments", got)
			}
			if got := argsDone.Get("item_id").String(); got != wantItemID {
				t.Fatalf("arguments done item id = %q, want %q", got, wantItemID)
			}
			if got := itemDone.Get("item.id").String(); got != wantItemID {
				t.Fatalf("item done id = %q, want %q", got, wantItemID)
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_RestoresAdditionalNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gpt-5.4",
		"input":[{
			"type":"additional_tools",
			"tools":[{
				"type":"namespace",
				"name":"collaboration",
				"tools":[{"type":"function","name":"send_message","parameters":{"type":"object","properties":{}}}]
			}]
		}]
	}`)
	chunks := []string{
		`data: {"id":"chatcmpl_additional_namespace_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_send","type":"function","function":{"name":"collaboration__send_message","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_additional_namespace_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"target\":\"worker\",\"message\":\"ping\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}

	var param any
	var added ojson.Result
	var done ojson.Result
	var completed ojson.Result
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", originalRequest, nil, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				added = data
			case "response.output_item.done":
				done = data
			case "response.completed":
				completed = data
			}
		}
	}

	for _, tc := range []struct {
		label string
		got   ojson.Result
		path  string
	}{
		{"added", added, "item"},
		{"done", done, "item"},
		{"completed", completed, "response.output.0"},
	} {
		if got := tc.got.Get(tc.path + ".name").String(); got != "send_message" {
			t.Fatalf("%s name = %q, want send_message", tc.label, got)
		}
		if got := tc.got.Get(tc.path + ".namespace").String(); got != "collaboration" {
			t.Fatalf("%s namespace = %q, want collaboration", tc.label, got)
		}
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_RestoresAdditionalNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gpt-5.4",
		"input":[{
			"type":"additional_tools",
			"tools":[{
				"type":"namespace",
				"name":"collaboration",
				"tools":[{"type":"function","name":"send_message","parameters":{"type":"object","properties":{}}}]
			}]
		}]
	}`)
	raw := []byte(`{"id":"chatcmpl_additional_namespace_nonstream","object":"chat.completion","created":1773896263,"model":"model","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_send","type":"function","function":{"name":"collaboration__send_message","arguments":"{\"target\":\"worker\",\"message\":\"ping\"}"}}]},"finish_reason":"tool_calls"}]}`)

	resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "model", originalRequest, nil, raw, nil)
	data := util.ParseGJSONBytesNoCopy(resp)
	if got := data.Get("output.0.name").String(); got != "send_message" {
		t.Fatalf("non-stream output name = %q, want send_message; response=%s", got, resp)
	}
	if got := data.Get("output.0.namespace").String(); got != "collaboration" {
		t.Fatalf("non-stream output namespace = %q, want collaboration; response=%s", got, resp)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_RestoresAdditionalNamespaceCustomToolCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gpt-5.4",
		"input":[{
			"type":"additional_tools",
			"tools":[{
				"type":"namespace",
				"name":"functions",
				"tools":[{"type":"custom","name":"exec"}]
			}]
		}]
	}`)
	chunks := []string{
		`data: {"id":"chatcmpl_additional_namespace_custom_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_exec","type":"function","function":{"name":"functions__exec","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_additional_namespace_custom_stream","object":"chat.completion.chunk","created":1773896263,"model":"model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"input\":\"pwd\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}

	var param any
	var added ojson.Result
	var inputDone ojson.Result
	var done ojson.Result
	var completed ojson.Result
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "model", originalRequest, nil, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				added = data
			case "response.custom_tool_call_input.done":
				inputDone = data
			case "response.output_item.done":
				done = data
			case "response.completed":
				completed = data
			case "response.function_call_arguments.delta", "response.function_call_arguments.done":
				t.Fatalf("unexpected function call event %q: %s", event, chunk)
			}
		}
	}

	for _, tc := range []struct {
		label string
		got   ojson.Result
		path  string
	}{
		{"added", added, "item"},
		{"done", done, "item"},
		{"completed", completed, "response.output.0"},
	} {
		if !tc.got.Exists() {
			t.Fatalf("expected %s event", tc.label)
		}
		if got := tc.got.Get(tc.path + ".type").String(); got != "custom_tool_call" {
			t.Fatalf("%s type = %q, want custom_tool_call", tc.label, got)
		}
		if got := tc.got.Get(tc.path + ".name").String(); got != "exec" {
			t.Fatalf("%s name = %q, want exec", tc.label, got)
		}
		if got := tc.got.Get(tc.path + ".namespace").String(); got != "functions" {
			t.Fatalf("%s namespace = %q, want functions", tc.label, got)
		}
	}
	if got := inputDone.Get("input").String(); got != "pwd" {
		t.Fatalf("custom input = %q, want pwd", got)
	}
	if got := done.Get("item.input").String(); got != "pwd" {
		t.Fatalf("done input = %q, want pwd", got)
	}
	if got := completed.Get("response.output.0.input").String(); got != "pwd" {
		t.Fatalf("completed input = %q, want pwd", got)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_RestoresAdditionalNamespaceCustomToolCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gpt-5.4",
		"input":[{
			"type":"additional_tools",
			"tools":[{
				"type":"namespace",
				"name":"functions",
				"tools":[{"type":"custom","name":"exec"}]
			}]
		}]
	}`)
	raw := []byte(`{"id":"chatcmpl_additional_namespace_custom_nonstream","object":"chat.completion","created":1773896263,"model":"model","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_exec","type":"function","function":{"name":"functions__exec","arguments":"{\"input\":\"pwd\"}"}}]},"finish_reason":"tool_calls"}]}`)

	resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "model", originalRequest, nil, raw, nil)
	data := util.ParseGJSONBytesNoCopy(resp)
	if got := data.Get("output.0.type").String(); got != "custom_tool_call" {
		t.Fatalf("output type = %q, want custom_tool_call; response=%s", got, resp)
	}
	if got := data.Get("output.0.name").String(); got != "exec" {
		t.Fatalf("output name = %q, want exec; response=%s", got, resp)
	}
	if got := data.Get("output.0.namespace").String(); got != "functions" {
		t.Fatalf("output namespace = %q, want functions; response=%s", got, resp)
	}
	if got := data.Get("output.0.input").String(); got != "pwd" {
		t.Fatalf("output input = %q, want pwd; response=%s", got, resp)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_DoesNotCompleteReasoningOnlyStream(t *testing.T) {
	request := []byte(`{"model":"deepseek-v4-flash"}`)
	chunks := []string{
		`data: {"id":"resp_reasoning_only","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"still thinking"},"finish_reason":null}]}`,
		`data: [DONE]`,
	}

	var param any
	reasoningSeen := false
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "deepseek-v4-flash", request, request, []byte(line), &param) {
			event, _ := parseOpenAIResponsesSSEEvent(t, chunk)
			if event == "response.reasoning_summary_text.delta" {
				reasoningSeen = true
			}
			if event == "response.completed" {
				t.Fatalf("reasoning-only stream was finalized as response.completed: %s", chunk)
			}
		}
	}
	if !reasoningSeen {
		t.Fatal("test stream did not exercise reasoning output")
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_IncompleteToolStreamDoesNotFinalizeAsCompleted(t *testing.T) {
	request := []byte(`{"model":"gpt-5.6-terra"}`)

	tests := []struct {
		name   string
		chunks []string
	}{
		{
			name: "zero argument bytes without finish reason",
			chunks: []string{
				`data: {"id":"resp_interrupted_tool","object":"chat.completion.chunk","created":1773896263,"model":"gpt-5.6-terra","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_patch","type":"function","function":{"name":"apply_patch","arguments":""}}]},"finish_reason":null}]}`,
				`data: [DONE]`,
			},
		},
		{
			name: "partial json arguments without finish reason",
			chunks: []string{
				`data: {"id":"resp_interrupted_partial","object":"chat.completion.chunk","created":1773896263,"model":"gpt-5.6-terra","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_patch","type":"function","function":{"name":"apply_patch","arguments":"{\"filePath\":\"foo"}}]},"finish_reason":null}]}`,
				`data: [DONE]`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			for _, line := range tt.chunks {
				for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "gpt-5.6-terra", request, request, []byte(line), &param) {
					event, data := parseOpenAIResponsesSSEEvent(t, chunk)
					if event == "response.completed" {
						t.Fatalf("incomplete tool stream was finalized as response.completed: %s", chunk)
					}
					if event == "response.output_item.done" {
						t.Fatalf("incomplete tool stream emitted output_item.done: %s", chunk)
					}
					if event == "response.function_call_arguments.done" {
						t.Fatalf("incomplete tool stream emitted function_call_arguments.done: %s", chunk)
					}
					_ = data
				}
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_FinishReasonLengthEmitsIncomplete(t *testing.T) {
	request := []byte(`{"model":"gpt-5.6-luna"}`)
	chunks := []string{
		`data: {"id":"resp_length_tool","object":"chat.completion.chunk","created":1773896263,"model":"gpt-5.6-luna","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_patch","type":"function","function":{"name":"apply_patch","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_length_tool","object":"chat.completion.chunk","created":1773896263,"model":"gpt-5.6-luna","choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		`data: [DONE]`,
	}

	var param any
	var incompleteSeen bool
	var itemDoneSeen bool
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "gpt-5.6-luna", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			if event == "response.completed" {
				t.Fatalf("stream with finish_reason=length was finalized as response.completed: %s", chunk)
			}
			if event == "response.output_item.done" {
				itemDoneSeen = true
				if got := data.Get("item.status").String(); got != "incomplete" {
					t.Fatalf("item.status = %q, want incomplete", got)
				}
				if got := data.Get("item.arguments").String(); got == "{}" {
					t.Fatalf("item.arguments synthesized empty object {}, want raw args or empty string")
				}
			}
			if event == "response.incomplete" {
				incompleteSeen = true
				if got := data.Get("response.status").String(); got != "incomplete" {
					t.Fatalf("response.status = %q, want incomplete", got)
				}
				if got := data.Get("response.incomplete_details.reason").String(); got != "max_output_tokens" {
					t.Fatalf("response.incomplete_details.reason = %q, want max_output_tokens", got)
				}
				if got := data.Get("response.output.0.status").String(); got != "incomplete" {
					t.Fatalf("response.output.0.status = %q, want incomplete", got)
				}
			}
		}
	}
	if !itemDoneSeen {
		t.Fatal("expected response.output_item.done event for finish_reason=length")
	}
	if !incompleteSeen {
		t.Fatal("expected response.incomplete event for finish_reason=length")
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_FinishReasonContentFilterEmitsIncomplete(t *testing.T) {
	request := []byte(`{"model":"gpt-5.6-luna"}`)
	chunks := []string{
		`data: {"id":"resp_filter_tool","object":"chat.completion.chunk","created":1773896263,"model":"gpt-5.6-luna","choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_patch","type":"function","function":{"name":"apply_patch","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"id":"resp_filter_tool","object":"chat.completion.chunk","created":1773896263,"model":"gpt-5.6-luna","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		`data: [DONE]`,
	}

	var param any
	var incompleteSeen bool
	var itemDoneSeen bool
	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "gpt-5.6-luna", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			if event == "response.completed" {
				t.Fatalf("stream with finish_reason=content_filter was finalized as response.completed: %s", chunk)
			}
			if event == "response.output_item.done" {
				itemDoneSeen = true
				if got := data.Get("item.status").String(); got != "incomplete" {
					t.Fatalf("item.status = %q, want incomplete", got)
				}
			}
			if event == "response.incomplete" {
				incompleteSeen = true
				if got := data.Get("response.status").String(); got != "incomplete" {
					t.Fatalf("response.status = %q, want incomplete", got)
				}
				if got := data.Get("response.incomplete_details.reason").String(); got != "content_filter" {
					t.Fatalf("response.incomplete_details.reason = %q, want content_filter", got)
				}
			}
		}
	}
	if !itemDoneSeen {
		t.Fatal("expected response.output_item.done event for finish_reason=content_filter")
	}
	if !incompleteSeen {
		t.Fatal("expected response.incomplete event for finish_reason=content_filter")
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_FinishReasonLength(t *testing.T) {
	raw := []byte(`{"id":"chatcmpl_len","object":"chat.completion","created":1773896263,"model":"gpt-5.6","choices":[{"index":0,"message":{"role":"assistant","content":"truncated text"},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	out := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "gpt-5.6", nil, nil, raw, nil)
	data := util.ParseGJSONBytesNoCopy(out)
	if got := data.Get("status").String(); got != "incomplete" {
		t.Fatalf("status = %q, want incomplete; out=%s", got, out)
	}
	if got := data.Get("incomplete_details.reason").String(); got != "max_output_tokens" {
		t.Fatalf("incomplete_details.reason = %q, want max_output_tokens; out=%s", got, out)
	}
	if got := data.Get("output.0.status").String(); got != "incomplete" {
		t.Fatalf("output.0.status = %q, want incomplete; out=%s", got, out)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_FinishReasonContentFilter(t *testing.T) {
	raw := []byte(`{"id":"chatcmpl_filter","object":"chat.completion","created":1773896263,"model":"gpt-5.6","choices":[{"index":0,"message":{"role":"assistant","content":"blocked text"},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	out := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "gpt-5.6", nil, nil, raw, nil)
	data := util.ParseGJSONBytesNoCopy(out)
	if got := data.Get("status").String(); got != "incomplete" {
		t.Fatalf("status = %q, want incomplete; out=%s", got, out)
	}
	if got := data.Get("incomplete_details.reason").String(); got != "content_filter" {
		t.Fatalf("incomplete_details.reason = %q, want content_filter; out=%s", got, out)
	}
	if got := data.Get("output.0.status").String(); got != "incomplete" {
		t.Fatalf("output.0.status = %q, want incomplete; out=%s", got, out)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_ReasoningFallback(t *testing.T) {
	tests := []struct {
		name          string
		rawJSON       string
		requestJSON   string
		wantReasoning bool
		wantText      string
	}{
		{
			name:          "reasoning_content field present",
			rawJSON:       `{"id":"chatcmpl_rc","object":"chat.completion","created":1773896263,"model":"o3-mini","choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning_content":"thought from reasoning_content"},"finish_reason":"stop"}]}`,
			wantReasoning: true,
			wantText:      "thought from reasoning_content",
		},
		{
			name:          "reasoning fallback field present",
			rawJSON:       `{"id":"chatcmpl_r","object":"chat.completion","created":1773896263,"model":"o3-mini","choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning":"thought from reasoning"},"finish_reason":"stop"}]}`,
			wantReasoning: true,
			wantText:      "thought from reasoning",
		},
		{
			name:          "both reasoning_content and reasoning present (reasoning_content priority)",
			rawJSON:       `{"id":"chatcmpl_both","object":"chat.completion","created":1773896263,"model":"o3-mini","choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning_content":"priority thought","reasoning":"ignored thought"},"finish_reason":"stop"}]}`,
			wantReasoning: true,
			wantText:      "priority thought",
		},
		{
			name:          "empty reasoning_content falls back to reasoning",
			rawJSON:       `{"id":"chatcmpl_empty_rc","object":"chat.completion","created":1773896263,"model":"o3-mini","choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning_content":"","reasoning":"fallback thought"},"finish_reason":"stop"}]}`,
			wantReasoning: true,
			wantText:      "fallback thought",
		},
		{
			name:          "neither field present without request reasoning",
			rawJSON:       `{"id":"chatcmpl_none","object":"chat.completion","created":1773896263,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`,
			wantReasoning: false,
		},
		{
			name:          "neither field present with request reasoning produces empty summary",
			rawJSON:       `{"id":"chatcmpl_req_only","object":"chat.completion","created":1773896263,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`,
			requestJSON:   `{"model":"gpt-4o","reasoning":{"effort":"medium"}}`,
			wantReasoning: true,
			wantText:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reqBytes []byte
			if tt.requestJSON != "" {
				reqBytes = []byte(tt.requestJSON)
			}
			out := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "o3-mini", reqBytes, reqBytes, []byte(tt.rawJSON), nil)
			data := util.ParseGJSONBytesNoCopy(out)

			var reasoningItem ojson.Result
			found := false
			data.Get("output").ForEach(func(_, item ojson.Result) bool {
				if item.Get("type").String() == "reasoning" {
					found = true
					reasoningItem = item
					return false
				}
				return true
			})

			if tt.wantReasoning != found {
				t.Fatalf("reasoning found = %v, want %v; out=%s", found, tt.wantReasoning, out)
			}

			if tt.wantReasoning {
				if tt.wantText != "" {
					gotText := reasoningItem.Get("summary.0.text").String()
					if gotText != tt.wantText {
						t.Fatalf("summary.0.text = %q, want %q; out=%s", gotText, tt.wantText, out)
					}
					gotType := reasoningItem.Get("summary.0.type").String()
					if gotType != "summary_text" {
						t.Fatalf("summary.0.type = %q, want summary_text; out=%s", gotType, out)
					}
				} else {
					if len(reasoningItem.Get("summary").Array()) != 0 {
						t.Fatalf("summary = %s, want empty array; out=%s", reasoningItem.Get("summary").Raw, out)
					}
				}
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_EmptyToolCallsArrayDoesNotTerminateItems(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"codebuddy-hy4"}`)
	chunks := []string{
		`data: {"id":"chatcmpl_empty_tc","object":"chat.completion.chunk","created":1773896263,"model":"codebuddy-hy4","choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning_content":"Thinking part 1, ","function_call":null,"refusal":"","tool_calls":[]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_empty_tc","object":"chat.completion.chunk","created":1773896263,"model":"codebuddy-hy4","choices":[{"index":0,"delta":{"content":"","reasoning_content":"thinking part 2.","function_call":null,"refusal":"","tool_calls":[]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_empty_tc","object":"chat.completion.chunk","created":1773896263,"model":"codebuddy-hy4","choices":[{"index":0,"delta":{"content":"Hello ","reasoning_content":"","function_call":null,"refusal":"","tool_calls":[]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_empty_tc","object":"chat.completion.chunk","created":1773896263,"model":"codebuddy-hy4","choices":[{"index":0,"delta":{"content":"world!","reasoning_content":"","function_call":null,"refusal":"","tool_calls":[]},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}

	var param any
	var reasoningAddedCount, reasoningDoneCount int
	var messageAddedCount, messageDoneCount int
	var completedCount int
	var lastReasoningSummaryText string
	var lastMessageContentText string
	var completedData ojson.Result

	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "codebuddy-hy4", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				itemType := data.Get("item.type").String()
				if itemType == "reasoning" {
					reasoningAddedCount++
				} else if itemType == "message" {
					messageAddedCount++
				}
			case "response.output_item.done":
				itemType := data.Get("item.type").String()
				if itemType == "reasoning" {
					reasoningDoneCount++
					lastReasoningSummaryText = data.Get("item.summary.0.text").String()
				} else if itemType == "message" {
					messageDoneCount++
					lastMessageContentText = data.Get("item.content.0.text").String()
				}
			case "response.completed":
				completedCount++
				completedData = data
			}
		}
	}

	if reasoningAddedCount != 1 {
		t.Fatalf("expected exactly 1 reasoning output_item.added, got %d", reasoningAddedCount)
	}
	if reasoningDoneCount != 1 {
		t.Fatalf("expected exactly 1 reasoning output_item.done, got %d", reasoningDoneCount)
	}
	if lastReasoningSummaryText != "Thinking part 1, thinking part 2." {
		t.Fatalf("unexpected reasoning summary text: got %q, want %q", lastReasoningSummaryText, "Thinking part 1, thinking part 2.")
	}
	if messageAddedCount != 1 {
		t.Fatalf("expected exactly 1 message output_item.added, got %d", messageAddedCount)
	}
	if messageDoneCount != 1 {
		t.Fatalf("expected exactly 1 message output_item.done, got %d", messageDoneCount)
	}
	if lastMessageContentText != "Hello world!" {
		t.Fatalf("unexpected message content text: got %q, want %q", lastMessageContentText, "Hello world!")
	}
	if completedCount != 1 {
		t.Fatalf("expected exactly 1 response.completed, got %d", completedCount)
	}
	if got := completedData.Get("response.output.0.summary.0.text").String(); got != "Thinking part 1, thinking part 2." {
		t.Fatalf("unexpected completed response reasoning summary: got %q, want %q", got, "Thinking part 1, thinking part 2.")
	}
	if got := completedData.Get("response.output.1.content.0.text").String(); got != "Hello world!" {
		t.Fatalf("unexpected completed response message text: got %q, want %q", got, "Hello world!")
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_ChunkWithContentAndReasoningContent(t *testing.T) {
	request := []byte(`{"model":"deepseek-v4-flash"}`)
	chunks := []string{
		`data: {"id":"chatcmpl_ds","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Thinking part 1,"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_ds","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"content":"Bien","reasoning_content":" Just professional."},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_ds","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"content":" continues here."},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}

	var param any
	var reasoningAddedCount, reasoningDoneCount int
	var messageAddedCount, messageDoneCount int
	var completedCount int
	var lastReasoningSummaryText string
	var lastMessageContentText string
	var eventOrder []string
	var completedData ojson.Result
	var addedItemIDs []string

	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "deepseek-v4-flash", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				itemType := data.Get("item.type").String()
				itemID := data.Get("item.id").String()
				addedItemIDs = append(addedItemIDs, itemID)
				eventOrder = append(eventOrder, fmt.Sprintf("added:%s:%d", itemType, data.Get("output_index").Int()))
				if itemType == "reasoning" {
					reasoningAddedCount++
				} else if itemType == "message" {
					messageAddedCount++
				}
			case "response.output_item.done":
				itemType := data.Get("item.type").String()
				eventOrder = append(eventOrder, fmt.Sprintf("done:%s:%d", itemType, data.Get("output_index").Int()))
				if itemType == "reasoning" {
					reasoningDoneCount++
					lastReasoningSummaryText = data.Get("item.summary.0.text").String()
				} else if itemType == "message" {
					messageDoneCount++
					lastMessageContentText = data.Get("item.content.0.text").String()
				}
			case "response.completed":
				completedCount++
				completedData = data
			}
		}
	}

	if reasoningAddedCount != 1 {
		t.Fatalf("expected exactly 1 reasoning output_item.added, got %d (events: %v)", reasoningAddedCount, eventOrder)
	}
	if reasoningDoneCount != 1 {
		t.Fatalf("expected exactly 1 reasoning output_item.done, got %d (events: %v)", reasoningDoneCount, eventOrder)
	}
	if lastReasoningSummaryText != "Thinking part 1, Just professional." {
		t.Fatalf("unexpected reasoning summary text: got %q, want %q", lastReasoningSummaryText, "Thinking part 1, Just professional.")
	}
	if messageAddedCount != 1 {
		t.Fatalf("expected exactly 1 message output_item.added, got %d (events: %v)", messageAddedCount, eventOrder)
	}
	if messageDoneCount != 1 {
		t.Fatalf("expected exactly 1 message output_item.done, got %d", messageDoneCount)
	}
	if lastMessageContentText != "Bien continues here." {
		t.Fatalf("unexpected message content text: got %q, want %q", lastMessageContentText, "Bien continues here.")
	}
	if completedCount != 1 {
		t.Fatalf("expected exactly 1 response.completed, got %d", completedCount)
	}

	// Verify strict event ordering: reasoning completes before message starts
	wantOrder := []string{
		"added:reasoning:0",
		"done:reasoning:0",
		"added:message:1",
		"done:message:1",
	}
	if len(eventOrder) != len(wantOrder) {
		t.Fatalf("unexpected event order length: got %v, want %v", eventOrder, wantOrder)
	}
	for i, want := range wantOrder {
		if eventOrder[i] != want {
			t.Fatalf("eventOrder[%d] = %q, want %q; full sequence: %v", i, eventOrder[i], want, eventOrder)
		}
	}

	// Verify item IDs are unique
	if len(addedItemIDs) != 2 || addedItemIDs[0] == addedItemIDs[1] {
		t.Fatalf("expected 2 distinct item IDs, got %v", addedItemIDs)
	}

	// Verify completed response contains both outputs in ascending order
	if got := completedData.Get("response.output.0.summary.0.text").String(); got != "Thinking part 1, Just professional." {
		t.Fatalf("unexpected completed reasoning: got %q", got)
	}
	if got := completedData.Get("response.output.1.content.0.text").String(); got != "Bien continues here." {
		t.Fatalf("unexpected completed message: got %q", got)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_SingleChunkWithBothContentAndReasoningContent(t *testing.T) {
	request := []byte(`{"model":"deepseek-v4-flash"}`)
	chunks := []string{
		`data: {"id":"chatcmpl_single","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"content":"Answer","reasoning_content":"Thought"},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}

	var param any
	var eventOrder []string
	var completedData ojson.Result

	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "deepseek-v4-flash", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				eventOrder = append(eventOrder, fmt.Sprintf("added:%s:%d", data.Get("item.type").String(), data.Get("output_index").Int()))
			case "response.output_item.done":
				eventOrder = append(eventOrder, fmt.Sprintf("done:%s:%d", data.Get("item.type").String(), data.Get("output_index").Int()))
			case "response.completed":
				completedData = data
			}
		}
	}

	wantOrder := []string{
		"added:reasoning:0",
		"done:reasoning:0",
		"added:message:1",
		"done:message:1",
	}
	if len(eventOrder) != len(wantOrder) {
		t.Fatalf("unexpected event order length: got %v, want %v", eventOrder, wantOrder)
	}
	for i, want := range wantOrder {
		if eventOrder[i] != want {
			t.Fatalf("eventOrder[%d] = %q, want %q; full sequence: %v", i, eventOrder[i], want, eventOrder)
		}
	}
	if got := completedData.Get("response.output.0.summary.0.text").String(); got != "Thought" {
		t.Fatalf("unexpected completed reasoning: got %q", got)
	}
	if got := completedData.Get("response.output.1.content.0.text").String(); got != "Answer" {
		t.Fatalf("unexpected completed message: got %q", got)
	}
}

func applyPatchChatStart(index int, id, name string) []byte {
	return []byte(fmt.Sprintf(`data: {"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":%q,"type":"function","function":{"name":%q,"arguments":""}}]}}]}`, index, id, name))
}
func applyPatchChatFragment(index int, fragment string) []byte {
	return []byte(fmt.Sprintf(`data: {"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"arguments":%q}}]}}]}`, index, fragment))
}
func applyPatchChatEnd() [][]byte {
	return [][]byte{[]byte(`data: {"id":"r1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`), []byte(`data: [DONE]`)}
}
func applyPatchChatEvents(t *testing.T, chunks [][]byte) []ojson.Result {
	t.Helper()
	var events []ojson.Result
	for _, chunk := range chunks {
		_, data := parseOpenAIResponsesSSEEvent(t, chunk)
		events = append(events, data)
	}
	return events
}

const applyPatchChatRequest = `{"tools":[{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}}]}`

func TestApplyPatchChatPreviewBeforeDone(t *testing.T) {
	request := []byte(applyPatchChatRequest)
	var param any
	feed := func(chunk []byte) []ojson.Result {
		return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", request, nil, chunk, &param))
	}
	feed(applyPatchChatStart(0, "c1", "apply_patch"))
	preview := feed(applyPatchChatFragment(0, `{"input":"*** Begin Patch\n*** Add File: a.txt\n+hello\n`))
	if len(preview) != 1 || preview[0].Get("type").String() != "response.custom_tool_call_input.delta" || preview[0].Get("delta").String() != "*** Begin Patch\n*** Add File: a.txt\n+hello\n" {
		t.Fatalf("missing real decoded preview: %v", preview)
	}
	if preview[0].Get("call_id").String() != "c1" || preview[0].Get("item_id").String() != "ctc_c1" {
		t.Fatalf("preview identity: %s", preview[0].Raw)
	}
	var events []ojson.Result
	events = append(events, preview...)
	events = append(events, feed(applyPatchChatFragment(0, `*** End Patch"}`))...)
	for _, chunk := range applyPatchChatEnd() {
		events = append(events, feed(chunk)...)
	}
	want := "*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"
	var deltas strings.Builder
	seenDone, seenItem, seenCompleted := false, false, false
	lastSequence := 0
	for _, event := range events {
		if sequence := int(event.Get("sequence_number").Int()); sequence <= lastSequence {
			t.Fatalf("non-monotonic sequence: %s", event.Raw)
		} else {
			lastSequence = sequence
		}
		switch event.Get("type").String() {
		case "response.custom_tool_call_input.delta":
			deltas.WriteString(event.Get("delta").String())
		case "response.custom_tool_call_input.done":
			seenDone = true
			if deltas.String() != want || event.Get("input").String() != want || event.Get("call_id").String() != "c1" {
				t.Fatalf("input.done mismatch: %s", event.Raw)
			}
		case "response.output_item.done":
			seenItem = true
			if !seenDone || event.Get("item.input").String() != want {
				t.Fatalf("item.done mismatch: %s", event.Raw)
			}
		case "response.completed":
			seenCompleted = true
			if !seenItem || event.Get("response.output.0.input").String() != want {
				t.Fatalf("completed mismatch: %s", event.Raw)
			}
		}
	}
	if !seenDone || !seenItem || !seenCompleted {
		t.Fatalf("missing terminal events: %v", events)
	}
}

func TestApplyPatchChatLateIdentityAndInterleavedCalls(t *testing.T) {
	var param any
	feed := func(chunk []byte) []ojson.Result {
		return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
	}
	feed(applyPatchChatStart(0, "", ""))
	for _, event := range feed(applyPatchChatFragment(0, `{"input":"first\n`)) {
		if strings.Contains(event.Get("type").String(), "arguments.delta") || event.Get("type").String() == "response.custom_tool_call_input.delta" {
			t.Fatalf("emitted before identity: %s", event.Raw)
		}
	}
	var events []ojson.Result
	events = append(events, feed(applyPatchChatStart(0, "c1", "apply_patch"))...)
	events = append(events, feed(applyPatchChatStart(1, "c2", "apply_patch"))...)
	events = append(events, feed(applyPatchChatFragment(1, `{"input":"second`))...)
	events = append(events, feed(applyPatchChatFragment(0, `tail"}`))...)
	events = append(events, feed(applyPatchChatFragment(1, ` tail"}`))...)
	for _, chunk := range applyPatchChatEnd() {
		events = append(events, feed(chunk)...)
	}
	inputs := map[string]string{}
	indices := map[string]int64{}
	done := map[string]string{}
	for _, event := range events {
		switch event.Get("type").String() {
		case "response.custom_tool_call_input.delta":
			id := event.Get("call_id").String()
			inputs[id] += event.Get("delta").String()
			indices[id] = event.Get("output_index").Int()
		case "response.custom_tool_call_input.done":
			done[event.Get("call_id").String()] = event.Get("input").String()
		case "response.failed":
			t.Fatalf("interleaved calls failed: %s", event.Raw)
		}
	}
	if inputs["c1"] != "first\ntail" || inputs["c2"] != "second tail" || done["c1"] != inputs["c1"] || done["c2"] != inputs["c2"] || indices["c1"] == indices["c2"] {
		t.Fatalf("mixed calls: inputs=%v done=%v indices=%v", inputs, done, indices)
	}
}

func TestApplyPatchChatInvalidArgumentsFailOnce(t *testing.T) {
	for _, arguments := range []string{`plain patch`, `{}`, `{"input":42}`, `{"input":"x","extra":1}`, `{"input":"x","input":"y"}`, `{"input":"x"} {}`, `{"input":"unfinished`, `{"input":"bad\q"}`, `{"input":"\ud800"}`} {
		t.Run(arguments, func(t *testing.T) {
			var param any
			var events []ojson.Result
			feed := func(chunk []byte) {
				events = append(events, applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))...)
			}
			feed(applyPatchChatStart(0, "c1", "apply_patch"))
			feed(applyPatchChatFragment(0, arguments))
			for _, chunk := range applyPatchChatEnd() {
				feed(chunk)
			}
			for _, chunk := range applyPatchChatEnd() {
				feed(chunk)
			}
			failureCount := 0
			for _, event := range events {
				switch event.Get("type").String() {
				case "response.failed":
					failureCount++
					if event.Get("response.error.code").String() != "invalid_tool_arguments" {
						t.Fatalf("wrong failure: %s", event.Raw)
					}
				case "response.completed", "response.incomplete", "response.custom_tool_call_input.done", "response.output_item.done":
					t.Fatalf("invalid arguments succeeded: %s", event.Raw)
				}
			}
			state, ok := param.(interface{ ToolInputError() error })
			if failureCount != 1 || !ok || state.ToolInputError() == nil {
				t.Fatalf("missing retained failure: count=%d state=%T", failureCount, param)
			}
		})
	}
}

func TestApplyPatchChatWinnerAndNamespace(t *testing.T) {
	for _, tc := range []struct{ name, request, upstream, wantType, wantName, namespace string }{
		{"function", `{"tools":[{"type":"function","name":"apply_patch"}]}`, "apply_patch", "function_call", "apply_patch", ""},
		{"function wins", `{"tools":[{"type":"function","name":"apply_patch"}],"input":[{"type":"additional_tools","tools":[{"type":"custom","name":"apply_patch"}]}]}`, "apply_patch", "function_call", "apply_patch", ""},
		{"custom wins", `{"tools":[{"type":"custom","name":"apply_patch"}],"input":[{"type":"additional_tools","tools":[{"type":"function","name":"apply_patch"}]}]}`, "apply_patch", "custom_tool_call", "apply_patch", ""},
		{"namespace", `{"tools":[{"type":"namespace","name":"editor","tools":[{"type":"custom","name":"apply_patch"}]}]}`, "editor__apply_patch", "custom_tool_call", "apply_patch", "editor"},
		{"flat collision", `{"tools":[{"type":"function","name":"editor__apply_patch"},{"type":"namespace","name":"editor","tools":[{"type":"custom","name":"apply_patch"}]}]}`, "editor__apply_patch", "function_call", "editor__apply_patch", ""},
		{"same source custom first", `{"tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"apply_patch"}]}`, "apply_patch", "custom_tool_call", "apply_patch", ""},
		{"same source function first", `{"tools":[{"type":"function","name":"apply_patch"},{"type":"custom","name":"apply_patch"}]}`, "apply_patch", "function_call", "apply_patch", ""},
		{"namespace before flat", `{"tools":[{"type":"namespace","name":"editor","tools":[{"type":"custom","name":"apply_patch"}]},{"type":"function","name":"editor__apply_patch"}]}`, "editor__apply_patch", "custom_tool_call", "apply_patch", "editor"},
		{"other custom", `{"tools":[{"type":"custom","name":"edit"}]}`, "edit", "custom_tool_call", "edit", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var param any
			request := []byte(tc.request)
			feed := func(chunk []byte) []ojson.Result {
				return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", request, nil, chunk, &param))
			}
			feed(applyPatchChatStart(0, "c1", tc.upstream))
			args := `{"input":"x"}`
			if tc.wantType == "function_call" || tc.name == "other custom" {
				args = `{"not_input":42}`
			}
			events := feed(applyPatchChatFragment(0, args))
			for _, chunk := range applyPatchChatEnd() {
				events = append(events, feed(chunk)...)
			}
			var item ojson.Result
			for _, event := range events {
				if event.Get("type").String() == "response.completed" {
					item = event.Get("response.output.0")
				}
			}
			if item.Get("type").String() != tc.wantType || item.Get("name").String() != tc.wantName || item.Get("namespace").String() != tc.namespace {
				t.Fatalf("wrong winning identity: %s", item.Raw)
			}
			if tc.wantType == "function_call" && item.Get("arguments").String() != args {
				t.Fatalf("ordinary function was unwrapped: %s", item.Raw)
			}
			if tc.name == "other custom" && item.Get("input").String() != args {
				t.Fatalf("other custom changed: %s", item.Raw)
			}
		})
	}
}

func TestApplyPatchChatNonStreamStrictInput(t *testing.T) {
	for _, tc := range []struct {
		arguments, want string
		invalid         bool
	}{
		{`{"input":"*** Begin Patch\n*** End Patch"}`, "*** Begin Patch\n*** End Patch", false},
		{`{"input":12}`, "", true}, {`{"input":"truncated`, "", true}, {`{"input":"x","extra":true}`, "", true}, {`{"input":"\ud800"}`, "", true},
	} {
		t.Run(tc.arguments, func(t *testing.T) {
			var param any
			raw := []byte(fmt.Sprintf(`{"id":"r1","choices":[{"index":0,"message":{"tool_calls":[{"id":"c1","function":{"name":"apply_patch","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, tc.arguments))
			result := util.ParseGJSONBytesNoCopy(ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "test", []byte(applyPatchChatRequest), nil, raw, &param))
			if tc.invalid {
				state, ok := param.(interface{ ToolInputError() error })
				if result.Get("status").String() != "failed" || result.Get("error.code").String() != "invalid_tool_arguments" || !ok || state.ToolInputError() == nil {
					t.Fatalf("invalid non-stream input succeeded: %s state=%T", result.Raw, param)
				}
			} else if result.Get("output.0.input").String() != tc.want {
				t.Fatalf("non-stream input mismatch: %s", result.Raw)
			}
		})
	}
}

func TestApplyPatchChatTerminalValidatesTruncatedCall(t *testing.T) {
	var param any
	feed := func(chunk []byte) []ojson.Result {
		return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
	}
	feed(applyPatchChatStart(0, "c1", "apply_patch"))
	feed(applyPatchChatFragment(0, `{"input":"unfinished`))
	chunks := applyPatchChatEnd()
	events := feed(chunks[len(chunks)-1])
	if len(events) != 1 || events[0].Get("type").String() != "response.failed" {
		t.Fatalf("truncated terminal did not fail: %v", events)
	}
}

func TestApplyPatchChatUnicodeFragments(t *testing.T) {
	arguments := `{"input":"line\n\u4f60\u597d \ud83d\ude00 \" \\ \u96ea"}`
	for split := 1; split < len(arguments); split++ {
		var param any
		feed := func(chunk []byte) []ojson.Result {
			return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
		}
		feed(applyPatchChatStart(0, "c1", "apply_patch"))
		events := feed(applyPatchChatFragment(0, arguments[:split]))
		events = append(events, feed(applyPatchChatFragment(0, arguments[split:]))...)
		for _, chunk := range applyPatchChatEnd() {
			events = append(events, feed(chunk)...)
		}
		var input strings.Builder
		for _, event := range events {
			if event.Get("type").String() == "response.custom_tool_call_input.delta" {
				input.WriteString(event.Get("delta").String())
			}
		}
		if input.String() != "line\n你好 😀 \" \\ 雪" {
			t.Fatalf("split %d: input = %q", split, input.String())
		}
	}
}

func TestApplyPatchChatIdentityFieldsArriveSeparately(t *testing.T) {
	for _, tc := range []struct{ id, name string }{{"c1", ""}, {"", "apply_patch"}} {
		var param any
		feed := func(chunk []byte) []ojson.Result {
			return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
		}
		feed(applyPatchChatStart(0, tc.id, tc.name))
		events := feed(applyPatchChatFragment(0, `{"input":"preview`))
		if len(events) != 0 {
			t.Fatalf("preview without complete identity: %v", events)
		}
		events = feed(applyPatchChatStart(0, "c1", "apply_patch"))
		found := false
		for _, event := range events {
			if event.Get("type").String() == "response.custom_tool_call_input.delta" {
				found = event.Get("delta").String() == "preview" && event.Get("call_id").String() == "c1"
			}
		}
		if !found {
			t.Fatalf("buffer not released after identity: %v", events)
		}
	}
}

func TestApplyPatchChatConflictingIdentityFails(t *testing.T) {
	for _, tc := range []struct{ id, name string }{{"other", "apply_patch"}, {"c1", "other"}} {
		var param any
		feed := func(chunk []byte) []ojson.Result {
			return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
		}
		feed(applyPatchChatStart(0, "c1", "apply_patch"))
		feed(applyPatchChatFragment(0, `{"input":"preview`))
		events := feed(applyPatchChatStart(0, tc.id, tc.name))
		for _, chunk := range applyPatchChatEnd() {
			events = append(events, feed(chunk)...)
		}
		if len(events) != 1 || events[0].Get("type").String() != "response.failed" {
			t.Fatalf("conflicting identity did not fail once: %v", events)
		}
	}
}

func TestApplyPatchChatNonStreamOriginalDeclarationWins(t *testing.T) {
	original := []byte(`{"tools":[{"type":"function","name":"apply_patch"}]}`)
	var param any
	raw := []byte(`{"id":"r1","choices":[{"index":0,"message":{"tool_calls":[{"id":"c1","function":{"name":"apply_patch","arguments":"{\"not_input\":42}"}}]},"finish_reason":"tool_calls"}]}`)
	result := util.ParseGJSONBytesNoCopy(ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "test", original, []byte(applyPatchChatRequest), raw, &param))
	if result.Get("output.0.type").String() != "function_call" || result.Get("output.0.arguments").String() != `{"not_input":42}` {
		t.Fatalf("converted declaration overrode original: %s", result.Raw)
	}
}

func TestApplyPatchChatPendingIdentityConflictFails(t *testing.T) {
	var param any
	feed := func(chunk []byte) []ojson.Result {
		return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
	}
	feed(applyPatchChatStart(0, "c1", ""))
	feed(applyPatchChatFragment(0, `{"input":"x"}`))
	events := feed(applyPatchChatStart(0, "c2", "apply_patch"))
	if len(events) != 1 || events[0].Get("type").String() != "response.failed" {
		t.Fatalf("pending ID silently replaced: %v", events)
	}
}

func TestApplyPatchChatMissingIDSynthesizedAtTerminal(t *testing.T) {
	var param any
	feed := func(chunk []byte) []ojson.Result {
		return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
	}
	feed(applyPatchChatStart(0, "", "apply_patch"))
	feed(applyPatchChatFragment(0, `{"input":"x"}`))
	var events []ojson.Result
	for _, chunk := range applyPatchChatEnd() {
		events = append(events, feed(chunk)...)
	}
	var completed ojson.Result
	for _, event := range events {
		if event.Get("type").String() == "response.completed" {
			completed = event
		}
	}
	item := completed.Get("response.output.0")
	if item.Get("type").String() != "custom_tool_call" || item.Get("input").String() != "x" || item.Get("call_id").String() == "" {
		t.Fatalf("missing ID lost patch: %s", completed.Raw)
	}
}

func TestApplyPatchChatDeferredIdentityConflict(t *testing.T) {
	for _, tc := range []struct {
		name, request, resolvedID, resolvedName, wantType string
		invalid                                           bool
	}{
		{"return to first ID", applyPatchChatRequest, "c1", "apply_patch", "", true},
		{"keep second ID", applyPatchChatRequest, "c2", "apply_patch", "", true},
		{"omit final ID", applyPatchChatRequest, "", "apply_patch", "", true},
		{"infer name at terminal", applyPatchChatRequest, "c1", "", "", true},
		{"ordinary function", `{"tools":[{"type":"function","name":"apply_patch"}]}`, "c1", "apply_patch", "function_call", false},
		{"function winner", `{"tools":[{"type":"function","name":"apply_patch"},{"type":"custom","name":"apply_patch"}]}`, "c1", "apply_patch", "function_call", false},
		{"other custom", `{"tools":[{"type":"custom","name":"edit"}]}`, "c1", "edit", "custom_tool_call", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var param any
			feed := func(chunk []byte) []ojson.Result {
				return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(tc.request), nil, chunk, &param))
			}
			feed(applyPatchChatStart(0, "c1", ""))
			pending := feed([]byte(`data: {"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c2","function":{"name":"","arguments":"{\"input\":\"x\"}"}}]}}]}`))
			if len(pending) != 0 {
				t.Fatalf("unclassified call emitted events: %v", pending)
			}
			events := feed(applyPatchChatStart(0, tc.resolvedID, tc.resolvedName))
			for _, chunk := range applyPatchChatEnd() {
				events = append(events, feed(chunk)...)
			}
			failures, completions := 0, 0
			var item ojson.Result
			for _, event := range events {
				switch event.Get("type").String() {
				case "response.failed":
					failures++
					if !tc.invalid || event.Get("response.error.code").String() != "invalid_tool_arguments" {
						t.Fatalf("unexpected failure: %s", event.Raw)
					}
				case "response.completed":
					completions++
					item = event.Get("response.output.0")
				case "response.incomplete", "response.custom_tool_call_input.done", "response.output_item.done":
					if tc.invalid {
						t.Fatalf("conflicting pending identity succeeded: %s", event.Raw)
					}
				}
			}
			state := param.(interface{ ToolInputError() error })
			if tc.invalid {
				if failures != 1 || completions != 0 || state.ToolInputError() == nil {
					t.Fatalf("lost pending conflict: failures=%d completions=%d error=%v", failures, completions, state.ToolInputError())
				}
			} else if completions != 1 || state.ToolInputError() != nil || item.Get("type").String() != tc.wantType || item.Get("call_id").String() != "c1" {
				t.Fatalf("unrelated tool changed: %s error=%v", item.Raw, state.ToolInputError())
			} else if tc.wantType == "function_call" && item.Get("arguments").String() != `{"input":"x"}` {
				t.Fatalf("ordinary arguments changed: %s", item.Raw)
			} else if tc.wantType == "custom_tool_call" && item.Get("input").String() != "x" {
				t.Fatalf("other custom input changed: %s", item.Raw)
			}
		})
	}
}

func TestApplyPatchChatSuccessfulTerminalSealsState(t *testing.T) {
	for _, tc := range []struct {
		name string
		late []byte
	}{
		{"duplicate DONE", []byte(`data: [DONE]`)},
		{"post-terminal fragment", applyPatchChatFragment(0, `{"input":"late"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var param any
			feed := func(chunk []byte) []ojson.Result {
				return applyPatchChatEvents(t, ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "test", []byte(applyPatchChatRequest), nil, chunk, &param))
			}
			feed(applyPatchChatStart(0, "c1", "apply_patch"))
			feed(applyPatchChatFragment(0, `{"input":"x"}`))
			end := applyPatchChatEnd()
			for _, event := range feed(end[0]) {
				if event.Get("type").String() == "response.completed" {
					t.Fatalf("finish_reason prematurely sealed response: %s", event.Raw)
				}
			}
			feed([]byte(`data: {"id":"r1","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`))
			events := feed(end[1])
			if len(events) != 1 || events[0].Get("type").String() != "response.completed" || events[0].Get("response.output.0.input").String() != "x" || events[0].Get("response.usage.total_tokens").Int() != 15 {
				t.Fatalf("missing successful completion or late usage: %v", events)
			}
			for _, chunk := range [][]byte{tc.late, end[1]} {
				if late := feed(chunk); len(late) != 0 {
					t.Fatalf("sealed response emitted more events: %v", late)
				}
			}
			if errToolInputError := param.(interface{ ToolInputError() error }).ToolInputError(); errToolInputError != nil {
				t.Fatalf("successful terminal became a failure: %v", errToolInputError)
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_MapsCompletionTokensDetailsReasoningTokens(t *testing.T) {
	request := []byte(`{"model":"mercury-3"}`)
	for _, tc := range []struct {
		name      string
		usageJSON string
		want      int64
	}{
		{
			name:      "completion_tokens_details.reasoning_tokens",
			usageJSON: `{"prompt_tokens":9,"completion_tokens":99,"total_tokens":108,"completion_tokens_details":{"reasoning_tokens":60}}`,
			want:      60,
		},
		{
			name:      "output_tokens_details.reasoning_tokens",
			usageJSON: `{"prompt_tokens":9,"completion_tokens":99,"total_tokens":108,"output_tokens_details":{"reasoning_tokens":45}}`,
			want:      45,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"id":"chatcmpl_reasoning","object":"chat.completion","created":1773896263,"model":"mercury-3","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":` + tc.usageJSON + `}`)
			resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "mercury-3", request, request, raw, nil)
			data := util.ParseGJSONBytesNoCopy(resp)

			reasoning := data.Get("usage.output_tokens_details.reasoning_tokens")
			if !reasoning.Exists() {
				t.Fatalf("expected usage.output_tokens_details.reasoning_tokens to exist, got usage=%s", data.Get("usage").Raw)
			}
			if got := reasoning.Int(); got != tc.want {
				t.Fatalf("usage.output_tokens_details.reasoning_tokens = %d, want %d; usage=%s", got, tc.want, data.Get("usage").Raw)
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_DeltaContentTypedPartsArray(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"deepseek-v4-1-flash-1017"}`)
	chunks := []string{
		`data: {"id":"bf39068555d24f22aaa60dc43231a002","object":"chat.completion.chunk","created":1794374142,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
		`data: {"id":"bf39068555d24f22aaa60dc43231a002","object":"chat.completion.chunk","created":1794374142,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"index":0,"content":[{"type":"thinking","thinking":[{"type":"text","text":"The"}],"closed":true}]},"finish_reason":null}]}`,
		`data: {"id":"bf39068555d24f22aaa60dc43231a002","object":"chat.completion.chunk","created":1794374142,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"index":0,"content":[{"type":"thinking","thinking":[{"type":"text","text":"erse."}],"closed":true},{"type":"text","text":"收到，链路"}]},"finish_reason":null}]}`,
		`data: {"id":"bf39068555d24f22aaa60dc43231a002","object":"chat.completion.chunk","created":1794374142,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"index":0,"content":"正常"},"finish_reason":null}]}`,
		`data: {"id":"bf39068555d24f22aaa60dc43231a002","object":"chat.completion.chunk","created":1794374142,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"index":0,"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":31,"total_tokens":62,"completion_tokens":31,"completion_tokens_details":{"reasoning_tokens":21}}}`,
		`data: [DONE]`,
	}

	var param any
	var itemTransitions []string
	var reasoningDeltas []string
	var textDeltas []string
	var reasoningDoneText string
	var textDoneText string
	var completed ojson.Result

	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "deepseek-v4-1-flash-1017", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				itemTransitions = append(itemTransitions, fmt.Sprintf("added:%s:%d", data.Get("item.type").String(), data.Get("output_index").Int()))
			case "response.output_item.done":
				itemTransitions = append(itemTransitions, fmt.Sprintf("done:%s:%d", data.Get("item.type").String(), data.Get("output_index").Int()))
			case "response.reasoning_summary_text.delta":
				reasoningDeltas = append(reasoningDeltas, data.Get("delta").String())
			case "response.reasoning_summary_text.done":
				reasoningDoneText = data.Get("text").String()
			case "response.output_text.delta":
				textDeltas = append(textDeltas, data.Get("delta").String())
			case "response.output_text.done":
				textDoneText = data.Get("text").String()
			case "response.completed":
				completed = data
			}
		}
	}

	wantTransitions := []string{
		"added:reasoning:0",
		"done:reasoning:0",
		"added:message:1",
		"done:message:1",
	}
	if strings.Join(itemTransitions, ",") != strings.Join(wantTransitions, ",") {
		t.Fatalf("item transitions = %v, want %v", itemTransitions, wantTransitions)
	}
	if len(reasoningDeltas) != 2 || reasoningDeltas[0] != "The" || reasoningDeltas[1] != "erse." {
		t.Fatalf("reasoning deltas = %v, want [The erse.]", reasoningDeltas)
	}
	if reasoningDoneText != "Theerse." {
		t.Fatalf("reasoning_summary_text.done = %q, want %q", reasoningDoneText, "Theerse.")
	}
	if len(textDeltas) != 2 || textDeltas[0] != "收到，链路" || textDeltas[1] != "正常" {
		t.Fatalf("output_text deltas = %v, want [收到，链路 正常]", textDeltas)
	}
	if textDoneText != "收到，链路正常" {
		t.Fatalf("output_text.done = %q, want %q", textDoneText, "收到，链路正常")
	}
	if got := completed.Get("response.output.#").Int(); got != 2 {
		t.Fatalf("response.output len = %d, want 2; completed=%s", got, completed.Raw)
	}
	if got := completed.Get("response.output.0.type").String(); got != "reasoning" {
		t.Fatalf("response.output.0.type = %q, want reasoning", got)
	}
	if got := completed.Get("response.output.0.summary.0.text").String(); got != "Theerse." {
		t.Fatalf("response.output.0.summary.0.text = %q, want %q", got, "Theerse.")
	}
	if got := completed.Get("response.output.1.type").String(); got != "message" {
		t.Fatalf("response.output.1.type = %q, want message", got)
	}
	if got := completed.Get("response.output.1.content.0.text").String(); got != "收到，链路正常" {
		t.Fatalf("response.output.1.content.0.text = %q, want %q", got, "收到，链路正常")
	}
	if got := completed.Get("response.usage.output_tokens_details.reasoning_tokens").Int(); got != 21 {
		t.Fatalf("response.usage.output_tokens_details.reasoning_tokens = %d, want 21", got)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_DeltaContentInterleavedTextThinkingText(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"zai-glm-5-3"}`)
	chunks := []string{
		`data: {"id":"chatcmpl_interleaved","object":"chat.completion.chunk","created":1773896263,"model":"zai-glm-5-3","choices":[{"index":0,"delta":{"content":[{"type":"text","text":"First. "},{"type":"thinking","thinking":"Reconsidering..."},{"type":"text","text":"Second."}]},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}

	var param any
	var transitions []string
	var addedIDs []string
	var completed ojson.Result

	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "zai-glm-5-3", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				transitions = append(transitions, fmt.Sprintf("added:%s:%d:%s", data.Get("item.type").String(), data.Get("output_index").Int(), data.Get("item.id").String()))
				addedIDs = append(addedIDs, data.Get("item.id").String())
			case "response.output_item.done":
				transitions = append(transitions, fmt.Sprintf("done:%s:%d:%s", data.Get("item.type").String(), data.Get("output_index").Int(), data.Get("item.id").String()))
			case "response.completed":
				completed = data
			}
		}
	}

	wantTransitions := []string{
		"added:message:0:msg_chatcmpl_interleaved_0",
		"done:message:0:msg_chatcmpl_interleaved_0",
		"added:reasoning:1:rs_chatcmpl_interleaved_0",
		"done:reasoning:1:rs_chatcmpl_interleaved_0",
		"added:message:2:msg_chatcmpl_interleaved_0_1",
		"done:message:2:msg_chatcmpl_interleaved_0_1",
	}
	if strings.Join(transitions, ",") != strings.Join(wantTransitions, ",") {
		t.Fatalf("transitions = %v, want %v", transitions, wantTransitions)
	}
	if len(addedIDs) != 3 || addedIDs[0] == addedIDs[2] {
		t.Fatalf("expected 3 distinct item IDs, got %v", addedIDs)
	}
	if got := completed.Get("response.output.#").Int(); got != 3 {
		t.Fatalf("response.output len = %d, want 3; completed=%s", got, completed.Raw)
	}
	if got := completed.Get("response.output.0.content.0.text").String(); got != "First. " {
		t.Fatalf("output.0 text = %q, want %q", got, "First. ")
	}
	if got := completed.Get("response.output.1.summary.0.text").String(); got != "Reconsidering..." {
		t.Fatalf("output.1 summary = %q, want %q", got, "Reconsidering...")
	}
	if got := completed.Get("response.output.2.content.0.text").String(); got != "Second." {
		t.Fatalf("output.2 text = %q, want %q", got, "Second.")
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_InterleavedTextThinkingTextTruncatedPreservesClosedMessageStatus(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		finishReason     string
		incompleteReason string
	}{
		{name: "length", finishReason: "length", incompleteReason: "max_output_tokens"},
		{name: "content_filter", finishReason: "content_filter", incompleteReason: "content_filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := []byte(`{"model":"zai-glm-5-3"}`)
			chunks := []string{
				`data: {"id":"chatcmpl_trunc","object":"chat.completion.chunk","created":1773896263,"model":"zai-glm-5-3","choices":[{"index":0,"delta":{"content":[{"type":"text","text":"Completed prefix."},{"type":"thinking","thinking":"Thinking..."}]},"finish_reason":null}]}`,
				fmt.Sprintf(`data: {"id":"chatcmpl_trunc","object":"chat.completion.chunk","created":1773896263,"model":"zai-glm-5-3","choices":[{"index":0,"delta":{"content":[{"type":"text","text":"Truncated tail"}]},"finish_reason":%q}]}`, tc.finishReason),
				`data: [DONE]`,
			}

			var param any
			doneStatusByID := make(map[string]string)
			var terminal ojson.Result

			for _, line := range chunks {
				for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "zai-glm-5-3", request, request, []byte(line), &param) {
					event, data := parseOpenAIResponsesSSEEvent(t, chunk)
					switch event {
					case "response.output_item.done":
						if data.Get("item.type").String() == "message" {
							doneStatusByID[data.Get("item.id").String()] = data.Get("item.status").String()
						}
					case "response.incomplete":
						terminal = data
					}
				}
			}

			if !terminal.Exists() {
				t.Fatalf("expected response.incomplete terminal event for finish_reason=%s", tc.finishReason)
			}
			if got := terminal.Get("response.incomplete_details.reason").String(); got != tc.incompleteReason {
				t.Fatalf("incomplete_details.reason = %q, want %q", got, tc.incompleteReason)
			}
			if got := doneStatusByID["msg_chatcmpl_trunc_0"]; got != "completed" {
				t.Fatalf("first message output_item.done status = %q, want completed", got)
			}
			if got := doneStatusByID["msg_chatcmpl_trunc_0_1"]; got != "incomplete" {
				t.Fatalf("second message output_item.done status = %q, want incomplete", got)
			}
			if got := terminal.Get("response.output.0.status").String(); got != "completed" {
				t.Fatalf("terminal response.output.0.status = %q, want completed (must match output_item.done)", got)
			}
			if got := terminal.Get("response.output.2.status").String(); got != "incomplete" {
				t.Fatalf("terminal response.output.2.status = %q, want incomplete", got)
			}
		})
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_DeltaContentPartVariants(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"zai-glm-5-3"}`)
	chunks := []string{
		`data: {"id":"chatcmpl_variants","object":"chat.completion.chunk","created":1773896263,"model":"zai-glm-5-3","choices":[{"index":0,"delta":{"content":[]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_variants","object":"chat.completion.chunk","created":1773896263,"model":"zai-glm-5-3","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":"step 1"},{"type":"reasoning","text":" step 2"},{"type":"output_text","text":"answer: "},{"type":"refusal","refusal":"blocked "},"plain ",{"type":"custom_part","payload":"raw"}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_variants","object":"chat.completion.chunk","created":1773896263,"model":"zai-glm-5-3","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}

	var param any
	var reasoningDeltas []string
	var textDeltas []string

	for _, line := range chunks {
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "zai-glm-5-3", request, request, []byte(line), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			switch event {
			case "response.reasoning_summary_text.delta":
				reasoningDeltas = append(reasoningDeltas, data.Get("delta").String())
			case "response.output_text.delta":
				textDeltas = append(textDeltas, data.Get("delta").String())
			}
		}
	}

	if got := strings.Join(reasoningDeltas, ""); got != "step 1 step 2" {
		t.Fatalf("reasoning text = %q, want %q (deltas=%v)", got, "step 1 step 2", reasoningDeltas)
	}
	wantTextDeltas := []string{"answer: ", "blocked ", "plain ", `{"type":"custom_part","payload":"raw"}`}
	if strings.Join(textDeltas, "|") != strings.Join(wantTextDeltas, "|") {
		t.Fatalf("text deltas = %v, want %v", textDeltas, wantTextDeltas)
	}
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_DeltaContentReasoningOnlyTermination(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"deepseek-v4-1-flash-1017"}`)

	t.Run("finish_reason length emits response.incomplete", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl_len_thinking","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"index":0,"content":[{"type":"thinking","thinking":[{"type":"text","text":"exhausted budget"}],"closed":true}]},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl_len_thinking","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"completion_tokens_details":{"reasoning_tokens":20}}}`,
		}

		var param any
		for _, line := range chunks {
			for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "deepseek-v4-1-flash-1017", request, request, []byte(line), &param) {
				event, _ := parseOpenAIResponsesSSEEvent(t, chunk)
				if event == "response.completed" {
					t.Fatalf("reasoning-only stream with finish_reason=length emitted response.completed: %s", chunk)
				}
			}
		}

		fin, ok := param.(interface{ CanFinalizeResponseStream() bool })
		if !ok || !fin.CanFinalizeResponseStream() {
			t.Fatalf("expected CanFinalizeResponseStream() == true after explicit finish_reason=length")
		}

		var incomplete ojson.Result
		for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "deepseek-v4-1-flash-1017", request, request, []byte("data: [DONE]"), &param) {
			event, data := parseOpenAIResponsesSSEEvent(t, chunk)
			if event == "response.incomplete" {
				incomplete = data
			}
		}

		if !incomplete.Exists() {
			t.Fatal("expected response.incomplete event on [DONE] for reasoning-only stream with finish_reason=length")
		}
		if got := incomplete.Get("response.status").String(); got != "incomplete" {
			t.Fatalf("response.status = %q, want incomplete", got)
		}
		if got := incomplete.Get("response.incomplete_details.reason").String(); got != "max_output_tokens" {
			t.Fatalf("response.incomplete_details.reason = %q, want max_output_tokens", got)
		}
		if got := incomplete.Get("response.output.#").Int(); got != 1 {
			t.Fatalf("response.output len = %d, want 1; incomplete=%s", got, incomplete.Raw)
		}
		if got := incomplete.Get("response.output.0.type").String(); got != "reasoning" {
			t.Fatalf("response.output.0.type = %q, want reasoning", got)
		}
		if got := incomplete.Get("response.output.0.summary.0.text").String(); got != "exhausted budget" {
			t.Fatalf("response.output.0.summary.0.text = %q, want %q", got, "exhausted budget")
		}
	})

	t.Run("missing finish_reason does not complete reasoning-only stream", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl_unfinished_thinking","object":"chat.completion.chunk","created":1773896263,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"still thinking"}],"closed":true}]},"finish_reason":null}]}`,
			`data: [DONE]`,
		}

		var param any
		reasoningSeen := false
		for _, line := range chunks {
			for _, chunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "deepseek-v4-1-flash-1017", request, request, []byte(line), &param) {
				event, _ := parseOpenAIResponsesSSEEvent(t, chunk)
				if event == "response.reasoning_summary_text.delta" {
					reasoningSeen = true
				}
				if event == "response.completed" {
					t.Fatalf("unfinished reasoning-only stream emitted response.completed: %s", chunk)
				}
			}
		}
		if !reasoningSeen {
			t.Fatal("expected reasoning delta to be emitted before [DONE]")
		}
	})
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream_ContentPartsArray(t *testing.T) {
	t.Parallel()

	t.Run("nested thinking array and text part", func(t *testing.T) {
		request := []byte(`{"model":"deepseek-v4-1-flash-1017"}`)
		raw := []byte(`{"id":"bd5377d8250c4022b9a1b4dcb258ec4b","object":"chat.completion","created":1773896263,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","tool_calls":null,"content":[{"type":"thinking","thinking":[{"type":"text","text":"We need answer to \"test\". "},{"type":"text","text":"Respond concise."}],"closed":true},{"type":"text","text":"Test received. How can I help?"}]}}]}`)

		resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "deepseek-v4-1-flash-1017", request, request, raw, nil)
		data := util.ParseGJSONBytesNoCopy(resp)

		if got := data.Get("output.#").Int(); got != 2 {
			t.Fatalf("output len = %d, want 2; resp=%s", got, resp)
		}
		if got := data.Get("output.0.type").String(); got != "reasoning" {
			t.Fatalf("output.0.type = %q, want reasoning; resp=%s", got, resp)
		}
		if got := data.Get("output.0.summary.0.text").String(); got != `We need answer to "test". Respond concise.` {
			t.Fatalf("output.0.summary.0.text = %q, want %q", got, `We need answer to "test". Respond concise.`)
		}
		if got := data.Get("output.1.type").String(); got != "message" {
			t.Fatalf("output.1.type = %q, want message; resp=%s", got, resp)
		}
		if got := data.Get("output.1.content.0.text").String(); got != "Test received. How can I help?" {
			t.Fatalf("output.1.content.0.text = %q, want %q", got, "Test received. How can I help?")
		}
	})

	t.Run("top-level reasoning_content takes priority without leaking thinking part into message", func(t *testing.T) {
		request := []byte(`{"model":"zai-glm-5-3"}`)
		raw := []byte(`{"id":"chatcmpl_dedup","object":"chat.completion","created":1773896263,"model":"zai-glm-5-3","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","reasoning_content":"top-level reasoning","content":[{"type":"thinking","thinking":"duplicate thinking"},{"type":"text","text":"Clean answer."}]}}]}`)

		resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "zai-glm-5-3", request, request, raw, nil)
		data := util.ParseGJSONBytesNoCopy(resp)

		if got := data.Get("output.#").Int(); got != 2 {
			t.Fatalf("output len = %d, want 2; resp=%s", got, resp)
		}
		if got := data.Get("output.0.summary.0.text").String(); got != "top-level reasoning" {
			t.Fatalf("output.0.summary.0.text = %q, want %q", got, "top-level reasoning")
		}
		if got := data.Get("output.1.content.0.text").String(); got != "Clean answer." {
			t.Fatalf("output.1.content.0.text = %q, want %q", got, "Clean answer.")
		}
	})

	t.Run("thinking-only array with finish_reason length omits empty message item", func(t *testing.T) {
		request := []byte(`{"model":"deepseek-v4-1-flash-1017"}`)
		raw := []byte(`{"id":"chatcmpl_think_len","object":"chat.completion","created":1773896263,"model":"deepseek-v4-1-flash-1017","choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"truncated thought"}],"closed":true}]}}]}`)

		resp := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(context.Background(), "deepseek-v4-1-flash-1017", request, request, raw, nil)
		data := util.ParseGJSONBytesNoCopy(resp)

		if got := data.Get("status").String(); got != "incomplete" {
			t.Fatalf("status = %q, want incomplete; resp=%s", got, resp)
		}
		if got := data.Get("output.#").Int(); got != 1 {
			t.Fatalf("output len = %d, want 1; resp=%s", got, resp)
		}
		if got := data.Get("output.0.type").String(); got != "reasoning" {
			t.Fatalf("output.0.type = %q, want reasoning; resp=%s", got, resp)
		}
		if got := data.Get("output.0.summary.0.text").String(); got != "truncated thought" {
			t.Fatalf("output.0.summary.0.text = %q, want %q", got, "truncated thought")
		}
	})
}

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_EarlyFinishReasonContinuesToolCall(t *testing.T) {
	t.Parallel()

	request := []byte(`{"model":"compatible-model","input":"fixture","stream":true,"tools":[{"type":"function","name":"probe","parameters":{"type":"object","properties":{"model":{"type":"string"}}}}]}`)

	collectStream := func(t *testing.T, chunks []string) ([]string, []ojson.Result, any) {
		t.Helper()
		var param any
		var names []string
		var events []ojson.Result
		lastSeq := int64(0)
		for _, line := range chunks {
			for _, outChunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "compatible-model", request, request, []byte(line), &param) {
				name, data := parseOpenAIResponsesSSEEvent(t, outChunk)
				seq := data.Get("sequence_number").Int()
				if seq <= lastSeq {
					t.Fatalf("non-monotonic sequence_number %d after %d on event %s", seq, lastSeq, name)
				}
				lastSeq = seq
				names = append(names, name)
				events = append(events, data)
			}
		}
		return names, events, param
	}

	assertCallLifecycle := func(t *testing.T, names []string, events []ojson.Result, wantCallID, wantArgs string, wantDeltas []string) ojson.Result {
		t.Helper()
		itemID := "fc_" + wantCallID
		var gotDeltas []string
		var argsDone, itemDone, completed ojson.Result
		argsDoneSeen := false
		itemDoneSeen := false
		for i, name := range names {
			data := events[i]
			switch name {
			case "response.function_call_arguments.delta":
				if data.Get("item_id").String() != itemID {
					continue
				}
				if argsDoneSeen || itemDoneSeen {
					t.Fatalf("argument delta %q arrived after done event (argsDone=%v itemDone=%v); events=%v", data.Get("delta").String(), argsDoneSeen, itemDoneSeen, names)
				}
				gotDeltas = append(gotDeltas, data.Get("delta").String())
			case "response.function_call_arguments.done":
				if data.Get("item_id").String() != itemID {
					continue
				}
				if argsDoneSeen {
					t.Fatalf("duplicate response.function_call_arguments.done for %s", itemID)
				}
				argsDoneSeen = true
				argsDone = data
			case "response.output_item.done":
				if data.Get("item.type").String() != "function_call" || data.Get("item.call_id").String() != wantCallID {
					continue
				}
				if itemDoneSeen {
					t.Fatalf("duplicate response.output_item.done for %s", wantCallID)
				}
				itemDoneSeen = true
				itemDone = data
			case "response.completed":
				completed = data
			}
		}
		if !argsDoneSeen || !itemDoneSeen || !completed.Exists() {
			t.Fatalf("missing terminal events: argsDone=%v itemDone=%v completed=%v; events=%v", argsDoneSeen, itemDoneSeen, completed.Exists(), names)
		}
		if strings.Join(gotDeltas, "|") != strings.Join(wantDeltas, "|") {
			t.Fatalf("argument deltas = %v, want %v", gotDeltas, wantDeltas)
		}
		if got := argsDone.Get("arguments").String(); got != wantArgs {
			t.Fatalf("function_call_arguments.done arguments = %q, want %q", got, wantArgs)
		}
		if got := itemDone.Get("item.arguments").String(); got != wantArgs {
			t.Fatalf("output_item.done item.arguments = %q, want %q", got, wantArgs)
		}
		var completedItem ojson.Result
		completed.Get("response.output").ForEach(func(_, item ojson.Result) bool {
			if item.Get("type").String() == "function_call" && item.Get("call_id").String() == wantCallID {
				completedItem = item
				return false
			}
			return true
		})
		if !completedItem.Exists() {
			t.Fatalf("missing function_call %s in response.completed: %s", wantCallID, completed.Raw)
		}
		if got := completedItem.Get("arguments").String(); got != wantArgs {
			t.Fatalf("response.completed arguments = %q, want %q", got, wantArgs)
		}
		return completed
	}

	t.Run("exact issue 9195 repro with repeated finish_reason", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"model\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		completed := assertCallLifecycle(t, names, events, "call_1", `{"model":"x"}`, []string{"{", `"model":"x"}`})
		if got := completed.Get("response.usage.total_tokens").Int(); got != 8 {
			t.Fatalf("response.usage.total_tokens = %d, want 8", got)
		}
	})

	t.Run("early finish_reason continued with null finish_reason before DONE", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"model\":\"x\"}"}}]},"finish_reason":null}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		assertCallLifecycle(t, names, events, "call_1", `{"model":"x"}`, []string{"{", `"model":"x"}`})
	})

	t.Run("late argument delta after empty-argument finalized call is ignored", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-3","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":""}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"chatcmpl-3","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"model\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		assertCallLifecycle(t, names, events, "call_1", "{}", nil)
	})

	t.Run("late argument delta after already-completed valid call is ignored", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-4","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{\"model\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"chatcmpl-4","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"extra\":1}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		assertCallLifecycle(t, names, events, "call_1", `{"model":"x"}`, []string{`{"model":"x"}`})
	})

	t.Run("zero-argument tool call agrees across done and completed and supports clean EOF", func(t *testing.T) {
		var param any
		chunk1 := `data: {"id":"chatcmpl-5","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_empty","function":{"name":"probe","arguments":""}}]},"finish_reason":"tool_calls"}]}`
		var names []string
		var events []ojson.Result
		for _, outChunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "compatible-model", request, request, []byte(chunk1), &param) {
			name, data := parseOpenAIResponsesSSEEvent(t, outChunk)
			names = append(names, name)
			events = append(events, data)
		}
		fin, ok := param.(interface{ CanFinalizeResponseStream() bool })
		if !ok || !fin.CanFinalizeResponseStream() {
			t.Fatalf("expected CanFinalizeResponseStream() == true for empty-argument tool call after finish_reason=tool_calls")
		}
		doneOut := ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "compatible-model", request, request, []byte("data: [DONE]"), &param)
		if len(doneOut) != 1 {
			t.Fatalf("expected [DONE] to emit only response.completed after zero-arg finish_reason, got %d events", len(doneOut))
		}
		for _, outChunk := range doneOut {
			name, data := parseOpenAIResponsesSSEEvent(t, outChunk)
			names = append(names, name)
			events = append(events, data)
		}
		assertCallLifecycle(t, names, events, "call_empty", "{}", nil)
	})

	t.Run("early finish_reason with incomplete JSON is not finalizable on EOF", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-6","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`,
		}
		_, _, param := collectStream(t, chunks)
		fin, ok := param.(interface{ CanFinalizeResponseStream() bool })
		if !ok || fin.CanFinalizeResponseStream() {
			t.Fatalf("expected CanFinalizeResponseStream() == false when tool arguments are incomplete JSON")
		}
	})

	t.Run("multi-choice stop does not prematurely finalize other choice tool call", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-7","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null},{"index":1,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_choice1","type":"function","function":{"name":"probe","arguments":""}}]},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-7","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"},{"index":1,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"model\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		assertCallLifecycle(t, names, events, "call_choice1", `{"model":"x"}`, []string{`{"model":"x"}`})
	})

	t.Run("early finish_reason on partial JSON apply_patch continues cleanly", func(t *testing.T) {
		patchReq := []byte(applyPatchChatRequest)
		chunks := []string{
			`data: {"id":"chatcmpl-8","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_patch","function":{"name":"apply_patch","arguments":"{\"input\":\"*** Begin Patch\\n"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"id":"chatcmpl-8","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"*** End Patch\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		var param any
		var inputDeltas strings.Builder
		var inputDone, itemDone, completed ojson.Result
		doneSeen := false
		for _, line := range chunks {
			for _, outChunk := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "compatible-model", patchReq, nil, []byte(line), &param) {
				name, data := parseOpenAIResponsesSSEEvent(t, outChunk)
				switch name {
				case "response.custom_tool_call_input.delta":
					if doneSeen {
						t.Fatalf("custom_tool_call_input.delta arrived after done event: %s", data.Raw)
					}
					inputDeltas.WriteString(data.Get("delta").String())
				case "response.custom_tool_call_input.done":
					doneSeen = true
					inputDone = data
				case "response.output_item.done":
					doneSeen = true
					itemDone = data
				case "response.completed":
					completed = data
				case "response.failed":
					t.Fatalf("unexpected response.failed: %s", data.Raw)
				}
			}
		}
		const wantInput = "*** Begin Patch\n*** End Patch"
		if inputDeltas.String() != wantInput || inputDone.Get("input").String() != wantInput || itemDone.Get("item.input").String() != wantInput || completed.Get("response.output.0.input").String() != wantInput {
			t.Fatalf("apply_patch mismatch: deltas=%q inputDone=%q itemDone=%q completed=%q", inputDeltas.String(), inputDone.Get("input").String(), itemDone.Get("item.input").String(), completed.Get("response.output.0.input").String())
		}
	})

	t.Run("early finish_reason with incomplete JSON followed by DONE does not complete", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-9","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		names, _, _ := collectStream(t, chunks)
		for _, name := range names {
			switch name {
			case "response.function_call_arguments.done", "response.output_item.done", "response.completed":
				t.Fatalf("incomplete JSON tool call must not emit %s on [DONE]; events=%v", name, names)
			}
		}
	})

	t.Run("multi-choice length then tool_calls preserves response.incomplete and per-choice statuses", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-10","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_trunc","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"length"},{"index":1,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_ok","function":{"name":"probe","arguments":"{\"model\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		itemDoneStatus := map[string]string{}
		var incompleteEvt ojson.Result
		for i, name := range names {
			switch name {
			case "response.completed":
				t.Fatalf("stream with truncated choice emitted response.completed: %s", events[i].Raw)
			case "response.output_item.done":
				itemDoneStatus[events[i].Get("item.call_id").String()] = events[i].Get("item.status").String()
			case "response.incomplete":
				incompleteEvt = events[i]
			}
		}
		if !incompleteEvt.Exists() || incompleteEvt.Get("response.incomplete_details.reason").String() != "max_output_tokens" {
			t.Fatalf("expected response.incomplete(max_output_tokens), got %s", incompleteEvt.Raw)
		}
		if itemDoneStatus["call_trunc"] != "incomplete" || itemDoneStatus["call_ok"] != "completed" {
			t.Fatalf("unexpected output_item.done statuses: %v", itemDoneStatus)
		}
		finalStatus := map[string]string{}
		incompleteEvt.Get("response.output").ForEach(func(_, item ojson.Result) bool {
			finalStatus[item.Get("call_id").String()] = item.Get("status").String()
			return true
		})
		if finalStatus["call_trunc"] != "incomplete" || finalStatus["call_ok"] != "completed" {
			t.Fatalf("unexpected response.incomplete output statuses: %v", finalStatus)
		}
	})

	t.Run("multi-choice stop then length across chunks preserves per-choice statuses", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-11","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":"stop"},{"index":1,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_trunc","function":{"name":"probe","arguments":"{"}}]},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-11","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":1,"delta":{},"finish_reason":"length"}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		var msgDoneStatus, toolDoneStatus string
		var incompleteEvt ojson.Result
		for i, name := range names {
			switch name {
			case "response.completed":
				t.Fatalf("stream with truncated choice emitted response.completed: %s", events[i].Raw)
			case "response.output_item.done":
				if events[i].Get("item.type").String() == "message" {
					msgDoneStatus = events[i].Get("item.status").String()
				} else if events[i].Get("item.call_id").String() == "call_trunc" {
					toolDoneStatus = events[i].Get("item.status").String()
				}
			case "response.incomplete":
				incompleteEvt = events[i]
			}
		}
		if msgDoneStatus != "completed" || toolDoneStatus != "incomplete" {
			t.Fatalf("output_item.done statuses: msg=%q tool=%q", msgDoneStatus, toolDoneStatus)
		}
		if !incompleteEvt.Exists() || incompleteEvt.Get("response.incomplete_details.reason").String() != "max_output_tokens" {
			t.Fatalf("expected response.incomplete(max_output_tokens), got %s", incompleteEvt.Raw)
		}
		if got := incompleteEvt.Get("response.output.0.status").String(); got != "completed" {
			t.Fatalf("message status in response.incomplete = %q, want completed", got)
		}
		if got := incompleteEvt.Get("response.output.1.status").String(); got != "incomplete" {
			t.Fatalf("tool status in response.incomplete = %q, want incomplete", got)
		}
	})

	t.Run("duplicate normal finish_reason after length preserves incomplete and ignores late delta", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-12","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"length"}]}`,
			`data: {"id":"chatcmpl-12","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"model\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		doneSeen := false
		var incompleteEvt ojson.Result
		for i, name := range names {
			switch name {
			case "response.function_call_arguments.delta":
				if doneSeen {
					t.Fatalf("argument delta arrived after done: %s", events[i].Raw)
				}
			case "response.function_call_arguments.done", "response.output_item.done":
				doneSeen = true
			case "response.completed":
				t.Fatalf("truncated stream was overwritten to response.completed: %s", events[i].Raw)
			case "response.incomplete":
				incompleteEvt = events[i]
			}
		}
		if !incompleteEvt.Exists() || incompleteEvt.Get("response.output.0.arguments").String() != "{" || incompleteEvt.Get("response.output.0.status").String() != "incomplete" {
			t.Fatalf("unexpected response.incomplete: %s", incompleteEvt.Raw)
		}
	})

	t.Run("multi-choice length on choice 0 does not pollute unfinished choice 1 tool call", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-13","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":"length"},{"index":1,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_choice1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":null}]}`,
			`data: [DONE]`,
		}
		names, events, _ := collectStream(t, chunks)
		for i, name := range names {
			switch name {
			case "response.completed", "response.incomplete":
				t.Fatalf("unfinished choice 1 tool call should block terminal event %s: %s", name, events[i].Raw)
			case "response.output_item.done":
				if events[i].Get("item.call_id").String() == "call_choice1" {
					t.Fatalf("choice 1 unfinished tool call inherited choice 0 truncation: %s", events[i].Raw)
				}
			}
		}
	})

	t.Run("unpublished incomplete tool call without identity or finish_reason blocks DONE completion", func(t *testing.T) {
		chunks := []string{
			`data: {"id":"chatcmpl-14","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
			`data: {"id":"chatcmpl-14","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]},"finish_reason":null}]}`,
			`data: [DONE]`,
		}
		names, events, param := collectStream(t, chunks)
		for i, name := range names {
			if name == "response.completed" || name == "response.incomplete" {
				t.Fatalf("unpublished incomplete tool call must block %s: %s", name, events[i].Raw)
			}
		}
		fin, ok := param.(interface{ CanFinalizeResponseStream() bool })
		if !ok || fin.CanFinalizeResponseStream() {
			t.Fatalf("expected CanFinalizeResponseStream() == false for unpublished incomplete tool call")
		}
	})
}

package responses

import (
	"context"
	"strings"
	"testing"
)

func TestConvertOpenAIChatCompletionsResponseToOpenAIResponses_EarlyFinishReasonKeepsPartialToolCallOpen(t *testing.T) {
	request := []byte(`{"model":"compatible-model","input":"fixture","stream":true,"tools":[{"type":"function","name":"probe","parameters":{"type":"object","properties":{"model":{"type":"string"}}}}]}`)

	tests := []struct {
		name   string
		chunks []string
	}{
		{
			name: "continuation repeats finish reason",
			chunks: []string{
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"model\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`,
				"[DONE]",
			},
		},
		{
			name: "continuation without finish reason",
			chunks: []string{
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"probe","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"model\":\"x\"}"}}]},"finish_reason":null}]}`,
				`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"compatible-model","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`,
				"[DONE]",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var param any
			var order []string
			doneArgs := map[string][]string{}
			completed := 0
			for _, c := range tt.chunks {
				for _, ev := range ConvertOpenAIChatCompletionsResponseToOpenAIResponses(context.Background(), "compatible-model", request, request, []byte(c), &param) {
					event, data := parseOpenAIResponsesSSEEvent(t, ev)
					order = append(order, event)
					switch event {
					case "response.function_call_arguments.done":
						doneArgs[event] = append(doneArgs[event], data.Get("arguments").String())
					case "response.output_item.done":
						doneArgs[event] = append(doneArgs[event], data.Get("item.arguments").String())
					case "response.completed":
						completed++
						if got := data.Get("response.output.0.arguments").String(); got != `{"model":"x"}` {
							t.Fatalf("response.completed arguments = %q", got)
						}
					}
				}
			}

			seenDone := false
			for _, event := range order {
				if event == "response.function_call_arguments.done" || event == "response.output_item.done" {
					seenDone = true
				}
				if seenDone && event == "response.function_call_arguments.delta" {
					t.Fatalf("argument delta emitted after done event: %s", strings.Join(order, ", "))
				}
			}
			for _, event := range []string{"response.function_call_arguments.done", "response.output_item.done"} {
				if got := doneArgs[event]; len(got) != 1 || got[0] != `{"model":"x"}` {
					t.Fatalf("%s arguments = %q, want one complete object; events: %s", event, got, strings.Join(order, ", "))
				}
			}
			if completed != 1 {
				t.Fatalf("response.completed count = %d, want 1", completed)
			}
		})
	}
}

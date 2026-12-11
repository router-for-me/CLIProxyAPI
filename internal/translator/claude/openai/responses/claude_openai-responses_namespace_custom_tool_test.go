package responses

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestConvertOpenAIResponsesRequestToClaude_RepairsBareHistoricalNamespaceToolCall(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
			]},
			{"type":"custom_tool_call","call_id":"call_bare_1","name":"exec","input":"pwd"},
			{"type":"custom_tool_call_output","call_id":"call_bare_1","output":"/workspace"}
		]
	}`)

	body, errConvert := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert != nil {
		t.Fatal(errConvert)
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if got := root.Get("messages.0.content.0.name").String(); got != "functions__exec" {
		t.Fatalf("replayed tool_use.name = %q, want functions__exec; output=%s", got, root.Raw)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DoesNotAliasAmbiguousOrDirectBareHistory(t *testing.T) {
	t.Run("direct_wins", func(t *testing.T) {
		raw := []byte(`{
			"model":"claude-test",
			"tools":[{"type":"function","name":"exec","parameters":{"type":"object","properties":{}}}],
			"input":[
				{"type":"additional_tools","role":"developer","tools":[
					{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
				]},
				{"type":"function_call","call_id":"call_dir_1","name":"exec","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_dir_1","output":"ok"}
			]
		}`)
		body, errConvert := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
		if errConvert != nil {
			t.Fatal(errConvert)
		}
		root := util.ParseGJSONBytesNoCopy(body)
		if got := root.Get("messages.0.content.0.name").String(); got != "exec" {
			t.Fatalf("replayed tool_use.name = %q, want exec", got)
		}
	})

	t.Run("multiple_namespaces_ambiguous", func(t *testing.T) {
		raw := []byte(`{
			"model":"claude-test",
			"input":[
				{"type":"additional_tools","role":"developer","tools":[
					{"type":"namespace","name":"ns1","tools":[{"type":"custom","name":"exec"}]},
					{"type":"namespace","name":"ns2","tools":[{"type":"custom","name":"exec"}]}
				]},
				{"type":"custom_tool_call","call_id":"call_amb_1","name":"exec","input":"pwd"},
				{"type":"custom_tool_call_output","call_id":"call_amb_1","output":"ok"}
			]
		}`)
		body, errConvert := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
		if errConvert != nil {
			t.Fatal(errConvert)
		}
		root := util.ParseGJSONBytesNoCopy(body)
		if got := root.Get("messages.0.content.0.name").String(); got != "exec" {
			t.Fatalf("ambiguous replayed tool_use.name = %q, want exec", got)
		}
	})
	t.Run("direct_wins_even_when_allowed_tools_restricts_current_turn_to_namespace", func(t *testing.T) {
		raw := []byte(`{
			"model":"claude-test",
			"tools":[{"type":"function","name":"exec","parameters":{"type":"object","properties":{}}}],
			"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"namespace","name":"functions"}]},
			"input":[
				{"type":"additional_tools","role":"developer","tools":[
					{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
				]},
				{"type":"function_call","call_id":"call_dir_allowed","name":"exec","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_dir_allowed","output":"ok"}
			]
		}`)
		body, errConvert := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
		if errConvert != nil {
			t.Fatal(errConvert)
		}
		root := util.ParseGJSONBytesNoCopy(body)
		if got := root.Get("messages.0.content.0.name").String(); got != "exec" {
			t.Fatalf("replayed tool_use.name under allowed_tools = %q, want exec", got)
		}
	})
}

func TestConvertClaudeResponseToOpenAIResponses_RestoresBareNamespaceCustomToolCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gpt-test",
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
			]},
			{"type":"custom_tool_call","call_id":"call_hist","name":"exec","input":"ls"},
			{"type":"custom_tool_call_output","call_id":"call_hist","output":"ok"}
		]
	}`)

	streamChunks := [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_bare_s","usage":{"input_tokens":1,"output_tokens":0}}}`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_bare_s","name":"exec","input":{}}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"pwd\"}"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"message_stop"}`),
	}
	var param any
	var added, done, completed ojson.Result
	for _, chunk := range streamChunks {
		for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-test", originalRequest, nil, chunk, &param) {
			event, data := parseClaudeResponsesSSEEvent(t, output)
			switch event {
			case "response.output_item.added":
				added = data.Get("item")
			case "response.output_item.done":
				done = data.Get("item")
			case "response.completed":
				completed = data.Get("response.output.0")
			}
		}
	}
	for _, tc := range []struct {
		label string
		item  ojson.Result
	}{
		{"added", added},
		{"done", done},
		{"completed", completed},
	} {
		if got := tc.item.Get("type").String(); got != "custom_tool_call" {
			t.Fatalf("%s type = %q, want custom_tool_call; raw=%s", tc.label, got, tc.item.Raw)
		}
		if got := tc.item.Get("name").String(); got != "exec" {
			t.Fatalf("%s name = %q, want exec", tc.label, got)
		}
		if got := tc.item.Get("namespace").String(); got != "functions" {
			t.Fatalf("%s namespace = %q, want functions", tc.label, got)
		}
		if tc.label != "added" {
			if got := tc.item.Get("input").String(); got != "pwd" {
				t.Fatalf("%s input = %q, want pwd", tc.label, got)
			}
		}
	}

	nonStreamRaw := []byte(strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_bare_ns","usage":{"input_tokens":1,"output_tokens":0}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_bare_ns","name":"exec","input":{}}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"pwd\"}"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_stop"}`,
	}, "\n"))
	nonStream := util.ParseGJSONBytesNoCopy(ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-test", originalRequest, nil, nonStreamRaw, nil))
	item := nonStream.Get("output.0")
	if got := item.Get("type").String(); got != "custom_tool_call" {
		t.Fatalf("non-stream type = %q, want custom_tool_call; raw=%s", got, nonStream.Raw)
	}
	if got := item.Get("name").String(); got != "exec" {
		t.Fatalf("non-stream name = %q, want exec", got)
	}
	if got := item.Get("namespace").String(); got != "functions" {
		t.Fatalf("non-stream namespace = %q, want functions", got)
	}
	if got := item.Get("input").String(); got != "pwd" {
		t.Fatalf("non-stream input = %q, want pwd", got)
	}
}

func TestConvertClaudeResponseToOpenAIResponses_AmbiguousNamespaceDoesNotAliasBareName(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gpt-test",
		"input":[{"type":"additional_tools","role":"developer","tools":[
			{"type":"namespace","name":"ns1","tools":[{"type":"custom","name":"exec"}]},
			{"type":"namespace","name":"ns2","tools":[{"type":"custom","name":"exec"}]}
		]}]
	}`)
	nonStreamRaw := []byte(strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_amb_ns","usage":{"input_tokens":1,"output_tokens":0}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_amb_ns","name":"exec","input":{}}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"pwd\"}"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_stop"}`,
	}, "\n"))
	nonStream := util.ParseGJSONBytesNoCopy(ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-test", originalRequest, nil, nonStreamRaw, nil))
	item := nonStream.Get("output.0")
	if got := item.Get("type").String(); got != "function_call" {
		t.Fatalf("ambiguous non-stream type = %q, want function_call", got)
	}
	if item.Get("namespace").Exists() {
		t.Fatalf("ambiguous non-stream should not guess namespace, got %q", item.Get("namespace").String())
	}
}

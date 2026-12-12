package responses

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestConvertOpenAIResponsesRequestToClaude_RepairsBareHistoricalNamespaceToolCall(t *testing.T) {
	t.Run("custom_tool_call", func(t *testing.T) {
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
	})

	t.Run("function_call", func(t *testing.T) {
		raw := []byte(`{
			"model":"claude-test",
			"tools":[
				{"type":"namespace","name":"functions","tools":[{"type":"function","name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}
			],
			"input":[
				{"type":"function_call","call_id":"call_bare_fn","name":"read_file","arguments":"{\"path\":\"README.md\"}"},
				{"type":"function_call_output","call_id":"call_bare_fn","output":"ok"}
			]
		}`)

		body, errConvert := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
		if errConvert != nil {
			t.Fatal(errConvert)
		}
		root := util.ParseGJSONBytesNoCopy(body)
		if got := root.Get("messages.0.content.0.name").String(); got != "functions__read_file" {
			t.Fatalf("replayed tool_use.name = %q, want functions__read_file; output=%s", got, root.Raw)
		}
	})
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
		if got := tc.item.Get("id").String(); got != "ctc_call_bare_s" {
			t.Fatalf("%s id = %q, want ctc_call_bare_s", tc.label, got)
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
	if got := item.Get("id").String(); got != "ctc_call_bare_ns" {
		t.Fatalf("non-stream id = %q, want ctc_call_bare_ns", got)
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

func TestConvertClaudeResponseToOpenAIResponses_RestoresBareNamespaceApplyPatch(t *testing.T) {
	originalRequest := []byte(`{
		"tools":[
			{"type":"namespace","name":"editor","tools":[
				{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}}
			]}
		]
	}`)
	wantPatch := "*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"

	var param any
	var preview ojson.Result
	var done, completed ojson.Result
	feed := func(chunk []byte) {
		for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-test", originalRequest, nil, chunk, &param) {
			event, data := parseClaudeResponsesSSEEvent(t, output)
			switch event {
			case "response.custom_tool_call_input.delta":
				preview = data
			case "response.output_item.done":
				done = data.Get("item")
			case "response.completed":
				completed = data.Get("response.output.0")
			}
		}
	}
	feed(applyPatchClaudeStart(0, "c_patch", "apply_patch"))
	feed(applyPatchClaudeFragment(0, `{"input":"*** Begin Patch\n*** Add File: a.txt\n+hello\n`))
	if !preview.Exists() || preview.Get("delta").String() != "*** Begin Patch\n*** Add File: a.txt\n+hello\n" {
		t.Fatalf("missing apply_patch delta preview for bare namespaced call: %s", preview.Raw)
	}
	feed(applyPatchClaudeFragment(0, `*** End Patch"}`))
	for _, chunk := range applyPatchClaudeEnd() {
		feed(chunk)
	}
	for _, tc := range []struct {
		label string
		item  ojson.Result
	}{
		{"done", done},
		{"completed", completed},
	} {
		if got := tc.item.Get("type").String(); got != "custom_tool_call" {
			t.Fatalf("%s type = %q, want custom_tool_call; raw=%s", tc.label, got, tc.item.Raw)
		}
		if got := tc.item.Get("name").String(); got != "apply_patch" {
			t.Fatalf("%s name = %q, want apply_patch", tc.label, got)
		}
		if got := tc.item.Get("namespace").String(); got != "editor" {
			t.Fatalf("%s namespace = %q, want editor", tc.label, got)
		}
		if got := tc.item.Get("input").String(); got != wantPatch {
			t.Fatalf("%s input = %q, want %q", tc.label, got, wantPatch)
		}
	}

	nonStreamRaw := []byte(strings.Join([]string{
		string(applyPatchClaudeStart(0, "c_patch_ns", "apply_patch")),
		string(applyPatchClaudeFragment(0, `{"input":"*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"}`)),
		string(applyPatchClaudeEnd()[0]),
		string(applyPatchClaudeEnd()[1]),
	}, "\n"))
	nonStream := util.ParseGJSONBytesNoCopy(ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-test", originalRequest, nil, nonStreamRaw, nil))
	item := nonStream.Get("output.0")
	if got := item.Get("type").String(); got != "custom_tool_call" {
		t.Fatalf("non-stream type = %q, want custom_tool_call; raw=%s", got, nonStream.Raw)
	}
	if got := item.Get("name").String(); got != "apply_patch" {
		t.Fatalf("non-stream name = %q, want apply_patch", got)
	}
	if got := item.Get("namespace").String(); got != "editor" {
		t.Fatalf("non-stream namespace = %q, want editor", got)
	}
	if got := item.Get("input").String(); got != wantPatch {
		t.Fatalf("non-stream input = %q, want %q", got, wantPatch)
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
	chunks := [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_amb_s","usage":{"input_tokens":1,"output_tokens":0}}}`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_amb_s","name":"exec","input":{}}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"pwd\"}"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"message_stop"}`),
	}
	var param any
	var streamCompleted ojson.Result
	for _, chunk := range chunks {
		for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-test", originalRequest, nil, chunk, &param) {
			event, data := parseClaudeResponsesSSEEvent(t, output)
			if event == "response.completed" {
				streamCompleted = data.Get("response.output.0")
			}
		}
	}
	if got := streamCompleted.Get("type").String(); got != "function_call" {
		t.Fatalf("ambiguous stream type = %q, want function_call", got)
	}
	if streamCompleted.Get("namespace").Exists() {
		t.Fatalf("ambiguous stream should not guess namespace, got %q", streamCompleted.Get("namespace").String())
	}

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

func TestSplitResponsesQualifiedFunctionCallFromRequest_ResolvesUniqueBareNamespaceChild(t *testing.T) {
	uniqueRaw := []byte(`{
		"input":[{"type":"additional_tools","tools":[
			{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
		]}]
	}`)
	if name, ns := splitResponsesQualifiedFunctionCallFromRequest(uniqueRaw, "exec", true); name != "exec" || ns != "functions" {
		t.Fatalf("unique bare split = (%q, %q), want (exec, functions)", name, ns)
	}

	ambiguousRaw := []byte(`{
		"input":[{"type":"additional_tools","tools":[
			{"type":"namespace","name":"ns1","tools":[{"type":"custom","name":"exec"}]},
			{"type":"namespace","name":"ns2","tools":[{"type":"custom","name":"exec"}]}
		]}]
	}`)
	if name, ns := splitResponsesQualifiedFunctionCallFromRequest(ambiguousRaw, "exec", true); name != "exec" || ns != "" {
		t.Fatalf("ambiguous bare split = (%q, %q), want (exec, empty)", name, ns)
	}

	directWinsRaw := []byte(`{
		"tools":[{"type":"function","name":"exec"}],
		"input":[{"type":"additional_tools","tools":[
			{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
		]}]
	}`)
	if name, ns := splitResponsesQualifiedFunctionCallFromRequest(directWinsRaw, "exec", true); name != "exec" || ns != "" {
		t.Fatalf("direct wins split = (%q, %q), want (exec, empty)", name, ns)
	}
}

func TestConvertClaudeResponseToOpenAIResponses_BareAndQualifiedApplyPatchUpdatesShareIdentity(t *testing.T) {
	originalRequest := []byte(`{
		"tools":[
			{"type":"namespace","name":"editor","tools":[
				{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}}
			]},
			{"type":"function","name":"other_tool","parameters":{"type":"object","properties":{}}}
		]
	}`)
	wantPatch := "*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"

	for _, tc := range []struct {
		name      string
		firstName string
		nextName  string
	}{
		{name: "bare_then_qualified", firstName: "apply_patch", nextName: "editor__apply_patch"},
		{name: "qualified_then_bare", firstName: "editor__apply_patch", nextName: "apply_patch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks := [][]byte{
				applyPatchClaudeStart(0, "c_same", tc.firstName),
				applyPatchClaudeStart(0, "c_same", tc.nextName),
				applyPatchClaudeFragment(0, `{"input":"*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"}`),
				applyPatchClaudeEnd()[0],
				applyPatchClaudeEnd()[1],
			}

			var param any
			var completed ojson.Result
			for _, chunk := range chunks {
				for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-test", originalRequest, nil, chunk, &param) {
					event, data := parseClaudeResponsesSSEEvent(t, output)
					if event == "response.failed" {
						t.Fatalf("unexpected stream response.failed: %s", data.Raw)
					}
					if event == "response.completed" {
						completed = data.Get("response.output.0")
					}
				}
			}
			if got := completed.Get("type").String(); got != "custom_tool_call" {
				t.Fatalf("stream type = %q, want custom_tool_call; raw=%s", got, completed.Raw)
			}
			if got := completed.Get("name").String(); got != "apply_patch" {
				t.Fatalf("stream name = %q, want apply_patch", got)
			}
			if got := completed.Get("namespace").String(); got != "editor" {
				t.Fatalf("stream namespace = %q, want editor", got)
			}
			if got := completed.Get("input").String(); got != wantPatch {
				t.Fatalf("stream input = %q, want %q", got, wantPatch)
			}

			nonStreamLines := make([]string, 0, len(chunks))
			for _, chunk := range chunks {
				nonStreamLines = append(nonStreamLines, string(chunk))
			}
			nonStream := util.ParseGJSONBytesNoCopy(ConvertClaudeResponseToOpenAIResponsesNonStream(
				context.Background(), "claude-test", originalRequest, nil, []byte(strings.Join(nonStreamLines, "\n")), nil,
			))
			if got := nonStream.Get("status").String(); got != "completed" {
				t.Fatalf("non-stream status = %q, want completed; raw=%s", got, nonStream.Raw)
			}
			item := nonStream.Get("output.0")
			if got := item.Get("type").String(); got != "custom_tool_call" {
				t.Fatalf("non-stream type = %q, want custom_tool_call; raw=%s", got, nonStream.Raw)
			}
			if got := item.Get("name").String(); got != "apply_patch" {
				t.Fatalf("non-stream name = %q, want apply_patch", got)
			}
			if got := item.Get("namespace").String(); got != "editor" {
				t.Fatalf("non-stream namespace = %q, want editor", got)
			}
			if got := item.Get("input").String(); got != wantPatch {
				t.Fatalf("non-stream input = %q, want %q", got, wantPatch)
			}
		})
	}

	t.Run("different_tool_still_conflicts", func(t *testing.T) {
		chunks := [][]byte{
			applyPatchClaudeStart(0, "c_diff_tool", "apply_patch"),
			applyPatchClaudeStart(0, "c_diff_tool", "other_tool"),
			applyPatchClaudeEnd()[0],
			applyPatchClaudeEnd()[1],
		}
		var param any
		failedStream := false
		for _, chunk := range chunks {
			for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-test", originalRequest, nil, chunk, &param) {
				event, _ := parseClaudeResponsesSSEEvent(t, output)
				if event == "response.failed" {
					failedStream = true
				}
			}
		}
		if !failedStream {
			t.Fatal("expected stream response.failed for conflicting tool name")
		}
		nonStreamLines := make([]string, 0, len(chunks))
		for _, chunk := range chunks {
			nonStreamLines = append(nonStreamLines, string(chunk))
		}
		nonStream := util.ParseGJSONBytesNoCopy(ConvertClaudeResponseToOpenAIResponsesNonStream(
			context.Background(), "claude-test", originalRequest, nil, []byte(strings.Join(nonStreamLines, "\n")), nil,
		))
		if got := nonStream.Get("status").String(); got != "failed" {
			t.Fatalf("non-stream status = %q, want failed; raw=%s", got, nonStream.Raw)
		}
	})

	t.Run("different_call_id_still_conflicts", func(t *testing.T) {
		chunks := [][]byte{
			applyPatchClaudeStart(0, "c_id_1", "apply_patch"),
			applyPatchClaudeStart(0, "c_id_2", "editor__apply_patch"),
			applyPatchClaudeEnd()[0],
			applyPatchClaudeEnd()[1],
		}
		var param any
		failedStream := false
		for _, chunk := range chunks {
			for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-test", originalRequest, nil, chunk, &param) {
				event, _ := parseClaudeResponsesSSEEvent(t, output)
				if event == "response.failed" {
					failedStream = true
				}
			}
		}
		if !failedStream {
			t.Fatal("expected stream response.failed for conflicting call ID")
		}
		nonStreamLines := make([]string, 0, len(chunks))
		for _, chunk := range chunks {
			nonStreamLines = append(nonStreamLines, string(chunk))
		}
		nonStream := util.ParseGJSONBytesNoCopy(ConvertClaudeResponseToOpenAIResponsesNonStream(
			context.Background(), "claude-test", originalRequest, nil, []byte(strings.Join(nonStreamLines, "\n")), nil,
		))
		if got := nonStream.Get("status").String(); got != "failed" {
			t.Fatalf("non-stream status = %q, want failed; raw=%s", got, nonStream.Raw)
		}
	})
}

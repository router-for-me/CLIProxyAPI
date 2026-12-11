package chat_completions

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
)

func TestConvertOpenAIRequestToCodex_MaxOutputTokens(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no limit", `{}`, ""},
		{"max_tokens", `{"max_tokens":1024}`, "1024"},
		{"max_completion_tokens", `{"max_completion_tokens":2048}`, "2048"},
		{"max_output_tokens fallback", `{"max_output_tokens":4096}`, "4096"},
		{"completion limit takes precedence", `{"max_completion_tokens":1024,"max_tokens":2048,"max_output_tokens":4096}`, "1024"},
		{"max_tokens takes precedence over output limit", `{"max_tokens":1024,"max_output_tokens":2048}`, "1024"},
		{"invalid completion limit skipped", `{"max_completion_tokens":"1024","max_tokens":2048}`, "2048"},
		{"null completion limit skipped", `{"max_completion_tokens":null,"max_tokens":2048}`, "2048"},
		{"invalid legacy limits skipped", `{"max_completion_tokens":false,"max_tokens":{},"max_output_tokens":4096}`, "4096"},
		{"zero takes precedence", `{"max_completion_tokens":0,"max_tokens":2048}`, "0"},
		{"non-numeric limits ignored", `{"max_completion_tokens":"1024","max_tokens":null,"max_output_tokens":true}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errConvert := ConvertOpenAIRequestToCodex("codex-test", []byte(tt.input), false)
			if errConvert != nil {
				t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "max_output_tokens").Raw; got != tt.want {
				t.Fatalf("max_output_tokens = %q, want %q; output=%s", got, tt.want, out)
			}
			for _, path := range []string{"max_completion_tokens", "max_tokens"} {
				if ojson.GetBytesNoCopy(out, path).Exists() {
					t.Fatalf("%s should not be forwarded; output=%s", path, out)
				}
			}
		})
	}
}

// Basic tool-call: system + user + assistant(tool_calls, no content) + tool result.
// Expects developer msg + user msg + function_call + function_call_output.
// No empty assistant message should appear between user and function_call.
func TestToolCallSimple(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": "What is the weather in Paris?"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "get_weather",
							"arguments": "{\"city\":\"Paris\"}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"content": "sunny, 22C"
			}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "get_weather",
					"description": "Get weather for a city",
					"parameters": {"type": "object", "properties": {"city": {"type": "string"}}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()
	if len(items) != 4 {
		t.Fatalf("expected 4 input items, got %d: %s", len(items), ojson.Get(result, "input").Raw)
	}

	// system -> developer
	if items[0].Get("type").String() != "message" {
		t.Errorf("item 0: expected type 'message', got '%s'", items[0].Get("type").String())
	}
	if items[0].Get("role").String() != "developer" {
		t.Errorf("item 0: expected role 'developer', got '%s'", items[0].Get("role").String())
	}

	// user
	if items[1].Get("type").String() != "message" {
		t.Errorf("item 1: expected type 'message', got '%s'", items[1].Get("type").String())
	}
	if items[1].Get("role").String() != "user" {
		t.Errorf("item 1: expected role 'user', got '%s'", items[1].Get("role").String())
	}

	// function_call, not an empty assistant msg
	if items[2].Get("type").String() != "function_call" {
		t.Errorf("item 2: expected type 'function_call', got '%s'", items[2].Get("type").String())
	}
	if items[2].Get("call_id").String() != "call_1" {
		t.Errorf("item 2: expected call_id 'call_1', got '%s'", items[2].Get("call_id").String())
	}
	if items[2].Get("name").String() != "get_weather" {
		t.Errorf("item 2: expected name 'get_weather', got '%s'", items[2].Get("name").String())
	}
	if items[2].Get("arguments").String() != `{"city":"Paris"}` {
		t.Errorf("item 2: unexpected arguments: %s", items[2].Get("arguments").String())
	}

	// function_call_output
	if items[3].Get("type").String() != "function_call_output" {
		t.Errorf("item 3: expected type 'function_call_output', got '%s'", items[3].Get("type").String())
	}
	if items[3].Get("call_id").String() != "call_1" {
		t.Errorf("item 3: expected call_id 'call_1', got '%s'", items[3].Get("call_id").String())
	}
	if items[3].Get("output").String() != "sunny, 22C" {
		t.Errorf("item 3: expected output 'sunny, 22C', got '%s'", items[3].Get("output").String())
	}
}

// Assistant has both text content and tool_calls — the message should
// be emitted (non-empty content), followed by function_call items.
func TestToolCallWithContent(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "What is the weather?"},
			{
				"role": "assistant",
				"content": "Let me check the weather for you.",
				"tool_calls": [
					{
						"id": "call_abc",
						"type": "function",
						"function": {
							"name": "get_weather",
							"arguments": "{}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_abc",
				"content": "rainy, 15C"
			}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "get_weather",
					"description": "Get weather",
					"parameters": {"type": "object", "properties": {}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()
	// user + assistant(with content) + function_call + function_call_output
	if len(items) != 4 {
		t.Fatalf("expected 4 input items, got %d: %s", len(items), ojson.Get(result, "input").Raw)
	}

	if items[0].Get("role").String() != "user" {
		t.Errorf("item 0: expected role 'user', got '%s'", items[0].Get("role").String())
	}

	// assistant with content — should be kept
	if items[1].Get("type").String() != "message" {
		t.Errorf("item 1: expected type 'message', got '%s'", items[1].Get("type").String())
	}
	if items[1].Get("role").String() != "assistant" {
		t.Errorf("item 1: expected role 'assistant', got '%s'", items[1].Get("role").String())
	}
	contentParts := items[1].Get("content").Array()
	if len(contentParts) == 0 {
		t.Errorf("item 1: assistant message should have content parts")
	}

	if items[2].Get("type").String() != "function_call" {
		t.Errorf("item 2: expected type 'function_call', got '%s'", items[2].Get("type").String())
	}
	if items[2].Get("call_id").String() != "call_abc" {
		t.Errorf("item 2: expected call_id 'call_abc', got '%s'", items[2].Get("call_id").String())
	}

	if items[3].Get("type").String() != "function_call_output" {
		t.Errorf("item 3: expected type 'function_call_output', got '%s'", items[3].Get("type").String())
	}
	if items[3].Get("call_id").String() != "call_abc" {
		t.Errorf("item 3: expected call_id 'call_abc', got '%s'", items[3].Get("call_id").String())
	}
}

func TestToolCallOutputWithMultimodalContent(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Show me the generated result."},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{
						"id": "call_output_1",
						"type": "function",
						"function": {"name": "render_output", "arguments": "{}"}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_output_1",
				"content": [
					{"type":"text","text":"Rendered result attached."},
					{"type":"image_url","image_url":{"url":"https://example.com/generated.png","detail":"high"}},
					{"type":"image_url","image_url":{"file_id":"file-img-123"}},
					{"type":"file","file":{"file_id":"file-doc-123","filename":"doc.pdf"}},
					{"type":"file","file":{"file_data":"SGVsbG8=","filename":"inline.txt"}},
					{"type":"file","file":{"file_url":"https://example.com/report.pdf","filename":"report.pdf"}}
				]
			}
		],
		"tools": [
			{
				"type": "function",
				"function": {"name": "render_output", "description": "Render output", "parameters": {"type": "object", "properties": {}}}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	output := ojson.Get(result, "input.2.output")
	if !output.IsArray() {
		t.Fatalf("expected tool output to be an array, got: %s", output.Raw)
	}

	parts := output.Array()
	if len(parts) != 6 {
		t.Fatalf("expected 6 output parts, got %d: %s", len(parts), output.Raw)
	}
	if parts[0].Get("type").String() != "input_text" || parts[0].Get("text").String() != "Rendered result attached." {
		t.Fatalf("part 0: expected input_text with rendered text, got %s", parts[0].Raw)
	}
	if parts[1].Get("type").String() != "input_image" {
		t.Fatalf("part 1: expected input_image, got %s", parts[1].Raw)
	}
	if parts[1].Get("image_url").String() != "https://example.com/generated.png" {
		t.Errorf("part 1: unexpected image_url %s", parts[1].Get("image_url").String())
	}
	if parts[1].Get("detail").String() != "high" {
		t.Errorf("part 1: unexpected detail %s", parts[1].Get("detail").String())
	}
	if parts[2].Get("type").String() != "input_image" || parts[2].Get("file_id").String() != "file-img-123" {
		t.Fatalf("part 2: expected file_id-backed input_image, got %s", parts[2].Raw)
	}
	if parts[3].Get("type").String() != "input_file" || parts[3].Get("file_id").String() != "file-doc-123" {
		t.Fatalf("part 3: expected file_id-backed input_file, got %s", parts[3].Raw)
	}
	if parts[3].Get("filename").String() != "doc.pdf" {
		t.Errorf("part 3: unexpected filename %s", parts[3].Get("filename").String())
	}
	if parts[4].Get("type").String() != "input_file" || parts[4].Get("file_data").String() != "SGVsbG8=" {
		t.Fatalf("part 4: expected file_data-backed input_file, got %s", parts[4].Raw)
	}
	if parts[5].Get("type").String() != "input_file" || parts[5].Get("file_url").String() != "https://example.com/report.pdf" {
		t.Fatalf("part 5: expected file_url-backed input_file, got %s", parts[5].Raw)
	}
}

func TestToolCallOutputWithStringifiedImageContent(t *testing.T) {
	tests := []struct {
		name         string
		content      string
		imageIndex   int
		expectedURL  string
		expectedText string
		detail       string
	}{
		{
			name:         "Codex input image",
			content:      `"[{\"type\":\"input_text\",\"text\":\"Captured screenshot.\"},{\"detail\":\"original\",\"image_url\":\"data:image/png;base64,AA==\",\"type\":\"input_image\"}]"`,
			imageIndex:   1,
			expectedURL:  "data:image/png;base64,AA==",
			expectedText: "Captured screenshot.",
			detail:       "original",
		},
		{
			name:        "OpenAI image URL",
			content:     `"[{\"type\":\"image_url\",\"image_url\":{\"url\":\"https://example.com/generated.png\",\"detail\":\"high\"}}]"`,
			imageIndex:  0,
			expectedURL: "https://example.com/generated.png",
			detail:      "high",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{
				"model": "gpt-5.6-sol",
				"messages": [
					{"role": "user", "content": "Inspect the screenshot."},
					{
						"role": "assistant",
						"content": null,
						"tool_calls": [
							{"id": "call_screenshot", "type": "function", "function": {"name": "view_image", "arguments": "{}"}}
						]
					},
					{
						"role": "tool",
						"tool_call_id": "call_screenshot",
						"content": ` + tt.content + `
					}
				],
				"tools": [
					{"type": "function", "function": {"name": "view_image", "parameters": {"type": "object", "properties": {}}}}
				]
			}`)

			out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
			output := ojson.GetBytesNoCopy(out, "input.2.output")
			if !output.IsArray() {
				t.Fatalf("expected stringified image output to be an array, got: %s", output.Raw)
			}
			parts := output.Array()
			if len(parts) <= tt.imageIndex {
				t.Fatalf("expected image part at index %d, got: %s", tt.imageIndex, output.Raw)
			}
			imagePart := parts[tt.imageIndex]
			if imagePart.Get("type").String() != "input_image" {
				t.Fatalf("expected input_image, got: %s", imagePart.Raw)
			}
			if imagePart.Get("image_url").String() != tt.expectedURL {
				t.Fatalf("expected image URL %q, got: %s", tt.expectedURL, imagePart.Raw)
			}
			if imagePart.Get("detail").String() != tt.detail {
				t.Fatalf("expected detail %q, got: %s", tt.detail, imagePart.Raw)
			}
			if tt.expectedText != "" && (parts[0].Get("type").String() != "input_text" || parts[0].Get("text").String() != tt.expectedText) {
				t.Fatalf("expected input_text %q, got: %s", tt.expectedText, parts[0].Raw)
			}
		})
	}
}

func TestToolCallOutputKeepsNonImageStrings(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		expectedOutput string
	}{
		{name: "plain text", content: `"plain output"`, expectedOutput: "plain output"},
		{name: "JSON object", content: `"{\"status\":\"ok\"}"`, expectedOutput: `{"status":"ok"}`},
		{name: "text-only array", content: `"[{\"type\":\"input_text\",\"text\":\"still text\"}]"`, expectedOutput: `[{"type":"input_text","text":"still text"}]`},
		{name: "invalid image array", content: `"[{\"type\":\"input_image\",\"detail\":\"low\"}]"`, expectedOutput: `[{"type":"input_image","detail":"low"}]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{
				"model": "gpt-5.6-sol",
				"messages": [
					{"role": "user", "content": "Check tool output."},
					{
						"role": "assistant",
						"content": null,
						"tool_calls": [
							{"id": "call_output", "type": "function", "function": {"name": "inspect", "arguments": "{}"}}
						]
					},
					{"role": "tool", "tool_call_id": "call_output", "content": ` + tt.content + `}
				],
				"tools": [
					{"type": "function", "function": {"name": "inspect", "parameters": {"type": "object", "properties": {}}}}
				]
			}`)

			out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
			output := ojson.GetBytesNoCopy(out, "input.2.output")
			if output.Type != ojson.String {
				t.Fatalf("expected output to remain a string, got: %s", output.Raw)
			}
			if output.String() != tt.expectedOutput {
				t.Fatalf("expected output %q, got %q", tt.expectedOutput, output.String())
			}
		})
	}
}

func TestToolCallOutputFallsBackForInvalidStructuredParts(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Check tool output."},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{"id": "call_invalid_parts", "type": "function", "function": {"name": "inspect", "arguments": "{}"}}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_invalid_parts",
				"content": [
					{"type":"image_url","image_url":{"detail":"low"}},
					{"type":"file","file":{"filename":"orphan.txt"}},
					{"type":"unknown_type","foo":"bar","nested":{"a":1}}
				]
			}
		],
		"tools": [
			{"type": "function", "function": {"name": "inspect", "description": "Inspect", "parameters": {"type": "object", "properties": {}}}}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	parts := ojson.Get(result, "input.2.output").Array()
	if len(parts) != 3 {
		t.Fatalf("expected 3 output parts, got %d: %s", len(parts), ojson.Get(result, "input.2.output").Raw)
	}

	expectedFallbacks := []string{
		`{"type":"image_url","image_url":{"detail":"low"}}`,
		`{"type":"file","file":{"filename":"orphan.txt"}}`,
		`{"type":"unknown_type","foo":"bar","nested":{"a":1}}`,
	}
	for i, expectedFallback := range expectedFallbacks {
		if parts[i].Get("type").String() != "input_text" {
			t.Fatalf("part %d: expected input_text fallback, got %s", i, parts[i].Raw)
		}
		if parts[i].Get("text").String() != expectedFallback {
			t.Fatalf("part %d: expected fallback %s, got %s", i, expectedFallback, parts[i].Get("text").String())
		}
	}
}

func TestToolCallOutputWithNonStringJSONContent(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		expectedOutput string
	}{
		{name: "null", content: `null`, expectedOutput: `null`},
		{name: "object", content: `{"status":"ok","count":2}`, expectedOutput: `{"status":"ok","count":2}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{
				"model": "gpt-4o",
				"messages": [
					{"role": "user", "content": "Check tool output."},
					{
						"role": "assistant",
						"content": null,
						"tool_calls": [
							{"id": "call_json", "type": "function", "function": {"name": "inspect", "arguments": "{}"}}
						]
					},
					{
						"role": "tool",
						"tool_call_id": "call_json",
						"content": ` + tt.content + `
					}
				],
				"tools": [
					{"type": "function", "function": {"name": "inspect", "description": "Inspect", "parameters": {"type": "object", "properties": {}}}}
				]
			}`)

			out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
			result := string(out)

			output := ojson.Get(result, "input.2.output")
			if !output.Exists() {
				t.Fatalf("expected output field to exist: %s", ojson.Get(result, "input.2").Raw)
			}
			if output.String() != tt.expectedOutput {
				t.Fatalf("expected output %s, got %s", tt.expectedOutput, output.String())
			}
		})
	}
}

func TestConvertOpenAIRequestToCodexPreservesInputAudio(t *testing.T) {
	input := []byte(`{
		"model": "gpt-5.5",
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Transcribe this audio verbatim."},
					{"type": "input_audio", "input_audio": {"data": "SUQzBA==", "format": "mp3"}}
				]
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.5", input, true)
	parts := ojson.GetBytesNoCopy(out, "input.0.content").Array()
	if len(parts) != 2 {
		t.Fatalf("expected 2 content parts, got %d: %s", len(parts), ojson.GetBytesNoCopy(out, "input.0.content").Raw)
	}
	if parts[0].Get("type").String() != "input_text" || parts[0].Get("text").String() != "Transcribe this audio verbatim." {
		t.Fatalf("part 0: expected input_text with prompt text, got %s", parts[0].Raw)
	}
	if parts[1].Get("type").String() != "input_audio" {
		t.Fatalf("part 1: expected input_audio, got %s", parts[1].Raw)
	}
	if parts[1].Get("input_audio.data").String() != "SUQzBA==" {
		t.Fatalf("part 1: expected nested audio data to be preserved, got %s", parts[1].Raw)
	}
	if parts[1].Get("input_audio.format").String() != "mp3" {
		t.Fatalf("part 1: expected nested audio format mp3, got %s", parts[1].Raw)
	}
}

// Parallel tool calls: assistant invokes 3 tools at once, all call_ids
// and outputs must be translated and paired correctly.
func TestMultipleToolCalls(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Compare weather in Paris, London and Tokyo"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{
						"id": "call_paris",
						"type": "function",
						"function": {
							"name": "get_weather",
							"arguments": "{\"city\":\"Paris\"}"
						}
					},
					{
						"id": "call_london",
						"type": "function",
						"function": {
							"name": "get_weather",
							"arguments": "{\"city\":\"London\"}"
						}
					},
					{
						"id": "call_tokyo",
						"type": "function",
						"function": {
							"name": "get_weather",
							"arguments": "{\"city\":\"Tokyo\"}"
						}
					}
				]
			},
			{"role": "tool", "tool_call_id": "call_paris", "content": "sunny, 22C"},
			{"role": "tool", "tool_call_id": "call_london", "content": "cloudy, 14C"},
			{"role": "tool", "tool_call_id": "call_tokyo", "content": "humid, 28C"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "get_weather",
					"description": "Get weather",
					"parameters": {"type": "object", "properties": {"city": {"type": "string"}}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()
	// user + 3 function_call + 3 function_call_output = 7
	if len(items) != 7 {
		t.Fatalf("expected 7 input items, got %d: %s", len(items), ojson.Get(result, "input").Raw)
	}

	if items[0].Get("role").String() != "user" {
		t.Errorf("item 0: expected role 'user', got '%s'", items[0].Get("role").String())
	}

	expectedCallIDs := []string{"call_paris", "call_london", "call_tokyo"}
	for i, expectedID := range expectedCallIDs {
		idx := i + 1
		if items[idx].Get("type").String() != "function_call" {
			t.Errorf("item %d: expected type 'function_call', got '%s'", idx, items[idx].Get("type").String())
		}
		if items[idx].Get("call_id").String() != expectedID {
			t.Errorf("item %d: expected call_id '%s', got '%s'", idx, expectedID, items[idx].Get("call_id").String())
		}
	}

	expectedOutputs := []string{"sunny, 22C", "cloudy, 14C", "humid, 28C"}
	for i, expectedOutput := range expectedOutputs {
		idx := i + 4
		if items[idx].Get("type").String() != "function_call_output" {
			t.Errorf("item %d: expected type 'function_call_output', got '%s'", idx, items[idx].Get("type").String())
		}
		if items[idx].Get("call_id").String() != expectedCallIDs[i] {
			t.Errorf("item %d: expected call_id '%s', got '%s'", idx, expectedCallIDs[i], items[idx].Get("call_id").String())
		}
		if items[idx].Get("output").String() != expectedOutput {
			t.Errorf("item %d: expected output '%s', got '%s'", idx, expectedOutput, items[idx].Get("output").String())
		}
	}
}

// Regression test for #2132: tool-call-only assistant messages (content:null)
// must not produce an empty message item in the translated output.
func TestNoSpuriousEmptyAssistantMessage(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Call a tool"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{
						"id": "call_x",
						"type": "function",
						"function": {"name": "do_thing", "arguments": "{}"}
					}
				]
			},
			{"role": "tool", "tool_call_id": "call_x", "content": "done"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "do_thing",
					"description": "Do a thing",
					"parameters": {"type": "object", "properties": {}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()

	for i, item := range items {
		typ := item.Get("type").String()
		role := item.Get("role").String()
		if typ == "message" && role == "assistant" {
			contentArr := item.Get("content").Array()
			if len(contentArr) == 0 {
				t.Errorf("item %d: empty assistant message breaks call_id matching. item: %s", i, item.Raw)
			}
		}
	}

	// should be exactly: user + function_call + function_call_output
	if len(items) != 3 {
		t.Fatalf("expected 3 input items (user + function_call + function_call_output), got %d: %s", len(items), ojson.Get(result, "input").Raw)
	}
	if items[0].Get("type").String() != "message" || items[0].Get("role").String() != "user" {
		t.Errorf("item 0: expected user message")
	}
	if items[1].Get("type").String() != "function_call" {
		t.Errorf("item 1: expected function_call, got %s", items[1].Get("type").String())
	}
	if items[2].Get("type").String() != "function_call_output" {
		t.Errorf("item 2: expected function_call_output, got %s", items[2].Get("type").String())
	}
}

// Two rounds of tool calling in one conversation, with a text reply in between.
func TestMultiTurnToolCalling(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Weather in Paris?"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [{"id": "call_r1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\":\"Paris\"}"}}]
			},
			{"role": "tool", "tool_call_id": "call_r1", "content": "sunny"},
			{"role": "assistant", "content": "It is sunny in Paris."},
			{"role": "user", "content": "And London?"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [{"id": "call_r2", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\":\"London\"}"}}]
			},
			{"role": "tool", "tool_call_id": "call_r2", "content": "rainy"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "get_weather",
					"description": "Get weather",
					"parameters": {"type": "object", "properties": {"city": {"type": "string"}}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()
	// user, func_call(r1), func_output(r1), assistant text, user, func_call(r2), func_output(r2)
	if len(items) != 7 {
		t.Fatalf("expected 7 input items, got %d: %s", len(items), ojson.Get(result, "input").Raw)
	}

	for i, item := range items {
		if item.Get("type").String() == "message" && item.Get("role").String() == "assistant" {
			if len(item.Get("content").Array()) == 0 {
				t.Errorf("item %d: unexpected empty assistant message", i)
			}
		}
	}

	// round 1
	if items[1].Get("type").String() != "function_call" {
		t.Errorf("item 1: expected function_call, got %s", items[1].Get("type").String())
	}
	if items[1].Get("call_id").String() != "call_r1" {
		t.Errorf("item 1: expected call_id 'call_r1', got '%s'", items[1].Get("call_id").String())
	}
	if items[2].Get("type").String() != "function_call_output" {
		t.Errorf("item 2: expected function_call_output, got %s", items[2].Get("type").String())
	}

	// text reply between rounds
	if items[3].Get("type").String() != "message" || items[3].Get("role").String() != "assistant" {
		t.Errorf("item 3: expected assistant message, got type=%s role=%s", items[3].Get("type").String(), items[3].Get("role").String())
	}

	// round 2
	if items[5].Get("type").String() != "function_call" {
		t.Errorf("item 5: expected function_call, got %s", items[5].Get("type").String())
	}
	if items[5].Get("call_id").String() != "call_r2" {
		t.Errorf("item 5: expected call_id 'call_r2', got '%s'", items[5].Get("call_id").String())
	}
	if items[6].Get("type").String() != "function_call_output" {
		t.Errorf("item 6: expected function_call_output, got %s", items[6].Get("type").String())
	}
}

// Tool names over 64 chars get shortened, call_id stays the same.
func TestToolNameShortening(t *testing.T) {
	longName := "a_very_long_tool_name_that_exceeds_sixty_four_characters_limit_here_test"
	if len(longName) <= 64 {
		t.Fatalf("test setup error: name must be > 64 chars, got %d", len(longName))
	}

	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Do it"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{
						"id": "call_long",
						"type": "function",
						"function": {
							"name": "` + longName + `",
							"arguments": "{}"
						}
					}
				]
			},
			{"role": "tool", "tool_call_id": "call_long", "content": "ok"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "` + longName + `",
					"description": "A tool with a very long name",
					"parameters": {"type": "object", "properties": {}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()

	// find function_call
	var funcCallItem ojson.Result
	for _, item := range items {
		if item.Get("type").String() == "function_call" {
			funcCallItem = item
			break
		}
	}

	if !funcCallItem.Exists() {
		t.Fatal("no function_call item found in output")
	}

	// call_id unchanged
	if funcCallItem.Get("call_id").String() != "call_long" {
		t.Errorf("call_id changed: expected 'call_long', got '%s'", funcCallItem.Get("call_id").String())
	}

	// name must be truncated
	translatedName := funcCallItem.Get("name").String()
	if translatedName == longName {
		t.Errorf("tool name was NOT shortened: still '%s'", translatedName)
	}
	if len(translatedName) > 64 {
		t.Errorf("shortened name still > 64 chars: len=%d name='%s'", len(translatedName), translatedName)
	}
}

func TestNestedCustomToolDeclaration(t *testing.T) {
	for _, tt := range []struct {
		name   string
		format string
		want   string
	}{
		{"grammar", `,"format":{"type":"grammar","grammar":{"syntax":"lark","definition":"start: patch"}}`, `{"type":"grammar","syntax":"lark","definition":"start: patch"}`},
		{"text", `,"format":{"type":"text"}`, `{"type":"text"}`},
		{"default", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{
				"messages":[
					{"role":"assistant","tool_calls":[{"id":"call_patch","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"patch\"}"}}]},
					{"role":"tool","tool_call_id":"call_patch","content":"done"}
				],
				"tools":[
					{"type":"function","function":{"name":"bash"}},
					{"type":"function","function":{"name":"read_bash"}},
					{"type":"function","function":{"name":"stop_bash"}},
					{"type":"function","function":{"name":"list_bash"}},
					{"type":"custom","custom":{"name":"apply_patch","description":"Edit files"` + tt.format + `}}
				],
				"tool_choice":{"type":"custom","custom":{"name":"apply_patch"}}
			}`)
			out, errConvert := ConvertOpenAIRequestToCodex("codex-test", input, true)
			if errConvert != nil {
				t.Fatal(errConvert)
			}
			tool := ojson.GetBytesNoCopy(out, "tools.4")
			if tool.Get("custom").Exists() {
				t.Fatalf("unknown parameter tools[4].custom would be sent upstream: %s", tool.Raw)
			}
			if tool.Get("type").String() != "custom" || tool.Get("name").String() != "apply_patch" || tool.Get("description").String() != "Edit files" {
				t.Fatalf("unexpected custom declaration: %s", tool.Raw)
			}
			if got, want := tool.Get("format").Value(), ojson.Parse(tt.want).Value(); !reflect.DeepEqual(got, want) {
				t.Fatalf("format = %v, want %v", got, want)
			}
			if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != "apply_patch" {
				t.Fatalf("tool_choice.name = %q, want apply_patch", got)
			}
			if got := ojson.GetBytesNoCopy(out, "input.0.type").String(); got != "custom_tool_call" {
				t.Fatalf("history call type = %q, want custom_tool_call", got)
			}
			if got := ojson.GetBytesNoCopy(out, "input.0.input").String(); got != "patch" {
				t.Fatalf("history input = %q, want patch", got)
			}
			if got := ojson.GetBytesNoCopy(out, "input.1.type").String(); got != "custom_tool_call_output" {
				t.Fatalf("history output type = %q, want custom_tool_call_output", got)
			}
		})
	}
}

func TestNestedCustomToolNameShortening(t *testing.T) {
	name := strings.Repeat("custom_tool_", 7)
	input := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_long","type":"function","function":{"name":"` + name + `","arguments":"raw"}}]},{"role":"tool","tool_call_id":"call_long","content":"ok"}],"tools":[{"type":"custom","custom":{"name":"` + name + `"}}],"tool_choice":{"type":"custom","custom":{"name":"` + name + `"}}}`)
	out, errConvert := ConvertOpenAIRequestToCodex("codex-test", input, true)
	if errConvert != nil {
		t.Fatal(errConvert)
	}
	shortName := ojson.GetBytesNoCopy(out, "tools.0.name").String()
	if shortName == "" || shortName == name || len(shortName) > 64 {
		t.Fatalf("unexpected shortened custom name: %q", shortName)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != shortName {
		t.Fatalf("tool_choice.name = %q, want %q", got, shortName)
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.type").String(); got != "custom_tool_call" {
		t.Fatalf("input.0.type = %q, want custom_tool_call", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.name").String(); got != shortName {
		t.Fatalf("input.0.name = %q, want %q", got, shortName)
	}
	if got := buildReverseMapFromOriginalOpenAI(input)[shortName]; got != name {
		t.Fatalf("reverse mapping = %q, want %q", got, name)
	}
}

func TestCustomToolNameShortening(t *testing.T) {
	longName := "a_very_long_custom_tool_name_that_exceeds_sixty_four_characters_limit_test"
	if len(longName) <= 64 {
		t.Fatalf("test setup error: name must be > 64 chars, got %d", len(longName))
	}

	input := []byte(`{
		"messages": [
			{"role":"user","content":"Apply the patch."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_custom_long","type":"function","function":{"name":"` + longName + `","arguments":"patch"}}
			]},
			{"role":"tool","tool_call_id":"call_custom_long","content":"patched"}
		],
		"tools": [
			{"type":"custom","name":"` + longName + `","description":"Apply a patch."}
		],
		"tool_choice":{"type":"custom","name":"` + longName + `"}
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 3 {
		t.Fatalf("expected user, custom call, and custom output, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[1].Get("type").String(); got != "custom_tool_call" {
		t.Fatalf("expected custom_tool_call, got %s", items[1].Raw)
	}
	shortName := items[1].Get("name").String()
	if shortName == longName || len(shortName) > 64 {
		t.Fatalf("expected shortened custom tool name, got %q", shortName)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != shortName {
		t.Fatalf("expected custom declaration name %q, got %q", shortName, got)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "custom" {
		t.Fatalf("expected custom tool choice, got %s", ojson.GetBytesNoCopy(out, "tool_choice").Raw)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != shortName {
		t.Fatalf("expected shortened custom tool choice name %q, got %q", shortName, got)
	}
	if got := items[2].Get("type").String(); got != "custom_tool_call_output" {
		t.Fatalf("expected custom_tool_call_output, got %s", items[2].Raw)
	}
	if got := buildReverseMapFromOriginalOpenAI(input)[shortName]; got != longName {
		t.Fatalf("expected reverse name mapping to %q, got %q", longName, got)
	}
}

func TestCustomToolShortNameCollisionPreservesFunctionFamily(t *testing.T) {
	customName := "a_very_long_custom_tool_name_that_exceeds_sixty_four_characters_limit_test"
	functionName := shortenNameIfNeeded(customName)
	input := []byte(`{
		"messages": [
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_function","type":"function","function":{"name":"` + functionName + `","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_function","content":"done"}
		],
		"tools": [
			{"type":"custom","name":"` + customName + `","description":"Custom tool."},
			{"type":"function","function":{"name":"` + functionName + `","parameters":{"type":"object"}}}
		],
		"tool_choice":{"type":"function","function":{"name":"` + functionName + `"}}
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 2 {
		t.Fatalf("expected function call and output, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[0].Get("type").String(); got != "function_call" {
		t.Fatalf("expected colliding original function name to remain function_call, got %s", items[0].Raw)
	}
	if got := items[1].Get("type").String(); got != "function_call_output" {
		t.Fatalf("expected colliding function output to remain function_call_output, got %s", items[1].Raw)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "function" {
		t.Fatalf("expected colliding function choice to remain function, got %s", ojson.GetBytesNoCopy(out, "tool_choice").Raw)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != ojson.GetBytesNoCopy(out, "tools.1.name").String() {
		t.Fatalf("expected function choice name to match translated declaration, got %s", ojson.GetBytesNoCopy(out, "tool_choice").Raw)
	}
}

func TestSameNameCustomAndFunctionDefaultsToFunctionFamily(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_shared","type":"function","function":{"name":"shared_tool","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_shared","content":"done"}
		],
		"tools": [
			{"type":"custom","name":"shared_tool","description":"Custom tool."},
			{"type":"function","function":{"name":"shared_tool","parameters":{"type":"object"}}}
		],
		"tool_choice":{"type":"function","function":{"name":"shared_tool"}}
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 2 {
		t.Fatalf("expected function call and output, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[0].Get("type").String(); got != "function_call" {
		t.Fatalf("expected ambiguous normalized call to preserve function family, got %s", items[0].Raw)
	}
	if got := items[1].Get("type").String(); got != "function_call_output" {
		t.Fatalf("expected ambiguous output to preserve function family, got %s", items[1].Raw)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "function" {
		t.Fatalf("expected ambiguous function choice to preserve function family, got %s", ojson.GetBytesNoCopy(out, "tool_choice").Raw)
	}
	if first, second := ojson.GetBytesNoCopy(out, "tools.0.name").String(), ojson.GetBytesNoCopy(out, "tools.1.name").String(); first != second {
		t.Fatalf("expected same-name declarations to use a consistent translated name, got %q and %q", first, second)
	}
}

// content:"" (empty string, not null) should be treated the same as null.
func TestEmptyStringContent(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Do something"},
			{
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{
						"id": "call_empty",
						"type": "function",
						"function": {"name": "action", "arguments": "{}"}
					}
				]
			},
			{"role": "tool", "tool_call_id": "call_empty", "content": "result"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "action",
					"description": "An action",
					"parameters": {"type": "object", "properties": {}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()

	for i, item := range items {
		if item.Get("type").String() == "message" && item.Get("role").String() == "assistant" {
			if len(item.Get("content").Array()) == 0 {
				t.Errorf("item %d: empty assistant message from content:\"\"", i)
			}
		}
	}

	// user + function_call + function_call_output
	if len(items) != 3 {
		t.Errorf("expected 3 input items, got %d", len(items))
	}
}

// Every function_call_output must have a matching function_call by call_id.
func TestCallIDsMatchBetweenCallAndOutput(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Multi-tool"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{"id": "id_a", "type": "function", "function": {"name": "tool_a", "arguments": "{}"}},
					{"id": "id_b", "type": "function", "function": {"name": "tool_b", "arguments": "{}"}}
				]
			},
			{"role": "tool", "tool_call_id": "id_a", "content": "res_a"},
			{"role": "tool", "tool_call_id": "id_b", "content": "res_b"}
		],
		"tools": [
			{"type": "function", "function": {"name": "tool_a", "description": "A", "parameters": {"type": "object", "properties": {}}}},
			{"type": "function", "function": {"name": "tool_b", "description": "B", "parameters": {"type": "object", "properties": {}}}}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	items := ojson.Get(result, "input").Array()

	// collect call_ids from function_call items
	callIDs := make(map[string]bool)
	for _, item := range items {
		if item.Get("type").String() == "function_call" {
			callIDs[item.Get("call_id").String()] = true
		}
	}

	for i, item := range items {
		if item.Get("type").String() == "function_call_output" {
			outID := item.Get("call_id").String()
			if !callIDs[outID] {
				t.Errorf("item %d: function_call_output has call_id '%s' with no matching function_call", i, outID)
			}
		}
	}

	// 2 calls, 2 outputs
	funcCallCount := 0
	funcOutputCount := 0
	for _, item := range items {
		switch item.Get("type").String() {
		case "function_call":
			funcCallCount++
		case "function_call_output":
			funcOutputCount++
		}
	}
	if funcCallCount != 2 {
		t.Errorf("expected 2 function_calls, got %d", funcCallCount)
	}
	if funcOutputCount != 2 {
		t.Errorf("expected 2 function_call_outputs, got %d", funcOutputCount)
	}
}

func TestCustomToolCallHistory(t *testing.T) {
	input := []byte(`{
		"model": "gpt-5.6-sol",
		"messages": [
			{"role": "user", "content": "Update the specification."},
			{
				"role": "assistant",
				"content": "I will update the file.",
				"tool_calls": [
					{
						"id": "call_apply_patch",
						"type": "function",
						"function": {
							"name": "apply_patch",
							"arguments": "*** Begin Patch\n*** Add File: spec.md\n+done\n*** End Patch"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_apply_patch",
				"content": "Added spec.md"
			},
			{"role": "assistant", "content": "The specification is updated."}
		],
		"tools": [
			{
				"type": "custom",
				"name": "apply_patch",
				"description": "Apply a freeform patch."
			}
		],
		"tool_choice": {"type":"function","function":{"name":"apply_patch"}}
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 5 {
		t.Fatalf("expected 5 input items, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}

	customCall := items[2]
	if customCall.Get("type").String() != "custom_tool_call" {
		t.Fatalf("expected custom_tool_call, got %s", customCall.Raw)
	}
	if customCall.Get("call_id").String() != "call_apply_patch" {
		t.Fatalf("expected custom call_id to be preserved, got %s", customCall.Raw)
	}
	if customCall.Get("name").String() != "apply_patch" {
		t.Fatalf("expected custom tool name apply_patch, got %s", customCall.Raw)
	}
	if customCall.Get("input").String() != "*** Begin Patch\n*** Add File: spec.md\n+done\n*** End Patch" {
		t.Fatalf("expected custom tool input to be preserved, got %s", customCall.Raw)
	}

	customOutput := items[3]
	if customOutput.Get("type").String() != "custom_tool_call_output" {
		t.Fatalf("expected custom_tool_call_output, got %s", customOutput.Raw)
	}
	if customOutput.Get("call_id").String() != "call_apply_patch" {
		t.Fatalf("expected custom output call_id to be preserved, got %s", customOutput.Raw)
	}
	if customOutput.Get("output").String() != "Added spec.md" {
		t.Fatalf("expected custom tool output to be preserved, got %s", customOutput.Raw)
	}
	if got := items[4].Get("content.0.text").String(); got != "The specification is updated." {
		t.Fatalf("expected final assistant continuation, got %s", items[4].Raw)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "custom" {
		t.Fatalf("expected normalized custom tool choice, got %s", ojson.GetBytesNoCopy(out, "tool_choice").Raw)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != "apply_patch" {
		t.Fatalf("expected custom tool choice name apply_patch, got %s", ojson.GetBytesNoCopy(out, "tool_choice").Raw)
	}
}

func TestCustomToolCallResponseFollowUpRoundTrip(t *testing.T) {
	originalRequest := []byte(`{
		"messages":[{"role":"user","content":"Apply the patch."}],
		"tools":[{"type":"custom","name":"apply_patch","description":"Apply a patch."}]
	}`)
	upstreamResponse := []byte(`{
		"type":"response.completed",
		"response":{
			"status":"completed",
			"output":[
				{"type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":"patch"}
			]
		}
	}`)

	chatResponse := ConvertCodexResponseToOpenAINonStream(nil, "", originalRequest, nil, upstreamResponse, nil)
	assistantMessage := ojson.GetBytesNoCopy(chatResponse, "choices.0.message")
	if got := assistantMessage.Get("tool_calls.0.type").String(); got != "function" {
		t.Fatalf("expected response to normalize custom call as function, got %s", assistantMessage.Raw)
	}
	if got := assistantMessage.Get("tool_calls.0.function.arguments").String(); got != `{"input":"patch"}` {
		t.Fatalf("expected normalized custom input, got %s", assistantMessage.Raw)
	}

	followUpRequest := []byte(`{
		"messages":[
			{"role":"user","content":"Apply the patch."},
			` + assistantMessage.Raw + `,
			{"role":"tool","tool_call_id":"call_patch","content":"patched"}
		],
		"tools":[{"type":"custom","name":"apply_patch","description":"Apply a patch."}]
	}`)
	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", followUpRequest, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 3 {
		t.Fatalf("expected user, custom call, and custom output, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[1].Get("type").String(); got != "custom_tool_call" {
		t.Fatalf("expected custom_tool_call after response round trip, got %s", items[1].Raw)
	}
	if got := items[2].Get("type").String(); got != "custom_tool_call_output" {
		t.Fatalf("expected custom_tool_call_output after response round trip, got %s", items[2].Raw)
	}
	if got := items[1].Get("input").String(); got != "patch" {
		t.Fatalf("raw follow-up input = %q", got)
	}
}

func TestMixedToolCallHistoryPreservesCallFamilies(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Run both tools."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_function","type":"function","function":{"name":"lookup","arguments":"{}"}},
				{"id":"call_custom","type":"function","function":{"name":"apply_patch","arguments":"patch"}}
			]},
			{"role":"tool","tool_call_id":"call_custom","content":"patched"},
			{"role":"tool","tool_call_id":"call_function","content":"found"}
		],
		"tools": [
			{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}},
			{"type":"custom","name":"apply_patch","description":"Apply a patch."}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 5 {
		t.Fatalf("expected 5 input items, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}

	expectedTypes := []string{"message", "function_call", "custom_tool_call", "custom_tool_call_output", "function_call_output"}
	for i, expectedType := range expectedTypes {
		if got := items[i].Get("type").String(); got != expectedType {
			t.Fatalf("item %d: expected type %s, got %s: %s", i, expectedType, got, items[i].Raw)
		}
	}
	if got := items[3].Get("call_id").String(); got != "call_custom" {
		t.Fatalf("expected custom output call_id call_custom, got %s", items[3].Raw)
	}
	if got := items[4].Get("call_id").String(); got != "call_function" {
		t.Fatalf("expected function output call_id call_function, got %s", items[4].Raw)
	}
}

func TestToolCallHistoryAllowsReusedCallIDAcrossRounds(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Run the first tool."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_reused","content":"found"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
			]},
			{"role":"tool","tool_call_id":"call_reused","content":"patched"}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 5 {
		t.Fatalf("expected 5 input items, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[2].Get("type").String(); got != "function_call_output" {
		t.Fatalf("expected first reused call output to remain function_call_output, got %s", items[2].Raw)
	}
	if got := items[4].Get("type").String(); got != "custom_tool_call_output" {
		t.Fatalf("expected second reused call output to be custom_tool_call_output, got %s", items[4].Raw)
	}
}

func TestCustomToolCallHistorySynthesizesMissingCallID(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"tool","content":"orphan"},
			{"role":"assistant","content":null,"tool_calls":[
				{"type":"custom","custom":{"name":"apply_patch","input":"patch"}}
			]},
			{"role":"tool","content":"patched"}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 2 {
		t.Fatalf("expected orphan output to be dropped and missing ID pair preserved, got %d items: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[0].Get("type").String(); got != "custom_tool_call" {
		t.Fatalf("expected custom_tool_call, got %s", items[0].Raw)
	}
	if got := items[1].Get("type").String(); got != "custom_tool_call_output" {
		t.Fatalf("expected custom_tool_call_output, got %s", items[1].Raw)
	}
	callID := items[0].Get("call_id").String()
	if callID == "" {
		t.Fatalf("expected synthesized call_id, got %s", items[0].Raw)
	}
	if got := items[1].Get("call_id").String(); got != callID {
		t.Fatalf("expected synthesized call_id %q on output, got %s", callID, items[1].Raw)
	}
}

func TestToolCallHistoryClearsUnmatchedCallAtNewBatch(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"old patch"}}
			]},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_reused","content":"found"}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 3 {
		t.Fatalf("expected two calls and one output, got %d items: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[2].Get("type").String(); got != "function_call_output" {
		t.Fatalf("expected new batch output to match function call, got %s", items[2].Raw)
	}
}

func TestToolCallOutputWithoutIDUsesPendingCall(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_explicit","type":"function","function":{"name":"lookup","arguments":"{}"}},
				{"type":"custom","custom":{"name":"apply_patch","input":"patch"}}
			]},
			{"role":"tool","content":"found"},
			{"role":"tool","content":"patched"}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 4 {
		t.Fatalf("expected two calls and two outputs, got %d items: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[2].Get("type").String(); got != "function_call_output" {
		t.Fatalf("expected first empty-ID output to match function call, got %s", items[2].Raw)
	}
	if got := items[2].Get("call_id").String(); got != "call_explicit" {
		t.Fatalf("expected explicit pending call_id, got %s", items[2].Raw)
	}
	if got := items[3].Get("type").String(); got != "custom_tool_call_output" {
		t.Fatalf("expected second empty-ID output to match custom call, got %s", items[3].Raw)
	}
	if got := items[3].Get("call_id").String(); got == "" {
		t.Fatalf("expected synthesized custom output call_id, got %s", items[3].Raw)
	}
}

func TestAmbiguousDuplicateToolCallIDsAreDropped(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Run both tools."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_duplicate","type":"function","function":{"name":"lookup","arguments":"{}"}},
				{"id":"call_duplicate","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
			]},
			{"role":"tool","tool_call_id":"call_duplicate","content":"first"},
			{"role":"tool","tool_call_id":"call_duplicate","content":"second"}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 1 || items[0].Get("role").String() != "user" {
		t.Fatalf("expected ambiguous calls and outputs to be dropped, got %s", ojson.GetBytesNoCopy(out, "input").Raw)
	}
}

func TestOrphanAndDuplicateToolCallOutputsAreDropped(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"tool","tool_call_id":"call_orphan","content":"orphan"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_custom","type":"function","function":{"name":"apply_patch","arguments":"patch"}}
			]},
			{"role":"tool","tool_call_id":"call_custom","content":"patched"},
			{"role":"tool","tool_call_id":"call_custom","content":"duplicate"}
		],
		"tools": [
			{"type":"custom","name":"apply_patch","description":"Apply a patch."}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 2 {
		t.Fatalf("expected only the matched call and first output, got %d items: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if got := items[0].Get("type").String(); got != "custom_tool_call" {
		t.Fatalf("expected custom_tool_call, got %s", items[0].Raw)
	}
	if got := items[1].Get("type").String(); got != "custom_tool_call_output" {
		t.Fatalf("expected custom_tool_call_output, got %s", items[1].Raw)
	}
	if got := items[1].Get("output").String(); got != "patched" {
		t.Fatalf("expected first matched output to be preserved, got %s", items[1].Raw)
	}
}

// Tools array should carry over to the Responses format output.
func TestToolsDefinitionTranslated(t *testing.T) {
	input := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "user", "content": "Hi"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "search",
					"description": "Search the web",
					"parameters": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-4o", input, true)
	result := string(out)

	tools := ojson.Get(result, "tools").Array()
	if len(tools) == 0 {
		t.Fatal("no tools found in output")
	}

	found := false
	for _, tool := range tools {
		if tool.Get("name").String() == "search" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("tool 'search' not found in output tools: %s", ojson.Get(result, "tools").Raw)
	}
}

func TestFunctionToolStrictDefaultsToFalse(t *testing.T) {
	input := []byte(`{
		"model": "gpt-5.6-sol",
		"messages": [
			{"role": "user", "content": "Hi"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "omitted",
					"parameters": {"type": "object", "properties": {"query": {"type": "string"}}}
				}
			},
			{
				"type": "function",
				"function": {
					"name": "explicit_true",
					"strict": true,
					"parameters": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"], "additionalProperties": false}
				}
			},
			{
				"type": "function",
				"function": {
					"name": "explicit_false",
					"strict": false,
					"parameters": {"type": "object", "properties": {"query": {"type": "string"}}}
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 3 {
		t.Fatalf("expected 3 tools, got %d: %s", len(tools), ojson.GetBytesNoCopy(out, "tools").Raw)
	}

	expected := map[string]bool{"omitted": false, "explicit_true": true, "explicit_false": false}
	for _, tool := range tools {
		name := tool.Get("name").String()
		strict := tool.Get("strict")
		if !strict.Exists() {
			t.Errorf("tool %q: strict missing in output: %s", name, tool.Raw)
			continue
		}
		if strict.Bool() != expected[name] {
			t.Errorf("tool %q: strict = %v, want %v", name, strict.Bool(), expected[name])
		}
	}
}

func TestNormalizeInvalidToolNames(t *testing.T) {
	nameWithInvalidChars := "mcp.server:search tool"
	input := []byte(`{
		"model": "gpt-5.6-sol",
		"messages": [
			{"role": "user", "content": "Search for info"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "` + nameWithInvalidChars + `",
							"arguments": "{\"query\":\"test\"}"
						}
					}
				]
			},
			{"role": "tool", "tool_call_id": "call_1", "content": "result"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "` + nameWithInvalidChars + `",
					"description": "Search tool",
					"parameters": {"type": "object", "properties": {}}
				}
			}
		],
		"tool_choice": {
			"type": "function",
			"function": {"name": "` + nameWithInvalidChars + `"}
		}
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	toolNameInTools := ojson.GetBytesNoCopy(out, "tools.0.name").String()
	nameRegex := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	if !nameRegex.MatchString(toolNameInTools) {
		t.Fatalf("expected tool name in tools to match ^[a-zA-Z0-9_-]+$, got %q", toolNameInTools)
	}

	var funcCallName string
	for _, item := range ojson.GetBytesNoCopy(out, "input").Array() {
		if item.Get("type").String() == "function_call" {
			funcCallName = item.Get("name").String()
			break
		}
	}
	if funcCallName != toolNameInTools {
		t.Fatalf("expected function_call name %q to match tools declaration %q", funcCallName, toolNameInTools)
	}

	toolChoiceName := ojson.GetBytesNoCopy(out, "tool_choice.name").String()
	if toolChoiceName != toolNameInTools {
		t.Fatalf("expected tool_choice name %q to match tools declaration %q", toolChoiceName, toolNameInTools)
	}

	rev := buildReverseMapFromOriginalOpenAI(input)
	if got := rev[toolNameInTools]; got != nameWithInvalidChars {
		t.Fatalf("expected reverse map for %q to be %q, got %q", toolNameInTools, nameWithInvalidChars, got)
	}
}

func TestNormalizeInvalidToolNamesCollisionAndNonASCII(t *testing.T) {
	name1 := "tool.search"
	name2 := "tool:search"
	nameUnicode := "工具_run"
	input := []byte(`{
		"model": "gpt-5.6-sol",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{
				"type": "function",
				"function": {"name": "` + name1 + `"}
			},
			{
				"type": "function",
				"function": {"name": "` + name2 + `"}
			},
			{
				"type": "function",
				"function": {"name": "` + nameUnicode + `"}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(tools))
	}
	nameRegex := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	seen := map[string]bool{}
	for i, tool := range tools {
		name := tool.Get("name").String()
		if !nameRegex.MatchString(name) {
			t.Fatalf("tool %d name %q does not match ^[a-zA-Z0-9_-]+$", i, name)
		}
		if seen[name] {
			t.Fatalf("collision detected for tool %d: %q", i, name)
		}
		seen[name] = true
	}
}

func TestHistoricalToolCallCollisionWithDeclaredTool(t *testing.T) {
	declaredName := "tool:search"
	historicalName := "tool.search"
	input := []byte(`{
		"model": "gpt-5.6-sol",
		"messages": [
			{"role": "user", "content": "previous call"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{
						"id": "call_hist_1",
						"type": "function",
						"function": {
							"name": "` + historicalName + `",
							"arguments": "{}"
						}
					}
				]
			},
			{"role": "tool", "tool_call_id": "call_hist_1", "content": "hist result"},
			{"role": "user", "content": "new query"}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "` + declaredName + `",
					"description": "current search tool"
				}
			}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	toolDeclared := ojson.GetBytesNoCopy(out, "tools.0.name").String()

	var histCallName string
	for _, item := range ojson.GetBytesNoCopy(out, "input").Array() {
		if item.Get("type").String() == "function_call" {
			histCallName = item.Get("name").String()
			break
		}
	}

	if toolDeclared == "" || histCallName == "" {
		t.Fatalf("expected both names non-empty, got declared=%q hist=%q", toolDeclared, histCallName)
	}
	if toolDeclared == histCallName {
		t.Fatalf("expected historical tool name and declared tool name not to collide, both got %q", toolDeclared)
	}

	// Verify reverse mapping in response restores both
	rev := buildReverseMapFromOriginalOpenAI(input)
	if got := rev[toolDeclared]; got != declaredName {
		t.Fatalf("expected reverse map for declared %q to be %q, got %q", toolDeclared, declaredName, got)
	}
	if got := rev[histCallName]; got != historicalName {
		t.Fatalf("expected reverse map for historical %q to be %q, got %q", histCallName, historicalName, got)
	}
}

func TestConvertOpenAIRequestToCodexServiceTier(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantTier   string
		wantExists bool
		wantEffort string
	}{
		{
			name:       "priority service tier preserved",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","service_tier":"priority"}`,
			wantTier:   "priority",
			wantExists: true,
			wantEffort: "high",
		},
		{
			name:       "priority case-insensitive and trimmed",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low","service_tier":"  PRIORITY  "}`,
			wantTier:   "priority",
			wantExists: true,
			wantEffort: "low",
		},
		{
			name:       "fast service tier normalized to priority",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"service_tier":"fast"}`,
			wantTier:   "priority",
			wantExists: true,
			wantEffort: "medium",
		},
		{
			name:       "fast case-insensitive and trimmed",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"service_tier":"  Fast  "}`,
			wantTier:   "priority",
			wantExists: true,
			wantEffort: "medium",
		},
		{
			name:       "ultrafast service tier preserved",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"service_tier":"ultrafast"}`,
			wantTier:   "ultrafast",
			wantExists: true,
			wantEffort: "medium",
		},
		{
			name:       "default service tier omitted",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"service_tier":"default"}`,
			wantExists: false,
			wantEffort: "medium",
		},
		{
			name:       "auto service tier omitted",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"service_tier":"auto"}`,
			wantExists: false,
			wantEffort: "medium",
		},
		{
			name:       "non-string service tier omitted",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}],"service_tier":1}`,
			wantExists: false,
			wantEffort: "medium",
		},
		{
			name:       "absent service tier omitted",
			body:       `{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}]}`,
			wantExists: false,
			wantEffort: "medium",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := ConvertOpenAIRequestToCodex("gpt-6-sol", []byte(tt.body), true)
			tierRes := ojson.GetBytesNoCopy(out, "service_tier")
			if tierRes.Exists() != tt.wantExists {
				t.Fatalf("service_tier exists = %v, want %v; payload=%s", tierRes.Exists(), tt.wantExists, out)
			}
			if tt.wantExists && tierRes.String() != tt.wantTier {
				t.Fatalf("service_tier = %q, want %q; payload=%s", tierRes.String(), tt.wantTier, out)
			}
			if gotEffort := ojson.GetBytesNoCopy(out, "reasoning.effort").String(); gotEffort != tt.wantEffort {
				t.Fatalf("reasoning.effort = %q, want %q; payload=%s", gotEffort, tt.wantEffort, out)
			}
		})
	}
}

func TestApplyPatchChatHistoryBoundary(t *testing.T) {
	for _, tc := range []struct{ name, tools, call, wantType, want string }{
		{"normalized", `[{"type":"custom","name":"apply_patch"}]`, `{"type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"p\"}"}}`, "custom_tool_call", "p"},
		{"legacy", `[{"type":"custom","name":"apply_patch"}]`, `{"type":"function","function":{"name":"apply_patch","arguments":"raw patch"}}`, "custom_tool_call", "raw patch"},
		{"explicit", `[{"type":"custom","name":"apply_patch"}]`, `{"type":"custom","custom":{"name":"apply_patch","input":"{\"input\":\"p\"}"}}`, "custom_tool_call", `{"input":"p"}`},
		{"invalid-wrapper", `[{"type":"custom","name":"apply_patch"}]`, `{"type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"p\",\"extra\":1}"}}`, "custom_tool_call", `{"input":"p","extra":1}`},
		{"function-preference", `[{"type":"custom","name":"apply_patch"},{"type":"function","function":{"name":"apply_patch","parameters":{}}}]`, `{"type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"p\"}"}}`, "function_call", `{"input":"p"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"tools":` + tc.tools + `,"messages":[{"role":"assistant","tool_calls":[` + tc.call + `]}]}`)
			out, _ := ConvertOpenAIRequestToCodex("m", raw, true)
			items := ojson.GetBytesNoCopy(out, "input").Array()
			item := items[len(items)-1]
			field := "arguments"
			if tc.wantType == "custom_tool_call" {
				field = "input"
			}
			if item.Get("type").String() != tc.wantType || item.Get(field).String() != tc.want {
				t.Fatalf("history boundary: %s", out)
			}
		})
	}
}

// Codex rejects call_id values longer than 64 characters, so over-length client
// IDs must be shortened consistently for calls and their outputs.
func TestOverLengthToolCallIDsAreShortenedConsistently(t *testing.T) {
	sharedPrefix := strings.Repeat("a", 70)
	longA := sharedPrefix + "_A"
	longB := sharedPrefix + "_B"
	input := []byte(`{
		"model": "gpt-6.1-sol",
		"messages": [
			{"role": "user", "content": "Multi-tool"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{"id": "` + longA + `", "type": "function", "function": {"name": "tool_a", "arguments": "{}"}},
					{"id": "` + longB + `", "type": "function", "function": {"name": "tool_b", "arguments": "{}"}},
					{"id": "short_id", "type": "function", "function": {"name": "tool_c", "arguments": "{}"}}
				]
			},
			{"role": "tool", "tool_call_id": "` + longA + `", "content": "res_a"},
			{"role": "tool", "tool_call_id": "` + longB + `", "content": "res_b"},
			{"role": "tool", "tool_call_id": "short_id", "content": "res_c"}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-6.1-sol", input, true)

	var callIDs, outputIDs []string
	for _, item := range ojson.GetBytesNoCopy(out, "input").Array() {
		switch item.Get("type").String() {
		case "function_call":
			callIDs = append(callIDs, item.Get("call_id").String())
		case "function_call_output":
			outputIDs = append(outputIDs, item.Get("call_id").String())
		}
	}
	if len(callIDs) != 3 || len(outputIDs) != 3 {
		t.Fatalf("expected 3 calls and 3 outputs, got %d and %d: %s", len(callIDs), len(outputIDs), out)
	}
	for i := range callIDs {
		if len(callIDs[i]) > 64 {
			t.Fatalf("call_id %d length = %d, want <= 64: %q", i, len(callIDs[i]), callIDs[i])
		}
		if callIDs[i] != outputIDs[i] {
			t.Fatalf("output %d call_id = %q, want %q", i, outputIDs[i], callIDs[i])
		}
	}
	if callIDs[0] == callIDs[1] {
		t.Fatalf("distinct over-length IDs collapsed to %q", callIDs[0])
	}
	if callIDs[2] != "short_id" {
		t.Fatalf("short call_id = %q, want unchanged", callIDs[2])
	}
}

// A legal 64-character client ID may equal the shortened form of another
// over-length ID; results must still reach their own calls.
func TestShortenedToolCallIDCollisionWithLegalIDKeepsResultsMatched(t *testing.T) {
	longA := strings.Repeat("a", 70) + "_A"
	idB := shortenCodexCallIDIfNeeded(longA)
	if len(idB) != 64 || idB == longA {
		t.Fatalf("test setup: shortened ID = %q", idB)
	}
	input := []byte(`{
		"model": "gpt-6.1-sol",
		"messages": [
			{"role": "user", "content": "Multi-tool"},
			{
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{"id": "` + longA + `", "type": "function", "function": {"name": "tool_a", "arguments": "{}"}},
					{"id": "` + idB + `", "type": "function", "function": {"name": "tool_b", "arguments": "{}"}}
				]
			},
			{"role": "tool", "tool_call_id": "` + idB + `", "content": "res_b"},
			{"role": "tool", "tool_call_id": "` + longA + `", "content": "res_a"}
		]
	}`)

	out, _ := ConvertOpenAIRequestToCodex("gpt-6.1-sol", input, true)

	callIDByName := map[string]string{}
	outputIDByResult := map[string]string{}
	for _, item := range ojson.GetBytesNoCopy(out, "input").Array() {
		switch item.Get("type").String() {
		case "function_call":
			callIDByName[item.Get("name").String()] = item.Get("call_id").String()
		case "function_call_output":
			outputIDByResult[item.Get("output").String()] = item.Get("call_id").String()
		}
	}
	if len(callIDByName) != 2 || len(outputIDByResult) != 2 {
		t.Fatalf("expected 2 calls and 2 outputs: %s", out)
	}
	if callIDByName["tool_a"] == callIDByName["tool_b"] {
		t.Fatalf("calls share call_id %q", callIDByName["tool_a"])
	}
	if callIDByName["tool_b"] != idB {
		t.Fatalf("legal call_id = %q, want unchanged %q", callIDByName["tool_b"], idB)
	}
	if outputIDByResult["res_a"] != callIDByName["tool_a"] || outputIDByResult["res_b"] != callIDByName["tool_b"] {
		t.Fatalf("results mismatched: calls=%v outputs=%v", callIDByName, outputIDByResult)
	}
}

func TestConvertOpenAIRequestToCodexParallelToolCalls(t *testing.T) {
	tests := []struct {
		name     string
		field    string
		wantType ojson.Type
	}{
		{name: "false preserved", field: `"parallel_tool_calls":false,`, wantType: ojson.False},
		{name: "true preserved", field: `"parallel_tool_calls":true,`, wantType: ojson.True},
		{name: "null defaults to true", field: `"parallel_tool_calls":null,`, wantType: ojson.True},
		{name: "omitted defaults to true", field: "", wantType: ojson.True},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{"model":"gpt-6.1-sol",` + tt.field + `"messages":[{"role":"user","content":"hello"}]}`)
			output, errConvert := ConvertOpenAIRequestToCodex("gpt-6.1-sol", inputJSON, true)
			if errConvert != nil {
				t.Fatalf("ConvertOpenAIRequestToCodex returned error: %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(output, "parallel_tool_calls"); got.Type != tt.wantType {
				t.Fatalf("parallel_tool_calls = %s (type %v), want type %v; output: %s", got.Raw, got.Type, tt.wantType, string(output))
			}
		})
	}
}

func TestConvertOpenAIRequestToCodex_ReasoningEffortNullAndEmpty(t *testing.T) {
	tests := []struct {
		name            string
		field           string
		wantCodexEffort string
		wantRespExists  bool
		wantRespEffort  string
	}{
		{
			name:            "null reasoning_effort falls back to medium for codex and omitted for responses",
			field:           `"reasoning_effort":null,`,
			wantCodexEffort: "medium",
			wantRespExists:  false,
		},
		{
			name:            "empty reasoning_effort falls back to medium for codex and omitted for responses",
			field:           `"reasoning_effort":"",`,
			wantCodexEffort: "medium",
			wantRespExists:  false,
		},
		{
			name:            "whitespace reasoning_effort falls back to medium for codex and omitted for responses",
			field:           `"reasoning_effort":"   ",`,
			wantCodexEffort: "medium",
			wantRespExists:  false,
		},
		{
			name:            "non-string reasoning_effort falls back to medium for codex and omitted for responses",
			field:           `"reasoning_effort":123,`,
			wantCodexEffort: "medium",
			wantRespExists:  false,
		},
		{
			name:            "trimmed string reasoning_effort preserved",
			field:           `"reasoning_effort":" high ",`,
			wantCodexEffort: "high",
			wantRespExists:  true,
			wantRespEffort:  "high",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{"model":"gpt-5.4",` + tt.field + `"messages":[{"role":"user","content":"hi"}]}`)

			codexOut, errCodex := ConvertOpenAIRequestToCodex("gpt-5.4", input, true)
			if errCodex != nil {
				t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errCodex)
			}
			codexEffort := ojson.GetBytesNoCopy(codexOut, "reasoning.effort")
			if codexEffort.Type != ojson.String || codexEffort.String() != tt.wantCodexEffort {
				t.Fatalf("codex reasoning.effort = %s (type %v), want %q; output=%s", codexEffort.Raw, codexEffort.Type, tt.wantCodexEffort, string(codexOut))
			}

			respOut, errResp := ConvertOpenAIRequestToResponses("gpt-5.4", input, true)
			if errResp != nil {
				t.Fatalf("ConvertOpenAIRequestToResponses() error = %v", errResp)
			}
			respEffort := ojson.GetBytesNoCopy(respOut, "reasoning.effort")
			if respEffort.Exists() != tt.wantRespExists {
				t.Fatalf("responses reasoning.effort exists = %v (raw=%s), want %v; output=%s", respEffort.Exists(), respEffort.Raw, tt.wantRespExists, string(respOut))
			}
			if tt.wantRespExists && (respEffort.Type != ojson.String || respEffort.String() != tt.wantRespEffort) {
				t.Fatalf("responses reasoning.effort = %s (type %v), want %q; output=%s", respEffort.Raw, respEffort.Type, tt.wantRespEffort, string(respOut))
			}
		})
	}
}

func TestToolResultSurvivesInterveningUserMessage(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Call lookup_status."},
			{"role":"assistant","tool_calls":[{"id":"call_demo","type":"function","function":{"name":"lookup_status","arguments":"{}"}}]},
			{"role":"user","content":"When it finishes, report the status."},
			{"role":"tool","tool_call_id":"call_demo","content":"READY"}
		]
	}`)

	for _, tc := range []struct {
		name    string
		convert func(string, []byte, bool) ([]byte, error)
	}{
		{name: "codex", convert: ConvertOpenAIRequestToCodex},
		{name: "responses", convert: ConvertOpenAIRequestToResponses},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errConvert := tc.convert("gpt-5.6-sol", input, true)
			if errConvert != nil {
				t.Fatalf("convert error = %v", errConvert)
			}
			items := ojson.GetBytesNoCopy(out, "input").Array()
			if len(items) != 4 {
				t.Fatalf("expected 4 input items (user, function_call, user, function_call_output), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
			}
			if items[0].Get("type").String() != "message" || items[0].Get("role").String() != "user" {
				t.Fatalf("item 0 = %s, want user message", items[0].Raw)
			}
			if items[1].Get("type").String() != "function_call" || items[1].Get("call_id").String() != "call_demo" {
				t.Fatalf("item 1 = %s, want function_call call_demo", items[1].Raw)
			}
			if items[2].Get("type").String() != "message" || items[2].Get("role").String() != "user" || items[2].Get("content.0.text").String() != "When it finishes, report the status." {
				t.Fatalf("item 2 = %s, want intervening user message", items[2].Raw)
			}
			if items[3].Get("type").String() != "function_call_output" || items[3].Get("call_id").String() != "call_demo" || items[3].Get("output").String() != "READY" {
				t.Fatalf("item 3 = %s, want function_call_output call_demo READY", items[3].Raw)
			}
		})
	}
}

func TestCustomAndShortenedToolResultSurvivesInterveningUserMessage(t *testing.T) {
	longCustomID := strings.Repeat("c", 70) + "_custom"
	longFuncID := strings.Repeat("f", 70) + "_func"
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Run both tools."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"` + longCustomID + `","type":"custom","custom":{"name":"apply_patch","input":"patch"}},
				{"id":"` + longFuncID + `","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"user","content":"Still waiting on both."},
			{"role":"tool","tool_call_id":"` + longCustomID + `","content":"patched"},
			{"role":"tool","tool_call_id":"` + longFuncID + `","content":"done"}
		]
	}`)

	out, errConvert := ConvertOpenAIRequestToCodex("gpt-6.1-sol", input, true)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
	}
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 6 {
		t.Fatalf("expected 6 input items, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	customCallID := items[1].Get("call_id").String()
	funcCallID := items[2].Get("call_id").String()
	if len(customCallID) == 0 || len(customCallID) > 64 || len(funcCallID) == 0 || len(funcCallID) > 64 {
		t.Fatalf("expected shortened call_ids <= 64, got custom=%q func=%q", customCallID, funcCallID)
	}
	if items[4].Get("type").String() != "custom_tool_call_output" || items[4].Get("call_id").String() != customCallID || items[4].Get("output").String() != "patched" {
		t.Fatalf("item 4 = %s, want custom_tool_call_output for %q", items[4].Raw, customCallID)
	}
	if items[5].Get("type").String() != "function_call_output" || items[5].Get("call_id").String() != funcCallID || items[5].Get("output").String() != "done" {
		t.Fatalf("item 5 = %s, want function_call_output for %q", items[5].Raw, funcCallID)
	}
}

func TestToolResultsMatchAcrossTwoDistinctBatchesWithInterleavedUserTurns(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Start first tool."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_batch_1","type":"function","function":{"name":"lookup_a","arguments":"{}"}}
			]},
			{"role":"user","content":"Also start second tool while waiting."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_batch_2","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
			]},
			{"role":"user","content":"Report both results."},
			{"role":"tool","tool_call_id":"call_batch_1","content":"result_1"},
			{"role":"tool","tool_call_id":"call_batch_2","content":"result_2"}
		]
	}`)

	out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
	}
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 7 {
		t.Fatalf("expected 7 input items, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
	}
	if items[5].Get("type").String() != "function_call_output" || items[5].Get("call_id").String() != "call_batch_1" || items[5].Get("output").String() != "result_1" {
		t.Fatalf("item 5 = %s, want function_call_output call_batch_1 result_1", items[5].Raw)
	}
	if items[6].Get("type").String() != "custom_tool_call_output" || items[6].Get("call_id").String() != "call_batch_2" || items[6].Get("output").String() != "result_2" {
		t.Fatalf("item 6 = %s, want custom_tool_call_output call_batch_2 result_2", items[6].Raw)
	}
}

func TestIDLessToolOutputDoesNotMatchAfterInterveningUserMessageOrAcrossBatches(t *testing.T) {
	t.Run("intervening user closes id-less window without dropping explicit match", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"user","content":"Call tool."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Intervening note."},
				{"role":"tool","content":"stale_idless"},
				{"role":"tool","tool_call_id":"call_1","content":"explicit_result"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 4 {
			t.Fatalf("expected 4 input items (id-less output dropped, explicit kept), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
		if items[3].Get("type").String() != "function_call_output" || items[3].Get("call_id").String() != "call_1" || items[3].Get("output").String() != "explicit_result" {
			t.Fatalf("item 3 = %s, want explicit_result for call_1", items[3].Raw)
		}
	})

	t.Run("id-less output in second batch does not match unresolved call from first batch", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"lookup_a","arguments":"{}"}}
				]},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_2","type":"function","function":{"name":"lookup_b","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_2","content":"res_2"},
				{"role":"tool","content":"extra_idless"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 3 {
			t.Fatalf("expected 3 input items (extra id-less output dropped), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
		if items[2].Get("type").String() != "function_call_output" || items[2].Get("call_id").String() != "call_2" || items[2].Get("output").String() != "res_2" {
			t.Fatalf("item 2 = %s, want res_2 for call_2", items[2].Raw)
		}
	})
}

func TestReusedToolCallIDAcrossBatchesDoesNotAttachToWrongCall(t *testing.T) {
	t.Run("reused unresolved ID is ambiguous after intervening user message and is not guessed", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"old patch"}}
				]},
				{"role":"user","content":"Retry with lookup."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Waiting."},
				{"role":"tool","tool_call_id":"call_reused","content":"late_result"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 4 {
			t.Fatalf("expected 4 input items (ambiguous cross-turn output must be dropped), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
	})

	t.Run("reused unresolved ID matches immediate batch once and drops duplicate output", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"old patch"}}
				]},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_reused","content":"first_result"},
				{"role":"tool","tool_call_id":"call_reused","content":"second_duplicate"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 3 {
			t.Fatalf("expected 3 input items (duplicate output must not fall back to older call), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
		if items[2].Get("type").String() != "function_call_output" || items[2].Get("call_id").String() != "call_reused" || items[2].Get("output").String() != "first_result" {
			t.Fatalf("item 2 = %s, want function_call_output first_result", items[2].Raw)
		}
	})

	t.Run("reused ID after prior call resolved still survives intervening user turn", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_reused","content":"r1"},
				{"role":"user","content":"Now patch."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
				]},
				{"role":"user","content":"Tell me when patched."},
				{"role":"tool","tool_call_id":"call_reused","content":"r2"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 6 {
			t.Fatalf("expected 6 input items, got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
		if items[1].Get("type").String() != "function_call_output" || items[1].Get("output").String() != "r1" {
			t.Fatalf("item 1 = %s, want function_call_output r1", items[1].Raw)
		}
		if items[5].Get("type").String() != "custom_tool_call_output" || items[5].Get("output").String() != "r2" {
			t.Fatalf("item 5 = %s, want custom_tool_call_output r2", items[5].Raw)
		}
	})

	t.Run("ambiguous duplicate ID in newer batch invalidates earlier unresolved call", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_dup","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Continue."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_dup","type":"function","function":{"name":"lookup_a","arguments":"{}"}},
					{"id":"call_dup","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
				]},
				{"role":"user","content":"Still waiting."},
				{"role":"tool","tool_call_id":"call_dup","content":"ambiguous_output"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 3 {
			t.Fatalf("expected 3 input items (ambiguous tool output must not attach to earlier call), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
	})

	t.Run("shortened over-length ID does not collide with legal ID in either batch order", func(t *testing.T) {
		longA := strings.Repeat("a", 70) + "_A"
		idB := shortenCodexCallIDIfNeeded(longA)

		cases := []struct {
			name      string
			firstName string
			firstID   string
			second    string
			secondID  string
		}{
			{name: "legal first then over-length", firstName: "tool_b", firstID: idB, second: "tool_a", secondID: longA},
			{name: "over-length first then legal", firstName: "tool_a", firstID: longA, second: "tool_b", secondID: idB},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				input := []byte(`{
					"messages": [
						{"role":"assistant","content":null,"tool_calls":[
							{"id":"` + tc.firstID + `","type":"function","function":{"name":"` + tc.firstName + `","arguments":"{}"}}
						]},
						{"role":"user","content":"Also run second tool."},
						{"role":"assistant","content":null,"tool_calls":[
							{"id":"` + tc.secondID + `","type":"function","function":{"name":"` + tc.second + `","arguments":"{}"}}
						]},
						{"role":"user","content":"Done?"},
						{"role":"tool","tool_call_id":"` + idB + `","content":"res_b"},
						{"role":"tool","tool_call_id":"` + longA + `","content":"res_a"}
					]
				}`)

				out, errConvert := ConvertOpenAIRequestToCodex("gpt-6.1-sol", input, true)
				if errConvert != nil {
					t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
				}
				callIDByName := map[string]string{}
				outputIDByResult := map[string]string{}
				for _, item := range ojson.GetBytesNoCopy(out, "input").Array() {
					switch item.Get("type").String() {
					case "function_call":
						callIDByName[item.Get("name").String()] = item.Get("call_id").String()
					case "function_call_output":
						outputIDByResult[item.Get("output").String()] = item.Get("call_id").String()
					}
				}
				if len(callIDByName) != 2 || len(outputIDByResult) != 2 {
					t.Fatalf("expected 2 calls and 2 outputs: %s", out)
				}
				if callIDByName["tool_a"] == callIDByName["tool_b"] {
					t.Fatalf("calls share call_id %q", callIDByName["tool_a"])
				}
				if callIDByName["tool_b"] != idB {
					t.Fatalf("legal call_id = %q, want unchanged %q", callIDByName["tool_b"], idB)
				}
				if outputIDByResult["res_a"] != callIDByName["tool_a"] || outputIDByResult["res_b"] != callIDByName["tool_b"] {
					t.Fatalf("results mismatched: calls=%v outputs=%v", callIDByName, outputIDByResult)
				}
			})
		}
	})
}

func TestSynthesizedMissingCallIDMatchesWithinSameBatchOnly(t *testing.T) {
	t.Run("explicit synthesized ID matches within same batch", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_missing_0_0","content":"ok"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 2 {
			t.Fatalf("expected 2 input items (call + output), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
		if items[1].Get("type").String() != "function_call_output" || items[1].Get("call_id").String() != "call_missing_0_0" || items[1].Get("output").String() != "ok" {
			t.Fatalf("item 1 = %s, want function_call_output call_missing_0_0 ok", items[1].Raw)
		}
	})

	t.Run("synthesized ID does not match after intervening user message", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Intervening message."},
				{"role":"tool","tool_call_id":"call_missing_0_0","content":"late"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodex("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodex() error = %v", errConvert)
		}
		items := ojson.GetBytesNoCopy(out, "input").Array()
		if len(items) != 2 {
			t.Fatalf("expected 2 input items (synthesized ID output dropped across turns), got %d: %s", len(items), ojson.GetBytesNoCopy(out, "input").Raw)
		}
	})
}

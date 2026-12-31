package chat_completions

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestConvertOpenAIRequestToClaude_ThinkingSummaryVisibility(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		wanted string
	}{
		{name: "effort only leaves display unspecified", input: `{"reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`, wanted: ""},
		{name: "explicit include enables summary", input: `{"reasoning_effort":"high","include_reasoning":true,"messages":[{"role":"user","content":"hi"}]}`, wanted: "summarized"},
		{name: "explicit exclude omits summary", input: `{"reasoning_effort":"high","reasoning":{"exclude":true},"messages":[{"role":"user","content":"hi"}]}`, wanted: "omitted"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out, _ := ConvertOpenAIRequestToClaude("claude-opus-5-5", []byte(test.input), false)
			if got := ojson.GetBytesNoCopy(out, "thinking.display").String(); got != test.wanted {
				t.Fatalf("thinking.display = %q, want %q; body=%s", got, test.wanted, out)
			}
		})
	}
}

func TestConvertOpenAIRequestToClaudeWithCompat_GroupsAssistantThinkingTextAndTools(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"assistant","reasoning_content":"reason","content":"answer"},
			{
				"role":"assistant",
				"content":"",
				"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"first","arguments":"{}"}},
					{"id":"call_2","type":"function","function":{"name":"second","arguments":"{}"}}
				]
			}
		]
	}`)
	out, _ := ConvertOpenAIRequestToClaudeWithCompat("claude-test", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 1 {
		t.Fatalf("message count = %d, want 1. Output: %s", len(messages), string(out))
	}
	content := messages[0].Get("content").Array()
	wantTypes := []string{"thinking", "text", "tool_use", "tool_use"}
	if len(content) != len(wantTypes) {
		t.Fatalf("content count = %d, want %d. Output: %s", len(content), len(wantTypes), string(out))
	}
	for i, wantType := range wantTypes {
		if got := content[i].Get("type").String(); got != wantType {
			t.Fatalf("content[%d].type = %q, want %q", i, got, wantType)
		}
	}
}

func TestConvertOpenAIRequestToClaude_MergesToolResultWithAdjacentUserContent(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"work","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"ok"},
			{"role":"user","content":"continue"}
		]
	}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-test", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 2 {
		t.Fatalf("message count = %d, want 2. Output: %s", len(messages), string(out))
	}
	userContent := messages[1].Get("content").Array()
	if len(userContent) != 2 {
		t.Fatalf("user content count = %d, want 2. Output: %s", len(userContent), string(out))
	}
	if got := userContent[0].Get("type").String(); got != "tool_result" {
		t.Fatalf("user content[0].type = %q, want tool_result", got)
	}
	if got := userContent[1].Get("text").String(); got != "continue" {
		t.Fatalf("user content[1].text = %q, want continue", got)
	}
}

func TestConvertOpenAIRequestToClaude_SystemDoesNotBreakUserTurnAndCacheBoundary(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"user","content":"first","cache_control":{"type":"ephemeral"}},
			{"role":"system","content":"system rule"},
			{"role":"user","content":"second"}
		]
	}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-test", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 2 {
		t.Fatalf("message count = %d, want 2. Output: %s", len(messages), string(out))
	}
	content := messages[0].Get("content").Array()
	if len(content) != 2 {
		t.Fatalf("content count = %d, want 2. Output: %s", len(content), string(out))
	}
	if got := content[0].Get("text").String(); got != "first" {
		t.Fatalf("content[0].text = %q, want first", got)
	}
	if got := content[0].Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("content[0].cache_control.type = %q, want ephemeral", got)
	}
	if got := content[1].Get("text").String(); got != "second" {
		t.Fatalf("content[1].text = %q, want second", got)
	}
	if got := messages[1].Get("role").String(); got != "system" {
		t.Fatalf("messages[1].role = %q, want system", got)
	}
	if got := messages[1].Get("content.0.text").String(); got != "system rule" {
		t.Fatalf("messages[1] text = %q, want system rule", got)
	}
	if ojson.GetBytesNoCopy(out, "system").Exists() {
		t.Fatalf("top-level system should be absent. Output: %s", string(out))
	}
}

func TestConvertOpenAIRequestToClaude_SanitizesToolCallIDsForClaude(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "assistant",
				"tool_calls": [
					{
						"id": "call.with space:1",
						"type": "function",
						"function": {
							"name": "Read",
							"arguments": "{\"path\":\"README.md\"}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call.with space:1",
				"content": "ok"
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)
	toolUseID := resultJSON.Get("messages.0.content.0.id").String()
	toolResultID := resultJSON.Get("messages.1.content.0.tool_use_id").String()

	if toolUseID != "call_with_space_1" {
		t.Fatalf("tool_use id = %q, want %q", toolUseID, "call_with_space_1")
	}
	if toolResultID != toolUseID {
		t.Fatalf("tool_result tool_use_id = %q, want same sanitized id %q", toolResultID, toolUseID)
	}
}

func TestConvertOpenAIRequestToClaude_GroupsConsecutiveParallelToolResults(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{"role": "user", "content": "Use both tools."},
			{
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{"id": "call_1", "type": "function", "function": {"name": "tool_a", "arguments": "{}"}},
					{"id": "call_2", "type": "function", "function": {"name": "tool_b", "arguments": "{}"}}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"content": "one",
				"cache_control": {"type": "ephemeral"}
			},
			{"role": "tool", "tool_call_id": "call_2", "content": "two"},
			{"role": "assistant", "content": "Done."}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)
	messages := resultJSON.Get("messages").Array()

	if len(messages) != 4 {
		t.Fatalf("Expected 4 messages, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}
	if got := messages[2].Get("role").String(); got != "user" {
		t.Fatalf("Expected grouped tool result role %q, got %q", "user", got)
	}
	toolResults := messages[2].Get("content").Array()
	if len(toolResults) != 2 {
		t.Fatalf("Expected 2 grouped tool results, got %d. Content: %s", len(toolResults), messages[2].Get("content").Raw)
	}
	wants := []struct {
		id      string
		content string
	}{
		{id: "call_1", content: "one"},
		{id: "call_2", content: "two"},
	}
	for i, want := range wants {
		if got := toolResults[i].Get("type").String(); got != "tool_result" {
			t.Fatalf("tool result %d type = %q, want tool_result", i, got)
		}
		if got := toolResults[i].Get("tool_use_id").String(); got != want.id {
			t.Fatalf("tool result %d tool_use_id = %q, want %q", i, got, want.id)
		}
		if got := toolResults[i].Get("content").String(); got != want.content {
			t.Fatalf("tool result %d content = %q, want %q", i, got, want.content)
		}
	}
	if got := toolResults[0].Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("first tool result cache_control.type = %q, want ephemeral", got)
	}
	if got := messages[3].Get("content.0.text").String(); got != "Done." {
		t.Fatalf("following assistant message text = %q, want Done.", got)
	}
}

func TestConvertOpenAIRequestToClaude_DropsTemperature(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"temperature": 0.2,
		"top_p": 0.8,
		"messages": [
			{"role": "user", "content": "hi"}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	if resultJSON.Get("temperature").Exists() {
		t.Fatalf("temperature should be removed")
	}
	if got := resultJSON.Get("top_p").Float(); got != 0.8 {
		t.Fatalf("top_p = %v, want 0.8", got)
	}
}

func TestConvertOpenAIRequestToClaude_ToolResultTextAndBase64Image(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "do_work",
							"arguments": "{\"a\":1}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"content": [
					{"type": "text", "text": "tool ok"},
					{
						"type": "image_url",
						"image_url": {
							"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
						}
					}
				]
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)
	messages := resultJSON.Get("messages").Array()

	if len(messages) != 2 {
		t.Fatalf("Expected 2 messages, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}

	toolResult := messages[1].Get("content.0")
	if got := toolResult.Get("type").String(); got != "tool_result" {
		t.Fatalf("Expected content[0].type %q, got %q", "tool_result", got)
	}
	if got := toolResult.Get("tool_use_id").String(); got != "call_1" {
		t.Fatalf("Expected tool_use_id %q, got %q", "call_1", got)
	}

	toolContent := toolResult.Get("content")
	if !toolContent.IsArray() {
		t.Fatalf("Expected tool_result content array, got %s", toolContent.Raw)
	}
	if got := toolContent.Get("0.type").String(); got != "text" {
		t.Fatalf("Expected first tool_result part type %q, got %q", "text", got)
	}
	if got := toolContent.Get("0.text").String(); got != "tool ok" {
		t.Fatalf("Expected first tool_result part text %q, got %q", "tool ok", got)
	}
	if got := toolContent.Get("1.type").String(); got != "image" {
		t.Fatalf("Expected second tool_result part type %q, got %q", "image", got)
	}
	if got := toolContent.Get("1.source.type").String(); got != "base64" {
		t.Fatalf("Expected image source type %q, got %q", "base64", got)
	}
	if got := toolContent.Get("1.source.media_type").String(); got != "image/png" {
		t.Fatalf("Expected image media type %q, got %q", "image/png", got)
	}
	if got := toolContent.Get("1.source.data").String(); got != "iVBORw0KGgoAAAANSUhEUg==" {
		t.Fatalf("Unexpected base64 image data: %q", got)
	}
}

func TestConvertOpenAIRequestToClaude_ToolResultURLImageOnly(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "assistant",
				"content": "",
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "do_work",
							"arguments": "{\"a\":1}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"content": [
					{
						"type": "image_url",
						"image_url": {
							"url": "https://example.com/tool.png"
						}
					}
				]
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)
	messages := resultJSON.Get("messages").Array()

	if len(messages) != 2 {
		t.Fatalf("Expected 2 messages, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}

	toolContent := messages[1].Get("content.0.content")
	if !toolContent.IsArray() {
		t.Fatalf("Expected tool_result content array, got %s", toolContent.Raw)
	}
	if got := toolContent.Get("0.type").String(); got != "image" {
		t.Fatalf("Expected tool_result part type %q, got %q", "image", got)
	}
	if got := toolContent.Get("0.source.type").String(); got != "url" {
		t.Fatalf("Expected image source type %q, got %q", "url", got)
	}
	if got := toolContent.Get("0.source.url").String(); got != "https://example.com/tool.png" {
		t.Fatalf("Unexpected image URL: %q", got)
	}
}

func TestConvertOpenAIRequestToClaude_SystemRoleBecomesTopLevelSystem(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": "Hello"}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	system := resultJSON.Get("system")
	if !system.IsArray() {
		t.Fatalf("Expected top-level system array, got %s", system.Raw)
	}
	if len(system.Array()) != 1 {
		t.Fatalf("Expected 1 system block, got %d. System: %s", len(system.Array()), system.Raw)
	}
	if got := system.Get("0.type").String(); got != "text" {
		t.Fatalf("Expected system block type %q, got %q", "text", got)
	}
	if got := system.Get("0.text").String(); got != "You are a helpful assistant." {
		t.Fatalf("Expected system text %q, got %q", "You are a helpful assistant.", got)
	}

	messages := resultJSON.Get("messages").Array()
	if len(messages) != 1 {
		t.Fatalf("Expected 1 non-system message, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("Expected remaining message role %q, got %q", "user", got)
	}
	if got := messages[0].Get("content.0.text").String(); got != "Hello" {
		t.Fatalf("Expected user text %q, got %q", "Hello", got)
	}
}

func TestConvertOpenAIRequestToClaude_MultipleSystemMessagesMergedIntoTopLevelSystem(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{"role": "system", "content": "Rule 1"},
			{"role": "system", "content": [{"type": "text", "text": "Rule 2"}]},
			{"role": "user", "content": "Hello"}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	system := resultJSON.Get("system").Array()
	if len(system) != 2 {
		t.Fatalf("Expected 2 system blocks, got %d. System: %s", len(system), resultJSON.Get("system").Raw)
	}
	if got := system[0].Get("text").String(); got != "Rule 1" {
		t.Fatalf("Expected first system text %q, got %q", "Rule 1", got)
	}
	if got := system[1].Get("text").String(); got != "Rule 2" {
		t.Fatalf("Expected second system text %q, got %q", "Rule 2", got)
	}

	messages := resultJSON.Get("messages").Array()
	if len(messages) != 1 {
		t.Fatalf("Expected 1 non-system message, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("Expected remaining message role %q, got %q", "user", got)
	}
	if got := messages[0].Get("content.0.text").String(); got != "Hello" {
		t.Fatalf("Expected user text %q, got %q", "Hello", got)
	}
}

func TestConvertOpenAIRequestToClaude_SystemOnlyInputKeepsFallbackUserMessage(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	system := resultJSON.Get("system").Array()
	if len(system) != 1 {
		t.Fatalf("Expected 1 system block, got %d. System: %s", len(system), resultJSON.Get("system").Raw)
	}
	if got := system[0].Get("text").String(); got != "You are a helpful assistant." {
		t.Fatalf("Expected system text %q, got %q", "You are a helpful assistant.", got)
	}

	messages := resultJSON.Get("messages").Array()
	if len(messages) != 1 {
		t.Fatalf("Expected 1 fallback message, got %d. Messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("Expected fallback message role %q, got %q", "user", got)
	}
	if got := messages[0].Get("content.0.type").String(); got != "text" {
		t.Fatalf("Expected fallback content type %q, got %q", "text", got)
	}
	if got := messages[0].Get("content.0.text").String(); got != "" {
		t.Fatalf("Expected fallback text %q, got %q", "", got)
	}
}

func TestConvertOpenAIRequestToClaude_PreservesContentPartCacheControl(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "cached prefix", "cache_control": {"type": "ephemeral"}},
					{"type": "text", "text": "fresh question"}
				]
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	if got := resultJSON.Get("messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("content.0.cache_control.type = %q, want ephemeral. Output: %s", got, result)
	}
	if resultJSON.Get("messages.0.content.1.cache_control").Exists() {
		t.Fatalf("content.1 should not have cache_control. Output: %s", result)
	}
	if got := resultJSON.Get("messages.0.content.0.text").String(); got != "cached prefix" {
		t.Fatalf("content.0.text = %q, want %q", got, "cached prefix")
	}
}

func TestConvertOpenAIRequestToClaude_PreservesMessageLevelCacheControl(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "user",
				"content": "cache me",
				"cache_control": {"type": "ephemeral", "ttl": "1h"}
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	if got := resultJSON.Get("messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("content.0.cache_control.type = %q, want ephemeral. Output: %s", got, result)
	}
	if got := resultJSON.Get("messages.0.content.0.cache_control.ttl").String(); got != "1h" {
		t.Fatalf("content.0.cache_control.ttl = %q, want 1h. Output: %s", got, result)
	}
}

func TestConvertOpenAIRequestToClaude_PreservesToolCacheControl(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "lookup",
					"description": "Lookup something",
					"parameters": {"type": "object", "properties": {}}
				},
				"cache_control": {"type": "ephemeral"}
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	if got := resultJSON.Get("tools.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("tools.0.cache_control.type = %q, want ephemeral. Output: %s", got, result)
	}
	if got := resultJSON.Get("tools.0.name").String(); got != "lookup" {
		t.Fatalf("tools.0.name = %q, want lookup", got)
	}
}

func TestConvertOpenAIRequestToClaude_NormalizesRootToolSchemaUnions(t *testing.T) {
	inputJSON := `{
		"model":"claude-sonnet-4-5",
		"messages":[{"role":"user","content":"hi"}],
		"tools":[
			{
				"type":"function",
				"function":{
					"name":"without_type",
					"parameters":{
						"anyOf":[
							{"type":"object","properties":{"a":{"type":"string"}}},
							{"type":"object","properties":{"b":{"type":"string"}}}
						]
					}
				}
			},
			{
				"type":"function",
				"function":{
					"name":"constraint_union",
					"parametersJsonSchema":{
						"type":"object",
						"properties":{"a":{"type":"string"},"b":{"type":"string"}},
						"anyOf":[{"required":["a"]},{"required":["b"]}]
					}
				}
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	root := util.ParseGJSONBytesNoCopy(result)

	for _, toolName := range []string{"without_type", "constraint_union"} {
		schema := root.Get(`tools.#(name=="` + toolName + `").input_schema`)
		if got := schema.Get("type").String(); got != "object" {
			t.Fatalf("%s input_schema.type = %q, want object. Output: %s", toolName, got, result)
		}
		if schema.Get("anyOf").Exists() {
			t.Fatalf("%s input_schema should not contain root anyOf. Output: %s", toolName, result)
		}
		if !schema.Get("properties.a").Exists() || !schema.Get("properties.b").Exists() {
			t.Fatalf("%s input_schema should contain properties a and b. Output: %s", toolName, result)
		}
		if schema.Get("required").Exists() {
			t.Fatalf("%s input_schema should not merge alternative required fields. Output: %s", toolName, result)
		}
	}
}

func TestConvertOpenAIRequestToClaude_PartCacheControlWinsOverMessageLevel(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{
				"role": "user",
				"cache_control": {"type": "ephemeral", "ttl": "1h"},
				"content": [
					{"type": "text", "text": "part cached", "cache_control": {"type": "ephemeral"}}
				]
			}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	if got := resultJSON.Get("messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("content.0.cache_control.type = %q, want ephemeral. Output: %s", got, result)
	}
	if resultJSON.Get("messages.0.content.0.cache_control.ttl").Exists() {
		t.Fatalf("part-level cache_control should win; unexpected ttl: %s", result)
	}
}

func TestConvertOpenAIRequestToClaude_DeveloperRoleBecomesTopLevelSystem(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{"role": "system", "content": "S1"},
			{"role": "developer", "content": [{"type": "text", "text": "D1"}, {"type": "text", "text": "D2"}]},
			{"role": "user", "content": "Hello"}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	system := resultJSON.Get("system").Array()
	if len(system) != 3 {
		t.Fatalf("system blocks = %d, want 3. system: %s", len(system), resultJSON.Get("system").Raw)
	}
	for idx, want := range []string{"S1", "D1", "D2"} {
		if got := system[idx].Get("type").String(); got != "text" {
			t.Fatalf("system[%d].type = %q, want text", idx, got)
		}
		if got := system[idx].Get("text").String(); got != want {
			t.Fatalf("system[%d].text = %q, want %q", idx, got, want)
		}
	}

	messages := resultJSON.Get("messages").Array()
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want 1. messages: %s", len(messages), resultJSON.Get("messages").Raw)
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("messages[0].role = %q, want user", got)
	}
}

func TestConvertOpenAIRequestToClaude_DeveloperMessageCacheControlAppliesToLastBlock(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"messages": [
			{"role": "developer", "content": [{"type": "text", "text": "D1"}, {"type": "text", "text": "D2"}], "cache_control": {"type": "ephemeral"}},
			{"role": "user", "content": "Hello"}
		]
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	system := util.ParseGJSONBytesNoCopy(result).Get("system").Array()
	if len(system) != 2 {
		t.Fatalf("system blocks = %d, want 2", len(system))
	}
	if system[0].Get("cache_control").Exists() {
		t.Fatalf("system[0] must not carry cache_control: %s", system[0].Raw)
	}
	if got := system[1].Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("system[1].cache_control.type = %q, want ephemeral", got)
	}
}

func TestConvertOpenAIRequestToClaude_DeduplicatesToolResults(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"user","content":"Run tools"},
			{"role":"assistant","tool_calls":[
				{"id":"call_dup","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_dup","content":"first output"},
			{"role":"assistant","content":"Next step","tool_calls":[
				{"id":"call_other","type":"function","function":{"name":"search","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_dup","content":"final output"},
			{"role":"tool","tool_call_id":"call_other","content":"search output"},
			{"role":"tool","tool_call_id":"","content":"empty id output"}
		]
	}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-test", inputJSON, false)
	root := util.ParseGJSONBytesNoCopy(out)

	messages := root.Get("messages").Array()
	if len(messages) < 5 {
		t.Fatalf("expected at least 5 messages, got %d. Output: %s", len(messages), string(out))
	}

	// Message 1: assistant tool_use call_dup
	if got := messages[1].Get("content.0.id").String(); got != "call_dup" {
		t.Fatalf("messages[1].content.0.id = %q, want call_dup", got)
	}

	// Message 2: user tool_result for call_dup with final payload, before assistant message 3
	if got := messages[2].Get("content.0.type").String(); got != "tool_result" {
		t.Fatalf("messages[2].content.0.type = %q, want tool_result", got)
	}
	if got := messages[2].Get("content.0.tool_use_id").String(); got != "call_dup" {
		t.Fatalf("messages[2].content.0.tool_use_id = %q, want call_dup", got)
	}
	if got := messages[2].Get("content.0.content").String(); got != "final output" {
		t.Fatalf("messages[2].content.0.content = %q, want 'final output'", got)
	}

	// Message 3: assistant Next step + tool_use call_other
	if got := messages[3].Get("content.0.text").String(); got != "Next step" {
		t.Fatalf("messages[3].content.0.text = %q, want 'Next step'", got)
	}
	if got := messages[3].Get("content.1.id").String(); got != "call_other" {
		t.Fatalf("messages[3].content.1.id = %q, want call_other", got)
	}

	// Message 4: user tool_results for call_other (search output) and empty id output; call_dup should NOT be repeated here
	msg4Blocks := messages[4].Get("content").Array()
	if len(msg4Blocks) != 2 {
		t.Fatalf("expected 2 tool_result blocks in message 4, got %d. Output: %s", len(msg4Blocks), string(out))
	}
	if got := msg4Blocks[0].Get("tool_use_id").String(); got != "call_other" {
		t.Fatalf("msg4Blocks[0].tool_use_id = %q, want call_other", got)
	}
	if got := msg4Blocks[0].Get("content").String(); got != "search output" {
		t.Fatalf("msg4Blocks[0].content = %q, want 'search output'", got)
	}
	if got := msg4Blocks[1].Get("content").String(); got != "empty id output" {
		t.Fatalf("msg4Blocks[1].content = %q, want 'empty id output'", got)
	}
}

func TestConvertOpenAIRequestToClaude_MaxTokensAndMaxCompletionTokens(t *testing.T) {
	tests := []struct {
		name      string
		rawJSON   string
		wantLimit int64
	}{
		{
			name:      "only max_completion_tokens",
			rawJSON:   `{"messages":[{"role":"user","content":"hi"}],"max_completion_tokens":128000}`,
			wantLimit: 128000,
		},
		{
			name:      "only max_tokens",
			rawJSON:   `{"messages":[{"role":"user","content":"hi"}],"max_tokens":4096}`,
			wantLimit: 4096,
		},
		{
			name:      "both present prefers max_tokens",
			rawJSON:   `{"messages":[{"role":"user","content":"hi"}],"max_tokens":4096,"max_completion_tokens":128000}`,
			wantLimit: 4096,
		},
		{
			name:      "neither present uses default template limit",
			rawJSON:   `{"messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 32000,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := ConvertOpenAIRequestToClaude("claude-opus-4-1-20250805", []byte(tc.rawJSON), false)
			got := ojson.GetBytesNoCopy(out, "max_tokens").Int()
			if got != tc.wantLimit {
				t.Fatalf("max_tokens = %d, want %d. Output: %s", got, tc.wantLimit, string(out))
			}
		})
	}
}

func TestConvertOpenAIRequestToClaude_OmittedMaxTokensUsesRegistryLimit(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		rawJSON   string
		wantLimit int64
	}{
		{
			name:      "opus 5.5 omitted field uses 128k registry limit",
			model:     "claude-opus-5-5",
			rawJSON:   `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 128000,
		},
		{
			name:      "opus 5.5 null max_tokens uses 128k registry limit",
			model:     "claude-opus-5-5",
			rawJSON:   `{"model":"claude-opus-5-5","max_tokens":null,"messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 128000,
		},
		{
			name:      "opus 5.5 null max_completion_tokens uses 128k registry limit",
			model:     "claude-opus-5-5",
			rawJSON:   `{"model":"claude-opus-5-5","max_completion_tokens":null,"messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 128000,
		},
		{
			name:      "null max_tokens falls back to explicit max_completion_tokens",
			model:     "claude-opus-5-5",
			rawJSON:   `{"model":"claude-opus-5-5","max_tokens":null,"max_completion_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 4096,
		},
		{
			name:      "sonnet 4.6 omitted field uses 64k registry limit",
			model:     "claude-sonnet-4-6",
			rawJSON:   `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 64000,
		},
		{
			name:      "fable 5.1 omitted field keeps conservative 64k ceiling",
			model:     "claude-fable-5-1",
			rawJSON:   `{"model":"claude-fable-5-1","messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 64000,
		},
		{
			name:      "haiku 3.5 omitted field uses 8192 registry limit",
			model:     "claude-3-5-haiku-20241022",
			rawJSON:   `{"model":"claude-3-5-haiku-20241022","messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 8192,
		},
		{
			name:      "unregistered model omitted field falls back to 32000",
			model:     "claude-test",
			rawJSON:   `{"model":"claude-test","messages":[{"role":"user","content":"hi"}]}`,
			wantLimit: 32000,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, errConvert := ConvertOpenAIRequestToClaude(tc.model, []byte(tc.rawJSON), false)
			if errConvert != nil {
				t.Fatalf("convert: %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != tc.wantLimit {
				t.Fatalf("max_tokens = %d, want %d. Output: %s", got, tc.wantLimit, string(out))
			}
		})
	}
}

func TestConvertOpenAIRequestToClaude_PreservesCallerSuppliedMetadataUserID(t *testing.T) {
	testCases := []struct {
		name     string
		rawJSON  string
		expected string
	}{
		{
			name:     "plain string",
			rawJSON:  `{"model":"claude-test","metadata":{"user_id":"custom-user-123"},"messages":[{"role":"user","content":"hello"}]}`,
			expected: "custom-user-123",
		},
		{
			name:     "special characters and json string",
			rawJSON:  `{"model":"claude-test","metadata":{"user_id":"foo\"bar\nbaz\\qux"},"messages":[{"role":"user","content":"hello"}]}`,
			expected: "foo\"bar\nbaz\\qux",
		},
		{
			name:     "claude code json format",
			rawJSON:  `{"model":"claude-test","metadata":{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000000\",\"session_id\":\"11111111-2222-4333-8444-555555555555\"}"},"messages":[{"role":"user","content":"hello"}]}`,
			expected: `{"device_id":"0000000000000000000000000000000000000000000000000000000000000000","session_id":"11111111-2222-4333-8444-555555555555"}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := ConvertOpenAIRequestToClaude("claude-test", []byte(tc.rawJSON), false)
			if !ojson.ValidBytes(out) {
				t.Fatalf("output is invalid json: %s", string(out))
			}
			got := ojson.GetBytesNoCopy(out, "metadata.user_id").String()
			if got != tc.expected {
				t.Fatalf("metadata.user_id = %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestConvertOpenAIRequestToClaude_PreservesOpenAIUserField(t *testing.T) {
	raw := []byte(`{"model":"claude-test","user":"openai-user-456","messages":[{"role":"user","content":"hello"}]}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-test", raw, false)
	if !ojson.ValidBytes(out) {
		t.Fatalf("output is invalid json: %s", string(out))
	}
	got := ojson.GetBytesNoCopy(out, "metadata.user_id").String()
	if got != "openai-user-456" {
		t.Fatalf("metadata.user_id = %q, want %q", got, "openai-user-456")
	}
}

func TestConvertOpenAIRequestToClaude_DifferentSessionsProduceDifferentUserIDs(t *testing.T) {
	a := []byte(`{"model":"claude-test","prompt_cache_key":"session-a","messages":[{"role":"user","content":"hello"}]}`)
	b := []byte(`{"model":"claude-test","prompt_cache_key":"session-b","messages":[{"role":"user","content":"hello"}]}`)
	outA, _ := ConvertOpenAIRequestToClaude("claude-test", a, false)
	outB, _ := ConvertOpenAIRequestToClaude("claude-test", b, false)
	idA := ojson.GetBytesNoCopy(outA, "metadata.user_id").String()
	idB := ojson.GetBytesNoCopy(outB, "metadata.user_id").String()
	if idA == idB {
		t.Fatalf("different prompt_cache_key produced identical metadata.user_id: %q", idA)
	}
}

func TestConvertOpenAIRequestToClaude_DeterministicWithoutSessionKey(t *testing.T) {
	first := []byte(`{"model":"claude-test","messages":[{"role":"user","content":"stable first message"}]}`)
	second := []byte(`{"model":"claude-test","messages":[{"role":"user","content":"stable first message"},{"role":"assistant","content":"hi"},{"role":"user","content":"second message"}]}`)
	outFirst, _ := ConvertOpenAIRequestToClaude("claude-test", first, false)
	outSecond, _ := ConvertOpenAIRequestToClaude("claude-test", second, false)
	idFirst := ojson.GetBytesNoCopy(outFirst, "metadata.user_id").String()
	idSecond := ojson.GetBytesNoCopy(outSecond, "metadata.user_id").String()
	if idFirst == "" || idFirst == "unknown" {
		t.Fatalf("expected non-empty derived user_id, got %q", idFirst)
	}
	if idFirst != idSecond {
		t.Fatalf("turn growth changed derived user_id: %q vs %q", idFirst, idSecond)
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatJSONSchema(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [{"role": "user", "content": "Extract facts from: Yesterday it rained in Beijing."}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "extracted_facts",
				"strict": true,
				"schema": {
					"type": "object",
					"properties": {
						"facts": {
							"type": "array",
							"items": { "type": "string" }
						}
					},
					"required": ["facts"]
				}
			}
		}
	}`)

	out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	schema := ojson.GetBytes(inputJSON, "response_format.json_schema.schema")
	if got := ojson.GetBytesNoCopy(out, "output_config.format.type").String(); got != "json_schema" {
		t.Fatalf("output_config.format.type = %q. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "output_config.format.schema").Raw; got != schema.Raw {
		t.Fatalf("output_config.format.schema = %s, want %s", got, schema.Raw)
	}
	if keys := ojson.GetBytesNoCopy(out, "output_config.format").Map(); len(keys) != 2 {
		t.Fatalf("output_config.format must hold only type and schema. Output: %s", string(out))
	}
	if ojson.GetBytesNoCopy(out, "system").Exists() {
		t.Fatalf("expected no system instruction without a description. Output: %s", string(out))
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatJSONSchemaByModel(t *testing.T) {
	for _, tc := range []struct {
		model  string
		native bool
	}{
		{"claude-sonnet-4-20250514", false},
		{"claude-opus-4-20250514", false},
		{"claude-opus-4-1-20250805", false},
		{"anthropic/claude-sonnet-4", false},
		{"claude-3-7-sonnet-20250219", false},
		{"claude-3-5-haiku-20241022", false},
		{"claude-sonnet-4-5-20250929", true},
		{"claude-opus-4-5-20251101", true},
		{"claude-haiku-4-5-20251001", true},
		{"claude-sonnet-5-5", true},
		{"an-unknown-model", true},
	} {
		t.Run(tc.model, func(t *testing.T) {
			inputJSON := []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"Hi."}],` +
				`"response_format":{"type":"json_schema","json_schema":{"name":"facts","schema":{"type":"object","properties":{"facts":{"type":"string"}},"required":["facts"]}}}}`)
			out, _ := ConvertOpenAIRequestToClaude(tc.model, inputJSON, false)
			hasFormat := ojson.GetBytesNoCopy(out, "output_config.format").Exists()
			hasInstruction := strings.Contains(ojson.GetBytesNoCopy(out, "system").Raw, "conforms strictly")
			if hasFormat != tc.native || hasInstruction == tc.native {
				t.Fatalf("output_config.format = %v, instruction = %v, want native = %v. Output: %s", hasFormat, hasInstruction, tc.native, string(out))
			}
		})
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatJSONSchemaKeepsKeyOrder(t *testing.T) {
	schema := `{"required":["b","a"],"properties":{"b":{"type":"string"},"a":{"type":"integer"}},"type":"object"}`
	inputJSON := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"Hi."}],` +
		`"response_format":{"type":"json_schema","json_schema":{"name":"order","schema":` + schema + `}}}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	if got := ojson.GetBytesNoCopy(out, "output_config.format.schema").Raw; got != schema {
		t.Fatalf("output_config.format.schema = %s, want %s", got, schema)
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatJSONSchemaKeepsDescription(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [{"role": "user", "content": "Suggest a recipe."}],
		"response_format": {"type": "json_schema", "json_schema": {"name": "recipe", "description": "A dish for two, ready in 20 minutes.", "schema": {"type": "object", "properties": {"title": {"type": "string"}}, "required": ["title"]}}}
	}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	if !ojson.GetBytesNoCopy(out, "output_config.format.schema").IsObject() {
		t.Fatalf("output_config.format missing. Output: %s", string(out))
	}
	system := ojson.GetBytesNoCopy(out, "system").Raw
	if !strings.Contains(system, "A dish for two, ready in 20 minutes.") || !strings.Contains(system, "Schema Name: recipe") {
		t.Fatalf("expected schema name and description in system prompt. Output: %s", string(out))
	}
	if strings.Contains(system, "conforms strictly") || strings.Contains(system, `\"properties\"`) {
		t.Fatalf("schema must not be repeated as text. Output: %s", string(out))
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatJSONSchemaKeepsEffort(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"reasoning_effort": "high",
		"messages": [{"role": "user", "content": "Extract facts."}],
		"response_format": {"type": "json_schema", "json_schema": {"name": "facts", "schema": {"type": "object", "properties": {"facts": {"type": "string"}}, "required": ["facts"]}}}
	}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	if got := ojson.GetBytesNoCopy(out, "output_config.effort").String(); got != "high" {
		t.Fatalf("output_config.effort = %q. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "output_config.format.schema.required.0").String(); got != "facts" {
		t.Fatalf("output_config.format missing beside effort. Output: %s", string(out))
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatJSONSchemaWithoutSchema(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [{"role": "user", "content": "Return JSON."}],
		"response_format": {"type": "json_schema", "json_schema": {"name": "no_schema"}}
	}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	if ojson.GetBytesNoCopy(out, "output_config.format").Exists() {
		t.Fatalf("output_config.format without a schema. Output: %s", string(out))
	}
	if !strings.Contains(ojson.GetBytesNoCopy(out, "system").Raw, "valid JSON object") {
		t.Fatalf("expected JSON object instruction in system prompt. Output: %s", string(out))
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatJSONObject(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [{"role": "user", "content": "Return a JSON object."}],
		"response_format": {
			"type": "json_object"
		}
	}`)

	out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	system := ojson.GetBytesNoCopy(out, "system")
	if !system.Exists() || !system.IsArray() || len(system.Array()) == 0 {
		t.Fatalf("system blocks missing or empty. Output: %s", string(out))
	}

	foundJSONInstruction := false
	for _, block := range system.Array() {
		text := block.Get("text").String()
		if strings.Contains(text, "JSON object") {
			foundJSONInstruction = true
			break
		}
	}
	if !foundJSONInstruction {
		t.Fatalf("expected JSON object instruction in system prompt. Output: %s", string(out))
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatPreservesExistingSystem(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [
			{"role": "system", "content": "Custom operator instruction."},
			{"role": "user", "content": "Extract facts."}
		],
		"response_format": {
			"type": "json_object"
		}
	}`)

	out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	system := ojson.GetBytesNoCopy(out, "system")
	if !system.Exists() || !system.IsArray() || len(system.Array()) < 2 {
		t.Fatalf("expected at least 2 system blocks (original + response_format). Output: %s", string(out))
	}

	hasOriginal := false
	hasResponseFormat := false
	for _, block := range system.Array() {
		text := block.Get("text").String()
		if strings.Contains(text, "Custom operator instruction.") {
			hasOriginal = true
		}
		if strings.Contains(text, "JSON object") {
			hasResponseFormat = true
		}
	}
	if !hasOriginal || !hasResponseFormat {
		t.Fatalf("expected both original system and response_format instruction. Output: %s", string(out))
	}
}

func TestConvertOpenAIRequestToClaude_ResponseFormatAbsentOrTextNoOp(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "absent",
			body: `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"plain text"}]}`,
		},
		{
			name: "type text",
			body: `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"plain text"}],"response_format":{"type":"text"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(tt.body), false)
			if ojson.GetBytesNoCopy(out, "system").Exists() {
				t.Fatalf("system blocks should not be created when response_format is absent or text. Output: %s", string(out))
			}
		})
	}
}

// Anthropic only accepts cache_control on the tool_result block itself, never
// inside tool_result.content. A part-level marker on an OpenAI tool message
// must be hoisted to the block, while ordinary message parts keep theirs.
func TestConvertOpenAIRequestToClaude_ToolResultPartCacheControlHoisted(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"user","content":[{"type":"text","text":"Use calc for 2+2.","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"calc","arguments":"{\"expr\":\"2+2\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"4","cache_control":{"type":"ephemeral"}}]}
		],
		"tools":[{"type":"function","function":{"name":"calc","description":"calc","parameters":{"type":"object","properties":{"expr":{"type":"string"}},"required":["expr"]}}}]
	}`)
	out, _ := ConvertOpenAIRequestToClaude("claude-test", inputJSON, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("message count = %d, want 3. Output: %s", len(messages), string(out))
	}

	// Ordinary user content parts keep their part-level cache_control.
	firstText := messages[0].Get("content.0")
	if got := firstText.Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("user text part cache_control.type = %q, want ephemeral (must not be stripped). Output: %s", got, string(out))
	}

	// The tool_result block carries the hoisted marker.
	toolResult := messages[2].Get("content.0")
	if got := toolResult.Get("type").String(); got != "tool_result" {
		t.Fatalf("messages[2].content[0].type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := toolResult.Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("tool_result block cache_control.type = %q, want ephemeral (hoisted from the part). Output: %s", got, string(out))
	}

	// ... and the inner content parts carry no cache_control.
	innerParts := toolResult.Get("content").Array()
	for i, part := range innerParts {
		if part.Get("cache_control").Exists() {
			t.Fatalf("tool_result.content[%d] must not carry cache_control. Output: %s", i, string(out))
		}
	}
}

func TestConvertOpenAIRequestToClaude_ToolChoice(t *testing.T) {
	t.Run("none produces type none", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "Answer without calling tools."}],
			"tool_choice": "none",
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}},
				{"type": "function", "function": {"name": "tool_b", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		if gotType != "none" {
			t.Fatalf("expected tool_choice.type to be 'none', got %q. Output: %s", gotType, result)
		}
	})

	t.Run("object none produces type none", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "Answer without calling tools."}],
			"tool_choice": {"type": "none"},
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		if gotType != "none" {
			t.Fatalf("expected tool_choice.type to be 'none', got %q. Output: %s", gotType, result)
		}
	})

	t.Run("allowed_tools filters tools and sets auto mode", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "Use tool_b"}],
			"tool_choice": {
				"type": "allowed_tools",
				"allowed_tools": {
					"mode": "auto",
					"tools": [{"type": "function", "function": {"name": "tool_b"}}]
				}
			},
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}},
				{"type": "function", "function": {"name": "tool_b", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		tools := ojson.GetBytesNoCopy(result, "tools").Array()
		if gotType != "auto" {
			t.Fatalf("expected tool_choice type='auto', got %q. Output: %s", gotType, result)
		}
		if len(tools) != 1 || tools[0].Get("name").String() != "tool_b" {
			t.Fatalf("expected tools to contain only tool_b, got %v. Output: %s", tools, result)
		}
	})

	t.Run("allowed_tools multi function filters tools and supports required mode", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "Use tools"}],
			"tool_choice": {
				"type": "allowed_tools",
				"allowed_tools": {
					"mode": "required",
					"tools": [
						{"type": "function", "function": {"name": "tool_b"}},
						{"type": "function", "function": {"name": "tool_c"}}
					]
				}
			},
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}},
				{"type": "function", "function": {"name": "tool_b", "parameters": {"type": "object", "properties": {}}}},
				{"type": "function", "function": {"name": "tool_c", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		tools := ojson.GetBytesNoCopy(result, "tools").Array()
		if gotType != "any" {
			t.Fatalf("expected tool_choice type='any', got %q. Output: %s", gotType, result)
		}
		if len(tools) != 2 {
			t.Fatalf("expected 2 tools, got %d. Output: %s", len(tools), result)
		}
	})

	t.Run("parallel_tool_calls false adds disable_parallel_tool_use", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "test"}],
			"tool_choice": "required",
			"parallel_tool_calls": false,
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		gotDisable := ojson.GetBytesNoCopy(result, "tool_choice.disable_parallel_tool_use").Bool()
		if gotType != "any" || !gotDisable {
			t.Fatalf("expected type='any' with disable_parallel_tool_use=true, got type=%q disable=%v. Output: %s", gotType, gotDisable, result)
		}
	})

	t.Run("parallel_tool_calls null does not add disable_parallel_tool_use", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "test"}],
			"tool_choice": "required",
			"parallel_tool_calls": null,
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotDisable := ojson.GetBytesNoCopy(result, "tool_choice.disable_parallel_tool_use")
		if gotDisable.Exists() && gotDisable.Bool() {
			t.Fatalf("expected disable_parallel_tool_use to not be true for parallel_tool_calls=null. Output: %s", result)
		}
	})

	t.Run("parallel_tool_calls true does not add disable_parallel_tool_use", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "test"}],
			"tool_choice": "required",
			"parallel_tool_calls": true,
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotDisable := ojson.GetBytesNoCopy(result, "tool_choice.disable_parallel_tool_use")
		if gotDisable.Exists() && gotDisable.Bool() {
			t.Fatalf("expected disable_parallel_tool_use to not be true for parallel_tool_calls=true. Output: %s", result)
		}
	})

	t.Run("omitted tool_choice with parallel_tool_calls false sets auto with disable_parallel_tool_use", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "test"}],
			"parallel_tool_calls": false,
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		gotDisable := ojson.GetBytesNoCopy(result, "tool_choice.disable_parallel_tool_use").Bool()
		if gotType != "auto" || !gotDisable {
			t.Fatalf("expected type='auto' with disable_parallel_tool_use=true, got type=%q disable=%v. Output: %s", gotType, gotDisable, result)
		}
	})

	t.Run("empty allowed_tools fails closed to type none", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "test"}],
			"tool_choice": {
				"type": "allowed_tools",
				"allowed_tools": {
					"tools": []
				}
			},
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		if gotType != "none" {
			t.Fatalf("expected tool_choice type='none', got %q. Output: %s", gotType, result)
		}
	})

	t.Run("function choice with missing name fails closed to type none", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "test"}],
			"tool_choice": {"type": "function", "function": {}},
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		gotType := ojson.GetBytesNoCopy(result, "tool_choice.type").String()
		if gotType != "none" {
			t.Fatalf("expected tool_choice type='none', got %q. Output: %s", gotType, result)
		}
	})

	t.Run("tool_choice null does not set tool_choice", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "test"}],
			"tool_choice": null,
			"tools": [
				{"type": "function", "function": {"name": "tool_a", "parameters": {"type": "object", "properties": {}}}}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		if ojson.GetBytesNoCopy(result, "tool_choice").Exists() {
			t.Fatalf("expected tool_choice not to be set when tool_choice is null, got: %s", result)
		}
	})
}

func TestConvertOpenAIRequestToClaude_ToolStrict(t *testing.T) {
	t.Run("preserves strict true on function tool", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "hi"}],
			"tools": [
				{
					"type": "function",
					"function": {
						"name": "tool_a",
						"description": "Controlled tool.",
						"strict": true,
						"parameters": {"type": "object", "properties": {}}
					}
				}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		toolStrict := ojson.GetBytesNoCopy(result, "tools.0.strict")
		if !toolStrict.Exists() {
			t.Fatalf("expected tools.0.strict to exist in Claude output: %s", result)
		}
		if !toolStrict.Bool() {
			t.Fatalf("expected tools.0.strict to be true, got %v", toolStrict.Value())
		}
	})

	t.Run("preserves strict true when on top level tool", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "hi"}],
			"tools": [
				{
					"type": "function",
					"strict": true,
					"function": {
						"name": "tool_b",
						"description": "Controlled tool.",
						"parameters": {"type": "object", "properties": {}}
					}
				}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		toolStrict := ojson.GetBytesNoCopy(result, "tools.0.strict")
		if !toolStrict.Exists() || !toolStrict.Bool() {
			t.Fatalf("expected tools.0.strict to be true, got %s", result)
		}
	})

	t.Run("preserves strict false on function tool", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "hi"}],
			"tools": [
				{
					"type": "function",
					"function": {
						"name": "tool_c",
						"description": "Controlled tool.",
						"strict": false,
						"parameters": {"type": "object", "properties": {}}
					}
				}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		toolStrict := ojson.GetBytesNoCopy(result, "tools.0.strict")
		if !toolStrict.Exists() {
			t.Fatalf("expected tools.0.strict to exist in Claude output: %s", result)
		}
		if toolStrict.Bool() {
			t.Fatalf("expected tools.0.strict to be false, got %v", toolStrict.Value())
		}
	})

	t.Run("omits strict when not provided", func(t *testing.T) {
		inputJSON := `{
			"model": "claude-sonnet-4-6",
			"messages": [{"role": "user", "content": "hi"}],
			"tools": [
				{
					"type": "function",
					"function": {
						"name": "tool_d",
						"description": "Controlled tool.",
						"parameters": {"type": "object", "properties": {}}
					}
				}
			]
		}`
		result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)
		if ojson.GetBytesNoCopy(result, "tools.0.strict").Exists() {
			t.Fatalf("expected tools.0.strict to be omitted when not provided, got %s", result)
		}
	})
}

func TestConvertOpenAIRequestToClaude_SanitizesToolNamesAndProvidesFallbackSchema(t *testing.T) {
	inputJSON := `{
		"model": "claude-sonnet-4-6",
		"messages": [
			{
				"role": "assistant",
				"content": "calling tool",
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "mcp.server.special:get_time",
							"arguments": "{}"
						}
					}
				]
			},
			{
				"role": "tool",
				"tool_call_id": "call_1",
				"content": "12:00 PM"
			},
			{
				"role": "user",
				"content": "continue"
			}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "mcp.server.special:get_time",
					"description": "Get current time"
				}
			},
			{
				"type": "function",
				"function": {
					"name": "clean_tool",
					"description": "Parameterless clean tool"
				}
			}
		],
		"tool_choice": {
			"type": "function",
			"function": {
				"name": "mcp.server.special:get_time"
			}
		}
	}`

	result, _ := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(inputJSON), false)

	// 1. Tool name in declarations must be sanitized
	tool0Name := ojson.GetBytesNoCopy(result, "tools.0.name").String()
	if tool0Name != "mcp_server_special_get_time" {
		t.Fatalf("tools.0.name = %q, want mcp_server_special_get_time. Output: %s", tool0Name, result)
	}

	// 2. Parameterless tool must have a fallback input_schema object
	tool0Schema := ojson.GetBytesNoCopy(result, "tools.0.input_schema")
	if !tool0Schema.Exists() || tool0Schema.Get("type").String() != "object" {
		t.Fatalf("tools.0.input_schema = %s, want object schema. Output: %s", tool0Schema, result)
	}
	tool1Schema := ojson.GetBytesNoCopy(result, "tools.1.input_schema")
	if !tool1Schema.Exists() || tool1Schema.Get("type").String() != "object" {
		t.Fatalf("tools.1.input_schema = %s, want object schema. Output: %s", tool1Schema, result)
	}

	// 3. Historical tool_use name in assistant turn must be sanitized
	toolUseName := ojson.GetBytesNoCopy(result, "messages.0.content.1.name").String()
	if toolUseName != "mcp_server_special_get_time" {
		t.Fatalf("messages.0.content.1.name = %q, want mcp_server_special_get_time. Output: %s", toolUseName, result)
	}

	// 4. Tool choice function name must be sanitized
	toolChoiceName := ojson.GetBytesNoCopy(result, "tool_choice.name").String()
	if toolChoiceName != "mcp_server_special_get_time" {
		t.Fatalf("tool_choice.name = %q, want mcp_server_special_get_time. Output: %s", toolChoiceName, result)
	}
}

func TestConvertOpenAIRequestToClaude_DropsEmptyAndWhitespaceTextBlocks(t *testing.T) {
	inputJSON := `{
		"model": "claude-sonnet-5",
		"messages": [
			{
				"role": "system",
				"content": [
					{"type": "text", "text": "System rule"},
					{"type": "text", "text": ""},
					{"type": "text", "text": "   "}
				],
				"cache_control": {"type": "ephemeral"}
			},
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Reply with exactly OK."},
					{"type": "text", "text": ""},
					{"type": "text", "text": " \n\t "}
				],
				"cache_control": {"type": "ephemeral"}
			}
		]
	}`

	result, err := ConvertOpenAIRequestToClaude("claude-sonnet-5", []byte(inputJSON), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	root := util.ParseGJSONBytesNoCopy(result)

	system := root.Get("system").Array()
	if len(system) != 1 {
		t.Fatalf("system block count = %d, want 1. system=%s", len(system), root.Get("system").Raw)
	}
	if got := system[0].Get("text").String(); got != "System rule" {
		t.Fatalf("system.0.text = %q, want %q", got, "System rule")
	}
	if got := system[0].Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("system.0.cache_control.type = %q, want ephemeral", got)
	}

	content := root.Get("messages.0.content").Array()
	if len(content) != 1 {
		t.Fatalf("messages.0.content count = %d, want 1. content=%s", len(content), root.Get("messages.0.content").Raw)
	}
	if got := content[0].Get("text").String(); got != "Reply with exactly OK." {
		t.Fatalf("messages.0.content.0.text = %q, want %q", got, "Reply with exactly OK.")
	}
	if got := content[0].Get("cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("messages.0.content.0.cache_control.type = %q, want ephemeral", got)
	}

	mixedTTL := `{
		"model": "claude-sonnet-5",
		"messages": [
			{
				"role": "system",
				"content": [
					{"type": "text", "text": "S1"},
					{"type": "text", "text": "", "cache_control": {"type": "ephemeral", "ttl": "1h"}},
					{"type": "text", "text": "S2", "cache_control": {"type": "ephemeral", "ttl": "5m"}},
					{"type": "text", "text": "S3"}
				]
			},
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "A"},
					{"type": "text", "text": "", "cache_control": {"type": "ephemeral", "ttl": "1h"}},
					{"type": "text", "text": "B", "cache_control": {"type": "ephemeral", "ttl": "5m"}},
					{"type": "text", "text": "C"}
				]
			}
		]
	}`
	outMixed, errMixed := ConvertOpenAIRequestToClaude("claude-sonnet-5", []byte(mixedTTL), false)
	if errMixed != nil {
		t.Fatalf("unexpected error: %v", errMixed)
	}
	mixedRoot := util.ParseGJSONBytesNoCopy(outMixed)
	if got := mixedRoot.Get("system.0.cache_control.ttl").String(); got != "1h" {
		t.Fatalf("system.0.cache_control.ttl = %q, want 1h", got)
	}
	if got := mixedRoot.Get("system.1.cache_control.ttl").String(); got != "5m" {
		t.Fatalf("system.1.cache_control.ttl = %q, want 5m", got)
	}
	if mixedRoot.Get("system.2.cache_control").Exists() {
		t.Fatalf("system.2 must not receive cache_control from middle empty part")
	}
	if got := mixedRoot.Get("messages.0.content.0.cache_control.ttl").String(); got != "1h" {
		t.Fatalf("messages.0.content.0.cache_control.ttl = %q, want 1h", got)
	}
	if got := mixedRoot.Get("messages.0.content.1.cache_control.ttl").String(); got != "5m" {
		t.Fatalf("messages.0.content.1.cache_control.ttl = %q, want 5m", got)
	}
	if mixedRoot.Get("messages.0.content.2.cache_control").Exists() {
		t.Fatalf("messages.0.content.2 must not receive cache_control from middle empty part")
	}
}

func TestConvertOpenAIRequestToClaude_IgnoresNullAndInvalidOptionalFields(t *testing.T) {
	t.Run("null top_p stop and max_tokens with max_completion_tokens", func(t *testing.T) {
		input := `{"model":"claude-sonnet-4-6","max_tokens":null,"max_completion_tokens":1024,"top_p":null,"stop":null,"messages":[{"role":"user","content":"hi"}]}`
		out, errConvert := ConvertOpenAIRequestToClaude("claude-sonnet-4-6", []byte(input), false)
		if errConvert != nil {
			t.Fatalf("unexpected error: %v", errConvert)
		}
		root := util.ParseGJSONBytesNoCopy(out)
		if got := root.Get("max_tokens").Int(); got != 1024 {
			t.Fatalf("max_tokens = %d, want 1024; output=%s", got, out)
		}
		if root.Get("top_p").Exists() {
			t.Fatalf("top_p must be omitted when null; output=%s", out)
		}
		if root.Get("stop_sequences").Exists() {
			t.Fatalf("stop_sequences must be omitted when stop is null; output=%s", out)
		}
	})

	t.Run("non-positive or non-numeric max_tokens falls back", func(t *testing.T) {
		cases := []struct {
			name      string
			input     string
			wantLimit int64
		}{
			{
				name:      "zero max_tokens falls back to max_completion_tokens",
				input:     `{"model":"claude-sonnet-4-6","max_tokens":0,"max_completion_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`,
				wantLimit: 1024,
			},
			{
				name:      "negative max_tokens keeps default",
				input:     `{"model":"claude-test","max_tokens":-5,"messages":[{"role":"user","content":"hi"}]}`,
				wantLimit: 32000,
			},
			{
				name:      "string max_tokens keeps default",
				input:     `{"model":"claude-test","max_tokens":"","messages":[{"role":"user","content":"hi"}]}`,
				wantLimit: 32000,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out, errConvert := ConvertOpenAIRequestToClaude("claude-test", []byte(tc.input), false)
				if errConvert != nil {
					t.Fatalf("unexpected error: %v", errConvert)
				}
				if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != tc.wantLimit {
					t.Fatalf("max_tokens = %d, want %d; output=%s", got, tc.wantLimit, out)
				}
			})
		}
	})

	t.Run("top_p numeric zero preserved and non-number omitted", func(t *testing.T) {
		numOut, _ := ConvertOpenAIRequestToClaude("claude-test", []byte(`{"top_p":0,"messages":[{"role":"user","content":"hi"}]}`), false)
		if got := ojson.GetBytesNoCopy(numOut, "top_p"); !got.Exists() || got.Float() != 0 {
			t.Fatalf("numeric top_p=0 should be preserved; output=%s", numOut)
		}
		strOut, _ := ConvertOpenAIRequestToClaude("claude-test", []byte(`{"top_p":"0.5","messages":[{"role":"user","content":"hi"}]}`), false)
		if ojson.GetBytesNoCopy(strOut, "top_p").Exists() {
			t.Fatalf("non-numeric top_p should be omitted; output=%s", strOut)
		}
	})

	t.Run("stop empty string and array with null or empty items", func(t *testing.T) {
		emptyStrOut, _ := ConvertOpenAIRequestToClaude("claude-test", []byte(`{"stop":"","messages":[{"role":"user","content":"hi"}]}`), false)
		if ojson.GetBytesNoCopy(emptyStrOut, "stop_sequences").Exists() {
			t.Fatalf("stop_sequences must be omitted for empty stop string; output=%s", emptyStrOut)
		}

		emptyArrOut, _ := ConvertOpenAIRequestToClaude("claude-test", []byte(`{"stop":[null,""],"messages":[{"role":"user","content":"hi"}]}`), false)
		if ojson.GetBytesNoCopy(emptyArrOut, "stop_sequences").Exists() {
			t.Fatalf("stop_sequences must be omitted when array only has null/empty; output=%s", emptyArrOut)
		}

		mixedArrOut, _ := ConvertOpenAIRequestToClaude("claude-test", []byte(`{"stop":["END",null,"","\n",123],"messages":[{"role":"user","content":"hi"}]}`), false)
		seqs := ojson.GetBytesNoCopy(mixedArrOut, "stop_sequences").Array()
		if len(seqs) != 2 || seqs[0].String() != "END" || seqs[1].String() != "\n" {
			t.Fatalf("stop_sequences = %s, want [\"END\",\"\\n\"]; output=%s", ojson.GetBytesNoCopy(mixedArrOut, "stop_sequences").Raw, mixedArrOut)
		}

		newlineOut, _ := ConvertOpenAIRequestToClaude("claude-test", []byte(`{"stop":"\n","messages":[{"role":"user","content":"hi"}]}`), false)
		newlineSeqs := ojson.GetBytesNoCopy(newlineOut, "stop_sequences").Array()
		if len(newlineSeqs) != 1 || newlineSeqs[0].String() != "\n" {
			t.Fatalf("stop_sequences = %s, want [\"\\n\"]; output=%s", ojson.GetBytesNoCopy(newlineOut, "stop_sequences").Raw, newlineOut)
		}
	})
}

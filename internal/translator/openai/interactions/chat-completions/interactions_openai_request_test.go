package chat_completions

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertInteractionsRequestToOpenAIPreservesExpressibleFields(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAI("gpt-test", []byte(`{"model":"gpt-test","tool_choice":{"type":"function","function":{"name":"lookup"}},"response_modalities":["text","image"],"service_tier":"priority","input":"hi"}`), false)
	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.function.name").String(); got != "lookup" {
		t.Fatalf("tool_choice.function.name = %q, want lookup. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "modalities.0").String(); got != "text" {
		t.Fatalf("modalities.0 = %q, want text. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "modalities.1").String(); got != "image" {
		t.Fatalf("modalities.1 = %q, want image. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "service_tier").String(); got != "priority" {
		t.Fatalf("service_tier = %q, want priority. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIRequestToInteractionsMapsMessagesToolsAndStream(t *testing.T) {
	raw := []byte(`{"model":"gemini-3.1-flash-lite","stream":true,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"今天北京的天气怎么样？"}],"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}}}],"tool_choice":"auto","max_completion_tokens":128}`)
	out, _ := ConvertOpenAIRequestToInteractions("gemini-3.1-flash-lite", raw, false)
	if got := ojson.GetBytesNoCopy(out, "model").String(); got != "gemini-3.1-flash-lite" {
		t.Fatalf("model = %q, want gemini-3.1-flash-lite. Output: %s", got, string(out))
	}
	if !ojson.GetBytesNoCopy(out, "stream").Bool() {
		t.Fatalf("stream should be true. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "system_instruction").String(); got != "be brief" {
		t.Fatalf("system_instruction = %q, want be brief. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.type").String(); got != "user_input" {
		t.Fatalf("input.0.type = %q, want user_input. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.text").String(); got != "今天北京的天气怎么样？" {
		t.Fatalf("input text = %q. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.type").String(); got != "function" {
		t.Fatalf("tools.0.type = %q, want function. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != "get_weather" {
		t.Fatalf("tool name = %q, want get_weather. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.parameters.properties.location.type").String(); got != "string" {
		t.Fatalf("tool schema missing. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice").String(); got != "auto" {
		t.Fatalf("tool_choice = %q, want auto. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.max_output_tokens").Int(); got != 128 {
		t.Fatalf("max_output_tokens = %d, want 128. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIRequestToInteractionsMapsToolCallsAndResults(t *testing.T) {
	raw := []byte(`{"model":"gemini-3.1-flash-lite","messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"}]}`)
	out, _ := ConvertOpenAIRequestToInteractions("gemini-3.1-flash-lite", raw, false)
	if got := ojson.GetBytesNoCopy(out, "input.0.type").String(); got != "function_call" {
		t.Fatalf("input.0.type = %q, want function_call. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.id").String(); got != "call_1" {
		t.Fatalf("id = %q, want call_1. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "input.0.call_id").Exists() {
		t.Fatalf("function_call should not have call_id parameter. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.arguments.q").String(); got != "x" {
		t.Fatalf("arguments.q = %q, want x. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.type").String(); got != "function_result" {
		t.Fatalf("input.1.type = %q, want function_result. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.name").String(); got != "lookup" {
		t.Fatalf("name = %q, want lookup. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.call_id").String(); got != "call_1" {
		t.Fatalf("call_id = %q, want call_1. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "input.1.id").Exists() {
		t.Fatalf("function_result should not have id parameter. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.result").String(); got != "ok" {
		t.Fatalf("result = %q, want ok. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIRequestToInteractionsInfersToolNamesForOutOfOrderResults(t *testing.T) {
	raw := []byte(`{
		"model": "gemini-3.1-flash-lite",
		"messages": [
			{
				"role": "assistant",
				"tool_calls": [
					{"id": "call_1", "type": "function", "function": {"name": "lookup", "arguments": "{\"q\":\"x\"}"}},
					{"id": "call_2", "type": "function", "function": {"name": "weather", "arguments": "{\"city\":\"bj\"}"}}
				]
			},
			{"role": "tool", "tool_call_id": "call_2", "content": "sunny"},
			{"role": "tool", "tool_call_id": "call_1", "content": "found"}
		]
	}`)
	out, _ := ConvertOpenAIRequestToInteractions("gemini-3.1-flash-lite", raw, false)
	// input.0: function_call call_1 (lookup)
	// input.1: function_call call_2 (weather)
	// input.2: function_result call_2 (weather)
	// input.3: function_result call_1 (lookup)
	if got := ojson.GetBytesNoCopy(out, "input.2.call_id").String(); got != "call_2" {
		t.Fatalf("input.2.call_id = %q, want call_2. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.name").String(); got != "weather" {
		t.Fatalf("input.2.name = %q, want weather. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.3.call_id").String(); got != "call_1" {
		t.Fatalf("input.3.call_id = %q, want call_1. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.3.name").String(); got != "lookup" {
		t.Fatalf("input.3.name = %q, want lookup. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIAcceptsImageContent(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAI("gpt-test", []byte(`{"model":"gpt-test","input":[{"type":"user_input","content":[{"type":"image","mime_type":"image/png","data":"aGVsbG8="}]}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "image_url" {
		t.Fatalf("content type = %q, want image_url. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.image_url.url").String(); got != "data:image/png;base64,aGVsbG8=" {
		t.Fatalf("image url = %q, want data:image/png;base64,aGVsbG8=. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIPreservesNonImageMediaContent(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAI("gpt-test", []byte(`{"model":"gpt-test","input":[{"type":"user_input","content":[{"type":"audio","mime_type":"audio/wav","data":"UklGRg=="},{"type":"video","mime_type":"video/mp4","data":"AAAAIGZ0eXA="},{"type":"document","mime_type":"application/pdf","data":"JVBERi0="}]}]}`), false)

	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String(); got != "input_audio" {
		t.Fatalf("audio content type = %q, want input_audio. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.input_audio.format").String(); got != "wav" {
		t.Fatalf("audio format = %q, want wav. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.1.type").String(); got != "video_url" {
		t.Fatalf("video content type = %q, want video_url. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.2.type").String(); got != "file" {
		t.Fatalf("document content type = %q, want file. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIWithToolMessagesDirect(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAI("gpt-test", []byte(`{"model":"gpt-test","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]},{"type":"function_call","name":"lookup","call_id":"call_1","arguments":{"q":"x"}},{"type":"function_result","name":"lookup","call_id":"call_1","result":{"ok":true}}]}`), false)
	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_calls.0.function.name").String(); got != "lookup" {
		t.Fatalf("tool call name = %q, want lookup. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_calls.0.function.arguments").String(); got != `{"q":"x"}` {
		t.Fatalf("tool call arguments = %q, want JSON object string. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String(); got != "call_1" {
		t.Fatalf("tool_call_id = %q, want call_1. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIRequestToInteractions_AntigravitySanitizesGenerationConfigAndSetsAgentConfig(t *testing.T) {
	raw := []byte(`{
		"model":"antigravity-preview-05-2026",
		"messages":[{"role":"user","content":"search"}],
		"max_tokens":1024,
		"temperature":0.5,
		"top_p":0.9,
		"tools":[{"type":"function","function":{"name":"search","parameters":{"type":"object"}}}]
	}`)
	out, _ := ConvertOpenAIRequestToInteractions("antigravity-preview-05-2026", raw, false)
	// generation_config should not contain temperature, top_p, max_output_tokens
	for _, knob := range []string{"temperature", "top_p", "top_k", "stop_sequences", "max_output_tokens"} {
		if ojson.GetBytesNoCopy(out, "generation_config."+knob).Exists() {
			t.Fatalf("generation_config.%s should be stripped for antigravity model. Output: %s", knob, string(out))
		}
	}
	if got := ojson.GetBytesNoCopy(out, "agent_config.max_total_tokens").Int(); got != 1024 {
		t.Fatalf("agent_config.max_total_tokens = %d, want 1024. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIRequestToInteractions_PreservesEnvironmentIDAndPreviousInteractionID(t *testing.T) {
	raw := []byte(`{
		"model":"antigravity-preview-05-2026",
		"messages":[{"role":"user","content":"continue"}],
		"previous_response_id":"v1_prev123",
		"environment_id":"env_456"
	}`)
	out, _ := ConvertOpenAIRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "previous_interaction_id").String(); got != "v1_prev123" {
		t.Fatalf("previous_interaction_id = %q, want v1_prev123. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "environment_id").String(); got != "env_456" {
		t.Fatalf("environment_id = %q, want env_456. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIRequestToInteractionsRenamesConflictingAntigravityTools(t *testing.T) {
	raw := []byte(`{"model":"antigravity-preview-05-2026","messages":[{"role":"user","content":"read it"}],"tools":[
		{"type":"function","function":{"name":"read_file","description":"r","parameters":{"type":"object"}}},
		{"type":"function","function":{"name":"write_file","description":"w","parameters":{"type":"object"}}},
		{"type":"function","function":{"name":"execute_code","description":"e","parameters":{"type":"object"}}},
		{"type":"function","function":{"name":"web_search","description":"s","parameters":{"type":"object"}}}
	]}`)
	out, _ := ConvertOpenAIRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != "external_read_file" {
		t.Fatalf("tools.0.name = %q, want external_read_file. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.1.name").String(); got != "external_write_file" {
		t.Fatalf("tools.1.name = %q, want external_write_file. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.2.name").String(); got != "external_execute_code" {
		t.Fatalf("tools.2.name = %q, want external_execute_code. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.3.name").String(); got != "web_search" {
		t.Fatalf("tools.3.name = %q, want web_search (unchanged). Output: %s", got, string(out))
	}
	outNonAnti, _ := ConvertOpenAIRequestToInteractions("gemini-3.1-flash-lite", raw, false)
	if got := ojson.GetBytesNoCopy(outNonAnti, "tools.0.name").String(); got != "read_file" {
		t.Fatalf("gemini tools.0.name = %q, want read_file (no rename). Output: %s", got, string(outNonAnti))
	}
}

func TestConvertOpenAIRequestToInteractionsRenamesConflictingAntigravityToolCallsAndResultsInHistory(t *testing.T) {
	raw := []byte(`{"model":"antigravity-preview-05-2026","messages":[
		{"role":"user","content":"read it"},
		{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"/tmp/x\"}"}}]},
		{"role":"tool","name":"read_file","tool_call_id":"call_1","content":"hello file"}
	],"tools":[
		{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}
	]}`)
	out, _ := ConvertOpenAIRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "input.1.name").String(); got != "external_read_file" {
		t.Fatalf("input.1.name (function_call) = %q, want external_read_file. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.name").String(); got != "external_read_file" {
		t.Fatalf("input.2.name (function_result) = %q, want external_read_file. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIRequestToInteractionsRenamesConflictingToolChoice(t *testing.T) {
	raw := []byte(`{
		"model":"antigravity-preview-05-2026",
		"messages":[{"role":"user","content":"read it"}],
		"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],
		"tool_choice":{"type":"function","function":{"name":"read_file"}}
	}`)
	out, _ := ConvertOpenAIRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.mode").String(); got != "any" {
		t.Fatalf("generation_config.tool_choice.allowed_tools.mode = %q, want any. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.tools.0").String(); got != "external_read_file" {
		t.Fatalf("generation_config.tool_choice.allowed_tools.tools.0 = %q, want external_read_file. Output: %s", got, string(out))
	}
	outNonAnti, _ := ConvertOpenAIRequestToInteractions("gemini-3.1-flash-lite", raw, false)
	if got := ojson.GetBytesNoCopy(outNonAnti, "generation_config.tool_choice.allowed_tools.mode").String(); got != "any" {
		t.Fatalf("gemini tool_choice.allowed_tools.mode = %q, want any. Output: %s", got, string(outNonAnti))
	}
	if got := ojson.GetBytesNoCopy(outNonAnti, "generation_config.tool_choice.allowed_tools.tools.0").String(); got != "read_file" {
		t.Fatalf("gemini tool_choice.allowed_tools.tools.0 = %q, want read_file (no rename). Output: %s", got, string(outNonAnti))
	}
}

func TestOpenAIChatInteractionsToolChoiceOfficialSpec(t *testing.T) {
	t.Run("OpenAI Chat required and allowed_tools emit official Interactions ToolChoiceConfig", func(t *testing.T) {
		reqReq := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}],"tool_choice":"required"}`)
		outReq, err := ConvertOpenAIRequestToInteractions("gemini-4-neon", reqReq, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(outReq, "generation_config.tool_choice").String(); got != "any" {
			t.Fatalf("required -> %q, want any. Output: %s", got, string(outReq))
		}

		reqAllowed := []byte(`{"model":"antigravity-preview","messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"read_file"}},{"type":"function","function":{"name":"search"}}]}} }`)
		outAllowed, err := ConvertOpenAIRequestToInteractions("antigravity-preview", reqAllowed, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(outAllowed, "generation_config.tool_choice.allowed_tools.mode").String(); got != "auto" {
			t.Fatalf("allowed_tools.mode = %q, want auto. Output: %s", got, string(outAllowed))
		}
		if got := ojson.GetBytesNoCopy(outAllowed, "generation_config.tool_choice.allowed_tools.tools.0").String(); got != "external_read_file" {
			t.Fatalf("allowed_tools.tools.0 = %q, want external_read_file. Output: %s", got, string(outAllowed))
		}
		if got := ojson.GetBytesNoCopy(outAllowed, "generation_config.tool_choice.allowed_tools.tools.1").String(); got != "search" {
			t.Fatalf("allowed_tools.tools.1 = %q, want search. Output: %s", got, string(outAllowed))
		}
	})

	t.Run("Interactions ToolChoiceConfig translates accurately to OpenAI Chat", func(t *testing.T) {
		cases := []struct {
			name       string
			model      string
			toolChoice string
			wantRaw    string
		}{
			{name: "any", model: "gpt-test", toolChoice: `"any"`, wantRaw: `"required"`},
			{name: "validated", model: "gpt-test", toolChoice: `"validated"`, wantRaw: `"auto"`},
			{name: "single any", model: "gpt-test", toolChoice: `{"allowed_tools":{"mode":"any","tools":["lookup"]}}`, wantRaw: `{"type":"function","function":{"name":"lookup"}}`},
			{name: "single auto stays allowed_tools", model: "gpt-test", toolChoice: `{"allowed_tools":{"mode":"auto","tools":["lookup"]}}`, wantRaw: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"lookup"}}]}}`},
			{name: "multi any", model: "gpt-test", toolChoice: `{"allowed_tools":{"mode":"any","tools":["a","b"]}}`, wantRaw: `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}]}}`},
			{name: "antigravity reverse un-renames tool name", model: "antigravity-preview", toolChoice: `{"allowed_tools":{"mode":"any","tools":["external_read_file"]}}`, wantRaw: `{"type":"function","function":{"name":"read_file"}}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"model":"` + tc.model + `","input":"hi","generation_config":{"tool_choice":` + tc.toolChoice + `}}`)
				out, err := ConvertInteractionsRequestToOpenAI(tc.model, raw, false)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantRaw {
					t.Fatalf("tool_choice = %s, want %s. Output: %s", got, tc.wantRaw, string(out))
				}
			})
		}
	})
}

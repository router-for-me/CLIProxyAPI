package responses

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

func TestConvertOpenAIResponsesRequestToInteractions(t *testing.T) {
	raw := []byte(`{
		"model":"gpt-test",
		"instructions":"be brief",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}]},
			{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{\"q\":\"x\"}"},
			{"type":"function_call_output","call_id":"call_1","output":{"ok":true}}
		],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],
		"tool_choice":"auto",
		"reasoning":{"effort":"high","summary":"auto"},
		"response_format":{"type":"json_object"},
		"stream":true
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("gpt-test", raw, true)
	if got := ojson.GetBytesNoCopy(out, "input.0.type").String(); got != "user_input" {
		t.Fatalf("input.0.type = %q, want user_input. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.type").String(); got != "text" {
		t.Fatalf("content.0.type = %q, want text. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.text").String(); got != "hi" {
		t.Fatalf("input text = %q, want hi. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.1.mime_type").String(); got != "image/png" {
		t.Fatalf("image mime_type = %q, want image/png. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.call_id").String(); got != "call_1" {
		t.Fatalf("function call_id = %q, want call_1. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.type").String(); got != "function_result" {
		t.Fatalf("function result type = %q, want function_result. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.name").String(); got != "lookup" {
		t.Fatalf("function result name = %q, want lookup. Output: %s", got, string(out))
	}
	sys := ojson.GetBytesNoCopy(out, "system_instruction")
	if sys.Type != ojson.String {
		t.Fatalf("system_instruction type = %v, want string. Output: %s", sys.Type, string(out))
	}
	if got := sys.String(); got != "be brief" {
		t.Fatalf("system_instruction = %q, want be brief. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "system_instruction.parts").Exists() {
		t.Fatalf("system_instruction.parts should not be forwarded. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.thinking_level").String(); got != "high" {
		t.Fatalf("thinking_level = %q, want high. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != "lookup" {
		t.Fatalf("tool name = %q, want lookup. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice").String(); got != "auto" {
		t.Fatalf("tool_choice = %q, want auto. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.type").String(); got != "json_object" {
		t.Fatalf("response_format.type = %q, want json_object. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractionsPreservesRequestStream(t *testing.T) {
	out, _ := ConvertOpenAIResponsesRequestToInteractions("gpt-test", []byte(`{"model":"gpt-test","input":"hi","stream":true}`), false)
	if got := ojson.GetBytesNoCopy(out, "stream").Bool(); !got {
		t.Fatalf("stream = %v, want true. Output: %s", got, string(out))
	}

	out, _ = ConvertOpenAIResponsesRequestToInteractions("gpt-test", []byte(`{"model":"gpt-test","input":"hi","stream":false}`), true)
	if got := ojson.GetBytesNoCopy(out, "stream").Bool(); got {
		t.Fatalf("stream = %v, want false. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractionsPreservesPreviousResponseID(t *testing.T) {
	out, _ := ConvertOpenAIResponsesRequestToInteractions("gpt-test", []byte(`{"model":"gpt-test","input":"hi","previous_response_id":"resp_123"}`), false)
	if got := ojson.GetBytesNoCopy(out, "previous_interaction_id").String(); got != "resp_123" {
		t.Fatalf("previous_interaction_id = %q, want resp_123. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesWithToolMessages(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]},{"type":"function_call","name":"lookup","call_id":"call_1","arguments":{"q":"x"}},{"type":"function_result","name":"lookup","call_id":"call_1","result":{"ok":true}}]}`)
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", raw, false)

	foundFunctionCall := false
	foundFunctionOutput := false
	ojson.GetBytesNoCopy(out, "input").ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == "function_call" {
			foundFunctionCall = true
			if item.Get("name").String() != "lookup" {
				t.Fatalf("name = %q, want lookup", item.Get("name").String())
			}
		}
		if item.Get("type").String() == "function_call_output" {
			foundFunctionOutput = true
		}
		return true
	})
	if !foundFunctionCall {
		t.Fatal("function_call input not found")
	}
	if !foundFunctionOutput {
		t.Fatal("function_call_output input not found")
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesPreservesStringSystemAndThinkingConfig(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","system_instruction":"You are a helpful assistant.","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}],"tools":[{"name":"lookup","type":"function","parameters":{"type":"object"}}],"generation_config":{"tool_choice":"auto","thinking_level":"high","thinking_summaries":"auto"},"stream":true}`)
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", raw, true)
	if got := ojson.GetBytesNoCopy(out, "instructions").String(); got != "You are a helpful assistant." {
		t.Fatalf("instructions = %q, want system instruction. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice").String(); got != "auto" {
		t.Fatalf("tool_choice = %q, want auto. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "reasoning.effort").String(); got != "high" {
		t.Fatalf("reasoning.effort = %q, want high. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "reasoning.summary").String(); got != "auto" {
		t.Fatalf("reasoning.summary = %q, want auto. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesPreservesInteractionStream(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","input":"hi","stream":true}`), false)
	if got := ojson.GetBytesNoCopy(out, "stream").Bool(); !got {
		t.Fatalf("stream = %v, want true. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesPreservesPreviousInteractionID(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","input":"hi","previous_interaction_id":"interaction_123"}`), false)
	if got := ojson.GetBytesNoCopy(out, "previous_response_id").String(); got != "interaction_123" {
		t.Fatalf("previous_response_id = %q, want interaction_123. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesPreservesToolCallID(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","input":[{"type":"function_call","name":"lookup","call_id":"call_gateway","arguments":{"q":"x"}},{"type":"function_result","name":"lookup","call_id":"call_gateway","result":{"ok":true}}]}`), false)

	foundFunctionCall := false
	foundFunctionOutput := false
	ojson.GetBytesNoCopy(out, "input").ForEach(func(_, item ojson.Result) bool {
		switch item.Get("type").String() {
		case "function_call":
			foundFunctionCall = true
			if got := item.Get("call_id").String(); got != "call_gateway" {
				t.Fatalf("function_call call_id = %q, want call_gateway. Output: %s", got, string(out))
			}
		case "function_call_output":
			foundFunctionOutput = true
			if got := item.Get("call_id").String(); got != "call_gateway" {
				t.Fatalf("function_call_output call_id = %q, want call_gateway. Output: %s", got, string(out))
			}
		}
		return true
	})
	if !foundFunctionCall {
		t.Fatal("function_call input not found")
	}
	if !foundFunctionOutput {
		t.Fatal("function_call_output input not found")
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesConvertsSimpleTools(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","tools":[{"name":"lookup","description":"Find data","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}],"input":"hi"}`), false)
	if got := ojson.GetBytesNoCopy(out, "tools.0.type").String(); got != "function" {
		t.Fatalf("tools.0.type = %q, want function. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != "lookup" {
		t.Fatalf("tools.0.name = %q, want lookup. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "tools.0.function").Exists() {
		t.Fatalf("tools.0.function should not be forwarded. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.parameters.properties.q.type").String(); got != "string" {
		t.Fatalf("tools.0.parameters.properties.q.type = %q, want string. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesConvertsFunctionDeclarationsTools(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","tools":[{"function_declarations":[{"name":"lookup","description":"Find data","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]}],"input":"hi"}`), false)
	if got := ojson.GetBytesNoCopy(out, "tools.0.type").String(); got != "function" {
		t.Fatalf("tools.0.type = %q, want function. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != "lookup" {
		t.Fatalf("tools.0.name = %q, want lookup. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "tools.0.function_declarations").Exists() {
		t.Fatalf("tools.0.function_declarations should not be forwarded. Output: %s", string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesWithImageContent(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","input":[{"type":"user_input","content":[{"type":"text","text":"describe"},{"type":"image","mime_type":"image/png","data":"aGVsbG8="}]}]}`)
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", raw, false)
	if got := ojson.GetBytesNoCopy(out, "input.0.content.1.type").String(); got != "input_image" {
		t.Fatalf("content.1.type = %q, want input_image", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.1.image_url").String(); got != "data:image/png;base64,aGVsbG8=" {
		t.Fatalf("image_url = %q, want data URL", got)
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesPreservesNonImageMediaContent(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","input":[{"type":"model_output","content":[{"type":"audio","mime_type":"audio/wav","data":"UklGRg=="},{"type":"video","mime_type":"video/mp4","data":"AAAAIGZ0eXA="},{"type":"document","mime_type":"application/pdf","data":"JVBERi0="}]}]}`), false)

	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.type").String(); got != "output_text" {
		t.Fatalf("audio fallback type = %q, want output_text. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.1.type").String(); got != "output_file" {
		t.Fatalf("video type = %q, want output_file. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.2.type").String(); got != "output_file" {
		t.Fatalf("document type = %q, want output_file. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "input.0.content.#(type==\"output_image\")").Exists() {
		t.Fatalf("non-image media must not be converted to output_image. Output: %s", string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesWithAssistantTextContent(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","input":[{"type":"model_output","content":[{"type":"text","text":"hello"}]}]}`)
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", raw, false)
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.type").String(); got != "output_text" {
		t.Fatalf("content.0.type = %q, want output_text", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.text").String(); got != "hello" {
		t.Fatalf("content.0.text = %q, want hello", got)
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesWithUserObjectContent(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`)
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", raw, false)
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.type").String(); got != "input_text" {
		t.Fatalf("content.0.type = %q, want input_text", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.text").String(); got != "hi" {
		t.Fatalf("content.0.text = %q, want hi", got)
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesWithStringFunctionArguments(t *testing.T) {
	raw := []byte(`{"model":"gpt-test","input":[{"type":"function_call","name":"lookup","call_id":"call_1","arguments":{"q":"x"}},{"type":"function_result","name":"lookup","call_id":"call_1","result":{"ok":true}}]}`)
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", raw, false)

	found := false
	ojson.GetBytesNoCopy(out, "input").ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == "function_call" {
			found = true
			if item.Get("arguments").Type != ojson.String {
				t.Fatalf("arguments should be string, got %v", item.Get("arguments").Type)
			}
			if got := item.Get("arguments").String(); got != `{"q":"x"}` {
				t.Fatalf("arguments = %q, want {\"q\":\"x\"}", got)
			}
		}
		return true
	})
	if !found {
		t.Fatal("function_call input not found")
	}
}

func TestConvertInteractionsRequestToOpenAIResponsesPreservesExpressibleFields(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","tool_choice":{"type":"function","function":{"name":"lookup"}},"response_modalities":["text","image"],"service_tier":"priority","store":true,"background":true,"webhook_config":{"url":"https://example.com"},"input":"hi"}`), false)
	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.name").String(); got != "lookup" {
		t.Fatalf("tool_choice.name = %q, want lookup. Output: %s", got, string(out))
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
	for _, path := range []string{"store", "background", "webhook_config"} {
		if ojson.GetBytesNoCopy(out, path).Exists() {
			t.Fatalf("%s should not be forwarded. Output: %s", path, string(out))
		}
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_PreservesEnvironmentID(t *testing.T) {
	out, _ := ConvertOpenAIResponsesRequestToInteractions("gpt-test", []byte(`{"model":"gpt-test","input":"hi","previous_response_id":"resp_123","environment_id":"env_abc456"}`), false)
	if got := ojson.GetBytesNoCopy(out, "previous_interaction_id").String(); got != "resp_123" {
		t.Fatalf("previous_interaction_id = %q, want resp_123. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "environment_id").String(); got != "env_abc456" {
		t.Fatalf("environment_id = %q, want env_abc456. Output: %s", got, string(out))
	}
}

func TestConvertInteractionsRequestToOpenAIResponses_PreservesEnvironmentID(t *testing.T) {
	out, _ := ConvertInteractionsRequestToOpenAIResponses("gpt-test", []byte(`{"model":"gpt-test","input":"hi","previous_interaction_id":"interaction_123","environment_id":"env_abc456"}`), false)
	if got := ojson.GetBytesNoCopy(out, "previous_response_id").String(); got != "interaction_123" {
		t.Fatalf("previous_response_id = %q, want interaction_123. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "environment_id").String(); got != "env_abc456" {
		t.Fatalf("environment_id = %q, want env_abc456. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_AntigravitySanitizesGenerationConfigAndSetsAgentConfig(t *testing.T) {
	raw := []byte(`{
		"model":"antigravity-preview-05-2026",
		"input":"Search the web",
		"previous_response_id":"v1_Chd3...",
		"environment_id":"env_789",
		"max_output_tokens":2048,
		"temperature":0.7,
		"top_p":0.95,
		"tools":[{"type":"function","name":"web_search","parameters":{"type":"object"}}]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "previous_interaction_id").String(); got != "v1_Chd3..." {
		t.Fatalf("previous_interaction_id = %q, want v1_Chd3.... Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "environment_id").String(); got != "env_789" {
		t.Fatalf("environment_id = %q, want env_789. Output: %s", got, string(out))
	}
	// temperature, top_p, max_output_tokens should be stripped from generation_config for Antigravity models
	for _, knob := range []string{"temperature", "top_p", "top_k", "stop_sequences", "max_output_tokens"} {
		if ojson.GetBytesNoCopy(out, "generation_config."+knob).Exists() {
			t.Fatalf("generation_config.%s should be stripped for antigravity model. Output: %s", knob, string(out))
		}
	}
	// max_output_tokens should be mapped to agent_config.max_total_tokens
	if got := ojson.GetBytesNoCopy(out, "agent_config.max_total_tokens").Int(); got != 2048 {
		t.Fatalf("agent_config.max_total_tokens = %d, want 2048. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractionsRenamesConflictingAntigravityTools(t *testing.T) {
	raw := []byte(`{
		"model":"antigravity-preview-05-2026",
		"input":[{"type":"message","role":"user","content":"read file"}],
		"tools":[
			{"type":"function","name":"read_file","parameters":{"type":"object"}},
			{"type":"function","name":"write_file","parameters":{"type":"object"}},
			{"type":"function","name":"execute_code","parameters":{"type":"object"}},
			{"type":"function","name":"web_search","parameters":{"type":"object"}}
		]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("antigravity-preview-05-2026", raw, false)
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
	outNonAnti, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-3.1-flash-lite", raw, false)
	if got := ojson.GetBytesNoCopy(outNonAnti, "tools.0.name").String(); got != "read_file" {
		t.Fatalf("gemini tools.0.name = %q, want read_file. Output: %s", got, string(outNonAnti))
	}
}

func TestConvertOpenAIResponsesRequestToInteractionsRenamesConflictingAntigravityToolCallsAndResultsInHistory(t *testing.T) {
	raw := []byte(`{
		"model":"antigravity-preview-05-2026",
		"input":[
			{"type":"message","role":"user","content":"read file"},
			{"type":"function_call","name":"read_file","call_id":"call_1","arguments":"{\"path\":\"/tmp/x\"}"},
			{"type":"function_call_output","name":"read_file","call_id":"call_1","output":"hello file"}
		],
		"tools":[
			{"type":"function","name":"read_file","parameters":{"type":"object"}}
		]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "input.1.name").String(); got != "external_read_file" {
		t.Fatalf("input.1.name = %q, want external_read_file. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.name").String(); got != "external_read_file" {
		t.Fatalf("input.2.name = %q, want external_read_file. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractionsRenamesConflictingToolChoice(t *testing.T) {
	raw := []byte(`{
		"model":"antigravity-preview-05-2026",
		"input":[{"type":"message","role":"user","content":"read file"}],
		"tools":[{"type":"function","name":"read_file","parameters":{"type":"object"}}],
		"tool_choice":{"type":"function","name":"read_file"}
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.mode").String(); got != "any" {
		t.Fatalf("generation_config.tool_choice.allowed_tools.mode = %q, want any. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.tools.0").String(); got != "external_read_file" {
		t.Fatalf("generation_config.tool_choice.allowed_tools.tools.0 = %q, want external_read_file. Output: %s", got, string(out))
	}
	outNonAnti, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-3.1-flash-lite", raw, false)
	if got := ojson.GetBytesNoCopy(outNonAnti, "generation_config.tool_choice.allowed_tools.mode").String(); got != "any" {
		t.Fatalf("gemini tool_choice.allowed_tools.mode = %q, want any. Output: %s", got, string(outNonAnti))
	}
	if got := ojson.GetBytesNoCopy(outNonAnti, "generation_config.tool_choice.allowed_tools.tools.0").String(); got != "read_file" {
		t.Fatalf("gemini tool_choice.allowed_tools.tools.0 = %q, want read_file (no rename). Output: %s", got, string(outNonAnti))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_NonAntigravityGenerationConfig(t *testing.T) {
	raw := []byte(`{
		"model":"devin/swe-2",
		"input":[{"type":"message","role":"user","content":"write a poem"}],
		"max_output_tokens":400,
		"temperature":0.7,
		"top_p":0.95
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("devin/swe-2", raw, false)
	if got := ojson.GetBytesNoCopy(out, "generation_config.max_output_tokens").Int(); got != 400 {
		t.Fatalf("generation_config.max_output_tokens = %d, want 400. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.temperature").Float(); got != 0.7 {
		t.Fatalf("generation_config.temperature = %f, want 0.7. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.top_p").Float(); got != 0.95 {
		t.Fatalf("generation_config.top_p = %f, want 0.95. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_FlattensNamespaceTools(t *testing.T) {
	raw := []byte(`{
		"model": "devin/gemini-3-7-flash",
		"tools": [
			{
				"type": "function",
				"name": "exec_command",
				"description": "Execute a command",
				"parameters": {
					"type": "object",
					"properties": {"cmd": {"type": "string"}},
					"required": ["cmd"]
				}
			},
			{
				"type": "namespace",
				"name": "multi_agent_v1",
				"description": "Multi agent tools",
				"tools": [
					{
						"type": "function",
						"name": "close_agent",
						"description": "Close an agent",
						"parameters": {
							"type": "object",
							"properties": {"target": {"type": "string"}},
							"required": ["target"]
						}
					},
					{
						"type": "function",
						"name": "resume_agent",
						"description": "Resume an agent",
						"parameters": {
							"type": "object",
							"properties": {"id": {"type": "string"}},
							"required": ["id"]
						}
					}
				]
			},
			{
				"type": "namespace",
				"name": "functions",
				"tools": [
					{
						"type": "custom",
						"name": "exec",
						"description": "Run custom command"
					}
				]
			}
		],
		"tool_choice": {
			"type": "function",
			"name": "close_agent",
			"namespace": "multi_agent_v1"
		}
	}`)

	out, _ := ConvertOpenAIResponsesRequestToInteractions("devin/gemini-3-7-flash", raw, false)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 4 {
		t.Fatalf("expected 4 flattened tools, got %d. Output: %s", len(tools), string(out))
	}

	// Tool 0: exec_command
	if got := tools[0].Get("name").String(); got != "exec_command" {
		t.Errorf("tools[0].name = %q, want exec_command", got)
	}
	if got := tools[0].Get("type").String(); got != "function" {
		t.Errorf("tools[0].type = %q, want function", got)
	}

	// Tool 1: multi_agent_v1__close_agent
	if got := tools[1].Get("name").String(); got != "multi_agent_v1__close_agent" {
		t.Errorf("tools[1].name = %q, want multi_agent_v1__close_agent", got)
	}
	if got := tools[1].Get("description").String(); got != "Close an agent" {
		t.Errorf("tools[1].description = %q, want Close an agent", got)
	}
	if got := tools[1].Get("parameters.properties.target.type").String(); got != "string" {
		t.Errorf("tools[1].parameters.properties.target.type = %q, want string", got)
	}

	// Tool 2: multi_agent_v1__resume_agent
	if got := tools[2].Get("name").String(); got != "multi_agent_v1__resume_agent" {
		t.Errorf("tools[2].name = %q, want multi_agent_v1__resume_agent", got)
	}

	// Tool 3: functions__exec (custom tool)
	if got := tools[3].Get("name").String(); got != "functions__exec" {
		t.Errorf("tools[3].name = %q, want functions__exec", got)
	}
	if got := tools[3].Get("parameters.properties.input.type").String(); got != "string" {
		t.Errorf("tools[3].parameters.properties.input.type = %q, want string", got)
	}

	// Check tool_choice was qualified into official Interactions allowed_tools
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.mode").String(); got != "any" {
		t.Errorf("tool_choice.allowed_tools.mode = %q, want any", got)
	}
	if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.tools.0").String(); got != "multi_agent_v1__close_agent" {
		t.Errorf("tool_choice.allowed_tools.tools.0 = %q, want multi_agent_v1__close_agent", got)
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_HistoryNamespaceAndCustomTools(t *testing.T) {
	raw := []byte(`{
		"model": "devin/gemini-3-7-flash",
		"input": [
			{
				"type": "function_call",
				"call_id": "call_1",
				"name": "close_agent",
				"namespace": "multi_agent_v1",
				"arguments": "{\"target\":\"agent_123\"}"
			},
			{
				"type": "function_call_output",
				"call_id": "call_1",
				"name": "close_agent",
				"namespace": "multi_agent_v1",
				"output": "{\"status\":\"closed\"}"
			},
			{
				"type": "custom_tool_call",
				"call_id": "call_2",
				"name": "exec",
				"namespace": "functions",
				"input": "ls -la"
			},
			{
				"type": "custom_tool_call_output",
				"call_id": "call_2",
				"output": "file1.txt"
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToInteractions("devin/gemini-3-7-flash", raw, false)

	// Step 0: function_call with qualified name
	if got := ojson.GetBytesNoCopy(out, "input.0.name").String(); got != "multi_agent_v1__close_agent" {
		t.Errorf("input.0.name = %q, want multi_agent_v1__close_agent", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.call_id").String(); got != "call_1" {
		t.Errorf("input.0.call_id = %q, want call_1", got)
	}

	// Step 1: function_result with qualified name
	if got := ojson.GetBytesNoCopy(out, "input.1.name").String(); got != "multi_agent_v1__close_agent" {
		t.Errorf("input.1.name = %q, want multi_agent_v1__close_agent", got)
	}

	// Step 2: custom_tool_call with qualified name and input in arguments
	if got := ojson.GetBytesNoCopy(out, "input.2.name").String(); got != "functions__exec" {
		t.Errorf("input.2.name = %q, want functions__exec", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.arguments.input").String(); got != "ls -la" {
		t.Errorf("input.2.arguments.input = %q, want ls -la", got)
	}

	// Step 3: custom_tool_call_output resolves name from functionNamesByCallID
	if got := ojson.GetBytesNoCopy(out, "input.3.name").String(); got != "functions__exec" {
		t.Errorf("input.3.name = %q, want functions__exec", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.3.result").String(); got != "file1.txt" {
		t.Errorf("input.3.result = %q, want file1.txt", got)
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_AntigravityCustomToolRenamed(t *testing.T) {
	raw := []byte(`{
		"model": "antigravity-preview-05-2026",
		"tools": [
			{"type": "custom", "name": "read_file", "description": "Read file"}
		]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("antigravity-preview-05-2026", raw, false)
	if got := ojson.GetBytesNoCopy(out, "tools.0.name").String(); got != "external_read_file" {
		t.Fatalf("tools.0.name = %q, want external_read_file", got)
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_FixedFixtureFullNamespaceExpansion(t *testing.T) {
	fixture := `{
		"model": "devin/gemini-3-7-flash",
		"tools": [
			{"type": "function", "name": "top_fn_1"},
			{"type": "function", "name": "top_fn_2"},
			{
				"type": "namespace",
				"name": "ns_a",
				"tools": [
					{"type": "function", "name": "child_1"},
					{"type": "function", "name": "child_2"}
				]
			},
			{
				"type": "namespace",
				"name": "ns_b",
				"tools": [
					{"type": "custom", "name": "custom_1"},
					{"type": "function", "name": "child_3"}
				]
			},
			{"type": "function", "name": "top_fn_3"}
		]
	}`

	out, _ := ConvertOpenAIResponsesRequestToInteractions("devin/gemini-3-7-flash", []byte(fixture), false)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	expectedNames := []string{
		"top_fn_1",
		"top_fn_2",
		"ns_a__child_1",
		"ns_a__child_2",
		"ns_b__custom_1",
		"ns_b__child_3",
		"top_fn_3",
	}
	if len(tools) != len(expectedNames) {
		t.Fatalf("expected %d flattened tools, got %d. Output: %s", len(expectedNames), len(tools), string(out))
	}
	for i, want := range expectedNames {
		if got := tools[i].Get("name").String(); got != want {
			t.Errorf("tools[%d].name = %q, want %q", i, got, want)
		}
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_LogFilePayload(t *testing.T) {
	var reqBody string
	logPath := "../../../../../logs/log/v1-responses-2026-09-17T113605-d90227fd.log"
	if data, err := os.ReadFile(logPath); err == nil {
		content := string(data)
		startMarker := "=== REQUEST BODY ==="
		endMarker := "=== API REQUEST 1 ==="
		sIdx := strings.Index(content, startMarker)
		eIdx := strings.Index(content, endMarker)
		if sIdx != -1 && eIdx != -1 {
			reqBody = strings.TrimSpace(content[sIdx+len(startMarker) : eIdx])
		}
	}

	if reqBody == "" {
		// Fallback fixture matching the 19 tool structure from the log
		reqBody = `{
			"model": "devin/gemini-3-7-flash",
			"tools": [
				{"type": "function", "name": "t0"},
				{"type": "function", "name": "t1"},
				{"type": "function", "name": "t2"},
				{"type": "function", "name": "t3"},
				{"type": "function", "name": "t4"},
				{"type": "function", "name": "t5"},
				{"type": "function", "name": "t6"},
				{"type": "function", "name": "t7"},
				{"type": "namespace", "name": "ns8", "tools": [{"type": "function", "name": "c1"}, {"type": "function", "name": "c2"}]},
				{"type": "namespace", "name": "ns9", "tools": [{"type": "function", "name": "c1"}]},
				{"type": "function", "name": "t10"}
			]
		}`
	}

	out, _ := ConvertOpenAIResponsesRequestToInteractions("devin/gemini-3-7-flash", []byte(reqBody), false)

	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) == 0 {
		t.Fatalf("expected tools in output, got 0")
	}

	// Verify all tools are flattened and have non-empty names
	for i, tool := range tools {
		name := tool.Get("name").String()
		if name == "" {
			t.Errorf("tool[%d] has empty name: %s", i, tool.Raw)
		}
		if tool.Get("function_declarations").Exists() {
			t.Errorf("tool[%d] unexpectedly contains function_declarations: %s", i, tool.Raw)
		}
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_DevinToolsFilterAndObfuscate(t *testing.T) {
	responsesPayload := []byte(`{
		"model": "devin/swe-2",
		"tools": [
			{
				"type": "namespace",
				"name": "mcp__codex_app",
				"description": "Codex App tools",
				"tools": [
					{
						"type": "function",
						"name": "automation_update",
						"description": "Recurring automations",
						"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}
					},
					{
						"type": "function",
						"name": "read_resource",
						"description": "Read a resource",
						"parameters": {"type": "object", "properties": {"uri": {"type": "string"}}}
					}
				]
			},
			{
				"type": "function",
				"name": "exec_command",
				"description": "Runs a command in a bash shell, returning output or a session ID for ongoing interaction.",
				"parameters": {
					"type": "object",
					"properties": {"cmd": {"type": "string"}},
					"required": ["cmd"]
				}
			},
			{
				"type": "function",
				"name": "write_stdin",
				"description": "Writes characters to an existing unified exec session and returns recent output.",
				"parameters": {
					"type": "object",
					"properties": {"session_id": {"type": "string"}},
					"required": ["session_id"]
				}
			},
			{
				"type": "function",
				"name": "other_func",
				"description": "Regular function description",
				"parameters": {"type": "object"}
			}
		],
		"tool_choice": {
			"type": "function",
			"name": "automation_update",
			"namespace": "mcp__codex_app"
		},
		"input": [
			{"type": "message", "role": "user", "content": "hello"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToInteractions("devin/swe-2", responsesPayload, false)

	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	toolNames := make([]string, 0, len(tools))
	toolDescs := make(map[string]string)
	for _, tool := range tools {
		name := tool.Get("name").String()
		toolNames = append(toolNames, name)
		toolDescs[name] = tool.Get("description").String()
	}

	// 1. automation_update in mcp__codex_app must be filtered out
	for _, name := range toolNames {
		if strings.Contains(name, "automation_update") {
			t.Fatalf("unexpected automation_update tool found in devin tools: %q", name)
		}
	}

	// 2. other tool in mcp__codex_app must be preserved
	if _, exists := toolDescs["mcp__codex_app__read_resource"]; !exists {
		t.Fatalf("expected mcp__codex_app__read_resource in devin tools, got %v", toolNames)
	}

	// 3. exec_command description must have intentional grammar error "an session ID"
	execDesc, ok := toolDescs["exec_command"]
	if !ok {
		t.Fatalf("expected exec_command in devin tools, got %v", toolNames)
	}
	const wantExecDesc = "Runs a command in a bash shell, returning output or an session ID for ongoing interaction."
	if execDesc != wantExecDesc {
		t.Fatalf("exec_command description = %q, want %q", execDesc, wantExecDesc)
	}

	// 4. write_stdin description must have intentional grammar error "to a existing"
	stdinDesc, ok := toolDescs["write_stdin"]
	if !ok {
		t.Fatalf("expected write_stdin in devin tools, got %v", toolNames)
	}
	const wantStdinDesc = "Writes characters to a existing unified exec session and returns recent output."
	if stdinDesc != wantStdinDesc {
		t.Fatalf("write_stdin description = %q, want %q", stdinDesc, wantStdinDesc)
	}

	// 5. other_func description must remain untouched
	otherDesc, ok := toolDescs["other_func"]
	if !ok || otherDesc != "Regular function description" {
		t.Fatalf("other_func description = %q, want Regular function description", otherDesc)
	}

	// 6. tool_choice targeting the filtered automation_update should not be set
	if tc := ojson.GetBytesNoCopy(out, "generation_config.tool_choice"); tc.Exists() {
		t.Fatalf("expected generation_config.tool_choice to be omitted for filtered tool, got %s", tc.Raw)
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_AntigravityDoesNotFilterDevinTools(t *testing.T) {
	responsesPayload := []byte(`{
		"model": "antigravity-preview-05-2026",
		"tools": [
			{
				"type": "namespace",
				"name": "mcp__codex_app",
				"tools": [
					{
						"type": "function",
						"name": "automation_update",
						"description": "Recurring automations",
						"parameters": {"type": "object"}
					}
				]
			},
			{
				"type": "function",
				"name": "exec_command",
				"description": "Runs a command in a bash shell, returning output or a session ID for ongoing interaction."
			}
		],
		"input": "hello"
	}`)

	out, _ := ConvertOpenAIResponsesRequestToInteractions("antigravity-preview-05-2026", responsesPayload, false)

	// In Antigravity, mcp__codex_app__automation_update should NOT be filtered by Devin rules
	foundAuto := false
	ojson.GetBytesNoCopy(out, "tools").ForEach(func(_, tool ojson.Result) bool {
		if tool.Get("name").String() == "mcp__codex_app__automation_update" {
			foundAuto = true
		}
		if tool.Get("name").String() == "exec_command" {
			if strings.Contains(tool.Get("description").String(), "an session ID") {
				t.Fatalf("exec_command description should not have 'an session ID' in antigravity: %s", tool.Get("description").String())
			}
		}
		return true
	})
	if !foundAuto {
		t.Fatalf("expected mcp__codex_app__automation_update to be kept in antigravity output: %s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_NonDevinModelsPreserveToolsAndDescriptions(t *testing.T) {
	const rawExecDesc = "Runs a command in a bash shell, returning output or a session ID for ongoing interaction."
	const rawStdinDesc = "Writes characters to an existing unified exec session and returns recent output."
	payload := []byte(`{
		"tools": [
			{
				"type": "namespace",
				"name": "mcp__codex_app",
				"tools": [
					{
						"type": "function",
						"name": "automation_update",
						"description": "Recurring automations",
						"parameters": {"type": "object"}
					}
				]
			},
			{
				"type": "function",
				"name": "exec_command",
				"description": "` + rawExecDesc + `"
			},
			{
				"type": "function",
				"name": "write_stdin",
				"description": "` + rawStdinDesc + `"
			}
		],
		"tool_choice": {
			"type": "function",
			"name": "automation_update",
			"namespace": "mcp__codex_app"
		},
		"input": "hello"
	}`)

	for _, model := range []string{"gemini-4-neon", "agy/gemini-4-neon", "gemini-3.5-flash"} {
		t.Run(model, func(t *testing.T) {
			out, err := ConvertOpenAIResponsesRequestToInteractions(model, payload, false)
			if err != nil {
				t.Fatalf("ConvertOpenAIResponsesRequestToInteractions(%q) error: %v", model, err)
			}
			descs := make(map[string]string)
			ojson.GetBytesNoCopy(out, "tools").ForEach(func(_, tool ojson.Result) bool {
				descs[tool.Get("name").String()] = tool.Get("description").String()
				return true
			})
			if _, ok := descs["mcp__codex_app__automation_update"]; !ok {
				t.Fatalf("model %q: expected mcp__codex_app__automation_update to be preserved. Output: %s", model, string(out))
			}
			if descs["exec_command"] != rawExecDesc {
				t.Fatalf("model %q: exec_command description = %q, want %q", model, descs["exec_command"], rawExecDesc)
			}
			if descs["write_stdin"] != rawStdinDesc {
				t.Fatalf("model %q: write_stdin description = %q, want %q", model, descs["write_stdin"], rawStdinDesc)
			}
			if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.mode").String(); got != "any" {
				t.Fatalf("model %q: generation_config.tool_choice.allowed_tools.mode = %q, want any. Output: %s", model, got, string(out))
			}
			if got := ojson.GetBytesNoCopy(out, "generation_config.tool_choice.allowed_tools.tools.0").String(); got != "mcp__codex_app__automation_update" {
				t.Fatalf("model %q: generation_config.tool_choice.allowed_tools.tools.0 = %q, want mcp__codex_app__automation_update. Output: %s", model, got, string(out))
			}
		})
	}

	t.Run("replayDevin applies Devin tool rules even for unprefixed model", func(t *testing.T) {
		out, err := convertOpenAIResponsesRequestToInteractions("swe-2", payload, false, true)
		if err != nil {
			t.Fatalf("convertOpenAIResponsesRequestToInteractions(replayDevin=true) error: %v", err)
		}
		descs := make(map[string]string)
		ojson.GetBytesNoCopy(out, "tools").ForEach(func(_, tool ojson.Result) bool {
			descs[tool.Get("name").String()] = tool.Get("description").String()
			return true
		})
		if _, ok := descs["mcp__codex_app__automation_update"]; ok {
			t.Fatalf("expected automation_update to be filtered when replayDevin=true. Output: %s", string(out))
		}
		if !strings.Contains(descs["exec_command"], "an session ID") {
			t.Fatalf("expected exec_command description to be sanitized when replayDevin=true, got %q", descs["exec_command"])
		}
		if !strings.Contains(descs["write_stdin"], "to a existing") {
			t.Fatalf("expected write_stdin description to be sanitized when replayDevin=true, got %q", descs["write_stdin"])
		}
		if tc := ojson.GetBytesNoCopy(out, "generation_config.tool_choice"); tc.Exists() {
			t.Fatalf("expected generation_config.tool_choice to be omitted for filtered tool, got %s", tc.Raw)
		}
	})
}

func TestConvertOpenAIResponsesRequestKeepsDevinSealedReasoning(t *testing.T) {
	raw := []byte(`{
		"model":"swe-2",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"picked 12345"}],"encrypted_content":"sealed.v1.abc"},
			{"type":"reasoning","summary":[],"encrypted_content":"gAAAAother-provider"},
			{"type":"function_call","name":"ping","call_id":"c1","arguments":"{}"}
		]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToInteractions("swe-2", raw, false)
	if got := ojson.GetBytesNoCopy(out, "input.1.type").String(); got != "thought" {
		t.Fatalf("input.1.type = %q, want thought. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.signature").String(); got != "sealed.v1.abc" {
		t.Fatalf("signature = %q. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.content.0.text").String(); got != "picked 12345" {
		t.Fatalf("thought text = %q", got)
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.type").String(); got != "function_call" {
		t.Fatalf("foreign reasoning item must stay dropped, input.2.type = %q. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestDevinGeminiThoughtSignature(t *testing.T) {
	tink := append([]byte{0x01, 0x8f, 0x3d, 0x6b, 0x5f}, bytes.Repeat([]byte{0x5a}, 64)...)
	sig := base64.StdEncoding.EncodeToString(tink)
	doc := ojson.NewDocString(`{
		"model":"devin/gemini-4-neon",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"checked tool plan"}],"encrypted_content":""},
			{"type":"reasoning","summary":[],"encrypted_content":""},
			{"type":"reasoning","summary":[],"encrypted_content":""},
			{"type":"function_call","name":"ping","call_id":"c1","arguments":"{}"}
		]
	}`)
	_ = doc.Set("input.1.encrypted_content", sig)
	_ = doc.Set("input.2.encrypted_content", "google#"+sig)
	_ = doc.Set("input.3.encrypted_content", "claude#"+sig)
	raw := doc.Bytes()

	nonDevin, errNonDevin := convertOpenAIResponsesRequestToInteractions("devin/gemini-4-neon", raw, false, false)
	if errNonDevin != nil {
		t.Fatalf("convert without replayDevin: %v", errNonDevin)
	}
	if got := ojson.GetBytesNoCopy(nonDevin, "input.1.type").String(); got != "function_call" {
		t.Fatalf("without replayDevin, Gemini reasoning must be dropped; input.1.type = %q. Output: %s", got, string(nonDevin))
	}

	devinOut, errDevin := convertOpenAIResponsesRequestToInteractions("devin/gemini-4-neon", raw, false, true)
	if errDevin != nil {
		t.Fatalf("convert with replayDevin: %v", errDevin)
	}
	if got := ojson.GetBytesNoCopy(devinOut, "input.1.type").String(); got != "thought" {
		t.Fatalf("with replayDevin, input.1.type = %q, want thought. Output: %s", got, string(devinOut))
	}
	if got := ojson.GetBytesNoCopy(devinOut, "input.1.signature").String(); got != sig {
		t.Fatalf("signature = %q, want %q. Output: %s", got, sig, string(devinOut))
	}
	if got := ojson.GetBytesNoCopy(devinOut, "input.1.signature_type").String(); got != "gemini" {
		t.Fatalf("signature_type = %q, want gemini. Output: %s", got, string(devinOut))
	}
	if got := ojson.GetBytesNoCopy(devinOut, "input.1.content.0.text").String(); got != "checked tool plan" {
		t.Fatalf("thought text = %q, want %q", got, "checked tool plan")
	}
	if got := ojson.GetBytesNoCopy(devinOut, "input.2.type").String(); got != "function_call" {
		t.Fatalf("prefixed signatures must stay dropped, input.2.type = %q. Output: %s", got, string(devinOut))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_HoistsLeadingSystemAndDeveloperItems(t *testing.T) {
	cases := []struct {
		name      string
		payload   string
		wantSys   string
		wantLen   int64
		wantFirst string
	}{
		{
			name: "typed system message",
			payload: `{
				"model": "devin/swe-2",
				"input": [
					{"type": "message", "role": "system", "content": "Be terse."},
					{"type": "message", "role": "user", "content": "hi"}
				]
			}`,
			wantSys:   "Be terse.",
			wantLen:   1,
			wantFirst: "hi",
		},
		{
			name: "shorthand system message",
			payload: `{
				"model": "devin/swe-2",
				"input": [
					{"role": "system", "content": "Be terse."},
					{"role": "user", "content": "hi"}
				]
			}`,
			wantSys:   "Be terse.",
			wantLen:   1,
			wantFirst: "hi",
		},
		{
			name: "shorthand developer message",
			payload: `{
				"model": "devin/swe-2",
				"input": [
					{"role": "developer", "content": "Follow rules."},
					{"role": "user", "content": "hi"}
				]
			}`,
			wantSys:   "Follow rules.",
			wantLen:   1,
			wantFirst: "hi",
		},
		{
			name: "multi-part text system content",
			payload: `{
				"model": "devin/swe-2",
				"input": [
					{"type": "message", "role": "developer", "content": [
						{"type": "input_text", "text": "Part one."},
						{"type": "input_text", "text": "Part two."}
					]},
					{"type": "message", "role": "user", "content": "hi"}
				]
			}`,
			wantSys:   "Part one.\nPart two.",
			wantLen:   1,
			wantFirst: "hi",
		},
		{
			name: "single object system input",
			payload: `{
				"model": "devin/swe-2",
				"input": {"role": "system", "content": "Only system."}
			}`,
			wantSys: "Only system.",
			wantLen: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, errConvert := ConvertOpenAIResponsesRequestToInteractions("devin/swe-2", []byte(tc.payload), false)
			if errConvert != nil {
				t.Fatalf("ConvertOpenAIResponsesRequestToInteractions() error = %v", errConvert)
			}
			sys := ojson.GetBytesNoCopy(out, "system_instruction")
			if !sys.Exists() || sys.String() != tc.wantSys {
				t.Fatalf("system_instruction = %q (exists=%v), want %q. Output: %s", sys.String(), sys.Exists(), tc.wantSys, string(out))
			}
			if gotLen := ojson.GetBytesNoCopy(out, "input.#").Int(); gotLen != tc.wantLen {
				t.Fatalf("input len = %d, want %d. Output: %s", gotLen, tc.wantLen, string(out))
			}
			if tc.wantLen > 0 {
				if gotType := ojson.GetBytesNoCopy(out, "input.0.type").String(); gotType != "user_input" {
					t.Fatalf("input.0.type = %q, want user_input. Output: %s", gotType, string(out))
				}
				if gotText := ojson.GetBytesNoCopy(out, "input.0.content.0.text").String(); gotText != tc.wantFirst {
					t.Fatalf("input.0.content.0.text = %q, want %q. Output: %s", gotText, tc.wantFirst, string(out))
				}
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_MergesInstructionsAndLeadingSystemItems(t *testing.T) {
	raw := []byte(`{
		"model": "devin/swe-2",
		"instructions": "Top instructions.",
		"input": [
			{"role": "system", "content": "Leading system."},
			{"type": "message", "role": "developer", "content": "Leading developer."},
			{"role": "user", "content": "hello"}
		]
	}`)
	out, errConvert := ConvertOpenAIResponsesRequestToInteractions("devin/swe-2", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToInteractions() error = %v", errConvert)
	}
	wantSys := "Top instructions.\n\nLeading system.\n\nLeading developer."
	if got := ojson.GetBytesNoCopy(out, "system_instruction").String(); got != wantSys {
		t.Fatalf("system_instruction = %q, want %q. Output: %s", got, wantSys, string(out))
	}
	if gotLen := ojson.GetBytesNoCopy(out, "input.#").Int(); gotLen != 1 {
		t.Fatalf("input len = %d, want 1. Output: %s", gotLen, string(out))
	}
	if gotText := ojson.GetBytesNoCopy(out, "input.0.content.0.text").String(); gotText != "hello" {
		t.Fatalf("input.0.content.0.text = %q, want hello. Output: %s", gotText, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_KeepsMidConversationDeveloperAndNormalizesShorthandAssistant(t *testing.T) {
	raw := []byte(`{
		"model": "devin/swe-2",
		"input": [
			{"role": "user", "content": "first"},
			{"role": "developer", "content": "mid note"},
			{"role": "assistant", "content": "reply"},
			{"role": "user", "content": "second"}
		]
	}`)
	out, errConvert := ConvertOpenAIResponsesRequestToInteractions("devin/swe-2", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToInteractions() error = %v", errConvert)
	}
	if ojson.GetBytesNoCopy(out, "system_instruction").Exists() {
		t.Fatalf("system_instruction must stay absent when no leading system/developer item exists. Output: %s", string(out))
	}
	if gotLen := ojson.GetBytesNoCopy(out, "input.#").Int(); gotLen != 4 {
		t.Fatalf("input len = %d, want 4. Output: %s", gotLen, string(out))
	}
	wantTypes := []string{"user_input", "user_input", "model_output", "user_input"}
	wantTexts := []string{"first", "mid note", "reply", "second"}
	for i := range wantTypes {
		idx := string(rune('0' + i))
		if gotType := ojson.GetBytesNoCopy(out, "input."+idx+".type").String(); gotType != wantTypes[i] {
			t.Fatalf("input.%d.type = %q, want %q. Output: %s", i, gotType, wantTypes[i], string(out))
		}
		if gotText := ojson.GetBytesNoCopy(out, "input."+idx+".content.0.text").String(); gotText != wantTexts[i] {
			t.Fatalf("input.%d.content.0.text = %q, want %q. Output: %s", i, gotText, wantTexts[i], string(out))
		}
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_PreservesForwardableAttachmentsFromLeadingDeveloperItem(t *testing.T) {
	raw := []byte(`{
		"model": "devin/swe-2",
		"input": [
			{"type": "message", "role": "developer", "content": [
				{"type": "input_text", "text": "Part one."},
				{"type": "input_image", "image_url": "data:image/png;base64,aGVsbG8="},
				{"type": "input_text", "text": "Part two."}
			]},
			{"type": "message", "role": "user", "content": "hi"}
		]
	}`)
	out, errConvert := ConvertOpenAIResponsesRequestToInteractions("devin/swe-2", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToInteractions() error = %v", errConvert)
	}
	wantSys := "Part one.\nPart two."
	if got := ojson.GetBytesNoCopy(out, "system_instruction").String(); got != wantSys {
		t.Fatalf("system_instruction = %q, want %q. Output: %s", got, wantSys, string(out))
	}
	if gotLen := ojson.GetBytesNoCopy(out, "input.#").Int(); gotLen != 2 {
		t.Fatalf("input len = %d, want 2. Output: %s", gotLen, string(out))
	}
	if gotType := ojson.GetBytesNoCopy(out, "input.0.type").String(); gotType != "user_input" {
		t.Fatalf("input.0.type = %q, want user_input. Output: %s", gotType, string(out))
	}
	if gotPartType := ojson.GetBytesNoCopy(out, "input.0.content.0.type").String(); gotPartType != "image" {
		t.Fatalf("input.0.content.0.type = %q, want image. Output: %s", gotPartType, string(out))
	}
	if gotData := ojson.GetBytesNoCopy(out, "input.0.content.0.data").String(); gotData != "aGVsbG8=" {
		t.Fatalf("input.0.content.0.data = %q, want aGVsbG8=. Output: %s", gotData, string(out))
	}
	if gotText := ojson.GetBytesNoCopy(out, "input.1.content.0.text").String(); gotText != "hi" {
		t.Fatalf("input.1.content.0.text = %q, want hi. Output: %s", gotText, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_ReplaysGeminiThoughtSignature(t *testing.T) {
	const geminiSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="
	tink := append([]byte{0x01, 0x8f, 0x3d, 0x6b, 0x5f}, bytes.Repeat([]byte{0x5a}, 64)...)
	vertexSig := base64.StdEncoding.EncodeToString(tink)

	doc := ojson.NewDocString(`{
		"model":"gemini-4-neon",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"inspect repo"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"call title tool"}],"encrypted_content":""},
			{"type":"reasoning","summary":[],"encrypted_content":""},
			{"type":"reasoning","summary":[],"encrypted_content":"skip_thought_signature_validator"},
			{"type":"reasoning","summary":[],"encrypted_content":""},
			{"type":"reasoning","summary":[],"encrypted_content":"gAAAAforeign-gpt"},
			{"type":"function_call","name":"title","call_id":"call_1","arguments":"{\"title\":\"Repo\"}"}
		]
	}`)
	_ = doc.Set("input.1.encrypted_content", geminiSig)
	_ = doc.Set("input.2.encrypted_content", vertexSig)
	_ = doc.Set("input.4.encrypted_content", "google#"+geminiSig)

	out, errConvert := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", doc.Bytes(), true)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToInteractions() error = %v", errConvert)
	}
	if got := ojson.GetBytesNoCopy(out, "input.#").Int(); got != 3 {
		t.Fatalf("input len = %d, want 3 (user + protobuf_field_2 thought + function_call; bare-tink/bypass/prefixed/foreign dropped). Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.type").String(); got != "thought" {
		t.Fatalf("input.1.type = %q, want thought. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.signature").String(); got != geminiSig {
		t.Fatalf("input.1.signature mismatch. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.summary.0.text").String(); got != "call title tool" {
		t.Fatalf("input.1.summary.0.text = %q, want call title tool. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "input.1.content").Exists() || ojson.GetBytesNoCopy(out, "input.1.signature_type").Exists() {
		t.Fatalf("Google Interactions thought step must not emit content or signature_type. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.2.type").String(); got != "function_call" {
		t.Fatalf("input.2.type = %q, want function_call (bare-tink/invalid/bypass/prefixed/foreign thoughts dropped). Output: %s", got, string(out))
	}

	// Empty summary on a valid protobuf_field_2 thought step must omit summary rather than emit an empty array.
	emptySummaryDoc := ojson.NewDocString(`{"model":"gemini-4-neon","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"inspect repo"}]},{"type":"reasoning","summary":[],"encrypted_content":""}]}`)
	_ = emptySummaryDoc.Set("input.1.encrypted_content", geminiSig)
	outEmpty, errEmpty := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", emptySummaryDoc.Bytes(), true)
	if errEmpty != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToInteractions(empty summary) error = %v", errEmpty)
	}
	if got := ojson.GetBytesNoCopy(outEmpty, "input.1.signature").String(); got != geminiSig {
		t.Fatalf("empty summary input.1.signature mismatch. Output: %s", string(outEmpty))
	}
	if ojson.GetBytesNoCopy(outEmpty, "input.1.summary").Exists() {
		t.Fatalf("empty summary must be omitted on Google Interactions thought step. Output: %s", string(outEmpty))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_BareStringAndEmptyAssistantMessage(t *testing.T) {
	raw := []byte(`{
		"model": "gemini-4-neon",
		"previous_response_id": "resp_local_00000000-0000-0000-0000-000000000001",
		"input": [
			"list /tmp",
			{"type": "message", "role": "assistant", "content": []},
			{"type": "message", "role": "assistant", "content": ""},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": ""}]},
			{"type": "output_text", "text": ""},
			{"type": "function_call", "call_id": "call_1", "name": "list_dir", "arguments": "{\"path\":\"/tmp\"}"}
		]
	}`)
	out, errConvert := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToInteractions() error = %v", errConvert)
	}
	if got := ojson.GetBytesNoCopy(out, "input.#").Int(); got != 2 {
		t.Fatalf("input len = %d, want 2 ([user_input, function_call]). Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.type").String(); got != "user_input" {
		t.Fatalf("input.0.type = %q, want user_input. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.0.content.0.text").String(); got != "list /tmp" {
		t.Fatalf("input.0 text = %q, want list /tmp. Output: %s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "input.1.type").String(); got != "function_call" {
		t.Fatalf("input.1.type = %q, want function_call. Output: %s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "previous_interaction_id").Exists() {
		t.Fatalf("synthetic local previous_response_id must not be forwarded as previous_interaction_id. Output: %s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_CustomGrammarToolPreservesFormatInDescription(t *testing.T) {
	req := []byte(`{
		"model": "gemini-4-neon",
		"tools": [
			{"type": "custom", "name": "codemode", "description": "Execute code.", "format": {"type": "grammar", "syntax": "lark", "definition": "start: CODE"}},
			{"type": "custom", "name": "plain_custom", "description": "Plain custom tool."}
		],
		"input": "run it"
	}`)
	out, errConvert := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", req, false)
	if errConvert != nil {
		t.Fatalf("unexpected error: %v", errConvert)
	}
	codemode := ojson.GetBytesNoCopy(out, "tools.0")
	desc := codemode.Get("description").String()
	for _, want := range []string{"Execute code.", "JSON object", "Input grammar (lark):", "start: CODE"} {
		if !strings.Contains(desc, want) {
			t.Errorf("interactions codemode description = %q, want substring %q", desc, want)
		}
	}
	if codemode.Get("parameters.properties.input.type").String() != "string" {
		t.Fatalf("interactions codemode parameters = %s", codemode.Get("parameters").Raw)
	}
	plain := ojson.GetBytesNoCopy(out, "tools.1")
	if got := plain.Get("description").String(); got != "Plain custom tool." {
		t.Errorf("interactions plain custom description = %q, want %q", got, "Plain custom tool.")
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_StopSequences(t *testing.T) {
	tests := []struct {
		name    string
		model   string
		payload string
		want    []string
	}{
		{
			name:    "single string stop normalized to array",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop":"END"}`,
			want:    []string{"END"},
		},
		{
			name:    "whitespace and newline stop sequences preserved verbatim",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop":["\n\n"," ","END"]}`,
			want:    []string{"\n\n", " ", "END"},
		},
		{
			name:    "mixed array filters non-strings and empty strings",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop":["",123,"STOP",null,"DONE"]}`,
			want:    []string{"STOP", "DONE"},
		},
		{
			name:    "stop_sequences array accepted when stop absent",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop_sequences":["HALT","\n"]}`,
			want:    []string{"HALT", "\n"},
		},
		{
			name:    "stop_sequences single string normalized to array",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop_sequences":"HALT"}`,
			want:    []string{"HALT"},
		},
		{
			name:    "stop takes precedence over stop_sequences without merging",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop":["PRIMARY"],"stop_sequences":["FALLBACK"]}`,
			want:    []string{"PRIMARY"},
		},
		{
			name:    "null or empty stop falls back to stop_sequences",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop":null,"stop_sequences":["FALLBACK"]}`,
			want:    []string{"FALLBACK"},
		},
		{
			name:    "empty stop array falls back to stop_sequences",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop":[""],"stop_sequences":["FALLBACK"]}`,
			want:    []string{"FALLBACK"},
		},
		{
			name:    "invalid stop and absent stop_sequences omits generation_config.stop_sequences",
			model:   "gemini-4-neon",
			payload: `{"model":"gemini-4-neon","input":"hi","stop":123}`,
			want:    nil,
		},
		{
			name:    "antigravity strips stop_sequences",
			model:   "antigravity-preview-05-2026",
			payload: `{"model":"antigravity-preview-05-2026","input":"hi","stop_sequences":["END"]}`,
			want:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ConvertOpenAIResponsesRequestToInteractions(tt.model, []byte(tt.payload), false)
			if err != nil {
				t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
			}
			gotNode := ojson.GetBytesNoCopy(out, "generation_config.stop_sequences")
			if len(tt.want) == 0 {
				if gotNode.Exists() {
					t.Fatalf("generation_config.stop_sequences = %s, want omitted. Output: %s", gotNode.Raw, string(out))
				}
				return
			}
			if !gotNode.IsArray() {
				t.Fatalf("generation_config.stop_sequences = %s (type=%s), want JSON array. Output: %s", gotNode.Raw, gotNode.Type, string(out))
			}
			arr := gotNode.Array()
			if len(arr) != len(tt.want) {
				t.Fatalf("stop_sequences len = %d, want %d. Output: %s", len(arr), len(tt.want), string(out))
			}
			for i, want := range tt.want {
				if arr[i].String() != want {
					t.Fatalf("stop_sequences[%d] = %q, want %q", i, arr[i].String(), want)
				}
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToInteractions_MultimodalToolOutput(t *testing.T) {
	t.Run("function_call_output converts multimodal parts to official Interactions content blocks", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-4-neon",
			"input": [
				{"type": "function_call", "call_id": "call_1", "name": "view_image", "arguments": "{}"},
				{
					"type": "function_call_output",
					"call_id": "call_1",
					"output": [
						{"type": "input_text", "text": "screenshot"},
						{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo="},
						{"type": "input_image", "image_url": "https://example.com/a.png"},
						{"type": "input_file", "filename": "doc.pdf", "file_data": "data:application/pdf;base64,JVBERi0="},
						{"type": "input_file", "file_url": "https://example.com/doc.pdf"},
						{"type": "input_audio", "input_audio": {"data": "UklGRg==", "format": "wav"}},
						{"type": "input_file", "file_id": "file_only_id"},
						{"type": "image", "mime_type": "image/webp", "data": "UklGRg=="},
						"plain note",
						{"meta": 42}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", payload, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
		}
		items := ojson.GetBytesNoCopy(out, "input.1.result").Array()
		if len(items) != 10 {
			t.Fatalf("result len = %d, want 10. Output: %s", len(items), string(out))
		}
		if items[0].Get("type").String() != "text" || items[0].Get("text").String() != "screenshot" {
			t.Fatalf("items[0] = %s, want text block", items[0].Raw)
		}
		if items[1].Get("type").String() != "image" || items[1].Get("mime_type").String() != "image/png" || items[1].Get("data").String() != "iVBORw0KGgo=" {
			t.Fatalf("items[1] = %s, want inline image block", items[1].Raw)
		}
		if items[2].Get("type").String() != "image" || items[2].Get("uri").String() != "https://example.com/a.png" || items[2].Get("image_url").Exists() {
			t.Fatalf("items[2] = %s, want image block with official uri field", items[2].Raw)
		}
		if items[3].Get("type").String() != "document" || items[3].Get("mime_type").String() != "application/pdf" || items[3].Get("data").String() != "JVBERi0=" {
			t.Fatalf("items[3] = %s, want inline document block", items[3].Raw)
		}
		if items[4].Get("type").String() != "document" || items[4].Get("uri").String() != "https://example.com/doc.pdf" || items[4].Get("file_url").Exists() {
			t.Fatalf("items[4] = %s, want document block with official uri field", items[4].Raw)
		}
		if items[5].Get("type").String() != "audio" || items[5].Get("mime_type").String() != "audio/wav" || items[5].Get("data").String() != "UklGRg==" {
			t.Fatalf("items[5] = %s, want inline audio block", items[5].Raw)
		}
		if items[6].Get("type").String() != "text" || !strings.Contains(items[6].Get("text").String(), "file_only_id") {
			t.Fatalf("items[6] = %s, want informative text fallback for unconvertible file_id", items[6].Raw)
		}
		if items[7].Get("type").String() != "image" || items[7].Get("mime_type").String() != "image/webp" || items[7].Get("data").String() != "UklGRg==" {
			t.Fatalf("items[7] = %s, want existing Interactions image block preserved", items[7].Raw)
		}
		if items[8].Get("type").String() != "text" || items[8].Get("text").String() != "plain note" {
			t.Fatalf("items[8] = %s, want string converted to text block", items[8].Raw)
		}
		if items[9].Get("type").String() != "text" || items[9].Get("text").String() != `{"meta": 42}` {
			t.Fatalf("items[9] = %s, want mixed object serialized as text block", items[9].Raw)
		}
	})

	t.Run("custom_tool_call_output also converts multimodal parts", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-4-neon",
			"input": [
				{"type": "custom_tool_call", "call_id": "call_c1", "name": "capture", "input": "screen"},
				{"type": "custom_tool_call_output", "call_id": "call_c1", "output": [{"type": "input_image", "image_url": "data:image/jpeg;base64,/9j/"}]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", payload, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
		}
		part := ojson.GetBytesNoCopy(out, "input.1.result.0")
		if part.Get("type").String() != "image" || part.Get("mime_type").String() != "image/jpeg" || part.Get("data").String() != "/9j/" {
			t.Fatalf("custom_tool_call_output result.0 = %s, want inline jpeg image", part.Raw)
		}
	})

	t.Run("ordinary data arrays strings and objects stay unchanged", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-4-neon",
			"input": [
				{"type": "function_call", "call_id": "c1", "name": "list", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "c1", "output": [{"id": 1, "text": "keep-raw"}]},
				{"type": "function_call", "call_id": "c2", "name": "nums", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "c2", "output": [1, 2, 3]},
				{"type": "function_call", "call_id": "c3", "name": "plain", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "c3", "output": "ok"}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", payload, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "input.1.result.0.id").Int(); got != 1 {
			t.Fatalf("ordinary object array was mutated: %s", ojson.GetBytesNoCopy(out, "input.1.result").Raw)
		}
		if got := ojson.GetBytesNoCopy(out, "input.3.result").Raw; got != "[1, 2, 3]" {
			t.Fatalf("primitive array = %s, want [1, 2, 3]", got)
		}
		if got := ojson.GetBytesNoCopy(out, "input.5.result").String(); got != "ok" {
			t.Fatalf("plain string = %q, want ok", got)
		}
	})

	t.Run("official Responses audio_url pcm format and non-base64 fallbacks", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-4-neon",
			"input": [
				{"type": "function_call", "call_id": "call_2", "name": "inspect", "arguments": "{}"},
				{
					"type": "function_call_output",
					"call_id": "call_2",
					"output": [
						{"type": "input_audio", "audio_url": "data:audio/wav;base64,UklGRg=="},
						{"type": "input_audio", "audio_url": "data:audio/pcm;base64,AAAA", "format": {"type": "audio/pcm", "sample_rate": 16000}},
						{"type": "input_audio", "file_id": "file_aud_1"},
						{"type": "input_audio", "audio_url": "data:audio/wav;base64,"},
						{"type": "input_image", "image_url": "data:image/png;base64,"},
						{"type": "document", "data": {"title": "Spec"}}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", payload, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
		}
		items := ojson.GetBytesNoCopy(out, "input.1.result").Array()
		if len(items) != 6 {
			t.Fatalf("result len = %d, want 6. Output: %s", len(items), string(out))
		}
		if items[0].Get("type").String() != "audio" || items[0].Get("mime_type").String() != "audio/wav" || items[0].Get("data").String() != "UklGRg==" {
			t.Fatalf("items[0] = %s, want official audio_url wav block", items[0].Raw)
		}
		if items[1].Get("type").String() != "audio" || items[1].Get("mime_type").String() != "audio/l16" || items[1].Get("channels").Int() != 1 || items[1].Get("sample_rate").Int() != 16000 || items[1].Get("data").String() != "AAAA" {
			t.Fatalf("items[1] = %s, want audio/l16 raw PCM block with sample_rate=16000 channels=1", items[1].Raw)
		}
		if items[2].Get("type").String() != "text" || items[2].Get("text").String() != "[input_audio: file_id=file_aud_1]" {
			t.Fatalf("items[2] = %s, want compact file_id placeholder", items[2].Raw)
		}
		if items[3].Get("type").String() != "text" || items[3].Get("text").String() != "[unconvertible input_audio]" {
			t.Fatalf("items[3] = %s, want compact unconvertible placeholder without raw base64", items[3].Raw)
		}
		if items[4].Get("type").String() != "text" || items[4].Get("text").String() != "[unconvertible input_image]" {
			t.Fatalf("items[4] = %s, want compact unconvertible image placeholder", items[4].Raw)
		}
		if items[5].Get("type").String() != "text" {
			t.Fatalf("items[5] = %s, want text fallback for non-string document data object", items[5].Raw)
		}
	})

	t.Run("audio tool outputs normalize pcm16 container formats and format objects without type", func(t *testing.T) {
		payload := []byte(`{
			"model": "gemini-4-neon",
			"input": [
				{"type": "function_call", "call_id": "call_3", "name": "listen", "arguments": "{}"},
				{
					"type": "function_call_output",
					"call_id": "call_3",
					"output": [
						{"type": "input_audio", "input_audio": {"data": "AAAA", "format": "pcm16"}},
						{"type": "input_audio", "input_audio": {"data": "AAAA", "format": "m4a"}},
						{"type": "input_audio", "input_audio": {"data": "AAAA", "format": "mp4"}},
						{"type": "input_audio", "input_audio": {"data": "AAAA", "format": "ogg"}},
						{"type": "input_audio", "input_audio": {"data": "AAAA", "format": "webm"}},
						{"type": "input_audio", "audio_url": "data:audio/pcm;base64,AAAA", "format": {"sample_rate": 24000}}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", payload, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
		}
		items := ojson.GetBytesNoCopy(out, "input.1.result").Array()
		if len(items) != 6 {
			t.Fatalf("result len = %d, want 6. Output: %s", len(items), string(out))
		}
		if items[0].Get("mime_type").String() != "audio/l16" || items[0].Get("channels").Int() != 1 {
			t.Fatalf("items[0] = %s, want audio/l16 with channels=1", items[0].Raw)
		}
		for idx, wantMIME := range []string{"audio/m4a", "audio/m4a", "audio/ogg", "audio/webm"} {
			if got := items[idx+1].Get("mime_type").String(); got != wantMIME {
				t.Fatalf("items[%d].mime_type = %q, want %q", idx+1, got, wantMIME)
			}
		}
		if items[5].Get("mime_type").String() != "audio/l16" || items[5].Get("channels").Int() != 1 || items[5].Get("sample_rate").Int() != 24000 {
			t.Fatalf("items[5] = %s, want audio/l16 with channels=1 and sample_rate=24000", items[5].Raw)
		}
	})

	t.Run("user message input_audio pcm16 normalizes to audio/l16 with channels=1", func(t *testing.T) {
		payload := []byte(`{"model":"gemini-4-neon","input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"pcm16"}}]}]}`)
		out, err := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", payload, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
		}
		part := ojson.GetBytesNoCopy(out, "input.0.content.0")
		if part.Get("type").String() != "audio" || part.Get("mime_type").String() != "audio/l16" || part.Get("channels").Int() != 1 || part.Get("data").String() != "AAAA" {
			t.Fatalf("part = %s, want audio/l16 with channels=1", part.Raw)
		}
	})
}

func TestOpenAIResponsesInteractionsToolChoiceOfficialSpec(t *testing.T) {
	t.Run("Responses required custom and allowed_tools emit official Interactions ToolChoiceConfig", func(t *testing.T) {
		reqReq := []byte(`{"model":"gemini-4-neon","input":"hi","tool_choice":"required"}`)
		outReq, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", reqReq, false)
		if got := ojson.GetBytesNoCopy(outReq, "generation_config.tool_choice").String(); got != "any" {
			t.Fatalf("required -> %q, want any. Output: %s", got, string(outReq))
		}

		reqCustom := []byte(`{"model":"gemini-4-neon","input":"hi","tool_choice":{"type":"custom","name":"exec","namespace":"functions"}}`)
		outCustom, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", reqCustom, false)
		if got := ojson.GetBytesNoCopy(outCustom, "generation_config.tool_choice").Raw; got != `{"allowed_tools":{"mode":"any","tools":["functions__exec"]}}` {
			t.Fatalf("custom tool_choice = %s, want official allowed_tools", got)
		}

		reqAllowed := []byte(`{"model":"devin/swe-2","input":"hi","tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"automation_update","namespace":"mcp__codex_app"},{"type":"function","name":"search"}]}}`)
		outAllowed, _ := ConvertOpenAIResponsesRequestToInteractions("devin/swe-2", reqAllowed, false)
		if got := ojson.GetBytesNoCopy(outAllowed, "generation_config.tool_choice").Raw; got != `{"allowed_tools":{"mode":"any","tools":["search"]}}` {
			t.Fatalf("devin filtered allowed_tools = %s, want only search", got)
		}

		// Collision: top-level ops__read beats namespace child ops.read; whitelist referencing ops.read must fail closed to "none".
		reqCollision := []byte(`{
			"model": "gemini-4-neon",
			"input": "hi",
			"tools": [
				{"type": "function", "name": "ops__read", "parameters": {"type": "object"}},
				{"type": "namespace", "name": "ops", "tools": [{"type": "function", "name": "read", "parameters": {"type": "object"}}]}
			],
			"tool_choice": {
				"type": "allowed_tools",
				"mode": "auto",
				"tools": [{"type": "function", "namespace": "ops", "name": "read"}]
			}
		}`)
		outCollision, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", reqCollision, false)
		if got := ojson.GetBytesNoCopy(outCollision, "generation_config.tool_choice").Raw; got != `"none"` {
			t.Fatalf("losing namespace child whitelist = %s, want none (fail closed). Output: %s", got, string(outCollision))
		}

		// Reverse collision: top-level namespace ops.read beats additional_tools direct ops__read; top-level ref must fail closed to "none".
		reqReverseCollision := []byte(`{
			"model": "gemini-4-neon",
			"tools": [
				{"type": "namespace", "name": "ops", "tools": [{"type": "function", "name": "read", "parameters": {"type": "object"}}]}
			],
			"input": [
				{"type": "additional_tools", "tools": [{"type": "function", "name": "ops__read", "parameters": {"type": "object"}}]},
				{"type": "message", "role": "user", "content": "hi"}
			],
			"tool_choice": {
				"type": "allowed_tools",
				"mode": "required",
				"tools": [{"type": "function", "name": "ops__read"}]
			}
		}`)
		outReverseCollision, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", reqReverseCollision, false)
		if got := ojson.GetBytesNoCopy(outReverseCollision, "generation_config.tool_choice").Raw; got != `"none"` {
			t.Fatalf("reverse collision top-level ref = %s, want none (fail closed). Output: %s", got, string(outReverseCollision))
		}

		// Type mismatch: custom tool wins, whitelist referencing function must fail closed to "none".
		reqKindMismatch := []byte(`{
			"model": "gemini-4-neon",
			"input": "hi",
			"tools": [{"type": "custom", "name": "exec"}],
			"tool_choice": {
				"type": "allowed_tools",
				"mode": "required",
				"tools": [{"type": "function", "name": "exec"}]
			}
		}`)
		outKindMismatch, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", reqKindMismatch, false)
		if got := ojson.GetBytesNoCopy(outKindMismatch, "generation_config.tool_choice").Raw; got != `"none"` {
			t.Fatalf("tool kind mismatch whitelist = %s, want none (fail closed). Output: %s", got, string(outKindMismatch))
		}

		// Hosted tool only (not emitted into Interactions tools): must fail closed to "none" rather than emitting undeclared tool.
		reqHostedOnly := []byte(`{
			"model": "gemini-4-neon",
			"input": "hi",
			"tools": [{"type": "web_search"}],
			"tool_choice": {"type": "web_search"}
		}`)
		outHostedOnly, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", reqHostedOnly, false)
		if got := ojson.GetBytesNoCopy(outHostedOnly, "generation_config.tool_choice").Raw; got != `"none"` {
			t.Fatalf("undeclared hosted tool choice = %s, want none. Output: %s", got, string(outHostedOnly))
		}

		// Mixed hosted + declared function in allowed_tools: keep only declared function.
		reqMixedHosted := []byte(`{
			"model": "gemini-4-neon",
			"input": "hi",
			"tools": [{"type": "web_search"}, {"type": "function", "name": "lookup", "parameters": {"type": "object"}}],
			"tool_choice": {"type": "allowed_tools", "mode": "auto", "tools": [{"type": "web_search"}, {"type": "function", "name": "lookup"}]}
		}`)
		outMixedHosted, _ := ConvertOpenAIResponsesRequestToInteractions("gemini-4-neon", reqMixedHosted, false)
		if got := ojson.GetBytesNoCopy(outMixedHosted, "generation_config.tool_choice").Raw; got != `{"allowed_tools":{"mode":"auto","tools":["lookup"]}}` {
			t.Fatalf("mixed hosted+function allowed_tools = %s, want only lookup. Output: %s", got, string(outMixedHosted))
		}
	})

	t.Run("Interactions ToolChoiceConfig translates accurately to OpenAI Responses", func(t *testing.T) {
		cases := []struct {
			name       string
			model      string
			toolChoice string
			wantRaw    string
		}{
			{name: "any", model: "gpt-test", toolChoice: `"any"`, wantRaw: `"required"`},
			{name: "validated", model: "gpt-test", toolChoice: `"validated"`, wantRaw: `"auto"`},
			{name: "single any flat", model: "gpt-test", toolChoice: `{"allowed_tools":{"mode":"any","tools":["lookup"]}}`, wantRaw: `{"type":"function","name":"lookup"}`},
			{name: "single auto stays allowed_tools", model: "gpt-test", toolChoice: `{"allowed_tools":{"mode":"auto","tools":["lookup"]}}`, wantRaw: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`},
			{name: "multi any", model: "gpt-test", toolChoice: `{"allowed_tools":{"mode":"any","tools":["a","b"]}}`, wantRaw: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"a"},{"type":"function","name":"b"}]}`},
			{name: "antigravity un-renames tool name", model: "antigravity-preview", toolChoice: `{"allowed_tools":{"mode":"any","tools":["external_read_file"]}}`, wantRaw: `{"type":"function","name":"read_file"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"model":"` + tc.model + `","input":"hi","generation_config":{"tool_choice":` + tc.toolChoice + `}}`)
				out, err := ConvertInteractionsRequestToOpenAIResponses(tc.model, raw, false)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantRaw {
					t.Fatalf("tool_choice = %s, want %s. Output: %s", got, tc.wantRaw, string(out))
				}
			})
		}

		t.Run("dropped Google built-in tool in Interactions->Responses fails closed to none", func(t *testing.T) {
			raw := []byte(`{"model":"gpt-test","input":"hi","tools":[{"type":"google_search"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"generation_config":{"tool_choice":{"allowed_tools":{"mode":"any","tools":["google_search"]}}}}`)
			out, err := ConvertInteractionsRequestToOpenAIResponses("gpt-test", raw, false)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != `"none"` {
				t.Fatalf("dropped google_search tool_choice = %s, want none. Output: %s", got, string(out))
			}
		})
	})
}

func TestConvertOpenAIResponsesRequestToInteractions_DanglingAndValidRefs_Issue9166(t *testing.T) {
	validSchema := `{"type":"object","properties":{"item":{"$ref":"#/$defs/Item"}},"$defs":{"Item":{"type":"object","properties":{"id":{"type":"string"}}}}}`
	payload := []byte(`{
		"model": "gemini-3.8-flash",
		"input": "hi",
		"tools": [
			{
				"type": "function",
				"name": "mcp__codex_app__automation_update",
				"description": "Manage automations",
				"parameters": {
					"type": "object",
					"properties": {},
					"oneOf": [
						{ "$ref": "#/$defs/__schema0" },
						{ "$ref": "#/$defs/__schema3" }
					],
					"$defs": {}
				}
			},
			{
				"type": "function",
				"name": "valid_ref_tool",
				"description": "Uses valid local refs",
				"parameters": ` + validSchema + `
			}
		]
	}`)

	out, err := ConvertOpenAIResponsesRequestToInteractions("gemini-3.8-flash", payload, false)
	if err != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToInteractions error: %v", err)
	}

	brokenParams := ojson.GetBytesNoCopy(out, "tools.0.parameters")
	if brokenParams.Get("type").String() != "object" || !brokenParams.Get("properties").IsObject() {
		t.Fatalf("broken tool parameters lost base object: %s", brokenParams.Raw)
	}
	if brokenParams.Get("oneOf").Exists() || brokenParams.Get("$defs").Exists() {
		t.Fatalf("dangling oneOf/$defs leaked to Interactions: %s", brokenParams.Raw)
	}

	validParams := ojson.GetBytesNoCopy(out, "tools.1.parameters")
	if validParams.Raw != validSchema {
		t.Fatalf("valid local $ref/$defs mutated:\ngot:  %s\nwant: %s", validParams.Raw, validSchema)
	}
}

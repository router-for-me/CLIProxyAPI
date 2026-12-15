package responses

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func prettyJSONForTest(raw []byte) string {
	if !ojson.ValidBytes(raw) {
		return string(raw)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return string(raw)
	}
	return out.String()
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DefaultsEmptyFunctionArguments(t *testing.T) {
	for _, tc := range []struct {
		name           string
		argumentsField string
	}{
		{name: "omitted"},
		{name: "empty", argumentsField: `,"arguments":""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"input": [
					{"type":"function_call","call_id":"call_1","name":"ping"%s},
					{"type":"function_call_output","call_id":"call_1","output":"pong"}
				]
			}`, tc.argumentsField))

			out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-4o", raw, false)
			if err != nil {
				t.Fatalf("convert request: %v", err)
			}
			arguments := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.function.arguments")
			if arguments.Type != ojson.String {
				t.Fatalf("function.arguments type = %v, want string; output=%s", arguments.Type, out)
			}
			if got := arguments.String(); got != "{}" {
				t.Fatalf("function.arguments = %q, want %q; output=%s", got, "{}", out)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MergeConsecutiveFunctionCalls(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"function_call","call_id":"exec_command:0","name":"exec_command","arguments":"{\"cmd\":\"ls\"}"},
			{"type":"function_call","call_id":"exec_command:1","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}"},
			{"type":"function_call_output","call_id":"exec_command:0","output":"ok0"},
			{"type":"function_call_output","call_id":"exec_command:1","output":"ok1"}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k2.6", raw, true)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	msgs := ojson.GetBytesNoCopy(out, "messages")
	if !msgs.Exists() || !msgs.IsArray() {
		t.Fatalf("messages should be an array")
	}
	if got := len(msgs.Array()); got != 3 {
		t.Fatalf("messages count = %d, want %d", got, 3)
	}

	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "assistant" {
		t.Fatalf("messages.0.role = %q, want %q", got, "assistant")
	}
	if got := len(ojson.GetBytesNoCopy(out, "messages.0.tool_calls").Array()); got != 2 {
		t.Fatalf("messages.0.tool_calls length = %d, want %d", got, 2)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String(); got != "exec_command:0" {
		t.Fatalf("messages.0.tool_calls.0.id = %q, want %q", got, "exec_command:0")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.1.id").String(); got != "exec_command:1" {
		t.Fatalf("messages.0.tool_calls.1.id = %q, want %q", got, "exec_command:1")
	}

	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String(); got != "exec_command:0" {
		t.Fatalf("messages.1.tool_call_id = %q, want %q", got, "exec_command:0")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.tool_call_id").String(); got != "exec_command:1" {
		t.Fatalf("messages.2.tool_call_id = %q, want %q", got, "exec_command:1")
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_SplitFunctionCallsWhenInterrupted(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"message","role":"user","content":"next"},
			{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k2.6", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := len(ojson.GetBytesNoCopy(out, "messages").Array()); got != 3 {
		t.Fatalf("messages count = %d, want %d", got, 3)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String(); got != "call_a" {
		t.Fatalf("messages.0.tool_calls.0.id = %q, want %q", got, "call_a")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.tool_calls.0.id").String(); got != "call_b" {
		t.Fatalf("messages.2.tool_calls.0.id = %q, want %q", got, "call_b")
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DefersMessageUntilToolOutput(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_x","name":"exec_command","arguments":"{\"cmd\":\"echo hi\"}"},
			{"type":"message","role":"user","content":"Approved command prefix saved"},
			{"type":"function_call_output","call_id":"call_x","output":"ok"},
			{"type":"message","role":"user","content":"next"}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k2.6", raw, true)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := len(ojson.GetBytesNoCopy(out, "messages").Array()); got != 4 {
		t.Fatalf("messages count = %d, want %d", got, 4)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "assistant" {
		t.Fatalf("messages.0.role = %q, want %q", got, "assistant")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.role").String(); got != "tool" {
		t.Fatalf("messages.1.role = %q, want %q", got, "tool")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.tool_call_id").String(); got != "call_x" {
		t.Fatalf("messages.1.tool_call_id = %q, want %q", got, "call_x")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.role").String(); got != "user" {
		t.Fatalf("messages.2.role = %q, want %q", got, "user")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.content").String(); got != "Approved command prefix saved" {
		t.Fatalf("messages.2.content = %q, want %q", got, "Approved command prefix saved")
	}
	if got := ojson.GetBytesNoCopy(out, "messages.3.content").String(); got != "next" {
		t.Fatalf("messages.3.content = %q, want %q", got, "next")
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_UnwrapsStringifiedToolOutputImages(t *testing.T) {
	tests := []struct {
		name         string
		output       string
		inlineIndex  int
		expectedURL  string
		expectedText string
		detail       string
	}{
		{
			name:         "Codex input image",
			output:       `[{"type":"input_text","text":"Captured screenshot."},{"detail":"original","image_url":"data:image/png;base64,AA==","type":"input_image"}]`,
			inlineIndex:  1,
			expectedURL:  "data:image/png;base64,AA==",
			expectedText: "Captured screenshot.",
			detail:       "high",
		},
		{
			name:         "OpenAI image URL",
			output:       `[{"type":"image_url","image_url":{"url":"https://example.com/generated.png","detail":"high"}}]`,
			inlineIndex:  0,
			expectedURL:  "https://example.com/generated.png",
			expectedText: responsesToolResultImagePlaceholder,
			detail:       "high",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"input": [
					{"type":"function_call","call_id":"call_image","name":"view_image","arguments":"{}"},
					{"type":"function_call_output","call_id":"call_image","output":%q}
				]
			}`, tt.output))

			out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("k3", raw, false)
			toolContent := ojson.GetBytesNoCopy(out, "messages.1.content")
			if toolContent.Type != ojson.String {
				t.Fatalf("expected tool content string, got %s; output=%s", toolContent.Raw, out)
			}
			if got := toolContent.String(); got != tt.expectedText {
				t.Fatalf("tool content = %q, want %q; output=%s", got, tt.expectedText, out)
			}
			relayMsg := ojson.GetBytesNoCopy(out, "messages.2")
			if relayMsg.Get("role").String() != "user" {
				t.Fatalf("messages.2.role = %q, want user; output=%s", relayMsg.Get("role").String(), out)
			}
			parts := relayMsg.Get("content").Array()
			if len(parts) != 2 {
				t.Fatalf("expected 2 relayed user parts, got %d; content=%s", len(parts), relayMsg.Get("content").Raw)
			}
			if got := parts[0].Get("text").String(); got != responsesToolResultImageRelayNotice {
				t.Fatalf("relay notice = %q, want %q", got, responsesToolResultImageRelayNotice)
			}
			imagePart := parts[1]
			if got := imagePart.Get("type").String(); got != "image_url" {
				t.Fatalf("image type = %q, want image_url; part=%s", got, imagePart.Raw)
			}
			if got := imagePart.Get("image_url.url").String(); got != tt.expectedURL {
				t.Fatalf("image URL = %q, want %q; part=%s", got, tt.expectedURL, imagePart.Raw)
			}
			if got := imagePart.Get("image_url.detail").String(); got != tt.detail {
				t.Fatalf("image detail = %q, want %q; part=%s", got, tt.detail, imagePart.Raw)
			}

			// Inline tool media mode (Copilot) keeps image_url on the tool message.
			inlineOut, _ := convertOpenAIResponsesRequestToOpenAIChatCompletions("k3", raw, false, true)
			inlineContent := ojson.GetBytesNoCopy(inlineOut, "messages.1.content")
			if !inlineContent.IsArray() {
				t.Fatalf("expected inline tool content array, got %s; output=%s", inlineContent.Raw, inlineOut)
			}
			inlineParts := inlineContent.Array()
			if len(inlineParts) <= tt.inlineIndex {
				t.Fatalf("expected inline image part at index %d, got %s", tt.inlineIndex, inlineContent.Raw)
			}
			if got := inlineParts[tt.inlineIndex].Get("image_url.url").String(); got != tt.expectedURL {
				t.Fatalf("inline image URL = %q, want %q", got, tt.expectedURL)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_UnwrapsStringifiedCustomToolOutputImages(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"custom_tool_call","call_id":"call_image","name":"view_image","input":"{}"},
			{"type":"custom_tool_call_output","call_id":"call_image","output":"[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,AA==\",\"detail\":\"original\"}]"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k3", raw, false)
	toolContent := ojson.GetBytesNoCopy(out, "messages.1.content")
	if toolContent.Type != ojson.String || toolContent.String() != responsesToolResultImagePlaceholder {
		t.Fatalf("expected custom tool content placeholder string, got %s; output=%s", toolContent.Raw, out)
	}
	relayMsg := ojson.GetBytesNoCopy(out, "messages.2")
	if relayMsg.Get("role").String() != "user" {
		t.Fatalf("messages.2.role = %q, want user; output=%s", relayMsg.Get("role").String(), out)
	}
	if got := relayMsg.Get("content.0.text").String(); got != responsesToolResultImageRelayNotice {
		t.Fatalf("relay notice = %q, want %q; output=%s", got, responsesToolResultImageRelayNotice, out)
	}
	if got := relayMsg.Get("content.1.type").String(); got != "image_url" {
		t.Fatalf("image type = %q, want image_url; output=%s", got, out)
	}
	if got := relayMsg.Get("content.1.image_url.url").String(); got != "data:image/png;base64,AA==" {
		t.Fatalf("image URL = %q, want data URL; output=%s", got, out)
	}
	if got := relayMsg.Get("content.1.image_url.detail").String(); got != "high" {
		t.Fatalf("image detail = %q, want high; output=%s", got, out)
	}

	inlineOut, _ := convertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k3", raw, false, true)
	inlineContent := ojson.GetBytesNoCopy(inlineOut, "messages.1.content")
	if !inlineContent.IsArray() || inlineContent.Get("0.type").String() != "image_url" {
		t.Fatalf("expected inline custom tool image array, got %s; output=%s", inlineContent.Raw, inlineOut)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesCustomToolOutputFallbacks(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected string
	}{
		{name: "plain text", output: `"plain output"`, expected: "plain output"},
		{name: "text content array", output: `[{"type":"input_text","text":"done"}]`, expected: "done"},
		{name: "invalid image array", output: `[{"type":"input_image","detail":"low"}]`, expected: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"input": [
					{"type":"custom_tool_call","call_id":"call_output","name":"inspect","input":"{}"},
					{"type":"custom_tool_call_output","call_id":"call_output","output":%s}
				]
			}`, tt.output))

			out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k3", raw, false)
			content := ojson.GetBytesNoCopy(out, "messages.1.content")
			if content.Type != ojson.String {
				t.Fatalf("expected custom tool content string, got %s; output=%s", content.Raw, out)
			}
			if got := content.String(); got != tt.expected {
				t.Fatalf("custom tool content = %q, want %q; output=%s", got, tt.expected, out)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_ConvertsStructuredToolOutputImages(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_image","name":"view_image","arguments":"{}"},
			{
				"type":"function_call_output",
				"call_id":"call_image",
				"output":[
					{"type":"input_text","text":"Captured screenshot."},
					{"type":"input_image","image_url":"data:image/png;base64,AA==","detail":"original"}
				]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("k3", raw, false)
	toolContent := ojson.GetBytesNoCopy(out, "messages.1.content")
	if toolContent.Type != ojson.String || toolContent.String() != "Captured screenshot." {
		t.Fatalf("expected text-only tool content string, got %s; output=%s", toolContent.Raw, out)
	}
	relayMsg := ojson.GetBytesNoCopy(out, "messages.2")
	if relayMsg.Get("role").String() != "user" {
		t.Fatalf("messages.2.role = %q, want user; output=%s", relayMsg.Get("role").String(), out)
	}
	if got := relayMsg.Get("content.0.text").String(); got != responsesToolResultImageRelayNotice {
		t.Fatalf("relay notice = %q, want %q; output=%s", got, responsesToolResultImageRelayNotice, out)
	}
	if got := relayMsg.Get("content.1.type").String(); got != "image_url" {
		t.Fatalf("image type = %q, want image_url; output=%s", got, out)
	}
	if got := relayMsg.Get("content.1.image_url.url").String(); got != "data:image/png;base64,AA==" {
		t.Fatalf("image URL = %q, want data URL; output=%s", got, out)
	}
	if got := relayMsg.Get("content.1.image_url.detail").String(); got != "high" {
		t.Fatalf("image detail = %q, want high; output=%s", got, out)
	}

	inlineOut, _ := convertOpenAIResponsesRequestToOpenAIChatCompletions("k3", raw, false, true)
	inlineContent := ojson.GetBytesNoCopy(inlineOut, "messages.1.content")
	if !inlineContent.IsArray() || inlineContent.Get("1.type").String() != "image_url" || inlineContent.Get("1.image_url.detail").String() != "high" {
		t.Fatalf("expected inline tool content array with image_url, got %s; output=%s", inlineContent.Raw, inlineOut)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_KeepsNonImageToolOutputStrings(t *testing.T) {
	tests := []struct {
		name   string
		output string
	}{
		{name: "plain text", output: "plain output"},
		{name: "JSON object", output: `{"status":"ok"}`},
		{name: "text-only array", output: `[{"type":"input_text","text":"still text"}]`},
		{name: "invalid image array", output: `[{"type":"input_image","detail":"low"}]`},
		{name: "image array with trailing text", output: `[{"type":"input_image","image_url":"data:image/png;base64,AA=="}] trailing`},
		{name: "truncated image array", output: `[{"type":"input_image","image_url":"data:image/png;base64,AA=="}`},
		{name: "non-string image URL", output: `[{"type":"input_image","image_url":123}]`},
		{name: "non-string image detail", output: `[{"type":"input_image","image_url":"data:image/png;base64,AA==","detail":123}]`},
		{name: "non-string text in image array", output: `[{"type":"input_text","text":123},{"type":"input_image","image_url":"data:image/png;base64,AA=="}]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"input": [
					{"type":"function_call","call_id":"call_output","name":"inspect","arguments":"{}"},
					{"type":"function_call_output","call_id":"call_output","output":%q}
				]
			}`, tt.output))

			out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("k3", raw, false)
			content := ojson.GetBytesNoCopy(out, "messages.1.content")
			if content.Type != ojson.String {
				t.Fatalf("expected tool content string, got %s; output=%s", content.Raw, out)
			}
			if got := content.String(); got != tt.output {
				t.Fatalf("tool content = %q, want %q; output=%s", got, tt.output, out)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_AttachesReasoningToAssistantMessage(t *testing.T) {
	raw := []byte(`{
		"input": [
			{
				"type": "reasoning",
				"id": "rs_1",
				"summary": [
					{"type": "summary_text", "text": "first line\n"},
					{"type": "summary_text", "text": "second line"}
				]
			},
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "answer"}]
			},
			{"type": "message", "role": "user", "content": "next"}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 2 {
		t.Fatalf("messages count = %d, want 2; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "assistant" {
		t.Fatalf("messages.0.role = %q, want assistant; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.reasoning_content").String(); got != "first line\nsecond line" {
		t.Fatalf("messages.0.reasoning_content = %q, want %q; output=%s", got, "first line\nsecond line", out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.text").String(); got != "answer" {
		t.Fatalf("messages.0.content.0.text = %q, want answer; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.role").String(); got != "user" {
		t.Fatalf("messages.1.role = %q, want user; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesAssistantContentWithToolCalls(t *testing.T) {
	raw := []byte(`{
		"input": [
			{
				"type": "reasoning",
				"id": "rs_1",
				"summary": [{"type": "summary_text", "text": "inspect the next step"}]
			},
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "Step 3 completed; continue to step 4."}]
			},
			{"type":"function_call","call_id":"call_4","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}"},
			{"type":"function_call_output","call_id":"call_4","output":"ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k3", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if got := len(messages); got != 2 {
		t.Fatalf("messages count = %d, want 2; output=%s", got, out)
	}
	assistant := messages[0]
	if got := assistant.Get("role").String(); got != "assistant" {
		t.Fatalf("assistant role = %q, want assistant; output=%s", got, out)
	}
	if got := assistant.Get("reasoning_content").String(); got != "inspect the next step" {
		t.Fatalf("assistant reasoning_content = %q, want inspect the next step; output=%s", got, out)
	}
	if got := assistant.Get("content.0.text").String(); got != "Step 3 completed; continue to step 4." {
		t.Fatalf("assistant content = %q, want preserved text; output=%s", got, out)
	}
	if got := assistant.Get("tool_calls.0.id").String(); got != "call_4" {
		t.Fatalf("assistant tool call ID = %q, want call_4; output=%s", got, out)
	}
	if got := messages[1].Get("tool_call_id").String(); got != "call_4" {
		t.Fatalf("tool output call ID = %q, want call_4; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DoesNotMergeToolCallsAcrossUserMessage(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]},
			{"type":"function_call","call_id":"call_next","name":"exec_command","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_next","output":"ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k3", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if got := len(messages); got != 4 {
		t.Fatalf("messages count = %d, want 4; output=%s", got, out)
	}
	if messages[0].Get("tool_calls").Exists() {
		t.Fatalf("messages.0 unexpectedly contains tool calls; output=%s", out)
	}
	if got := messages[1].Get("role").String(); got != "user" {
		t.Fatalf("messages.1 role = %q, want user; output=%s", got, out)
	}
	if got := messages[2].Get("tool_calls.0.id").String(); got != "call_next" {
		t.Fatalf("messages.2 tool call ID = %q, want call_next; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MergesDistinctReasoningWithinAssistantTurn(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"reasoning","summary":[{"type":"summary_text","text":"first"}]},
			{"type":"message","role":"assistant","reasoning_content":"first","content":[{"type":"output_text","text":"working"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"second"}]},
			{"type":"function_call","call_id":"call_reasoning","name":"exec_command","arguments":"{}"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k3", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if got := len(messages); got != 1 {
		t.Fatalf("messages count = %d, want 1; output=%s", got, out)
	}
	if got := messages[0].Get("reasoning_content").String(); got != "first\n\nsecond" {
		t.Fatalf("reasoning_content = %q, want %q; output=%s", got, "first\n\nsecond", out)
	}
	if got := messages[0].Get("tool_calls.0.id").String(); got != "call_reasoning" {
		t.Fatalf("tool call ID = %q, want call_reasoning; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_ReplacesUnavailableReasoningWithinAssistantTurn(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"reasoning","summary":[]},
			{"type":"message","role":"assistant","reasoning_content":"real reasoning","content":[{"type":"output_text","text":"working"}]},
			{"type":"function_call","call_id":"call_real_reasoning","name":"exec_command","arguments":"{}"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("kimi-k3", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if got := len(messages); got != 1 {
		t.Fatalf("messages count = %d, want 1; output=%s", got, out)
	}
	if got := messages[0].Get("reasoning_content").String(); got != "real reasoning" {
		t.Fatalf("reasoning_content = %q, want real reasoning; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_AttachesReasoningToToolCallMessage(t *testing.T) {
	raw := []byte(`{
		"input": [
			{
				"type": "reasoning",
				"id": "rs_tool",
				"summary": [{"type": "summary_text", "text": "tool reasoning"}]
			},
			{"type":"function_call","call_id":"call_1","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, true)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 2 {
		t.Fatalf("messages count = %d, want 2; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "assistant" {
		t.Fatalf("messages.0.role = %q, want assistant; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.reasoning_content").String(); got != "tool reasoning" {
		t.Fatalf("messages.0.reasoning_content = %q, want tool reasoning; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.id").String(); got != "call_1" {
		t.Fatalf("messages.0.tool_calls.0.id = %q, want call_1; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.role").String(); got != "tool" {
		t.Fatalf("messages.1.role = %q, want tool; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_KeepsReasoningBeforeUserMessage(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type": "reasoning", "id": "rs_empty", "summary": []},
			{"type": "message", "role": "user", "content": "continue"}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 2 {
		t.Fatalf("messages count = %d, want 2; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "assistant" {
		t.Fatalf("messages.0.role = %q, want assistant; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.reasoning_content").String(); got != "[reasoning unavailable]" {
		t.Fatalf("messages.0.reasoning_content = %q, want placeholder; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.role").String(); got != "user" {
		t.Fatalf("messages.1.role = %q, want user; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesReasoningOnFollowUpToolTurns(t *testing.T) {
	raw := []byte(`{
		"model": "deepseek-v4.1-flash",
		"reasoning": {"effort": "high"},
		"input": [
			{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "first plan"}]},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "starting"}]},
			{"type": "function_call", "call_id": "call_1", "name": "exec_command", "arguments": "{\"cmd\":\"ls\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "ok"},
			{"type": "function_call", "call_id": "call_2", "name": "write_stdin", "arguments": "{\"data\":\"x\"}"},
			{"type": "function_call_output", "call_id": "call_2", "output": "ok"},
			{"type": "reasoning", "id": "rs_2", "summary": [{"type": "summary_text", "text": "second plan"}]},
			{"type": "function_call", "call_id": "call_3", "name": "exec_command", "arguments": "{\"cmd\":\"pwd\"}"},
			{"type": "function_call_output", "call_id": "call_3", "output": "ok"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "apply_patch is available"}]},
			{"type": "function_call", "call_id": "call_4", "name": "exec_command", "arguments": "{\"cmd\":\"cat\"}"},
			{"type": "function_call_output", "call_id": "call_4", "output": "ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", raw, true)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 8 {
		t.Fatalf("messages count = %d, want 8; output=%s", len(messages), out)
	}

	for i, msg := range messages {
		if msg.Get("role").String() == "assistant" && msg.Get("tool_calls").Exists() && len(msg.Get("tool_calls").Array()) > 0 {
			rc := msg.Get("reasoning_content").String()
			if rc == "" {
				t.Fatalf("messages[%d] with tool_calls is missing reasoning_content; message=%s", i, msg.Raw)
			}
		}
	}

	if got := messages[2].Get("tool_calls.0.id").String(); got != "call_2" {
		t.Fatalf("messages.2 tool call id = %q, want call_2; output=%s", got, out)
	}
	if got := messages[2].Get("reasoning_content").String(); got != "first plan" {
		t.Fatalf("messages.2 reasoning_content = %q, want %q; output=%s", got, "first plan", out)
	}
	if got := messages[6].Get("tool_calls.0.id").String(); got != "call_4" {
		t.Fatalf("messages.6 tool call id = %q, want call_4; output=%s", got, out)
	}
	if got := messages[6].Get("reasoning_content").String(); got != "second plan" {
		t.Fatalf("messages.6 reasoning_content = %q, want %q; output=%s", got, "second plan", out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_FallsBackToPlaceholderWhenNoPriorReasoning(t *testing.T) {
	raw := []byte(`{
		"model": "deepseek-v4.1-flash",
		"reasoning": {"effort": "high"},
		"input": [
			{"type": "function_call", "call_id": "call_1", "name": "exec_command", "arguments": "{\"cmd\":\"ls\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 2 {
		t.Fatalf("messages count = %d, want 2; output=%s", len(messages), out)
	}
	if got := messages[0].Get("reasoning_content").String(); got != "[reasoning unavailable]" {
		t.Fatalf("messages.0 reasoning_content = %q, want %q; output=%s", got, "[reasoning unavailable]", out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_EffortNoneDoesNotInjectReasoning(t *testing.T) {
	raw := []byte(`{
		"model": "gpt-4o",
		"reasoning": {"effort": "none"},
		"input": [
			{"type": "function_call", "call_id": "call_1", "name": "exec_command", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-4o", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 2 {
		t.Fatalf("messages count = %d, want 2; output=%s", len(messages), out)
	}
	if messages[0].Get("reasoning_content").Exists() {
		t.Fatalf("messages.0 should not have reasoning_content when effort is none; output=%s", out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesReasoningOnCustomToolCallTurns(t *testing.T) {
	raw := []byte(`{
		"model": "deepseek-v4.1-flash",
		"reasoning": {"effort": "high"},
		"input": [
			{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "custom plan"}]},
			{"type": "custom_tool_call", "call_id": "cust_1", "name": "do_work", "input": "step1"},
			{"type": "custom_tool_call_output", "call_id": "cust_1", "output": "done"},
			{"type": "custom_tool_call", "call_id": "cust_2", "name": "do_work", "input": "step2"},
			{"type": "custom_tool_call_output", "call_id": "cust_2", "output": "done"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 4 {
		t.Fatalf("messages count = %d, want 4; output=%s", len(messages), out)
	}
	if got := messages[0].Get("reasoning_content").String(); got != "custom plan" {
		t.Fatalf("messages.0 reasoning_content = %q, want %q; output=%s", got, "custom plan", out)
	}
	if got := messages[2].Get("reasoning_content").String(); got != "custom plan" {
		t.Fatalf("messages.2 reasoning_content = %q, want %q; output=%s", got, "custom plan", out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_ResetsReasoningAcrossUserMessageBoundary(t *testing.T) {
	raw := []byte(`{
		"model": "deepseek-v4.1-flash",
		"reasoning": {"effort": "high"},
		"input": [
			{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "turn 1 plan"}]},
			{"type": "function_call", "call_id": "call_1", "name": "exec_command", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "ok"},
			{"type": "message", "role": "user", "content": "now do step 2"},
			{"type": "function_call", "call_id": "call_2", "name": "exec_command", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_2", "output": "ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", raw, false)

	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 5 {
		t.Fatalf("messages count = %d, want 5; output=%s", len(messages), out)
	}
	if got := messages[0].Get("reasoning_content").String(); got != "turn 1 plan" {
		t.Fatalf("messages.0 reasoning_content = %q, want %q; output=%s", got, "turn 1 plan", out)
	}
	if got := messages[3].Get("reasoning_content").String(); got != "[reasoning unavailable]" {
		t.Fatalf("messages.3 reasoning_content = %q, want %q; output=%s", got, "[reasoning unavailable]", out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_FlattensNamespaceTools(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"role":"user","content":"Use add_numbers."}
		],
		"tools": [
			{
				"type": "namespace",
				"name": "mcp__test_mcp__",
				"description": "Tools in the mcp__test_mcp__ namespace.",
				"tools": [
					{
						"type": "function",
						"name": "add_numbers",
						"description": "Add two numbers",
						"parameters": {
							"type": "object",
							"properties": {
								"a": { "type": "number" },
								"b": { "type": "number" }
							},
							"required": ["a", "b"]
						}
					}
				]
			}
		],
		"tool_choice": "auto"
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := ojson.GetBytesNoCopy(out, "tools.#").Int(); got != 1 {
		t.Fatalf("tools count = %d, want 1; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.type").String(); got != "function" {
		t.Fatalf("tools.0.type = %q, want function; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.name").String(); got != "mcp__test_mcp__add_numbers" {
		t.Fatalf("tools.0.function.name = %q, want mcp__test_mcp__add_numbers; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.description").String(); got != "Add two numbers" {
		t.Fatalf("tools.0.function.description = %q, want Add two numbers; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.parameters.required.0").String(); got != "a" {
		t.Fatalf("tools.0.function.parameters.required.0 = %q, want a; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_QualifiesNamespaceFunctionCallHistory(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_get_me","name":"get_me","namespace":"mcp__github","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_get_me","output":"ok"}
		],
		"tools": [
			{
				"type":"namespace",
				"name":"mcp__github",
				"tools":[{"type":"function","name":"get_me","parameters":{"type":"object"}}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)

	gotHistoryName := ojson.GetBytesNoCopy(out, "messages.0.tool_calls.0.function.name").String()
	gotDeclaredName := ojson.GetBytesNoCopy(out, "tools.0.function.name").String()
	if gotHistoryName != "mcp__github__get_me" {
		t.Fatalf("history function name = %q, want mcp__github__get_me; output=%s", gotHistoryName, out)
	}
	if gotHistoryName != gotDeclaredName {
		t.Fatalf("history function name = %q, declared function name = %q; output=%s", gotHistoryName, gotDeclaredName, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_FlattensNamespaceCustomTools(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
	}{
		{
			name: "top-level tools",
			raw: []byte(`{
				"tools":[{
					"type":"namespace",
					"name":"terminal",
					"tools":[{"type":"custom","name":"exec","description":"Run a command"}]
				}]
			}`),
		},
		{
			name: "additional tools",
			raw: []byte(`{
				"input":[{
					"type":"additional_tools",
					"tools":[{
						"type":"namespace",
						"name":"terminal",
						"tools":[{"type":"custom","name":"exec","description":"Run a command"}]
					}]
				}]
			}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", tt.raw, false)

			if got := ojson.GetBytesNoCopy(out, "tools.#").Int(); got != 1 {
				t.Fatalf("tools count = %d, want 1; output=%s", got, out)
			}
			if got := ojson.GetBytesNoCopy(out, "tools.0.function.name").String(); got != "terminal__exec" {
				t.Fatalf("tool name = %q, want terminal__exec; output=%s", got, out)
			}
			if got := ojson.GetBytesNoCopy(out, "tools.0.function.description").String(); got != "Run a command" {
				t.Fatalf("tool description = %q, want Run a command; output=%s", got, out)
			}
			if got := ojson.GetBytesNoCopy(out, "tools.0.function.parameters.type").String(); got != "object" {
				t.Fatalf("parameters type = %q, want object; output=%s", got, out)
			}
			if got := ojson.GetBytesNoCopy(out, "tools.0.function.parameters.properties.input.type").String(); got != "string" {
				t.Fatalf("input type = %q, want string; output=%s", got, out)
			}
			if got := ojson.GetBytesNoCopy(out, "tools.0.function.parameters.required.0").String(); got != "input" {
				t.Fatalf("required parameter = %q, want input; output=%s", got, out)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesStructuredToolChoice(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"role":"user","content":"Run command."}
		],
		"tools": [
			{
				"type": "function",
				"name": "run_command",
				"parameters": {"type": "object"}
			}
		],
		"tool_choice": {
			"type": "function",
			"function": {
				"name": "run_command"
			}
		}
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.function.name").String(); got != "run_command" {
		t.Fatalf("tool_choice.function.name = %q, want run_command; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_ConvertsCanonicalResponsesNamedToolChoice(t *testing.T) {
	raw := []byte(`{
		"model": "gpt-5.4",
		"input": [{"role": "user", "content": "Call gateway_echo with value TOOL_OK."}],
		"tools": [{
			"type": "function",
			"name": "gateway_echo",
			"description": "Returns the given value",
			"parameters": {
				"type": "object",
				"properties": {"value": {"type": "string"}},
				"required": ["value"],
				"additionalProperties": false
			}
		}],
		"tool_choice": {"type": "function", "name": "gateway_echo"},
		"max_output_tokens": 512
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", raw, false)

	if got := ojson.GetBytesNoCopy(out, "tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function; output=%s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "tool_choice.function.name").String(); got != "gateway_echo" {
		t.Fatalf("tool_choice.function.name = %q, want gateway_echo; output=%s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "tool_choice.name").Exists() {
		t.Fatalf("tool_choice.name should be absent at top-level; output=%s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_ConvertsNamespaceAndCustomToolChoice(t *testing.T) {
	rawNamespace := []byte(`{
		"model": "gpt-5.4",
		"input": "test",
		"tools": [
			{
				"type": "namespace",
				"name": "service_tools",
				"tools": [
					{
						"type": "function",
						"name": "lookup",
						"parameters": {"type": "object"}
					}
				]
			}
		],
		"tool_choice": {
			"type": "function",
			"name": "lookup"
		}
	}`)

	outNamespace, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", rawNamespace, false)
	if got := ojson.GetBytesNoCopy(outNamespace, "tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function; output=%s", got, string(outNamespace))
	}
	if got := ojson.GetBytesNoCopy(outNamespace, "tool_choice.function.name").String(); got != "service_tools__lookup" {
		t.Fatalf("tool_choice.function.name = %q, want service_tools__lookup; output=%s", got, string(outNamespace))
	}
	if declaredToolName := ojson.GetBytesNoCopy(outNamespace, "tools.0.function.name").String(); declaredToolName != ojson.GetBytesNoCopy(outNamespace, "tool_choice.function.name").String() {
		t.Fatalf("tool_choice.function.name (%q) must match declared tools.0.function.name (%q); output=%s", ojson.GetBytesNoCopy(outNamespace, "tool_choice.function.name").String(), declaredToolName, string(outNamespace))
	}
	if ojson.GetBytesNoCopy(outNamespace, "tool_choice.name").Exists() {
		t.Fatalf("tool_choice.name should be absent at top-level; output=%s", string(outNamespace))
	}

	rawExplicitNamespace := []byte(`{
		"model": "gpt-5.4",
		"input": "test",
		"tools": [
			{
				"type": "namespace",
				"name": "service_tools",
				"tools": [
					{
						"type": "function",
						"name": "lookup",
						"parameters": {"type": "object"}
					}
				]
			}
		],
		"tool_choice": {
			"type": "function",
			"name": "lookup",
			"namespace": "service_tools"
		}
	}`)

	outExplicitNamespace, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", rawExplicitNamespace, false)
	if got := ojson.GetBytesNoCopy(outExplicitNamespace, "tool_choice.function.name").String(); got != "service_tools__lookup" {
		t.Fatalf("explicit namespace tool_choice.function.name = %q, want service_tools__lookup; output=%s", got, string(outExplicitNamespace))
	}
	if ojson.GetBytesNoCopy(outExplicitNamespace, "tool_choice.namespace").Exists() {
		t.Fatalf("tool_choice.namespace should be absent at top-level; output=%s", string(outExplicitNamespace))
	}
	if ojson.GetBytesNoCopy(outExplicitNamespace, "tool_choice.name").Exists() {
		t.Fatalf("tool_choice.name should be absent at top-level; output=%s", string(outExplicitNamespace))
	}

	rawCustom := []byte(`{
		"model": "gpt-5.4",
		"input": "test",
		"tools": [
			{
				"type": "custom",
				"name": "patch_runner",
				"description": "Applies diff"
			}
		],
		"tool_choice": {
			"type": "custom",
			"name": "patch_runner"
		}
	}`)

	outCustom, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", rawCustom, false)
	if got := ojson.GetBytesNoCopy(outCustom, "tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function; output=%s", got, string(outCustom))
	}
	if got := ojson.GetBytesNoCopy(outCustom, "tool_choice.function.name").String(); got != "patch_runner" {
		t.Fatalf("tool_choice.function.name = %q, want patch_runner; output=%s", got, string(outCustom))
	}

	for _, scalar := range []string{`"auto"`, `"none"`, `"required"`} {
		rawScalar := []byte(`{
			"model": "gpt-5.4",
			"input": "test",
			"tools": [
				{
					"type": "function",
					"name": "lookup",
					"parameters": {"type": "object"}
				}
			],
			"tool_choice": ` + scalar + `
		}`)
		outScalar, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", rawScalar, false)
		if got := ojson.GetBytesNoCopy(outScalar, "tool_choice").Raw; got != scalar {
			t.Fatalf("tool_choice = %q, want %s; output=%s", got, scalar, string(outScalar))
		}
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_OmitsToolSettingsWithoutTools(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
	}{
		{
			name: "empty tools",
			raw: []byte(`{
				"input": [{"role":"user","content":"say ok"}],
				"tools": [],
				"tool_choice": "auto",
				"parallel_tool_calls": false
			}`),
		},
		{
			name: "unconvertible tools",
			raw: []byte(`{
				"tools": [{"type":"unsupported"}],
				"tool_choice": "auto",
				"parallel_tool_calls": false
			}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("grok-4.5", tt.raw, false)

			for _, field := range []string{"tools", "tool_choice", "parallel_tool_calls"} {
				if got := ojson.GetBytesNoCopy(out, field); got.Exists() {
					t.Fatalf("%s should be omitted without tools; output=%s", field, out)
				}
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesParallelToolCallsWithTools(t *testing.T) {
	raw := []byte(`{
		"tools": [
			{
				"type": "function",
				"name": "run_command",
				"parameters": {"type": "object"}
			}
		],
		"parallel_tool_calls": false
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("grok-4.5", raw, false)

	if got := ojson.GetBytesNoCopy(out, "parallel_tool_calls"); !got.Exists() || got.Bool() {
		t.Fatalf("parallel_tool_calls = %v, want false; output=%s", got.Value(), out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesJSONSchemaTextFormat(t *testing.T) {
	raw := []byte(`{
		"text": {
			"format": {
				"type": "json_schema",
				"name": "answer",
				"description": "Structured answer",
				"strict": true,
				"schema": {
					"type": "object",
					"properties": {
						"ok": {"type": "boolean"}
					},
					"required": ["ok"],
					"additionalProperties": false
				}
			}
		}
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)

	if got := ojson.GetBytesNoCopy(out, "response_format.type").String(); got != "json_schema" {
		t.Fatalf("response_format.type = %q, want json_schema; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.json_schema.name").String(); got != "answer" {
		t.Fatalf("response_format.json_schema.name = %q, want answer; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.json_schema.description").String(); got != "Structured answer" {
		t.Fatalf("response_format.json_schema.description = %q, want Structured answer; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.json_schema.strict"); !got.Exists() || !got.Bool() {
		t.Fatalf("response_format.json_schema.strict = %v, want true; output=%s", got.Value(), out)
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.json_schema.schema.properties.ok.type").String(); got != "boolean" {
		t.Fatalf("response_format.json_schema.schema.properties.ok.type = %q, want boolean; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.json_schema.schema.required.0").String(); got != "ok" {
		t.Fatalf("response_format.json_schema.schema.required.0 = %q, want ok; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.json_schema.schema.additionalProperties"); !got.Exists() || got.Bool() {
		t.Fatalf("response_format.json_schema.schema.additionalProperties = %v, want false; output=%s", got.Value(), out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesJSONObjectTextFormat(t *testing.T) {
	raw := []byte(`{"text":{"format":{"type":"json_object"}}}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)

	if got := ojson.GetBytesNoCopy(out, "response_format.type").String(); got != "json_object" {
		t.Fatalf("response_format.type = %q, want json_object; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "response_format.json_schema"); got.Exists() {
		t.Fatalf("response_format.json_schema should be omitted; output=%s", out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_OmitsResponseFormatWithoutTextFormat(t *testing.T) {
	raw := []byte(`{"input":"Return plain text."}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)

	if got := ojson.GetBytesNoCopy(out, "response_format"); got.Exists() {
		t.Fatalf("response_format should be omitted, got %s; output=%s", got.Raw, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_NormalizesInputImageDetail(t *testing.T) {
	tests := []struct {
		name           string
		detailJSON     string
		expectedDetail string
	}{
		{name: "standard high", detailJSON: `"high"`, expectedDetail: "high"},
		{name: "Codex original", detailJSON: `"original"`, expectedDetail: "high"},
		{name: "unsupported value", detailJSON: `"medium"`},
		{name: "non-string value", detailJSON: `123`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"input": [
					{
						"role": "user",
						"content": [
							{
								"type": "input_image",
								"image_url": "https://example.com/image.png",
								"detail": %s
							}
						]
					}
				]
			}`, tt.detailJSON))

			out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", raw, false)
			if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.image_url.url").String(); got != "https://example.com/image.png" {
				t.Fatalf("image URL = %q, want https://example.com/image.png; output=%s", got, out)
			}
			detail := ojson.GetBytesNoCopy(out, "messages.0.content.0.image_url.detail")
			if tt.expectedDetail == "" {
				if detail.Exists() {
					t.Fatalf("image detail should be omitted, got %q; output=%s", detail.String(), out)
				}
				return
			}
			if got := detail.String(); got != tt.expectedDetail {
				t.Fatalf("image detail = %q, want %q; output=%s", got, tt.expectedDetail, out)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DeduplicatesToolsAcrossAdditionalTools(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"role":"user","content":"What time is it?"},
			{
				"type":"additional_tools",
				"tools":[
					{"type":"function","name":"get_time","description":"copy from additional_tools","parameters":{"type":"object","properties":{"tz":{"type":"string"}}}}
				]
			}
		],
		"tools": [
			{"type":"function","name":"get_time","description":"authoritative top-level definition","parameters":{"type":"object","properties":{"timezone":{"type":"string"}}}}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := ojson.GetBytesNoCopy(out, "tools.#").Int(); got != 1 {
		t.Fatalf("tools count = %d, want 1; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.name").String(); got != "get_time" {
		t.Fatalf("tools.0.function.name = %q, want get_time; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.description").String(); got != "authoritative top-level definition" {
		t.Fatalf("tools.0.function.description = %q, want the top-level definition to win; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.parameters.properties.timezone.type").String(); got != "string" {
		t.Fatalf("tools.0.function.parameters should come from the top-level definition; output=%s", out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DeduplicatesNamespaceQualifiedCollision(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"role":"user","content":"Patch the file."}
		],
		"tools": [
			{"type":"function","name":"editor__apply_patch","parameters":{"type":"object"}},
			{
				"type":"namespace",
				"name":"editor",
				"tools":[{"type":"function","name":"apply_patch","parameters":{"type":"object"}}]
			}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	if got := ojson.GetBytesNoCopy(out, "tools.#").Int(); got != 1 {
		t.Fatalf("tools count = %d, want 1; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "tools.0.function.name").String(); got != "editor__apply_patch" {
		t.Fatalf("tools.0.function.name = %q, want editor__apply_patch; output=%s", got, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_KeepsDistinctToolsFromBothSources(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"role":"user","content":"Do the thing."},
			{
				"type":"additional_tools",
				"tools":[
					{"type":"function","name":"get_date","parameters":{"type":"object"}},
					{"type":"function","name":"get_time","parameters":{"type":"object"}}
				]
			}
		],
		"tools": [
			{"type":"function","name":"get_time","parameters":{"type":"object"}},
			{"type":"function","name":"get_weather","parameters":{"type":"object"}}
		]
	}`)
	t.Logf("input json:\n%s", prettyJSONForTest(raw))

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", raw, false)
	t.Logf("output json:\n%s", prettyJSONForTest(out))

	want := []string{"get_time", "get_weather", "get_date"}
	if got := ojson.GetBytesNoCopy(out, "tools.#").Int(); got != int64(len(want)) {
		t.Fatalf("tools count = %d, want %d; output=%s", got, len(want), out)
	}
	for i, wantName := range want {
		got := ojson.GetBytesNoCopy(out, fmt.Sprintf("tools.%d.function.name", i)).String()
		if got != wantName {
			t.Fatalf("tools.%d.function.name = %q, want %q; output=%s", i, got, wantName, out)
		}
	}
}

func TestResponsesSingleCustomToolName_CountsDeduplicatedTools(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"role":"user","content":"Patch the file."},
			{
				"type":"additional_tools",
				"tools":[{"type":"custom","name":"apply_patch","description":"copy"}]
			}
		],
		"tools": [
			{"type":"custom","name":"apply_patch","description":"authoritative"}
		]
	}`)

	name, ok := responsesSingleCustomToolName(raw)
	if !ok {
		t.Fatalf("responsesSingleCustomToolName ok = false, want true when the only tool is duplicated across both sources")
	}
	if name != "apply_patch" {
		t.Fatalf("responsesSingleCustomToolName name = %q, want apply_patch", name)
	}
}

func TestSplitResponsesQualifiedFunctionCallFromRequest_FirstDeclarationWins(t *testing.T) {
	flatFirst := []byte(`{
		"tools": [
			{"type":"function","name":"editor__apply_patch","parameters":{"type":"object"}},
			{"type":"namespace","name":"editor","tools":[{"type":"function","name":"apply_patch","parameters":{"type":"object"}}]}
		]
	}`)
	namespaceFirst := []byte(`{
		"tools": [
			{"type":"namespace","name":"editor","tools":[{"type":"function","name":"apply_patch","parameters":{"type":"object"}}]},
			{"type":"function","name":"editor__apply_patch","parameters":{"type":"object"}}
		]
	}`)
	namespaceOnly := []byte(`{
		"tools": [
			{"type":"namespace","name":"mcp__github","tools":[{"type":"function","name":"get_me","parameters":{"type":"object"}}]}
		]
	}`)

	tests := []struct {
		name          string
		raw           []byte
		qualified     string
		wantName      string
		wantNamespace string
	}{
		// The flat tool is the one that survives merging, so it must stay flat.
		{"flat declared first", flatFirst, "editor__apply_patch", "editor__apply_patch", ""},
		// The namespace child survives here, so the call splits back into it.
		{"namespace declared first", namespaceFirst, "editor__apply_patch", "apply_patch", "editor"},
		// No collision: unchanged behaviour.
		{"namespace only", namespaceOnly, "mcp__github__get_me", "get_me", "mcp__github"},
		// Unknown name falls through untouched.
		{"unknown name", flatFirst, "something_else", "something_else", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, gotNamespace := splitResponsesQualifiedFunctionCallFromRequest(tt.raw, tt.qualified)
			if gotName != tt.wantName || gotNamespace != tt.wantNamespace {
				t.Fatalf("split(%q) = (%q, %q), want (%q, %q)",
					tt.qualified, gotName, gotNamespace, tt.wantName, tt.wantNamespace)
			}
		})
	}
}

func TestSplitResponsesQualifiedFunctionCallFromRequest_MatchesMergedToolIdentity(t *testing.T) {
	// Whatever survives the merge must be what reverse translation reports.
	raw := []byte(`{
		"tools": [
			{"type":"function","name":"editor__apply_patch","parameters":{"type":"object"}},
			{"type":"namespace","name":"editor","tools":[{"type":"function","name":"apply_patch","parameters":{"type":"object"}}]}
		]
	}`)

	merged := mergeResponsesRequestChatTools(util.ParseGJSONBytesNoCopy(raw))
	if len(merged) != 1 {
		t.Fatalf("merged tool count = %d, want 1", len(merged))
	}
	emitted := ojson.GetBytesNoCopy(merged[0], "function.name").String()

	name, namespace := splitResponsesQualifiedFunctionCallFromRequest(raw, emitted)
	if namespace != "" {
		t.Fatalf("emitted tool %q came from a flat declaration, but split reported namespace %q", emitted, namespace)
	}
	if name != emitted {
		t.Fatalf("split(%q) name = %q, want %q", emitted, name, emitted)
	}
}

func TestResponsesCustomToolNames_FollowsMergedDeclaration(t *testing.T) {
	// Declarations delivered through the two channels may differ in type: a
	// top-level function and an "additional_tools" custom tool can flatten to
	// the same Chat Completions name. Only the winner may decide whether the
	// tool is freeform, otherwise a plain function call comes back as a
	// custom_tool_call with unwrapped arguments.
	functionFirst := []byte(`{
		"input": [
			{"type":"additional_tools","tools":[{"type":"custom","name":"exec","description":"copy"}]}
		],
		"tools": [
			{"type":"function","name":"exec","parameters":{"type":"object"}}
		]
	}`)
	customFirst := []byte(`{
		"input": [
			{"type":"additional_tools","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}]}
		],
		"tools": [
			{"type":"custom","name":"exec","description":"authoritative"}
		]
	}`)

	tests := []struct {
		name       string
		raw        []byte
		wantCustom bool
	}{
		{name: "function declaration wins", raw: functionFirst, wantCustom: false},
		{name: "custom declaration wins", raw: customFirst, wantCustom: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			merged := mergeResponsesRequestChatTools(util.ParseGJSONBytesNoCopy(tt.raw))
			if len(merged) != 1 {
				t.Fatalf("merged tool count = %d, want 1", len(merged))
			}
			// Freeform tools are the ones converted to the single-string shape.
			mergedIsCustom := ojson.GetBytesNoCopy(merged[0], "function.parameters.properties.input").Exists()
			if mergedIsCustom != tt.wantCustom {
				t.Fatalf("merged tool custom = %v, want %v", mergedIsCustom, tt.wantCustom)
			}

			if _, isCustom := responsesCustomToolNames(tt.raw)["exec"]; isCustom != tt.wantCustom {
				t.Fatalf("responsesCustomToolNames classified exec as custom = %v, want %v", isCustom, tt.wantCustom)
			}

			name, ok := responsesSingleCustomToolName(tt.raw)
			if ok != tt.wantCustom {
				t.Fatalf("responsesSingleCustomToolName ok = %v, want %v", ok, tt.wantCustom)
			}
			if ok && name != "exec" {
				t.Fatalf("responsesSingleCustomToolName name = %q, want exec", name)
			}
		})
	}
}

func TestResponsesCustomToolNames_OnlyReportsMergedTools(t *testing.T) {
	// Nested namespaces are not converted, so their children never reach the
	// upstream request and must not be classified as freeform tools either.
	raw := []byte(`{
		"tools": [
			{"type":"namespace","name":"outer","tools":[
				{"type":"namespace","name":"inner","tools":[{"type":"custom","name":"buried"}]},
				{"type":"custom","name":"reachable"}
			]}
		]
	}`)

	mergedNames := make(map[string]struct{})
	for _, chatTool := range mergeResponsesRequestChatTools(util.ParseGJSONBytesNoCopy(raw)) {
		mergedNames[ojson.GetBytesNoCopy(chatTool, "function.name").String()] = struct{}{}
	}
	if _, ok := mergedNames["outer__reachable"]; !ok {
		t.Fatalf("merged tool names = %v, want outer__reachable", mergedNames)
	}

	for name := range responsesCustomToolNames(raw) {
		if _, ok := mergedNames[name]; !ok {
			t.Fatalf("responsesCustomToolNames reported %q, which the merge never emits", name)
		}
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_FunctionCallOutputAlternateIDsAndQueueFallback(t *testing.T) {
	testCases := []struct {
		name           string
		outputField    string
		wantToolCallID string
	}{
		{
			name:           "call_id standard",
			outputField:    `"call_id":"call_123"`,
			wantToolCallID: "call_123",
		},
		{
			name:           "tool_call_id alternate field",
			outputField:    `"tool_call_id":"call_123"`,
			wantToolCallID: "call_123",
		},
		{
			name:           "callId alternate field",
			outputField:    `"callId":"call_123"`,
			wantToolCallID: "call_123",
		},
		{
			name:           "id alternate field",
			outputField:    `"id":"call_123"`,
			wantToolCallID: "call_123",
		},
		{
			name:           "missing call_id completely fallback to pending queue",
			outputField:    ``,
			wantToolCallID: "call_123",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			outputJSON := `{"type":"function_call_output","output":"tool_result_ok"`
			if tc.outputField != "" {
				outputJSON += `,` + tc.outputField
			}
			outputJSON += `}`

			inputJSON := []byte(`{
				"model": "deepseek-v4-flash",
				"input": [
					{"type":"function_call","call_id":"call_123","name":"Bash","arguments":"{\"command\":\"ls\"}"},
					` + outputJSON + `
				]
			}`)

			out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", inputJSON, false)
			messages := ojson.GetBytesNoCopy(out, "messages").Array()
			if len(messages) != 2 {
				t.Fatalf("expected 2 messages (assistant, tool), got %d; output=%s", len(messages), string(out))
			}

			// Assistant message has tool_calls with id call_123
			toolCallID := messages[0].Get("tool_calls.0.id").String()
			if toolCallID != "call_123" {
				t.Fatalf("tool_calls.0.id = %q, want call_123", toolCallID)
			}

			// Tool message has tool_call_id matching call_123
			toolMessage := messages[1]
			if toolMessage.Get("role").String() != "tool" {
				t.Fatalf("expected role tool, got %s", toolMessage.Raw)
			}
			if gotID := toolMessage.Get("tool_call_id").String(); gotID != tc.wantToolCallID {
				t.Fatalf("tool_call_id = %q, want %q; output=%s", gotID, tc.wantToolCallID, string(out))
			}
			if gotContent := toolMessage.Get("content").String(); gotContent != "tool_result_ok" {
				t.Fatalf("tool message content = %q, want tool_result_ok", gotContent)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MixedMissingAndExplicitParallelOutputs(t *testing.T) {
	// Call A, Call B.
	// Output 1 has NO ID (result B).
	// Output 2 explicitly has call_id: call_a (result A).
	// Call A must NOT be stolen by Output 1; Output 1 must get Call B.
	inputJSON := []byte(`{
		"model": "deepseek-v4-flash",
		"input": [
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
			{"type":"function_call_output","output":"result_b"},
			{"type":"function_call_output","call_id":"call_a","output":"result_a"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("expected 3 messages (assistant, tool_b, tool_a), got %d; output=%s", len(messages), string(out))
	}

	resultMap := make(map[string]string)
	for _, m := range messages[1:] {
		resultMap[m.Get("tool_call_id").String()] = m.Get("content").String()
	}

	if got := resultMap["call_a"]; got != "result_a" {
		t.Fatalf("result for call_a = %q, want result_a", got)
	}
	if got := resultMap["call_b"]; got != "result_b" {
		t.Fatalf("result for call_b = %q, want result_b", got)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DefersMessageUntilMissingIDToolOutput(t *testing.T) {
	// Call A -> intervening user message -> Output with missing call_id
	// The user message must be deferred until AFTER the tool output!
	inputJSON := []byte(`{
		"model": "deepseek-v4-flash",
		"input": [
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"message","role":"user","content":"User command while running"},
			{"type":"function_call_output","output":"result_a"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("expected 3 messages (assistant, tool, user), got %d; output=%s", len(messages), string(out))
	}

	// Message 0: assistant with tool_call
	if got := messages[0].Get("role").String(); got != "assistant" {
		t.Fatalf("messages[0].role = %q, want assistant", got)
	}
	// Message 1: tool response for call_a (strictly adjacent to assistant tool_calls!)
	if got := messages[1].Get("role").String(); got != "tool" {
		t.Fatalf("messages[1].role = %q, want tool (user message was not deferred!)", got)
	}
	if got := messages[1].Get("tool_call_id").String(); got != "call_a" {
		t.Fatalf("messages[1].tool_call_id = %q, want call_a", got)
	}
	// Message 2: deferred user message
	if got := messages[2].Get("role").String(); got != "user" {
		t.Fatalf("messages[2].role = %q, want user", got)
	}
	if got := messages[2].Get("content").String(); got != "User command while running" {
		t.Fatalf("messages[2].content = %q, want 'User command while running'", got)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MixedMissingAndExplicitParallelOutputsAcrossUserMessage(t *testing.T) {
	// Call A, Call B.
	// Output 1 has NO ID (result B).
	// Intervening user message.
	// Output 2 explicitly has call_id: call_a (result A).
	// Call A must NOT be stolen by Output 1; Output 1 must get Call B.
	inputJSON := []byte(`{
		"model": "deepseek-v4-flash",
		"input": [
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
			{"type":"function_call_output","output":"result_b"},
			{"type":"message","role":"user","content":"status?"},
			{"type":"function_call_output","call_id":"call_a","output":"result_a"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	resultMap := make(map[string]string)
	for _, m := range messages {
		if m.Get("role").String() == "tool" {
			resultMap[m.Get("tool_call_id").String()] = m.Get("content").String()
		}
	}

	if got := resultMap["call_a"]; got != "result_a" {
		t.Fatalf("result for call_a = %q, want result_a", got)
	}
	if got := resultMap["call_b"]; got != "result_b" {
		t.Fatalf("result for call_b = %q, want result_b", got)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_OrphanFunctionCallOutputBecomesUserMessage(t *testing.T) {
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"Task initialization"}]},
			{"type":"function_call_output","id":"fco_01a09fca-8d33-73a1-97fd-4d83ecc02f9d","name":"send_message_to_thread","output":"<codex_delegation>\n  <source_thread_id>01a022d7-d4d0-72b2-8571-4590484ccaee</source_thread_id>\n  <input>Execute sub-task</input>\n</codex_delegation>"},
			{"type":"function_call","call_id":"call_1789387253098037589_85","name":"Bash","arguments":"{\"command\":\"pwd\"}"},
			{"type":"function_call_output","call_id":"call_1789387253098037589_85","id":"fco_01a09fca-a5f0-7b40-9943-21fbc923c537","output":"/Users/developer"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	delegationFound := false
	bashToolFound := false
	for _, message := range messages {
		role := message.Get("role").String()
		if role == "tool" && strings.TrimSpace(message.Get("tool_call_id").String()) == "" {
			t.Fatalf("orphan output emitted as tool message with empty tool_call_id: %s", string(out))
		}
		if role == "user" && strings.Contains(message.Get("content").String(), "<codex_delegation>") {
			delegationFound = true
		}
		if role == "tool" && message.Get("tool_call_id").String() == "call_1789387253098037589_85" {
			bashToolFound = true
			if got := message.Get("content").String(); got != "/Users/developer" {
				t.Fatalf("bash tool content = %q, want /Users/developer; output=%s", got, string(out))
			}
		}
	}
	if !delegationFound {
		t.Fatalf("expected orphan send_message_to_thread output as user content; output=%s", string(out))
	}
	if !bashToolFound {
		t.Fatalf("expected paired Bash tool message; output=%s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_UnpairedExplicitCallIDBecomesUserMessage(t *testing.T) {
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"role":"user","content":[{"type":"input_text","text":"Task initialization"}]},
			{"type":"function_call_output","call_id":"call_missing","name":"send_message_to_thread","output":"<codex_delegation>Execute sub-task</codex_delegation>"},
			{"type":"function_call","call_id":"call_1789387253098037589_85","name":"Bash","arguments":"{\"command\":\"pwd\"}"},
			{"type":"function_call_output","call_id":"call_1789387253098037589_85","output":"/Users/developer"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	delegationFound := false
	bashToolFound := false
	for _, message := range messages {
		role := message.Get("role").String()
		if role == "tool" && message.Get("tool_call_id").String() == "call_missing" {
			t.Fatalf("unpaired output emitted as tool message: %s", string(out))
		}
		if role == "user" && strings.Contains(message.Get("content").String(), "<codex_delegation>") {
			delegationFound = true
		}
		if role == "tool" && message.Get("tool_call_id").String() == "call_1789387253098037589_85" {
			bashToolFound = true
		}
	}
	if !delegationFound {
		t.Fatalf("expected unpaired send_message_to_thread output as user content; output=%s", string(out))
	}
	if !bashToolFound {
		t.Fatalf("expected paired Bash tool message; output=%s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_CapsLongNamespaceToolNames(t *testing.T) {
	raw := []byte(`{
		"input": [
			{"role":"user","content":"hi"}
		],
		"tools": [
			{"type":"function","name":"exec_command","parameters":{"type":"object"}},
			{
				"type":"namespace",
				"name":"mcp__codex_apps__codex_document_control",
				"tools":[
					{"type":"function","name":"_execute_document_command","parameters":{"type":"object"}},
					{"type":"function","name":"_get_document_tool_schemas","parameters":{"type":"object"}}
				]
			},
			{
				"type":"namespace",
				"name":"mcp__codex_apps__safety_settings",
				"tools":[
					{"type":"function","name":"_prepare_parental_control_update","parameters":{"type":"object"}}
				]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", raw, false)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 4 {
		t.Fatalf("tools count = %d, want 4; output=%s", len(tools), out)
	}
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		name := tool.Get("function.name").String()
		if len(name) > 64 {
			t.Errorf("function.name %q (len %d) exceeds the 64-character limit; output=%s", name, len(name), out)
		}
		if seen[name] {
			t.Errorf("duplicate function.name %q after flattening; output=%s", name, out)
		}
		seen[name] = true
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DisambiguatesTruncationCollisions(t *testing.T) {
	// Two distinct namespace tools whose qualified names both truncate to the
	// same 64-char tail must survive as two usable chat tools, not be merged
	// or silently dropped by the first-wins deduplication.
	filler := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	raw := []byte(`{
		"input": [
			{"role":"user","content":"hi"}
		],
		"tools": [
			{
				"type":"namespace",
				"name":"mcp__server_one__` + filler + `",
				"tools":[{"type":"function","name":"_same_tail_tool_name","parameters":{"type":"object"}}]
			},
			{
				"type":"namespace",
				"name":"mcp__server_two__` + filler + `",
				"tools":[{"type":"function","name":"_same_tail_tool_name","parameters":{"type":"object"}}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", raw, false)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 2 {
		t.Fatalf("tools count = %d, want 2; output=%s", len(tools), out)
	}
	first := tools[0].Get("function.name").String()
	second := tools[1].Get("function.name").String()
	if first == second {
		t.Fatalf("truncation collision was not disambiguated: both tools are %q; output=%s", first, out)
	}
	for _, name := range []string{first, second} {
		if len(name) > 64 {
			t.Errorf("disambiguated name %q (len %d) exceeds 64; output=%s", name, len(name), out)
		}
	}

	// A replayed call to the renamed declaration must resolve to the renamed
	// chat name so the assistant history matches the tools array.
	merged := []byte(`{
		"input": [
			{"type":"custom_tool_call","namespace":"mcp__server_two__` + filler + `","name":"_same_tail_tool_name","call_id":"call_1","input":"x"},
			{"type":"custom_tool_call_output","call_id":"call_1","output":"y"}
		],
		"tools": [
			{
				"type":"namespace",
				"name":"mcp__server_one__` + filler + `",
				"tools":[{"type":"function","name":"_same_tail_tool_name","parameters":{"type":"object"}}]
			},
			{
				"type":"namespace",
				"name":"mcp__server_two__` + filler + `",
				"tools":[{"type":"function","name":"_same_tail_tool_name","parameters":{"type":"object"}}]
			}
		]
	}`)
	replayOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", merged, false)
	replayedName := ""
	for _, m := range ojson.GetBytesNoCopy(replayOut, "messages").Array() {
		if m.Get("role").String() == "assistant" {
			replayedName = m.Get("tool_calls.0.function.name").String()
		}
	}
	if replayedName != second {
		t.Fatalf("replayed collision-suffixed call name = %q, want %q to match the tools array; output=%s", replayedName, second, replayOut)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_LongDeclarationDoesNotDisplaceShortOriginal(t *testing.T) {
	// A long namespace declaration whose capped tail equals a later flat
	// declaration's original name must take the suffix itself: the flat tool's
	// original name is what replayed calls and tool_choice carry, so
	// displacing it would dispatch those calls to the wrong tool.
	longNamespace := "mcp__a__" + strings.Repeat("b", 60)
	longChild := "child_tool"
	qualified := longNamespace + "__" + longChild
	flatName := capResponsesChatToolName(qualified)
	if len(qualified) <= 64 || len(flatName) != 64 || flatName == qualified {
		t.Fatalf("fixture drift: qualified %q (len %d) must exceed the cap and cap to 64 chars", qualified, len(qualified))
	}
	suffixed := capResponsesChatToolName(flatName + "_1")

	toolsJSON := `[
		{
			"type":"namespace",
			"name":"` + longNamespace + `",
			"tools":[{"type":"function","name":"` + longChild + `","parameters":{"type":"object"}}]
		},
		{"type":"function","name":"` + flatName + `","parameters":{"type":"object"}}
	]`

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`
	}`), false)
	emitted := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(emitted) != 2 {
		t.Fatalf("tools count = %d, want 2; output=%s", len(emitted), out)
	}
	if got := emitted[1].Get("function.name").String(); got != flatName {
		t.Fatalf("flat declaration was displaced: its name is %q, want its original %q; output=%s", got, flatName, out)
	}
	if got := emitted[0].Get("function.name").String(); got != suffixed {
		t.Fatalf("long declaration name = %q, want suffixed %q; output=%s", got, suffixed, out)
	}
	for _, tool := range emitted {
		if name := tool.Get("function.name").String(); len(name) > 64 {
			t.Errorf("function.name %q (len %d) exceeds 64; output=%s", name, len(name), out)
		}
	}

	// Replayed calls and tool_choice for the flat tool carry its original
	// name; they must resolve to the flat declaration, not to the long
	// declaration that caps onto it.
	replay := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_1","name":"` + flatName + `","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		],
		"tools": ` + toolsJSON + `
	}`)
	replayOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", replay, false)
	for _, m := range ojson.GetBytesNoCopy(replayOut, "messages").Array() {
		if m.Get("role").String() == "assistant" {
			if got := m.Get("tool_calls.0.function.name").String(); got != flatName {
				t.Fatalf("replayed flat call resolved to %q, want %q; output=%s", got, flatName, replayOut)
			}
		}
	}

	forcedOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`,
		"tool_choice": {"type":"function","function":{"name":"`+flatName+`"}}
	}`), false)
	if got := ojson.GetBytesNoCopy(forcedOut, "tool_choice.function.name").String(); got != flatName {
		t.Fatalf("tool_choice for the flat tool resolved to %q, want %q; output=%s", got, flatName, forcedOut)
	}

	// A replayed call carrying the long declaration's fully-qualified
	// uncapped name (history from an older build or a foreign client that
	// flattened the name itself) must resolve to the suffixed chat name,
	// not to the capped tail that now belongs to the flat tool.
	longReplay := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_2","name":"` + qualified + `","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_2","output":"ok"}
		],
		"tools": ` + toolsJSON + `
	}`)
	longReplayOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", longReplay, false)
	for _, m := range ojson.GetBytesNoCopy(longReplayOut, "messages").Array() {
		if m.Get("role").String() == "assistant" {
			if got := m.Get("tool_calls.0.function.name").String(); got != suffixed {
				t.Fatalf("replayed long-qualified call resolved to %q, want %q; output=%s", got, suffixed, longReplayOut)
			}
		}
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_AmbiguousLongLocalNameStaysUnresolved(t *testing.T) {
	// Two namespace declarations sharing the same >64-byte local name, with a
	// replayed call that omits the namespace: resolution is ambiguous, and the
	// capped fallback must not land on either declaration's alias, or the call
	// would silently invoke that namespace's tool.
	longLocal := "shared_" + strings.Repeat("x", 60)
	toolsJSON := `[
		{
			"type":"namespace",
			"name":"mcp__alpha",
			"tools":[{"type":"function","name":"` + longLocal + `","parameters":{"type":"object"}}]
		},
		{
			"type":"namespace",
			"name":"mcp__beta",
			"tools":[{"type":"function","name":"` + longLocal + `","parameters":{"type":"object"}}]
		}
	]`

	replay := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_1","name":"` + longLocal + `","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		],
		"tools": ` + toolsJSON + `
	}`)
	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", replay, false)

	declaredAliases := map[string]bool{}
	for _, tool := range ojson.GetBytesNoCopy(out, "tools").Array() {
		declaredAliases[tool.Get("function.name").String()] = true
	}
	if len(declaredAliases) != 2 {
		t.Fatalf("tools count = %d, want 2; output=%s", len(declaredAliases), out)
	}
	replayedName := ""
	for _, m := range ojson.GetBytesNoCopy(out, "messages").Array() {
		if m.Get("role").String() == "assistant" {
			replayedName = m.Get("tool_calls.0.function.name").String()
		}
	}
	if len(replayedName) > 64 {
		t.Fatalf("replayed ambiguous name %q (len %d) exceeds 64; output=%s", replayedName, len(replayedName), out)
	}
	if declaredAliases[replayedName] {
		t.Fatalf("ambiguous replayed call resolved to declared alias %q, silently invoking one namespace's tool; output=%s", replayedName, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_LongAliasDoesNotDisplaceNamespacedLocalName(t *testing.T) {
	// A long declaration's capped alias must not occupy the (<=64-char) local
	// name of a namespaced declaration whose qualified identity exceeds the
	// cap: replayed calls and tool_choice that omit the namespace carry the
	// bare local name, and local-name recovery must resolve them to the
	// namespaced tool instead of to the earlier long declaration's alias.
	localName := "l" + strings.Repeat("m", 63) // 64 chars
	longFlatName := strings.Repeat("n", 11) + localName
	if len(longFlatName) <= 64 || capResponsesChatToolName(longFlatName) != localName {
		t.Fatalf("fixture drift: cap(%q) = %q, want %q", longFlatName, capResponsesChatToolName(longFlatName), localName)
	}
	// mcp__beta__localName is 75 chars, so the namespaced declaration is long
	// too, and its 11-char prefix is exactly what the cap drops: its alias is
	// localName itself unless the reservation keeps the flat tool off it.
	toolsJSON := `[
		{"type":"function","name":"` + longFlatName + `","parameters":{"type":"object"}},
		{
			"type":"namespace",
			"name":"mcp__beta",
			"tools":[{"type":"function","name":"` + localName + `","parameters":{"type":"object"}}]
		}
	]`

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`
	}`), false)
	emitted := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(emitted) != 2 {
		t.Fatalf("tools count = %d, want 2; output=%s", len(emitted), out)
	}
	if got := emitted[0].Get("function.name").String(); got == localName {
		t.Fatalf("long declaration claimed the namespaced local name %q as its capped alias; output=%s", localName, out)
	}
	namespacedAlias := emitted[1].Get("function.name").String()
	for i, tool := range emitted {
		if name := tool.Get("function.name").String(); len(name) > 64 {
			t.Errorf("tools[%d].function.name %q (len %d) exceeds 64; output=%s", i, name, len(name), out)
		}
	}

	// A replayed call omitting the namespace carries the bare local name and
	// must resolve to the namespaced declaration's alias, not the long one.
	replay := []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_1","name":"` + localName + `","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		],
		"tools": ` + toolsJSON + `
	}`)
	replayOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", replay, false)
	for _, m := range ojson.GetBytesNoCopy(replayOut, "messages").Array() {
		if m.Get("role").String() == "assistant" {
			if got := m.Get("tool_calls.0.function.name").String(); got != namespacedAlias {
				t.Fatalf("replayed bare local name resolved to %q, want the namespaced alias %q; output=%s", got, namespacedAlias, replayOut)
			}
		}
	}

	// tool_choice carrying the bare local name must resolve the same way.
	forcedOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`,
		"tool_choice": {"type":"function","function":{"name":"`+localName+`"}}
	}`), false)
	if got := ojson.GetBytesNoCopy(forcedOut, "tool_choice.function.name").String(); got != namespacedAlias {
		t.Fatalf("tool_choice bare local name resolved to %q, want the namespaced alias %q; output=%s", got, namespacedAlias, forcedOut)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_SharedLocalNameIsNeverEmitted(t *testing.T) {
	// Two namespaces declaring the same 64-byte local name: both qualified
	// identities exceed the cap and their tails are exactly that bare local
	// name, so the name is ambiguous for any namespace-less call yet also the
	// natural capped alias of both declarations. Reserving it for the first
	// declaration alone would make it emit the ambiguous name verbatim, where
	// the exact-emitted-alias match attributes every namespace-less call and
	// tool_choice to that namespace. The name must be burned instead, leaving
	// both declarations on distinct aliases.
	sharedLocal := "s" + strings.Repeat("t", 63) // exactly 64 chars
	for _, namespace := range []string{"mcp__alpha", "mcp__beta"} {
		if got := capResponsesChatToolName(rawResponsesNamespaceQualifiedName(namespace, sharedLocal)); got != sharedLocal {
			t.Fatalf("fixture drift: %s alias = %q, want the ambiguous bare name %q", namespace, got, sharedLocal)
		}
	}
	toolsJSON := `[
		{
			"type":"namespace",
			"name":"mcp__alpha",
			"tools":[{"type":"function","name":"` + sharedLocal + `","parameters":{"type":"object"}}]
		},
		{
			"type":"namespace",
			"name":"mcp__beta",
			"tools":[{"type":"function","name":"` + sharedLocal + `","parameters":{"type":"object"}}]
		}
	]`

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`
	}`), false)
	emitted := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(emitted) != 2 {
		t.Fatalf("tools count = %d, want 2; output=%s", len(emitted), out)
	}
	aliases := make(map[string]bool, len(emitted))
	for i, tool := range emitted {
		name := tool.Get("function.name").String()
		if len(name) > 64 {
			t.Errorf("tools[%d].function.name %q (len %d) exceeds 64; output=%s", i, name, len(name), out)
		}
		if name == sharedLocal {
			t.Errorf("tools[%d] emits the ambiguous local name %q; output=%s", i, name, out)
		}
		if aliases[name] {
			t.Errorf("tools[%d] duplicates alias %q; output=%s", i, name, out)
		}
		aliases[name] = true
	}
	alphaAlias := emitted[0].Get("function.name").String()
	betaAlias := emitted[1].Get("function.name").String()

	// Each namespace still reaches its own declaration.
	for _, tc := range []struct {
		namespace string
		want      string
	}{
		{"mcp__alpha", alphaAlias},
		{"mcp__beta", betaAlias},
	} {
		namespacedOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
			"input": [
				{"type":"function_call","call_id":"call_1","namespace":"`+tc.namespace+`","name":"`+sharedLocal+`","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_1","output":"ok"}
			],
			"tools": `+toolsJSON+`
		}`), false)
		got := ""
		for _, m := range ojson.GetBytesNoCopy(namespacedOut, "messages").Array() {
			if m.Get("role").String() == "assistant" {
				got = m.Get("tool_calls.0.function.name").String()
			}
		}
		if got != tc.want {
			t.Fatalf("namespaced replay for %s resolved to %q, want %q; output=%s", tc.namespace, got, tc.want, namespacedOut)
		}
	}

	// A namespace-less replayed call or tool_choice carrying the ambiguous
	// bare name must stay unresolved rather than pick a winner.
	bareOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_1","name":"`+sharedLocal+`","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		],
		"tools": `+toolsJSON+`
	}`), false)
	for _, m := range ojson.GetBytesNoCopy(bareOut, "messages").Array() {
		if m.Get("role").String() != "assistant" {
			continue
		}
		got := m.Get("tool_calls.0.function.name").String()
		if len(got) > 64 {
			t.Fatalf("ambiguous replayed name %q (len %d) exceeds 64; output=%s", got, len(got), bareOut)
		}
		if aliases[got] {
			t.Fatalf("ambiguous replayed call resolved to declared alias %q, silently invoking one namespace's tool; output=%s", got, bareOut)
		}
	}
	bareForced, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`,
		"tool_choice": {"type":"function","function":{"name":"`+sharedLocal+`"}}
	}`), false)
	if got := ojson.GetBytesNoCopy(bareForced, "tool_choice.function.name").String(); aliases[got] {
		t.Fatalf("ambiguous tool_choice resolved to declared alias %q, silently invoking one namespace's tool; output=%s", got, bareForced)
	}
	forcedAlpha, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`,
		"tool_choice": {"type":"function","namespace":"mcp__beta","function":{"name":"`+sharedLocal+`"}}
	}`), false)
	if got := ojson.GetBytesNoCopy(forcedAlpha, "tool_choice.function.name").String(); got != betaAlias {
		t.Fatalf("namespaced tool_choice resolved to %q, want %q; output=%s", got, betaAlias, forcedAlpha)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_QualifiedIdentityOutranksForeignLocalName(t *testing.T) {
	// A replayed call or tool_choice carrying a fully-qualified uncapped name
	// can match two things: the declaration whose qualified identity it is (A),
	// and a different namespace's child that literally uses that whole
	// qualified string as its own name (B). Local-name recovery runs on a bare
	// name and is a guess about the namespace, so it must not outrank the
	// identity match, or the call gets dispatched to B's tool.
	longChild := "read_" + strings.Repeat("f", 60)
	qualified := rawResponsesNamespaceQualifiedName("alpha_ns", longChild)
	if len(qualified) <= responsesChatToolNameLimit {
		t.Fatalf("fixture drift: qualified identity %q (len %d) must exceed the cap", qualified, len(qualified))
	}
	if capResponsesChatToolName(rawResponsesNamespaceQualifiedName("beta_ns", qualified)) != capResponsesChatToolName(qualified) {
		t.Fatalf("fixture drift: the two declarations must cap onto the same alias; got %q and %q",
			capResponsesChatToolName(rawResponsesNamespaceQualifiedName("beta_ns", qualified)),
			capResponsesChatToolName(qualified))
	}
	toolsJSON := `[
		{
			"type":"namespace",
			"name":"alpha_ns",
			"tools":[{"type":"function","name":"` + longChild + `","parameters":{"type":"object"}}]
		},
		{
			"type":"namespace",
			"name":"beta_ns",
			"tools":[{"type":"function","name":"` + qualified + `","parameters":{"type":"object"}}]
		}
	]`

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`
	}`), false)
	emitted := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(emitted) != 2 {
		t.Fatalf("tools count = %d, want 2; output=%s", len(emitted), out)
	}
	alphaAlias := emitted[0].Get("function.name").String()
	betaAlias := emitted[1].Get("function.name").String()
	if alphaAlias == betaAlias {
		t.Fatalf("both declarations emitted %q; output=%s", alphaAlias, out)
	}
	for i, tool := range emitted {
		if name := tool.Get("function.name").String(); len(name) > 64 {
			t.Errorf("tools[%d].function.name %q (len %d) exceeds 64; output=%s", i, name, len(name), out)
		}
	}

	// Bare qualified name: provenance points at the alpha declaration.
	bareOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [
			{"type":"function_call","call_id":"call_1","name":"`+qualified+`","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		],
		"tools": `+toolsJSON+`
	}`), false)
	for _, m := range ojson.GetBytesNoCopy(bareOut, "messages").Array() {
		if m.Get("role").String() != "assistant" {
			continue
		}
		if got := m.Get("tool_calls.0.function.name").String(); got != alphaAlias {
			t.Fatalf("bare qualified name resolved to %q, want the identity owner's alias %q (beta's alias is %q); output=%s", got, alphaAlias, betaAlias, bareOut)
		}
	}
	bareForced, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
		"input": [{"role":"user","content":"hi"}],
		"tools": `+toolsJSON+`,
		"tool_choice": {"type":"function","function":{"name":"`+qualified+`"}}
	}`), false)
	if got := ojson.GetBytesNoCopy(bareForced, "tool_choice.function.name").String(); got != alphaAlias {
		t.Fatalf("tool_choice bare qualified name resolved to %q, want %q; output=%s", got, alphaAlias, bareForced)
	}

	// Both namespaces stay individually reachable when the namespace is present.
	for _, tc := range []struct {
		namespace string
		name      string
		want      string
	}{
		{"alpha_ns", longChild, alphaAlias},
		{"beta_ns", qualified, betaAlias},
	} {
		namespacedOut, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("z-ai/glm-5.3-free", []byte(`{
			"input": [
				{"type":"function_call","call_id":"call_1","namespace":"`+tc.namespace+`","name":"`+tc.name+`","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_1","output":"ok"}
			],
			"tools": `+toolsJSON+`
		}`), false)
		got := ""
		for _, m := range ojson.GetBytesNoCopy(namespacedOut, "messages").Array() {
			if m.Get("role").String() == "assistant" {
				got = m.Get("tool_calls.0.function.name").String()
			}
		}
		if got != tc.want {
			t.Fatalf("namespaced replay for %s/%s resolved to %q, want %q; output=%s", tc.namespace, tc.name, got, tc.want, namespacedOut)
		}
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_IncompleteToolCallsDoNotDeferMessages(t *testing.T) {
	// If assistant issues function_call(a) and function_call(b), but only function_call_output(a)
	// arrives, the history is incomplete. Intervening messages (e.g. user reminder) must NOT
	// be deferred; original order must be preserved.
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
			{"role":"user","content":"reminder before results"},
			{"type":"function_call_output","call_id":"call_a","output":"result_a"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Incomplete history must stay untouched:
	// messages[0]: assistant (tool_calls [call_a, call_b])
	// messages[1]: user ("reminder before results")
	// messages[2]: tool (tool_call_id: call_a)
	if len(messages) != 3 {
		t.Fatalf("expected 3 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "user" || roles[2] != "tool" {
		t.Fatalf("expected untouched order [assistant, user, tool], got: %v (output=%s)", roles, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_CompleteToolCallsDoPairMessages(t *testing.T) {
	// If assistant issues function_call(a) and function_call(b), and both function_call_output(a)
	// and function_call_output(b) arrive, with an intervening user reminder, the tool outputs
	// must be paired immediately following the assistant tool_calls message.
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
			{"role":"user","content":"reminder during execution"},
			{"type":"function_call_output","call_id":"call_b","output":"result_b"},
			{"type":"function_call_output","call_id":"call_a","output":"result_a"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Expected:
	// messages[0]: assistant (tool_calls [call_a, call_b])
	// messages[1]: tool
	// messages[2]: tool
	// messages[3]: user ("reminder during execution")
	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "tool" || roles[2] != "tool" || roles[3] != "user" {
		t.Fatalf("expected order [assistant, tool, tool, user], got: %v (output=%s)", roles, out)
	}
	toolIDs := []string{messages[1].Get("tool_call_id").String(), messages[2].Get("tool_call_id").String()}
	if toolIDs[0] != "call_b" || toolIDs[1] != "call_a" {
		t.Fatalf("expected tool messages in relative input order [call_b, call_a], got: %v", toolIDs)
	}
	if messages[1].Get("content").String() != "result_b" || messages[2].Get("content").String() != "result_a" {
		t.Fatalf("expected contents [result_b, result_a], got [%s, %s]", messages[1].Get("content").String(), messages[2].Get("content").String())
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MixedEmptyIDDoesNotReorder(t *testing.T) {
	// Mixed empty call_id and valid call_a: incomplete/ambiguous history must remain untouched
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"function_call","call_id":"","name":"unknown","arguments":"{}"},
			{"type":"function_call","call_id":"a","name":"known","arguments":"{}"},
			{"role":"user","content":"reminder"},
			{"type":"function_call_output","call_id":"a","output":"ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Must stay in natural input order: assistant -> user -> tool
	if len(messages) != 3 {
		t.Fatalf("expected 3 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "user" || roles[2] != "tool" {
		t.Fatalf("expected untouched order [assistant, user, tool], got: %v (output=%s)", roles, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DuplicateCallIDDoesNotReorder(t *testing.T) {
	// Duplicate call_id: ambiguous history must remain untouched
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"function_call","call_id":"dup","name":"tool_1","arguments":"{}"},
			{"type":"function_call","call_id":"dup","name":"tool_2","arguments":"{}"},
			{"role":"user","content":"reminder"},
			{"type":"function_call_output","call_id":"dup","output":"ok"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Must stay in natural input order: assistant -> user -> tool
	if len(messages) != 3 {
		t.Fatalf("expected 3 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "user" || roles[2] != "tool" {
		t.Fatalf("expected untouched order [assistant, user, tool], got: %v (output=%s)", roles, out)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DuplicateOutputCallIDDoesNotReorder(t *testing.T) {
	// Duplicate function_call_output for the same call_id: ambiguous results must not be prematurely reordered
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"function_call","call_id":"call_dup_out","name":"tool_a","arguments":"{}"},
			{"role":"user","content":"reminder before results"},
			{"type":"function_call_output","call_id":"call_dup_out","output":"first"},
			{"type":"function_call_output","call_id":"call_dup_out","output":"second"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Must stay in natural input order: assistant -> user ("reminder before results") -> tool/user
	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "user" {
		t.Fatalf("expected natural order with user reminder preserved at index 1, got roles: %v (output=%s)", roles, out)
	}
	if messages[1].Get("content").String() != "reminder before results" {
		t.Fatalf("expected message[1] to be reminder, got: %s", messages[1].Raw)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_DuplicateCustomOutputCallIDDoesNotReorder(t *testing.T) {
	// Duplicate custom_tool_call_output for the same call_id: ambiguous results must not be prematurely reordered
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"custom_tool_call","call_id":"custom_dup","name":"custom_a","input":"{}"},
			{"role":"user","content":"reminder before custom results"},
			{"type":"custom_tool_call_output","call_id":"custom_dup","output":"output 1"},
			{"type":"custom_tool_call_output","call_id":"custom_dup","output":"output 2"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Must stay in natural input order: assistant -> user ("reminder before custom results") -> tool/user
	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "user" {
		t.Fatalf("expected natural order with user reminder preserved at index 1, got roles: %v (output=%s)", roles, out)
	}
	if messages[1].Get("content").String() != "reminder before custom results" {
		t.Fatalf("expected message[1] to be reminder, got: %s", messages[1].Raw)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MultipleOutputsWithoutIDDoNotGuessOrReorder(t *testing.T) {
	// If assistant issues function_call(a) and function_call(b), and multiple outputs arrive
	// without call_ids, the assignment is a non-unique guess. The history must stay untouched!
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"function_call","call_id":"a","name":"unknown_a","arguments":"{}"},
			{"type":"function_call","call_id":"b","name":"unknown_b","arguments":"{}"},
			{"role":"user","content":"reminder before results"},
			{"type":"function_call_output","output":"output X"},
			{"type":"function_call_output","output":"output Y"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Must stay in natural input order: assistant -> user ("reminder before results") -> user ("output X") -> user ("output Y")
	// Crucially, outputs X and Y must NOT be given guessed tool_call_id "a" or "b" and must NOT be fabricated as tool messages.
	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "user" || roles[2] != "user" || roles[3] != "user" {
		t.Fatalf("expected natural order with user reminder and un-guessed outputs preserved, got roles: %v (output=%s)", roles, out)
	}
	if messages[1].Get("content").String() != "reminder before results" {
		t.Fatalf("expected message[1] to be reminder, got: %s", messages[1].Raw)
	}
	if messages[2].Get("content").String() != "output X" || messages[3].Get("content").String() != "output Y" {
		t.Fatalf("expected outputs X and Y as standalone user messages, got msg2=%s msg3=%s", messages[2].Raw, messages[3].Raw)
	}
	// Verify no tool messages were created with guessed call IDs
	for _, m := range messages {
		if m.Get("role").String() == "tool" {
			t.Fatalf("unexpected tool message created via guessing: %s", m.Raw)
		}
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MultipleOutputsWithoutIDAndOrphanOutputDoNotGuessOrReorder(t *testing.T) {
	// Call A, Call B.
	// User reminder.
	// Output 1 has NO ID (X).
	// Output 2 has NO ID (Y).
	// Output 3 has orphan explicit ID (Z).
	// The presence of orphan_id must NOT cause X/Y to be guessed and reordered before the reminder!
	inputJSON := []byte(`{
		"model": "deepseek-v4.1-flash",
		"input": [
			{"type":"function_call","call_id":"a","name":"tool_a","arguments":"{}"},
			{"type":"function_call","call_id":"b","name":"tool_b","arguments":"{}"},
			{"role":"user","content":"reminder before results"},
			{"type":"function_call_output","output":"output X"},
			{"type":"function_call_output","output":"output Y"},
			{"type":"function_call_output","call_id":"orphan_id","output":"output Z"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("deepseek-v4.1-flash", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()

	roles := make([]string, 0, len(messages))
	for _, m := range messages {
		roles = append(roles, m.Get("role").String())
	}

	// Must stay in natural input order: assistant -> user ("reminder before results") -> user (X) -> user (Y) -> user (Z)
	// Outputs X and Y must NOT be guessed as tool calls "a" and "b" and must NOT be moved before reminder!
	if len(messages) != 5 {
		t.Fatalf("expected 5 messages, got %d: %s", len(messages), out)
	}
	if roles[0] != "assistant" || roles[1] != "user" {
		t.Fatalf("expected natural order with user reminder preserved at index 1 without guessing, got roles: %v (output=%s)", roles, out)
	}
	if messages[1].Get("content").String() != "reminder before results" {
		t.Fatalf("expected message[1] to be reminder, got: %s", messages[1].Raw)
	}
	// Verify no tool messages were created with guessed call IDs
	for _, m := range messages {
		if m.Get("role").String() == "tool" {
			t.Fatalf("unexpected tool message created via guessing: %s", m.Raw)
		}
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_MapsMaxOutputTokensToMaxTokens(t *testing.T) {
	raw := []byte(`{
		"model": "gpt-5.4",
		"input": "hello",
		"max_output_tokens": 1024
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", raw, false)

	if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 1024 {
		t.Fatalf("max_tokens = %d, want 1024; output=%s", got, string(out))
	}
	if ojson.GetBytesNoCopy(out, "max_completion_tokens").Exists() {
		t.Fatalf("max_completion_tokens should be absent; output=%s", string(out))
	}

	rawWithoutLimit := []byte(`{
		"model": "gpt-5.4",
		"input": "hello"
	}`)

	outWithoutLimit, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", rawWithoutLimit, false)
	if ojson.GetBytesNoCopy(outWithoutLimit, "max_completion_tokens").Exists() {
		t.Fatalf("max_completion_tokens should be absent when omitted; output=%s", string(outWithoutLimit))
	}
	if ojson.GetBytesNoCopy(outWithoutLimit, "max_tokens").Exists() {
		t.Fatalf("max_tokens should be absent when omitted; output=%s", string(outWithoutLimit))
	}

	rawNull := []byte(`{
		"model": "gpt-5.4",
		"input": "hello",
		"max_output_tokens": null
	}`)

	outNull, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", rawNull, false)
	if got := ojson.GetBytesNoCopy(outNull, "max_tokens"); !got.Exists() || got.Type != ojson.Null {
		t.Fatalf("max_tokens = %v, want null; output=%s", got, string(outNull))
	}
	if ojson.GetBytesNoCopy(outNull, "max_completion_tokens").Exists() {
		t.Fatalf("max_completion_tokens should be absent; output=%s", string(outNull))
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_NamespaceToolPrefixCollision(t *testing.T) {
	tests := []struct {
		namespace string
		child     string
		want      string
	}{
		{namespace: "fs", child: "fs_read", want: "fs__fs_read"},
		{namespace: "collab", child: "collaboration", want: "collab__collaboration"},
		{namespace: "fs", child: "fs__read", want: "fs__read"},
		{namespace: "fs", child: "fs", want: "fs"},
		{namespace: "fs__", child: "read", want: "fs__read"},
		{namespace: "mcp__node_repl", child: "mcp__node_repl__js", want: "mcp__node_repl__js"},
	}
	for _, tt := range tests {
		if got := rawResponsesNamespaceQualifiedName(tt.namespace, tt.child); got != tt.want {
			t.Errorf("rawResponsesNamespaceQualifiedName(%q, %q) = %q, want %q", tt.namespace, tt.child, got, tt.want)
		}
	}

	raw := []byte(`{
		"model": "gpt-5.4",
		"tools": [
			{"type": "function", "name": "fs_read", "parameters": {"type": "object"}},
			{"type": "namespace", "name": "fs", "tools": [{"type": "function", "name": "fs_read", "parameters": {"type": "object"}}]}
		],
		"input": []
	}`)

	out, _ := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5.4", raw, false)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 2 {
		t.Fatalf("len(tools) = %d, want 2; output=%s", len(tools), string(out))
	}
	names := []string{tools[0].Get("function.name").String(), tools[1].Get("function.name").String()}
	if names[0] != "fs_read" || names[1] != "fs__fs_read" {
		t.Fatalf("emitted tool names = %v, want [\"fs_read\", \"fs__fs_read\"]", names)
	}

	name, namespace := splitResponsesQualifiedFunctionCallFromRequest(raw, "fs__fs_read")
	if name != "fs_read" || namespace != "fs" {
		t.Fatalf("splitResponsesQualifiedFunctionCallFromRequest(raw, \"fs__fs_read\") = (%q, %q), want (\"fs_read\", \"fs\")", name, namespace)
	}
	name, namespace = splitResponsesQualifiedFunctionCallFromRequest(raw, "fs_read")
	if name != "fs_read" || namespace != "" {
		t.Fatalf("splitResponsesQualifiedFunctionCallFromRequest(raw, \"fs_read\") = (%q, %q), want (\"fs_read\", \"\")", name, namespace)
	}
}

func TestApplyPatchChatRequestContractAndHistory(t *testing.T) {
	request := []byte(`{"tools":[{"type":"namespace","name":"editor","tools":[{"type":"custom","name":"apply_patch","description":"Edit files. This is a FREEFORM tool, so do not wrap the patch in JSON.","format":{"type":"grammar","syntax":"lark","definition":"start: patch"},"cache_control":{"type":"ephemeral"}}]}],"input":[{"type":"custom_tool_call","namespace":"editor","name":"apply_patch","call_id":"c1","input":"*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"},{"type":"custom_tool_call_output","call_id":"c1","output":"done"}]}`)
	body1, errConvert1 := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("test", request, false)
	if errConvert1 != nil {
		t.Fatal(errConvert1)
	}
	result := util.ParseGJSONBytesNoCopy(body1)
	tool := result.Get("tools.0.function")
	description := tool.Get("description").String()
	schema := tool.Get("parameters")
	for _, instruction := range []string{"*** Begin Patch", "*** End Patch", "*** Add File:", "*** Delete File:", "*** Update File:", "*** Move to:", "*** End of File", "@@", "start: patch", "JSON object"} {
		if !strings.Contains(description, instruction) {
			t.Errorf("missing instruction %q", instruction)
		}
	}
	if strings.Contains(description, "do not wrap the patch in JSON") {
		t.Fatal("contradictory freeform instructions")
	}
	if schema.Get("additionalProperties").Bool() || !schema.Get("additionalProperties").Exists() || schema.Get("required.0").String() != "input" {
		t.Fatalf("not strict schema: %s", schema.Raw)
	}
	call := result.Get("messages.0.tool_calls.0")
	if call.Get("function.name").String() != "editor__apply_patch" || ojson.Get(call.Get("function.arguments").String(), "input").String() != "*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch" || call.Get("id").String() != "c1" || result.Get("messages.1.tool_call_id").String() != "c1" || result.Get("messages.1.content").String() != "done" {
		t.Fatalf("history mismatch: %s", result.Raw)
	}
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_ToolOutputFilesAndMedia(t *testing.T) {
	t.Run("array function_call_output keeps tool message text-only and relays input_file to user message", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_pdf", "name": "fetch_pdf", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_pdf", "output": [
					{"type": "input_text", "text": "Loaded PDF"},
					{"type": "input_file", "filename": "report.pdf", "file_data": "data:application/pdf;base64,JVBERi0xLjQK"}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		toolMsg := ojson.GetBytesNoCopy(out, "messages.1")
		if toolMsg.Get("role").String() != "tool" || toolMsg.Get("tool_call_id").String() != "call_pdf" || toolMsg.Get("content").String() != "Loaded PDF" {
			t.Fatalf("expected text-only tool message, got %s; out=%s", toolMsg.Raw, out)
		}
		userMsg := ojson.GetBytesNoCopy(out, "messages.2")
		if userMsg.Get("role").String() != "user" {
			t.Fatalf("expected follow-up user message, got %s; out=%s", userMsg.Raw, out)
		}
		content := userMsg.Get("content")
		if !content.IsArray() || content.Get("#").Int() != 2 {
			t.Fatalf("expected 2-part user content array (notice + file), got %s; out=%s", content.Raw, out)
		}
		if got := content.Get("0.text").String(); got != responsesToolResultDocumentRelayNotice {
			t.Fatalf("part 0 text = %q, want %q; out=%s", got, responsesToolResultDocumentRelayNotice, out)
		}
		if got := content.Get("1.type").String(); got != "file" {
			t.Fatalf("part 1 type = %q, want file; out=%s", got, out)
		}
		if got := content.Get("1.file.file_data").String(); got != "data:application/pdf;base64,JVBERi0xLjQK" {
			t.Fatalf("part 1 file.file_data = %q; out=%s", got, out)
		}
		if got := content.Get("1.file.filename").String(); got != "report.pdf" {
			t.Fatalf("part 1 file.filename = %q, want report.pdf; out=%s", got, out)
		}
	})

	t.Run("parallel tool calls keep all tool messages paired before relayed user file message", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_1", "name": "fetch_pdf", "arguments": "{}"},
				{"type": "function_call", "call_id": "call_2", "name": "ping", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_1", "output": {"type": "input_file", "file_id": "file-123", "filename": "report.pdf"}},
				{"type": "function_call_output", "call_id": "call_2", "output": "pong"}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 4 {
			t.Fatalf("messages count = %d, want 4; out=%s", got, out)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.role").String(); got != "tool" {
			t.Fatalf("messages.1.role = %q, want tool; out=%s", got, out)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.2.role").String(); got != "tool" {
			t.Fatalf("messages.2.role = %q, want tool; out=%s", got, out)
		}
		userMsg := ojson.GetBytesNoCopy(out, "messages.3")
		if userMsg.Get("role").String() != "user" ||
			userMsg.Get("content.#").Int() != 3 ||
			userMsg.Get("content.0.text").String() != responsesToolResultDocumentRelayNotice ||
			userMsg.Get("content.1.text").String() != "Tool call call_1:" ||
			userMsg.Get("content.2.type").String() != "file" ||
			userMsg.Get("content.2.file.file_id").String() != "file-123" {
			t.Fatalf("unexpected relayed user file message: %s; out=%s", userMsg.Raw, out)
		}
	})

	t.Run("single-object function_call_output relays input_file and input_image to user messages while keeping tool messages text-only", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_pdf", "name": "fetch_pdf", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_pdf", "output": {"type": "input_file", "file_id": "file-123", "filename": "report.pdf"}},
				{"type": "function_call", "call_id": "call_img", "name": "view_image", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_img", "output": {"type": "input_image", "image_url": "data:image/png;base64,AA=="}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		pdfTool := ojson.GetBytesNoCopy(out, "messages.1")
		if pdfTool.Get("role").String() != "tool" || pdfTool.Get("content").String() != responsesToolResultDocumentPlaceholder {
			t.Fatalf("expected document placeholder string on pdf tool message, got %s; out=%s", pdfTool.Raw, out)
		}
		pdfUser := ojson.GetBytesNoCopy(out, "messages.2")
		if pdfUser.Get("role").String() != "user" ||
			pdfUser.Get("content.0.text").String() != responsesToolResultDocumentRelayNotice ||
			pdfUser.Get("content.1.type").String() != "file" ||
			pdfUser.Get("content.1.file.file_id").String() != "file-123" {
			t.Fatalf("unexpected pdf user content: %s; out=%s", pdfUser.Raw, out)
		}
		imgTool := ojson.GetBytesNoCopy(out, "messages.4")
		if imgTool.Get("role").String() != "tool" || imgTool.Get("content").String() != responsesToolResultImagePlaceholder {
			t.Fatalf("expected image placeholder string on image tool message, got %s; out=%s", imgTool.Raw, out)
		}
		imgUser := ojson.GetBytesNoCopy(out, "messages.5")
		if imgUser.Get("role").String() != "user" ||
			imgUser.Get("content.0.text").String() != responsesToolResultImageRelayNotice ||
			imgUser.Get("content.1.type").String() != "image_url" ||
			imgUser.Get("content.1.image_url.url").String() != "data:image/png;base64,AA==" {
			t.Fatalf("unexpected image user content: %s; out=%s", imgUser.Raw, out)
		}
	})

	t.Run("mixed file and image array keeps tool message text-only and relays both to user message", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_mix", "name": "inspect", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_mix", "output": [
					{"type": "input_text", "text": "Attached PDF and image"},
					{"type": "input_file", "file_id": "file-123", "filename": "report.pdf"},
					{"type": "input_image", "image_url": "data:image/png;base64,AA=="}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		toolMsg := ojson.GetBytesNoCopy(out, "messages.1")
		if toolMsg.Get("role").String() != "tool" || toolMsg.Get("content").String() != "Attached PDF and image" {
			t.Fatalf("expected text-only tool message, got %s; out=%s", toolMsg.Raw, out)
		}
		userMsg := ojson.GetBytesNoCopy(out, "messages.2")
		if userMsg.Get("role").String() != "user" ||
			userMsg.Get("content.#").Int() != 3 ||
			userMsg.Get("content.0.text").String() != responsesToolResultMediaRelayNotice ||
			userMsg.Get("content.1.type").String() != "file" ||
			userMsg.Get("content.2.type").String() != "image_url" {
			t.Fatalf("expected relayed user message with notice, file, and image_url, got %s; out=%s", userMsg.Raw, out)
		}
	})

	t.Run("merges relayed tool images into following text-only user message", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			userMsg string
		}{
			{
				name:    "array text user message",
				userMsg: `{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "What color is the car?"}]}`,
			},
			{
				name:    "string user message",
				userMsg: `{"type": "message", "role": "user", "content": "What color is the car?"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{
					"model": "gpt-5",
					"input": [
						{"type": "function_call", "call_id": "call_1", "name": "view_image", "arguments": "{}"},
						{"type": "function_call_output", "call_id": "call_1", "output": [{"type": "input_image", "image_url": "data:image/png;base64,AA=="}]},
						` + tc.userMsg + `
					]
				}`)
				out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 3 {
					t.Fatalf("messages count = %d, want 3 (assistant, tool, merged user); out=%s", got, out)
				}
				toolMsg := ojson.GetBytesNoCopy(out, "messages.1")
				if toolMsg.Get("role").String() != "tool" || toolMsg.Get("content").String() != responsesToolResultImagePlaceholder {
					t.Fatalf("toolMsg = %s, want image placeholder", toolMsg.Raw)
				}
				userMsg := ojson.GetBytesNoCopy(out, "messages.2")
				if userMsg.Get("role").String() != "user" ||
					userMsg.Get("content.#").Int() != 3 ||
					userMsg.Get("content.0.text").String() != responsesToolResultImageRelayNotice ||
					userMsg.Get("content.1.image_url.url").String() != "data:image/png;base64,AA==" ||
					userMsg.Get("content.2.text").String() != "What color is the car?" {
					t.Fatalf("merged userMsg = %s; out=%s", userMsg.Raw, out)
				}
			})
		}
	})

	t.Run("does not merge relayed tool images into following user message containing user images", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_1", "name": "view_image", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_1", "output": [{"type": "input_image", "image_url": "data:image/png;base64,AA=="}]},
				{"type": "message", "role": "user", "content": [
					{"type": "input_text", "text": "Compare with mine"},
					{"type": "input_image", "image_url": "data:image/png;base64,BB=="}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 4 {
			t.Fatalf("messages count = %d, want 4 (assistant, tool, relay user, real user); out=%s", got, out)
		}
		relayMsg := ojson.GetBytesNoCopy(out, "messages.2")
		if relayMsg.Get("role").String() != "user" ||
			relayMsg.Get("content.#").Int() != 2 ||
			relayMsg.Get("content.0.text").String() != responsesToolResultImageRelayNotice ||
			relayMsg.Get("content.1.image_url.url").String() != "data:image/png;base64,AA==" {
			t.Fatalf("relayMsg = %s; out=%s", relayMsg.Raw, out)
		}
		userMsg := ojson.GetBytesNoCopy(out, "messages.3")
		if userMsg.Get("role").String() != "user" ||
			userMsg.Get("content.#").Int() != 2 ||
			userMsg.Get("content.0.text").String() != "Compare with mine" ||
			userMsg.Get("content.1.image_url.url").String() != "data:image/png;base64,BB==" {
			t.Fatalf("userMsg = %s; out=%s", userMsg.Raw, out)
		}
	})

	t.Run("historical multi-turn and orphan tool outputs never emit image_url in tool role", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_1", "name": "view_image", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_1", "output": [
					{"type": "input_text", "text": "   "},
					{"type": "input_image", "image_url": "data:image/png;base64,AQ=="}
				]},
				{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Checked first image."}]},
				{"type": "function_call", "call_id": "call_2", "name": "view_image", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_2", "output": [{"type": "input_image", "image_url": "data:image/png;base64,Ag=="}]},
				{"type": "function_call_output", "call_id": "orphan_3", "output": [{"type": "input_image", "image_url": "data:image/png;base64,Aw=="}]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 7 {
			t.Fatalf("messages count = %d, want 7; out=%s", len(messages), out)
		}
		for i, msg := range messages {
			if msg.Get("role").String() == "tool" {
				if msg.Get("content").Type != ojson.String || strings.Contains(msg.Raw, "image_url") {
					t.Fatalf("messages.%d (role=tool) must be text-only: %s", i, msg.Raw)
				}
			}
		}
		if messages[1].Get("content").String() != responsesToolResultImagePlaceholder {
			t.Fatalf("whitespace-only text beside image should use placeholder, got %q", messages[1].Get("content").String())
		}
		if messages[2].Get("role").String() != "user" || messages[2].Get("content.1.image_url.url").String() != "data:image/png;base64,AQ==" {
			t.Fatalf("messages.2 = %s, want relayed first image before assistant turn", messages[2].Raw)
		}
		if messages[3].Get("role").String() != "assistant" || messages[3].Get("tool_calls.0.id").String() != "call_2" {
			t.Fatalf("messages.3 = %s, want assistant with call_2", messages[3].Raw)
		}
		if messages[5].Get("role").String() != "user" || messages[5].Get("content.1.image_url.url").String() != "data:image/png;base64,Ag==" {
			t.Fatalf("messages.5 = %s, want relayed second image before orphan output", messages[5].Raw)
		}
		if messages[6].Get("role").String() != "user" || messages[6].Get("content.0.image_url.url").String() != "data:image/png;base64,Aw==" {
			t.Fatalf("messages.6 = %s, want orphan image as user message", messages[6].Raw)
		}
	})

	t.Run("does not merge relayed tool media into following user message containing user file", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_1", "name": "inspect", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_1", "output": [
					{"type": "input_text", "text": "Attached PDF and image"},
					{"type": "input_file", "file_id": "tool-pdf", "filename": "tool.pdf"},
					{"type": "input_image", "image_url": "data:image/png;base64,AA=="}
				]},
				{"type": "message", "role": "user", "content": [
					{"type": "input_text", "text": "Compare with my PDF"},
					{"type": "input_file", "file_id": "user-pdf", "filename": "user.pdf"}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 4 {
			t.Fatalf("messages count = %d, want 4 (assistant, tool, relay user, real user); out=%s", got, out)
		}
		relayMsg := ojson.GetBytesNoCopy(out, "messages.2")
		if relayMsg.Get("role").String() != "user" ||
			relayMsg.Get("content.#").Int() != 3 ||
			relayMsg.Get("content.0.text").String() != responsesToolResultMediaRelayNotice ||
			relayMsg.Get("content.1.file.file_id").String() != "tool-pdf" ||
			relayMsg.Get("content.2.image_url.url").String() != "data:image/png;base64,AA==" {
			t.Fatalf("relayMsg = %s; out=%s", relayMsg.Raw, out)
		}
		userMsg := ojson.GetBytesNoCopy(out, "messages.3")
		if userMsg.Get("role").String() != "user" ||
			userMsg.Get("content.#").Int() != 2 ||
			userMsg.Get("content.0.text").String() != "Compare with my PDF" ||
			userMsg.Get("content.1.file.file_id").String() != "user-pdf" {
			t.Fatalf("userMsg = %s; out=%s", userMsg.Raw, out)
		}
	})

	t.Run("interleaved user reminder before tool output aligns tool before relay and merges cleanly", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_a", "name": "view_image", "arguments": "{}"},
				{"type": "message", "role": "user", "content": "reminder"},
				{"type": "function_call_output", "call_id": "call_a", "output": [
					{"type": "input_text", "text": "captured"},
					{"type": "input_image", "image_url": "data:image/png;base64,AA=="}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 3 {
			t.Fatalf("messages count = %d, want 3 (assistant, tool, merged user); out=%s", len(messages), out)
		}
		if messages[1].Get("role").String() != "tool" || messages[1].Get("tool_call_id").String() != "call_a" || messages[1].Get("content").String() != "captured" {
			t.Fatalf("messages.1 = %s, want tool call_a", messages[1].Raw)
		}
		if messages[2].Get("role").String() != "user" ||
			messages[2].Get("content.#").Int() != 3 ||
			messages[2].Get("content.0.text").String() != responsesToolResultImageRelayNotice ||
			messages[2].Get("content.1.image_url.url").String() != "data:image/png;base64,AA==" ||
			messages[2].Get("content.2.text").String() != "reminder" {
			t.Fatalf("messages.2 = %s, want merged relay + reminder", messages[2].Raw)
		}
	})

	t.Run("interleaved user reminder between parallel tool outputs preserves multi-call attribution after alignment", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call", "call_id": "call_a", "name": "view_image", "arguments": "{}"},
				{"type": "function_call", "call_id": "call_b", "name": "ping", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_a", "output": [
					{"type": "input_text", "text": "captured"},
					{"type": "input_image", "image_url": "data:image/png;base64,AA=="}
				]},
				{"type": "message", "role": "user", "content": "reminder"},
				{"type": "function_call_output", "call_id": "call_b", "output": "ok"}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 4 {
			t.Fatalf("messages count = %d, want 4 (assistant, tool a, tool b, merged user); out=%s", len(messages), out)
		}
		if messages[1].Get("role").String() != "tool" || messages[1].Get("tool_call_id").String() != "call_a" {
			t.Fatalf("messages.1 = %s, want tool call_a", messages[1].Raw)
		}
		if messages[2].Get("role").String() != "tool" || messages[2].Get("tool_call_id").String() != "call_b" {
			t.Fatalf("messages.2 = %s, want tool call_b", messages[2].Raw)
		}
		if messages[3].Get("role").String() != "user" ||
			messages[3].Get("content.#").Int() != 4 ||
			messages[3].Get("content.0.text").String() != responsesToolResultImageRelayNotice ||
			messages[3].Get("content.1.text").String() != "Tool call call_a:" ||
			messages[3].Get("content.2.image_url.url").String() != "data:image/png;base64,AA==" ||
			messages[3].Get("content.3.text").String() != "reminder" {
			t.Fatalf("messages.3 = %s, want attributed relay + reminder", messages[3].Raw)
		}
	})

	t.Run("rejects unsupported binary modalities in function_call_output", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      string
			wantType string
		}{
			{
				name:     "file_url-only input_file in array output",
				raw:      `{"model":"gpt-5","input":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_file","file_url":"https://example.test/a.pdf"}]}]}`,
				wantType: "input_file",
			},
			{
				name:     "mixed valid file with unconvertible file_id image",
				raw:      `{"model":"gpt-5","input":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_file","file_id":"file-document"},{"type":"input_image","file_id":"file-image","detail":"auto"}]}]}`,
				wantType: "input_image",
			},
			{
				name:     "input_audio object output",
				raw:      `{"model":"gpt-5","input":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}}]}`,
				wantType: "input_audio",
			},
			{
				name:     "malformed image before input_audio still rejects",
				raw:      `{"model":"gpt-5","input":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","detail":"low"},{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`,
				wantType: "input_audio",
			},
			{
				name:     "input_audio before malformed image still rejects",
				raw:      `{"model":"gpt-5","input":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}},{"type":"input_image","detail":"low"}]}]}`,
				wantType: "input_audio",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", []byte(tc.raw), false)
				var unsupported *translatorcommon.UnsupportedPartError
				if !errors.As(err, &unsupported) || unsupported.Type != tc.wantType || unsupported.StatusCode() != 400 {
					t.Fatalf("err = %v, want UnsupportedPartError{Type:%q}", err, tc.wantType)
				}
			})
		}
	})
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_PreservesJSONStringToolOutputsAsText(t *testing.T) {
	jsonOutputs := []struct {
		name   string
		output string
	}{
		{
			name:   "directory listing array with file and dir",
			output: `[{"type":"file","name":".gitignore","path":".gitignore","size":194},{"type":"dir","name":"src","path":"src"}]`,
		},
		{
			name:   "audio object record",
			output: `{"type":"audio","title":"Intro","duration":215}`,
		},
		{
			name:   "video object record",
			output: `{"type":"video","title":"Clip","duration":42}`,
		},
		{
			name:   "file record with file_id",
			output: `{"type":"file","file_id":"file-abc","filename":"notes.txt"}`,
		},
		{
			name:   "single input_image object record",
			output: `{"type":"input_image","image_url":"https://example.com/photo.png"}`,
		},
		{
			name:   "array with file_id record",
			output: `[{"type":"file","file_id":"file-abc","filename":"notes.txt"}]`,
		},
		{
			name:   "mixed array with valid image and unknown type",
			output: `[{"type":"input_image","image_url":"data:image/png;base64,AA=="},{"type":"dir","name":"src"}]`,
		},
		{
			name:   "mixed array with valid image and non-object element",
			output: `[{"type":"input_image","image_url":"data:image/png;base64,AA=="},"extra"]`,
		},
		{
			name:   "non-URL image string",
			output: `[{"type":"input_image","image_url":"not an image URL"}]`,
		},
		{
			name:   "opaque non-URL image filename",
			output: `[{"type":"input_image","image_url":"avatar.png"}]`,
		},
		{
			name:   "hostless https URL",
			output: `[{"type":"input_image","image_url":"https://:443/image.png"}]`,
		},
		{
			name:   "non-image data URL",
			output: `[{"type":"image_url","image_url":{"url":"data:text/plain;base64,SGVsbG8="}}]`,
		},
		{
			name:   "unsupported explicit input_image detail",
			output: `[{"type":"input_image","image_url":"https://example.com/generated.png","detail":"medium"}]`,
		},
		{
			name:   "unsupported explicit image_url detail",
			output: `[{"type":"image_url","image_url":{"url":"https://example.com/generated.png","detail":"medium"}}]`,
		},
		{
			name:   "leading non-JSON NBSP whitespace before image array",
			output: "\u00a0" + `[{"type":"input_image","image_url":"data:image/png;base64,AA=="}]`,
		},
	}

	for _, tc := range jsonOutputs {
		t.Run("function_call_output/"+tc.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"model": "gpt-5",
				"input": [
					{"type": "function_call", "call_id": "call_1", "name": "inspect", "arguments": "{}"},
					{"type": "function_call_output", "call_id": "call_1", "output": %q}
				]
			}`, tc.output))

			out, errConvert := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
			if errConvert != nil {
				t.Fatalf("unexpected error: %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 2 {
				t.Fatalf("messages count = %d, want 2 (no relayed user message); out=%s", got, out)
			}
			content := ojson.GetBytesNoCopy(out, "messages.1.content")
			if content.Type != ojson.String || content.String() != tc.output {
				t.Fatalf("tool content = %s (type=%v), want string %q; out=%s", content.Raw, content.Type, tc.output, out)
			}
		})

		t.Run("custom_tool_call_output/"+tc.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"model": "gpt-5",
				"input": [
					{"type": "custom_tool_call", "call_id": "call_1", "name": "inspect", "input": "{}"},
					{"type": "custom_tool_call_output", "call_id": "call_1", "output": %q}
				]
			}`, tc.output))

			out, errConvert := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
			if errConvert != nil {
				t.Fatalf("unexpected error: %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 2 {
				t.Fatalf("messages count = %d, want 2 (no relayed user message); out=%s", got, out)
			}
			content := ojson.GetBytesNoCopy(out, "messages.1.content")
			if content.Type != ojson.String || content.String() != tc.output {
				t.Fatalf("custom tool content = %s (type=%v), want string %q; out=%s", content.Raw, content.Type, tc.output, out)
			}
		})

		t.Run("inline_tool_media/"+tc.name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"model": "gpt-5",
				"input": [
					{"type": "function_call", "call_id": "call_1", "name": "inspect", "arguments": "{}"},
					{"type": "function_call_output", "call_id": "call_1", "output": %q}
				]
			}`, tc.output))

			out, errConvert := convertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false, true)
			if errConvert != nil {
				t.Fatalf("unexpected error: %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 2 {
				t.Fatalf("messages count = %d, want 2; out=%s", got, out)
			}
			content := ojson.GetBytesNoCopy(out, "messages.1.content")
			if content.Type != ojson.String || content.String() != tc.output {
				t.Fatalf("inline tool content = %s (type=%v), want string %q; out=%s", content.Raw, content.Type, tc.output, out)
			}
		})
	}

	t.Run("standalone orphan string tool outputs stay plain text", func(t *testing.T) {
		listing := `[{"type":"file","name":".gitignore","path":".gitignore","size":194},{"type":"dir","name":"src","path":"src"}]`
		fileRec := `{"type":"file","file_id":"file-abc","filename":"notes.txt"}`
		raw := []byte(fmt.Sprintf(`{
			"model": "gpt-5",
			"input": [
				{"type": "function_call_output", "call_id": "orphan_1", "output": %q},
				{"type": "custom_tool_call_output", "call_id": "orphan_2", "output": %q}
			]
		}`, listing, fileRec))

		out, errConvert := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", raw, false)
		if errConvert != nil {
			t.Fatalf("unexpected error: %v", errConvert)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.#").Int(); got != 2 {
			t.Fatalf("messages count = %d, want 2; out=%s", got, out)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.0.content"); got.Type != ojson.String || got.String() != listing {
			t.Fatalf("messages.0.content = %s (type=%v), want string %q", got.Raw, got.Type, listing)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.1.content"); got.Type != ojson.String || got.String() != fileRec {
			t.Fatalf("messages.1.content = %s (type=%v), want string %q", got.Raw, got.Type, fileRec)
		}
	})
}

func TestConvertOpenAIResponsesRequestToOpenAIChatCompletions_CustomGrammarToolPreservesFormatInDescription(t *testing.T) {
	req := []byte(`{
		"model": "gpt-5",
		"tools": [
			{"type": "custom", "name": "codemode", "description": "Execute code.", "format": {"type": "grammar", "syntax": "lark", "definition": "start: CODE"}},
			{"type": "custom", "name": "plain_custom", "description": "Plain custom tool."}
		],
		"input": "run it"
	}`)
	out, errConvert := ConvertOpenAIResponsesRequestToOpenAIChatCompletions("gpt-5", req, false)
	if errConvert != nil {
		t.Fatalf("unexpected error: %v", errConvert)
	}
	codemode := ojson.GetBytesNoCopy(out, "tools.0.function")
	desc := codemode.Get("description").String()
	for _, want := range []string{"Execute code.", "JSON object", "Input grammar (lark):", "start: CODE"} {
		if !strings.Contains(desc, want) {
			t.Errorf("chat codemode description = %q, want substring %q", desc, want)
		}
	}
	if codemode.Get("parameters.properties.input.type").String() != "string" {
		t.Fatalf("chat codemode parameters = %s", codemode.Get("parameters").Raw)
	}
	plain := ojson.GetBytesNoCopy(out, "tools.1.function")
	if got := plain.Get("description").String(); got != "Plain custom tool." {
		t.Errorf("chat plain custom description = %q, want %q", got, "Plain custom tool.")
	}
}

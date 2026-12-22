package responses

import (
	"context"
	"errors"
	"fmt"
	"github.com/MoeForge/moego/base64"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestConvertOpenAIResponsesRequestToClaude_SanitizesToolCallIDsForClaude(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"input": [
			{
				"type": "function_call",
				"call_id": "call.with space:1",
				"name": "Read",
				"arguments": "{\"path\":\"README.md\"}"
			},
			{
				"type": "function_call_output",
				"call_id": "call.with space:1",
				"output": "ok"
			}
		]
	}`

	result, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)
	toolUseID := resultJSON.Get("messages.0.content.0.id").String()
	toolResultID := resultJSON.Get("messages.1.content.0.tool_use_id").String()

	if toolUseID != "call_with_space_1" {
		t.Fatalf("tool_use id = %q, want %q", toolUseID, "call_with_space_1")
	}
	if toolResultID != toolUseID {
		t.Fatalf("tool_result tool_use_id = %q, want same sanitized id %q", toolResultID, toolUseID)
	}

	t.Run("disambiguates colliding sanitized tool call IDs while preserving pairing", func(t *testing.T) {
		collisionJSON := `{
			"model": "claude-sonnet-4-5",
			"input": [
				{"type": "function_call", "call_id": "call:a", "name": "Read", "arguments": "{"path":"1.go"}"},
				{"type": "function_call", "call_id": "call_a", "name": "Read", "arguments": "{"path":"2.go"}"},
				{"type": "function_call", "call_id": "call/a", "name": "Read", "arguments": "{"path":"3.go"}"},
				{"type": "function_call_output", "call_id": "call/a", "output": "res3"},
				{"type": "function_call_output", "call_id": "call:a", "output": "res1"},
				{"type": "function_call_output", "call_id": "call_a", "output": "res2"}
			]
		}`
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-5", []byte(collisionJSON), false)
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToClaude error: %v", err)
		}
		parsed := util.ParseGJSONBytesNoCopy(out)
		uses := parsed.Get("messages.0.content").Array()
		results := parsed.Get("messages.1.content").Array()
		if len(uses) != 3 || len(results) != 3 {
			t.Fatalf("uses=%d results=%d, want 3/3; out=%s", len(uses), len(results), out)
		}
		idColon, idValid, idSlash := uses[0].Get("id").String(), uses[1].Get("id").String(), uses[2].Get("id").String()
		if idValid != "call_a" {
			t.Fatalf("valid call_a was overwritten: %q", idValid)
		}
		if idColon == idValid || idSlash == idValid || idColon == idSlash {
			t.Fatalf("tool_use IDs collided: colon=%q valid=%q slash=%q", idColon, idValid, idSlash)
		}
		gotByID := map[string]string{}
		for _, r := range results {
			gotByID[r.Get("tool_use_id").String()] = r.Get("content").String()
		}
		if gotByID[idColon] != "res1" || gotByID[idValid] != "res2" || gotByID[idSlash] != "res3" {
			t.Fatalf("tool_result pairing mismatch: uses=(%q,%q,%q) results=%v", idColon, idValid, idSlash, gotByID)
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_FableMaxTokens(t *testing.T) {
	t.Run("defaults to 64k", func(t *testing.T) {
		out, _ := ConvertOpenAIResponsesRequestToClaude(
			"claude-fable-5-1",
			[]byte(`{"model":"claude-fable-5-1","input":"hello"}`),
			true,
		)
		if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 64000 {
			t.Fatalf("max_tokens = %d, want %d; output=%s", got, 64000, out)
		}
	})

	t.Run("preserves explicit 128k limit", func(t *testing.T) {
		out, _ := ConvertOpenAIResponsesRequestToClaude(
			"claude-fable-5-1",
			[]byte(`{"model":"claude-fable-5-1","max_output_tokens":128000,"input":"hello"}`),
			true,
		)
		if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 128000 {
			t.Fatalf("max_tokens = %d, want 128000; output=%s", got, out)
		}
	})

	t.Run("does not exceed registered model maximum", func(t *testing.T) {
		out, _ := ConvertOpenAIResponsesRequestToClaude(
			"claude-3-5-haiku-20241022",
			[]byte(`{"model":"claude-3-5-haiku-20241022","input":"hello"}`),
			true,
		)
		if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 8192 {
			t.Fatalf("max_tokens = %d, want 8192; output=%s", got, out)
		}
	})

	t.Run("clamps explicit limit exceeding registered model maximum", func(t *testing.T) {
		out, _ := ConvertOpenAIResponsesRequestToClaude(
			"claude-3-5-haiku-20241022",
			[]byte(`{"model":"claude-3-5-haiku-20241022","max_output_tokens":128000,"input":"hello"}`),
			true,
		)
		if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 8192 {
			t.Fatalf("max_tokens = %d, want 8192; output=%s", got, out)
		}
	})

	t.Run("null max_output_tokens retains default 64k", func(t *testing.T) {
		out, _ := ConvertOpenAIResponsesRequestToClaude(
			"claude-fable-5-1",
			[]byte(`{"model":"claude-fable-5-1","max_output_tokens":null,"input":"hello"}`),
			true,
		)
		if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != 64000 {
			t.Fatalf("max_tokens = %d, want 64000; output=%s", got, out)
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_OmittedMaxOutputTokensUsesRegistryLimit(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		raw       string
		wantLimit int64
	}{
		{
			name:      "opus 5.5 omitted field uses 128k registry limit",
			model:     "claude-opus-5-5",
			raw:       `{"model":"claude-opus-5-5","input":"hello"}`,
			wantLimit: 128000,
		},
		{
			name:      "opus 5.5 null field uses 128k registry limit",
			model:     "claude-opus-5-5",
			raw:       `{"model":"claude-opus-5-5","max_output_tokens":null,"input":"hello"}`,
			wantLimit: 128000,
		},
		{
			name:      "sonnet 4.6 omitted field uses 64k registry limit",
			model:     "claude-sonnet-4-6",
			raw:       `{"model":"claude-sonnet-4-6","input":"hello"}`,
			wantLimit: 64000,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, errConvert := ConvertOpenAIResponsesRequestToClaude(tc.model, []byte(tc.raw), false)
			if errConvert != nil {
				t.Fatalf("convert: %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "max_tokens").Int(); got != tc.wantLimit {
				t.Fatalf("max_tokens = %d, want %d; output=%s", got, tc.wantLimit, out)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaude_ReasoningItemToThinkingBlock(t *testing.T) {
	rawSignature, expectedSignature := testClaudeResponsesThinkingSignature(t)
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + rawSignature + `",
				"summary":[{"type":"summary_text","text":"internal reasoning"}]
			},
			{
				"type":"message",
				"role":"assistant",
				"content":[{"type":"output_text","text":"visible answer"}]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"continue"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	assistant := root.Get("messages.0")
	if got := assistant.Get("role").String(); got != "assistant" {
		t.Fatalf("first message role = %q, want assistant. Output: %s", got, string(out))
	}
	if got := assistant.Get("content.0.type").String(); got != "thinking" {
		t.Fatalf("first content type = %q, want thinking. Output: %s", got, string(out))
	}
	if got := assistant.Get("content.0.signature").String(); got != expectedSignature {
		t.Fatalf("thinking signature = %q, want %q", got, expectedSignature)
	}
	if got := assistant.Get("content.0.thinking").String(); got != "internal reasoning" {
		t.Fatalf("thinking text = %q, want internal reasoning", got)
	}
	if got := assistant.Get("content.1.type").String(); got != "text" {
		t.Fatalf("second content type = %q, want text. Output: %s", got, string(out))
	}
	if got := assistant.Get("content.1.text").String(); got != "visible answer" {
		t.Fatalf("assistant text = %q, want visible answer", got)
	}
	if got := root.Get("messages.1.role").String(); got != "user" {
		t.Fatalf("second message role = %q, want user. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SignatureOnlyReasoningFlushesBeforeUser(t *testing.T) {
	rawSignature, expectedSignature := testClaudeResponsesThinkingSignature(t)
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + rawSignature + `",
				"summary":[]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"continue"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	thinking := root.Get("messages.0.content.0")
	if got := thinking.Get("type").String(); got != "thinking" {
		t.Fatalf("first content type = %q, want thinking. Output: %s", got, string(out))
	}
	if got := thinking.Get("signature").String(); got != expectedSignature {
		t.Fatalf("thinking signature = %q, want %q", got, expectedSignature)
	}
	if got := thinking.Get("thinking").String(); got != "" {
		t.Fatalf("thinking text = %q, want empty", got)
	}
	if got := root.Get("messages.1.role").String(); got != "user" {
		t.Fatalf("second message role = %q, want user. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_RedactedReasoningItemRestoresRedactedThinking(t *testing.T) {
	const data = "EroBCkYIBRgCKkA"
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + ClaudeResponsesRedactedThinkingPrefix + data + `",
				"summary":[]
			},
			{
				"type":"message",
				"role":"assistant",
				"content":[{"type":"output_text","text":"visible answer"}]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"continue"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	block := root.Get("messages.0.content.0")
	if got := block.Get("type").String(); got != "redacted_thinking" {
		t.Fatalf("first content type = %q, want redacted_thinking. Output: %s", got, string(out))
	}
	if got := block.Get("data").String(); got != data {
		t.Fatalf("redacted_thinking data = %q, want %q", got, data)
	}
	if block.Get("signature").Exists() {
		t.Fatalf("redacted_thinking must not carry a signature. Output: %s", string(out))
	}
	if got := root.Get("messages.0.content.1.text").String(); got != "visible answer" {
		t.Fatalf("assistant text = %q, want visible answer. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_EmptyRedactedReasoningItemIsDropped(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + ClaudeResponsesRedactedThinkingPrefix + `",
				"summary":[]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"continue"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("messages.#").Int(); got != 1 {
		t.Fatalf("message count = %d, want only the user turn. Output: %s", got, string(out))
	}
	if got := root.Get("messages.0.role").String(); got != "user" {
		t.Fatalf("first message role = %q, want user. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_ReasoningContentTextRebuildsThinking(t *testing.T) {
	rawSignature, expectedSignature := testClaudeResponsesThinkingSignature(t)
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + rawSignature + `",
				"summary":[],
				"content":[{"type":"reasoning_text","text":"restored from content"}]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"continue"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	thinking := root.Get("messages.0.content.0")
	if got := thinking.Get("thinking").String(); got != "restored from content" {
		t.Fatalf("thinking text = %q, want restored from content. Output: %s", got, string(out))
	}
	if got := thinking.Get("signature").String(); got != expectedSignature {
		t.Fatalf("thinking signature = %q, want %q", got, expectedSignature)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SummarySetsThinkingDisplay(t *testing.T) {
	tests := []struct {
		name    string
		summary string
		want    string
	}{
		{name: "auto", summary: `"summary":"auto"`, want: "summarized"},
		{name: "concise", summary: `"summary":"concise"`, want: "summarized"},
		{name: "none", summary: `"summary":"none"`, want: "omitted"},
		{name: "absent", summary: "", want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reasoning := `"effort":"high"`
			if test.summary != "" {
				reasoning += "," + test.summary
			}
			raw := []byte(`{"model":"claude-opus-5-5","reasoning":{` + reasoning + `},"input":"hi"}`)
			out, _ := ConvertOpenAIResponsesRequestToClaude("claude-opus-5-5", raw, false)
			if got := ojson.GetBytesNoCopy(out, "thinking.display").String(); got != test.want {
				t.Fatalf("thinking.display = %q, want %q", got, test.want)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SummaryWinsOverDuplicatedReasoningContent(t *testing.T) {
	rawSignature, _ := testClaudeResponsesThinkingSignature(t)
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + rawSignature + `",
				"summary":[{"type":"summary_text","text":"chain of thought"}],
				"content":[{"type":"reasoning_text","text":"chain of thought"}]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"continue"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if got := util.ParseGJSONBytesNoCopy(out).Get("messages.0.content.0.thinking").String(); got != "chain of thought" {
		t.Fatalf("thinking text = %q, want the summary text exactly once. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DropsIncompatibleReasoningSignature(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + testGPTResponsesReasoningSignature() + `",
				"summary":[{"type":"summary_text","text":"must not become Claude thinking"}]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"continue"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)

	if ojson.GetBytesNoCopy(out, "messages.0.content.0.type").String() == "thinking" {
		t.Fatalf("GPT encrypted_content should not become Claude thinking. Output: %s", string(out))
	}
	if ojson.GetBytesNoCopy(out, "messages.0.content.0.signature").Exists() {
		t.Fatalf("incompatible signature should not be forwarded. Output: %s", string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.0.role").String(); got != "user" {
		t.Fatalf("first message role = %q, want user. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_GroupsAssistantAndToolResultTurns(t *testing.T) {
	rawSignature, expectedSignature := testClaudeResponsesThinkingSignature(t)
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"reasoning",
				"encrypted_content":"` + rawSignature + `",
				"summary":[{"type":"summary_text","text":"internal reasoning"}]
			},
			{
				"type":"message",
				"role":"assistant",
				"content":[{"type":"output_text","text":"visible answer"}]
			},
			{
				"type":"function_call",
				"call_id":"call_first",
				"name":"read_file",
				"arguments":"{\"path\":\"first\"}"
			},
			{
				"type":"function_call",
				"call_id":"call_second",
				"name":"read_file",
				"arguments":"{\"path\":\"second\"}"
			},
			{
				"type":"function_call_output",
				"call_id":"call_first",
				"output":"first result"
			},
			{
				"type":"function_call_output",
				"call_id":"call_second",
				"output":"second result"
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)
	if got := root.Get("messages.#").Int(); got != 2 {
		t.Fatalf("message count = %d, want 2. Output: %s", got, string(out))
	}

	assistant := root.Get("messages.0")
	if got := assistant.Get("role").String(); got != "assistant" {
		t.Fatalf("first message role = %q, want assistant. Output: %s", got, string(out))
	}
	wantAssistantTypes := []string{"thinking", "text", "tool_use", "tool_use"}
	assistantContent := assistant.Get("content").Array()
	if len(assistantContent) != len(wantAssistantTypes) {
		t.Fatalf("assistant content count = %d, want %d. Output: %s", len(assistantContent), len(wantAssistantTypes), string(out))
	}
	for i, wantType := range wantAssistantTypes {
		if got := assistantContent[i].Get("type").String(); got != wantType {
			t.Fatalf("assistant content[%d].type = %q, want %q. Output: %s", i, got, wantType, string(out))
		}
	}
	if got := assistantContent[0].Get("signature").String(); got != expectedSignature {
		t.Fatalf("thinking signature = %q, want %q", got, expectedSignature)
	}
	if got := assistantContent[2].Get("id").String(); got != "call_first" {
		t.Fatalf("first tool_use id = %q, want call_first", got)
	}
	if got := assistantContent[3].Get("id").String(); got != "call_second" {
		t.Fatalf("second tool_use id = %q, want call_second", got)
	}

	user := root.Get("messages.1")
	if got := user.Get("role").String(); got != "user" {
		t.Fatalf("second message role = %q, want user. Output: %s", got, string(out))
	}
	userContent := user.Get("content").Array()
	if len(userContent) != 2 {
		t.Fatalf("user content count = %d, want 2. Output: %s", len(userContent), string(out))
	}
	for i, wantID := range []string{"call_first", "call_second"} {
		if got := userContent[i].Get("type").String(); got != "tool_result" {
			t.Fatalf("user content[%d].type = %q, want tool_result. Output: %s", i, got, string(out))
		}
		if got := userContent[i].Get("tool_use_id").String(); got != wantID {
			t.Fatalf("user content[%d].tool_use_id = %q, want %q", i, got, wantID)
		}
	}
}

func TestConvertOpenAIResponsesRequestToClaude_MergesConsecutiveUserMessagesAndPreservesCacheControl(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"message",
				"role":"user",
				"cache_control":{"type":"ephemeral"},
				"content":[{"type":"input_text","text":"first"}]
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"second"}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)
	if got := root.Get("messages.#").Int(); got != 1 {
		t.Fatalf("message count = %d, want 1. Output: %s", got, string(out))
	}
	content := root.Get("messages.0.content").Array()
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
	if content[1].Get("cache_control").Exists() {
		t.Fatalf("content[1] should not have cache_control. Output: %s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DoesNotMergeAcrossRoleChanges(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first assistant"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"user reply"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"second assistant"}]}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)
	messages := root.Get("messages").Array()
	if len(messages) != 3 {
		t.Fatalf("message count = %d, want 3. Output: %s", len(messages), string(out))
	}
	for i, wantRole := range []string{"assistant", "user", "assistant"} {
		if got := messages[i].Get("role").String(); got != wantRole {
			t.Fatalf("messages[%d].role = %q, want %q", i, got, wantRole)
		}
	}
}

func TestConvertOpenAIResponsesRequestToClaude_EmptyStringContentDoesNotBreakAssistantTurn(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"message","role":"assistant","content":"first assistant"},
			{"type":"message","role":"user","content":""},
			{"type":"message","role":"assistant","content":"second assistant"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)
	messages := root.Get("messages").Array()
	if len(messages) != 1 {
		t.Fatalf("message count = %d, want 1. Output: %s", len(messages), string(out))
	}
	if got := messages[0].Get("role").String(); got != "assistant" {
		t.Fatalf("message role = %q, want assistant. Output: %s", got, string(out))
	}
	content := messages[0].Get("content").Array()
	if len(content) != 2 {
		t.Fatalf("content count = %d, want 2. Output: %s", len(content), string(out))
	}
	for i, wantText := range []string{"first assistant", "second assistant"} {
		if got := content[i].Get("type").String(); got != "text" {
			t.Fatalf("content[%d].type = %q, want text. Output: %s", i, got, string(out))
		}
		if got := content[i].Get("text").String(); got != wantText {
			t.Fatalf("content[%d].text = %q, want %q. Output: %s", i, got, wantText, string(out))
		}
	}
}

func TestConvertOpenAIResponsesRequestToClaude_FunctionCallOutputPreservesInputImage(t *testing.T) {
	const imageB64 = "iVBORw0KGgo="
	dataURL := "data:image/png;base64," + imageB64
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"function_call",
				"call_id":"call_view_image_1",
				"name":"view_image",
				"arguments":"{}"
			},
			{
				"type":"function_call_output",
				"call_id":"call_view_image_1",
				"output":[
					{
						"type":"input_image",
						"image_url":"` + dataURL + `",
						"detail":"high"
					}
				]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	toolResult := root.Get("messages.1.content.0")
	if got := toolResult.Get("type").String(); got != "tool_result" {
		t.Fatalf("tool_result type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := toolResult.Get("content.0.type").String(); got != "image" {
		t.Fatalf("tool_result content block type = %q, want image. Output: %s", got, string(out))
	}
	if got := toolResult.Get("content.0.source.media_type").String(); got != "image/png" {
		t.Fatalf("image media_type = %q, want image/png. Output: %s", got, string(out))
	}
	if got := toolResult.Get("content.0.source.data").String(); got != imageB64 {
		t.Fatalf("image data = %q, want raw base64 without data URL prefix", got)
	}
	if strings.Contains(toolResult.Get("content").Raw, "data:image") {
		t.Fatalf("tool_result content must not embed data URL as text. Output: %s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_StandaloneToolOutputBecomesUserText(t *testing.T) {
	// Codex create_thread seeds a new thread with a function_call_output whose
	// call_id never appears as a function_call in the same input. Claude
	// rejects tool_result blocks without a matching tool_use, so it must
	// degrade to text.
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"function_call_output",
				"call_id":"toolu_1789312108939888000_16",
				"output":"<codex_delegation>Launched from another task.</codex_delegation>"
			},
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"Reply with PROBE_OK."}]
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	root.Get("messages").ForEach(func(_, msg ojson.Result) bool {
		msg.Get("content").ForEach(func(_, block ojson.Result) bool {
			if block.Get("type").String() == "tool_result" {
				t.Fatalf("unexpected tool_result for standalone output. Output: %s", string(out))
			}
			return true
		})
		return true
	})
	if got := root.Get("messages.0.role").String(); got != "user" {
		t.Fatalf("messages.0.role = %q, want user. Output: %s", got, string(out))
	}
	if got := root.Get("messages.0.content.0.type").String(); got != "text" {
		t.Fatalf("messages.0.content.0.type = %q, want text. Output: %s", got, string(out))
	}
	if got := root.Get("messages.0.content.0.text").String(); got != "<codex_delegation>Launched from another task.</codex_delegation>" {
		t.Fatalf("messages.0.content.0.text = %q. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SynthesizesResultForDanglingToolUse(t *testing.T) {
	// A session that died mid-tool leaves a function_call with no output.
	// Anthropic requires a tool_result at the start of the next user message,
	// so one is synthesized.
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run the tests."}]},
			{"type":"function_call","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"npm test\"}"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Session was restarted; carry on."}]}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("messages.#").Int(); got != 3 {
		t.Fatalf("message count = %d, want 3. Output: %s", got, string(out))
	}
	if got := root.Get("messages.1.content.0.type").String(); got != "tool_use" {
		t.Fatalf("messages.1.content.0.type = %q, want tool_use. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.content.0.type").String(); got != "tool_result" {
		t.Fatalf("messages.2.content.0.type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.content.0.tool_use_id").String(); got != "call_1" {
		t.Fatalf("synthesized tool_use_id = %q, want call_1. Output: %s", got, string(out))
	}
	if !root.Get("messages.2.content.0.is_error").Bool() {
		t.Fatalf("synthesized tool_result should be is_error. Output: %s", string(out))
	}
	if got := root.Get("messages.2.content.1.text").String(); got != "Session was restarted; carry on." {
		t.Fatalf("messages.2.content.1.text = %q, want 'Session was restarted; carry on.'. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SynthesizesResultForTrailingToolUse(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run ls."}]},
			{"type":"function_call","call_id":"call_tail","name":"exec","arguments":"{}"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("messages.#").Int(); got != 3 {
		t.Fatalf("message count = %d, want 3. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.role").String(); got != "user" {
		t.Fatalf("messages.2.role = %q, want user. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.content.0.type").String(); got != "tool_result" {
		t.Fatalf("messages.2.content.0.type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.content.0.tool_use_id").String(); got != "call_tail" {
		t.Fatalf("messages.2.content.0.tool_use_id = %q, want call_tail. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_MovesToolResultsAheadOfInjectedText(t *testing.T) {
	// A heartbeat seed can land between a tool call and its output. Anthropic
	// requires tool_result blocks to lead the user message.
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run ls."}]},
			{"type":"function_call","call_id":"call_hb","name":"exec","arguments":"{}"},
			{"type":"function_call_output","id":"fco_seed","name":"automation_update","namespace":"codex_app","output":"<heartbeat>tick</heartbeat>"},
			{"type":"function_call_output","call_id":"call_hb","output":"a.txt"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue."}]}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("messages.#").Int(); got != 3 {
		t.Fatalf("message count = %d, want 3. Output: %s", got, string(out))
	}
	blocks := root.Get("messages.2.content").Array()
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks in messages.2, got %d. Output: %s", len(blocks), string(out))
	}
	if got := blocks[0].Get("type").String(); got != "tool_result" || blocks[0].Get("tool_use_id").String() != "call_hb" {
		t.Fatalf("blocks[0] = %s, want tool_result for call_hb. Output: %s", blocks[0].Raw, string(out))
	}
	if got := blocks[0].Get("content").String(); got != "a.txt" {
		t.Fatalf("blocks[0].content = %q, want a.txt", got)
	}
	if got := blocks[1].Get("text").String(); got != "<heartbeat>tick</heartbeat>" {
		t.Fatalf("blocks[1].text = %q, want heartbeat text. Output: %s", got, string(out))
	}
	if got := blocks[2].Get("text").String(); got != "Continue." {
		t.Fatalf("blocks[2].text = %q, want Continue. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SynthesizesResultForTrailingToolUseOnPrefillRejectingModel(t *testing.T) {
	// Models that reject assistant prefill (fable/opus-5/sonnet-4-6) used to
	// drop the trailing tool_use before repair could answer it, losing the
	// call history entirely. The synthesized tool_result must survive instead.
	raw := []byte(`{
		"model":"claude-fable-5-1",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run ls."}]},
			{"type":"function_call","call_id":"call_tail","name":"exec","arguments":"{}"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-fable-5-1", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("messages.#").Int(); got != 3 {
		t.Fatalf("message count = %d, want 3. Output: %s", got, string(out))
	}
	if got := root.Get("messages.1.content.0.type").String(); got != "tool_use" {
		t.Fatalf("messages.1.content.0.type = %q, want tool_use. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.role").String(); got != "user" {
		t.Fatalf("messages.2.role = %q, want user. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.content.0.type").String(); got != "tool_result" {
		t.Fatalf("messages.2.content.0.type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.content.0.tool_use_id").String(); got != "call_tail" {
		t.Fatalf("messages.2.content.0.tool_use_id = %q, want call_tail. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_LateOrphanToolResultFoldsToText(t *testing.T) {
	// An output can pass the emittedToolUses gate but still land after an
	// intervening assistant message, where its tool_result no longer answers
	// the immediately preceding tool_use. The repair must fold it into text
	// and synthesize the missing answer for the real dangling call.
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run ls."}]},
			{"type":"function_call","call_id":"call_a","name":"exec","arguments":"{}"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"wait"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"interlude"}]},
			{"type":"function_call_output","call_id":"call_a","output":"a.txt"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	// messages: user | assistant(tool_use call_a) | user | assistant(text) | user
	if got := root.Get("messages.#").Int(); got != 5 {
		t.Fatalf("message count = %d, want 5. Output: %s", got, string(out))
	}
	// The user message right after the dangling tool_use must lead with a
	// synthesized error tool_result for call_a.
	if got := root.Get("messages.2.content.0.type").String(); got != "tool_result" {
		t.Fatalf("messages.2.content.0.type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := root.Get("messages.2.content.0.tool_use_id").String(); got != "call_a" {
		t.Fatalf("messages.2.content.0.tool_use_id = %q, want call_a. Output: %s", got, string(out))
	}
	if !root.Get("messages.2.content.0.is_error").Bool() {
		t.Fatalf("synthesized tool_result should be is_error. Output: %s", string(out))
	}
	// The late real output must not remain a tool_result after the interlude
	// assistant message; it folds into plain text.
	last := root.Get("messages.4")
	if got := last.Get("role").String(); got != "user" {
		t.Fatalf("messages.4.role = %q, want user. Output: %s", got, string(out))
	}
	last.Get("content").ForEach(func(_, block ojson.Result) bool {
		if block.Get("type").String() == "tool_result" {
			t.Fatalf("late output must not remain a tool_result. Output: %s", string(out))
		}
		return true
	})
	if got := last.Get("content.0.text").String(); got != "a.txt" {
		t.Fatalf("messages.4.content.0.text = %q, want a.txt. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_EmptyStandaloneToolOutputKeepsMarker(t *testing.T) {
	// A standalone output with empty content must still produce a non-empty
	// user message; Anthropic rejects empty content arrays too. Both the
	// string form and the structured array form with an empty text part
	// collapse to the marker text.
	for _, output := range []string{`""`, `[{"type":"input_text","text":""}]`} {
		raw := []byte(`{
			"model":"claude-test",
			"input":[
				{"type":"function_call_output","call_id":"orphan","output":` + output + `}
			]
		}`)

		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
		root := util.ParseGJSONBytesNoCopy(out)

		if got := root.Get("messages.#").Int(); got != 1 {
			t.Fatalf("message count = %d, want 1 for output %s. Output: %s", got, output, string(out))
		}
		content := root.Get("messages.0.content")
		if content.IsArray() {
			if len(content.Array()) == 0 {
				t.Fatalf("empty content array in messages.0 for output %s. Output: %s", output, string(out))
			}
			if got := content.Get("0.type").String(); got != "text" {
				t.Fatalf("messages.0.content.0.type = %q, want text for output %s. Output: %s", got, output, string(out))
			}
			if got := content.Get("0.text").String(); strings.TrimSpace(got) == "" {
				t.Fatalf("empty text block in messages.0 for output %s. Output: %s", output, string(out))
			}
			continue
		}
		if got := content.String(); strings.TrimSpace(got) == "" {
			t.Fatalf("empty string content in messages.0 for output %s. Output: %s", output, string(out))
		}
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SanitizedIDCollisionKeepsOrphanAsText(t *testing.T) {
	// "call.custom:1" and "call_custom_1" sanitize to the same Claude id, but
	// they are distinct calls. The unpaired raw id must degrade to text while
	// the real pairing stays a tool_result.
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run."}]},
			{"type":"function_call","call_id":"call.custom:1","name":"exec","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_custom_1","output":"unrelated context"},
			{"type":"function_call_output","call_id":"call.custom:1","output":"real result"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	blocks := root.Get("messages.2.content").Array()
	if len(blocks) != 2 {
		t.Fatalf("expected 2 blocks in messages.2, got %d. Output: %s", len(blocks), string(out))
	}
	if got := blocks[0].Get("type").String(); got != "tool_result" {
		t.Fatalf("blocks[0].type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := blocks[0].Get("content").String(); got != "real result" {
		t.Fatalf("blocks[0].content = %q, want 'real result'. Output: %s", got, string(out))
	}
	if got := blocks[1].Get("type").String(); got != "text" {
		t.Fatalf("blocks[1].type = %q, want text. Output: %s", got, string(out))
	}
	if got := blocks[1].Get("text").String(); got != "unrelated context" {
		t.Fatalf("blocks[1].text = %q, want 'unrelated context'. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_EmptyLateOrphanToolResultKeepsNonEmptyUserMessage(t *testing.T) {
	// An empty late orphan output folds to nothing; the user message must
	// still carry a marker instead of degenerating to content:[] which
	// Anthropic also rejects.
	raw := []byte(`{
		"model":"claude-fable-5-1",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run the tool."}]},
			{"type":"function_call","call_id":"call_a","name":"exec","arguments":"{}"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Wait."}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Interlude."}]},
			{"type":"function_call_output","call_id":"call_a","output":""}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-fable-5-1", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	root.Get("messages").ForEach(func(_, msg ojson.Result) bool {
		content := msg.Get("content")
		if content.IsArray() && len(content.Array()) == 0 {
			t.Fatalf("empty content array in message. Output: %s", string(out))
		}
		content.ForEach(func(_, block ojson.Result) bool {
			if block.Get("type").String() == "tool_result" && block.Get("tool_use_id").String() == "call_a" && !block.Get("is_error").Bool() {
				t.Fatalf("late empty orphan must not remain a tool_result. Output: %s", string(out))
			}
			return true
		})
		return true
	})
	last := root.Get("messages.4")
	if got := last.Get("role").String(); got != "user" {
		t.Fatalf("messages.4.role = %q, want user. Output: %s", got, string(out))
	}
	if got := last.Get("content.0.text").String(); got != "Tool result was empty." {
		t.Fatalf("messages.4.content.0.text = %q, want marker text. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_LateOrphanToolResultArrayOfEmptyTextKeepsMarker(t *testing.T) {
	// A late orphan result whose content is an array of empty text blocks
	// must not emit empty text blocks; the whole result folds to the marker.
	raw := []byte(`{
		"model":"claude-fable-5-1",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Run."}]},
			{"type":"function_call","call_id":"a","name":"exec","arguments":"{}"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Wait."}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Interlude."}]},
			{"type":"function_call_output","call_id":"a","output":[{"type":"input_text","text":""},{"type":"input_text","text":""}]}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-fable-5-1", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	root.Get("messages").ForEach(func(_, msg ojson.Result) bool {
		msg.Get("content").ForEach(func(_, block ojson.Result) bool {
			if block.Get("type").String() == "text" && strings.TrimSpace(block.Get("text").String()) == "" {
				t.Fatalf("empty text block emitted. Output: %s", string(out))
			}
			if block.Get("type").String() == "tool_result" && block.Get("tool_use_id").String() == "a" && !block.Get("is_error").Bool() {
				t.Fatalf("late orphan must not remain a tool_result. Output: %s", string(out))
			}
			return true
		})
		return true
	})
	last := root.Get("messages.4")
	if got := last.Get("content.0.text").String(); got != "Tool result was empty." {
		t.Fatalf("messages.4.content.0.text = %q, want marker text. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_StandaloneToolOutputDropsEmptyTextInMixedArray(t *testing.T) {
	// A standalone output whose array mixes an empty text part with a real
	// one must not carry the empty block into the user message.
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"function_call_output","call_id":"orphan","output":[{"type":"input_text","text":""},{"type":"input_text","text":"context"}]}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	root.Get("messages").ForEach(func(_, msg ojson.Result) bool {
		msg.Get("content").ForEach(func(_, block ojson.Result) bool {
			if block.Get("type").String() == "text" && strings.TrimSpace(block.Get("text").String()) == "" {
				t.Fatalf("empty text block emitted. Output: %s", string(out))
			}
			if block.Get("type").String() == "tool_result" {
				t.Fatalf("standalone output must not remain a tool_result. Output: %s", string(out))
			}
			return true
		})
		return true
	})
	if got := root.Get("messages.0.content").String(); got != "context" {
		t.Fatalf("messages.0.content = %q, want 'context'. Output: %s", got, string(out))
	}
}

func TestClaudeMessageInvariantProblems(t *testing.T) {
	msg := func(raw string) []byte { return []byte(raw) }
	clean := [][]byte{
		msg(`{"role":"user","content":"hi"}`),
		msg(`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"exec","input":{}}]}`),
		msg(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"go on"}]}`),
	}
	if got := claudeMessageInvariantProblems(clean); len(got) != 0 {
		t.Fatalf("clean history reported problems: %v", got)
	}
	broken := [][]byte{
		msg(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t0","content":"orphan"}]}`),
		msg(`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"exec","input":{}}]}`),
		msg(`{"role":"user","content":[{"type":"text","text":"x"},{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}`),
	}
	got := claudeMessageInvariantProblems(broken)
	want := []string{"tool_result t0 has no tool_use", "tool_result after non-tool_result block", "tool_use t1 has no tool_result", "tool_result t2 has no tool_use"}
	for _, fragment := range want {
		found := false
		for _, problem := range got {
			if strings.Contains(problem, fragment) {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected a problem containing %q, got %v", fragment, got)
		}
	}
	firstNotUser := [][]byte{
		msg(`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"exec","input":{}}]}`),
	}
	got = claudeMessageInvariantProblems(firstNotUser)
	if len(got) == 0 || !strings.Contains(got[0], "first message is not user") {
		t.Fatalf("expected first-message problem, got %v", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_KeepsToolUseAdjacentToToolResult(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"function_call",
				"call_id":"call_00_awGuheXs4aRbtedNK8LE3743",
				"name":"js",
				"arguments":"{\"code\":\"nodeRepl.write('ok')\",\"title\":\"List Obsidian vault contents\"}"
			},
			{
				"type":"message",
				"role":"assistant",
				"content":[{"type":"output_text","text":"I'll check your Obsidian vault for articles."}]
			},
			{
				"type":"function_call_output",
				"call_id":"call_00_awGuheXs4aRbtedNK8LE3743",
				"output":"Wall time: 0.1963 seconds\nOutput:\n[{\"type\":\"text\",\"text\":\"\"}]"
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("messages.#").Int(); got != 2 {
		t.Fatalf("message count = %d, want 2. Output: %s", got, string(out))
	}
	if got := root.Get("messages.0.role").String(); got != "assistant" {
		t.Fatalf("first message role = %q, want assistant. Output: %s", got, string(out))
	}
	if got := root.Get("messages.0.content.0.text").String(); got != "I'll check your Obsidian vault for articles." {
		t.Fatalf("first assistant block text = %q. Output: %s", got, string(out))
	}
	if got := root.Get("messages.0.content.1.type").String(); got != "tool_use" {
		t.Fatalf("second assistant block type = %q, want tool_use. Output: %s", got, string(out))
	}
	if got := root.Get("messages.0.content.1.id").String(); got != "call_00_awGuheXs4aRbtedNK8LE3743" {
		t.Fatalf("tool_use id = %q, want call_00_awGuheXs4aRbtedNK8LE3743. Output: %s", got, string(out))
	}
	if got := root.Get("messages.1.content.0.type").String(); got != "tool_result" {
		t.Fatalf("user block type = %q, want tool_result. Output: %s", got, string(out))
	}
	if got := root.Get("messages.1.content.0.tool_use_id").String(); got != "call_00_awGuheXs4aRbtedNK8LE3743" {
		t.Fatalf("tool_result id = %q, want call_00_awGuheXs4aRbtedNK8LE3743. Output: %s", got, string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_KeepsApplyPatchCustomTool(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],
		"tools":[
			{
				"type":"custom",
				"name":"apply_patch",
				"description":"Use the apply_patch tool to edit files.",
				"format":{"type":"grammar","syntax":"lark","definition":"start: patch"}
			},
			{
				"type":"function",
				"name":"exec_command",
				"description":"Runs a command.",
				"parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("tools.#").Int(); got != 2 {
		t.Fatalf("tools count = %d, want 2. Output: %s", got, out)
	}
	tool := root.Get(`tools.#(name=="apply_patch")`)
	for _, instruction := range []string{"*** Begin Patch", "*** End Patch", "*** Add File:", "*** Delete File:", "*** Update File:", "*** Move to:", "*** End of File", "@@", "start: patch", "JSON object"} {
		if !strings.Contains(tool.Get("description").String(), instruction) {
			t.Errorf("missing patch instruction %q", instruction)
		}
	}
	if tool.Get("input_schema.additionalProperties").Bool() || !tool.Get("input_schema.additionalProperties").Exists() || tool.Get("input_schema.required.0").String() != "input" {
		t.Fatalf("patch schema is not strict: %s", tool.Raw)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_NormalizesRootToolSchemaUnion(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],
		"tools":[{
			"type":"function",
			"name":"lookup",
			"parameters":{
				"type":"object",
				"properties":{"query":{"type":"string"},"id":{"type":"string"}},
				"oneOf":[{"required":["query"]},{"required":["id"]}]
			}
		}]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	schema := ojson.GetBytesNoCopy(out, "tools.0.input_schema")

	if got := schema.Get("type").String(); got != "object" {
		t.Fatalf("input_schema.type = %q, want object. Output: %s", got, string(out))
	}
	if schema.Get("oneOf").Exists() {
		t.Fatalf("input_schema should not contain root oneOf. Output: %s", string(out))
	}
	if !schema.Get("properties.query").Exists() || !schema.Get("properties.id").Exists() {
		t.Fatalf("input_schema should preserve query and id properties. Output: %s", string(out))
	}
	if schema.Get("required").Exists() {
		t.Fatalf("input_schema should not merge alternative required fields. Output: %s", string(out))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_MergesAdditionalToolsAndPrefersTopLevel(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"tools":[
			{
				"type":"function",
				"name":"exec",
				"description":"top-level exec",
				"parameters":{"type":"object","properties":{"command":{"type":"string"}}}
			},
			{
				"type":"namespace",
				"name":"collaboration",
				"tools":[{"type":"function","name":"spawn","description":"top-level spawn","parameters":{"type":"object","properties":{}}}]
			}
		],
		"input":[
			{
				"type":"additional_tools",
				"role":"developer",
				"tools":[
					{"type":"custom","name":"exec","description":"additional exec"},
					{"type":"function","name":"wait","parameters":{"type":"object","properties":{}}},
					{"type":"namespace","name":"collaboration","tools":[
						{"type":"function","name":"spawn","parameters":{"type":"object","properties":{}}},
						{"type":"custom","name":"send","description":"send a message"}
					]}
				]
			},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}
		]
	}`)

	body1, errConvert1 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert1 != nil {
		t.Fatal(errConvert1)
	}
	root := util.ParseGJSONBytesNoCopy(body1)
	if got := root.Get("tools.#").Int(); got != 4 {
		t.Fatalf("tools count = %d, want 4; output=%s", got, root.Raw)
	}
	if got := root.Get(`tools.#(name=="exec").description`).String(); got != "top-level exec" {
		t.Fatalf("exec description = %q, want top-level exec", got)
	}
	if got := root.Get(`tools.#(name=="wait").name`).String(); got != "wait" {
		t.Fatalf("additional function name = %q, want wait", got)
	}
	if got := root.Get(`tools.#(name=="collaboration__spawn").name`).String(); got != "collaboration__spawn" {
		t.Fatalf("namespace function name = %q, want collaboration__spawn", got)
	}
	custom := root.Get(`tools.#(name=="collaboration__send")`)
	if !custom.Exists() {
		t.Fatal("missing namespace custom tool")
	}
	if got := custom.Get("input_schema.properties.input.type").String(); got != "string" {
		t.Fatalf("custom input schema type = %q, want string", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DeduplicatesExpandedToolNames(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"tools":[{"type":"function","name":"collaboration__send","description":"top-level send","parameters":{"type":"object","properties":{}}}],
		"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"collaboration","tools":[
			{"type":"function","name":"send","description":"additional send","parameters":{"type":"object","properties":{}}},
			{"type":"function","name":"other","parameters":{"type":"object","properties":{}}}
		]}]}]
	}`)

	body2, errConvert2 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert2 != nil {
		t.Fatal(errConvert2)
	}
	root := util.ParseGJSONBytesNoCopy(body2)
	if got := root.Get("tools.#").Int(); got != 2 {
		t.Fatalf("tools count = %d, want 2; output=%s", got, root.Raw)
	}
	if got := root.Get(`tools.#(name=="collaboration__send").description`).String(); got != "top-level send" {
		t.Fatalf("duplicate final name description = %q, want top-level send", got)
	}
	if !root.Get(`tools.#(name=="collaboration__other")`).Exists() {
		t.Fatal("unique namespace child was dropped")
	}
	customNames := responsesCustomToolNames(raw)
	if _, ok := customNames["collaboration__send"]; ok {
		t.Fatal("final-name collision should keep the top-level function type")
	}
	name, namespace := splitResponsesQualifiedFunctionCallFromRequest(raw, "collaboration__send", true)
	if name != "collaboration__send" || namespace != "" {
		t.Fatalf("final-name collision namespace = (%q, %q), want (collaboration__send, empty)", name, namespace)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DirectToolWinsOverEarlierNamespaceCollision(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"tools":[
			{"type":"namespace","name":"n","tools":[{"type":"function","name":"x","parameters":{"type":"object","properties":{}}}]},
			{"type":"custom","name":"n__x"}
		],
		"tool_choice":{"type":"custom","name":"n__x"}
	}`)

	body3, errConvert3 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert3 != nil {
		t.Fatal(errConvert3)
	}
	root := util.ParseGJSONBytesNoCopy(body3)
	if got := root.Get("tools.#").Int(); got != 1 {
		t.Fatalf("tools count = %d, want 1; output=%s", got, root.Raw)
	}
	if got := root.Get("tools.0.name").String(); got != "n__x" {
		t.Fatalf("winning tool name = %q, want n__x", got)
	}
	if got := root.Get("tools.0.input_schema.properties.input.type").String(); got != "string" {
		t.Fatalf("winning tool schema type = %q, want string for custom tool", got)
	}
	if got := root.Get("tool_choice.name").String(); got != "n__x" {
		t.Fatalf("tool_choice.name = %q, want n__x; output=%s", got, root.Raw)
	}
	if _, ok := responsesCustomToolNames(raw)["n__x"]; !ok {
		t.Fatal("winning direct custom tool was not classified as custom")
	}
}

func TestConvertOpenAIResponsesRequestToClaude_PrefersDirectToolAcrossAdditionalSources(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"additional_tools","tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"x","description":"namespace x","parameters":{"type":"object","properties":{}}}]}]},
			{"type":"additional_tools","tools":[{"type":"custom","name":"n__x","description":"direct x"}]}
		]
	}`)

	body4, errConvert4 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert4 != nil {
		t.Fatal(errConvert4)
	}
	root := util.ParseGJSONBytesNoCopy(body4)
	if got := root.Get("tools.#").Int(); got != 1 {
		t.Fatalf("tools count = %d, want 1; output=%s", got, root.Raw)
	}
	tool := root.Get("tools.0")
	if got := tool.Get("name").String(); got != "n__x" {
		t.Fatalf("winning tool name = %q, want n__x", got)
	}
	if got := tool.Get("description").String(); got != "direct x" {
		t.Fatalf("winning tool description = %q, want direct x", got)
	}
	if got := tool.Get("input_schema.properties.input.type").String(); got != "string" {
		t.Fatalf("winning tool schema type = %q, want string for custom tool", got)
	}
	if _, ok := responsesCustomToolNames(raw)["n__x"]; !ok {
		t.Fatal("direct custom tool should win classification across additional sources")
	}
}

func TestConvertOpenAIResponsesRequestToClaude_PreservesToolDeclarationOrder(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"tools":[
			{"type":"function","name":"first","parameters":{"type":"object","properties":{}}},
			{"type":"namespace","name":"n","tools":[{"type":"function","name":"middle","parameters":{"type":"object","properties":{}}}]},
			{"type":"function","name":"last","parameters":{"type":"object","properties":{}}}
		]
	}`)

	body5, errConvert5 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert5 != nil {
		t.Fatal(errConvert5)
	}
	root := util.ParseGJSONBytesNoCopy(body5)
	want := []string{"first", "n__middle", "last"}
	got := root.Get("tools.#.name").Array()
	if len(got) != len(want) {
		t.Fatalf("tools count = %d, want %d; output=%s", len(got), len(want), root.Raw)
	}
	for i, wantName := range want {
		if got[i].String() != wantName {
			t.Errorf("tools[%d].name = %q, want %q", i, got[i].String(), wantName)
		}
	}
}

func TestConvertOpenAIResponsesRequestToClaude_ReplaysCustomToolCallHistory(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"custom_tool_call","call_id":"call.custom:1","name":"exec","input":"pwd"},
			{"type":"custom_tool_call_output","call_id":"call.custom:1","output":"/workspace"}
		]
	}`)

	body6, errConvert6 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert6 != nil {
		t.Fatal(errConvert6)
	}
	root := util.ParseGJSONBytesNoCopy(body6)
	toolUse := root.Get("messages.0.content.0")
	if got := toolUse.Get("type").String(); got != "tool_use" {
		t.Fatalf("tool use type = %q, want tool_use; output=%s", got, root.Raw)
	}
	if got := toolUse.Get("id").String(); got != "call_custom_1" {
		t.Fatalf("tool use id = %q, want call_custom_1", got)
	}
	if got := toolUse.Get("input.input").String(); got != "pwd" {
		t.Fatalf("custom tool input = %q, want pwd", got)
	}
	toolResult := root.Get("messages.1.content.0")
	if got := toolResult.Get("type").String(); got != "tool_result" {
		t.Fatalf("tool result type = %q, want tool_result", got)
	}
	if got := toolResult.Get("tool_use_id").String(); got != "call_custom_1" {
		t.Fatalf("tool result id = %q, want call_custom_1", got)
	}
	if got := toolResult.Get("content").String(); got != "/workspace" {
		t.Fatalf("tool result content = %q, want /workspace", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_ReplaysNamespacedFunctionCallHistory(t *testing.T) {
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{"type":"additional_tools","tools":[{"type":"namespace","name":"mcp__node_repl","tools":[{"type":"function","name":"js","parameters":{"type":"object","properties":{}}}]}]},
			{"type":"function_call","call_id":"call.namespace","name":"js","namespace":"mcp__node_repl","arguments":"{\"code\":\"pwd\"}"},
			{"type":"function_call_output","call_id":"call.namespace","output":"ok"}
		]
	}`)

	body7, errConvert7 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert7 != nil {
		t.Fatal(errConvert7)
	}
	root := util.ParseGJSONBytesNoCopy(body7)
	if !root.Get(`tools.#(name=="mcp__node_repl__js")`).Exists() {
		t.Fatal("missing qualified namespace tool declaration")
	}
	toolUse := root.Get("messages.0.content.0")
	if got := toolUse.Get("name").String(); got != "mcp__node_repl__js" {
		t.Fatalf("historical tool_use name = %q, want mcp__node_repl__js", got)
	}
	if got := root.Get("messages.1.content.0.tool_use_id").String(); got != "call_namespace" {
		t.Fatalf("historical tool_result id = %q, want call_namespace", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_MapsCustomAndNamespacedToolChoice(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		wantToolName string
	}{
		{
			name: "custom",
			raw: `{
				"model":"claude-test",
				"tools":[{"type":"custom","name":"exec"}],
				"tool_choice":{"type":"custom","name":"exec"}
			}`,
			wantToolName: "exec",
		},
		{
			name: "namespace",
			raw: `{
				"model":"claude-test",
				"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"mcp__node_repl","tools":[{"type":"function","name":"js"}]}]}],
				"tool_choice":{"type":"function","name":"js","namespace":"mcp__node_repl"}
			}`,
			wantToolName: "mcp__node_repl__js",
		},
		{
			name: "top-level-short-name-wins",
			raw: `{
				"model":"claude-test",
				"tools":[{"type":"function","name":"foo"}],
				"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"mcp__tools","tools":[{"type":"function","name":"foo"}]}]}],
				"tool_choice":{"type":"function","name":"foo"}
			}`,
			wantToolName: "foo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body8, errConvert8 := ConvertOpenAIResponsesRequestToClaude("claude-test", []byte(tt.raw), false)
			if errConvert8 != nil {
				t.Fatal(errConvert8)
			}
			root := util.ParseGJSONBytesNoCopy(body8)
			if got := root.Get("tool_choice.type").String(); got != "tool" {
				t.Fatalf("tool_choice.type = %q, want tool; output=%s", got, root.Raw)
			}
			if got := root.Get("tool_choice.name").String(); got != tt.wantToolName {
				t.Fatalf("tool_choice.name = %q, want %q", got, tt.wantToolName)
			}
		})
	}
}

func TestQualifyResponsesNamespaceToolNameAvoidsPrefixCollision(t *testing.T) {
	tests := []struct {
		namespace string
		child     string
		want      string
	}{
		{namespace: "collab", child: "collaboration", want: "collab__collaboration"},
		{namespace: "collab", child: "collab__send", want: "collab__send"},
		{namespace: "collab__", child: "send", want: "collab__send"},
		{namespace: "mcp__node_repl", child: "mcp__node_repl__js", want: "mcp__node_repl__js"},
	}

	for _, tt := range tests {
		got := qualifyResponsesNamespaceToolName(tt.namespace, tt.child)
		if got != tt.want {
			t.Errorf("qualifyResponsesNamespaceToolName(%q, %q) = %q, want %q", tt.namespace, tt.child, got, tt.want)
		}
	}

	raw := []byte(`{
		"tools":[{"type":"namespace","name":"collab","tools":[{"type":"function","name":"collaboration"}]}]
	}`)
	body9, errConvert9 := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if errConvert9 != nil {
		t.Fatal(errConvert9)
	}
	root := util.ParseGJSONBytesNoCopy(body9)
	if got := root.Get("tools.0.name").String(); got != "collab__collaboration" {
		t.Fatalf("qualified tool declaration = %q, want collab__collaboration", got)
	}
}

func TestSplitResponsesQualifiedFunctionCallFromAdditionalTools(t *testing.T) {
	raw := []byte(`{
		"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"mcp__node_repl","tools":[{"type":"function","name":"js"}]}]}]
	}`)

	name, namespace := splitResponsesQualifiedFunctionCallFromRequest(raw, "mcp__node_repl__js", true)
	if name != "js" {
		t.Fatalf("name = %q, want js", name)
	}
	if namespace != "mcp__node_repl" {
		t.Fatalf("namespace = %q, want mcp__node_repl", namespace)
	}
}

func testClaudeResponsesThinkingSignature(t *testing.T) (string, string) {
	t.Helper()
	return testClaudeResponsesThinkingSignatureForModel(t, "claude-sonnet-4-6")
}

func testClaudeResponsesThinkingSignatureForModel(t *testing.T, model string) (string, string) {
	t.Helper()
	channelBlock := []byte{}
	channelBlock = protowire.AppendTag(channelBlock, 1, protowire.VarintType)
	channelBlock = protowire.AppendVarint(channelBlock, 12)
	channelBlock = protowire.AppendTag(channelBlock, 2, protowire.VarintType)
	channelBlock = protowire.AppendVarint(channelBlock, 2)
	channelBlock = protowire.AppendTag(channelBlock, 6, protowire.BytesType)
	channelBlock = protowire.AppendString(channelBlock, model)

	container := []byte{}
	container = protowire.AppendTag(container, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, channelBlock)

	payload := []byte{}
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	payload = protowire.AppendTag(payload, 3, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 1)

	rawSignature := base64.StdEncoding.EncodeToString(payload)
	normalized, ok := sigcompat.CompatibleSignatureForProvider(sigcompat.SignatureProviderClaude, rawSignature)
	if !ok {
		t.Fatal("test Claude signature should be compatible")
	}
	return rawSignature, normalized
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

func TestConvertOpenAIResponsesRequestToClaude_PreservesContentPartCacheControl(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [
					{"type": "input_text", "text": "cached prefix", "cache_control": {"type": "ephemeral"}},
					{"type": "input_text", "text": "fresh question"}
				]
			}
		]
	}`

	result, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	resultJSON := util.ParseGJSONBytesNoCopy(result)

	content := resultJSON.Get("messages.0.content")
	if !content.IsArray() {
		t.Fatalf("expected content array when cache_control is present, got %s", result)
	}
	if got := content.Get("0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("content.0.cache_control.type = %q, want ephemeral. Output: %s", got, result)
	}
	if content.Get("1.cache_control").Exists() {
		t.Fatalf("content.1 should not have cache_control. Output: %s", result)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SystemLevelInputsBecomeSeparateSystemBlocks(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"instructions": "I1",
		"input": [
			{"type": "message", "role": "system", "content": [{"type": "input_text", "text": "S1"}]},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "U1"}]},
			{"type": "message", "role": "developer", "content": "D1"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "A1"}]},
			{"type": "message", "role": "system", "content": [{"type": "input_text", "text": "S2"}]}
		]
	}`

	result, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-5", []byte(inputJSON), false)
	root := util.ParseGJSONBytesNoCopy(result)

	system := root.Get("system").Array()
	if len(system) != 4 {
		t.Fatalf("system blocks = %d, want 4. system: %s", len(system), root.Get("system").Raw)
	}
	for idx, want := range []string{"I1", "S1", "D1", "S2"} {
		if got := system[idx].Get("type").String(); got != "text" {
			t.Fatalf("system[%d].type = %q, want text", idx, got)
		}
		if got := system[idx].Get("text").String(); got != want {
			t.Fatalf("system[%d].text = %q, want %q", idx, got, want)
		}
	}

	messages := root.Get("messages").Array()
	if len(messages) != 2 {
		t.Fatalf("messages = %d, want 2. messages: %s", len(messages), root.Get("messages").Raw)
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("messages[0].role = %q, want user", got)
	}
	if got := messages[1].Get("role").String(); got != "assistant" {
		t.Fatalf("messages[1].role = %q, want assistant", got)
	}
	if strings.Contains(root.Get("messages").Raw, "I1") ||
		strings.Contains(root.Get("messages").Raw, "S1") ||
		strings.Contains(root.Get("messages").Raw, "D1") {
		t.Fatalf("system-level text must not be downgraded into messages: %s", root.Get("messages").Raw)
	}
	if strings.Contains(root.Get("messages").Raw, `"role":"system"`) {
		t.Fatalf("translator must not emit role=system messages: %s", root.Get("messages").Raw)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SystemOnlyInputKeepsFallbackUserMessage(t *testing.T) {
	inputJSON := `{"model": "gpt-4.1", "instructions": "I1"}`

	body10, errConvert10 := ConvertOpenAIResponsesRequestToClaude("claude-opus-5", []byte(inputJSON), false)
	if errConvert10 != nil {
		t.Fatal(errConvert10)
	}
	root := util.ParseGJSONBytesNoCopy(body10)
	if got := len(root.Get("system").Array()); got != 1 {
		t.Fatalf("system blocks = %d, want 1", got)
	}
	messages := root.Get("messages").Array()
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want 1. messages: %s", len(messages), root.Get("messages").Raw)
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("messages[0].role = %q, want user", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SystemNonTextPartKeptAsTypedMarker(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"input": [
			{"type": "message", "role": "developer", "content": [
				{"type": "input_text", "text": "D1"},
				{"type": "input_image", "image_url": "data:image/png;base64,AAAA"}
			]},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "U1"}]}
		]
	}`

	body11, errConvert11 := ConvertOpenAIResponsesRequestToClaude("claude-opus-5", []byte(inputJSON), false)
	if errConvert11 != nil {
		t.Fatal(errConvert11)
	}
	root := util.ParseGJSONBytesNoCopy(body11)
	system := root.Get("system").Array()
	if len(system) != 2 {
		t.Fatalf("system blocks = %d, want 2. system: %s", len(system), root.Get("system").Raw)
	}
	if got := system[0].Get("text").String(); got != "D1" {
		t.Fatalf("system[0].text = %q, want D1", got)
	}
	if got := system[1].Get("type").String(); got != "input_image" {
		t.Fatalf("system[1].type = %q, want input_image", got)
	}
	if system[1].Get("source").Exists() {
		t.Fatalf("unsupported marker must not copy the payload: %s", system[1].Raw)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SystemItemCacheControlAppliesToLastBlock(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4.1",
		"input": [
			{"type": "message", "role": "system", "cache_control": {"type": "ephemeral"}, "content": [
				{"type": "input_text", "text": "S1"},
				{"type": "input_text", "text": "S2"}
			]},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "U1"}]}
		]
	}`

	body12, errConvert12 := ConvertOpenAIResponsesRequestToClaude("claude-opus-5", []byte(inputJSON), false)
	if errConvert12 != nil {
		t.Fatal(errConvert12)
	}
	system := util.ParseGJSONBytesNoCopy(body12).Get("system").Array()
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

func TestConvertOpenAIResponsesRequestToClaude_DeduplicatesToolOutputs(t *testing.T) {
	// Tests that duplicate outputs are deduplicated to the final payload,
	// emitted at the first occurrence position (before subsequent assistant turns),
	// and that non-empty/empty IDs behave properly.
	raw := []byte(`{
		"model":"claude-test",
		"input":[
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"Use lookup."}]
			},
			{
				"type":"function_call",
				"call_id":"toolu_dup",
				"name":"lookup",
				"arguments":"{}"
			},
			{
				"type":"function_call_output",
				"call_id":"toolu_dup",
				"output":"first result"
			},
			{
				"type":"message",
				"role":"assistant",
				"content":[{"type":"output_text","text":"Intermediate step"}]
			},
			{
				"type":"function_call",
				"call_id":"toolu_parallel",
				"name":"other",
				"arguments":"{}"
			},
			{
				"type":"function_call_output",
				"call_id":"toolu_dup",
				"output":"final result"
			},
			{
				"type":"custom_tool_call_output",
				"call_id":"call.custom:dup",
				"output":"custom first"
			},
			{
				"type":"custom_tool_call_output",
				"call_id":"call.custom:dup",
				"output":"custom final"
			},
			{
				"type":"function_call_output",
				"call_id":"toolu_parallel",
				"output":"parallel result"
			},
			{
				"type":"function_call_output",
				"call_id":"",
				"output":"empty id output"
			}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	root := util.ParseGJSONBytesNoCopy(out)

	messages := root.Get("messages").Array()
	if len(messages) < 5 {
		t.Fatalf("expected at least 5 messages, got %d. Output: %s", len(messages), string(out))
	}

	// Message 0: user message
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("messages[0].role = %q, want user", got)
	}

	// Message 1: assistant tool_use toolu_dup
	if got := messages[1].Get("content.0.type").String(); got != "tool_use" {
		t.Fatalf("messages[1].content.0.type = %q, want tool_use", got)
	}
	if got := messages[1].Get("content.0.id").String(); got != "toolu_dup" {
		t.Fatalf("messages[1].content.0.id = %q, want toolu_dup", got)
	}

	// Message 2: user tool_result for toolu_dup with final payload, BEFORE assistant message 3
	if got := messages[2].Get("role").String(); got != "user" {
		t.Fatalf("messages[2].role = %q, want user", got)
	}
	if got := messages[2].Get("content.0.type").String(); got != "tool_result" {
		t.Fatalf("messages[2].content.0.type = %q, want tool_result", got)
	}
	if got := messages[2].Get("content.0.tool_use_id").String(); got != "toolu_dup" {
		t.Fatalf("messages[2].content.0.tool_use_id = %q, want toolu_dup", got)
	}
	if got := messages[2].Get("content.0.content").String(); got != "final result" {
		t.Fatalf("messages[2].content.0.content = %q, want 'final result'", got)
	}

	// Message 3: assistant intermediate text + tool_use for toolu_parallel
	if got := messages[3].Get("role").String(); got != "assistant" {
		t.Fatalf("messages[3].role = %q, want assistant", got)
	}
	if got := messages[3].Get("content.0.text").String(); got != "Intermediate step" {
		t.Fatalf("messages[3].content.0.text = %q, want 'Intermediate step'", got)
	}
	if got := messages[3].Get("content.1.id").String(); got != "toolu_parallel" {
		t.Fatalf("messages[3].content.1.id = %q, want toolu_parallel", got)
	}

	// Message 4: toolu_parallel is a real tool_result and must lead the user
	// message. call_custom_dup never had a matching tool_use, so its
	// deduplicated final payload is emitted as user text (Claude rejects orphan
	// tool_result blocks); the empty id output is also plain text.
	msg4Blocks := messages[4].Get("content").Array()
	if len(msg4Blocks) != 3 {
		t.Fatalf("expected 3 blocks in message 4, got %d. Output: %s", len(msg4Blocks), string(out))
	}
	if got := msg4Blocks[0].Get("tool_use_id").String(); got != "toolu_parallel" {
		t.Fatalf("msg4Blocks[0].tool_use_id = %q, want toolu_parallel. Output: %s", got, string(out))
	}
	if got := msg4Blocks[0].Get("content").String(); got != "parallel result" {
		t.Fatalf("msg4Blocks[0].content = %q, want 'parallel result'", got)
	}

	if got := msg4Blocks[1].Get("type").String(); got != "text" {
		t.Fatalf("msg4Blocks[1].type = %q, want text. Output: %s", got, string(out))
	}
	if got := msg4Blocks[1].Get("text").String(); got != "custom final" {
		t.Fatalf("msg4Blocks[1].text = %q, want 'custom final'", got)
	}

	if got := msg4Blocks[2].Get("type").String(); got != "text" {
		t.Fatalf("msg4Blocks[2].type = %q, want text. Output: %s", got, string(out))
	}
	if got := msg4Blocks[2].Get("text").String(); got != "empty id output" {
		t.Fatalf("msg4Blocks[2].text = %q, want 'empty id output'", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_ServiceTierToSpeed(t *testing.T) {
	tests := []struct {
		name            string
		serviceTier     string
		hasServiceTier  bool
		reasoningEffort string
		wantSpeed       string
		wantSpeedExist  bool
	}{
		{
			name:           "absent service_tier omits speed",
			hasServiceTier: false,
			wantSpeedExist: false,
		},
		{
			name:           "default service_tier omits speed",
			serviceTier:    "default",
			hasServiceTier: true,
			wantSpeedExist: false,
		},
		{
			name:           "standard service_tier omits speed",
			serviceTier:    "standard",
			hasServiceTier: true,
			wantSpeedExist: false,
		},
		{
			name:           "unsupported service_tier omits speed",
			serviceTier:    "flex",
			hasServiceTier: true,
			wantSpeedExist: false,
		},
		{
			name:           "priority service_tier emits fast speed",
			serviceTier:    "priority",
			hasServiceTier: true,
			wantSpeed:      "fast",
			wantSpeedExist: true,
		},
		{
			name:            "priority with low reasoning effort",
			serviceTier:     "priority",
			hasServiceTier:  true,
			reasoningEffort: "low",
			wantSpeed:       "fast",
			wantSpeedExist:  true,
		},
		{
			name:            "priority with medium reasoning effort",
			serviceTier:     "priority",
			hasServiceTier:  true,
			reasoningEffort: "medium",
			wantSpeed:       "fast",
			wantSpeedExist:  true,
		},
		{
			name:            "priority with high reasoning effort",
			serviceTier:     "priority",
			hasServiceTier:  true,
			reasoningEffort: "high",
			wantSpeed:       "fast",
			wantSpeedExist:  true,
		},
		{
			name:            "priority with xhigh reasoning effort",
			serviceTier:     "priority",
			hasServiceTier:  true,
			reasoningEffort: "xhigh",
			wantSpeed:       "fast",
			wantSpeedExist:  true,
		},
		{
			name:            "priority with max reasoning effort",
			serviceTier:     "priority",
			hasServiceTier:  true,
			reasoningEffort: "max",
			wantSpeed:       "fast",
			wantSpeedExist:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := `{"model":"claude-3-7-sonnet-20250219","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]`
			if tt.hasServiceTier {
				raw = fmt.Sprintf(`%s,"service_tier":%q`, raw, tt.serviceTier)
			}
			if tt.reasoningEffort != "" {
				raw = fmt.Sprintf(`%s,"reasoning":{"effort":%q}`, raw, tt.reasoningEffort)
			}
			raw += `}`

			out, _ := ConvertOpenAIResponsesRequestToClaude("claude-3-7-sonnet-20250219", []byte(raw), false)
			root := util.ParseGJSONBytesNoCopy(out)

			speedResult := root.Get("speed")
			if speedResult.Exists() != tt.wantSpeedExist {
				t.Fatalf("speed exists = %v, want %v. Output: %s", speedResult.Exists(), tt.wantSpeedExist, string(out))
			}
			if tt.wantSpeedExist && speedResult.String() != tt.wantSpeed {
				t.Fatalf("speed = %q, want %q. Output: %s", speedResult.String(), tt.wantSpeed, string(out))
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaude_PreservesCallerSuppliedMetadataUserID(t *testing.T) {
	testCases := []struct {
		name     string
		rawJSON  string
		expected string
	}{
		{
			name:     "plain string",
			rawJSON:  `{"model":"claude-test","metadata":{"user_id":"custom-resp-user-123"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`,
			expected: "custom-resp-user-123",
		},
		{
			name:     "special characters and json string",
			rawJSON:  `{"model":"claude-test","metadata":{"user_id":"foo\"bar\nbaz\\qux"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`,
			expected: "foo\"bar\nbaz\\qux",
		},
		{
			name:     "claude code json format",
			rawJSON:  `{"model":"claude-test","metadata":{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000000\",\"session_id\":\"11111111-2222-4333-8444-555555555555\"}"},"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`,
			expected: `{"device_id":"0000000000000000000000000000000000000000000000000000000000000000","session_id":"11111111-2222-4333-8444-555555555555"}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", []byte(tc.rawJSON), false)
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

func TestConvertOpenAIResponsesRequestToClaude_PreservesUserField(t *testing.T) {
	raw := []byte(`{"model":"claude-test","user":"openai-resp-user-456","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if !ojson.ValidBytes(out) {
		t.Fatalf("output is invalid json: %s", string(out))
	}
	got := ojson.GetBytesNoCopy(out, "metadata.user_id").String()
	if got != "openai-resp-user-456" {
		t.Fatalf("metadata.user_id = %q, want %q", got, "openai-resp-user-456")
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DifferentSessionsProduceDifferentUserIDs(t *testing.T) {
	a := []byte(`{"model":"claude-test","prompt_cache_key":"resp-session-a","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	b := []byte(`{"model":"claude-test","prompt_cache_key":"resp-session-b","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	outA, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", a, false)
	outB, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", b, false)
	idA := ojson.GetBytesNoCopy(outA, "metadata.user_id").String()
	idB := ojson.GetBytesNoCopy(outB, "metadata.user_id").String()
	if idA == idB {
		t.Fatalf("different prompt_cache_key produced identical metadata.user_id: %q", idA)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DifferentUserContentWithSameSystemPrompt(t *testing.T) {
	rawA := []byte(`{
		"model": "claude-test",
		"instructions": "global instruction",
		"input": [
			{"type": "message", "role": "system", "content": "system context"},
			{"type": "message", "role": "user", "content": "user question A"}
		]
	}`)
	rawB := []byte(`{
		"model": "claude-test",
		"instructions": "global instruction",
		"input": [
			{"type": "message", "role": "system", "content": "system context"},
			{"type": "message", "role": "user", "content": "user question B"}
		]
	}`)
	outA, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", rawA, false)
	outB, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", rawB, false)
	idA := ojson.GetBytesNoCopy(outA, "metadata.user_id").String()
	idB := ojson.GetBytesNoCopy(outB, "metadata.user_id").String()
	if idA == "" || idB == "" || idA == "unknown" || idB == "unknown" {
		t.Fatalf("expected valid derived user_id, got idA=%q idB=%q", idA, idB)
	}
	if idA == idB {
		t.Fatalf("different user questions with same system prompt produced identical metadata.user_id: %q", idA)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_FableStripsTrailingAssistantPrefill(t *testing.T) {
	raw := []byte(`{
		"model": "claude-fable-5",
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "progress update"}]}
		]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-fable-5", raw, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 1 {
		t.Fatalf("expected 1 message after stripping trailing assistant prefill, got %d: %s", len(messages), string(out))
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("expected final message role = %q, got %q", "user", got)
	}
	if got := messages[0].Get("content").String(); got != "hello" {
		t.Fatalf("expected content = %q, got %q", "hello", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_FableOnlyAssistantMessageYieldsFallbackUser(t *testing.T) {
	raw := []byte(`{
		"model": "claude-fable-5",
		"input": [
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "orphan progress"}]}
		]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-fable-5", raw, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 1 {
		t.Fatalf("expected 1 fallback user message, got %d: %s", len(messages), string(out))
	}
	if got := messages[0].Get("role").String(); got != "user" {
		t.Fatalf("expected role = user, got %q", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_UnsupportedPrefillModelsStripTrailingAssistant(t *testing.T) {
	unsupportedModels := []string{
		"claude-fable-5",
		"claude-opus-5",
		"claude-sonnet-4-6",
		"fable",
		"opus-5",
		"sonnet-4.6",
		"anthropic/claude-opus-5-thinking",
		"claude-sonnet-4.6",
		"claude-sonnet-4-7",
		"claude-sonnet-4-10",
		"claude-sonnet-5",
		"claude-opus-6",
		"claude-opus-5.1",
		"claude-sonnet-4-6-20260217",
		" ANTHROPIC/CLAUDE-OPUS-5-THINKING ",
		"claude-haiku-5-5",
		"claude-haiku-5",
		"claude-haiku-5.5",
		"haiku-5-5",
		"anthropic/claude-haiku-5-5",
	}
	for _, model := range unsupportedModels {
		t.Run(model, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"model": %q,
				"input": [
					{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
					{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "progress update"}]}
				]
			}`, model))
			out, _ := ConvertOpenAIResponsesRequestToClaude(model, raw, false)
			messages := ojson.GetBytesNoCopy(out, "messages").Array()
			if len(messages) != 1 {
				t.Fatalf("expected 1 message after stripping trailing assistant prefill for model %s, got %d: %s", model, len(messages), string(out))
			}
			if got := messages[0].Get("role").String(); got != "user" {
				t.Fatalf("expected final message role = %q, got %q", "user", got)
			}
			if got := messages[0].Get("content").String(); got != "hello" {
				t.Fatalf("expected content = %q, got %q", "hello", got)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SupportedPrefillModelsPreserveAssistantPrefill(t *testing.T) {
	supportedModels := []string{
		"claude-sonnet-4-5",
		"claude-haiku-4-5",
		"claude-haiku-5foo",
		"claude-haiku-20260217",
		"claude-3-opus-20240229",
		"claude-opus-20240229",
		"claude-sonnet-4-20260217",
		"claude-sonnet-4.5",
		"not-a-fable-model",
		"my-custom-opus-5-wrapper",
		"my-sonnet-4-6-wrapper",
		"claude-fabled-5",
		"claude-opus-5foo",
		"claude-sonnet-4-6foo",
		"fable/gpt-4o",
		"opus",
		"sonnet",
		"",
	}
	for _, model := range supportedModels {
		t.Run(model, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{
				"model": %q,
				"input": [
					{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
					{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "prefill text"}]}
				]
			}`, model))
			out, _ := ConvertOpenAIResponsesRequestToClaude(model, raw, false)
			messages := ojson.GetBytesNoCopy(out, "messages").Array()
			if len(messages) != 2 {
				t.Fatalf("expected 2 messages preserving assistant prefill for model %s, got %d: %s", model, len(messages), string(out))
			}
			if got := messages[1].Get("role").String(); got != "assistant" {
				t.Fatalf("expected second message role = assistant, got %q", got)
			}
			if got := messages[1].Get("content").String(); got != "prefill text" {
				t.Fatalf("expected content = %q, got %q", "prefill text", got)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaudeWithCompat_FablePreservesAssistantPrefill(t *testing.T) {
	raw := []byte(`{
		"model": "claude-fable-5",
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "prefill text"}]}
		]
	}`)
	out, _ := ConvertOpenAIResponsesRequestToClaudeWithCompat("claude-fable-5", raw, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 2 {
		t.Fatalf("expected 2 messages in compat mode, got %d: %s", len(messages), string(out))
	}
	if got := messages[1].Get("role").String(); got != "assistant" {
		t.Fatalf("expected second message role = assistant, got %q", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_StripsTrailingThinkingBlocksFromAssistant(t *testing.T) {
	rawSignature, _ := testClaudeResponsesThinkingSignature(t)

	t.Run("user_then_reasoning_drops_trailing_assistant_message", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"model": "claude-haiku-4-5-20251001",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
				{"type": "reasoning", "encrypted_content": %q, "summary": [{"type": "summary_text", "text": "thought"}]}
			]
		}`, rawSignature))
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-haiku-4-5-20251001", raw, false)
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 1 {
			t.Fatalf("expected 1 message (user only) after stripping trailing thinking, got %d: %s", len(messages), string(out))
		}
		if got := messages[0].Get("role").String(); got != "user" {
			t.Fatalf("expected role = user, got %q", got)
		}
		if got := messages[0].Get("content").String(); got != "hello" {
			t.Fatalf("expected user content = hello, got %q", got)
		}
	})

	t.Run("user_assistant_text_then_reasoning_strips_trailing_thinking_keeps_assistant_text", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"model": "claude-haiku-4-5-20251001",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
				{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "prefill text"}]},
				{"type": "reasoning", "encrypted_content": %q, "summary": [{"type": "summary_text", "text": "thought"}]}
			]
		}`, rawSignature))
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-haiku-4-5-20251001", raw, false)
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 2 {
			t.Fatalf("expected 2 messages (user + assistant text), got %d: %s", len(messages), string(out))
		}
		if got := messages[1].Get("role").String(); got != "assistant" {
			t.Fatalf("expected second message role = assistant, got %q", got)
		}
		if got := messages[1].Get("content").String(); got != "prefill text" {
			t.Fatalf("expected assistant content = prefill text, got %q (raw: %s)", got, messages[1].Get("content").Raw)
		}
	})

	t.Run("trailing_redacted_thinking_is_stripped", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"model": "claude-haiku-4-5-20251001",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
				{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "prefill text"}]},
				{"type": "reasoning", "encrypted_content": %q, "summary": []},
				{"type": "reasoning", "encrypted_content": %q, "summary": []}
			]
		}`, rawSignature, ClaudeResponsesRedactedThinkingPrefix+"redacted-data"))
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-haiku-4-5-20251001", raw, false)
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 2 {
			t.Fatalf("expected 2 messages (user + assistant text), got %d: %s", len(messages), string(out))
		}
		if got := messages[1].Get("content").String(); got != "prefill text" {
			t.Fatalf("expected assistant content = prefill text, got %q (raw: %s)", got, messages[1].Get("content").Raw)
		}
	})

	t.Run("only_reasoning_item_yields_fallback_user_message", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"model": "claude-haiku-4-5-20251001",
			"input": [
				{"type": "reasoning", "encrypted_content": %q, "summary": [{"type": "summary_text", "text": "thought"}]}
			]
		}`, rawSignature))
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-haiku-4-5-20251001", raw, false)
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 1 {
			t.Fatalf("expected 1 message (fallback user), got %d: %s", len(messages), string(out))
		}
		if got := messages[0].Get("role").String(); got != "user" {
			t.Fatalf("expected fallback role = user, got %q", got)
		}
	})

	t.Run("compat_mode_preserves_trailing_thinking", func(t *testing.T) {
		raw := []byte(fmt.Sprintf(`{
			"model": "claude-haiku-4-5-20251001",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hello"}]},
				{"type": "reasoning", "encrypted_content": %q, "summary": [{"type": "summary_text", "text": "thought"}]}
			]
		}`, rawSignature))
		out, _ := ConvertOpenAIResponsesRequestToClaudeWithCompat("claude-haiku-4-5-20251001", raw, false)
		messages := ojson.GetBytesNoCopy(out, "messages").Array()
		if len(messages) != 2 {
			t.Fatalf("expected 2 messages in compat mode, got %d: %s", len(messages), string(out))
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaudeKeepsAgentMessageText(t *testing.T) {
	in := []byte(`{"model":"claude-fable-5-1","input":[
		{"type":"agent_message","content":[{"type":"input_text","text":"do X"}]},
		{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"secret task"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"plain"}]}]}`)

	for _, tc := range []struct {
		name string
		fn   func(string, []byte, bool) ([]byte, error)
	}{
		{"standard", ConvertOpenAIResponsesRequestToClaude},
		{"compat", ConvertOpenAIResponsesRequestToClaudeWithCompat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errConvert := tc.fn("claude-fable-5-1", in, false)
			if errConvert != nil {
				t.Fatal(errConvert)
			}
			root := util.ParseGJSONBytesNoCopy(out)
			messages := root.Get("messages").Array()
			if len(messages) != 1 {
				t.Fatalf("messages count = %d, want 1; output=%s", len(messages), string(out))
			}
			if got := messages[0].Get("role").String(); got != "user" {
				t.Fatalf("messages[0].role = %q, want user", got)
			}
			parts := messages[0].Get("content").Array()
			if len(parts) != 3 {
				t.Fatalf("parts count = %d, want 3; output=%s", len(parts), string(out))
			}
			wantTexts := []string{"do X", "secret task", "plain"}
			for i, want := range wantTexts {
				if got := parts[i].Get("text").String(); got != want {
					t.Errorf("parts[%d].text = %q, want %q", i, got, want)
				}
			}
		})
	}

	t.Run("mixed_content_in_single_agent_message", func(t *testing.T) {
		mixedIn := []byte(`{"model":"claude-fable-5-1","input":[
			{"type":"agent_message","content":[
				{"type":"input_text","text":"step 1"},
				{"type":"encrypted_content","encrypted_content":"step 2"}
			]}
		]}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-fable-5-1", mixedIn, false)
		root := util.ParseGJSONBytesNoCopy(out)
		parts := root.Get("messages.0.content").Array()
		if len(parts) != 2 {
			t.Fatalf("parts count = %d, want 2; output=%s", len(parts), string(out))
		}
		if got := parts[0].Get("text").String(); got != "step 1" {
			t.Errorf("parts[0].text = %q, want step 1", got)
		}
		if got := parts[1].Get("text").String(); got != "step 2" {
			t.Errorf("parts[1].text = %q, want step 2", got)
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_TextFormatStructuredOutputByModel(t *testing.T) {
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
			input := []byte(`{"model":"` + tc.model + `","input":"Hi.",` +
				`"text":{"format":{"type":"json_schema","name":"facts","schema":{"type":"object","properties":{"facts":{"type":"string"}},"required":["facts"]}}}}`)
			out, _ := ConvertOpenAIResponsesRequestToClaude(tc.model, input, false)
			hasFormat := ojson.GetBytesNoCopy(out, "output_config.format").Exists()
			hasInstruction := strings.Contains(ojson.GetBytesNoCopy(out, "system").Raw, "conforms strictly")
			if hasFormat != tc.native || hasInstruction == tc.native {
				t.Fatalf("output_config.format = %v, instruction = %v, want native = %v. Output: %s", hasFormat, hasInstruction, tc.native, string(out))
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaude_TextFormatStructuredOutput(t *testing.T) {
	t.Run("json_schema", func(t *testing.T) {
		input := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": "Extract facts.",
			"text": {
				"format": {
					"type": "json_schema",
					"name": "extracted_facts",
					"schema": {
						"type": "object",
						"properties": {
							"facts": {
								"type": "array",
								"items": {"type": "string"}
							}
						},
						"required": ["facts"]
					}
				}
			}
		}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", input, false)
		schema := ojson.GetBytes(input, "text.format.schema")
		if got := ojson.GetBytesNoCopy(out, "output_config.format.type").String(); got != "json_schema" {
			t.Fatalf("output_config.format.type = %q. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "output_config.format.schema").Raw; got != schema.Raw {
			t.Fatalf("output_config.format.schema = %s, want %s", got, schema.Raw)
		}
		if keys := ojson.GetBytesNoCopy(out, "output_config.format").Map(); len(keys) != 2 {
			t.Fatalf("output_config.format must hold only type and schema. Output: %s", string(out))
		}
		if strings.Contains(ojson.GetBytesNoCopy(out, "system").Raw, "conforms strictly") {
			t.Fatalf("schema instruction must not be sent beside output_config.format. Output: %s", string(out))
		}
	})

	t.Run("json_schema keeps schema key order", func(t *testing.T) {
		schema := `{"required":["b","a"],"properties":{"b":{"type":"string"},"a":{"type":"integer"}},"type":"object"}`
		input := []byte(`{"model":"claude-sonnet-4-6","input":"Hi.","text":{"format":{"type":"json_schema","name":"order","schema":` + schema + `}}}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", input, false)
		if got := ojson.GetBytesNoCopy(out, "output_config.format.schema").Raw; got != schema {
			t.Fatalf("output_config.format.schema = %s, want %s", got, schema)
		}
	})

	t.Run("json_schema keeps format description", func(t *testing.T) {
		input := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": "Suggest a recipe.",
			"text": {"format": {"type": "json_schema", "name": "recipe", "description": "A dish for two, ready in 20 minutes.", "schema": {"type": "object", "properties": {"title": {"type": "string"}}, "required": ["title"]}}}
		}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", input, false)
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
	})

	t.Run("json_schema keeps output_config.effort", func(t *testing.T) {
		input := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": "Extract facts.",
			"reasoning": {"effort": "high"},
			"text": {"format": {"type": "json_schema", "name": "facts", "schema": {"type": "object", "properties": {"facts": {"type": "string"}}, "required": ["facts"]}}}
		}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", input, false)
		if got := ojson.GetBytesNoCopy(out, "output_config.effort").String(); got != "high" {
			t.Fatalf("output_config.effort = %q. Output: %s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "output_config.format.schema.required.0").String(); got != "facts" {
			t.Fatalf("output_config.format missing beside effort. Output: %s", string(out))
		}
	})

	t.Run("json_schema without schema keeps instruction", func(t *testing.T) {
		input := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": "Return JSON.",
			"text": {"format": {"type": "json_schema", "name": "no_schema"}}
		}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", input, false)
		if ojson.GetBytesNoCopy(out, "output_config.format").Exists() {
			t.Fatalf("output_config.format without a schema. Output: %s", string(out))
		}
		if !strings.Contains(ojson.GetBytesNoCopy(out, "system").Raw, "valid JSON object") {
			t.Fatalf("expected JSON object instruction in system prompt. Output: %s", string(out))
		}
	})

	t.Run("json_object", func(t *testing.T) {
		input := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": "Return JSON.",
			"text": {
				"format": {
					"type": "json_object"
				}
			}
		}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", input, false)
		system := ojson.GetBytesNoCopy(out, "system")
		if !system.Exists() || len(system.Array()) == 0 {
			t.Fatalf("system blocks missing. Output: %s", string(out))
		}
		found := false
		for _, block := range system.Array() {
			if strings.Contains(block.Get("text").String(), "JSON object") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected JSON object instruction in system prompt. Output: %s", string(out))
		}
		if ojson.GetBytesNoCopy(out, "output_config.format").Exists() {
			t.Fatalf("json_object must not become output_config.format. Output: %s", string(out))
		}
	})

	t.Run("preserves_existing_instructions_and_precedence", func(t *testing.T) {
		input := []byte(`{
			"model": "claude-sonnet-4-6",
			"instructions": "Be concise.",
			"input": "Extract facts.",
			"text": {
				"format": {
					"type": "json_schema",
					"name": "winning_schema",
					"description": "Primary facts",
					"schema": {"type": "object", "properties": {"item": {"type": "string"}}}
				}
			},
			"response_format": {
				"type": "json_object"
			}
		}`)
		out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", input, false)
		system := ojson.GetBytesNoCopy(out, "system")
		hasInstructions := false
		hasDescription := false
		hasFallbackObject := false
		for _, block := range system.Array() {
			text := block.Get("text").String()
			if strings.Contains(text, "Be concise.") {
				hasInstructions = true
			}
			if strings.Contains(text, "winning_schema") && strings.Contains(text, "Primary facts") {
				hasDescription = true
			}
			if strings.Contains(text, "valid JSON object") {
				hasFallbackObject = true
			}
		}
		hasWinningSchema := ojson.GetBytesNoCopy(out, "output_config.format.schema.properties.item.type").String() == "string"
		if !hasInstructions || !hasDescription || !hasWinningSchema || hasFallbackObject {
			t.Fatalf("expected instructions, description, and winning schema as output_config.format without fallback. Output: %s", string(out))
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_FunctionCallOutputAlternateIDsAndQueueFallback(t *testing.T) {
	testCases := []struct {
		name        string
		outputField string
		wantToolUse string
	}{
		{
			name:        "call_id standard",
			outputField: `"call_id":"call_123"`,
			wantToolUse: "call_123",
		},
		{
			name:        "tool_call_id alternate field",
			outputField: `"tool_call_id":"call_123"`,
			wantToolUse: "call_123",
		},
		{
			name:        "callId alternate field",
			outputField: `"callId":"call_123"`,
			wantToolUse: "call_123",
		},
		{
			name:        "id alternate field",
			outputField: `"id":"call_123"`,
			wantToolUse: "call_123",
		},
		{
			name:        "missing call_id completely fallback to pending queue",
			outputField: ``,
			wantToolUse: "call_123",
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
				"model": "claude-sonnet-4-6",
				"input": [
					{"type":"message","role":"user","content":[{"type":"input_text","text":"run"}]},
					{"type":"function_call","call_id":"call_123","name":"Bash","arguments":"{\"command\":\"ls\"}"},
					` + outputJSON + `
				]
			}`)

			out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", inputJSON, false)
			messages := ojson.GetBytesNoCopy(out, "messages").Array()
			if len(messages) != 3 {
				t.Fatalf("expected 3 messages (user, assistant, user), got %d; output=%s", len(messages), string(out))
			}

			// Assistant message has tool_use with id call_123
			toolUse := messages[1].Get("content.0")
			if toolUse.Get("type").String() != "tool_use" {
				t.Fatalf("expected tool_use, got %s", toolUse.Raw)
			}
			if gotID := toolUse.Get("id").String(); gotID != "call_123" {
				t.Fatalf("tool_use.id = %q, want call_123", gotID)
			}

			// User message has tool_result with tool_use_id matching tool_use.id
			toolResult := messages[2].Get("content.0")
			if toolResult.Get("type").String() != "tool_result" {
				t.Fatalf("expected tool_result, got %s", toolResult.Raw)
			}
			if gotID := toolResult.Get("tool_use_id").String(); gotID != tc.wantToolUse {
				t.Fatalf("tool_result.tool_use_id = %q, want %q; output=%s", gotID, tc.wantToolUse, string(out))
			}
			if gotContent := toolResult.Get("content").String(); gotContent != "tool_result_ok" {
				t.Fatalf("tool_result.content = %q, want tool_result_ok", gotContent)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaude_MixedMissingAndExplicitParallelOutputs(t *testing.T) {
	// Call A, Call B.
	// Output 1 has NO ID (result B).
	// Output 2 explicitly has call_id: call_a (result A).
	// Call A must NOT be stolen by Output 1; Output 1 must get Call B.
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"input": [
			{"type":"message","role":"user","content":[{"type":"input_text","text":"run"}]},
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
			{"type":"function_call_output","output":"result_b"},
			{"type":"function_call_output","call_id":"call_a","output":"result_a"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("expected 3 messages, got %d; output=%s", len(messages), string(out))
	}

	results := messages[2].Get("content").Array()
	if len(results) != 2 {
		t.Fatalf("expected 2 tool_results, got %d; output=%s", len(results), string(out))
	}

	resultMap := make(map[string]string)
	for _, r := range results {
		resultMap[r.Get("tool_use_id").String()] = r.Get("content").String()
	}

	if got := resultMap["call_a"]; got != "result_a" {
		t.Fatalf("result for call_a = %q, want result_a", got)
	}
	if got := resultMap["call_b"]; got != "result_b" {
		t.Fatalf("result for call_b = %q, want result_b", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_MixedMissingAndExplicitParallelOutputsAcrossUserMessage(t *testing.T) {
	// Call A, Call B.
	// Output 1 has NO ID (result B).
	// Intervening user message.
	// Output 2 explicitly has call_id: call_a (result A).
	// Call A must NOT be stolen by Output 1; Output 1 must get Call B.
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"input": [
			{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
			{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
			{"type":"function_call_output","output":"result_b"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"status?"}]},
			{"type":"function_call_output","call_id":"call_a","output":"result_a"}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	resultMap := make(map[string]string)
	for _, m := range messages {
		if m.Get("role").String() == "user" {
			for _, part := range m.Get("content").Array() {
				if part.Get("type").String() == "tool_result" {
					resultMap[part.Get("tool_use_id").String()] = part.Get("content").String()
				}
			}
		}
	}

	if got := resultMap["call_a"]; got != "result_a" {
		t.Fatalf("result for call_a = %q, want result_a", got)
	}
	if got := resultMap["call_b"]; got != "result_b" {
		t.Fatalf("result for call_b = %q, want result_b", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_StringInput(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"input": "hi",
		"max_output_tokens": 16,
		"stream": false
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", inputJSON, false)
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != 1 {
		t.Fatalf("expected 1 message in translated Claude request, got %d. Output: %s", len(messages), string(out))
	}

	msg := messages[0]
	if got := msg.Get("role").String(); got != "user" {
		t.Fatalf("expected message role %q, got %q", "user", got)
	}

	content := msg.Get("content")
	var text string
	if content.IsArray() {
		parts := content.Array()
		if len(parts) != 1 {
			t.Fatalf("expected 1 content part, got %d", len(parts))
		}
		if got := parts[0].Get("type").String(); got != "text" {
			t.Fatalf("expected block type text, got %s", got)
		}
		text = parts[0].Get("text").String()
	} else {
		text = content.String()
	}

	if text != "hi" {
		t.Fatalf("expected user message content %q, got %q", "hi", text)
	}

	// Also verify string input with instructions produces both system and user message.
	withInstructions := []byte(`{
		"model": "claude-sonnet-4-6",
		"instructions": "Be concise.",
		"input": "hello world",
		"max_output_tokens": 32,
		"stream": false
	}`)
	outWithInstr, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", withInstructions, false)
	system := ojson.GetBytesNoCopy(outWithInstr, "system").Array()
	if len(system) != 1 || system[0].Get("text").String() != "Be concise." {
		t.Fatalf("expected system block with instructions, got %s", string(outWithInstr))
	}
	messagesWithInstr := ojson.GetBytesNoCopy(outWithInstr, "messages").Array()
	if len(messagesWithInstr) != 1 {
		t.Fatalf("expected 1 message in translated Claude request with instructions, got %d. Output: %s", len(messagesWithInstr), string(outWithInstr))
	}
	if messagesWithInstr[0].Get("role").String() != "user" || messagesWithInstr[0].Get("content").String() != "hello world" {
		t.Fatalf("unexpected user message in output: %s", string(outWithInstr))
	}

	// Also verify string input with quotes, newlines, and unicode.
	complexInput := []byte(`{
		"model": "claude-sonnet-4-6",
		"input": "line 1\n\"line 2\"\n你好，世界 🌍",
		"max_output_tokens": 16,
		"stream": false
	}`)
	outComplex, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", complexInput, false)
	complexMsgs := ojson.GetBytesNoCopy(outComplex, "messages").Array()
	if len(complexMsgs) != 1 {
		t.Fatalf("expected 1 message in translated Claude request with complex input, got %d. Output: %s", len(complexMsgs), string(outComplex))
	}
	if got := complexMsgs[0].Get("content").String(); got != "line 1\n\"line 2\"\n你好，世界 🌍" {
		t.Fatalf("unexpected content for complex input, got %q", got)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_LongToolNamesUniqueAndReversible(t *testing.T) {
	reqJSON := []byte(`{
		"model": "claude-sonnet-5-5",
		"input": "test",
		"stream": false,
		"tools": [{
			"type": "namespace",
			"name": "mcp__example_apps__acme_inventory_service",
			"tools": [
				{"type": "function", "name": "acme_inventory_service_get_item_prices", "description": "prices", "parameters": {"type": "object", "properties": {}}},
				{"type": "function", "name": "acme_inventory_service_get_item_metrics", "description": "metrics", "parameters": {"type": "object", "properties": {}}}
			]
		}]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", reqJSON, false)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}

	name0 := tools[0].Get("name").String()
	name1 := tools[1].Get("name").String()

	if len(name0) > 64 || len(name1) > 64 {
		t.Fatalf("tool names must not exceed 64 chars, got %d and %d", len(name0), len(name1))
	}
	if name0 == name1 {
		t.Fatalf("tool names must be unique, got duplicate name %q for both tools", name0)
	}

	child0, ns0 := splitResponsesQualifiedFunctionCallFromRequest(reqJSON, name0, true)
	if child0 != "acme_inventory_service_get_item_prices" || ns0 != "mcp__example_apps__acme_inventory_service" {
		t.Fatalf("splitResponsesQualifiedFunctionCallFromRequest(%q) = (%q, %q), want (%q, %q)",
			name0, child0, ns0, "acme_inventory_service_get_item_prices", "mcp__example_apps__acme_inventory_service")
	}

	child1, ns1 := splitResponsesQualifiedFunctionCallFromRequest(reqJSON, name1, true)
	if child1 != "acme_inventory_service_get_item_metrics" || ns1 != "mcp__example_apps__acme_inventory_service" {
		t.Fatalf("splitResponsesQualifiedFunctionCallFromRequest(%q) = (%q, %q), want (%q, %q)",
			name1, child1, ns1, "acme_inventory_service_get_item_metrics", "mcp__example_apps__acme_inventory_service")
	}

	// Verify non-stream response restores the original tool name and namespace
	claudeResp := []byte(strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_test_123","usage":{"input_tokens":10,"output_tokens":5}}}`,
		fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_test_0","name":%q,"input":{}}}`, name0),
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"item_id\":\"42\"}"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_stop"}`,
	}, "\n"))
	translatedResp := ConvertClaudeResponseToOpenAIResponsesNonStream(context.Background(), "claude-sonnet-5-5", reqJSON, nil, claudeResp, nil)
	outputItem := ojson.GetBytesNoCopy(translatedResp, "output.0")
	if outputItem.Get("type").String() != "function_call" {
		t.Fatalf("output.0.type = %q, want function_call", outputItem.Get("type").String())
	}
	if outputItem.Get("name").String() != "acme_inventory_service_get_item_prices" {
		t.Fatalf("output.0.name = %q, want acme_inventory_service_get_item_prices", outputItem.Get("name").String())
	}
	if outputItem.Get("namespace").String() != "mcp__example_apps__acme_inventory_service" {
		t.Fatalf("output.0.namespace = %q, want mcp__example_apps__acme_inventory_service", outputItem.Get("namespace").String())
	}

	// Verify stream response restores the original tool name and namespace
	streamChunks := [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_stream_123","usage":{"input_tokens":10,"output_tokens":5}}}`),
		[]byte(fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_test_1","name":%q,"input":{}}}`, name1)),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"metric\":\"latency\"}"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"message_stop"}`),
	}
	var param any
	var streamAdded, streamDone, streamCompleted ojson.Result
	for _, chunk := range streamChunks {
		for _, output := range ConvertClaudeResponseToOpenAIResponses(context.Background(), "claude-sonnet-5-5", reqJSON, nil, chunk, &param) {
			event, data := parseClaudeResponsesSSEEvent(t, output)
			switch event {
			case "response.output_item.added":
				if data.Get("item.type").String() == "function_call" {
					streamAdded = data
				}
			case "response.output_item.done":
				if data.Get("item.type").String() == "function_call" {
					streamDone = data
				}
			case "response.completed":
				streamCompleted = data
			}
		}
	}
	if !streamAdded.Exists() || streamAdded.Get("item.name").String() != "acme_inventory_service_get_item_metrics" || streamAdded.Get("item.namespace").String() != "mcp__example_apps__acme_inventory_service" {
		t.Fatalf("stream added event mismatch: name=%q, namespace=%q", streamAdded.Get("item.name").String(), streamAdded.Get("item.namespace").String())
	}
	if !streamDone.Exists() || streamDone.Get("item.name").String() != "acme_inventory_service_get_item_metrics" || streamDone.Get("item.namespace").String() != "mcp__example_apps__acme_inventory_service" {
		t.Fatalf("stream done event mismatch: name=%q, namespace=%q", streamDone.Get("item.name").String(), streamDone.Get("item.namespace").String())
	}
	if !streamCompleted.Exists() || streamCompleted.Get("response.output.0.name").String() != "acme_inventory_service_get_item_metrics" || streamCompleted.Get("response.output.0.namespace").String() != "mcp__example_apps__acme_inventory_service" {
		t.Fatalf("stream completed event mismatch: name=%q, namespace=%q", streamCompleted.Get("response.output.0.name").String(), streamCompleted.Get("response.output.0.namespace").String())
	}
}

func TestConvertOpenAIResponsesRequestToClaude_SanitizationCollisions(t *testing.T) {
	reqJSON := []byte(`{
		"model": "claude-sonnet-5-5",
		"input": "test",
		"stream": false,
		"tools": [
			{"type": "function", "name": "a_b", "description": "ab", "parameters": {"type": "object", "properties": {}}},
			{"type": "function", "name": "a.b", "description": "a.b", "parameters": {"type": "object", "properties": {}}}
		]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", reqJSON, false)
	tools := ojson.GetBytesNoCopy(out, "tools").Array()
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}

	name0 := tools[0].Get("name").String()
	name1 := tools[1].Get("name").String()

	if name0 == name1 {
		t.Fatalf("tool names must not collide, got %q for both", name0)
	}
	if name0 != "a_b" {
		t.Fatalf("tool 0 name = %q, want a_b", name0)
	}
	if !strings.HasPrefix(name1, "a_b_") {
		t.Fatalf("tool 1 name = %q, want a_b_<hash>", name1)
	}

	child0, ns0 := splitResponsesQualifiedFunctionCallFromRequest(reqJSON, name0, true)
	if child0 != "a_b" || ns0 != "" {
		t.Fatalf("splitResponsesQualifiedFunctionCallFromRequest(%q) = (%q, %q), want (a_b, \"\")", name0, child0, ns0)
	}

	child1, ns1 := splitResponsesQualifiedFunctionCallFromRequest(reqJSON, name1, true)
	if child1 != "a.b" || ns1 != "" {
		t.Fatalf("splitResponsesQualifiedFunctionCallFromRequest(%q) = (%q, %q), want (a.b, \"\")", name1, child1, ns1)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_LongToolChoiceAndHistory(t *testing.T) {
	reqJSON := []byte(`{
		"model": "claude-sonnet-5-5",
		"input": [
			{"type": "message", "role": "user", "content": "check item"},
			{"type": "function_call", "call_id": "call_123", "namespace": "mcp__example_apps__acme_inventory_service", "name": "acme_inventory_service_get_item_prices", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_123", "output": "{\"price\": 100}"}
		],
		"stream": false,
		"tool_choice": {
			"type": "function",
			"namespace": "mcp__example_apps__acme_inventory_service",
			"name": "acme_inventory_service_get_item_prices"
		},
		"tools": [{
			"type": "namespace",
			"name": "mcp__example_apps__acme_inventory_service",
			"tools": [
				{"type": "function", "name": "acme_inventory_service_get_item_prices", "description": "prices", "parameters": {"type": "object", "properties": {}}},
				{"type": "function", "name": "acme_inventory_service_get_item_metrics", "description": "metrics", "parameters": {"type": "object", "properties": {}}}
			]
		}]
	}`)

	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", reqJSON, false)

	// Tool definition name for prices
	declaredPricesName := ojson.GetBytesNoCopy(out, "tools.0.name").String()

	// tool_choice should have the exact same Claude name as the declared tool
	toolChoiceName := ojson.GetBytesNoCopy(out, "tool_choice.name").String()
	if toolChoiceName != declaredPricesName {
		t.Fatalf("tool_choice.name = %q, want %q", toolChoiceName, declaredPricesName)
	}

	// In messages history, the assistant tool_use block should have the exact same Claude name
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	var foundHistoryToolUseName string
	for _, msg := range messages {
		if msg.Get("role").String() == "assistant" {
			for _, part := range msg.Get("content").Array() {
				if part.Get("type").String() == "tool_use" {
					foundHistoryToolUseName = part.Get("name").String()
				}
			}
		}
	}
	if foundHistoryToolUseName != declaredPricesName {
		t.Fatalf("history tool_use.name = %q, want %q", foundHistoryToolUseName, declaredPricesName)
	}
}

func TestApplyPatchClaudeRequestContractAndHistory(t *testing.T) {
	request := []byte(`{"tools":[{"type":"namespace","name":"editor","tools":[{"type":"custom","name":"apply_patch","description":"Edit files. This is a FREEFORM tool, so do not wrap the patch in JSON.","format":{"type":"grammar","syntax":"lark","definition":"start: patch"},"cache_control":{"type":"ephemeral"}}]}],"input":[{"type":"custom_tool_call","namespace":"editor","name":"apply_patch","call_id":"c1","input":"*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"},{"type":"custom_tool_call_output","call_id":"c1","output":"done"}]}`)
	body13, errConvert13 := ConvertOpenAIResponsesRequestToClaude("test", request, false)
	if errConvert13 != nil {
		t.Fatal(errConvert13)
	}
	result := util.ParseGJSONBytesNoCopy(body13)
	tool := result.Get("tools.0")
	description := tool.Get("description").String()
	schema := tool.Get("input_schema")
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
	call := result.Get("messages.0.content.0")
	if tool.Get("cache_control.type").String() != "ephemeral" {
		t.Fatalf("cache control lost: %s", tool.Raw)
	}
	if call.Get("name").String() != "editor__apply_patch" || call.Get("input.input").String() != "*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch" || call.Get("id").String() != "c1" || result.Get("messages.1.content.0.tool_use_id").String() != "c1" || result.Get("messages.1.content.0.content").String() != "done" {
		t.Fatalf("history mismatch: %s", result.Raw)
	}
}

func TestConvertOpenAIResponsesRequestToClaude_IncompleteToolOutputIsError(t *testing.T) {
	inputJSON := `{
		"model": "gpt-4o",
		"tools": [{"type":"function","name":"get_weather","description":"Get weather for a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],
		"input": [
			{"type":"message","role":"user","content":"Weather in Atlantis?"},
			{"type":"function_call","call_id":"call_err1","name":"get_weather","arguments":"{\"city\":\"Atlantis\"}"},
			{"type":"function_call_output","call_id":"call_err1","status":"incomplete","output":"City not found"},
			{"type":"message","role":"user","content":"Did it fail?"}
		],
		"max_output_tokens": 128,
		"stream": false
	}`

	result, err := ConvertOpenAIResponsesRequestToClaude("claude-opus-5-5", []byte(inputJSON), false)
	if err != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToClaude error: %v", err)
	}
	resultJSON := util.ParseGJSONBytesNoCopy(result)
	var toolResult ojson.Result
	found := false
	resultJSON.Get("messages").ForEach(func(_, message ojson.Result) bool {
		message.Get("content").ForEach(func(_, block ojson.Result) bool {
			if block.Get("type").String() == "tool_result" && block.Get("tool_use_id").String() == "call_err1" {
				toolResult = block
				found = true
				return false
			}
			return true
		})
		return !found
	})
	if !found {
		t.Fatalf("expected tool_result for call_err1. Output: %s", string(result))
	}
	if got := toolResult.Get("content").String(); got != "City not found" {
		t.Fatalf("tool_result content = %q, want %q. Output: %s", got, "City not found", string(result))
	}
	if !toolResult.Get("is_error").Bool() {
		t.Fatalf("tool_result is_error should be true for status incomplete. Output: %s", string(result))
	}
}

func TestConvertOpenAIResponsesRequestToClaude_DropsEmptyAndWhitespaceTextBlocks(t *testing.T) {
	t.Run("trailing empty and whitespace input_text dropped", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5",
			"instructions": "   ",
			"input": [
				{
					"role": "developer",
					"content": [
						{"type": "input_text", "text": "Follow instructions."},
						{"type": "input_text", "text": ""},
						{"type": "input_text", "text": "  \n\t "}
					],
					"cache_control": {"type": "ephemeral"}
				},
				{
					"role": "user",
					"content": [
						{"type": "input_text", "text": "Reply with exactly OK."},
						{"type": "input_text", "text": ""},
						{"type": "input_text", "text": "   "}
					]
				},
				{
					"role": "assistant",
					"content": [
						{"type": "output_text", "text": ""},
						{"type": "output_text", "text": "OK"},
						{"type": "output_text", "text": " \t "}
					]
				},
				{
					"role": "user",
					"content": [
						{"type": "input_text", "text": "Next turn"},
						{"type": "input_text", "text": "", "cache_control": {"type": "ephemeral"}}
					]
				}
			],
			"reasoning": {"effort": "minimal"},
			"max_output_tokens": 128,
			"store": false
		}`)

		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		root := util.ParseGJSONBytesNoCopy(out)

		system := root.Get("system").Array()
		if len(system) != 1 {
			t.Fatalf("system block count = %d, want 1. system=%s", len(system), root.Get("system").Raw)
		}
		if got := system[0].Get("text").String(); got != "Follow instructions." {
			t.Fatalf("system.0.text = %q, want %q", got, "Follow instructions.")
		}
		if got := system[0].Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("system.0.cache_control.type = %q, want ephemeral", got)
		}

		messages := root.Get("messages").Array()
		if len(messages) != 3 {
			t.Fatalf("messages count = %d, want 3. messages=%s", len(messages), root.Get("messages").Raw)
		}
		if got := messages[0].Get("content").String(); got != "Reply with exactly OK." {
			t.Fatalf("messages.0.content = %q, want %q (raw=%s)", got, "Reply with exactly OK.", messages[0].Get("content").Raw)
		}
		if got := messages[1].Get("content").String(); got != "OK" {
			t.Fatalf("messages.1.content = %q, want %q (raw=%s)", got, "OK", messages[1].Get("content").Raw)
		}
		if got := messages[2].Get("content.0.text").String(); got != "Next turn" {
			t.Fatalf("messages.2.content.0.text = %q, want %q (raw=%s)", got, "Next turn", messages[2].Get("content").Raw)
		}
		if got := messages[2].Get("content.0.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("messages.2.content.0.cache_control.type = %q, want ephemeral (raw=%s)", got, messages[2].Get("content").Raw)
		}
	})

	t.Run("middle empty part with cache_control attaches to immediately preceding block preserving TTL order", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5",
			"input": [
				{
					"role": "developer",
					"content": [
						{"type": "input_text", "text": "S1"},
						{"type": "input_text", "text": "", "cache_control": {"type": "ephemeral", "ttl": "1h"}},
						{"type": "input_text", "text": "S2", "cache_control": {"type": "ephemeral", "ttl": "5m"}},
						{"type": "input_text", "text": "S3"}
					]
				},
				{
					"role": "user",
					"content": [
						{"type": "input_text", "text": "A"},
						{"type": "input_text", "text": "", "cache_control": {"type": "ephemeral", "ttl": "1h"}},
						{"type": "input_text", "text": "B", "cache_control": {"type": "ephemeral", "ttl": "5m"}},
						{"type": "input_text", "text": "C"}
					]
				},
				{
					"role": "user",
					"content": [
						{"type": "input_text", "text": ""},
						{"type": "input_text", "text": "   "}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		root := util.ParseGJSONBytesNoCopy(out)

		if got := root.Get("system.#").Int(); got != 3 {
			t.Fatalf("system count = %d, want 3. system=%s", got, root.Get("system").Raw)
		}
		if got := root.Get("system.0.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("system.0.cache_control.ttl = %q, want 1h. system=%s", got, root.Get("system").Raw)
		}
		if got := root.Get("system.1.cache_control.ttl").String(); got != "5m" {
			t.Fatalf("system.1.cache_control.ttl = %q, want 5m. system=%s", got, root.Get("system").Raw)
		}
		if root.Get("system.2.cache_control").Exists() {
			t.Fatalf("system.2 must not receive cache_control from middle empty part. system=%s", root.Get("system").Raw)
		}

		if got := root.Get("messages.#").Int(); got != 1 {
			t.Fatalf("messages count = %d, want 1. out=%s", got, out)
		}
		if got := root.Get("messages.0.content.#").Int(); got != 3 {
			t.Fatalf("messages.0.content count = %d, want 3. content=%s", got, root.Get("messages.0.content").Raw)
		}
		if got := root.Get("messages.0.content.0.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("messages.0.content.0.cache_control.ttl = %q, want 1h. content=%s", got, root.Get("messages.0.content").Raw)
		}
		if got := root.Get("messages.0.content.1.cache_control.ttl").String(); got != "5m" {
			t.Fatalf("messages.0.content.1.cache_control.ttl = %q, want 5m. content=%s", got, root.Get("messages.0.content").Raw)
		}
		if root.Get("messages.0.content.2.cache_control").Exists() {
			t.Fatalf("messages.0.content.2 must not receive cache_control from middle empty part. content=%s", root.Get("messages.0.content").Raw)
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_InputFileAndToolOutputMedia(t *testing.T) {
	t.Run("raw base64 input_file infers pdf from filename", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": [
				{
					"role": "user",
					"content": [
						{"type": "input_text", "text": "Read PDF"},
						{"type": "input_file", "filename": "sample.pdf", "file_data": "JVBERi0xLjQK"}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		part := ojson.GetBytesNoCopy(out, "messages.0.content.1")
		if got := part.Get("type").String(); got != "document" {
			t.Fatalf("type = %q, want document. out=%s", got, out)
		}
		if got := part.Get("source.type").String(); got != "base64" {
			t.Fatalf("source.type = %q, want base64. out=%s", got, out)
		}
		if got := part.Get("source.media_type").String(); got != "application/pdf" {
			t.Fatalf("source.media_type = %q, want application/pdf. out=%s", got, out)
		}
		if got := part.Get("source.data").String(); got != "JVBERi0xLjQK" {
			t.Fatalf("source.data = %q, want JVBERi0xLjQK. out=%s", got, out)
		}
	})

	t.Run("raw base64 input_file infers pdf from magic prefix without filename", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": [
				{
					"role": "user",
					"content": [
						{"type": "input_file", "file_data": "JVBERi0xLjQK"}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		part := ojson.GetBytesNoCopy(out, "messages.0.content.0")
		if got := part.Get("source.media_type").String(); got != "application/pdf" {
			t.Fatalf("source.media_type = %q, want application/pdf. out=%s", got, out)
		}
	})

	t.Run("file_url input_file maps to Claude url document", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": [
				{
					"role": "user",
					"content": [
						{"type": "input_file", "file_url": "https://example.test/sample.pdf"}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		part := ojson.GetBytesNoCopy(out, "messages.0.content.0")
		if got := part.Get("type").String(); got != "document" || part.Get("source.type").String() != "url" || part.Get("source.url").String() != "https://example.test/sample.pdf" {
			t.Fatalf("unexpected url document part: %s. out=%s", part.Raw, out)
		}
	})

	t.Run("single-object and array text tool outputs preserve text for paired and standalone calls", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run"}]},
				{"type": "function_call", "call_id": "call_txt", "name": "echo", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_txt", "output": {"type": "text", "text": "paired text"}},
				{"type": "function_call_output", "call_id": "orphan_txt", "output": {"type": "text", "text": "standalone text"}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.2.content.0.content").String(); got != "paired text" {
			t.Fatalf("paired tool_result content = %q, want %q. out=%s", got, "paired text", out)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.2.content.1.text").String(); got != "standalone text" {
			t.Fatalf("standalone user text = %q, want %q. out=%s", got, "standalone text", out)
		}
	})

	t.Run("single-object function_call_output converts image and pdf", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Inspect"}]},
				{"type": "function_call", "call_id": "call_img", "name": "view_image", "arguments": "{}"},
				{"type": "function_call", "call_id": "call_pdf", "name": "read_pdf", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_img", "output": {"type": "input_image", "image_url": "data:image/png;base64,AA=="}},
				{"type": "function_call_output", "call_id": "call_pdf", "output": {"type": "input_file", "filename": "doc.pdf", "file_data": "JVBERi0xLjQK"}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		imgBlock := ojson.GetBytesNoCopy(out, "messages.2.content.0.content.0")
		if imgBlock.Get("type").String() != "image" || imgBlock.Get("source.media_type").String() != "image/png" || imgBlock.Get("source.data").String() != "AA==" {
			t.Fatalf("unexpected image tool_result block: %s. out=%s", imgBlock.Raw, out)
		}
		pdfBlock := ojson.GetBytesNoCopy(out, "messages.2.content.1.content.0")
		if pdfBlock.Get("type").String() != "document" || pdfBlock.Get("source.media_type").String() != "application/pdf" || pdfBlock.Get("source.data").String() != "JVBERi0xLjQK" {
			t.Fatalf("unexpected pdf tool_result block: %s. out=%s", pdfBlock.Raw, out)
		}
	})

	t.Run("raw base64 text/plain input_file decodes to Claude text document and rejects unsupported text subtypes", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": [
				{
					"role": "user",
					"content": [
						{"type": "input_file", "filename": "notes.txt", "file_data": "SGVsbG8gd29ybGQ="}
					]
				}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		part := ojson.GetBytesNoCopy(out, "messages.0.content.0")
		if part.Get("type").String() != "document" || part.Get("source.type").String() != "text" || part.Get("source.media_type").String() != "text/plain" || part.Get("source.data").String() != "Hello world" {
			t.Fatalf("unexpected text document part: %s. out=%s", part.Raw, out)
		}

		htmlRaw := []byte(`{
			"model": "claude-sonnet-4-6",
			"input": [
				{
					"role": "user",
					"content": [
						{"type": "input_file", "filename": "page.html", "file_data": "PGgxPkhpPC9oMT4="}
					]
				}
			]
		}`)
		_, htmlErr := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", htmlRaw, false)
		var unsupported *translatorcommon.UnsupportedPartError
		if !errors.As(htmlErr, &unsupported) || unsupported.Type != "input_file" || unsupported.StatusCode() != 400 {
			t.Fatalf("htmlErr = %v, want UnsupportedPartError{Type:\"input_file\"}", htmlErr)
		}
	})

	t.Run("rejects unsupported binary modalities instead of emitting octet-stream or base64 text", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      string
			wantType string
		}{
			{
				name:     "unknown binary input_file in user turn",
				raw:      `{"model":"claude-sonnet-4-6","input":[{"role":"user","content":[{"type":"input_file","filename":"blob.bin","file_data":"AAAA"}]}]}`,
				wantType: "input_file",
			},
			{
				name:     "array function_call_output audio",
				raw:      `{"model":"claude-sonnet-4-6","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call","call_id":"call_1","name":"rec","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`,
				wantType: "input_audio",
			},
			{
				name:     "mixed paired function_call_output text and audio",
				raw:      `{"model":"claude-sonnet-4-6","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call","call_id":"call_1","name":"rec","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"Recorded audio"},{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`,
				wantType: "input_audio",
			},
			{
				name:     "mixed standalone function_call_output text and audio",
				raw:      `{"model":"claude-sonnet-4-6","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call_output","call_id":"orphan_1","output":[{"type":"input_text","text":"Recorded audio"},{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`,
				wantType: "input_audio",
			},
			{
				name:     "object function_call_output audio",
				raw:      `{"model":"claude-sonnet-4-6","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call","call_id":"call_1","name":"rec","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}}]}`,
				wantType: "input_audio",
			},
			{
				name:     "object function_call_output unknown binary file",
				raw:      `{"model":"claude-sonnet-4-6","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call","call_id":"call_1","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":{"type":"input_file","filename":"blob.bin","file_data":"AAAA"}}]}`,
				wantType: "input_file",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-6", []byte(tc.raw), false)
				var unsupported *translatorcommon.UnsupportedPartError
				if !errors.As(err, &unsupported) || unsupported.Type != tc.wantType || unsupported.StatusCode() != 400 {
					t.Fatalf("err = %v, want UnsupportedPartError{Type:%q}", err, tc.wantType)
				}
			})
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_ToolOutputCacheControl(t *testing.T) {
	findToolResult := func(t *testing.T, out []byte, callID string) ojson.Result {
		t.Helper()
		var found ojson.Result
		ok := false
		ojson.GetBytesNoCopy(out, "messages").ForEach(func(_, msg ojson.Result) bool {
			msg.Get("content").ForEach(func(_, block ojson.Result) bool {
				if block.Get("type").String() == "tool_result" && block.Get("tool_use_id").String() == callID {
					found = block
					ok = true
					return false
				}
				return true
			})
			return !ok
		})
		if !ok {
			t.Fatalf("expected tool_result for %q. Output: %s", callID, string(out))
		}
		return found
	}

	assertNoInnerCacheControl := func(t *testing.T, toolResult ojson.Result, out []byte) {
		t.Helper()
		content := toolResult.Get("content")
		if !content.IsArray() {
			return
		}
		for i, part := range content.Array() {
			if part.Get("cache_control").Exists() {
				t.Fatalf("tool_result.content[%d] must not carry cache_control. Output: %s", i, string(out))
			}
		}
	}

	t.Run("function_call_output item-level cache_control", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run lookup"}]},
				{"type": "function_call", "call_id": "call_x", "name": "lookup", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_x", "output": "long tool output", "cache_control": {"type": "ephemeral"}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_x")
		if got := tr.Get("content").String(); got != "long tool output" {
			t.Fatalf("content = %q, want %q. Output: %s", got, "long tool output", string(out))
		}
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
	})

	t.Run("custom_tool_call_output item-level cache_control with ttl", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Patch file"}]},
				{"type": "custom_tool_call", "call_id": "call_c1", "name": "apply_patch", "input": "*** Begin Patch\n*** End Patch"},
				{"type": "custom_tool_call_output", "call_id": "call_c1", "output": "patched", "cache_control": {"type": "ephemeral", "ttl": "1h"}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_c1")
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
		if got := tr.Get("cache_control.ttl").String(); got != "1h" {
			t.Fatalf("tool_result cache_control.ttl = %q, want 1h. Output: %s", got, string(out))
		}
	})

	t.Run("function_call_output single text part cache_control hoisted", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run lookup"}]},
				{"type": "function_call", "call_id": "call_p1", "name": "lookup", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_p1", "output": [{"type": "input_text", "text": "part output", "cache_control": {"type": "ephemeral"}}]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_p1")
		if tr.Get("content").Type != ojson.String || tr.Get("content").String() != "part output" {
			t.Fatalf("expected collapsed string content %q, got %s. Output: %s", "part output", tr.Get("content").Raw, string(out))
		}
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
		assertNoInnerCacheControl(t, tr, out)
	})

	t.Run("function_call_output multi-part hoists last valid cache_control without inner markers", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run lookup"}]},
				{"type": "function_call", "call_id": "call_m1", "name": "lookup", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_m1", "output": [
					{"type": "input_text", "text": "part 1", "cache_control": {"type": "ephemeral", "ttl": "1h"}},
					{"type": "input_text", "text": "part 2", "cache_control": {"type": "ephemeral"}}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_m1")
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
		if tr.Get("cache_control.ttl").Exists() {
			t.Fatalf("expected last part cache_control without ttl to win. Output: %s", string(out))
		}
		assertNoInnerCacheControl(t, tr, out)
	})

	t.Run("function_call_output image part cache_control hoisted", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Capture"}]},
				{"type": "function_call", "call_id": "call_img", "name": "capture", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_img", "output": [
					{"type": "input_text", "text": "screenshot"},
					{"type": "input_image", "image_url": "https://example.com/pic.png", "cache_control": {"type": "ephemeral"}}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_img")
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
		assertNoInnerCacheControl(t, tr, out)
	})

	t.Run("function_call_output single structured object cache_control hoisted", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run"}]},
				{"type": "function_call", "call_id": "call_obj", "name": "run", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_obj", "output": {"type": "input_text", "text": "obj output", "cache_control": {"type": "ephemeral"}}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_obj")
		if got := tr.Get("content").String(); got != "obj output" {
			t.Fatalf("content = %q, want %q. Output: %s", got, "obj output", string(out))
		}
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
	})

	t.Run("part-level cache_control takes precedence over item-level", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run"}]},
				{"type": "function_call", "call_id": "call_prec", "name": "run", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_prec", "cache_control": {"type": "ephemeral", "ttl": "1h"}, "output": [
					{"type": "input_text", "text": "result", "cache_control": {"type": "ephemeral"}}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_prec")
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
		if tr.Get("cache_control.ttl").Exists() {
			t.Fatalf("part-level cache_control should win over item-level ttl. Output: %s", string(out))
		}
	})

	t.Run("invalid part-level cache_control falls back to valid item-level", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run"}]},
				{"type": "function_call", "call_id": "call_fb", "name": "run", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_fb", "cache_control": {"type": "ephemeral", "ttl": "1h"}, "output": [
					{"type": "input_text", "text": "result", "cache_control": {"type": "invalid"}}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_fb")
		if got := tr.Get("cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("tool_result cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
		if got := tr.Get("cache_control.ttl").String(); got != "1h" {
			t.Fatalf("tool_result cache_control.ttl = %q, want 1h. Output: %s", got, string(out))
		}
	})

	t.Run("invalid item-level cache_control is ignored", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Run"}]},
				{"type": "function_call", "call_id": "call_inv", "name": "run", "arguments": "{}"},
				{"type": "function_call_output", "call_id": "call_inv", "output": "ok", "cache_control": {"type": "invalid"}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tr := findToolResult(t, out, "call_inv")
		if tr.Get("cache_control").Exists() {
			t.Fatalf("invalid cache_control must not be attached. Output: %s", string(out))
		}
	})

	t.Run("standalone unpaired function_call_output preserves item and part cache_control", func(t *testing.T) {
		rawItem := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "function_call_output", "call_id": "orphan_item", "output": "seed context", "cache_control": {"type": "ephemeral"}}
			]
		}`)
		outItem, errItem := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", rawItem, false)
		if errItem != nil {
			t.Fatalf("unexpected error: %v", errItem)
		}
		if got := ojson.GetBytesNoCopy(outItem, "messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("standalone item cache_control.type = %q, want ephemeral. Output: %s", got, string(outItem))
		}

		rawPart := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "function_call_output", "call_id": "orphan_part", "output": [
					{"type": "input_text", "text": "seed 1", "cache_control": {"type": "ephemeral"}},
					{"type": "input_text", "text": "seed 2"}
				]}
			]
		}`)
		outPart, errPart := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", rawPart, false)
		if errPart != nil {
			t.Fatalf("unexpected error: %v", errPart)
		}
		if got := ojson.GetBytesNoCopy(outPart, "messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("standalone part[0] cache_control.type = %q, want ephemeral. Output: %s", got, string(outPart))
		}
		if ojson.GetBytesNoCopy(outPart, "messages.0.content.1.cache_control").Exists() {
			t.Fatalf("standalone part[1] should not have cache_control. Output: %s", string(outPart))
		}
	})

	t.Run("late orphan tool_result folded during repair preserves cache_control", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "start"}]},
				{"type": "function_call", "call_id": "call_late", "name": "lookup", "arguments": "{}"},
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "interrupted"}]},
				{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "ok"}]},
				{"type": "function_call_output", "call_id": "call_late", "output": "delayed output", "cache_control": {"type": "ephemeral"}}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		msgs := ojson.GetBytesNoCopy(out, "messages").Array()
		lastMsg := msgs[len(msgs)-1]
		if got := lastMsg.Get("role").String(); got != "user" {
			t.Fatalf("last message role = %q, want user. Output: %s", got, string(out))
		}
		if got := lastMsg.Get("content.0.type").String(); got != "text" {
			t.Fatalf("expected folded text block, got %q. Output: %s", got, string(out))
		}
		if got := lastMsg.Get("content.0.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("folded block cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
	})

	t.Run("standalone empty trailing part cache_control moves to preceding block", func(t *testing.T) {
		raw := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "function_call_output", "call_id": "orphan_blank", "output": [
					{"type": "input_text", "text": "visible seed"},
					{"type": "input_text", "text": "   ", "cache_control": {"type": "ephemeral"}}
				]}
			]
		}`)
		out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.text").String(); got != "visible seed" {
			t.Fatalf("content.0.text = %q, want %q. Output: %s", got, "visible seed", string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("content.0.cache_control.type = %q, want ephemeral. Output: %s", got, string(out))
		}
	})

	t.Run("standalone all-empty output preserves last valid part cache_control on placeholder", func(t *testing.T) {
		rawOnlyBlank := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "function_call_output", "call_id": "orphan_only_blank", "output": [
					{"type": "input_text", "text": "   ", "cache_control": {"type": "ephemeral"}}
				]}
			]
		}`)
		outOnlyBlank, errOnlyBlank := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", rawOnlyBlank, false)
		if errOnlyBlank != nil {
			t.Fatalf("unexpected error: %v", errOnlyBlank)
		}
		if got := ojson.GetBytesNoCopy(outOnlyBlank, "messages.0.content.0.text").String(); got != "Tool result was empty." {
			t.Fatalf("content.0.text = %q, want %q. Output: %s", got, "Tool result was empty.", string(outOnlyBlank))
		}
		if got := ojson.GetBytesNoCopy(outOnlyBlank, "messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("content.0.cache_control.type = %q, want ephemeral. Output: %s", got, string(outOnlyBlank))
		}

		rawPartWins := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "function_call_output", "call_id": "orphan_blank_prec", "cache_control": {"type": "ephemeral", "ttl": "1h"}, "output": [
					{"type": "input_text", "text": "", "cache_control": {"type": "ephemeral", "ttl": "1h"}},
					{"type": "input_text", "text": "   ", "cache_control": {"type": "ephemeral"}}
				]}
			]
		}`)
		outPartWins, errPartWins := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", rawPartWins, false)
		if errPartWins != nil {
			t.Fatalf("unexpected error: %v", errPartWins)
		}
		if got := ojson.GetBytesNoCopy(outPartWins, "messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("content.0.cache_control.type = %q, want ephemeral. Output: %s", got, string(outPartWins))
		}
		if ojson.GetBytesNoCopy(outPartWins, "messages.0.content.0.cache_control.ttl").Exists() {
			t.Fatalf("last valid blank part cache_control should win over item-level ttl. Output: %s", string(outPartWins))
		}

		rawInvalidPartFallback := []byte(`{
			"model": "claude-sonnet-5-5",
			"input": [
				{"type": "function_call_output", "call_id": "orphan_blank_fb", "cache_control": {"type": "ephemeral", "ttl": "1h"}, "output": [
					{"type": "input_text", "text": "   ", "cache_control": {"type": "invalid"}}
				]}
			]
		}`)
		outFallback, errFallback := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", rawInvalidPartFallback, false)
		if errFallback != nil {
			t.Fatalf("unexpected error: %v", errFallback)
		}
		if got := ojson.GetBytesNoCopy(outFallback, "messages.0.content.0.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("content.0.cache_control.ttl = %q, want 1h. Output: %s", got, string(outFallback))
		}
	})

	t.Run("non-part JSON output does not hoist domain cache_control field", func(t *testing.T) {
		cases := []struct {
			name   string
			output string
		}{
			{
				name:   "untyped JSON array element",
				output: `[{"id": 1, "cache_control": {"type": "ephemeral"}}]`,
			},
			{
				name:   "case-mismatched TEXT array element",
				output: `[{"type": "TEXT", "text": "record", "cache_control": {"type": "ephemeral"}}]`,
			},
			{
				name:   "case-mismatched TEXT object",
				output: `{"type": "TEXT", "text": "record", "cache_control": {"type": "ephemeral"}}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{
					"model": "claude-sonnet-5-5",
					"input": [
						{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Inspect"}]},
						{"type": "function_call", "call_id": "call_raw", "name": "inspect", "arguments": "{}"},
						{"type": "function_call_output", "call_id": "call_raw", "output": ` + tc.output + `}
					]
				}`)
				out, err := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", raw, false)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				tr := findToolResult(t, out, "call_raw")
				if tr.Get("cache_control").Exists() {
					t.Fatalf("non-part JSON payload must not be hoisted as Claude cache_control. Output: %s", string(out))
				}
			})
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_ToolChoiceNone(t *testing.T) {
	tools := `[{"type":"function","name":"ping","parameters":{"type":"object"}}]`
	cases := []struct {
		name           string
		request        string
		wantToolChoice string
		wantToolsCount int
	}{
		{
			name:           "string none with tools emits claude none",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","tools":` + tools + `,"tool_choice":"none"}`,
			wantToolChoice: `{"type":"none"}`,
			wantToolsCount: 1,
		},
		{
			name:           "object none with tools emits claude none",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","tools":` + tools + `,"tool_choice":{"type":"none"}}`,
			wantToolChoice: `{"type":"none"}`,
			wantToolsCount: 1,
		},
		{
			name:           "string none with parallel_tool_calls false omits disable_parallel_tool_use",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","parallel_tool_calls":false,"tools":` + tools + `,"tool_choice":"none"}`,
			wantToolChoice: `{"type":"none"}`,
			wantToolsCount: 1,
		},
		{
			name:           "string none without tools omits tool_choice",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","tool_choice":"none"}`,
			wantToolChoice: "",
			wantToolsCount: 0,
		},
		{
			name:           "string auto without tools omits tool_choice",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","tool_choice":"auto"}`,
			wantToolChoice: "",
			wantToolsCount: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, errTranslate := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-4-5", []byte(tc.request), false)
			if errTranslate != nil {
				t.Fatalf("unexpected translation error: %v", errTranslate)
			}
			if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantToolChoice {
				t.Fatalf("tool_choice = %q, want %q; out=%s", got, tc.wantToolChoice, string(out))
			}
			if got := len(ojson.GetBytesNoCopy(out, "tools").Array()); got != tc.wantToolsCount {
				t.Fatalf("tools count = %d, want %d; out=%s", got, tc.wantToolsCount, string(out))
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToClaude_ToolChoiceAllowedTools(t *testing.T) {
	declaredTools := `[
		{"type":"function","name":"get_weather","parameters":{"type":"object"}},
		{"type":"function","name":"delete_db","parameters":{"type":"object"}},
		{"type":"custom","name":"exec","description":"Run shell"},
		{"type":"namespace","name":"mcp__node_repl","tools":[{"type":"function","name":"js","parameters":{"type":"object"}}]},
		{"type":"web_search"}
	]`

	cases := []struct {
		name           string
		request        string
		toolSearch     bool
		wantToolChoice string
		wantTools      []string
	}{
		{
			name:           "flat required filters tools and sets any",
			request:        `{"model":"claude-sonnet-4-5","input":"Check weather","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"get_weather"}]}}`,
			wantToolChoice: `{"type":"any"}`,
			wantTools:      []string{"get_weather"},
		},
		{
			name:           "flat auto filters tools and sets auto",
			request:        `{"model":"claude-sonnet-4-5","input":"Check weather","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"get_weather"}]}}`,
			wantToolChoice: `{"type":"auto"}`,
			wantTools:      []string{"get_weather"},
		},
		{
			name:           "flat omitted mode defaults to auto",
			request:        `{"model":"claude-sonnet-4-5","input":"Check weather","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","tools":[{"type":"function","name":"get_weather"}]}}`,
			wantToolChoice: `{"type":"auto"}`,
			wantTools:      []string{"get_weather"},
		},
		{
			name:           "flat any mode maps to any and honors parallel_tool_calls false",
			request:        `{"model":"claude-sonnet-4-5","input":"Check weather","parallel_tool_calls":false,"tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"any","tools":[{"type":"function","name":"get_weather"}]}}`,
			wantToolChoice: `{"type":"any","disable_parallel_tool_use":true}`,
			wantTools:      []string{"get_weather"},
		},
		{
			name:           "flat none mode emits claude none without disable_parallel_tool_use",
			request:        `{"model":"claude-sonnet-4-5","input":"Check weather","parallel_tool_calls":false,"tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"none","tools":[{"type":"function","name":"get_weather"}]}}`,
			wantToolChoice: `{"type":"none"}`,
			wantTools:      []string{"get_weather"},
		},
		{
			name:           "nested allowed_tools shape works",
			request:        `{"model":"claude-sonnet-4-5","input":"Check weather","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"get_weather"}}]}}}`,
			wantToolChoice: `{"type":"any"}`,
			wantTools:      []string{"get_weather"},
		},
		{
			name:           "namespace custom and web_search entries match accurately",
			request:        `{"model":"claude-sonnet-4-5","input":"Run","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"custom","name":"exec"},{"type":"function","name":"js","namespace":"mcp__node_repl"},{"type":"web_search"}]}}`,
			wantToolChoice: `{"type":"auto"}`,
			wantTools:      []string{"exec", "mcp__node_repl__js", "web_search"},
		},
		{
			name:           "namespace type allows all tools in namespace",
			request:        `{"model":"claude-sonnet-4-5","input":"Run","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"namespace","name":"mcp__node_repl"}]}}`,
			wantToolChoice: `{"type":"auto"}`,
			wantTools:      []string{"mcp__node_repl__js"},
		},
		{
			name:           "empty allowed_tools fails closed",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","parallel_tool_calls":false,"tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[]}}`,
			wantToolChoice: "",
			wantTools:      nil,
		},
		{
			name:           "undeclared allowed_tools fails closed",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","parallel_tool_calls":false,"tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"missing_tool"}]}}`,
			wantToolChoice: "",
			wantTools:      nil,
		},
		{
			name:           "kind mismatch in allowed_tools fails closed",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"custom","name":"get_weather"}]}}`,
			wantToolChoice: "",
			wantTools:      nil,
		},
		{
			name:           "unknown mode fails closed",
			request:        `{"model":"claude-sonnet-4-5","input":"Hello","parallel_tool_calls":false,"tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"bogus","tools":[{"type":"function","name":"get_weather"}]}}`,
			wantToolChoice: "",
			wantTools:      nil,
		},
		{
			name:           "client tool_search entry matches when enabled",
			request:        `{"model":"claude-sonnet-4-5","input":"Search","tools":[{"type":"tool_search","execution":"client"},{"type":"function","name":"get_weather","parameters":{"type":"object"}}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"tool_search"}]}}`,
			toolSearch:     true,
			wantToolChoice: `{"type":"any"}`,
			wantTools:      []string{"tool_search"},
		},
		{
			name:           "known web_search_preview alias matches web_search",
			request:        `{"model":"claude-sonnet-4-5","input":"Search","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search_preview_2025_03_11"}]}}`,
			wantToolChoice: `{"type":"auto"}`,
			wantTools:      []string{"web_search"},
		},
		{
			name:           "unknown web_search_preview typo fails closed",
			request:        `{"model":"claude-sonnet-4-5","input":"Search","tools":` + declaredTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search_preview_typo"}]}}`,
			wantToolChoice: "",
			wantTools:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithClientToolSearch(context.Background(), tc.toolSearch)
			out, errTranslate := ConvertOpenAIResponsesRequestToClaudeWithCompatContext(ctx, "claude-sonnet-4-5", []byte(tc.request), false)
			if errTranslate != nil {
				t.Fatalf("unexpected translation error: %v", errTranslate)
			}
			if got := ojson.GetBytesNoCopy(out, "tool_choice").Raw; got != tc.wantToolChoice {
				t.Fatalf("tool_choice = %q, want %q; out=%s", got, tc.wantToolChoice, string(out))
			}
			var gotNames []string
			for _, item := range ojson.GetBytesNoCopy(out, "tools").Array() {
				gotNames = append(gotNames, item.Get("name").String())
			}
			if strings.Join(gotNames, ",") != strings.Join(tc.wantTools, ",") {
				t.Fatalf("tools = %v, want %v; out=%s", gotNames, tc.wantTools, string(out))
			}
		})
	}

	t.Run("allowed_tools filters historical tool_search_output tool_references consistently with tools", func(t *testing.T) {
		req := []byte(`{
			"model": "claude-sonnet-4-5",
			"tools": [
				{"type": "tool_search", "execution": "client"},
				{"type": "function", "name": "tool_a", "defer_loading": true, "parameters": {"type": "object"}},
				{"type": "function", "name": "tool_b", "defer_loading": true, "parameters": {"type": "object"}}
			],
			"tool_choice": {
				"type": "allowed_tools",
				"mode": "auto",
				"tools": [
					{"type": "tool_search"},
					{"type": "function", "name": "tool_a"}
				]
			},
			"input": [
				{"role": "user", "content": "Find tools"},
				{"type": "tool_search_call", "call_id": "call_ts_1", "execution": "client", "arguments": {"query": "tool"}},
				{
					"type": "tool_search_output",
					"call_id": "call_ts_1",
					"execution": "client",
					"tools": [
						{"type": "function", "name": "tool_a", "parameters": {"type": "object"}},
						{"type": "function", "name": "tool_b", "parameters": {"type": "object"}}
					]
				}
			]
		}`)
		ctx := WithClientToolSearch(context.Background(), true)
		out, errTranslate := ConvertOpenAIResponsesRequestToClaudeWithCompatContext(ctx, "claude-sonnet-4-5", req, false)
		if errTranslate != nil {
			t.Fatalf("unexpected translation error: %v", errTranslate)
		}
		var gotTools []string
		for _, item := range ojson.GetBytesNoCopy(out, "tools").Array() {
			gotTools = append(gotTools, item.Get("name").String())
		}
		if strings.Join(gotTools, ",") != "tool_search,tool_search_deferred_anchor,tool_a" {
			t.Fatalf("tools = %v, want [tool_search tool_search_deferred_anchor tool_a]; out=%s", gotTools, string(out))
		}
		var tr ojson.Result
		foundTR := false
		for _, msg := range ojson.GetBytesNoCopy(out, "messages").Array() {
			for _, blk := range msg.Get("content").Array() {
				if blk.Get("type").String() == "tool_result" && blk.Get("tool_use_id").String() == "call_ts_1" {
					tr = blk
					foundTR = true
				}
			}
		}
		if !foundTR {
			t.Fatalf("expected tool_result for call_ts_1; out=%s", string(out))
		}
		refs := tr.Get("content").Array()
		if len(refs) != 1 || refs[0].Get("type").String() != "tool_reference" || refs[0].Get("tool_name").String() != "tool_a" {
			t.Fatalf("tool_search_output tool_result content = %s, want single tool_reference for tool_a", tr.Get("content").Raw)
		}
	})
}

func TestConvertOpenAIResponsesRequestToClaude_CustomGrammarToolPreservesFormatInDescription(t *testing.T) {
	req := []byte(`{
		"model": "claude-sonnet-5-5",
		"tools": [
			{"type": "custom", "name": "codemode", "description": "Execute code.", "format": {"type": "grammar", "syntax": "regex", "definition": "^[a-z]+$"}},
			{"type": "custom", "name": "plain_custom", "description": "Plain custom tool."}
		],
		"input": "run it"
	}`)
	out, errTranslate := ConvertOpenAIResponsesRequestToClaude("claude-sonnet-5-5", req, false)
	if errTranslate != nil {
		t.Fatalf("unexpected error: %v", errTranslate)
	}
	codemode := ojson.GetBytesNoCopy(out, "tools.0")
	desc := codemode.Get("description").String()
	for _, want := range []string{"Execute code.", "JSON object", "Input grammar (regex):", "^[a-z]+$"} {
		if !strings.Contains(desc, want) {
			t.Errorf("claude codemode description = %q, want substring %q", desc, want)
		}
	}
	if codemode.Get("input_schema.properties.input.type").String() != "string" {
		t.Fatalf("claude codemode input_schema = %s", codemode.Get("input_schema").Raw)
	}
	plain := ojson.GetBytesNoCopy(out, "tools.1")
	if got := plain.Get("description").String(); got != "Plain custom tool." {
		t.Errorf("claude plain custom description = %q, want %q", got, "Plain custom tool.")
	}
}

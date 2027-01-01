package helps

import (
	"bytes"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAntigravityCompactionSealAndUnseal(t *testing.T) {
	summary := "This is a test summary of the previous turns with ANSI: \x1b[31mred\x1b[0m and quotes \"hello\" and newlines \n line2."
	model := "gemini-3.7-flash"

	capsule, errSeal := SealAntigravityCompaction(summary, model)
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction failed: %v", errSeal)
	}

	if !strings.HasPrefix(capsule, antigravityCompactionCapsulePrefix) {
		t.Fatalf("capsule missing expected prefix: %s", capsule)
	}

	gotSummary, errUnseal := UnsealAntigravityCompaction(capsule)
	if errUnseal != nil {
		t.Fatalf("UnsealAntigravityCompaction failed: %v", errUnseal)
	}

	if gotSummary != summary {
		t.Fatalf("summary mismatch: got %q, want %q", gotSummary, summary)
	}

	// Test tampered capsule
	tampered := capsule[:len(capsule)-4] + "AAAA"
	_, errTampered := UnsealAntigravityCompaction(tampered)
	if errTampered == nil {
		t.Fatal("expected error when decrypting tampered capsule, got nil")
	}

	// Test invalid prefix
	_, errPrefix := UnsealAntigravityCompaction("invalid-prefix:abc")
	if errPrefix == nil {
		t.Fatal("expected error for invalid prefix, got nil")
	}
}

func TestAntigravityCompactionPersistentSecretAcrossAccountSwitch(t *testing.T) {
	// 1. Account A seals a capsule using the fixed secret
	capsule, errSeal := SealAntigravityCompaction("State before account failover", "gemini-3.7-flash")
	if errSeal != nil {
		t.Fatalf("seal before failover: %v", errSeal)
	}

	// 2. Account failover: account switches, capsule must successfully unseal without being bound to old account ID
	summaryAfterSwitch, errUnseal := UnsealAntigravityCompaction(capsule)
	if errUnseal != nil {
		t.Fatalf("failed to unseal capsule after account switch: %v", errUnseal)
	}
	if summaryAfterSwitch != "State before account failover" {
		t.Fatalf("summary mismatch after failover: got %q, want 'State before account failover'", summaryAfterSwitch)
	}
}

func TestPrepareAntigravityCompactionSummaryPayload(t *testing.T) {
	payload := []byte(`{
		"model": "gemini-3.7-flash",
		"stream": true,
		"tools": [{"type": "function", "name": "bash"}],
		"tool_choice": "auto",
		"previous_response_id": "resp-old",
		"text": {
			"format": {
				"type": "json_schema",
				"name": "strict_bool",
				"strict": true,
				"schema": {"type": "object", "properties": {"ok": {"type": "boolean"}}, "required": ["ok"], "additionalProperties": false}
			}
		},
		"input": [
			{"type": "additional_tools", "tools": [{"type": "function", "name": "exec_command"}]},
			{"type": "configuration_update", "instructions": "Be brief"},
			{"type": "message", "role": "user", "content": "hi"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "hello"}]},
			{"type": "compaction_trigger"}
		]
	}`)

	prepared := PrepareAntigravityCompactionSummaryPayload(payload, "gemini-3.7-flash")

	if !json.Valid(prepared) {
		t.Fatalf("prepared payload is not valid JSON: %s", string(prepared))
	}
	if ojson.GetBytes(prepared, "stream").Bool() {
		t.Fatal("expected stream to be false")
	}
	if ojson.GetBytes(prepared, "tools").Exists() {
		t.Fatal("expected tools to be removed")
	}
	if ojson.GetBytes(prepared, "tool_choice").Exists() {
		t.Fatal("expected tool_choice to be removed")
	}
	if ojson.GetBytes(prepared, "previous_response_id").Exists() {
		t.Fatal("expected previous_response_id to be removed")
	}
	if ojson.GetBytes(prepared, "text").Exists() {
		t.Fatal("expected text format constraints to be removed")
	}

	input := ojson.GetBytes(prepared, "input").Array()
	if len(input) != 3 {
		t.Fatalf("expected 3 items in input, got %d", len(input))
	}

	for _, item := range input {
		if item.Get("type").String() == "compaction_trigger" {
			t.Fatal("compaction_trigger must be removed from summary payload")
		}
		if item.Get("type").String() == "additional_tools" {
			t.Fatal("additional_tools must be removed from summary payload")
		}
		if item.Get("type").String() == "configuration_update" {
			t.Fatal("configuration_update must be removed from summary payload")
		}
	}

	lastItem := input[len(input)-1]
	if lastItem.Get("role").String() != "user" {
		t.Fatalf("expected last turn to be role 'user', got %s", lastItem.Get("role").String())
	}
}

func TestPrepareAntigravityCompactionSummaryPayload_StringInputWithControlChars(t *testing.T) {
	rawJSON := `{"model":"gemini-3.7-flash","input":"before\u001b[31mafter\nnewline and \"quotes\""}`
	if !json.Valid([]byte(rawJSON)) {
		t.Fatal("test rawJSON must be valid JSON")
	}

	prepared := PrepareAntigravityCompactionSummaryPayload([]byte(rawJSON), "gemini-3.7-flash")
	if !json.Valid(prepared) {
		t.Fatalf("prepared output with control chars must be valid JSON, got: %s", string(prepared))
	}

	input := ojson.GetBytes(prepared, "input").Array()
	if len(input) != 2 {
		t.Fatalf("expected 2 items in input for string input, got %d", len(input))
	}

	gotText := input[0].Get("content.0.text").String()
	wantText := "before\x1b[31mafter\nnewline and \"quotes\""
	if gotText != wantText {
		t.Fatalf("string input was truncated or corrupted: got %q, want %q", gotText, wantText)
	}
	if input[1].Get("role").String() != "user" {
		t.Fatalf("expected second item to be user summary prompt, got %s", input[1].Get("role").String())
	}
}

func TestExpandAntigravityCompactionCapsules(t *testing.T) {
	originalSummary := "Previous work done with \x1b[32mcontrol chars\x1b[0m and quotes: \"test\""
	capsule, errSeal := SealAntigravityCompaction(originalSummary, "gemini-3.7-flash")
	if errSeal != nil {
		t.Fatalf("seal: %v", errSeal)
	}

	payload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": "` + capsule + `"},
			{"type": "message", "role": "user", "content": "next task"}
		]
	}`)

	expanded, errExpand := ExpandAntigravityCompactionCapsules(payload)
	if errExpand != nil {
		t.Fatalf("ExpandAntigravityCompactionCapsules failed: %v", errExpand)
	}
	if !json.Valid(expanded) {
		t.Fatalf("expanded payload is not valid JSON: %s", string(expanded))
	}

	input := ojson.GetBytes(expanded, "input").Array()
	if len(input) != 2 {
		t.Fatalf("expected 2 items, got %d", len(input))
	}

	firstItem := input[0]
	if firstItem.Get("type").String() != "message" {
		t.Fatalf("expected first item type 'message', got %s", firstItem.Get("type").String())
	}
	if firstItem.Get("role").String() != "developer" {
		t.Fatalf("expected first item role 'developer', got %s", firstItem.Get("role").String())
	}
	expandedText := firstItem.Get("content.0.text").String()
	if !strings.Contains(expandedText, originalSummary) {
		t.Fatalf("expected original summary preserved without corruption, got: %q", expandedText)
	}

	// Test invalid capsule returns error
	badPayload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": "cpa-ag-compact-v1:corrupted"},
			{"type": "message", "role": "user", "content": "next task"}
		]
	}`)
	_, errBad := ExpandAntigravityCompactionCapsules(badPayload)
	if errBad == nil {
		t.Fatal("expected error for corrupted capsule, got nil")
	}
}

func TestExtractAntigravitySummaryText_ReasoningBeforeMessage(t *testing.T) {
	// Responses format where output.0 is reasoning and output.1 is the actual message
	resp := []byte(`{
		"output": [
			{
				"type": "reasoning",
				"summary": [{"type": "summary_text", "text": "thinking..."}]
			},
			{
				"type": "message",
				"role": "assistant",
				"content": [
					{"type": "output_text", "text": "This is the actual summary text."}
				]
			}
		]
	}`)

	text, err := ExtractAntigravitySummaryText(resp)
	if err != nil {
		t.Fatalf("ExtractAntigravitySummaryText failed: %v", err)
	}
	if text != "This is the actual summary text." {
		t.Fatalf("expected actual summary text, got %q", text)
	}

	// Empty output must return an error rather than placeholder
	emptyResp := []byte(`{"output": [{"type": "reasoning"}]}`)
	_, errEmpty := ExtractAntigravitySummaryText(emptyResp)
	if errEmpty == nil {
		t.Fatal("expected error when no summary text exists, got nil")
	}
}

func TestExtractAntigravitySummaryText_ResponseCandidatesFallback(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    string
		wantErr bool
	}{
		{
			name: "null response.candidates falls back to top-level candidates",
			payload: `{
				"response": {"candidates": null},
				"candidates": [
					{"content": {"parts": [{"thought": true, "text": "internal"}, {"text": "Top-level summary."}]}}
				]
			}`,
			want: "Top-level summary.",
		},
		{
			name: "non-array response.candidates falls back to top-level candidates",
			payload: `{
				"response": {"candidates": {}},
				"candidates": [
					{"content": {"parts": [{"text": "Fallback from object."}]}}
				]
			}`,
			want: "Fallback from object.",
		},
		{
			name: "response.candidates array takes precedence over top-level candidates",
			payload: `{
				"response": {"candidates": [{"content": {"parts": [{"text": "Nested summary."}]}}]},
				"candidates": [{"content": {"parts": [{"text": "Top-level summary."}]}}]
			}`,
			want: "Nested summary.",
		},
		{
			name:    "null response.candidates without top-level candidates errors",
			payload: `{"response": {"candidates": null}}`,
			wantErr: true,
		},
		{
			name: "explicit empty response.candidates array does not fall back",
			payload: `{
				"response": {"candidates": []},
				"candidates": [{"content": {"parts": [{"text": "Top-level summary."}]}}]
			}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, errExtract := ExtractAntigravitySummaryText([]byte(tc.payload))
			if tc.wantErr {
				if errExtract == nil {
					t.Fatalf("expected error, got summary %q", got)
				}
				return
			}
			if errExtract != nil {
				t.Fatalf("ExtractAntigravitySummaryText failed: %v", errExtract)
			}
			if got != tc.want {
				t.Fatalf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildAntigravityCompactionResponseAndChunks_ValidJSON(t *testing.T) {
	respJSON := BuildAntigravityCompactionResponse("gemini-3.7-flash", "cpa-ag-compact-v1:abc", 10, 20, 30)
	if !json.Valid(respJSON) {
		t.Fatalf("BuildAntigravityCompactionResponse produced invalid JSON: %s", string(respJSON))
	}

	chunks := BuildAntigravityCompactionStreamChunks("gemini-3.7-flash", "cpa-ag-compact-v1:abc", 10, 20, 30)
	if len(chunks) != 5 {
		t.Fatalf("expected 5 SSE frames, got %d", len(chunks))
	}
	for i, chunk := range chunks {
		lines := strings.Split(string(chunk), "\n")
		var dataLine string
		for _, line := range lines {
			if strings.HasPrefix(line, "data: ") {
				dataLine = strings.TrimPrefix(line, "data: ")
				break
			}
		}
		if dataLine == "" || !json.Valid([]byte(dataLine)) {
			t.Fatalf("chunk[%d] data payload is not valid JSON: %q", i, dataLine)
		}
	}
}

func TestExpandResponsesCompactionCapsulesAndBuildFromSummary(t *testing.T) {
	summaryPayload := []byte(`{
		"id": "resp_sum",
		"object": "response",
		"status": "completed",
		"output": [
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "text", "text": "Summary with text part."}]
			}
		],
		"usage": {
			"input_tokens": 20,
			"output_tokens": 8,
			"total_tokens": 28,
			"input_tokens_details": {"cached_tokens": 5},
			"output_tokens_details": {"reasoning_tokens": 2}
		}
	}`)

	compactionResp, errBuild := BuildResponsesCompactionResponseFromSummary("kimi-k3", summaryPayload)
	if errBuild != nil {
		t.Fatalf("BuildResponsesCompactionResponseFromSummary failed: %v", errBuild)
	}
	if got := ojson.GetBytes(compactionResp, "usage.input_tokens_details.cached_tokens").Int(); got != 5 {
		t.Fatalf("cached_tokens = %d, want 5", got)
	}
	if got := ojson.GetBytes(compactionResp, "usage.output_tokens_details.reasoning_tokens").Int(); got != 2 {
		t.Fatalf("reasoning_tokens = %d, want 2", got)
	}

	chunks, errChunks := BuildResponsesCompactionStreamChunksFromResponse("kimi-k3", compactionResp)
	if errChunks != nil {
		t.Fatalf("BuildResponsesCompactionStreamChunksFromResponse failed: %v", errChunks)
	}
	if len(chunks) != 5 {
		t.Fatalf("len(chunks) = %d, want 5", len(chunks))
	}

	capsule := ojson.GetBytes(compactionResp, "output.0.encrypted_content").String()
	rawReq := []byte(`{"input":[{"type":"compaction","encrypted_content":"foreign"},{"type":"compaction","encrypted_content":"` + capsule + `"},{"type":"compaction_trigger"}]}`)
	req := cliproxyexecutor.Request{Payload: rawReq}
	opts := cliproxyexecutor.Options{OriginalRequest: rawReq}
	if !HasResponsesCompactionTriggerRequest(req, opts) {
		t.Fatal("expected HasResponsesCompactionTriggerRequest to be true")
	}
	if errExpand := ExpandResponsesCompactionCapsules(&req, &opts, "kimi"); errExpand != nil {
		t.Fatalf("ExpandResponsesCompactionCapsules failed: %v", errExpand)
	}
	items := ojson.GetBytes(req.Payload, "input").Array()
	if len(items) != 2 || items[0].Get("role").String() != "developer" || !strings.Contains(items[0].Get("content.0.text").String(), "Summary with text part.") {
		t.Fatalf("unexpected expanded input: %s", req.Payload)
	}

	incompletePayload := []byte(`{
		"id": "resp_inc",
		"object": "response",
		"status": "incomplete",
		"incomplete_details": {"reason": "max_output_tokens"},
		"output": [
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "Truncated summary"}]
			}
		]
	}`)
	if _, errInc := BuildResponsesCompactionResponseFromSummary("kimi-k3", incompletePayload); errInc == nil {
		t.Fatal("expected error for incomplete summary response, got nil")
	}
}

func TestExpandRecognizedResponsesCompactionCapsules_PreservesForeign(t *testing.T) {
	capsule, errSeal := SealAntigravityCompaction("Sealed CPA summary.", "claude-sonnet-4-6")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction failed: %v", errSeal)
	}

	rawReq := []byte(`{"input":[{"id":"cmp_ag_compact_1","type":"compaction","encrypted_content":"` + capsule + `"},{"id":"cmp_openai_1","type":"compaction","encrypted_content":"gAAAAABopenai-native"},{"type":"message","role":"user","content":"next"}]}`)
	req := cliproxyexecutor.Request{Payload: rawReq}
	opts := cliproxyexecutor.Options{OriginalRequest: rawReq}
	if errExpand := ExpandRecognizedResponsesCompactionCapsules(&req, &opts); errExpand != nil {
		t.Fatalf("ExpandRecognizedResponsesCompactionCapsules failed: %v", errExpand)
	}
	for _, target := range [][]byte{req.Payload, opts.OriginalRequest} {
		items := ojson.GetBytes(target, "input").Array()
		if len(items) != 3 {
			t.Fatalf("input len = %d, want 3; payload=%s", len(items), target)
		}
		if items[0].Get("type").String() != "message" || items[0].Get("role").String() != "developer" || !strings.Contains(items[0].Get("content.0.text").String(), "Sealed CPA summary.") {
			t.Fatalf("items[0] not expanded: %s", items[0].Raw)
		}
		if items[1].Get("type").String() != "compaction" || items[1].Get("encrypted_content").String() != "gAAAAABopenai-native" {
			t.Fatalf("native compaction item not preserved at items[1]: %s", items[1].Raw)
		}
	}

	badReq := cliproxyexecutor.Request{Payload: []byte(`{"input":[{"id":"cmp_ag_compact_1","type":"compaction","encrypted_content":"cpa-ag-compact-v1:invalid"}]}`)}
	badOpts := cliproxyexecutor.Options{}
	if errBad := ExpandRecognizedResponsesCompactionCapsules(&badReq, &badOpts); errBad == nil {
		t.Fatal("expected error for corrupted CPA compaction capsule, got nil")
	}
}

func TestAntigravityCompactionIDsAreDistinctAndStableWithinStream(t *testing.T) {
	seen := make(map[string]bool)
	check := func(id string) {
		t.Helper()
		if id == "" || seen[id] {
			t.Fatalf("missing or duplicate compaction ID: %q", id)
		}
		seen[id] = true
	}
	for range 32 {
		response := ojson.ParseBytes(BuildAntigravityCompactionResponse("model", "capsule", 0, 0, 0))
		check(response.Get("id").String())
		check(response.Get("output.0.id").String())
		frames := BuildAntigravityCompactionStreamChunks("model", "capsule", 0, 0, 0)
		created := ojson.ParseBytes(JSONPayload(bytes.SplitN(frames[0], []byte("\n"), 3)[1])).Get("response.id").String()
		added := ojson.ParseBytes(JSONPayload(bytes.SplitN(frames[2], []byte("\n"), 3)[1])).Get("item.id").String()
		check(created)
		check(added)
		completed := ojson.ParseBytes(JSONPayload(bytes.SplitN(frames[4], []byte("\n"), 3)[1]))
		if completed.Get("response.id").String() != created || completed.Get("response.output.0.id").String() != added {
			t.Fatal("streamed compaction IDs changed before completion")
		}
	}
}

func TestExtractAntigravitySummaryText_RejectsWhitespaceOnly(t *testing.T) {
	blankCases := []struct {
		name    string
		payload string
	}{
		{
			name:    "responses_output_text_blank",
			payload: "{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\" \\n\\t \"}]}]}",
		},
		{
			name:    "responses_string_content_blank",
			payload: "{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":\"  \\n  \"}]}",
		},
		{
			name:    "responses_multipart_blank",
			payload: "{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"   \"},{\"type\":\"text\",\"text\":\"\\n\\t\"}]}]}",
		},
		{
			name:    "gemini_response_candidates_blank",
			payload: "{\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\" \\n \"}]}}]}}",
		},
		{
			name:    "gemini_candidates_blank",
			payload: "{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"\\t\\r\\n\"}]}}]}",
		},
		{
			name:    "claude_content_blank",
			payload: "{\"content\":[{\"type\":\"text\",\"text\":\" \\n \"}]}",
		},
		{
			name:    "openai_chat_blank",
			payload: "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\" \\t\\n \"}}]}",
		},
	}

	for _, tc := range blankCases {
		t.Run(tc.name, func(t *testing.T) {
			got, errExtract := ExtractAntigravitySummaryText([]byte(tc.payload))
			if errExtract == nil {
				t.Fatalf("expected error for whitespace-only summary, got %q", got)
			}
		})
	}

	validResp := []byte("{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"   \"},{\"type\":\"output_text\",\"text\":\"Non-blank summary.\"}]}]}")
	got, errValid := ExtractAntigravitySummaryText(validResp)
	if errValid != nil {
		t.Fatalf("ExtractAntigravitySummaryText(valid) error = %v", errValid)
	}
	if got != "   \nNon-blank summary." {
		t.Fatalf("summary = %q, want %q", got, "   \nNon-blank summary.")
	}
}

func TestValidateResponsesCompactionSummaryStatus_RejectsNonSummaryItems(t *testing.T) {
	rejected := []struct {
		name    string
		payload string
	}{
		{
			name:    "function_call_only",
			payload: "{\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"read_file\",\"arguments\":\"{}\"}]}",
		},
		{
			name:    "message_and_function_call",
			payload: "{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Let me check.\"}]},{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"read_file\",\"arguments\":\"{}\"}]}",
		},
		{
			name:    "wrapped_response_output_function_call",
			payload: "{\"status\":\"completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"custom_tool_call\",\"call_id\":\"c1\",\"name\":\"apply_patch\",\"input\":\"\"}]}}",
		},
		{
			name:    "output_item_bool_status",
			payload: "{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"status\":false,\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary.\"}]}]}",
		},
		{
			name:    "output_item_numeric_status",
			payload: "{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"status\":123,\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary.\"}]}]}",
		},
		{
			name:    "output_item_object_status",
			payload: "{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"status\":{\"ok\":true},\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary.\"}]}]}",
		},
		{
			name:    "output_item_null_status",
			payload: "{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"status\":null,\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary.\"}]}]}",
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if errStatus := ValidateResponsesCompactionSummaryStatus([]byte(tc.payload)); errStatus == nil {
				t.Fatalf("expected non-summary output item to fail validation")
			}
		})
	}

	valid := []byte("{\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"status\":\"completed\"},{\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary.\"}]}]}")
	if errStatus := ValidateResponsesCompactionSummaryStatus(valid); errStatus != nil {
		t.Fatalf("ValidateResponsesCompactionSummaryStatus(valid) error = %v", errStatus)
	}
}

func TestExtractAntigravitySummaryText_RejectsNonStringTextFields(t *testing.T) {
	nonStringCases := []struct {
		name    string
		payload string
	}{
		{
			name:    "responses_bool_text",
			payload: "{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":false}]}]}",
		},
		{
			name:    "responses_number_text",
			payload: "{\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":123}]}]}",
		},
		{
			name:    "gemini_bool_text",
			payload: "{\"candidates\":[{\"content\":{\"parts\":[{\"text\":true}]}}]}",
		},
		{
			name:    "claude_bool_text",
			payload: "{\"content\":[{\"type\":\"text\",\"text\":false}]}",
		},
		{
			name:    "openai_chat_array_content",
			payload: "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"x\"}]}}]}",
		},
		{
			name:    "openai_chat_object_content",
			payload: "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":{\"nested\":\"x\"}}}]}",
		},
		{
			name:    "openai_chat_bool_content",
			payload: "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":false}}]}",
		},
	}

	for _, tc := range nonStringCases {
		t.Run(tc.name, func(t *testing.T) {
			got, errExtract := ExtractAntigravitySummaryText([]byte(tc.payload))
			if errExtract == nil {
				t.Fatalf("expected error for non-string text field, got %q", got)
			}
		})
	}
}

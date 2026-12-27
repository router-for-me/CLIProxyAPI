package common

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestHasAntigravityResponsePayload(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		// Non-terminal / unspecified finish reasons must not count as real output.
		{
			name:    "camel finishReason FINISH_REASON_UNSPECIFIED",
			payload: `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
			want:    false,
		},
		{
			name:    "snake finish_reason FINISH_REASON_UNSPECIFIED",
			payload: `{"response":{"candidates":[{"finish_reason":"FINISH_REASON_UNSPECIFIED"}]}}`,
			want:    false,
		},
		{
			name:    "camel finishReason zero string",
			payload: `{"response":{"candidates":[{"finishReason":"0"}]}}`,
			want:    false,
		},
		{
			name:    "snake finish_reason zero string",
			payload: `{"candidates":[{"finish_reason":" 0 "}]}`,
			want:    false,
		},
		{
			name:    "numeric finishReason zero",
			payload: `{"response":{"candidates":[{"finishReason":0}]}}`,
			want:    false,
		},
		{
			name:    "camel finishReason CONTINUATION",
			payload: `{"response":{"candidates":[{"finishReason":"CONTINUATION"}]}}`,
			want:    false,
		},
		{
			name:    "snake finish_reason continuation lowercase",
			payload: `{"response":{"candidates":[{"finish_reason":"continuation"}]}}`,
			want:    false,
		},
		{
			name:    "null and non-scalar finishReason",
			payload: `{"response":{"candidates":[{"finishReason":null,"finish_reason":false}]}}`,
			want:    false,
		},
		{
			name:    "camel non-scalar finishReason boolean",
			payload: `{"response":{"candidates":[{"finishReason":false}]}}`,
			want:    false,
		},
		// Terminal finish reasons in camelCase and snake_case count as output.
		{
			name:    "camel finishReason STOP",
			payload: `{"response":{"candidates":[{"finishReason":"STOP"}]}}`,
			want:    true,
		},
		{
			name:    "snake finish_reason STOP wrapped",
			payload: `{"response":{"candidates":[{"finish_reason":"STOP"}]}}`,
			want:    true,
		},
		{
			name:    "snake finish_reason MAX_TOKENS unwrapped",
			payload: `{"candidates":[{"finish_reason":"MAX_TOKENS"}]}`,
			want:    true,
		},
		{
			name:    "unspecified camel finishReason does not shadow terminal snake finish_reason",
			payload: `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED","finish_reason":"STOP"}]}}`,
			want:    true,
		},
		// Grounding metadata in camelCase and snake_case.
		{
			name:    "camel groundingMetadata groundingChunks",
			payload: `{"response":{"candidates":[{"groundingMetadata":{"groundingChunks":[{"web":{"title":"source"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "snake grounding_metadata grounding_chunks wrapped",
			payload: `{"response":{"candidates":[{"grounding_metadata":{"grounding_chunks":[{"web":{"title":"source"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "snake grounding_metadata grounding_chunks unwrapped",
			payload: `{"candidates":[{"grounding_metadata":{"grounding_chunks":[{"web":{"title":"source"}}]}}]}`,
			want:    true,
		},
		{
			name:    "null groundingMetadata does not shadow snake grounding_metadata",
			payload: `{"response":{"candidates":[{"groundingMetadata":null,"grounding_metadata":{"grounding_chunks":[{"web":{"title":"source"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "empty snake grounding_chunks",
			payload: `{"response":{"candidates":[{"grounding_metadata":{"grounding_chunks":[]}}]}}`,
			want:    false,
		},
		// Usage metadata in camelCase and snake_case.
		{
			name:    "snake response.usage_metadata candidates_token_count",
			payload: `{"response":{"usage_metadata":{"prompt_token_count":100,"candidates_token_count":3}}}`,
			want:    true,
		},
		{
			name:    "snake top-level usage_metadata thoughts_token_count",
			payload: `{"usage_metadata":{"prompt_token_count":100,"thoughts_token_count":2}}`,
			want:    true,
		},
		{
			name:    "snake usage_metadata prompt tokens only",
			payload: `{"response":{"usage_metadata":{"prompt_token_count":100,"candidates_token_count":0,"thoughts_token_count":0}}}`,
			want:    false,
		},
		{
			name:    "null usageMetadata does not shadow snake usage_metadata",
			payload: `{"response":{"usageMetadata":null,"usage_metadata":{"candidates_token_count":1}}}`,
			want:    true,
		},
		// Structured part fields must require JSON object rather than Exists().
		{
			name:    "empty part with null functionCall",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"text":"","functionCall":null}]}}]}}`,
			want:    false,
		},
		{
			name:    "empty part with null function_call",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"text":"","function_call":null}]}}]}}`,
			want:    false,
		},
		{
			name:    "empty part with null fileData and file_data",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"fileData":null,"file_data":null}]}}]}}`,
			want:    false,
		},
		{
			name:    "empty part with null executableCode and executable_code",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"executableCode":null,"executable_code":null}]}}]}}`,
			want:    false,
		},
		{
			name:    "empty part with null codeExecutionResult and code_execution_result",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"codeExecutionResult":null,"code_execution_result":null}]}}]}}`,
			want:    false,
		},
		{
			name:    "empty part with non-object scalar structured fields",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"functionCall":"invalid","fileData":false,"executableCode":[],"codeExecutionResult":123}]}}]}}`,
			want:    false,
		},
		{
			name:    "part with object functionCall",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with object function_call",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"function_call":{"name":"read"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with object fileData",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"fileData":{"fileUri":"gs://bucket/a"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with object file_data",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"file_data":{"file_uri":"gs://bucket/a"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with object executableCode",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"executableCode":{"code":"print(1)"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with object executable_code",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"executable_code":{"code":"print(1)"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with object codeExecutionResult",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"codeExecutionResult":{"outcome":"OUTCOME_OK"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with object code_execution_result",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"code_execution_result":{"outcome":"OUTCOME_OK"}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with null inlineData",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"inlineData":null,"inline_data":null}]}}]}}`,
			want:    false,
		},
		{
			name:    "part with visible snake inline_data",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"inline_data":{"mime_type":"image/png","data":"AA=="}}]}}]}}`,
			want:    true,
		},
		{
			name:    "part with thought snake inline_data",
			payload: `{"response":{"candidates":[{"content":{"parts":[{"thought":true,"inline_data":{"mime_type":"image/png","data":"AA=="}}]}}]}}`,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !ojson.ValidBytes([]byte(tt.payload)) {
				t.Fatalf("test fixture is not valid JSON: %s", tt.payload)
			}
			if got := HasAntigravityResponsePayload([]byte(tt.payload)); got != tt.want {
				t.Fatalf("HasAntigravityResponsePayload(%s) = %v, want %v", tt.payload, got, tt.want)
			}
		})
	}
}

func TestMergeAdjacentGeminiContents(t *testing.T) {
	t.Run("empty and single item", func(t *testing.T) {
		if got := MergeAdjacentGeminiContents(nil); len(got) != 0 {
			t.Fatalf("expected 0 items, got %d", len(got))
		}
		single := [][]byte{[]byte(`{"role":"user","parts":[{"text":"hello"}]}`)}
		if got := MergeAdjacentGeminiContents(single); len(got) != 1 {
			t.Fatalf("expected 1 item, got %d", len(got))
		}
	})

	t.Run("merges consecutive user turns", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"user","parts":[{"text":"first prompt"}]}`),
			[]byte(`{"role":"user","parts":[{"text":"<system-reminder>rule 1</system-reminder>"}]}`),
			[]byte(`{"role":"user","parts":[{"text":"<system-reminder>rule 2</system-reminder>"}]}`),
			[]byte(`{"role":"model","parts":[{"text":"assistant answer"}]}`),
			[]byte(`{"role":"user","parts":[{"text":"follow-up"}]}`),
		}

		merged := MergeAdjacentGeminiContents(contents)
		if len(merged) != 3 {
			t.Fatalf("expected 3 merged turns, got %d: %s", len(merged), JoinRawArray(merged))
		}

		// Turn 0: user with 3 parts
		turn0 := util.ParseGJSONBytesNoCopy(merged[0])
		if turn0.Get("role").String() != "user" {
			t.Fatalf("expected role user, got %s", turn0.Get("role").String())
		}
		parts0 := turn0.Get("parts").Array()
		if len(parts0) != 3 {
			t.Fatalf("expected 3 parts in turn 0, got %d", len(parts0))
		}
		if parts0[0].Get("text").String() != "first prompt" ||
			parts0[1].Get("text").String() != "<system-reminder>rule 1</system-reminder>" ||
			parts0[2].Get("text").String() != "<system-reminder>rule 2</system-reminder>" {
			t.Fatalf("unexpected parts in turn 0: %v", parts0)
		}

		// Turn 1: model with 1 part
		turn1 := util.ParseGJSONBytesNoCopy(merged[1])
		if turn1.Get("role").String() != "model" {
			t.Fatalf("expected role model, got %s", turn1.Get("role").String())
		}

		// Turn 2: user with 1 part
		turn2 := util.ParseGJSONBytesNoCopy(merged[2])
		if turn2.Get("role").String() != "user" {
			t.Fatalf("expected role user, got %s", turn2.Get("role").String())
		}
	})

	t.Run("does not merge consecutive model turns to protect signature indices", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"user","parts":[{"text":"question"}]}`),
			[]byte(`{"role":"model","parts":[{"text":"thought","thought":true}]}`),
			[]byte(`{"role":"model","parts":[{"text":"answer"}]}`),
		}

		merged := MergeAdjacentGeminiContents(contents)
		if len(merged) != 3 {
			t.Fatalf("expected 3 turns (model turns kept unmerged), got %d: %s", len(merged), JoinRawArray(merged))
		}
	})

	t.Run("skips empty contents or contents with empty parts", func(t *testing.T) {
		contents := [][]byte{
			[]byte(``),
			[]byte(`{"role":"user","parts":[]}`),
			[]byte(`{"role":"user","parts":[{"text":"hello"}]}`),
		}
		merged := MergeAdjacentGeminiContents(contents)
		if len(merged) != 1 {
			t.Fatalf("expected 1 turn, got %d", len(merged))
		}
	})

	t.Run("merges consecutive user turns and reorders trailing text before functionResponse", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"result":"ok"}}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"<system-reminder>reminder</system-reminder>"}]}`),
		}
		merged := MergeAdjacentGeminiContents(contents)
		if len(merged) != 1 {
			t.Fatalf("expected 1 merged turn, got %d", len(merged))
		}
		parts := ojson.GetBytesNoCopy(merged[0], "parts").Array()
		if len(parts) != 2 {
			t.Fatalf("expected 2 parts, got %d", len(parts))
		}
		if got := parts[0].Get("text").String(); got != "<system-reminder>reminder</system-reminder>" {
			t.Fatalf("expected parts[0] to be text, got %q", got)
		}
		if got := parts[1].Get("functionResponse.name").String(); got != "read" {
			t.Fatalf("expected parts[1] to be functionResponse, got %q", got)
		}
	})
}

func TestMergeAdjacentGeminiUserContents(t *testing.T) {
	t.Run("merges consecutive pure text user turns", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"user","parts":[{"text":"prompt 1"}]}`),
			[]byte(`{"role":"user","parts":[{"text":"prompt 2"}]}`),
		}
		merged := MergeAdjacentGeminiUserContents(contents)
		if len(merged) != 1 {
			t.Fatalf("expected 1 merged user turn, got %d", len(merged))
		}
		parts := ojson.GetBytesNoCopy(merged[0], "parts").Array()
		if len(parts) != 2 {
			t.Fatalf("expected 2 parts, got %d", len(parts))
		}
	})

	t.Run("does not merge across functionResponse boundaries", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"user","parts":[{"functionResponse":{"name":"test","response":{"result":"ok"}}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"user note"}]}`),
			[]byte(`{"role":"user","parts":[{"function_response":{"name":"test2","response":{"result":"ok2"}}}]}`),
		}
		merged := MergeAdjacentGeminiUserContents(contents)
		if len(merged) != 3 {
			t.Fatalf("expected 3 separate turns preserving functionResponse, got %d", len(merged))
		}
	})
}

func TestSplitGeminiFunctionResponseTurns(t *testing.T) {
	t.Run("splits mixed user turn with response first", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"name":"Bash"}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"reminder"},{"functionResponse":{"name":"Bash"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 3 {
			t.Fatalf("got %d turns, want 3", len(got))
		}
		if !ContentHasGeminiFunctionResponse(got[1]) || ContentHasGeminiFunctionResponse(got[2]) {
			t.Fatalf("function response was not isolated before text: %s / %s", got[1], got[2])
		}
	})

	t.Run("keeps function response only turn intact", func(t *testing.T) {
		input := [][]byte{[]byte(`{"role":"user","parts":[{"functionResponse":{"name":"Bash"}}]}`)}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 1 || string(got[0]) != string(input[0]) {
			t.Fatalf("got %s, want original turn", JoinRawArray(got))
		}
	})

	t.Run("handles multiple responses and alternate key", func(t *testing.T) {
		input := [][]byte{[]byte(`{"role":"user","parts":[{"text":"before"},{"functionResponse":{"name":"one"}},{"function_response":{"name":"two"}},{"text":"after"}]}`)}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 2 || len(ojson.GetBytesNoCopy(got[0], "parts").Array()) != 2 || len(ojson.GetBytesNoCopy(got[1], "parts").Array()) != 2 {
			t.Fatalf("unexpected split: %s", JoinRawArray(got))
		}
		if !ContentHasGeminiFunctionResponse(got[0]) || ContentHasGeminiFunctionResponse(got[1]) {
			t.Fatalf("responses were not isolated: %s", JoinRawArray(got))
		}
	})

	t.Run("preserves non-user and empty turns", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionResponse":{"name":"model-response"}}]}`),
			[]byte(`{"role":"user","parts":[]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != len(input) || string(got[0]) != string(input[0]) || string(got[1]) != string(input[1]) {
			t.Fatalf("turns were changed: %s", JoinRawArray(got))
		}
	})

	t.Run("splits each mixed turn independently", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"user","parts":[{"text":"one"},{"functionResponse":{"name":"one"}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"two"},{"functionResponse":{"name":"two"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 4 {
			t.Fatalf("got %d turns, want 4: %s", len(got), JoinRawArray(got))
		}
		for i := range got {
			if ContentHasGeminiFunctionResponse(got[i]) != (i%2 == 0) {
				t.Fatalf("unexpected turn %d: %s", i, got[i])
			}
		}
	})

	t.Run("hoists function response before intervening text reminder", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"name":"Bash"}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"system reminder"}]}`),
			[]byte(`{"role":"user","parts":[{"functionResponse":{"name":"Bash"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 3 {
			t.Fatalf("got %d turns, want 3", len(got))
		}
		if !ContentHasGeminiFunctionResponse(got[1]) {
			t.Fatalf("expected function response immediately after model turn, got %s", got[1])
		}
		if gotText := ojson.GetBytesNoCopy(got[2], "parts.0.text").String(); gotText != "system reminder" {
			t.Fatalf("expected text reminder after function response, got %s", got[2])
		}
	})

	t.Run("merges multiple function response turns into single turn following model", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"name":"A"}},{"functionCall":{"name":"B"}}]}`),
			[]byte(`{"role":"user","parts":[{"functionResponse":{"name":"A"}}]}`),
			[]byte(`{"role":"user","parts":[{"functionResponse":{"name":"B"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 2 {
			t.Fatalf("got %d turns, want 2", len(got))
		}
		if len(ojson.GetBytesNoCopy(got[1], "parts").Array()) != 2 {
			t.Fatalf("expected 2 parts in single function response turn, got %s", got[1])
		}
	})

	t.Run("splits mixed turn with uppercase user and model roles", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"MODEL","parts":[{"functionCall":{"name":"Bash"}}]}`),
			[]byte(`{"role":"USER","parts":[{"text":"reminder"},{"functionResponse":{"name":"Bash"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 3 {
			t.Fatalf("got %d turns, want 3: %s", len(got), JoinRawArray(got))
		}
		if gotName := ojson.GetBytesNoCopy(got[1], "parts.0.functionResponse.name").String(); gotName != "Bash" {
			t.Fatalf("expected function response immediately after model turn, got %s", got[1])
		}
		if gotText := ojson.GetBytesNoCopy(got[2], "parts.0.text").String(); gotText != "reminder" {
			t.Fatalf("expected text reminder after function response, got %s", got[2])
		}
	})

	t.Run("hoists function response across mixed-case user and model roles", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"Model","parts":[{"functionCall":{"name":"Bash"}}]}`),
			[]byte(`{"role":"User","parts":[{"text":"system reminder"}]}`),
			[]byte(`{"role":"USER","parts":[{"functionResponse":{"name":"Bash"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 3 {
			t.Fatalf("got %d turns, want 3: %s", len(got), JoinRawArray(got))
		}
		if gotName := ojson.GetBytesNoCopy(got[1], "parts.0.functionResponse.name").String(); gotName != "Bash" {
			t.Fatalf("expected function response immediately after model turn, got %s", got[1])
		}
		if gotText := ojson.GetBytesNoCopy(got[2], "parts.0.text").String(); gotText != "system reminder" {
			t.Fatalf("expected text reminder after function response, got %s", got[2])
		}
	})

	t.Run("keeps text part with null functionResponse out of responseParts", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"name":"Bash"}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"reminder","functionResponse":null},{"functionResponse":{"name":"Bash"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 3 {
			t.Fatalf("got %d turns, want 3: %s", len(got), JoinRawArray(got))
		}
		respParts := ojson.GetBytesNoCopy(got[1], "parts").Array()
		if len(respParts) != 1 || respParts[0].Get("functionResponse.name").String() != "Bash" {
			t.Fatalf("expected only real functionResponse in turn 1, got %s", got[1])
		}
		otherParts := ojson.GetBytesNoCopy(got[2], "parts").Array()
		if len(otherParts) != 1 || otherParts[0].Get("text").String() != "reminder" {
			t.Fatalf("expected text part with null functionResponse in turn 2, got %s", got[2])
		}
	})

	t.Run("does not treat null or non-object functionResponse as response parts or turns", func(t *testing.T) {
		input := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"name":"Bash"}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"note","functionResponse":null},{"text":"note2","function_response":"not-an-object"}]}`),
			[]byte(`{"role":"user","parts":[{"functionResponse":null,"function_response":{"name":"Bash"}}]}`),
		}
		got := SplitGeminiFunctionResponseTurns(input)
		if len(got) != 3 {
			t.Fatalf("got %d turns, want 3: %s", len(got), JoinRawArray(got))
		}
		respParts := ojson.GetBytesNoCopy(got[1], "parts").Array()
		if len(respParts) != 1 || respParts[0].Get("function_response.name").String() != "Bash" {
			t.Fatalf("expected real snake_case function_response hoisted to turn 1, got %s", got[1])
		}
		otherParts := ojson.GetBytesNoCopy(got[2], "parts").Array()
		if len(otherParts) != 2 || otherParts[0].Get("text").String() != "note" || otherParts[1].Get("text").String() != "note2" {
			t.Fatalf("expected non-response text turn preserved in turn 2, got %s", got[2])
		}
	})
}

func TestReorderGeminiUserParts(t *testing.T) {
	t.Run("returns unchanged when no functionResponse", func(t *testing.T) {
		parts := [][]byte{
			[]byte(`{"text":"hello"}`),
			[]byte(`{"inline_data":{"mime_type":"image/png","data":"abc"}}`),
		}
		reordered := ReorderGeminiUserParts(parts)
		if len(reordered) != 2 || ojson.GetBytesNoCopy(reordered[0], "text").String() != "hello" {
			t.Fatalf("unexpected parts: %v", reordered)
		}
	})

	t.Run("returns unchanged when text already precedes functionResponse", func(t *testing.T) {
		parts := [][]byte{
			[]byte(`{"text":"context"}`),
			[]byte(`{"functionResponse":{"name":"read","response":{"result":"ok"}}}`),
		}
		reordered := ReorderGeminiUserParts(parts)
		if len(reordered) != 2 || ojson.GetBytesNoCopy(reordered[0], "text").String() != "context" {
			t.Fatalf("unexpected parts: %v", reordered)
		}
	})

	t.Run("reorders trailing text before functionResponse", func(t *testing.T) {
		parts := [][]byte{
			[]byte(`{"functionResponse":{"name":"read","response":{"result":"ok"}}}`),
			[]byte(`{"text":"<system-reminder>reminder</system-reminder>"}`),
		}
		reordered := ReorderGeminiUserParts(parts)
		if len(reordered) != 2 {
			t.Fatalf("expected 2 parts, got %d", len(reordered))
		}
		if got := ojson.GetBytesNoCopy(reordered[0], "text").String(); got != "<system-reminder>reminder</system-reminder>" {
			t.Fatalf("expected parts[0] to be text, got %q", got)
		}
		if got := ojson.GetBytesNoCopy(reordered[1], "functionResponse.name").String(); got != "read" {
			t.Fatalf("expected parts[1] to be functionResponse, got %q", got)
		}
	})

	t.Run("preserves relative order with multiple functionResponses and texts", func(t *testing.T) {
		parts := [][]byte{
			[]byte(`{"text":"leading"}`),
			[]byte(`{"functionResponse":{"name":"tool1","response":{"result":"1"}}}`),
			[]byte(`{"functionResponse":{"name":"tool2","response":{"result":"2"}}}`),
			[]byte(`{"text":"trailing"}`),
		}
		reordered := ReorderGeminiUserParts(parts)
		if len(reordered) != 4 {
			t.Fatalf("expected 4 parts, got %d", len(reordered))
		}
		if got := ojson.GetBytesNoCopy(reordered[0], "text").String(); got != "leading" {
			t.Fatalf("parts[0] text = %q, want leading", got)
		}
		if got := ojson.GetBytesNoCopy(reordered[1], "text").String(); got != "trailing" {
			t.Fatalf("parts[1] text = %q, want trailing", got)
		}
		if got := ojson.GetBytesNoCopy(reordered[2], "functionResponse.name").String(); got != "tool1" {
			t.Fatalf("parts[2] name = %q, want tool1", got)
		}
		if got := ojson.GetBytesNoCopy(reordered[3], "functionResponse.name").String(); got != "tool2" {
			t.Fatalf("parts[3] name = %q, want tool2", got)
		}
	})
}

func TestContainsJSONRef(t *testing.T) {
	tests := []struct {
		name string
		json string
		want bool
	}{
		{
			name: "top-level $ref object",
			json: `{"$ref": "#/components/schemas/ErrorModel"}`,
			want: true,
		},
		{
			name: "nested $ref in object",
			json: `{"responses":{"400":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/ErrorModel"}}}}}}`,
			want: true,
		},
		{
			name: "nested $ref in array",
			json: `[{"schema":{"$ref":"#/components/schemas/ErrorModel"}}]`,
			want: true,
		},
		{
			name: "plain object without $ref",
			json: `{"temperature": 72, "city": "Seattle"}`,
			want: false,
		},
		{
			name: "plain array without $ref",
			json: `[1, 2, {"name": "test"}]`,
			want: false,
		},
		{
			name: "$ref with non-string value is not a schema ref",
			json: `{"$ref": 123}`,
			want: false,
		},
		{
			name: "primitive string containing $ref text is not a schema ref",
			json: `"this is just a string containing $ref"`,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ContainsJSONRef(ojson.Parse(tt.json))
			if got != tt.want {
				t.Errorf("ContainsJSONRef() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSetGeminiFunctionResponseResult(t *testing.T) {
	t.Run("preserves $ref as string under result", func(t *testing.T) {
		part := []byte(`{"functionResponse":{"name":"test"}}`)
		res := ojson.Parse(`{"schema":{"$ref":"#/components/schemas/ErrorModel"}}`)
		updated := SetGeminiFunctionResponseResult(part, "functionResponse.response.result", res)
		val := ojson.GetBytesNoCopy(updated, "functionResponse.response.result")
		if val.Type != ojson.String {
			t.Fatalf("expected string type, got %s (raw: %s)", val.Type, val.Raw)
		}
	})

	t.Run("keeps non-$ref object as raw JSON under result", func(t *testing.T) {
		part := []byte(`{"functionResponse":{"name":"test"}}`)
		res := ojson.Parse(`{"ok":true,"code":200}`)
		updated := SetGeminiFunctionResponseResult(part, "functionResponse.response.result", res)
		val := ojson.GetBytesNoCopy(updated, "functionResponse.response.result")
		if !val.IsObject() {
			t.Fatalf("expected object type, got %s (raw: %s)", val.Type, val.Raw)
		}
		if !val.Get("ok").Bool() {
			t.Fatalf("expected ok=true, got %v", val.Get("ok"))
		}
	})

	t.Run("places stringified $ref under .result when path ends with response", func(t *testing.T) {
		part := []byte(`{"functionResponse":{"name":"test"}}`)
		res := ojson.Parse(`{"schema":{"$ref":"#/components/schemas/ErrorModel"}}`)
		updated := SetGeminiFunctionResponseResult(part, "functionResponse.response", res)
		val := ojson.GetBytesNoCopy(updated, "functionResponse.response.result")
		if val.Type != ojson.String {
			t.Fatalf("expected string type under response.result, got %s (raw: %s)", val.Type, val.Raw)
		}
	})

	t.Run("wraps non-object values under .result when path targets response object", func(t *testing.T) {
		tests := []struct {
			name    string
			result  ojson.Result
			wantRaw string
		}{
			{name: "string", result: ojson.Parse(`"Task started in background"`), wantRaw: `{"result":"Task started in background"}`},
			{name: "array", result: ojson.Parse(`[{"type":"text","text":"ok"}]`), wantRaw: `{"result":[{"type":"text","text":"ok"}]}`},
			{name: "number", result: ojson.Parse(`42`), wantRaw: `{"result":42}`},
			{name: "boolean", result: ojson.Parse(`true`), wantRaw: `{"result":true}`},
			{name: "null", result: ojson.Parse(`null`), wantRaw: `{"result":null}`},
			{name: "missing", result: ojson.Result{}, wantRaw: `{"result":""}`},
			{name: "object preserved", result: ojson.Parse(`{"ok":true}`), wantRaw: `{"ok":true}`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				part := []byte(`{"functionResponse":{"name":"test","response":{}}}`)
				updated := SetGeminiFunctionResponseResult(part, "functionResponse.response", tt.result)
				resp := ojson.GetBytesNoCopy(updated, "functionResponse.response")
				if !resp.Exists() || !resp.IsObject() {
					t.Fatalf("functionResponse.response = %s (type=%s), want JSON object", resp.Raw, resp.Type)
				}
				if resp.Raw != tt.wantRaw {
					t.Fatalf("functionResponse.response = %s, want %s", resp.Raw, tt.wantRaw)
				}
			})
		}
	})
}

func TestSetGeminiFunctionResponseResultDoc(t *testing.T) {
	// Nil doc must be a safe no-op.
	SetGeminiFunctionResponseResultDoc(nil, "functionResponse.response", ojson.Parse(`"ok"`))
	SetGeminiFunctionResponseRawDoc(nil, "functionResponse.response", `"ok"`)

	t.Run("replaces existing $ref object cleanly under response.result", func(t *testing.T) {
		doc := ojson.NewDocString(`{"functionResponse":{"name":"test","response":{"schema":{"$ref":"#/defs/A"}}}}`)
		res := ojson.Parse(`{"schema":{"$ref":"#/defs/A"}}`)
		SetGeminiFunctionResponseResultDoc(doc, "functionResponse.response", res)
		resp := ojson.GetBytesNoCopy(doc.Bytes(), "functionResponse.response")
		if !resp.IsObject() {
			t.Fatalf("response = %s, want object", resp.Raw)
		}
		if resp.Get("schema").Exists() {
			t.Fatalf("stale $ref key remained in response: %s", resp.Raw)
		}
		if resp.Get("result").Type != ojson.String {
			t.Fatalf("response.result = %s (type=%s), want string", resp.Get("result").Raw, resp.Get("result").Type)
		}
	})

	t.Run("raw wrapper handles non-object and empty inputs on response path", func(t *testing.T) {
		tests := []struct {
			name    string
			rawJSON string
			wantRaw string
		}{
			{name: "empty", rawJSON: "   ", wantRaw: `{"result":""}`},
			{name: "plain string", rawJSON: `"hello"`, wantRaw: `{"result":"hello"}`},
			{name: "invalid raw fallback", rawJSON: `plain text`, wantRaw: `{"result":"plain text"}`},
			{name: "array", rawJSON: `[1,2]`, wantRaw: `{"result":[1,2]}`},
			{name: "object", rawJSON: `{"ok":true}`, wantRaw: `{"ok":true}`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				doc := ojson.NewDocString(`{"functionResponse":{"name":"test","response":{}}}`)
				SetGeminiFunctionResponseRawDoc(doc, "functionResponse.response", tt.rawJSON)
				resp := ojson.GetBytesNoCopy(doc.Bytes(), "functionResponse.response")
				if !resp.IsObject() || resp.Raw != tt.wantRaw {
					t.Fatalf("functionResponse.response = %s, want %s", resp.Raw, tt.wantRaw)
				}
			})
		}
	})

	t.Run("does not wrap when path targets child field", func(t *testing.T) {
		doc := ojson.NewDocString(`{"functionResponse":{"name":"test","response":{}}}`)
		SetGeminiFunctionResponseResultDoc(doc, "functionResponse.response.result", ojson.Parse(`"plain"`))
		got := ojson.GetBytesNoCopy(doc.Bytes(), "functionResponse.response")
		if got.Raw != `{"result":"plain"}` {
			t.Fatalf("functionResponse.response = %s, want %s", got.Raw, `{"result":"plain"}`)
		}
	})

	t.Run("raw wrapper preserves existing child-field behavior on invalid JSON", func(t *testing.T) {
		doc := ojson.NewDocString(`{"functionResponse":{"name":"test","response":{}}}`)
		SetGeminiFunctionResponseRawDoc(doc, "functionResponse.response.result", "plain text")
		got := ojson.GetBytesNoCopy(doc.Bytes(), "functionResponse.response")
		if got.Raw != `{"result":""}` {
			t.Fatalf("functionResponse.response = %s, want %s", got.Raw, `{"result":""}`)
		}
	})
}

func TestNormalizeGeminiFunctionResponsePart(t *testing.T) {
	tests := []struct {
		name    string
		partRaw string
		wantRaw string
	}{
		{
			name:    "valid object preserved verbatim",
			partRaw: `{"functionResponse":{"name":"lookup","id":"call_1","response":{"ok":true}},"thoughtSignature":"sig_1"}`,
			wantRaw: `{"ok":true}`,
		},
		{
			name:    "string response wrapped under result",
			partRaw: `{"functionResponse":{"name":"lookup","id":"call_1","response":"plain output"},"thoughtSignature":"sig_1"}`,
			wantRaw: `{"result":"plain output"}`,
		},
		{
			name:    "array response wrapped under result",
			partRaw: `{"functionResponse":{"name":"lookup","id":"call_1","response":[1,2]},"thoughtSignature":"sig_1"}`,
			wantRaw: `{"result":[1,2]}`,
		},
		{
			name:    "missing response wrapped as empty result",
			partRaw: `{"functionResponse":{"name":"lookup","id":"call_1"},"thoughtSignature":"sig_1"}`,
			wantRaw: `{"result":""}`,
		},
		{
			name:    "object with JSON schema $ref stringified cleanly under result",
			partRaw: `{"functionResponse":{"name":"lookup","id":"call_1","response":{"schema":{"$ref":"#/defs/A"}}},"thoughtSignature":"sig_1"}`,
			wantRaw: `{"result":"{\"schema\":{\"$ref\":\"#/defs/A\"}}"}`,
		},
		{
			name:    "valid multimodal media $ref matching functionResponse.parts displayName preserved",
			partRaw: `{"functionResponse":{"name":"read_chart","id":"call_1","response":{"image_ref":{"$ref":"plot.png"}},"parts":[{"inlineData":{"mimeType":"image/png","data":"AA==","displayName":"plot.png"}}]},"thoughtSignature":"sig_1"}`,
			wantRaw: `{"image_ref":{"$ref":"plot.png"}}`,
		},
		{
			name:    "unmatched $ref with unrelated functionResponse.parts still stringified",
			partRaw: `{"functionResponse":{"name":"read_chart","id":"call_1","response":{"image_ref":{"$ref":"other.png"}},"parts":[{"inlineData":{"mimeType":"image/png","data":"AA==","displayName":"plot.png"}}]},"thoughtSignature":"sig_1"}`,
			wantRaw: `{"result":"{\"image_ref\":{\"$ref\":\"other.png\"}}"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updated := NormalizeGeminiFunctionResponsePart(ojson.Parse(tt.partRaw))
			resp := ojson.GetBytesNoCopy(updated, "functionResponse.response")
			if !resp.Exists() || !resp.IsObject() {
				t.Fatalf("functionResponse.response = %s (type=%s), want JSON object", resp.Raw, resp.Type)
			}
			if resp.Raw != tt.wantRaw {
				t.Fatalf("functionResponse.response = %s, want %s", resp.Raw, tt.wantRaw)
			}
			if got := ojson.GetBytesNoCopy(updated, "thoughtSignature").String(); got != "sig_1" {
				t.Fatalf("thoughtSignature = %q, want sig_1", got)
			}
		})
	}
}

func TestSetGeminiFunctionCallArgsDoc(t *testing.T) {
	// Nil doc must be a safe no-op.
	SetGeminiFunctionCallArgsDoc(nil, "functionCall.args", ojson.Parse(`{"a":1}`))

	tests := []struct {
		name    string
		value   ojson.Result
		wantRaw string
	}{
		{
			name:    "valid object preserved",
			value:   ojson.Parse(`{"city":"Tokyo","count":2}`),
			wantRaw: `{"city":"Tokyo","count":2}`,
		},
		{
			name:    "JSON-encoded object string unwrapped",
			value:   ojson.Parse(`" {\"city\":\"Tokyo\"} "`),
			wantRaw: `{"city":"Tokyo"}`,
		},
		{
			name:    "JSON-encoded array string falls back to empty object",
			value:   ojson.Parse(`"[1,2]"`),
			wantRaw: `{}`,
		},
		{
			name:    "JSON-encoded scalar string falls back to empty object",
			value:   ojson.Parse(`"123"`),
			wantRaw: `{}`,
		},
		{
			name:    "JSON-encoded null string falls back to empty object",
			value:   ojson.Parse(`"null"`),
			wantRaw: `{}`,
		},
		{
			name:    "empty string falls back to empty object",
			value:   ojson.Parse(`""`),
			wantRaw: `{}`,
		},
		{
			name:    "invalid JSON string falls back to empty object",
			value:   ojson.Parse(`"{bad"`),
			wantRaw: `{}`,
		},
		{
			name:    "null falls back to empty object",
			value:   ojson.Parse(`null`),
			wantRaw: `{}`,
		},
		{
			name:    "array falls back to empty object",
			value:   ojson.Parse(`[1,2]`),
			wantRaw: `{}`,
		},
		{
			name:    "number falls back to empty object",
			value:   ojson.Parse(`42`),
			wantRaw: `{}`,
		},
		{
			name:    "boolean falls back to empty object",
			value:   ojson.Parse(`true`),
			wantRaw: `{}`,
		},
		{
			name:    "missing value falls back to empty object",
			value:   ojson.Result{},
			wantRaw: `{}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"functionCall":{"name":"fn","args":{}}}`)
			SetGeminiFunctionCallArgsDoc(doc, "functionCall.args", tt.value)
			args := ojson.GetBytesNoCopy(doc.Bytes(), "functionCall.args")
			if !args.Exists() || !args.IsObject() {
				t.Fatalf("functionCall.args = %s (type=%s), want JSON object", args.Raw, args.Type)
			}
			if args.Raw != tt.wantRaw {
				t.Fatalf("functionCall.args = %s, want %s", args.Raw, tt.wantRaw)
			}
		})
	}
}

func TestAlignGeminiFunctionResponses(t *testing.T) {
	t.Run("aligns_out_of_order_responses_preserving_non_response_parts", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"id":"call_bash","name":"Bash","args":{}}},{"functionCall":{"id":"call_read","name":"Read","args":{}}}]}`),
			[]byte(`{"role":"user","parts":[{"text":"reminder"},{"functionResponse":{"id":"call_read","name":"Read","response":{"result":"r2"}}},{"functionResponse":{"id":"call_bash","name":"Bash","response":{"result":"r1"}}}]}`),
		}
		got := AlignGeminiFunctionResponses(contents)
		parts := ojson.GetBytesNoCopy(got[1], "parts").Array()
		if len(parts) != 3 {
			t.Fatalf("parts len = %d, want 3; got=%s", len(parts), got[1])
		}
		if parts[0].Get("text").String() != "reminder" {
			t.Fatalf("parts[0].text = %q, want reminder", parts[0].Get("text").String())
		}
		if parts[1].Get("functionResponse.id").String() != "call_bash" {
			t.Fatalf("parts[1].functionResponse.id = %q, want call_bash", parts[1].Get("functionResponse.id").String())
		}
		if parts[2].Get("functionResponse.id").String() != "call_read" {
			t.Fatalf("parts[2].functionResponse.id = %q, want call_read", parts[2].Get("functionResponse.id").String())
		}
	})

	t.Run("reuses_slice_when_already_aligned", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"Bash","args":{}}},{"functionCall":{"id":"call_2","name":"Read","args":{}}}]}`),
			[]byte(`{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"Bash","response":{"result":"r1"}}},{"functionResponse":{"id":"call_2","name":"Read","response":{"result":"r2"}}}]}`),
		}
		got := AlignGeminiFunctionResponses(contents)
		if &got[0] != &contents[0] {
			t.Fatal("expected already-aligned contents slice to be reused without copying")
		}
	})

	t.Run("leaves_incomplete_responses_unchanged", func(t *testing.T) {
		contents := [][]byte{
			[]byte(`{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"Bash","args":{}}},{"functionCall":{"id":"call_2","name":"Read","args":{}}}]}`),
			[]byte(`{"role":"user","parts":[{"functionResponse":{"id":"call_2","name":"Read","response":{"result":"r2"}}}]}`),
		}
		got := AlignGeminiFunctionResponses(contents)
		if &got[0] != &contents[0] {
			t.Fatal("expected incomplete response turn to be left unchanged")
		}
	})
}

func TestGeminiPartFunctionCall(t *testing.T) {
	tests := []struct {
		name       string
		partJSON   string
		wantExists bool
		wantName   string
	}{
		{
			name:       "falls_through_null_camelCase_to_snake_case_object",
			partJSON:   `{"functionCall":null,"function_call":{"name":"get_weather","args":{"city":"Tokyo"}}}`,
			wantExists: true,
			wantName:   "get_weather",
		},
		{
			name:       "falls_through_non_object_camelCase_to_snake_case_object",
			partJSON:   `{"functionCall":"invalid","function_call":{"name":"get_weather","args":{}}}`,
			wantExists: true,
			wantName:   "get_weather",
		},
		{
			name:       "returns_missing_for_null_camelCase_only",
			partJSON:   `{"text":"hello","functionCall":null}`,
			wantExists: false,
		},
		{
			name:       "returns_missing_for_null_snake_case_only",
			partJSON:   `{"text":"hello","function_call":null}`,
			wantExists: false,
		},
		{
			name:       "returns_missing_for_non_object_tool_values",
			partJSON:   `{"functionCall":[],"function_call":123}`,
			wantExists: false,
		},
		{
			name:       "returns_missing_for_non_object_part",
			partJSON:   `[{"functionCall":{"name":"get_weather"}}]`,
			wantExists: false,
		},
		{
			name:       "prefers_camelCase_when_both_are_objects",
			partJSON:   `{"functionCall":{"name":"camel"},"function_call":{"name":"snake"}}`,
			wantExists: true,
			wantName:   "camel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GeminiPartFunctionCall(ojson.Parse(tt.partJSON))
			if got.Exists() != tt.wantExists || got.IsObject() != tt.wantExists {
				t.Fatalf("GeminiPartFunctionCall(%s) = (type=%s raw=%s exists=%v isObject=%v), want exists=isObject=%v",
					tt.partJSON, got.Type, got.Raw, got.Exists(), got.IsObject(), tt.wantExists)
			}
			if tt.wantExists && got.Get("name").String() != tt.wantName {
				t.Fatalf("GeminiPartFunctionCall(%s).name = %q, want %q", tt.partJSON, got.Get("name").String(), tt.wantName)
			}
		})
	}
}

func TestGeminiPartFunctionResponse(t *testing.T) {
	tests := []struct {
		name       string
		partJSON   string
		wantExists bool
		wantName   string
	}{
		{
			name:       "falls_through_null_camelCase_to_snake_case_object",
			partJSON:   `{"functionResponse":null,"function_response":{"name":"get_weather","response":{"ok":true}}}`,
			wantExists: true,
			wantName:   "get_weather",
		},
		{
			name:       "falls_through_non_object_camelCase_to_snake_case_object",
			partJSON:   `{"functionResponse":[],"function_response":{"name":"get_weather","response":{"ok":true}}}`,
			wantExists: true,
			wantName:   "get_weather",
		},
		{
			name:       "returns_missing_for_null_camelCase_only",
			partJSON:   `{"text":"hello","functionResponse":null}`,
			wantExists: false,
		},
		{
			name:       "returns_missing_for_null_snake_case_only",
			partJSON:   `{"text":"hello","function_response":null}`,
			wantExists: false,
		},
		{
			name:       "returns_missing_for_non_object_tool_values",
			partJSON:   `{"functionResponse":"nope","function_response":true}`,
			wantExists: false,
		},
		{
			name:       "returns_missing_for_non_object_part",
			partJSON:   `[{"functionResponse":{"name":"get_weather"}}]`,
			wantExists: false,
		},
		{
			name:       "prefers_camelCase_when_both_are_objects",
			partJSON:   `{"functionResponse":{"name":"camel"},"function_response":{"name":"snake"}}`,
			wantExists: true,
			wantName:   "camel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GeminiPartFunctionResponse(ojson.Parse(tt.partJSON))
			if got.Exists() != tt.wantExists || got.IsObject() != tt.wantExists {
				t.Fatalf("GeminiPartFunctionResponse(%s) = (type=%s raw=%s exists=%v isObject=%v), want exists=isObject=%v",
					tt.partJSON, got.Type, got.Raw, got.Exists(), got.IsObject(), tt.wantExists)
			}
			if tt.wantExists && got.Get("name").String() != tt.wantName {
				t.Fatalf("GeminiPartFunctionResponse(%s).name = %q, want %q", tt.partJSON, got.Get("name").String(), tt.wantName)
			}
		})
	}
}

func TestGeminiPartsHaveFunctionCall(t *testing.T) {
	tests := []struct {
		name      string
		partsJSON string
		want      bool
	}{
		{
			name:      "returns_false_for_text_part_with_null_camelCase",
			partsJSON: `[{"text":"hello","functionCall":null}]`,
			want:      false,
		},
		{
			name:      "returns_false_for_text_part_with_null_snake_case",
			partsJSON: `[{"text":"hello","function_call":null}]`,
			want:      false,
		},
		{
			name:      "returns_false_for_non_object_values",
			partsJSON: `[{"functionCall":"bad"},{"function_call":[]}]`,
			want:      false,
		},
		{
			name:      "returns_false_for_non_array_parts",
			partsJSON: `{"part":{"functionCall":{"name":"fn"}}}`,
			want:      false,
		},
		{
			name:      "returns_true_for_snake_case_object_with_null_camelCase",
			partsJSON: `[{"text":"hi","functionCall":null},{"functionCall":null,"function_call":{"name":"fn","args":{}}}]`,
			want:      true,
		},
		{
			name:      "returns_true_for_camelCase_object",
			partsJSON: `[{"functionCall":{"name":"fn","args":{}}}]`,
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GeminiPartsHaveFunctionCall(ojson.Parse(tt.partsJSON)); got != tt.want {
				t.Fatalf("GeminiPartsHaveFunctionCall(%s) = %v, want %v", tt.partsJSON, got, tt.want)
			}
		})
	}
}

func TestGeminiPartsHaveFunctionResponse(t *testing.T) {
	tests := []struct {
		name      string
		partsJSON string
		want      bool
	}{
		{
			name:      "returns_false_for_text_part_with_null_camelCase",
			partsJSON: `[{"text":"hello","functionResponse":null}]`,
			want:      false,
		},
		{
			name:      "returns_false_for_text_part_with_null_snake_case",
			partsJSON: `[{"text":"hello","function_response":null}]`,
			want:      false,
		},
		{
			name:      "returns_false_for_non_object_values",
			partsJSON: `[{"functionResponse":123},{"function_response":false}]`,
			want:      false,
		},
		{
			name:      "returns_false_for_non_array_parts",
			partsJSON: `{"part":{"functionResponse":{"name":"fn"}}}`,
			want:      false,
		},
		{
			name:      "returns_true_for_snake_case_object_with_null_camelCase",
			partsJSON: `[{"text":"hi","functionResponse":null},{"functionResponse":null,"function_response":{"name":"fn","response":{}}}]`,
			want:      true,
		},
		{
			name:      "returns_true_for_camelCase_object",
			partsJSON: `[{"functionResponse":{"name":"fn","response":{}}}]`,
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GeminiPartsHaveFunctionResponse(ojson.Parse(tt.partsJSON)); got != tt.want {
				t.Fatalf("GeminiPartsHaveFunctionResponse(%s) = %v, want %v", tt.partsJSON, got, tt.want)
			}
		})
	}
}

func BenchmarkAlignGeminiFunctionResponsesAlreadyAligned(b *testing.B) {
	contents := [][]byte{
		[]byte(`{"role":"user","parts":[{"text":"run tools"}]}`),
		[]byte(`{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"Bash","args":{"cmd":"ls"}}},{"functionCall":{"id":"call_2","name":"Read","args":{"path":"a.go"}}}]}`),
		[]byte(`{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"Bash","response":{"result":"ok"}}},{"functionResponse":{"id":"call_2","name":"Read","response":{"result":"file"}}}]}`),
		[]byte(`{"role":"model","parts":[{"functionCall":{"id":"call_3","name":"Read","args":{"path":"big.bin"}}}]}`),
		[]byte(`{"role":"user","parts":[{"functionResponse":{"id":"call_3","name":"Read","response":{"result":"` + strings.Repeat("x", 64*1024) + `"}}}]}`),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = AlignGeminiFunctionResponses(contents)
	}
}

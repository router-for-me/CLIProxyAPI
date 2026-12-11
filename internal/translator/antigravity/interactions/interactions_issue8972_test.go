package interactions

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertInteractionsRequestToAntigravity_ClaudeSynthesizesMissingToolIDs(t *testing.T) {
	input := []byte(`{
		"model": "claude-sonnet-5-5-high",
		"input": [
			{"type": "user_input", "content": [{"type": "text", "text": "check"}]},
			{"type": "function_call", "name": "lookup", "arguments": {"q": "x"}},
			{"type": "function_result", "name": "lookup", "result": {"ok": true}}
		]
	}`)

	out, errConvert := ConvertInteractionsRequestToAntigravity("claude-sonnet-5-5-high", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertInteractionsRequestToAntigravity() error = %v", errConvert)
	}
	fcID := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionCall.id").String()
	frID := ojson.GetBytesNoCopy(out, "request.contents.2.parts.0.functionResponse.id").String()
	if fcID == "" || fcID != frID {
		t.Fatalf("expected paired non-empty IDs for Claude target, got call=%q resp=%q; out=%s", fcID, frID, string(out))
	}

	geminiOut, errGemini := ConvertInteractionsRequestToAntigravity("gemini-4-carbon-high", input, false)
	if errGemini != nil {
		t.Fatalf("ConvertInteractionsRequestToAntigravity(gemini) error = %v", errGemini)
	}
	if ojson.GetBytesNoCopy(geminiOut, "request.contents.1.parts.0.functionCall.id").Exists() {
		t.Fatalf("expected Gemini target to omit missing functionCall.id, got: %s", string(geminiOut))
	}
}

func TestConvertInteractionsRequestToAntigravity_ClaudeParallelNamedAndNamelessResultIDs(t *testing.T) {
	input := []byte(`{
		"model": "claude-sonnet-5-5-high",
		"input": [
			{"type": "user_input", "content": [{"type": "text", "text": "read two files"}]},
			{"type": "function_call", "name": "read", "arguments": {"path": "a"}},
			{"type": "function_call", "name": "read", "arguments": {"path": "b"}},
			{"type": "function_result", "name": "read", "result": {"content": "A"}},
			{"type": "function_result", "call_id": "B", "result": {"content": "B"}}
		]
	}`)

	out, errConvert := ConvertInteractionsRequestToAntigravity("claude-sonnet-5-5-high", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertInteractionsRequestToAntigravity() error = %v", errConvert)
	}

	var callIDs []string
	var respIDs []string
	ojson.GetBytesNoCopy(out, "request.contents").ForEach(func(_, content ojson.Result) bool {
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if fc := part.Get("functionCall"); fc.IsObject() {
				callIDs = append(callIDs, fc.Get("id").String())
			}
			if fr := part.Get("functionResponse"); fr.IsObject() {
				respIDs = append(respIDs, fr.Get("id").String())
			}
			return true
		})
		return true
	})

	if len(callIDs) != 2 || len(respIDs) != 2 {
		t.Fatalf("expected 2 calls and 2 responses, got calls=%v resps=%v; out=%s", callIDs, respIDs, string(out))
	}
	if callIDs[0] == "" || callIDs[0] == "B" || respIDs[0] != callIDs[0] {
		t.Fatalf("first pair = (call=%q, resp=%q), want matching non-B synthetic ID; out=%s", callIDs[0], respIDs[0], string(out))
	}
	if callIDs[1] != "B" || respIDs[1] != "B" {
		t.Fatalf("second pair = (call=%q, resp=%q), want (B, B); out=%s", callIDs[1], respIDs[1], string(out))
	}
}

func TestConvertInteractionsRequestToAntigravity_ClaudeParallelNamedAndNamelessIDLessResultsPreserveFIFO(t *testing.T) {
	input := []byte(`{
		"model": "claude-sonnet-5-5-high",
		"input": [
			{"type": "user_input", "content": [{"type": "text", "text": "read two files"}]},
			{"type": "function_call", "name": "read", "arguments": {"path": "a"}},
			{"type": "function_call", "call_id": "A", "name": "read", "arguments": {"path": "b"}},
			{"type": "function_result", "name": "read", "result": {"content": "file_a"}},
			{"type": "function_result", "result": {"content": "file_b"}}
		]
	}`)

	out, errConvert := ConvertInteractionsRequestToAntigravity("claude-sonnet-5-5-high", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertInteractionsRequestToAntigravity() error = %v", errConvert)
	}

	var callIDs []string
	var respIDs []string
	ojson.GetBytesNoCopy(out, "request.contents").ForEach(func(_, content ojson.Result) bool {
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if fc := part.Get("functionCall"); fc.IsObject() {
				callIDs = append(callIDs, fc.Get("id").String())
			}
			if fr := part.Get("functionResponse"); fr.IsObject() {
				respIDs = append(respIDs, fr.Get("id").String())
			}
			return true
		})
		return true
	})

	if len(callIDs) != 2 || len(respIDs) != 2 {
		t.Fatalf("expected 2 calls and 2 responses, got calls=%v resps=%v; out=%s", callIDs, respIDs, string(out))
	}
	if callIDs[0] == "" || callIDs[0] == "A" || respIDs[0] != callIDs[0] {
		t.Fatalf("first pair = (call=%q, resp=%q), want matching non-A synthetic ID; out=%s", callIDs[0], respIDs[0], string(out))
	}
	if callIDs[1] != "A" || respIDs[1] != "A" {
		t.Fatalf("second pair = (call=%q, resp=%q), want (A, A); out=%s", callIDs[1], respIDs[1], string(out))
	}
}

func TestConvertInteractionsRequestToAntigravity_ClaudeParallelNamelessThenNamedIDLessResultsPreserveFIFO(t *testing.T) {
	input := []byte(`{
		"model": "claude-sonnet-5-5-high",
		"input": [
			{"type": "user_input", "content": [{"type": "text", "text": "read two files"}]},
			{"type": "function_call", "name": "read", "arguments": {"path": "a"}},
			{"type": "function_call", "call_id": "A", "name": "read", "arguments": {"path": "b"}},
			{"type": "function_result", "result": {"content": "file_a"}},
			{"type": "function_result", "name": "read", "result": {"content": "file_b"}}
		]
	}`)

	out, errConvert := ConvertInteractionsRequestToAntigravity("claude-sonnet-5-5-high", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertInteractionsRequestToAntigravity() error = %v", errConvert)
	}

	var callIDs []string
	var respIDs []string
	ojson.GetBytesNoCopy(out, "request.contents").ForEach(func(_, content ojson.Result) bool {
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if fc := part.Get("functionCall"); fc.IsObject() {
				callIDs = append(callIDs, fc.Get("id").String())
			}
			if fr := part.Get("functionResponse"); fr.IsObject() {
				respIDs = append(respIDs, fr.Get("id").String())
			}
			return true
		})
		return true
	})

	if len(callIDs) != 2 || len(respIDs) != 2 {
		t.Fatalf("expected 2 calls and 2 responses, got calls=%v resps=%v; out=%s", callIDs, respIDs, string(out))
	}
	if callIDs[0] == "" || callIDs[0] == "A" || respIDs[0] != callIDs[0] {
		t.Fatalf("first pair = (call=%q, resp=%q), want matching non-A synthetic ID; out=%s", callIDs[0], respIDs[0], string(out))
	}
	if callIDs[1] != "A" || respIDs[1] != "A" {
		t.Fatalf("second pair = (call=%q, resp=%q), want (A, A); out=%s", callIDs[1], respIDs[1], string(out))
	}
}

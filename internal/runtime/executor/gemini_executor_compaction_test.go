package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

type geminiCompactionSSEEvent struct {
	Event string
	Data  ojson.Result
}

func parseGeminiCompactionSSEEvents(t *testing.T, raw string) []geminiCompactionSSEEvent {
	t.Helper()
	var events []geminiCompactionSSEEvent
	blocks := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n\n")
	for _, block := range blocks {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var eventName string
		var dataLines []string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		if len(dataLines) == 0 {
			continue
		}
		payload := strings.Join(dataLines, "\n")
		if payload == "[DONE]" {
			continue
		}
		events = append(events, geminiCompactionSSEEvent{
			Event: eventName,
			Data:  ojson.Parse(payload),
		})
	}
	return events
}

func makeDistinctGemini3ThoughtSignature(tag byte) string {
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, tag})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	return base64.StdEncoding.EncodeToString(encoded)
}

func TestGeminiExecutorCompactionTriggerStreamAndReplay(t *testing.T) {
	const summaryText = "Summary preserving synthetic project marker XYZ-ABCD."

	var (
		mu         sync.Mutex
		seenPaths  []string
		seenBodies [][]byte
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			http.Error(w, "read error", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		seenPaths = append(seenPaths, r.URL.Path)
		seenBodies = append(seenBodies, append([]byte(nil), body...))
		mu.Unlock()

		switch {
		case strings.HasSuffix(r.URL.Path, ":countTokens"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"totalTokens":42}`)
		case strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Ordinary streamed reply."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":25,"candidatesTokenCount":7,"totalTokenCount":32}}`+"\n\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Internal compaction reasoning that must not leak."},{"text":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":18,"thoughtsTokenCount":5,"cachedContentTokenCount":12,"totalTokenCount":143}}`, summaryText)
		}
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "gemini-compaction-test",
		Provider: "gemini",
		Attributes: map[string]string{
			"api_key":  "test-gemini-key",
			"base_url": server.URL,
		},
	}

	triggerPayload := []byte(`{
		"model": "my-gemini/my-gemini-model",
		"stream": true,
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [
					{
						"type": "input_text",
						"text": "Remember the synthetic project marker XYZ-ABCD."
					}
				]
			},
			{
				"type": "compaction_trigger"
			}
		]
	}`)

	// 1. Streaming compaction_trigger request on /v1/responses.
	streamRes, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "my-gemini-model",
		Payload: triggerPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		Stream:          true,
		OriginalRequest: triggerPayload,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream(compaction_trigger) error = %v", errStream)
	}
	if gotCT := streamRes.Headers.Get("Content-Type"); !strings.Contains(gotCT, "text/event-stream") {
		t.Fatalf("stream Content-Type = %q, want text/event-stream", gotCT)
	}

	var streamBuf bytes.Buffer
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		streamBuf.Write(chunk.Payload)
	}

	events := parseGeminiCompactionSSEEvents(t, streamBuf.String())
	if len(events) != 5 {
		t.Fatalf("expected exact 5-event compaction SSE lifecycle, got %d events: %s", len(events), streamBuf.String())
	}

	eventCounts := make(map[string]int, len(events))
	var (
		createdRespID  string
		addedItem      ojson.Result
		doneItem       ojson.Result
		completedEvent ojson.Result
	)
	for _, ev := range events {
		eventCounts[ev.Event]++
		switch ev.Event {
		case "response.created":
			createdRespID = ev.Data.Get("response.id").String()
		case "response.output_item.added":
			addedItem = ev.Data.Get("item")
		case "response.output_item.done":
			doneItem = ev.Data.Get("item")
		case "response.completed":
			completedEvent = ev.Data
		}
	}
	for _, wantEvent := range []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.output_item.done",
		"response.completed",
	} {
		if eventCounts[wantEvent] != 1 {
			t.Fatalf("SSE event %q count = %d, want 1; raw=%s", wantEvent, eventCounts[wantEvent], streamBuf.String())
		}
	}
	if !doneItem.Exists() || doneItem.Get("type").String() != "compaction" || doneItem.Get("status").String() != "completed" {
		t.Fatalf("response.output_item.done item = %s, want completed compaction item", doneItem.Raw)
	}
	outputItems := completedEvent.Get("response.output").Array()
	if len(outputItems) != 1 || outputItems[0].Get("type").String() != "compaction" {
		t.Fatalf("expected exactly one compaction item in response.completed, got %d: %s", len(outputItems), completedEvent.Raw)
	}
	capsule := outputItems[0].Get("encrypted_content").String()
	itemID := outputItems[0].Get("id").String()
	if !strings.HasPrefix(capsule, "cpa-ag-compact-v1:") {
		t.Fatalf("encrypted_content = %q, want cpa-ag-compact-v1: prefix", capsule)
	}
	if addedItem.Get("type").String() != "compaction" || addedItem.Get("id").String() != itemID || addedItem.Get("encrypted_content").String() != capsule {
		t.Fatalf("output_item.added and response.completed compaction items diverged: added=%s completed=%s", addedItem.Raw, outputItems[0].Raw)
	}
	if doneItem.Get("id").String() != itemID || doneItem.Get("encrypted_content").String() != capsule {
		t.Fatalf("output_item.done and response.completed compaction items diverged: done=%s completed=%s", doneItem.Raw, outputItems[0].Raw)
	}
	if createdRespID == "" || completedEvent.Get("response.id").String() != createdRespID {
		t.Fatalf("response ID mismatch across SSE lifecycle: created=%q completed=%q", createdRespID, completedEvent.Get("response.id").String())
	}
	unsealed, errUnseal := helps.UnsealAntigravityCompaction(capsule)
	if errUnseal != nil {
		t.Fatalf("UnsealAntigravityCompaction() error = %v", errUnseal)
	}
	if unsealed != summaryText {
		t.Fatalf("unsealed summary = %q, want %q", unsealed, summaryText)
	}
	if gotIn := completedEvent.Get("response.usage.input_tokens").Int(); gotIn != 120 {
		t.Fatalf("usage.input_tokens = %d, want 120", gotIn)
	}
	if gotCached := completedEvent.Get("response.usage.input_tokens_details.cached_tokens").Int(); gotCached != 12 {
		t.Fatalf("usage.input_tokens_details.cached_tokens = %d, want 12", gotCached)
	}
	if gotReasoning := completedEvent.Get("response.usage.output_tokens_details.reasoning_tokens").Int(); gotReasoning != 5 {
		t.Fatalf("usage.output_tokens_details.reasoning_tokens = %d, want 5", gotReasoning)
	}

	mu.Lock()
	if len(seenPaths) != 1 || !strings.HasSuffix(seenPaths[0], ":generateContent") {
		mu.Unlock()
		t.Fatalf("streaming compaction upstream path = %v, want single :generateContent call", seenPaths)
	}
	firstSummaryReq := append([]byte(nil), seenBodies[0]...)
	mu.Unlock()
	if !bytes.Contains(firstSummaryReq, []byte("XYZ-ABCD")) {
		t.Fatalf("summary upstream body missing conversation marker: %s", firstSummaryReq)
	}
	if !bytes.Contains(firstSummaryReq, []byte("summary of the preceding conversation")) {
		t.Fatalf("summary upstream body missing summary prompt: %s", firstSummaryReq)
	}
	if bytes.Contains(firstSummaryReq, []byte("compaction_trigger")) {
		t.Fatalf("summary upstream body leaked compaction_trigger: %s", firstSummaryReq)
	}

	// 2. Non-streaming Execute(compaction_trigger).
	nonStreamResp, errExec := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "my-gemini-model",
		Payload: triggerPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: triggerPayload,
	})
	if errExec != nil {
		t.Fatalf("Execute(compaction_trigger) error = %v", errExec)
	}
	if gotObj := ojson.GetBytes(nonStreamResp.Payload, "object").String(); gotObj != "response.compaction" {
		t.Fatalf("non-stream object = %q, want response.compaction; payload=%s", gotObj, nonStreamResp.Payload)
	}
	nonStreamItems := ojson.GetBytes(nonStreamResp.Payload, "output").Array()
	if len(nonStreamItems) != 1 || nonStreamItems[0].Get("type").String() != "compaction" {
		t.Fatalf("expected single compaction item in non-stream response, got: %s", nonStreamResp.Payload)
	}

	// 3. Subsequent continuation request with replayed CPA capsule + foreign compaction item.
	replayPayload := []byte(fmt.Sprintf(`{
		"model": "my-gemini/my-gemini-model",
		"stream": true,
		"input": [
			{"type": "compaction", "encrypted_content": "foreign-opaque-token"},
			{"type": "compaction", "id": %q, "encrypted_content": %q},
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "What is the synthetic project marker?"}]
			}
		]
	}`, itemID, capsule))

	contStream, errCont := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "my-gemini-model",
		Payload: replayPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		Stream:          true,
		OriginalRequest: replayPayload,
	})
	if errCont != nil {
		t.Fatalf("ExecuteStream(replay) error = %v", errCont)
	}
	for chunk := range contStream.Chunks {
		if chunk.Err != nil {
			t.Fatalf("continuation chunk error = %v", chunk.Err)
		}
	}

	mu.Lock()
	replayStreamBody := append([]byte(nil), seenBodies[len(seenBodies)-1]...)
	mu.Unlock()
	if !bytes.Contains(replayStreamBody, []byte(summaryText)) {
		t.Fatalf("replayed stream request missing expanded summary: %s", replayStreamBody)
	}
	if bytes.Contains(replayStreamBody, []byte("cpa-ag-compact-v1:")) || bytes.Contains(replayStreamBody, []byte("foreign-opaque-token")) {
		t.Fatalf("replayed stream request leaked raw or foreign compaction item: %s", replayStreamBody)
	}

	// 4. Non-streaming replay and CountTokens must also expand CPA capsules.
	if _, errReplayExec := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "my-gemini-model",
		Payload: replayPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: replayPayload,
	}); errReplayExec != nil {
		t.Fatalf("Execute(replay) error = %v", errReplayExec)
	}
	mu.Lock()
	replayExecBody := append([]byte(nil), seenBodies[len(seenBodies)-1]...)
	mu.Unlock()
	if !bytes.Contains(replayExecBody, []byte(summaryText)) || bytes.Contains(replayExecBody, []byte("foreign-opaque-token")) {
		t.Fatalf("unexpected non-stream replay upstream body: %s", replayExecBody)
	}

	if _, errCount := executor.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "my-gemini-model",
		Payload: replayPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: replayPayload,
	}); errCount != nil {
		t.Fatalf("CountTokens(replay) error = %v", errCount)
	}
	mu.Lock()
	countBody := append([]byte(nil), seenBodies[len(seenBodies)-1]...)
	mu.Unlock()
	if !bytes.Contains(countBody, []byte(summaryText)) || bytes.Contains(countBody, []byte("cpa-ag-compact-v1:")) {
		t.Fatalf("CountTokens did not expand CPA compaction capsule: %s", countBody)
	}

	// 5. Chained second compaction_trigger expands prior capsule into the new summary request.
	secondTriggerPayload := []byte(fmt.Sprintf(`{
		"model": "my-gemini/my-gemini-model",
		"input": [
			{"type": "compaction", "id": %q, "encrypted_content": %q},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Second turn marker BETA-99."}]},
			{"type": "compaction_trigger"}
		]
	}`, itemID, capsule))
	secondResp, errSecond := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "my-gemini-model",
		Payload: secondTriggerPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: secondTriggerPayload,
	})
	if errSecond != nil {
		t.Fatalf("Execute(second compaction_trigger) error = %v", errSecond)
	}
	secondItems := ojson.GetBytes(secondResp.Payload, "output").Array()
	if len(secondItems) != 1 || secondItems[0].Get("type").String() != "compaction" {
		t.Fatalf("expected single compaction item on chained compaction, got: %s", secondResp.Payload)
	}
	mu.Lock()
	secondSummaryBody := append([]byte(nil), seenBodies[len(seenBodies)-1]...)
	mu.Unlock()
	if !bytes.Contains(secondSummaryBody, []byte(summaryText)) || !bytes.Contains(secondSummaryBody, []byte("BETA-99")) {
		t.Fatalf("chained compaction summary request missing prior summary or new turn: %s", secondSummaryBody)
	}
	if bytes.Contains(secondSummaryBody, []byte("compaction_trigger")) || bytes.Contains(secondSummaryBody, []byte("cpa-ag-compact-v1:")) {
		t.Fatalf("chained compaction summary request leaked trigger or raw capsule: %s", secondSummaryBody)
	}
}

func TestGeminiExecutorCompactionPreservesThoughtSignaturesAndToolOrder(t *testing.T) {
	t.Run("inline_thought_signatures_and_tool_pairing_order", func(t *testing.T) {
		sig1 := makeDistinctGemini3ThoughtSignature(0x11)
		sig2 := makeDistinctGemini3ThoughtSignature(0x22)

		var captured []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read request body: %v", errRead)
				http.Error(w, "read error", http.StatusInternalServerError)
				return
			}
			captured = append([]byte(nil), body...)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Summary after read_file and grep_code."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":12,"totalTokenCount":92}}`)
		}))
		defer server.Close()

		executor := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "gemini-inline-sig",
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "test-gemini-key",
				"base_url": server.URL,
			},
		}

		payload := []byte(fmt.Sprintf(`{
			"model": "my-custom-alias",
			"instructions": "You are a coding assistant.",
			"tools": [
				{"type": "web_search"},
				{"type": "function", "name": "read_file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}
			],
			"tool_choice": "auto",
			"text": {"format": {"type": "json_object"}},
			"input": [
				{"type": "additional_tools", "tools": [{"type": "function", "name": "grep_code", "parameters": {"type": "object", "properties": {"pattern": {"type": "string"}}}}]},
				{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Inspect main.go and search TODOs."}]},
				{"type": "reasoning", "encrypted_content": %q, "summary": [{"type": "summary_text", "text": "Read main.go first."}]},
				{"type": "function_call", "call_id": "call_1", "name": "read_file", "arguments": "{\"path\":\"main.go\"}"},
				{"type": "function_call_output", "call_id": "call_1", "output": "package main"},
				{"type": "reasoning", "encrypted_content": %q, "summary": [{"type": "summary_text", "text": "Now search TODOs."}]},
				{"type": "function_call", "call_id": "call_2", "name": "grep_code", "arguments": "{\"pattern\":\"TODO\"}"},
				{"type": "function_call_output", "call_id": "call_2", "output": "main.go:1: TODO"},
				{"type": "compaction_trigger"}
			]
		}`, sig1, sig2))

		resp, errExec := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "my-custom-model",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		if errExec != nil {
			t.Fatalf("Execute(compaction_trigger) error = %v", errExec)
		}
		if got := ojson.GetBytes(resp.Payload, "output.0.type").String(); got != "compaction" {
			t.Fatalf("output.0.type = %q, want compaction; payload=%s", got, resp.Payload)
		}

		// Tool execution must be disabled while keeping function declarations intact.
		if gotMode := ojson.GetBytes(captured, "toolConfig.functionCallingConfig.mode").String(); gotMode != "NONE" {
			t.Fatalf("toolConfig.functionCallingConfig.mode = %q, want NONE; body=%s", gotMode, captured)
		}
		if bytes.Contains(captured, []byte("googleSearch")) {
			t.Fatalf("googleSearch tool leaked into compaction summary request: %s", captured)
		}
		if ojson.GetBytes(captured, "generationConfig.responseMimeType").Exists() {
			t.Fatalf("structured text format leaked into compaction summary request: %s", captured)
		}

		// Verify function declarations retained both read_file and grep_code.
		var declNames []string
		for _, tool := range ojson.GetBytes(captured, "tools").Array() {
			for _, fd := range tool.Get("functionDeclarations").Array() {
				declNames = append(declNames, fd.Get("name").String())
			}
		}
		if len(declNames) != 2 || declNames[0] != "read_file" || declNames[1] != "grep_code" {
			t.Fatalf("functionDeclarations = %v, want [read_file grep_code]; body=%s", declNames, captured)
		}

		// Verify thought signatures and historical functionCall/functionResponse pairing & order.
		type callEvent struct {
			kind string
			name string
			sig  string
		}
		var sequence []callEvent
		for _, content := range ojson.GetBytes(captured, "contents").Array() {
			for _, part := range content.Get("parts").Array() {
				if fc := part.Get("functionCall"); fc.Exists() {
					sequence = append(sequence, callEvent{
						kind: "call",
						name: fc.Get("name").String(),
						sig:  part.Get("thoughtSignature").String(),
					})
				}
				if fr := part.Get("functionResponse"); fr.Exists() {
					sequence = append(sequence, callEvent{
						kind: "resp",
						name: fr.Get("name").String(),
					})
				}
			}
		}
		if len(sequence) != 4 {
			t.Fatalf("function call/response sequence = %+v, want 4 ordered items; body=%s", sequence, captured)
		}
		if sequence[0].kind != "call" || sequence[0].name != "read_file" || sequence[0].sig != sig1 {
			t.Fatalf("sequence[0] = %+v, want call read_file with sig1=%q", sequence[0], sig1)
		}
		if sequence[1].kind != "resp" || sequence[1].name != "read_file" {
			t.Fatalf("sequence[1] = %+v, want resp read_file", sequence[1])
		}
		if sequence[2].kind != "call" || sequence[2].name != "grep_code" || sequence[2].sig != sig2 {
			t.Fatalf("sequence[2] = %+v, want call grep_code with sig2=%q", sequence[2], sig2)
		}
		if sequence[3].kind != "resp" || sequence[3].name != "grep_code" {
			t.Fatalf("sequence[3] = %+v, want resp grep_code", sequence[3])
		}
	})

	t.Run("session_replay_cache_restores_signatures_read_only", func(t *testing.T) {
		const (
			model        = "gemini-3.7-flash"
			instructions = "You are a coding assistant."
			toolsJSON    = `[{"type":"function","name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]`
		)
		sig1 := makeDistinctGemini3ThoughtSignature(0x31)
		sig2 := makeDistinctGemini3ThoughtSignature(0x32)
		sessionID := "sess-gemini-compaction-replay-9423"

		var (
			mu       sync.Mutex
			captured [][]byte
			turn     int
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			captured = append(captured, append([]byte(nil), body...))
			turn++
			curTurn := turn
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			switch curTurn {
			case 1:
				_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Inspect main.go."},{"functionCall":{"id":"call_1","name":"read_file","args":{"path":"main.go"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":10,"totalTokenCount":60}}`, sig1)
			case 2:
				_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Inspect go.mod."},{"functionCall":{"id":"call_2","name":"read_file","args":{"path":"go.mod"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":10,"totalTokenCount":90}}`, sig2)
			case 3:
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Compacted summary of main.go and go.mod."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":12,"totalTokenCount":112}}`)
			default:
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Turn 4 response."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":110,"candidatesTokenCount":8,"totalTokenCount":118}}`)
			}
		}))
		defer server.Close()

		executor := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "gemini-replay-cache",
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "test-gemini-key",
				"base_url": server.URL,
			},
		}
		makeOpts := func(stream bool, raw []byte) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				Stream:          stream,
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				ResponseFormat:  sdktranslator.FormatOpenAIResponse,
				OriginalRequest: raw,
				Headers:         http.Header{"Session-Id": {sessionID}},
			}
		}

		turn1 := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[{"type":"message","role":"user","content":"Inspect repo"}]}`, model, instructions, toolsJSON))
		if _, errTurn1 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn1}, makeOpts(false, turn1)); errTurn1 != nil {
			t.Fatalf("turn 1 Execute() error = %v", errTurn1)
		}

		turn2 := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[{"type":"message","role":"user","content":"Inspect repo"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"}]}`, model, instructions, toolsJSON))
		if _, errTurn2 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn2}, makeOpts(false, turn2)); errTurn2 != nil {
			t.Fatalf("turn 2 Execute() error = %v", errTurn2)
		}

		turn3 := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","stream":true,"input":[{"type":"message","role":"user","content":"Inspect repo"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"},{"type":"function_call","call_id":"call_2","name":"read_file","arguments":"{\"path\":\"go.mod\"}"},{"type":"function_call_output","call_id":"call_2","output":"module example"},{"type":"compaction_trigger"}]}`, model, instructions, toolsJSON))
		streamRes, errTurn3 := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn3}, makeOpts(true, turn3))
		if errTurn3 != nil {
			t.Fatalf("turn 3 compaction ExecuteStream() error = %v", errTurn3)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("turn 3 compaction chunk error = %v", chunk.Err)
			}
		}

		// Turn 4 normal follow-up verifies compaction read-only lookup did not corrupt the session ledger.
		turn4 := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[{"type":"message","role":"user","content":"Inspect repo"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"},{"type":"function_call","call_id":"call_2","name":"read_file","arguments":"{\"path\":\"go.mod\"}"},{"type":"function_call_output","call_id":"call_2","output":"module example"}]}`, model, instructions, toolsJSON))
		if _, errTurn4 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn4}, makeOpts(false, turn4)); errTurn4 != nil {
			t.Fatalf("turn 4 Execute() error = %v", errTurn4)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(captured) != 4 {
			t.Fatalf("captured upstream requests = %d, want 4", len(captured))
		}
		extractSigs := func(body []byte) map[string]string {
			out := make(map[string]string)
			for _, content := range ojson.GetBytes(body, "contents").Array() {
				for _, part := range content.Get("parts").Array() {
					if fc := part.Get("functionCall"); fc.Exists() {
						out[fc.Get("id").String()] = part.Get("thoughtSignature").String()
					}
				}
			}
			return out
		}
		if gotMode := ojson.GetBytes(captured[2], "toolConfig.functionCallingConfig.mode").String(); gotMode != "NONE" {
			t.Fatalf("compaction turn 3 toolConfig mode = %q, want NONE", gotMode)
		}
		turn3Sigs := extractSigs(captured[2])
		if turn3Sigs["call_1"] != sig1 || turn3Sigs["call_2"] != sig2 {
			t.Fatalf("compaction turn 3 signatures = %v, want call_1=%q call_2=%q", turn3Sigs, sig1, sig2)
		}
		turn4Sigs := extractSigs(captured[3])
		if turn4Sigs["call_1"] != sig1 || turn4Sigs["call_2"] != sig2 {
			t.Fatalf("post-compaction turn 4 signatures = %v, want call_1=%q call_2=%q", turn4Sigs, sig1, sig2)
		}
	})

	t.Run("session_replay_cache_mixed_web_search_and_function_tools", func(t *testing.T) {
		const (
			model        = "gemini-3.7-flash-ws-test-9423"
			instructions = "You are a coding assistant."
			toolsJSON    = `[{"type":"web_search"},{"type":"function","name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]`
		)
		reg := registry.GetGlobalRegistry()
		clientID := "gemini-compaction-ws-test-9423"
		reg.RegisterClient(clientID, "gemini", []*registry.ModelInfo{{
			ID:                model,
			Type:              "gemini",
			SupportsWebSearch: true,
		}})
		t.Cleanup(func() { reg.UnregisterClient(clientID) })
		sig1 := makeDistinctGemini3ThoughtSignature(0x41)
		sig2 := makeDistinctGemini3ThoughtSignature(0x42)
		sessionID := "sess-gemini-compaction-mixed-websearch-9423"

		var (
			mu       sync.Mutex
			captured [][]byte
			turn     int
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			captured = append(captured, append([]byte(nil), body...))
			turn++
			curTurn := turn
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			switch curTurn {
			case 1:
				_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Inspect main.go."},{"functionCall":{"id":"call_1","name":"read_file","args":{"path":"main.go"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":10,"totalTokenCount":60}}`, sig1)
			case 2:
				_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Inspect go.mod."},{"functionCall":{"id":"call_2","name":"read_file","args":{"path":"go.mod"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":10,"totalTokenCount":90}}`, sig2)
			default:
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Compacted summary with mixed tools."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":12,"totalTokenCount":112}}`)
			}
		}))
		defer server.Close()

		executor := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "gemini-replay-mixed-tools",
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "test-gemini-key",
				"base_url": server.URL,
			},
		}
		makeOpts := func(stream bool, raw []byte) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				Stream:          stream,
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				ResponseFormat:  sdktranslator.FormatOpenAIResponse,
				OriginalRequest: raw,
				Headers:         http.Header{"Session-Id": {sessionID}},
			}
		}

		turn1 := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[{"type":"message","role":"user","content":"Inspect repo"}]}`, model, instructions, toolsJSON))
		if _, errTurn1 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn1}, makeOpts(false, turn1)); errTurn1 != nil {
			t.Fatalf("turn 1 Execute() error = %v", errTurn1)
		}

		turn2 := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[{"type":"message","role":"user","content":"Inspect repo"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"}]}`, model, instructions, toolsJSON))
		if _, errTurn2 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn2}, makeOpts(false, turn2)); errTurn2 != nil {
			t.Fatalf("turn 2 Execute() error = %v", errTurn2)
		}

		turn3 := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","stream":true,"input":[{"type":"message","role":"user","content":"Inspect repo"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"},{"type":"function_call","call_id":"call_2","name":"read_file","arguments":"{\"path\":\"go.mod\"}"},{"type":"function_call_output","call_id":"call_2","output":"module example"},{"type":"compaction_trigger"}]}`, model, instructions, toolsJSON))
		streamRes, errTurn3 := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn3}, makeOpts(true, turn3))
		if errTurn3 != nil {
			t.Fatalf("turn 3 compaction ExecuteStream() error = %v", errTurn3)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("turn 3 compaction chunk error = %v", chunk.Err)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(captured) != 3 {
			t.Fatalf("captured upstream requests = %d, want 3", len(captured))
		}
		if !bytes.Contains(captured[0], []byte("googleSearch")) || !bytes.Contains(captured[1], []byte("googleSearch")) {
			t.Fatalf("expected normal turns to include googleSearch tool; turn1=%s turn2=%s", captured[0], captured[1])
		}
		if bytes.Contains(captured[2], []byte("googleSearch")) {
			t.Fatalf("compaction turn must strip googleSearch tool: %s", captured[2])
		}
		if gotMode := ojson.GetBytes(captured[2], "toolConfig.functionCallingConfig.mode").String(); gotMode != "NONE" {
			t.Fatalf("compaction turn toolConfig mode = %q, want NONE", gotMode)
		}
		turn3Sigs := make(map[string]string)
		for _, content := range ojson.GetBytes(captured[2], "contents").Array() {
			for _, part := range content.Get("parts").Array() {
				if fc := part.Get("functionCall"); fc.Exists() {
					turn3Sigs[fc.Get("id").String()] = part.Get("thoughtSignature").String()
				}
			}
		}
		if turn3Sigs["call_1"] != sig1 || turn3Sigs["call_2"] != sig2 {
			t.Fatalf("mixed-tools compaction turn 3 signatures = %v, want call_1=%q call_2=%q", turn3Sigs, sig1, sig2)
		}
	})
}

func TestGeminiExecutorCompactionErrorsFailExplicitly(t *testing.T) {
	triggerPayload := []byte(`{"model":"my-gemini-model","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Remember XYZ."}]},{"type":"compaction_trigger"}]}`)

	type statusCoder interface {
		StatusCode() int
	}
	type requestStopper interface {
		IsRequestScoped() bool
		IsRequestStop() bool
	}

	cases := []struct {
		name           string
		payload        []byte
		alt            string
		upstreamStatus int
		upstreamBody   string
		wantStatus     int
		wantUpstream   bool
	}{
		{
			name:           "upstream_http_500",
			payload:        triggerPayload,
			upstreamStatus: http.StatusInternalServerError,
			upstreamBody:   `{"error":{"code":500,"message":"internal failure"}}`,
			wantStatus:     http.StatusInternalServerError,
			wantUpstream:   true,
		},
		{
			name:           "incomplete_max_tokens_summary",
			payload:        triggerPayload,
			upstreamStatus: http.StatusOK,
			upstreamBody:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"Truncated summary"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			wantStatus:     http.StatusBadGateway,
			wantUpstream:   true,
		},
		{
			name:           "unspecified_finish_reason_with_text",
			payload:        triggerPayload,
			upstreamStatus: http.StatusOK,
			upstreamBody:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"Partial summary"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			wantStatus:     http.StatusBadGateway,
			wantUpstream:   true,
		},
		{
			name:           "missing_finish_reason_with_text",
			payload:        triggerPayload,
			upstreamStatus: http.StatusOK,
			upstreamBody:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"Partial summary"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			wantStatus:     http.StatusBadGateway,
			wantUpstream:   true,
		},
		{
			name:           "unexpected_tool_call_finish_reason_with_text",
			payload:        triggerPayload,
			upstreamStatus: http.StatusOK,
			upstreamBody:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"Partial summary"}]},"finishReason":"UNEXPECTED_TOOL_CALL"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			wantStatus:     http.StatusBadGateway,
			wantUpstream:   true,
		},
		{
			name:           "non_summary_function_call_output",
			payload:        triggerPayload,
			upstreamStatus: http.StatusOK,
			upstreamBody:   `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			wantStatus:     http.StatusBadGateway,
			wantUpstream:   true,
		},
		{
			name:           "whitespace_only_summary",
			payload:        triggerPayload,
			upstreamStatus: http.StatusOK,
			upstreamBody:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"   \n  "}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}`,
			wantStatus:     http.StatusBadGateway,
			wantUpstream:   true,
		},
		{
			name:         "corrupted_cpa_capsule",
			payload:      []byte(`{"model":"my-gemini-model","input":[{"type":"compaction","id":"cmp_ag_compact_bad","encrypted_content":"cpa-ag-compact-v1:corrupted"},{"type":"message","role":"user","content":"hi"}]}`),
			wantStatus:   http.StatusBadRequest,
			wantUpstream: false,
		},
		{
			name:         "empty_conversation_input",
			payload:      []byte(`{"model":"my-gemini-model","input":[{"type":"compaction_trigger"}]}`),
			wantStatus:   http.StatusBadRequest,
			wantUpstream: false,
		},
		{
			name:         "standalone_responses_compact_remains_501",
			payload:      []byte(`{"model":"my-gemini-model","input":[{"type":"message","role":"user","content":"hi"}]}`),
			alt:          "responses/compact",
			wantStatus:   http.StatusNotImplemented,
			wantUpstream: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstreamCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls++
				w.Header().Set("Content-Type", "application/json")
				status := tc.upstreamStatus
				if status == 0 {
					status = http.StatusOK
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, tc.upstreamBody)
			}))
			defer server.Close()

			executor := NewGeminiExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:       "gemini-err-" + tc.name,
				Provider: "gemini",
				Attributes: map[string]string{
					"api_key":  "test-gemini-key",
					"base_url": server.URL,
				},
			}
			_, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "my-gemini-model",
				Payload: tc.payload,
			}, cliproxyexecutor.Options{
				Alt:             tc.alt,
				Stream:          true,
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				ResponseFormat:  sdktranslator.FormatOpenAIResponse,
				OriginalRequest: tc.payload,
			})
			if errStream == nil {
				t.Fatalf("ExecuteStream() error = nil, want status %d", tc.wantStatus)
			}
			var sc statusCoder
			if !errors.As(errStream, &sc) || sc.StatusCode() != tc.wantStatus {
				t.Fatalf("ExecuteStream() error = %v (status %d), want status %d", errStream, func() int {
					if sc != nil {
						return sc.StatusCode()
					}
					return 0
				}(), tc.wantStatus)
			}
			if !tc.wantUpstream && upstreamCalls != 0 {
				t.Fatalf("upstream calls = %d, want 0", upstreamCalls)
			}
			if tc.wantUpstream && upstreamCalls == 0 {
				t.Fatal("expected upstream summary request to be sent")
			}
			if tc.name == "incomplete_max_tokens_summary" ||
				tc.name == "unspecified_finish_reason_with_text" ||
				tc.name == "missing_finish_reason_with_text" ||
				tc.name == "unexpected_tool_call_finish_reason_with_text" ||
				tc.name == "non_summary_function_call_output" {
				var stopper requestStopper
				if !errors.As(errStream, &stopper) || !stopper.IsRequestScoped() || !stopper.IsRequestStop() {
					t.Fatalf("expected post-summary validation error to be request-scoped and request-stop, got %T (%v)", errStream, errStream)
				}
			}
		})
	}
}

func TestGeminiExecutorCompactionPayloadConfigFinalBarrier(t *testing.T) {
	triggerPayload := []byte(`{
		"model": "my-gemini-model",
		"tools": [{"type": "function", "name": "read_file", "parameters": {"type": "object"}}],
		"tool_choice": "auto",
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Remember marker."}]},
			{"type": "compaction_trigger"}
		]
	}`)

	t.Run("applies_override_as_final_barrier", func(t *testing.T) {
		var captured []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Final barrier summary."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":5,"totalTokenCount":25}}`)
		}))
		defer server.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "my-gemini-model", Protocol: "gemini"}},
						Params: map[string]any{"generationConfig.temperature": 0.15},
					},
				},
			},
		}
		executor := NewGeminiExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "gemini-payload-barrier",
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "test-gemini-key",
				"base_url": server.URL,
			},
		}

		if _, errExec := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "my-gemini-model",
			Payload: triggerPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: triggerPayload,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if gotTemp := ojson.GetBytes(captured, "generationConfig.temperature").Float(); gotTemp != 0.15 {
			t.Fatalf("generationConfig.temperature = %v, want 0.15; body=%s", gotTemp, captured)
		}
		if gotMode := ojson.GetBytes(captured, "toolConfig.functionCallingConfig.mode").String(); gotMode != "NONE" {
			t.Fatalf("toolConfig.functionCallingConfig.mode = %q, want NONE; body=%s", gotMode, captured)
		}
	})

	t.Run("rejects_unsafe_tool_override_without_mutating_after_barrier", func(t *testing.T) {
		upstreamCalls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamCalls++
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "my-gemini-model", Protocol: "gemini"}},
						Params: map[string]any{"toolConfig.functionCallingConfig.mode": "AUTO"},
					},
				},
			},
		}
		executor := NewGeminiExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "gemini-payload-unsafe-tool",
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "test-gemini-key",
				"base_url": server.URL,
			},
		}

		_, errExec := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "my-gemini-model",
			Payload: triggerPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: triggerPayload,
		})
		if errExec == nil {
			t.Fatal("expected unsafe toolConfig override to fail read-only compaction validation, got nil")
		}
		if upstreamCalls != 0 {
			t.Fatalf("upstream calls = %d, want 0", upstreamCalls)
		}
	})
}

func TestGeminiExecutorCompactionPluginHooks(t *testing.T) {
	triggerPayload := []byte(`{"model":"my-gemini-model","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Plugin compaction test."}]},{"type":"compaction_trigger"}]}`)

	upstreamCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"unexpected"}]},"finishReason":"STOP"}]}`)
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "gemini-plugin-compact",
		Provider: "gemini",
		Attributes: map[string]string{
			"api_key":  "test-gemini-key",
			"base_url": server.URL,
		},
	}

	hookCalled := false
	streamRes, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "my-gemini-model",
		Payload: triggerPayload,
	}, cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: triggerPayload,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(ctx context.Context, hookReq cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				hookCalled = true
				if hookReq.Provider != "gemini" {
					t.Errorf("hook provider = %q, want gemini", hookReq.Provider)
				}
				return cliproxyexecutor.CompactionHookResponse{
					Handled: true,
					Summary: "Plugin-managed Gemini summary.",
				}
			},
		},
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream(plugin compaction) error = %v", errStream)
	}
	var buf bytes.Buffer
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error = %v", chunk.Err)
		}
		buf.Write(chunk.Payload)
	}
	if !hookCalled {
		t.Fatal("expected plugin Compact hook to be invoked")
	}
	if upstreamCalls != 0 {
		t.Fatalf("upstream calls = %d, want 0 when plugin takes over compaction", upstreamCalls)
	}
	events := parseGeminiCompactionSSEEvents(t, buf.String())
	var capsule string
	for _, ev := range events {
		if ev.Event == "response.completed" {
			capsule = ev.Data.Get("response.output.0.encrypted_content").String()
		}
	}
	unsealed, errUnseal := helps.UnsealAntigravityCompaction(capsule)
	if errUnseal != nil {
		t.Fatalf("UnsealAntigravityCompaction() error = %v", errUnseal)
	}
	if unsealed != "Plugin-managed Gemini summary." {
		t.Fatalf("unsealed summary = %q, want %q", unsealed, "Plugin-managed Gemini summary.")
	}
}

type geminiCompactionUsageCapture struct {
	authID     string
	sentinelID string
	mu         sync.Mutex
	records    []usage.Record
	sentinelCh chan struct{}
}

func (c *geminiCompactionUsageCapture) HandleUsage(_ context.Context, record usage.Record) {
	if record.AuthID == c.authID {
		c.mu.Lock()
		c.records = append(c.records, record)
		c.mu.Unlock()
		return
	}
	if record.AuthID == c.sentinelID {
		select {
		case c.sentinelCh <- struct{}{}:
		default:
		}
	}
}

func (c *geminiCompactionUsageCapture) drain(t *testing.T) []usage.Record {
	t.Helper()
	usage.PublishRecord(context.Background(), usage.Record{AuthID: c.sentinelID})
	select {
	case <-c.sentinelCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for usage records to flush")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]usage.Record(nil), c.records...)
}

type geminiCompactionUsageNoop struct{}

func (geminiCompactionUsageNoop) HandleUsage(context.Context, usage.Record) {}

func TestGeminiExecutorCompactionSummaryUsageReporting(t *testing.T) {
	type statusCoder interface {
		StatusCode() int
	}
	type requestStopper interface {
		IsRequestScoped() bool
		IsRequestStop() bool
	}

	cases := []struct {
		name          string
		upstreamBody  string
		wantErr       bool
		wantInput     int64
		wantOutput    int64
		wantReasoning int64
		wantTotal     int64
	}{
		{
			name:         "max_tokens_summary",
			upstreamBody: `{"candidates":[{"content":{"role":"model","parts":[{"text":"Partial summary"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			wantErr:      true,
			wantInput:    10,
			wantOutput:   5,
			wantTotal:    15,
		},
		{
			name:         "function_call_stop",
			upstreamBody: `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			wantErr:      true,
			wantInput:    10,
			wantOutput:   5,
			wantTotal:    15,
		},
		{
			name:         "whitespace_only_stop",
			upstreamBody: `{"candidates":[{"content":{"role":"model","parts":[{"text":"   \n  "}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}`,
			wantErr:      true,
			wantInput:    10,
			wantOutput:   2,
			wantTotal:    12,
		},
		{
			name:          "thought_only_stop",
			upstreamBody:  `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"internal notes only"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"thoughtsTokenCount":4,"totalTokenCount":14}}`,
			wantErr:       true,
			wantInput:     10,
			wantReasoning: 4,
			wantTotal:     14,
		},
		{
			name:         "empty_parts_stop",
			upstreamBody: `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":0,"totalTokenCount":10}}`,
			wantErr:      true,
			wantInput:    10,
			wantTotal:    10,
		},
		{
			name:         "valid_summary_stop",
			upstreamBody: `{"candidates":[{"content":{"role":"model","parts":[{"text":"Valid compaction summary."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}`,
			wantErr:      false,
			wantInput:    10,
			wantOutput:   6,
			wantTotal:    16,
		},
	}

	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			tcName := fmt.Sprintf("%s/stream=%t", tc.name, stream)
			t.Run(tcName, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.upstreamBody)
				}))
				defer server.Close()

				authID := "gemini-compaction-usage-" + tcName
				capture := &geminiCompactionUsageCapture{
					authID:     authID,
					sentinelID: authID + "-sentinel",
					sentinelCh: make(chan struct{}, 1),
				}
				usage.RegisterNamedPlugin(t.Name(), capture)
				t.Cleanup(func() {
					usage.RegisterNamedPlugin(t.Name(), geminiCompactionUsageNoop{})
				})

				payload := []byte(fmt.Sprintf(`{"model":"my-gemini-model","stream":%t,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Remember XYZ."}]},{"type":"compaction_trigger"}]}`, stream))
				executor := NewGeminiExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{
					ID:       authID,
					Provider: "gemini",
					Attributes: map[string]string{
						"api_key":  "test-gemini-key",
						"base_url": server.URL,
					},
				}

				apiCap := logging.NewDeferredAPICapture()
				ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)

				var errExec error
				if stream {
					var streamRes *cliproxyexecutor.StreamResult
					streamRes, errExec = executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
						Model:   "my-gemini-model",
						Payload: payload,
					}, cliproxyexecutor.Options{
						Stream:          true,
						SourceFormat:    sdktranslator.FormatOpenAIResponse,
						ResponseFormat:  sdktranslator.FormatOpenAIResponse,
						OriginalRequest: payload,
					})
					if errExec == nil && streamRes != nil {
						for chunk := range streamRes.Chunks {
							if chunk.Err != nil {
								errExec = chunk.Err
							}
						}
					}
				} else {
					var resp cliproxyexecutor.Response
					resp, errExec = executor.Execute(ctx, auth, cliproxyexecutor.Request{
						Model:   "my-gemini-model",
						Payload: payload,
					}, cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatOpenAIResponse,
						ResponseFormat:  sdktranslator.FormatOpenAIResponse,
						OriginalRequest: payload,
					})
					if !tc.wantErr && errExec == nil {
						if gotType := ojson.GetBytesNoCopy(resp.Payload, "output.0.type").String(); gotType != "compaction" {
							t.Fatalf("output.0.type = %q, want compaction; payload=%s", gotType, resp.Payload)
						}
					}
				}

				if tc.wantErr {
					var sc statusCoder
					if !errors.As(errExec, &sc) || sc.StatusCode() != http.StatusBadGateway {
						t.Fatalf("error = %v, want status %d", errExec, http.StatusBadGateway)
					}
					var stopper requestStopper
					if !errors.As(errExec, &stopper) || !stopper.IsRequestScoped() || !stopper.IsRequestStop() {
						t.Fatalf("expected request-scoped and request-stop error, got %T (%v)", errExec, errExec)
					}
					if diags := apiCap.ResponseDiagnostics(); len(diags) != 1 {
						t.Fatalf("ResponseDiagnostics count = %d, want 1", len(diags))
					}
				} else {
					if errExec != nil {
						t.Fatalf("unexpected error = %v", errExec)
					}
					if diags := apiCap.ResponseDiagnostics(); len(diags) != 0 {
						t.Fatalf("ResponseDiagnostics count = %d, want 0", len(diags))
					}
				}

				records := capture.drain(t)
				if len(records) != 1 {
					t.Fatalf("usage record count = %d, want 1; records=%+v", len(records), records)
				}
				rec := records[0]
				if rec.Failed != tc.wantErr {
					t.Fatalf("usage record Failed = %t, want %t; rec=%+v", rec.Failed, tc.wantErr, rec)
				}
				if tc.wantErr && (rec.Fail.StatusCode != http.StatusBadGateway || rec.Fail.Code != usage.FailureRequestScopedCode) {
					t.Fatalf("usage failure = %+v, want status=%d code=%q", rec.Fail, http.StatusBadGateway, usage.FailureRequestScopedCode)
				}
				if rec.Detail.InputTokens != tc.wantInput ||
					rec.Detail.OutputTokens != tc.wantOutput ||
					rec.Detail.ReasoningTokens != tc.wantReasoning ||
					rec.Detail.TotalTokens != tc.wantTotal {
					t.Fatalf("usage detail = %+v, want input=%d output=%d reasoning=%d total=%d",
						rec.Detail, tc.wantInput, tc.wantOutput, tc.wantReasoning, tc.wantTotal)
				}
			})
		}
	}
}

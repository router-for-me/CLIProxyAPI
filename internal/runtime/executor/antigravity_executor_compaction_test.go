package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityCompactionTriggerStreamGemini(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		contents := ojson.GetBytes(body, "request.contents").Array()
		if len(contents) > 0 {
			lastRole := contents[len(contents)-1].Get("role").String()
			if lastRole == "model" || lastRole == "assistant" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Requests ending with a model turn are not supported."}}`))
				return
			}
		}

		// When summary is requested with user turn at the end:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Summary of previous conversation"}],"role":"model"}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{
			"base_url": server.URL,
		},
	}

	payload := []byte(`{
		"model": "gemini-3.7-flash",
		"stream": true,
		"input": [
			{"type": "message", "role": "user", "content": "synthetic context"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "synthetic previous answer"}]},
			{"type": "compaction_trigger"}
		]
	}`)

	streamResult, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream failed: %v", err)
	}

	var buf bytes.Buffer
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
		buf.Write(chunk.Payload)
	}

	output := buf.String()
	for _, event := range []string{"response.created", "response.in_progress", "response.output_item.added", "response.output_item.done", "response.completed"} {
		if !strings.Contains(output, "event: "+event+"\n") {
			t.Fatalf("missing event %q in stream: %s", event, output)
		}
	}
	if !strings.Contains(output, `"type":"compaction"`) {
		t.Fatalf("expected stream to contain compaction item, got: %s", output)
	}
	if !strings.Contains(output, `"encrypted_content":"cpa-ag-compact-v1:`) {
		t.Fatalf("expected stream to contain sealed capsule, got: %s", output)
	}
}

func TestAntigravityCompactionTriggerStreamClaude(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if mode := ojson.GetBytes(body, "request.toolConfig.functionCallingConfig.mode"); mode.Exists() && mode.Str != "NONE" {
			t.Errorf("Claude compaction synthesized callable tool mode %s", mode.Raw)
		}
		contents := ojson.GetBytes(body, "request.contents").Array()
		if len(contents) > 0 {
			lastRole := contents[len(contents)-1].Get("role").String()
			if lastRole == "assistant" || lastRole == "model" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"This model does not support assistant message prefill. The conversation must end with a user message."}}`))
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Claude summary of previous conversation\"}],\"role\":\"model\"}}],\"usageMetadata\":{\"promptTokenCount\":20,\"candidatesTokenCount\":10,\"totalTokenCount\":30}}}\n\n"))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{
			"base_url": server.URL,
		},
	}

	payload := []byte(`{
		"model": "claude-sonnet-4-6",
		"stream": true,
		"input": [
			{"type": "message", "role": "user", "content": "context"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "answer"}]},
			{"type": "compaction_trigger"}
		]
	}`)

	streamResult, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream Claude failed: %v", err)
	}

	var buf bytes.Buffer
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
		buf.Write(chunk.Payload)
	}

	output := buf.String()
	if !strings.Contains(output, `"type":"compaction"`) {
		t.Fatalf("expected Claude compaction output in stream, got: %s", output)
	}
	if !strings.Contains(output, "event: response.completed\n") {
		t.Fatalf("expected response.completed in stream, got: %s", output)
	}
}

func TestAntigravityCompactionAltResponsesCompact(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		contents := ojson.GetBytes(body, "request.contents").Array()
		if len(contents) > 0 {
			lastRole := contents[len(contents)-1].Get("role").String()
			if lastRole == "model" || lastRole == "assistant" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Requests ending with a model turn are not supported."}}`))
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Summary of previous conversation"}],"role":"model"}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{
			"base_url": server.URL,
		},
	}

	payload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "message", "role": "user", "content": "synthetic context"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "synthetic previous answer"}]}
		]
	}`)

	resp, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Alt:            "responses/compact",
		Stream:         false,
	})
	if err != nil {
		t.Fatalf("Execute with Alt responses/compact failed: %v", err)
	}

	if !ojson.GetBytes(resp.Payload, "output.0.type").Exists() || ojson.GetBytes(resp.Payload, "output.0.type").String() != "compaction" {
		t.Fatalf("expected output.0.type to be compaction, got: %s", string(resp.Payload))
	}
	if !strings.HasPrefix(ojson.GetBytes(resp.Payload, "output.0.encrypted_content").String(), "cpa-ag-compact-v1:") {
		t.Fatalf("expected sealed encrypted_content, got: %s", string(resp.Payload))
	}
}

func TestAntigravityCompactionRejectsIncompleteSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Truncated summary"}],"role":"model"},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":10,"totalTokenCount":130,"cachedContentTokenCount":40}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{Antigravity: config.AntigravityConfig{}, RequestRetry: 1})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-incomplete-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}
	payload := []byte(`{"model":"gemini-3.7-flash","input":[{"type":"message","role":"user","content":"context"}]}`)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			options := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Alt:            "responses/compact",
				Stream:         stream,
			}
			requestPayload := payload
			if stream {
				options.Alt = ""
				requestPayload = []byte(`{"model":"gemini-3.7-flash","input":[{"type":"message","role":"user","content":"context"},{"type":"compaction_trigger"}]}`)
				result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: requestPayload}, options)
				if errExecute == nil {
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							errExecute = chunk.Err
						}
					}
				}
				if errExecute == nil {
					t.Fatal("expected incomplete summary to be rejected")
				}
				return
			}
			if _, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: requestPayload}, options); errExecute == nil {
				t.Fatal("expected incomplete summary to be rejected")
			}
		})
	}
}

func TestAntigravityCompactionPreservesSummaryUsageDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Complete summary"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":10,"totalTokenCount":130,"cachedContentTokenCount":40}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{Antigravity: config.AntigravityConfig{}, RequestRetry: 1})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-usage-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}
	payload := []byte(`{"model":"gemini-3.7-flash","input":[{"type":"message","role":"user","content":"context"}]}`)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			options := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Alt:            "responses/compact",
				Stream:         stream,
			}
			requestPayload := payload
			usagePath := "usage"
			var payloadOut []byte
			if stream {
				options.Alt = ""
				requestPayload = []byte(`{"model":"gemini-3.7-flash","input":[{"type":"message","role":"user","content":"context"},{"type":"compaction_trigger"}]}`)
				result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: requestPayload}, options)
				if errExecute != nil {
					t.Fatalf("ExecuteStream failed: %v", errExecute)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error: %v", chunk.Err)
					}
					data := chunk.Payload
					if marker := bytes.Index(data, []byte("data: ")); marker >= 0 {
						data = data[marker+len("data: "):]
					}
					if ojson.GetBytes(data, "type").String() == "response.completed" {
						payloadOut = data
					}
				}
				usagePath = "response.usage"
			} else {
				resp, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: requestPayload}, options)
				if errExecute != nil {
					t.Fatalf("Execute failed: %v", errExecute)
				}
				payloadOut = resp.Payload
			}
			if len(payloadOut) == 0 {
				t.Fatal("completed response payload not found")
			}
			if got := ojson.GetBytes(payloadOut, usagePath+".input_tokens_details.cached_tokens").Int(); got != 40 {
				t.Fatalf("cached_tokens = %d, want 40; payload=%s", got, payloadOut)
			}
			if got := ojson.GetBytes(payloadOut, usagePath+".output_tokens_details.reasoning_tokens").Int(); got != 10 {
				t.Fatalf("reasoning_tokens = %d, want 10; payload=%s", got, payloadOut)
			}
		})
	}
}

func TestAntigravityCompactionReplayNextTurn(t *testing.T) {
	var gotContents []ojson.Result
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.URL.Path, "generateContent") {
			gotBody = body
			gotContents = ojson.GetBytes(body, "request.contents").Array()
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Turn completed"}],"role":"model"}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{
			"base_url": server.URL,
		},
	}

	// 1. Trigger compaction to get capsule
	compactPayload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "message", "role": "user", "content": "hi"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "hello"}]},
			{"type": "compaction_trigger"}
		]
	}`)
	compactResp, errCompact := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: compactPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         false,
	})
	if errCompact != nil {
		t.Fatalf("compaction failed: %v", errCompact)
	}

	capsule := ojson.GetBytes(compactResp.Payload, "output.0.encrypted_content").String()
	if capsule == "" {
		t.Fatalf("empty capsule: %s", string(compactResp.Payload))
	}

	// 2. Next turn: send compaction capsule in input
	nextPayload := []byte(fmt.Sprintf(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": %q},
			{"type": "message", "role": "user", "content": "next task"}
		]
	}`, capsule))

	nextResp, errNext := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: nextPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         false,
	})
	if errNext != nil {
		t.Fatalf("next turn failed: %v", errNext)
	}
	if len(nextResp.Payload) == 0 {
		t.Fatal("empty response on next turn")
	}

	// Verify that the capsule was expanded to developer context in upstream contents or system instruction
	foundContext := false
	for _, content := range gotContents {
		for _, part := range content.Get("parts").Array() {
			if strings.Contains(part.Get("text").String(), "Context summary from previous turns") {
				foundContext = true
			}
		}
	}
	if !foundContext {
		systemText := ojson.GetBytes(gotBody, "request.systemInstruction.parts.0.text").String()
		if strings.Contains(systemText, "Context summary from previous turns") {
			foundContext = true
		}
	}
	if !foundContext {
		t.Fatalf("expected context summary in upstream request, got body: %s", string(gotBody))
	}

	// 3. Foreign or corrupted capsule rejection
	corruptedPayload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": "cpa-ag-compact-v1:bad-ciphertext"},
			{"type": "message", "role": "user", "content": "next task"}
		]
	}`)
	_, errCorrupted := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: corruptedPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         false,
	})
	if errCorrupted == nil {
		t.Fatal("expected error on corrupted capsule, got nil")
	}
}

func TestAntigravityCompactionSequentialCompactionPreservesContext(t *testing.T) {
	var summaryRequestBodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.URL.Path, "generateContent") {
			summaryRequestBodies = append(summaryRequestBodies, body)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Updated summary including earlier context"}],"role":"model"}}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":8,"totalTokenCount":23}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-auth-test",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{
			"base_url": server.URL,
		},
	}

	// 1. Initial compaction
	compactPayload1 := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "message", "role": "user", "content": "initial conversation"},
			{"type": "compaction_trigger"}
		]
	}`)
	resp1, err1 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: compactPayload1,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         false,
	})
	if err1 != nil {
		t.Fatalf("first compaction: %v", err1)
	}
	capsule1 := ojson.GetBytes(resp1.Payload, "output.0.encrypted_content").String()

	// 2. Second compaction triggered when input contains: old capsule + new conversation + compaction_trigger
	compactPayload2 := []byte(fmt.Sprintf(`{
		"model": "gemini-3.7-flash",
		"stream": true,
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": %q},
			{"type": "message", "role": "user", "content": "subsequent work"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "subsequent answer"}]},
			{"type": "compaction_trigger"}
		]
	}`, capsule1))

	streamResult, err2 := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: compactPayload2,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if err2 != nil {
		t.Fatalf("second compaction stream: %v", err2)
	}
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
	}

	// Verify that the second summary request to upstream retained the context from capsule1
	if len(summaryRequestBodies) < 2 {
		t.Fatalf("expected at least 2 summary requests, got %d", len(summaryRequestBodies))
	}
	secondReqBody := string(summaryRequestBodies[1])
	if !strings.Contains(secondReqBody, "Context summary from previous turns") {
		t.Fatalf("second summary request to upstream did not preserve first compaction summary: %s", secondReqBody)
	}

	// 3. Verify corrupted capsule accompanied by compaction_trigger is NOT silently ignored
	corruptedWithTrigger := []byte(`{
		"model": "gemini-3.7-flash",
		"stream": true,
		"input": [
			{"type": "compaction", "id": "cmp-1", "encrypted_content": "cpa-ag-compact-v1:corrupted-data"},
			{"type": "compaction_trigger"}
		]
	}`)
	_, errCorruptedTrigger := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: corruptedWithTrigger,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if errCorruptedTrigger == nil {
		t.Fatal("expected error on corrupted capsule with compaction trigger, got nil")
	}
}

func TestAntigravityCompactionUsesOriginalPublicTranscript(t *testing.T) {
	capsule, errSeal := helps.SealAntigravityCompaction("portable summary", "gpt-example")
	if errSeal != nil {
		t.Fatal(errSeal)
	}
	req := cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: []byte(`{"input":"unused-transformed-history"}`)}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: []byte(`{"input":[{"type":"compaction","encrypted_content":"` + capsule + `"},{"type":"compaction","encrypted_content":"provider-opaque-content"},{"type":"reasoning","encrypted_content":"private-signature","summary":[{"type":"summary_text","text":"private-reasoning"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"public user context"}]},{"type":"compaction_trigger"}]}`),
	}
	received := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"next summary"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":1,"totalTokenCount":6}}}`)
	}))
	defer server.Close()
	executor := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), server.URL)
	for _, stream := range []bool{false, true} {
		opts.Stream = stream
		if stream {
			result, errExecute := executor.ExecuteStream(context.Background(), auth, req, opts)
			if errExecute != nil {
				t.Fatal(errExecute)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
		} else if _, errExecute := executor.Execute(context.Background(), auth, req, opts); errExecute != nil {
			t.Fatal(errExecute)
		}
		select {
		case body := <-received:
			for _, want := range []string{"portable summary", "public user context"} {
				if !bytes.Contains(body, []byte(want)) {
					t.Errorf("summary input does not contain %q: %s", want, body)
				}
			}
			for _, forbidden := range []string{capsule, "provider-opaque-content", "private-signature", "private-reasoning", "unused-transformed-history"} {
				if bytes.Contains(body, []byte(forbidden)) {
					t.Errorf("summary input contains excluded content %q: %s", forbidden, body)
				}
			}
		default:
			t.Fatal("summary request did not reach upstream")
		}
	}
}

func TestAntigravityCompactionPreservesToolsAndReplaysReasoningSignatures(t *testing.T) {
	const (
		model        = "gemini-3.7-flash"
		instructions = "You are a coding assistant."
		toolsJSON    = `[{"type":"function","name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]`
		extraTool    = `{"type":"additional_tools","tools":[{"type":"function","name":"grep_code","parameters":{"type":"object","properties":{"pattern":{"type":"string"}}}}]}`
	)
	baseSigBytes, errDecode := base64.StdEncoding.DecodeString(issue4959GeminiThoughtSignature())
	if errDecode != nil {
		t.Fatalf("decode base Gemini signature: %v", errDecode)
	}
	makeDistinctSig := func(tag byte) string {
		buf := append([]byte(nil), baseSigBytes...)
		buf[len(buf)-1] ^= tag
		return base64.StdEncoding.EncodeToString(buf)
	}

	type compactionCase struct {
		name              string
		streamCompact     bool
		useMetadataSID    bool
		includeReason     bool
		detachedReason    bool
		topLevelExtraTool bool
		tamperTools       bool
	}
	cases := []compactionCase{
		{name: "stream_compaction_trigger_header_session", streamCompact: true, includeReason: true},
		{name: "nonstream_responses_compact_metadata_session", streamCompact: false, useMetadataSID: true, includeReason: true},
		{name: "top_level_additional_tools_matches_normal_turn", streamCompact: false, topLevelExtraTool: true},
		{name: "detached_signature_only_reasoning_preserved_for_replay", streamCompact: false, detachedReason: true},
		{name: "tampered_tools_rejects_replay", streamCompact: false, tamperTools: true},
	}

	for idx, tc := range cases {
		sig1 := makeDistinctSig(byte(idx*2 + 1))
		sig2 := makeDistinctSig(byte(idx*2 + 2))
		t.Run(tc.name, func(t *testing.T) {
			var captured [][]byte
			turn := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				captured = append(captured, body)
				turn++
				w.Header().Set("Content-Type", "application/json")
				switch turn {
				case 1:
					_, _ = fmt.Fprintf(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Inspect main.go first."},{"functionCall":{"id":"call_1","name":"read_file","args":{"path":"main.go"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120}}}`, sig1)
				case 2:
					_, _ = fmt.Fprintf(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Now grep TODOs."},{"functionCall":{"id":"call_2","name":"grep_code","args":{"pattern":"TODO"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":200,"candidatesTokenCount":20,"totalTokenCount":220}}}`, sig2)
				default:
					_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Concise summary of repo inspection."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":300,"candidatesTokenCount":15,"totalTokenCount":315}}}`)
				}
			}))
			defer server.Close()

			executor := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth(t.Name(), server.URL)
			sessionID := "sess-issue8619-" + tc.name

			makeOpts := func(alt string, stream bool, rawBody []byte) cliproxyexecutor.Options {
				opts := cliproxyexecutor.Options{
					Alt:             alt,
					Stream:          stream,
					SourceFormat:    sdktranslator.FormatOpenAIResponse,
					ResponseFormat:  sdktranslator.FormatOpenAIResponse,
					OriginalRequest: rawBody,
				}
				if !tc.useMetadataSID {
					opts.Headers = http.Header{"Session-Id": {sessionID}}
				}
				return opts
			}
			metadataField := ""
			if tc.useMetadataSID {
				metadataField = fmt.Sprintf(`"metadata":{"session_id":%q},`, sessionID)
			}
			topAdditionalField := ""
			if tc.topLevelExtraTool {
				topAdditionalField = `"additional_tools":[{"type":"function","name":"list_dir","parameters":{"type":"object","properties":{"dir":{"type":"string"}}}}],`
			}

			// Turn 1: initial request returning call_1 with sig1.
			turn1Body := []byte(fmt.Sprintf(`{%s%s"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[%s,{"type":"message","role":"user","content":"Inspect repo"}]}`,
				metadataField, topAdditionalField, model, instructions, toolsJSON, extraTool))
			if _, errTurn1 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn1Body}, makeOpts("", false, turn1Body)); errTurn1 != nil {
				t.Fatalf("turn 1 Execute failed: %v", errTurn1)
			}

			// Turn 2: follow-up with call_1 output returning call_2 with sig2.
			reason1 := ""
			if tc.includeReason {
				reason1 = `{"type":"reasoning","encrypted_content":"client-private-r1","summary":[{"type":"summary_text","text":"Inspect main.go first."}]},`
			} else if tc.detachedReason {
				reason1 = fmt.Sprintf(`{"type":"reasoning","encrypted_content":%q,"summary":[]},`, sig1)
			}
			turn2Body := []byte(fmt.Sprintf(`{%s%s"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[%s,{"type":"message","role":"user","content":"Inspect repo"},%s{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"}]}`,
				metadataField, topAdditionalField, model, instructions, toolsJSON, extraTool, reason1))
			if _, errTurn2 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn2Body}, makeOpts("", false, turn2Body)); errTurn2 != nil {
				t.Fatalf("turn 2 Execute failed: %v", errTurn2)
			}

			// Turn 3: compaction turn (either stream compaction_trigger or non-stream /responses/compact).
			reason2 := ""
			if tc.includeReason {
				reason2 = `{"type":"reasoning","encrypted_content":"client-private-r2","summary":[{"type":"summary_text","text":"Now grep TODOs."}]},`
			}
			compactToolsJSON := toolsJSON
			if tc.tamperTools {
				compactToolsJSON = `[{"type":"function","name":"other_tool","parameters":{"type":"object"}}]`
			}
			triggerSuffix := ""
			alt := "responses/compact"
			if tc.streamCompact {
				triggerSuffix = `,{"type":"compaction_trigger"}`
				alt = ""
			}
			turn3Body := []byte(fmt.Sprintf(`{%s%s"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[%s,{"type":"message","role":"user","content":"Inspect repo"},%s{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"},%s{"type":"function_call","call_id":"call_2","name":"grep_code","arguments":"{\"pattern\":\"TODO\"}"},{"type":"function_call_output","call_id":"call_2","output":"main.go:1: TODO"}%s]}`,
				metadataField, topAdditionalField, model, instructions, compactToolsJSON, extraTool, reason1, reason2, triggerSuffix))

			if tc.streamCompact {
				streamRes, errCompact := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn3Body}, makeOpts(alt, true, turn3Body))
				if errCompact != nil {
					t.Fatalf("compaction ExecuteStream failed: %v", errCompact)
				}
				for chunk := range streamRes.Chunks {
					if chunk.Err != nil {
						t.Fatalf("compaction stream chunk error: %v", chunk.Err)
					}
				}
			} else {
				if _, errCompact := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn3Body}, makeOpts(alt, false, turn3Body)); errCompact != nil {
					t.Fatalf("compaction Execute failed: %v", errCompact)
				}
			}

			if len(captured) != 3 {
				t.Fatalf("captured upstream requests = %d, want 3", len(captured))
			}
			turn2Req := captured[1]
			compactReq := captured[2]

			if got := ojson.GetBytes(compactReq, "request.toolConfig.functionCallingConfig.mode").String(); got != "NONE" {
				t.Fatalf("compaction toolConfig mode = %q, want NONE", got)
			}
			if bytes.Contains(compactReq, []byte("client-private-r1")) || bytes.Contains(compactReq, []byte("client-private-r2")) {
				t.Fatalf("private client reasoning leaked into compaction summary request: %s", compactReq)
			}

			if !tc.tamperTools {
				wantSys := ojson.GetBytes(turn2Req, "request.systemInstruction").Raw
				gotSys := ojson.GetBytes(compactReq, "request.systemInstruction").Raw
				if gotSys != wantSys {
					t.Fatalf("compaction systemInstruction drifted:\ngot:  %s\nwant: %s", gotSys, wantSys)
				}
				wantTools := ojson.GetBytes(turn2Req, "request.tools").Raw
				gotTools := ojson.GetBytes(compactReq, "request.tools").Raw
				if gotTools != wantTools {
					t.Fatalf("compaction tools drifted:\ngot:  %s\nwant: %s", gotTools, wantTools)
				}
			}

			sigsByCallID := make(map[string]string)
			for _, content := range ojson.GetBytes(compactReq, "request.contents").Array() {
				for _, part := range content.Get("parts").Array() {
					if fc := part.Get("functionCall"); fc.Exists() {
						sigsByCallID[fc.Get("id").String()] = part.Get("thoughtSignature").String()
					}
				}
			}
			wantSig1, wantSig2 := sig1, sig2
			if tc.tamperTools {
				wantSig1 = "skip_thought_signature_validator"
				wantSig2 = "skip_thought_signature_validator"
			}
			if got := sigsByCallID["call_1"]; got != wantSig1 {
				t.Fatalf("compaction call_1 thoughtSignature = %q, want %q", got, wantSig1)
			}
			if got := sigsByCallID["call_2"]; got != wantSig2 {
				t.Fatalf("compaction call_2 thoughtSignature = %q, want %q", got, wantSig2)
			}

			// Verify read-only compaction did not mutate or clear the session replay ledger.
			if !tc.tamperTools {
				turn4Body := []byte(fmt.Sprintf(`{%s%s"model":%q,"instructions":%q,"tools":%s,"tool_choice":"auto","input":[%s,{"type":"message","role":"user","content":"Inspect repo"},%s{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"},%s{"type":"function_call","call_id":"call_2","name":"grep_code","arguments":"{\"pattern\":\"TODO\"}"},{"type":"function_call_output","call_id":"call_2","output":"main.go:1: TODO"}]}`,
					metadataField, topAdditionalField, model, instructions, toolsJSON, extraTool, reason1, reason2))
				if _, errTurn4 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn4Body}, makeOpts("", false, turn4Body)); errTurn4 != nil {
					t.Fatalf("post-compaction turn 4 Execute failed: %v", errTurn4)
				}
				if len(captured) != 4 {
					t.Fatalf("captured upstream requests after turn 4 = %d, want 4", len(captured))
				}
				turn4Sigs := make(map[string]string)
				for _, content := range ojson.GetBytes(captured[3], "request.contents").Array() {
					for _, part := range content.Get("parts").Array() {
						if fc := part.Get("functionCall"); fc.Exists() {
							turn4Sigs[fc.Get("id").String()] = part.Get("thoughtSignature").String()
						}
					}
				}
				if turn4Sigs["call_1"] != sig1 || turn4Sigs["call_2"] != sig2 {
					t.Fatalf("post-compaction replay ledger mutated: call_1=%q (want %q), call_2=%q (want %q)", turn4Sigs["call_1"], sig1, turn4Sigs["call_2"], sig2)
				}
			}
		})
	}
}

func TestAntigravityCompactionPreservesAllowedToolsSubsetAndForcesModeNone(t *testing.T) {
	const (
		model        = "gemini-3.7-flash"
		instructions = "You are a coding assistant."
		toolsJSON    = `[{"type":"function","name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}},{"type":"function","name":"delete_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]`
		toolChoice   = `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"read_file"}]}`
	)
	baseSigBytes, errDecode := base64.StdEncoding.DecodeString(issue4959GeminiThoughtSignature())
	if errDecode != nil {
		t.Fatalf("decode base Gemini signature: %v", errDecode)
	}
	baseSigBytes[len(baseSigBytes)-1] ^= 0x31
	sig1 := base64.StdEncoding.EncodeToString(baseSigBytes)

	var captured [][]byte
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = append(captured, body)
		turn++
		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			_, _ = fmt.Fprintf(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read_file","args":{"path":"main.go"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":10,"totalTokenCount":60}}}`, sig1)
			return
		}
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Allowed-tools summary."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":60,"candidatesTokenCount":10,"totalTokenCount":70}}}`)
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), server.URL)
	optsBase := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Headers:        http.Header{"Session-Id": {"sess-allowed-tools-8619"}},
	}

	turn1Body := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":%s,"input":[{"type":"message","role":"user","content":"Read main.go"}]}`,
		model, instructions, toolsJSON, toolChoice))
	opts1 := optsBase
	opts1.OriginalRequest = turn1Body
	if _, errTurn1 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn1Body}, opts1); errTurn1 != nil {
		t.Fatalf("turn 1 Execute failed: %v", errTurn1)
	}

	compactBody := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":%s,"input":[{"type":"message","role":"user","content":"Read main.go"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"}]}`,
		model, instructions, toolsJSON, toolChoice))
	optsCompact := optsBase
	optsCompact.Alt = "responses/compact"
	optsCompact.OriginalRequest = compactBody
	if _, errCompact := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: compactBody}, optsCompact); errCompact != nil {
		t.Fatalf("compaction Execute failed: %v", errCompact)
	}

	if len(captured) != 2 {
		t.Fatalf("captured upstream requests = %d, want 2", len(captured))
	}
	normalTools := ojson.GetBytes(captured[0], "request.tools").Raw
	compactTools := ojson.GetBytes(captured[1], "request.tools").Raw
	if compactTools != normalTools {
		t.Fatalf("compaction tools drifted from allowed_tools subset:\ngot:  %s\nwant: %s", compactTools, normalTools)
	}
	decls := ojson.GetBytes(captured[1], "request.tools.0.functionDeclarations").Array()
	if len(decls) != 1 || decls[0].Get("name").String() != "read_file" {
		t.Fatalf("compaction functionDeclarations = %s, want only [read_file]", compactTools)
	}
	if gotMode := ojson.GetBytes(captured[1], "request.toolConfig.functionCallingConfig.mode").String(); gotMode != "NONE" {
		t.Fatalf("compaction toolConfig mode = %q, want NONE", gotMode)
	}
	if ojson.GetBytes(captured[1], "request.toolConfig.functionCallingConfig.allowedFunctionNames").Exists() {
		t.Fatalf("compaction toolConfig unexpectedly kept allowedFunctionNames: %s", ojson.GetBytes(captured[1], "request.toolConfig").Raw)
	}
	gotSig := ojson.GetBytes(captured[1], "request.contents.1.parts.0.thoughtSignature").String()
	if gotSig != sig1 {
		t.Fatalf("compaction call_1 thoughtSignature = %q, want %q", gotSig, sig1)
	}
}

func TestAntigravityResponsesNormalTurnRejectsToolPolicyChangeWhileCompactionAllowsNone(t *testing.T) {
	const (
		model        = "gemini-3.7-flash"
		instructions = "You are a coding assistant."
		toolsJSON    = `[{"type":"function","name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}},{"type":"function","name":"grep_code","parameters":{"type":"object","properties":{"pattern":{"type":"string"}}}}]`
	)
	baseSigBytes, errDecode := base64.StdEncoding.DecodeString(issue4959GeminiThoughtSignature())
	if errDecode != nil {
		t.Fatalf("decode base Gemini signature: %v", errDecode)
	}
	baseSigBytes[len(baseSigBytes)-1] ^= 0x55
	sig1 := base64.StdEncoding.EncodeToString(baseSigBytes)

	var captured [][]byte
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = append(captured, body)
		turn++
		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			_, _ = fmt.Fprintf(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read_file","args":{"path":"main.go"}},"thoughtSignature":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":10,"totalTokenCount":60}}}`, sig1)
			return
		}
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":60,"candidatesTokenCount":10,"totalTokenCount":70}}}`)
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), server.URL)
	optsBase := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Headers:        http.Header{"Session-Id": {"sess-policy-strict-8619"}},
	}

	// Turn 1: forced read_file records strict contextHash (with allowedFunctionNames=["read_file"]) and compactionContextHash.
	turn1Body := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":{"type":"function","name":"read_file"},"input":[{"type":"message","role":"user","content":"Read main.go"}]}`,
		model, instructions, toolsJSON))
	opts1 := optsBase
	opts1.OriginalRequest = turn1Body
	if _, errTurn1 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn1Body}, opts1); errTurn1 != nil {
		t.Fatalf("turn 1 Execute failed: %v", errTurn1)
	}

	// Turn 2 (normal Responses request): switching forced function from read_file to grep_code must reject strict replay.
	turn2Body := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":{"type":"function","name":"grep_code"},"input":[{"type":"message","role":"user","content":"Read main.go"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"}]}`,
		model, instructions, toolsJSON))
	opts2 := optsBase
	opts2.OriginalRequest = turn2Body
	if _, errTurn2 := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn2Body}, opts2); errTurn2 != nil {
		t.Fatalf("turn 2 Execute failed: %v", errTurn2)
	}
	if got := ojson.GetBytes(captured[1], "request.contents.1.parts.0.thoughtSignature").String(); got != "skip_thought_signature_validator" {
		t.Fatalf("normal turn with changed forced tool_choice replayed signature %q, want rejection (skip_thought_signature_validator)", got)
	}

	// Turn 3 (Antigravity public compaction on a fresh session): switching to NONE must allow read-only compaction replay.
	optsBase.Headers = http.Header{"Session-Id": {"sess-policy-compact-8619"}}
	turn = 0
	opts1b := optsBase
	opts1b.OriginalRequest = turn1Body
	if _, errTurn1b := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: turn1Body}, opts1b); errTurn1b != nil {
		t.Fatalf("session 2 turn 1 Execute failed: %v", errTurn1b)
	}
	compactBody := []byte(fmt.Sprintf(`{"model":%q,"instructions":%q,"tools":%s,"tool_choice":{"type":"function","name":"read_file"},"input":[{"type":"message","role":"user","content":"Read main.go"},{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"main.go\"}"},{"type":"function_call_output","call_id":"call_1","output":"package main"}]}`,
		model, instructions, toolsJSON))
	optsCompact := optsBase
	optsCompact.Alt = "responses/compact"
	optsCompact.OriginalRequest = compactBody
	if _, errCompact := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: compactBody}, optsCompact); errCompact != nil {
		t.Fatalf("compaction Execute failed: %v", errCompact)
	}
	compactReq := captured[len(captured)-1]
	if gotMode := ojson.GetBytes(compactReq, "request.toolConfig.functionCallingConfig.mode").String(); gotMode != "NONE" {
		t.Fatalf("compaction toolConfig mode = %q, want NONE", gotMode)
	}
	if got := ojson.GetBytes(compactReq, "request.contents.1.parts.0.thoughtSignature").String(); got != sig1 {
		t.Fatalf("compaction call_1 thoughtSignature = %q, want %q", got, sig1)
	}
}

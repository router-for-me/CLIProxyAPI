package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityExecutorPreservesAssistantPrefillAndEchoesOpenAIPrefix(t *testing.T) {
	var captured []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read body: %v", errRead)
			return
		}
		captured = body
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"response\":{\"responseId\":\"resp_1\",\"modelVersion\":\"tab_flash_lite_preview\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Yushan\\\", \\\"height_m\\\": 3952}\"}]}}]}}\n\n"))
			_, _ = w.Write([]byte("data: {\"response\":{\"responseId\":\"resp_1\",\"modelVersion\":\"tab_flash_lite_preview\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":12,\"candidatesTokenCount\":8,\"totalTokenCount\":20}}}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"responseId":"resp_1","modelVersion":"tab_flash_lite_preview","candidates":[{"content":{"role":"model","parts":[{"text":"Yushan\", \"height_m\": 3952}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":8,"totalTokenCount":20}}}`))
	}))
	defer server.Close()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := testAntigravityAuth(server.URL)
	auth.Metadata["project_id"] = "proj-prefill-1"

	openAIPayload := []byte(`{
		"model": "tab_flash_lite_preview",
		"messages": [
			{"role": "user", "content": "Output JSON for Taiwan highest peak."},
			{"role": "assistant", "content": "{\"mountain\": \"", "prefix": true}
		]
	}`)

	t.Run("OpenAI non-stream preserves trailing model turn and prepends prefix", func(t *testing.T) {
		req := cliproxyexecutor.Request{Model: "tab_flash_lite_preview", Payload: openAIPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: openAIPayload,
		}
		resp, errExec := exec.Execute(context.Background(), auth, req, opts)
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		contents := ojson.GetBytes(captured, "request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("expected 2 upstream contents without synthetic empty user, got %d: %s", len(contents), captured)
		}
		if contents[1].Get("role").String() != "model" || contents[1].Get("parts.0.text").String() != `{"mountain": "` {
			t.Fatalf("unexpected trailing content: %s", contents[1].Raw)
		}
		gotContent := ojson.GetBytes(resp.Payload, "choices.0.message.content").String()
		wantContent := `{"mountain": "Yushan", "height_m": 3952}`
		if gotContent != wantContent {
			t.Fatalf("choices.0.message.content = %q, want %q (raw=%s)", gotContent, wantContent, resp.Payload)
		}
	})

	t.Run("OpenAI stream preserves trailing model turn and prepends prefix once", func(t *testing.T) {
		req := cliproxyexecutor.Request{Model: "tab_flash_lite_preview", Payload: openAIPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: openAIPayload,
			Stream:          true,
		}
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var combined strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream error: %v", chunk.Err)
			}
			for _, line := range strings.Split(string(chunk.Payload), "\n") {
				data := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
				if data == "" || data == "[DONE]" {
					continue
				}
				if delta := ojson.Get(data, "choices.0.delta.content"); delta.Type == ojson.String {
					combined.WriteString(delta.String())
				}
			}
		}
		contents := ojson.GetBytes(captured, "request.contents").Array()
		if len(contents) != 2 || contents[1].Get("role").String() != "model" {
			t.Fatalf("expected 2 upstream contents ending on model, got: %s", captured)
		}
		want := `{"mountain": "Yushan", "height_m": 3952}`
		if combined.String() != want {
			t.Fatalf("streamed content = %q, want %q", combined.String(), want)
		}
	})

	t.Run("Gemini 3.8+ still appends trailing empty user turn", func(t *testing.T) {
		geminiPayload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"text":"{"}]}]}`)
		req := cliproxyexecutor.Request{Model: "gemini-3.8-flash-high", Payload: geminiPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: geminiPayload,
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		contents := ojson.GetBytes(captured, "request.contents").Array()
		if len(contents) != 3 || contents[2].Get("role").String() != "user" {
			t.Fatalf("expected trailing empty user turn for gemini-3.8-flash-high, got: %s", captured)
		}
	})
}

func TestAntigravityClaudePrefillDisablesBuiltInThinkingBeforePayloadBarrier(t *testing.T) {
	var captured []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"response\":{\"responseId\":\"resp_c1\",\"modelVersion\":\"claude-sonnet-4-5\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"1}\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2,\"totalTokenCount\":12}}}\n\n"))
	}))
	defer server.Close()

	claudePrefillReq := []byte(`{
		"model": "claude-sonnet-4-5",
		"max_tokens": 4096,
		"thinking": {"type": "enabled", "budget_tokens": 2048},
		"messages": [
			{"role": "user", "content": "Return {\"a\": 1}"},
			{"role": "assistant", "content": "{\"a\": "}
		]
	}`)

	t.Run("strips built-in thinkingConfig for unsigned Claude 4.5 prefill", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.Metadata["project_id"] = "proj-claude-prefill"

		req := cliproxyexecutor.Request{Model: "claude-sonnet-4-5", Payload: claudePrefillReq}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			ResponseFormat:  sdktranslator.FormatClaude,
			OriginalRequest: claudePrefillReq,
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if ojson.GetBytes(captured, "request.generationConfig.thinkingConfig").Exists() {
			t.Fatalf("expected thinkingConfig stripped for unsigned Claude prefill, got: %s", captured)
		}
		contents := ojson.GetBytes(captured, "request.contents").Array()
		if len(contents) != 2 || contents[1].Get("role").String() != "model" || contents[1].Get("parts.0.text").String() != `{"a": ` {
			t.Fatalf("unexpected Claude prefill contents: %s", captured)
		}
	})

	t.Run("user payload override remains final semantic barrier", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "claude-sonnet-4-5", Protocol: "antigravity"}},
						Params: map[string]any{"generationConfig.thinkingConfig.thinkingBudget": 1024},
					},
				},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := testAntigravityAuth(server.URL)
		auth.Metadata["project_id"] = "proj-claude-prefill"

		req := cliproxyexecutor.Request{Model: "claude-sonnet-4-5", Payload: claudePrefillReq}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			ResponseFormat:  sdktranslator.FormatClaude,
			OriginalRequest: claudePrefillReq,
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := ojson.GetBytes(captured, "request.generationConfig.thinkingConfig.thinkingBudget").Int(); got != 1024 {
			t.Fatalf("user payload override lost: thinkingBudget = %d, want 1024; body=%s", got, captured)
		}
	})
}

func TestClaudeExecutorPrefillDisablesThinkingAndEchoesOpenAIPrefix(t *testing.T) {
	var captured []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_p1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5-20250929\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n"))
		_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
		_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"42}\"}}\n\n"))
		_, _ = w.Write([]byte("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"))
		_, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"))
		_, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}))
	defer server.Close()

	openAIPayload := []byte(`{
		"model": "claude-sonnet-4-5-20250929",
		"reasoning_effort": "high",
		"messages": [
			{"role": "user", "content": "Return {\"val\": 42}"},
			{"role": "assistant", "content": "{\"val\": ", "prefix": true}
		]
	}`)

	exec := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sk-ant-api03-test",
			"base_url": server.URL,
		},
	}

	t.Run("non-stream", func(t *testing.T) {
		req := cliproxyexecutor.Request{Model: "claude-sonnet-4-5-20250929", Payload: openAIPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: openAIPayload,
		}
		resp, errExec := exec.Execute(context.Background(), auth, req, opts)
		if errExec != nil {
			t.Fatalf("ClaudeExecutor.Execute() error = %v", errExec)
		}
		if ojson.GetBytes(captured, "thinking").Exists() {
			t.Fatalf("expected thinking removed on unsigned Claude prefill, got: %s", captured)
		}
		msgs := ojson.GetBytes(captured, "messages").Array()
		if len(msgs) != 2 || msgs[1].Get("role").String() != "assistant" {
			t.Fatalf("expected 2 messages ending on assistant prefill, got: %s", captured)
		}
		if got := ojson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != `{"val": 42}` {
			t.Fatalf("choices.0.message.content = %q, want %q (raw=%s)", got, `{"val": 42}`, resp.Payload)
		}
	})

	t.Run("stream", func(t *testing.T) {
		req := cliproxyexecutor.Request{Model: "claude-sonnet-4-5-20250929", Payload: openAIPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: openAIPayload,
			Stream:          true,
		}
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			t.Fatalf("ClaudeExecutor.ExecuteStream() error = %v", errStream)
		}
		var combined strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream error: %v", chunk.Err)
			}
			for _, line := range strings.Split(string(chunk.Payload), "\n") {
				data := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
				if data == "" || data == "[DONE]" {
					continue
				}
				if delta := ojson.Get(data, "choices.0.delta.content"); delta.Type == ojson.String {
					combined.WriteString(delta.String())
				}
			}
		}
		if combined.String() != `{"val": 42}` {
			t.Fatalf("streamed content = %q, want %q", combined.String(), `{"val": 42}`)
		}
	})
}

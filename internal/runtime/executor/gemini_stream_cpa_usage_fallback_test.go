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

func TestGeminiExecutorStream_TerminalFinishWithoutUsageMetadata(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"candidates":[{"content":{"parts":[{"text":"OK"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":36,"candidatesTokenCount":2,"totalTokenCount":94,"thoughtsTokenCount":56},"modelVersion":"gemini-2.5-pro","responseId":"resp_example"}`,
		``,
		`data: {"candidates":[{"index":0}]}`,
		``,
		`data: {"candidates":[{"finishReason":"STOP","index":0}]}`,
		``,
		``,
	}, "\n")

	t.Run("gemini_to_gemini_sse_emits_trailing_usageMetadata", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, upstreamSSE)
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:         t.Name(),
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}
		result, errExecute := NewGeminiExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         true,
		})
		if errExecute != nil {
			t.Fatalf("ExecuteStream() error = %v", errExecute)
		}

		var payloads []string
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
			for _, line := range strings.Split(string(chunk.Payload), "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "" || data == "[DONE]" {
					continue
				}
				payloads = append(payloads, data)
			}
		}

		var sawIntermediate, sawFinish, sawFinalUsage bool
		for _, p := range payloads {
			if strings.Contains(p, `"OK"`) {
				sawIntermediate = true
				if ojson.Get(p, "usageMetadata").Exists() {
					t.Errorf("intermediate Gemini SSE chunk leaked usageMetadata: %s", p)
				}
				if got := ojson.Get(p, "cpaUsageMetadata.totalTokenCount").Int(); got != 94 {
					t.Errorf("intermediate Gemini SSE chunk cpaUsageMetadata.totalTokenCount = %d, want 94; payload=%s", got, p)
				}
			}
			if ojson.Get(p, "candidates.0.finishReason").String() == "STOP" {
				sawFinish = true
			}
			if !ojson.Get(p, "candidates").Exists() && ojson.Get(p, "usageMetadata").IsObject() {
				sawFinalUsage = true
				if got := ojson.Get(p, "usageMetadata.promptTokenCount").Int(); got != 36 {
					t.Errorf("trailing usageMetadata.promptTokenCount = %d, want 36; payload=%s", got, p)
				}
				if got := ojson.Get(p, "usageMetadata.candidatesTokenCount").Int(); got != 2 {
					t.Errorf("trailing usageMetadata.candidatesTokenCount = %d, want 2; payload=%s", got, p)
				}
				if got := ojson.Get(p, "usageMetadata.thoughtsTokenCount").Int(); got != 56 {
					t.Errorf("trailing usageMetadata.thoughtsTokenCount = %d, want 56; payload=%s", got, p)
				}
				if got := ojson.Get(p, "usageMetadata.totalTokenCount").Int(); got != 94 {
					t.Errorf("trailing usageMetadata.totalTokenCount = %d, want 94; payload=%s", got, p)
				}
				if got := ojson.Get(p, "modelVersion").String(); got != "gemini-2.5-pro" {
					t.Errorf("trailing modelVersion = %q, want gemini-2.5-pro; payload=%s", got, p)
				}
				if got := ojson.Get(p, "responseId").String(); got != "resp_example" {
					t.Errorf("trailing responseId = %q, want resp_example; payload=%s", got, p)
				}
			}
		}
		if !sawIntermediate || !sawFinish || !sawFinalUsage {
			t.Fatalf("missing expected Gemini frames (intermediate=%v finish=%v finalUsage=%v): %v", sawIntermediate, sawFinish, sawFinalUsage, payloads)
		}
	})

	t.Run("gemini_to_claude_sse_populates_message_delta_usage", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, upstreamSSE)
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:         t.Name(),
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}
		result, errExecute := NewGeminiExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"model":"gemini-2.5-pro","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         true,
		})
		if errExecute != nil {
			t.Fatalf("ExecuteStream() error = %v", errExecute)
		}

		var messageDeltas []string
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
			for _, line := range strings.Split(string(chunk.Payload), "\n") {
				trimmed := strings.TrimSpace(line)
				if !strings.HasPrefix(trimmed, "data:") {
					continue
				}
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if ojson.Get(data, "type").String() == "message_delta" {
					messageDeltas = append(messageDeltas, data)
				}
			}
		}

		if len(messageDeltas) != 1 {
			t.Fatalf("Claude message_delta count = %d, want 1; deltas=%v", len(messageDeltas), messageDeltas)
		}
		delta := messageDeltas[0]
		if got := ojson.Get(delta, "delta.stop_reason").String(); got != "end_turn" {
			t.Errorf("Claude message_delta stop_reason = %q, want end_turn; payload=%s", got, delta)
		}
		if got := ojson.Get(delta, "usage.input_tokens").Int(); got != 36 {
			t.Errorf("Claude message_delta usage.input_tokens = %d, want 36; payload=%s", got, delta)
		}
		if got := ojson.Get(delta, "usage.output_tokens").Int(); got != 58 {
			t.Errorf("Claude message_delta usage.output_tokens = %d, want 58; payload=%s", got, delta)
		}
	})

	t.Run("gemini_to_gemini_non_sse_alt_skips_trailing_usageMetadata", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, upstreamSSE)
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:         t.Name(),
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}
		result, errExecute := NewGeminiExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         true,
			Alt:            "json",
		})
		if errExecute != nil {
			t.Fatalf("ExecuteStream() error = %v", errExecute)
		}

		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
			raw := strings.TrimSpace(string(chunk.Payload))
			if raw != "" && !ojson.Get(raw, "candidates").Exists() && ojson.Get(raw, "usageMetadata").IsObject() {
				t.Fatalf("non-SSE alt=json stream unexpectedly appended trailing usageMetadata chunk: %s", raw)
			}
		}
	})

	t.Run("vertex_api_key_stream_restores_usage_and_respects_non_sse_alt", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, upstreamSSE)
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:         t.Name(),
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}
		result, errExecute := NewGeminiVertexExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         true,
		})
		if errExecute != nil {
			t.Fatalf("ExecuteStream() error = %v", errExecute)
		}
		var sawFinalUsage bool
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
			raw := strings.TrimSpace(string(chunk.Payload))
			if !ojson.Get(raw, "candidates").Exists() && ojson.Get(raw, "usageMetadata.totalTokenCount").Int() == 94 {
				sawFinalUsage = true
			}
		}
		if !sawFinalUsage {
			t.Fatalf("Vertex gemini->gemini SSE stream did not emit trailing usageMetadata chunk")
		}

		nonSSEResult, errNonSSE := NewGeminiVertexExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         true,
			Alt:            "json",
		})
		if errNonSSE != nil {
			t.Fatalf("ExecuteStream(alt=json) error = %v", errNonSSE)
		}
		for chunk := range nonSSEResult.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected non-SSE stream error: %v", chunk.Err)
			}
			raw := strings.TrimSpace(string(chunk.Payload))
			if raw != "" && !ojson.Get(raw, "candidates").Exists() && ojson.Get(raw, "usageMetadata").IsObject() {
				t.Fatalf("Vertex non-SSE alt=json stream unexpectedly appended trailing usageMetadata chunk: %s", raw)
			}
		}
	})
}

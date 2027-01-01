package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	geminiTailPartialChunk  = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]}}]}`
	geminiTailFinishedChunk = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}`
)

func runGeminiTailStream(t *testing.T, requested sdktranslator.Format, chunks ...pluginapi.ExecutorStreamChunk) (string, []error) {
	t.Helper()
	record := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-plugin-gemini-tail"})
	host := newHostWithRecords(record)
	streamChunks := make(chan pluginapi.ExecutorStreamChunk, len(chunks))
	for _, chunk := range chunks {
		streamChunks <- chunk
	}
	close(streamChunks)
	exec := &fakeExecutor{
		identifier: "plugin-provider-gemini-tail",
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			return pluginapi.ExecutorStreamResponse{Chunks: streamChunks}, nil
		},
	}
	adapter := newExecutorAdapterForRecordForTest(host, record, exec,
		[]sdktranslator.Format{sdktranslator.FormatGemini},
		[]sdktranslator.Format{sdktranslator.FormatGemini},
	)
	adapter.provider = "plugin-provider-gemini-tail"
	auth := &coreauth.Auth{ID: "auth-gemini-tail-1", Provider: "plugin-provider-gemini-tail"}
	req := coreexecutor.Request{Model: "test-model", Payload: []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)}
	if requested == sdktranslator.FormatOpenAIResponse {
		req.Payload = []byte(`{"model":"test-model","stream":true,"input":"hi"}`)
	}
	opts := coreexecutor.Options{SourceFormat: requested, ResponseFormat: requested, Stream: true}
	streamRes, err := adapter.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream returned unexpected error: %v", err)
	}
	var body strings.Builder
	var errs []error
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			errs = append(errs, chunk.Err)
		}
		body.Write(chunk.Payload)
	}
	return body.String(), errs
}

func TestExecutorAdapterExecuteStreamGeminiTailCompletes(t *testing.T) {
	finished := pluginapi.ExecutorStreamChunk{Payload: []byte(geminiTailFinishedChunk)}
	for name, tc := range map[string]struct {
		requested sdktranslator.Format
		terminal  string
		chunks    []pluginapi.ExecutorStreamChunk
	}{
		"claude":    {sdktranslator.FormatClaude, `{"type":"message_stop"}`, []pluginapi.ExecutorStreamChunk{finished}},
		"responses": {sdktranslator.FormatOpenAIResponse, `"type":"response.completed"`, []pluginapi.ExecutorStreamChunk{finished}},
		"openai":    {sdktranslator.FormatOpenAI, `"finish_reason":"stop"`, []pluginapi.ExecutorStreamChunk{finished}},
		// A plugin that sends its own marker must not terminate the stream twice.
		"claude with bare plugin DONE":   {sdktranslator.FormatClaude, `{"type":"message_stop"}`, []pluginapi.ExecutorStreamChunk{finished, {Payload: []byte("[DONE]")}}},
		"claude with framed plugin DONE": {sdktranslator.FormatClaude, `{"type":"message_stop"}`, []pluginapi.ExecutorStreamChunk{finished, {Payload: []byte("data: [DONE]\n\n")}}},
	} {
		t.Run(name, func(t *testing.T) {
			body, errs := runGeminiTailStream(t, tc.requested, tc.chunks...)
			if len(errs) != 0 {
				t.Fatalf("unexpected stream errors: %v", errs)
			}
			if !strings.Contains(body, "OK") || strings.Count(body, tc.terminal) != 1 {
				t.Fatalf("stream must carry the text and exactly one %s: %q", tc.terminal, body)
			}
		})
	}
}

// A stream that closes before any finish signal is truncated and must not be
// presented to the client as a successful completion.
func TestExecutorAdapterExecuteStreamGeminiTailReportsTruncation(t *testing.T) {
	for requested, terminal := range map[sdktranslator.Format]string{
		sdktranslator.FormatClaude:         "message_stop",
		sdktranslator.FormatOpenAIResponse: "response.completed",
		sdktranslator.FormatOpenAI:         `"finish_reason":"stop"`,
	} {
		t.Run(requested.String(), func(t *testing.T) {
			usageCapture := newTestUsageCapturePlugin("plugin-provider-gemini-tail")
			registerTestUsagePlugin(t, t.Name(), usageCapture)
			body, errs := runGeminiTailStream(t, requested, pluginapi.ExecutorStreamChunk{Payload: []byte(geminiTailPartialChunk)})
			if record := usageCapture.waitRecord(t, 5*time.Second); !record.Failed {
				t.Fatal("truncated stream must be recorded as failed usage")
			}
			if strings.Contains(body, terminal) {
				t.Fatalf("truncated stream must not contain %s: %q", terminal, body)
			}
			if len(errs) != 1 {
				t.Fatalf("errors = %v, want exactly one truncation error", errs)
			}
			var truncated coreexecutor.StreamTruncatedError
			if !errors.As(errs[0], &truncated) || !truncated.IsStreamTruncated() {
				t.Fatalf("error = %T (%v), want StreamTruncatedError", errs[0], errs[0])
			}
			var status interface{ StatusCode() int }
			if !errors.As(errs[0], &status) || status.StatusCode() != http.StatusBadGateway {
				t.Fatalf("error = %v, want status 502", errs[0])
			}
		})
	}
}

func TestExecutorAdapterExecuteStreamGeminiTailSkippedAfterError(t *testing.T) {
	errUpstream := errors.New("upstream reset")
	for name, payload := range map[string]string{"partial": geminiTailPartialChunk, "finished": geminiTailFinishedChunk} {
		t.Run(name, func(t *testing.T) {
			body, errs := runGeminiTailStream(t, sdktranslator.FormatClaude,
				pluginapi.ExecutorStreamChunk{Payload: []byte(payload)},
				pluginapi.ExecutorStreamChunk{Err: errUpstream},
			)
			if strings.Contains(body, "message_stop") {
				t.Fatalf("failed stream must not contain message_stop: %q", body)
			}
			if len(errs) != 1 || !errors.Is(errs[0], errUpstream) {
				t.Fatalf("errors = %v, want only %v", errs, errUpstream)
			}
		})
	}
}

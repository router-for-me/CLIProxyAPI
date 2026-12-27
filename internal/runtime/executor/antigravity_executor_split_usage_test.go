package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type antigravityUsageCapture struct {
	authID  string
	records chan usage.Record
}

func (c *antigravityUsageCapture) HandleUsage(_ context.Context, record usage.Record) {
	if c == nil || record.Provider != antigravityAuthType || record.AuthID != c.authID {
		return
	}
	select {
	case c.records <- record:
	default:
	}
}

type antigravityUsageNoop struct{}

func (antigravityUsageNoop) HandleUsage(context.Context, usage.Record) {}

// antigravitySplitTerminalSSE reproduces the only upstream shape that makes
// FilterSSEUsageMetadata forward real usageMetadata on a chunk without
// finishReason: a chunk carrying finishReason but no usage, whose traceId is
// then matched by a usage-only tail chunk. The tail chunk is terminal, so the
// stream must end with exactly one finish_reason that carries the usage.
const antigravitySplitTerminalSSE = `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"first"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.7-flash","responseId":"resp-split"},"traceId":"trace-split"}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":22,"totalTokenCount":33},"modelVersion":"gemini-3.7-flash","responseId":"resp-split"},"traceId":"trace-split"}

`

// TestAntigravityStreamFinalizesSplitTerminalUsageOnce covers a terminal
// finishReason and its usage arriving in separate chunks: the stream must carry
// exactly one finish_reason, on the last chunk, together with the token counts.
func TestAntigravityStreamFinalizesSplitTerminalUsageOnce(t *testing.T) {
	cases := []struct {
		name           string
		sse            string
		wantPrompt     int64
		wantCompletion int64
		wantTotal      int64
		wantReasoning  int64
		wantCached     int64
	}{
		{
			name:           "camelCase_split_terminal_usage",
			sse:            antigravitySplitTerminalSSE,
			wantPrompt:     11,
			wantCompletion: 22,
			wantTotal:      33,
		},
		{
			name: "null_usage_chunk_between_stop_and_real_usage",
			sse: `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"first"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.7-flash","responseId":"resp-null-split"},"traceId":"trace-null-split"}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":null,"modelVersion":"gemini-3.7-flash","responseId":"resp-null-split"},"traceId":"trace-null-split"}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":22,"totalTokenCount":33},"modelVersion":"gemini-3.7-flash","responseId":"resp-null-split"},"traceId":"trace-null-split"}

`,
			wantPrompt:     11,
			wantCompletion: 22,
			wantTotal:      33,
		},
		{
			name: "snake_case_trace_id_and_usage_metadata",
			sse: `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"first"}]},"finish_reason":"STOP"}],"usage_metadata":null,"modelVersion":"gemini-3.7-flash","responseId":"resp-snake-split"},"trace_id":"trace-snake-split"}

data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usage_metadata":{"prompt_token_count":11,"candidates_token_count":22,"thoughts_token_count":4,"cached_content_token_count":3,"total_token_count":37},"modelVersion":"gemini-3.7-flash","responseId":"resp-snake-split"},"trace_id":"trace-snake-split"}

`,
			wantPrompt:     11,
			wantCompletion: 26,
			wantTotal:      37,
			wantReasoning:  4,
			wantCached:     3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.sse)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}))
			defer server.Close()

			executor := NewAntigravityExecutor(&config.Config{
				Antigravity:  config.AntigravityConfig{},
				RequestRetry: 1,
			})
			result, errExecute := executor.ExecuteStream(context.Background(), &cliproxyauth.Auth{
				Metadata: map[string]any{
					"access_token": "token-123",
					"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-1",
				},
				Attributes: map[string]string{"base_url": server.URL},
			}, cliproxyexecutor.Request{
				Model:   "gemini-3.7-flash",
				Payload: []byte(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hello"}],"stream":true}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAI,
				ResponseFormat: sdktranslator.FormatOpenAI,
				Stream:         true,
			})
			if errExecute != nil {
				t.Fatalf("ExecuteStream() error = %v", errExecute)
			}

			var (
				chunks      [][]byte
				finishIndex = -1
			)
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("unexpected stream error: %v", chunk.Err)
				}
				if reason := ojson.GetBytes(chunk.Payload, "choices.0.finish_reason").String(); reason != "" {
					if finishIndex >= 0 {
						t.Fatalf("more than one terminal chunk: %s", chunk.Payload)
					}
					if reason != "stop" {
						t.Fatalf("finish_reason = %q, want stop", reason)
					}
					finishIndex = len(chunks)
				}
				chunks = append(chunks, chunk.Payload)
			}

			if finishIndex < 0 {
				t.Fatal("expected a terminal chunk")
			}
			if finishIndex != len(chunks)-1 {
				t.Fatalf("terminal chunk at index %d of %d chunks, want the last one", finishIndex, len(chunks))
			}
			terminal := chunks[finishIndex]
			if got := ojson.GetBytes(terminal, "usage.total_tokens").Int(); got != tc.wantTotal {
				t.Fatalf("terminal total_tokens = %d, want %d; terminal=%s", got, tc.wantTotal, terminal)
			}
			if got := ojson.GetBytes(terminal, "usage.prompt_tokens").Int(); got != tc.wantPrompt {
				t.Fatalf("terminal prompt_tokens = %d, want %d; terminal=%s", got, tc.wantPrompt, terminal)
			}
			if got := ojson.GetBytes(terminal, "usage.completion_tokens").Int(); got != tc.wantCompletion {
				t.Fatalf("terminal completion_tokens = %d, want %d; terminal=%s", got, tc.wantCompletion, terminal)
			}
			if tc.wantReasoning > 0 {
				if got := ojson.GetBytes(terminal, "usage.completion_tokens_details.reasoning_tokens").Int(); got != tc.wantReasoning {
					t.Fatalf("terminal reasoning_tokens = %d, want %d; terminal=%s", got, tc.wantReasoning, terminal)
				}
			}
			if tc.wantCached > 0 {
				if got := ojson.GetBytes(terminal, "usage.prompt_tokens_details.cached_tokens").Int(); got != tc.wantCached {
					t.Fatalf("terminal cached_tokens = %d, want %d; terminal=%s", got, tc.wantCached, terminal)
				}
			}
		})
	}
}

// TestAntigravityStreamReportsSplitTerminalUsage checks that a usage-only tail
// is recorded. EnsurePublished must not emit an empty detail first.
func TestAntigravityStreamReportsSplitTerminalUsage(t *testing.T) {
	const authID = "antigravity-split-usage"
	capture := &antigravityUsageCapture{authID: authID, records: make(chan usage.Record, 4)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), antigravityUsageNoop{})
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, antigravitySplitTerminalSSE)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	result, errExecute := executor.ExecuteStream(context.Background(), &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: []byte(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hello"}],"stream":true}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error: %v", chunk.Err)
		}
	}

	select {
	case record := <-capture.records:
		if record.Failed {
			t.Fatal("usage record marked failed")
		}
		if record.Detail.InputTokens != 11 || record.Detail.OutputTokens != 22 || record.Detail.TotalTokens != 33 {
			t.Fatalf("reported usage = %+v, want input 11 output 22 total 33", record.Detail)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the usage record")
	}
}

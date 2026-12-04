package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func runAntigravityStreamDisconnectCase(t *testing.T, ssePayload string, marker string) usage.Record {
	t.Helper()

	authID := t.Name()
	capture := &antigravityUsageCapture{authID: authID, records: make(chan usage.Record, 4)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), antigravityUsageNoop{})
	})

	upstreamClosed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+ssePayload+"\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-upstreamClosed:
		}
	}))
	defer func() {
		close(upstreamClosed)
		server.Close()
	}()

	deliveryCtx, finishDelivery := usage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithTimeout(deliveryCtx, 5*time.Second)
	defer cancel()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}

	result, errExecute := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}

	delivered := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error before disconnect: %v", chunk.Err)
		}
		if bytes.Contains(chunk.Payload, []byte(marker)) {
			delivered = true
			finishDelivery(context.Canceled)
			cancel()
			break
		}
	}
	if !delivered {
		t.Fatalf("expected chunk containing %q before cancellation", marker)
	}

	select {
	case record := <-capture.records:
		return record
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for usage record")
		return usage.Record{}
	}
}

func TestAntigravityStreamIssue8756_TerminalChunkDetection(t *testing.T) {
	tests := []struct {
		name         string
		ssePayload   string
		marker       string
		wantTerminal bool
	}{
		{
			name:         "response_snake_case_finish_reason_stop_is_terminal",
			ssePayload:   `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done-snake-resp"}]},"finish_reason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
			marker:       "done-snake-resp",
			wantTerminal: true,
		},
		{
			name:         "top_level_snake_case_finish_reason_stop_is_terminal",
			ssePayload:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"done-snake-top"}]},"finish_reason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			marker:       "done-snake-top",
			wantTerminal: true,
		},
		{
			name:         "finish_reason_unspecified_camel_is_non_terminal",
			ssePayload:   `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"mid-unspecified-camel"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
			marker:       "mid-unspecified-camel",
			wantTerminal: false,
		},
		{
			name:         "finish_reason_unspecified_snake_is_non_terminal",
			ssePayload:   `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"mid-unspecified-snake"}]},"finish_reason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
			marker:       "mid-unspecified-snake",
			wantTerminal: false,
		},
		{
			name:         "finish_reason_zero_string_is_non_terminal",
			ssePayload:   `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"mid-zero-str"}]},"finishReason":"0"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
			marker:       "mid-zero-str",
			wantTerminal: false,
		},
		{
			name:         "finish_reason_zero_number_is_non_terminal",
			ssePayload:   `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"mid-zero-num"}]},"finishReason":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
			marker:       "mid-zero-num",
			wantTerminal: false,
		},
		{
			name:         "multi_candidate_index_1_camel_stop_is_terminal",
			ssePayload:   `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"cand0"}]}},{"content":{"role":"model","parts":[{"text":"cand1-camel"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
			marker:       "cand1-camel",
			wantTerminal: true,
		},
		{
			name:         "multi_candidate_index_0_unspecified_index_1_stop_is_terminal",
			ssePayload:   `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"cand0"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"},{"content":{"role":"model","parts":[{"text":"cand1-after-unspec"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`,
			marker:       "cand1-after-unspec",
			wantTerminal: true,
		},
		{
			name:         "multi_candidate_index_1_snake_stop_is_terminal",
			ssePayload:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"cand0"}]}},{"content":{"role":"model","parts":[{"text":"cand1-snake"}]},"finish_reason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			marker:       "cand1-snake",
			wantTerminal: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			record := runAntigravityStreamDisconnectCase(t, tc.ssePayload, tc.marker)
			gotTerminal := !record.Failed
			if gotTerminal != tc.wantTerminal {
				t.Fatalf("terminalDelivered=%t (record.Failed=%t, status=%d, body=%q), want terminalDelivered=%t",
					gotTerminal, record.Failed, record.Fail.StatusCode, record.Fail.Body, tc.wantTerminal)
			}
		})
	}
}

func TestAntigravityStreamIssue8756_ReplayTerminalChecks(t *testing.T) {
	tests := []struct {
		name         string
		payload      string
		wantTerminal bool
	}{
		{
			name:         "snake_case_stop",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finish_reason":"STOP"}]}}`,
			wantTerminal: true,
		},
		{
			name:         "candidate_1_stop",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"c0"}]}},{"content":{"parts":[{"text":"c1"}]},"finishReason":"STOP"}]}}`,
			wantTerminal: true,
		},
		{
			name:         "unspecified_non_terminal",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"mid"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
			wantTerminal: false,
		},
		{
			name:         "zero_string_non_terminal",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"mid"}]},"finishReason":"0"}]}}`,
			wantTerminal: false,
		},
		{
			name:         "zero_number_non_terminal",
			payload:      `{"response":{"candidates":[{"content":{"parts":[{"text":"mid"}]},"finish_reason":0}]}}`,
			wantTerminal: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			acc := newAntigravityReasoningReplayAccumulator(antigravityReasoningReplayScope{modelName: "gemini-3-flash", sessionKey: "scope-8756"}, nil)
			acc.ObserveSSELine([]byte("data: " + tc.payload))
			if acc.terminal != tc.wantTerminal {
				t.Fatalf("replayAccumulator.terminal = %t, want %t", acc.terminal, tc.wantTerminal)
			}
			gotCommit := antigravityStreamChunksHaveTerminalCommitEvent([][]byte{[]byte("data: " + tc.payload + "\n\n")})
			if gotCommit != tc.wantTerminal {
				t.Fatalf("antigravityStreamChunksHaveTerminalCommitEvent = %t, want %t", gotCommit, tc.wantTerminal)
			}
		})
	}
}

func TestAntigravityStreamIssue8756_OpenAIIntermediateUnspecifiedWithUsageIsNonTerminal(t *testing.T) {
	tests := []struct {
		name          string
		finishReason  string
		preserveUsage bool
	}{
		{name: "unspecified_default_filter", finishReason: "FINISH_REASON_UNSPECIFIED", preserveUsage: false},
		{name: "zero_string_default_filter", finishReason: "0", preserveUsage: false},
		{name: "unspecified_preserve_usage", finishReason: "FINISH_REASON_UNSPECIFIED", preserveUsage: true},
		{name: "zero_string_preserve_usage", finishReason: "0", preserveUsage: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			authID := t.Name()
			capture := &antigravityUsageCapture{authID: authID, records: make(chan usage.Record, 4)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() {
				usage.RegisterNamedPlugin(t.Name(), antigravityUsageNoop{})
			})

			ssePayload := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial-openai"}]},"finishReason":"` + tc.finishReason + `"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-3.8-flash","responseId":"resp-8756-p1"}}`
			followUpPayload := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"follow-up-openai"}]}}],"modelVersion":"gemini-3.8-flash","responseId":"resp-8756-p1"}}`
			upstreamClosed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+ssePayload+"\n\n")
				_, _ = io.WriteString(w, "data: "+followUpPayload+"\n\n")
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-upstreamClosed:
				}
			}))
			defer func() {
				close(upstreamClosed)
				server.Close()
			}()

			deliveryCtx, finishDelivery := usage.WithStreamDelivery(context.Background())
			ctx, cancel := context.WithTimeout(deliveryCtx, 5*time.Second)
			defer cancel()

			executor := NewAntigravityExecutor(&config.Config{
				Antigravity:  config.AntigravityConfig{PreserveStreamUsageMetadata: tc.preserveUsage},
				RequestRetry: 1,
			})
			auth := &cliproxyauth.Auth{
				ID: authID,
				Metadata: map[string]any{
					"access_token": "token-123",
					"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-1",
				},
				Attributes: map[string]string{"base_url": server.URL},
			}

			result, errExecute := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-3.8-flash-high",
				Payload: []byte(`{"model":"gemini-3.8-flash-high","messages":[{"role":"user","content":"hello"}],"stream":true}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAI,
				ResponseFormat: sdktranslator.FormatOpenAI,
				Stream:         true,
			})
			if errExecute != nil {
				t.Fatalf("ExecuteStream() error = %v", errExecute)
			}

			delivered := false
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("unexpected stream error before disconnect: %v", chunk.Err)
				}
				if bytes.Contains(chunk.Payload, []byte(`"finish_reason":"stop"`)) || bytes.Contains(chunk.Payload, []byte(`"finish_reason": "stop"`)) {
					t.Fatalf("intermediate %s chunk prematurely emitted OpenAI finish_reason stop: %s", tc.finishReason, chunk.Payload)
				}
				if bytes.Contains(chunk.Payload, []byte("follow-up-openai")) {
					delivered = true
					finishDelivery(context.Canceled)
					cancel()
					break
				}
			}
			if !delivered {
				t.Fatal("expected partial OpenAI delta chunk before cancellation")
			}

			select {
			case record := <-capture.records:
				if !record.Failed {
					t.Fatalf("intermediate OpenAI chunk with %s was wrongly treated as terminalDelivered (record.Failed=false)", tc.finishReason)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for usage record")
			}
		})
	}
}

func TestAntigravityStreamIssue8756_OpenAIEmptyDownstreamTerminalFrameNotMarkedDelivered(t *testing.T) {
	authID := t.Name()
	capture := &antigravityUsageCapture{authID: authID, records: make(chan usage.Record, 4)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), antigravityUsageNoop{})
	})

	upstreamClosed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"first-delta"}]}}],"modelVersion":"gemini-3.8-flash","responseId":"resp-8756-p2"}}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"finish_reason":"STOP"}]}}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"after-empty-finish"}]}}]}}`+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-upstreamClosed:
		}
	}))
	defer func() {
		close(upstreamClosed)
		server.Close()
	}()

	deliveryCtx, finishDelivery := usage.WithStreamDelivery(context.Background())
	ctx, cancel := context.WithTimeout(deliveryCtx, 5*time.Second)
	defer cancel()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		ID: authID,
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}

	result, errExecute := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-3.8-flash-high",
		Payload: []byte(`{"model":"gemini-3.8-flash-high","messages":[{"role":"user","content":"hello"}],"stream":true}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}

	sawPostFinishDelta := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error before disconnect: %v", chunk.Err)
		}
		if bytes.Contains(chunk.Payload, []byte("after-empty-finish")) {
			sawPostFinishDelta = true
			finishDelivery(context.Canceled)
			cancel()
			break
		}
	}
	if !sawPostFinishDelta {
		t.Fatal("expected delta chunk after empty finish_reason frame")
	}

	select {
	case record := <-capture.records:
		if !record.Failed {
			t.Fatal("stream with no downstream terminal chunk emitted was wrongly marked terminalDelivered (record.Failed=false)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for usage record")
	}
}

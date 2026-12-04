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
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityStreamIssue8762_SnakeGroundingAndUsageMetadataReachTranslator(t *testing.T) {
	tests := []struct {
		name           string
		ssePayload     string
		wantErr        bool
		wantStopChunks int
	}{
		{
			name:           "snake_case grounding_metadata grounding_chunks succeeds and synthesizes STOP",
			ssePayload:     `{"response":{"candidates":[{"grounding_metadata":{"grounding_chunks":[{"web":{"title":"source"}}]}}]}}`,
			wantErr:        false,
			wantStopChunks: 1,
		},
		{
			name:           "snake_case usage_metadata candidates_token_count succeeds and synthesizes STOP",
			ssePayload:     `{"response":{"usage_metadata":{"candidates_token_count":1}}}`,
			wantErr:        false,
			wantStopChunks: 1,
		},
		{
			name:       "snake_case usage_metadata prompt tokens only still fails as zero output",
			ssePayload: `{"response":{"usage_metadata":{"prompt_token_count":120,"candidates_token_count":0,"thoughts_token_count":0}}}`,
			wantErr:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+tc.ssePayload+"\n\n")
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			exec := NewAntigravityExecutor(&config.Config{
				Antigravity:  config.AntigravityConfig{},
				RequestRetry: 1,
			})
			auth := &cliproxyauth.Auth{
				ID: t.Name(),
				Metadata: map[string]any{
					"access_token": "token-123",
					"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-1",
				},
				Attributes: map[string]string{"base_url": server.URL},
			}

			result, errExecute := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-3-flash",
				Payload: []byte(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatGemini,
				Stream:         true,
			})
			if errExecute != nil {
				t.Fatalf("ExecuteStream() error = %v", errExecute)
			}

			var streamErr error
			stopChunks := 0
			totalPayloads := 0
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					streamErr = chunk.Err
					continue
				}
				if len(chunk.Payload) == 0 {
					continue
				}
				totalPayloads++
				if ojson.GetBytesNoCopy(chunk.Payload, "candidates.0.finishReason").String() == "STOP" {
					stopChunks++
				}
			}

			if tc.wantErr {
				if streamErr == nil {
					t.Fatalf("expected zero-output stream error, got nil (payloads=%d)", totalPayloads)
				}
				if totalPayloads != 0 {
					t.Fatalf("expected 0 payloads on zero-output failure, got %d", totalPayloads)
				}
				return
			}
			if streamErr != nil {
				t.Fatalf("unexpected stream error: %v", streamErr)
			}
			if stopChunks != tc.wantStopChunks {
				t.Fatalf("STOP terminal chunks = %d, want %d (total payloads=%d)", stopChunks, tc.wantStopChunks, totalPayloads)
			}
		})
	}
}

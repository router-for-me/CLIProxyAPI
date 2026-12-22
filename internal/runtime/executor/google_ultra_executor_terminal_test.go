package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// TestGoogleUltraExecutor_TerminalEventsAreNotStreamTruncated guards the
// Interactions terminal-event handling of the Google Ultra executor.
//
// interaction.failed/interaction.cancelled and the SSE terminator data: [DONE]
// all end a stream legitimately. Before the fix the executor only recognized
// interaction.completed/interaction.complete, so it appended a synthetic
// 502 "Google Interactions stream ended before a terminal event"
// (statusErr.streamTruncated = true) after already forwarding upstream output.
// That marker makes the usage layer record stream_truncated and makes the
// conductor treat the attempt as accepted-but-not-replayable, so a real
// upstream failure (quota exhausted, safety block) is misreported as a
// truncated stream and the credential is never rotated.
//
// The failure shapes mirror the Interactions translators' fixtures:
// interaction.error.{message,code} is the canonical path, a bare
// interaction.failed carries no cause at all, and a top-level error object is
// also accepted.
func TestGoogleUltraExecutor_TerminalEventsAreNotStreamTruncated(t *testing.T) {
	streamTail := func(t *testing.T, tail string) (string, error) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`data: {"event_type":"step.delta","delta":{"type":"text","text":"partial"}}` + "\n\n"))
			_, _ = w.Write([]byte(tail))
		}))
		t.Cleanup(srv.Close)

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		auth := &cliproxyauth.Auth{
			ID:         "gu-terminal",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-1"},
		}
		res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: []byte(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		if err != nil {
			t.Fatalf("ExecuteStream open failed: %v", err)
		}
		var out strings.Builder
		var streamErr error
		for ch := range res.Chunks {
			if ch.Err != nil {
				streamErr = ch.Err
				continue
			}
			out.Write(ch.Payload)
		}
		return out.String(), streamErr
	}

	cases := []struct {
		name      string
		tail      string
		wantCode  int
		wantInErr []string
		wantNoErr bool
		wantOut   []string
	}{
		{
			// Canonical shape from the Interactions translators' fixtures.
			name:      "nested_interaction_error_429",
			tail:      `data: {"event_type":"interaction.failed","interaction":{"error":{"message":"rate limit exceeded","code":"429"}}}`,
			wantCode:  http.StatusTooManyRequests,
			wantInErr: []string{"rate limit exceeded", "429"},
		},
		{
			name:      "nested_interaction_error_503",
			tail:      `data: {"event_type":"interaction.failed","interaction":{"error":{"message":"service unavailable","code":"503"}}}`,
			wantCode:  http.StatusServiceUnavailable,
			wantInErr: []string{"service unavailable", "503"},
		},
		{
			name:      "bare_interaction_failed",
			tail:      `data: {"event_type":"interaction.failed"}`,
			wantCode:  http.StatusBadGateway,
			wantInErr: []string{"failed"},
		},
		{
			name:      "interaction_cancelled_status_only",
			tail:      `data: {"event_type":"interaction.cancelled","interaction":{"status":"cancelled"}}`,
			wantCode:  http.StatusBadGateway,
			wantInErr: []string{"cancelled"},
		},
		{
			name:      "top_level_error_with_status",
			tail:      `data: {"event_type":"interaction.failed","interaction":{"id":"int_failed","status":"failed"},"error":{"code":"RESOURCE_EXHAUSTED","message":"quota exhausted"}}`,
			wantCode:  http.StatusTooManyRequests,
			wantInErr: []string{"quota exhausted", "RESOURCE_EXHAUSTED"},
		},
		{
			name:      "done_frame_is_terminal",
			tail:      "data: [DONE]",
			wantNoErr: true,
		},
		{
			name:      "error_event_numeric_code_429",
			tail:      `data: {"event_type":"error","error":{"code":"429","message":"rate limit exceeded"}}`,
			wantCode:  http.StatusTooManyRequests,
			wantInErr: []string{"rate limit exceeded", "429"},
		},
		{
			name:      "interaction_incomplete_translated_stream",
			tail:      `data: {"event_type":"interaction.incomplete","interaction":{"id":"int_incomplete","status":"incomplete"}}`,
			wantNoErr: true,
			wantOut:   []string{`"finish_reason":"length"`},
		},
		{
			name:      "interaction_done_translated_stream",
			tail:      `data: {"event_type":"interaction.done","interaction":{"id":"int_done","status":"completed"}}`,
			wantNoErr: true,
			wantOut:   []string{`"finish_reason":"stop"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, gotErr := streamTail(t, tc.tail+"\n\n")
			if tc.wantNoErr {
				if gotErr != nil {
					t.Fatalf("%s must end the stream without an error, got %v", tc.name, gotErr)
				}
				for _, want := range tc.wantOut {
					if !strings.Contains(out, want) {
						t.Fatalf("%s translated stream %q does not contain %q", tc.name, out, want)
					}
				}
				return
			}
			if gotErr == nil {
				t.Fatalf("%s must surface the upstream failure, got no stream error", tc.name)
			}
			var truncErr cliproxyexecutor.StreamTruncatedError
			if errors.As(gotErr, &truncErr) && truncErr.IsStreamTruncated() {
				t.Fatalf("%s reported as a stream truncation: %v", tc.name, gotErr)
			}
			if strings.Contains(gotErr.Error(), "terminal event") {
				t.Fatalf("%s hit the missing-terminal fallback: %v", tc.name, gotErr)
			}
			if got := statusCodeFromTestErr(gotErr); got != tc.wantCode {
				t.Fatalf("%s status = %d, want %d (err=%v)", tc.name, got, tc.wantCode, gotErr)
			}
			msg := strings.ToLower(gotErr.Error())
			for _, want := range tc.wantInErr {
				if !strings.Contains(msg, strings.ToLower(want)) {
					t.Fatalf("%s error %q does not carry %q", tc.name, gotErr.Error(), want)
				}
			}
			if strings.Contains(msg, "completed with status") {
				t.Fatalf("%s failure path uses the success wording: %v", tc.name, gotErr)
			}
		})
	}

	// The non-stream path classifies the same SSE payloads, so both paths must agree.
	nonStreamCases := []struct {
		name      string
		sse       string
		wantCode  int
		wantInErr []string
	}{
		{
			name:      "nested_interaction_error_429",
			sse:       `data: {"event_type":"interaction.failed","interaction":{"error":{"message":"rate limit exceeded","code":"429"}}}` + "\n\n",
			wantCode:  http.StatusTooManyRequests,
			wantInErr: []string{"rate limit exceeded", "429"},
		},
		{
			name:      "bare_interaction_failed",
			sse:       `data: {"event_type":"interaction.failed"}` + "\n\n",
			wantCode:  http.StatusBadGateway,
			wantInErr: []string{"failed"},
		},
	}
	for _, tc := range nonStreamCases {
		t.Run("non_stream_"+tc.name, func(t *testing.T) {
			_, gotErr := extractGoogleUltraFinalInteractionFromSSE([]byte(tc.sse))
			if gotErr == nil {
				t.Fatalf("%s must surface the upstream failure, got no error", tc.name)
			}
			if got := statusCodeFromTestErr(gotErr); got != tc.wantCode {
				t.Fatalf("%s status = %d, want %d (err=%v)", tc.name, got, tc.wantCode, gotErr)
			}
			msg := strings.ToLower(gotErr.Error())
			for _, want := range tc.wantInErr {
				if !strings.Contains(msg, strings.ToLower(want)) {
					t.Fatalf("%s error %q does not carry %q", tc.name, gotErr.Error(), want)
				}
			}
		})
	}
}

func TestGoogleUltraExecutor_NonStreamTerminalPayloadExtraction(t *testing.T) {
	cases := []struct {
		name       string
		sse        string
		wantID     string
		wantStatus string
	}{
		{
			name:       "interaction_incomplete_with_payload",
			sse:        `data: {"event_type":"interaction.incomplete","interaction":{"id":"int_incomplete","status":"incomplete","model":"gemini-4-hydrogen"}}` + "\n\n",
			wantID:     "int_incomplete",
			wantStatus: "incomplete",
		},
		{
			name:       "interaction_done_with_payload",
			sse:        `data: {"event_type":"interaction.done","interaction":{"id":"int_done","status":"completed","model":"gemini-4-hydrogen"}}` + "\n\n",
			wantID:     "int_done",
			wantStatus: "completed",
		},
		{
			name:       "interaction_incomplete_without_nested_interaction",
			sse:        `data: {"event_type":"interaction.incomplete"}` + "\n\n",
			wantStatus: "incomplete",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := extractGoogleUltraFinalInteractionFromSSE([]byte(tc.sse))
			if err != nil {
				t.Fatalf("%s extraction failed: %v", tc.name, err)
			}
			if tc.wantID != "" {
				if got := ojson.GetBytesNoCopy(payload, "id").String(); got != tc.wantID {
					t.Fatalf("%s extracted id = %q, want %q (payload=%s)", tc.name, got, tc.wantID, string(payload))
				}
			}
			if got := ojson.GetBytesNoCopy(payload, "status").String(); got != tc.wantStatus {
				t.Fatalf("%s extracted status = %q, want %q (payload=%s)", tc.name, got, tc.wantStatus, string(payload))
			}
		})
	}
}

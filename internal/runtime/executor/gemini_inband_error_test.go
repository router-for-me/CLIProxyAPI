package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// geminiInBandErrorFrame is the frame aistudio2api-style upstreams write after
// committing HTTP 200 for the keep-alive window and then failing the generation.
const geminiInBandErrorFrame = `{"error":{"code":503,"message":"This model is currently experiencing high demand.","status":"UNAVAILABLE"}}`

type geminiInBandStreamFormat struct {
	name    string
	format  sdktranslator.Format
	payload string
}

func geminiInBandStreamFormats() []geminiInBandStreamFormat {
	return []geminiInBandStreamFormat{
		{
			name:    "openai",
			format:  sdktranslator.FormatOpenAI,
			payload: `{"model":"gemini-2.5-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name:    "claude",
			format:  sdktranslator.FormatClaude,
			payload: `{"model":"gemini-2.5-flash","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name:    "gemini",
			format:  sdktranslator.FormatGemini,
			payload: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
	}
}

// TestGeminiInBandErrorFrameReturnsUpstreamStatus reproduces the reported
// failure: HTTP 200 is committed for the keep-alive window, then the upstream
// reports 503 only as an SSE error frame and closes. The executor must surface
// the real status and must not synthesize a non-replayable truncation error.
func TestGeminiInBandErrorFrameReturnsUpstreamStatus(t *testing.T) {
	for _, tc := range geminiInBandStreamFormats() {
		t.Run(tc.name, func(t *testing.T) {
			server := newGeminiInBandErrorServer(t)
			defer server.Close()

			auth := &cliproxyauth.Auth{
				ID:       t.Name(),
				Provider: "gemini",
				Attributes: map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL,
				},
			}
			assertGeminiInBandError(t, NewGeminiExecutor(&config.Config{}), auth, tc.format, tc.payload)
		})
	}
}

// TestGeminiVertexInBandErrorFrameReturnsUpstreamStatus covers the Vertex
// API-key stream loop, which shares the same in-band detection.
func TestGeminiVertexInBandErrorFrameReturnsUpstreamStatus(t *testing.T) {
	for _, tc := range geminiInBandStreamFormats() {
		t.Run(tc.name, func(t *testing.T) {
			server := newGeminiInBandErrorServer(t)
			defer server.Close()

			auth := &cliproxyauth.Auth{
				ID:       t.Name(),
				Provider: "vertex",
				Attributes: map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL,
				},
			}
			assertGeminiInBandError(t, NewGeminiVertexExecutor(&config.Config{}), auth, tc.format, tc.payload)
		})
	}
}

func newGeminiInBandErrorServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Two empty keep-alive lines are written before the upstream decides to
		// fail, mirroring the 10s heartbeat window.
		_, _ = io.WriteString(w, "\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: "+geminiInBandErrorFrame+"\n\n")
	}))
}

func assertGeminiInBandError(t *testing.T, exec interface {
	ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}, auth *cliproxyauth.Auth, format sdktranslator.Format, payload string) {
	t.Helper()
	result, errExecute := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(payload),
	}, cliproxyexecutor.Options{
		SourceFormat:    format,
		ResponseFormat:  format,
		OriginalRequest: []byte(payload),
		Stream:          true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() unexpected setup error: %v", errExecute)
	}

	var gotErr error
	var payloadChunks int
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			gotErr = chunk.Err
		}
		if len(chunk.Payload) > 0 {
			payloadChunks++
		}
	}
	if gotErr == nil {
		t.Fatalf("ExecuteStream() error = nil, want in-band upstream error")
	}
	var status interface {
		StatusCode() int
		IsStreamTruncated() bool
	}
	if !errors.As(gotErr, &status) {
		t.Fatalf("ExecuteStream() error = %T %v, want status error", gotErr, gotErr)
	}
	if status.StatusCode() != http.StatusServiceUnavailable {
		t.Errorf("StatusCode() = %d, want %d (error: %v)", status.StatusCode(), http.StatusServiceUnavailable, gotErr)
	}
	if status.IsStreamTruncated() {
		t.Errorf("IsStreamTruncated() = true, want false for an in-band error frame")
	}
	if !strings.Contains(gotErr.Error(), "high demand") {
		t.Errorf("error = %q, want upstream message surfaced", gotErr.Error())
	}
	if payloadChunks != 0 {
		t.Errorf("payload chunks = %d, want 0 before the in-band error frame", payloadChunks)
	}
}

// TestGeminiInBandErrorStatusErrRejectsCandidateFrames pins the counterexample:
// ordinary candidate frames (even ones that also carry an unrelated error node)
// must not be reclassified as in-band failures by the new branch.
func TestGeminiInBandErrorStatusErrRejectsCandidateFrames(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "candidate_frame",
			payload: `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}]}`,
		},
		{
			name:    "response_candidate_frame",
			payload: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}`,
		},
		{
			name:    "candidate_frame_with_error",
			payload: `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}],"error":{"code":503,"message":"late failure"}}`,
		},
		{
			name:    "prompt_feedback_only",
			payload: `{"promptFeedback":{"blockReason":"SAFETY"}}`,
		},
		{
			name:    "not_json",
			payload: `data: not-json`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err, ok := geminiInBandErrorStatusErr([]byte(tc.payload), sdktranslator.FormatOpenAI); ok {
				t.Fatalf("geminiInBandErrorStatusErr() = (%+v, true), want (statusErr{}, false)", err)
			}
		})
	}
}

// TestGeminiInBandErrorStatusErrExtractsStatus covers the helper contract used
// by the stream loops: real status when present, 502 when the frame omits one.
func TestGeminiInBandErrorStatusErrExtractsStatus(t *testing.T) {
	cases := []struct {
		name       string
		payload    string
		wantStatus int
		wantMsg    string
	}{
		{
			name:       "top_level_error",
			payload:    geminiInBandErrorFrame,
			wantStatus: http.StatusServiceUnavailable,
			wantMsg:    "This model is currently experiencing high demand.",
		},
		{
			name:       "nested_response_error",
			payload:    `{"response":{"error":{"code":429,"message":"rate limited"}}}`,
			wantStatus: http.StatusTooManyRequests,
			wantMsg:    "rate limited",
		},
		{
			name:       "status_code_fallback",
			payload:    `{"error":{"status_code":500,"message":"internal"}}`,
			wantStatus: http.StatusInternalServerError,
			wantMsg:    "internal",
		},
		{
			name:       "missing_code_defaults_to_bad_gateway",
			payload:    `{"error":{"message":"boom"}}`,
			wantStatus: http.StatusBadGateway,
			wantMsg:    "boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err, ok := geminiInBandErrorStatusErr([]byte(tc.payload), sdktranslator.FormatOpenAI)
			if !ok {
				t.Fatalf("geminiInBandErrorStatusErr() = (_, false), want true")
			}
			if err.StatusCode() != tc.wantStatus {
				t.Errorf("StatusCode() = %d, want %d", err.StatusCode(), tc.wantStatus)
			}
			if err.IsStreamTruncated() {
				t.Errorf("IsStreamTruncated() = true, want false")
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("Error() = %q, want message containing %q", err.Error(), tc.wantMsg)
			}
		})
	}
}

// TestGeminiInBandErrorStatusErrKeepsGoogleEnvelopeForGeminiEgress pins the
// per-egress message contract: native Gemini responses must carry the upstream
// envelope so google.golang.org/genai can decode the numeric code, RPC status
// and details, while OpenAI/Claude egress keeps the readable message.
func TestGeminiInBandErrorStatusErrKeepsGoogleEnvelopeForGeminiEgress(t *testing.T) {
	const frameWithDetails = `{"error":{"code":503,"message":"This model is currently experiencing high demand.","status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"OVERLOADED"}]}}`

	geminiErr, ok := geminiInBandErrorStatusErr([]byte(frameWithDetails), sdktranslator.FormatGemini)
	if !ok {
		t.Fatalf("geminiInBandErrorStatusErr(gemini) = (_, false), want true")
	}
	if !ojson.ValidBytes([]byte(geminiErr.Error())) {
		t.Fatalf("gemini egress message is not valid JSON: %q", geminiErr.Error())
	}
	for _, want := range []string{`"code":503`, `"status":"UNAVAILABLE"`, `"reason":"OVERLOADED"`} {
		if !strings.Contains(geminiErr.Error(), want) {
			t.Errorf("gemini egress message missing %s: %q", want, geminiErr.Error())
		}
	}

	nested, ok := geminiInBandErrorStatusErr([]byte(`{"response":{"error":{"code":429,"message":"rate limited"}}}`), sdktranslator.FormatGemini)
	if !ok {
		t.Fatalf("geminiInBandErrorStatusErr(nested) = (_, false), want true")
	}
	if !strings.HasPrefix(strings.TrimSpace(nested.Error()), `{"error":`) {
		t.Errorf("nested response.error was not unwrapped: %q", nested.Error())
	}
	if !strings.Contains(nested.Error(), `"code":429`) {
		t.Errorf("nested envelope lost numeric code: %q", nested.Error())
	}

	openaiErr, ok := geminiInBandErrorStatusErr([]byte(frameWithDetails), sdktranslator.FormatOpenAI)
	if !ok {
		t.Fatalf("geminiInBandErrorStatusErr(openai) = (_, false), want true")
	}
	if got := strings.TrimSpace(openaiErr.Error()); got != "This model is currently experiencing high demand." {
		t.Errorf("openai egress message = %q, want the plain upstream message", got)
	}
}

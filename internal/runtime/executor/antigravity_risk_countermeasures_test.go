package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const antigravityFilteredSSE = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"partial"}],"role":"model"},"finishReason":"PROHIBITED_CONTENT"}],"modelVersion":"gemini-3.7-flash","responseId":"resp-filter"}}

`

func newRiskTestAuth(id, baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: id,
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": baseURL},
	}
}

func newRiskTestServer(sends *int64, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(sends, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
}

func TestAntigravityContentFilterRecordedOnRealResponsePaths(t *testing.T) {
	req := cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: []byte(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: sdktranslator.FormatOpenAI}

	t.Run("stream", func(t *testing.T) {
		var sends int64
		server := newRiskTestServer(&sends, antigravityFilteredSSE)
		defer server.Close()
		auth := newRiskTestAuth("risk-filter-stream", server.URL)
		exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
		streamOpts := opts
		streamOpts.Stream = true
		result, err := exec.ExecuteStream(context.Background(), auth, req, streamOpts)
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v", err)
		}
		for range result.Chunks {
		}
		if got := helps.AntigravityRiskSignalCount(auth.ID, helps.AntigravityRiskContentFilter); got != 1 {
			t.Fatalf("content-filter count = %d, want 1", got)
		}
		if auth.Disabled || auth.Unavailable {
			t.Fatalf("content filter must not change credential availability: %+v", auth)
		}
	})

	t.Run("non-stream", func(t *testing.T) {
		var sends int64
		server := newRiskTestServer(&sends, antigravityFilteredSSE)
		defer server.Close()
		auth := newRiskTestAuth("risk-filter-unary", server.URL)
		exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
		_, _ = exec.Execute(context.Background(), auth, req, opts)
		if got := helps.AntigravityRiskSignalCount(auth.ID, helps.AntigravityRiskContentFilter); got != 1 {
			t.Fatalf("content-filter count = %d, want 1", got)
		}
		if auth.Disabled || auth.Unavailable {
			t.Fatalf("content filter must not change credential availability: %+v", auth)
		}
	})
}

func TestAntigravityPacingCountsOutboundSendsOnly(t *testing.T) {
	req := cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: []byte(`{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: sdktranslator.FormatOpenAI}

	t.Run("first request is not delayed by a double acquire", func(t *testing.T) {
		var sends int64
		server := newRiskTestServer(&sends, antigravityNoFinishReasonSSE)
		defer server.Close()
		auth := newRiskTestAuth("pace-first", server.URL)
		exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1, Antigravity: config.AntigravityConfig{RateLimit: config.AntigravityRateLimitConfig{RPM: 1}}})
		// rpm=1 has a one-token burst: a single request must send immediately.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		_, _ = exec.Execute(ctx, auth, req, opts)
		if atomic.LoadInt64(&sends) != 1 {
			t.Fatalf("sends = %d, want 1", sends)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("first request waited %s behind the limiter", elapsed)
		}
	})

	t.Run("locally rejected request does not wait or consume budget", func(t *testing.T) {
		var sends int64
		server := newRiskTestServer(&sends, antigravityNoFinishReasonSSE)
		defer server.Close()
		auth := newRiskTestAuth("pace-tos", server.URL)
		cfg := &config.Config{RequestRetry: 1, Antigravity: config.AntigravityConfig{
			TOSPauseWindow: "1h",
			RateLimit:      config.AntigravityRateLimitConfig{RPM: 1},
		}}
		markAntigravityTOSPause(cfg, auth)
		exec := NewAntigravityExecutor(cfg)
		for i := 0; i < 3; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			_, err := exec.Execute(ctx, auth, req, opts)
			cancel()
			if err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("attempt %d: want immediate TOS pause error, got %v", i, err)
			}
		}
		if n := atomic.LoadInt64(&sends); n != 0 {
			t.Fatalf("sends = %d, want 0 for locally rejected requests", n)
		}
	})
}

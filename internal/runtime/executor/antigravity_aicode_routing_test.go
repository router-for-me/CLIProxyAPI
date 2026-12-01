package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAICodeEndpointRoutingAndFallbackToCCPA(t *testing.T) {
	makeTestAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-access-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "proj-aicode-1",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("v1alpha streaming sends flat payload with downscoped token and unwraps flat SSE", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var seenURLs []string
		var seenAICodeReq *http.Request
		var seenAICodeBody []byte
		var mu sync.Mutex

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			seenURLs = append(seenURLs, req.URL.String())
			mu.Unlock()

			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				mu.Lock()
				seenAICodeReq = req.Clone(context.Background())
				seenAICodeBody = append([]byte(nil), body...)
				mu.Unlock()
				sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hello from aicode"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14},"modelVersion":"gemini-2.5-flash"}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
						Params: map[string]any{"generationConfig.temperature": 0.42},
					},
				},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		hdrs := http.Header{}
		hdrs.Set("X-Goog-Request-Reason", "interactive_chat")
		hdrs.Set("X-Vertex-AI-LLM-Shared-Request-Type", "priority")

		req := cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         true,
			Headers:        hdrs,
		}
		streamRes, errStream := exec.ExecuteStream(ctx, makeTestAuth("aicode-stream-ok"), req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream error: %v", errStream)
		}
		var out strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if !strings.Contains(out.String(), "hello from aicode") {
			t.Fatalf("stream output = %q, want hello from aicode", out.String())
		}
		if seenAICodeReq == nil {
			t.Fatal("expected request to aicode.googleapis.com")
		}
		if got := seenAICodeReq.Header.Get("Authorization"); got != "Bearer downscoped-aicode-tok" {
			t.Fatalf("Authorization = %q, want Bearer downscoped-aicode-tok", got)
		}
		if got := seenAICodeReq.Header.Get("X-Goog-User-Project"); got != "proj-aicode-1" {
			t.Fatalf("X-Goog-User-Project = %q, want proj-aicode-1", got)
		}
		if got := seenAICodeReq.Header.Get("X-Goog-Request-Reason"); got != "interactive_chat" {
			t.Fatalf("X-Goog-Request-Reason = %q, want interactive_chat", got)
		}
		if got := seenAICodeReq.Header.Get("X-Vertex-AI-LLM-Shared-Request-Type"); got != "priority" {
			t.Fatalf("X-Vertex-AI-LLM-Shared-Request-Type = %q, want priority", got)
		}
		if ojson.GetBytesNoCopy(seenAICodeBody, "request").Exists() || ojson.GetBytesNoCopy(seenAICodeBody, "project").Exists() {
			t.Fatalf("expected flat v1alpha payload without request/project wrapper: %s", string(seenAICodeBody))
		}
		if !ojson.GetBytesNoCopy(seenAICodeBody, "contents").Exists() {
			t.Fatalf("expected top-level contents in flat v1alpha payload: %s", string(seenAICodeBody))
		}
		if got := ojson.GetBytesNoCopy(seenAICodeBody, "generationConfig.temperature").Float(); got != 0.42 {
			t.Fatalf("FinalizePayloadDoc override lost in v1alpha payload: temp=%v body=%s", got, string(seenAICodeBody))
		}
	})

	t.Run("USE_AICODE=true unary routes to v1alpha:generateContent and falls back on 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "true")

		var tokenCalls atomic.Int32
		var aicodeCalls atomic.Int32
		var ccpaCalls atomic.Int32
		var ccpaAuthHeader string
		var ccpaBody []byte
		var mu sync.Mutex

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				tokenCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-stale-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				aicodeCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`[{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com"}]}}]`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				ccpaCalls.Add(1)
				mu.Lock()
				ccpaAuthHeader = req.Header.Get("Authorization")
				ccpaBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback unary ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{} // Default v1internal, overridden by USE_AICODE=true
		exec := NewAntigravityExecutor(cfg)
		auth := makeTestAuth("unary-scope-fallback")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		req := cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		}

		// First request hits aicode -> 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT -> marks cooldown & falls back to daily-cloudcode-pa on same auth.
		resp1, err1 := exec.Execute(ctx, auth, req, opts)
		if err1 != nil {
			t.Fatalf("Execute #1 error: %v", err1)
		}
		if !strings.Contains(string(resp1.Payload), "fallback unary ok") {
			t.Fatalf("Execute #1 payload = %s, want fallback unary ok", string(resp1.Payload))
		}
		if tokenCalls.Load() != 1 || aicodeCalls.Load() != 1 || ccpaCalls.Load() != 1 {
			t.Fatalf("counts after #1: token=%d aicode=%d ccpa=%d, want 1/1/1", tokenCalls.Load(), aicodeCalls.Load(), ccpaCalls.Load())
		}
		mu.Lock()
		if ccpaAuthHeader != "Bearer broad-access-tok" {
			mu.Unlock()
			t.Fatalf("fallback Authorization = %q, want Bearer broad-access-tok", ccpaAuthHeader)
		}
		if !ojson.GetBytesNoCopy(ccpaBody, "request.contents").Exists() || ojson.GetBytesNoCopy(ccpaBody, "project").String() != "proj-aicode-1" {
			mu.Unlock()
			t.Fatalf("fallback payload must be nested v1internal: %s", string(ccpaBody))
		}
		mu.Unlock()

		// Second request on same auth during cooldown must go straight to daily-cloudcode-pa (0 extra /token or aicode hits).
		resp2, err2 := exec.Execute(ctx, auth, req, opts)
		if err2 != nil {
			t.Fatalf("Execute #2 error: %v", err2)
		}
		if !strings.Contains(string(resp2.Payload), "fallback unary ok") {
			t.Fatalf("Execute #2 payload = %s", string(resp2.Payload))
		}
		if tokenCalls.Load() != 1 || aicodeCalls.Load() != 1 || ccpaCalls.Load() != 2 {
			t.Fatalf("counts after #2: token=%d aicode=%d ccpa=%d, want 1/1/2", tokenCalls.Load(), aicodeCalls.Load(), ccpaCalls.Load())
		}
	})

	t.Run("streaming 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT marks cooldown and falls back seamlessly to daily-cloudcode-pa", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var aicodeCalls atomic.Int32
		var ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				aicodeCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
				ccpaCalls.Add(1)
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"stream fallback ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2,"totalTokenCount":6}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		req := cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         true,
		}
		auth := makeTestAuth("stream-scope-fallback")
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			ExperimentFlags:  map[string]bool{cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})
		streamRes, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream error: %v", errStream)
		}
		var out strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("chunk err: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if !strings.Contains(out.String(), "stream fallback ok") {
			t.Fatalf("stream output = %q, want stream fallback ok", out.String())
		}
		if aicodeCalls.Load() != 1 || ccpaCalls.Load() != 1 {
			t.Fatalf("aicodeCalls=%d ccpaCalls=%d, want 1/1", aicodeCalls.Load(), ccpaCalls.Load())
		}
		if !exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
			t.Fatal("expected auth to be marked in aicode scope cooldown after 403")
		}
	})

	t.Run("USE_AICODE=false overrides config v1alpha and routes directly to v1internal", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "false")

		var ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL when USE_AICODE=false: %s", req.URL.String())
			}
			ccpaCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ccpa direct"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, makeTestAuth("env-false"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		if ccpaCalls.Load() != 1 || !strings.Contains(string(resp.Payload), "ccpa direct") {
			t.Fatalf("ccpaCalls=%d payload=%s", ccpaCalls.Load(), string(resp.Payload))
		}
	})

	t.Run("invalid_scope during /token mint falls back directly to daily-cloudcode-pa without calling aicode", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var tokenCalls, aicodeCalls, ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				tokenCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_scope"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				aicodeCalls.Add(1)
				t.Fatal("aicode endpoint must not be called when /token returns invalid_scope")
				return nil, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				ccpaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"mint fallback ok"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, makeTestAuth("mint-invalid-scope"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		if tokenCalls.Load() != 1 || aicodeCalls.Load() != 0 || ccpaCalls.Load() != 1 || !strings.Contains(string(resp.Payload), "mint fallback ok") {
			t.Fatalf("counts=%d/%d/%d payload=%s", tokenCalls.Load(), aicodeCalls.Load(), ccpaCalls.Load(), string(resp.Payload))
		}
	})

	t.Run("claude non-stream path routes to v1alpha:streamGenerateContent and falls back on 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var aicodeCalls, ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-claude-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				aicodeCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
				ccpaCalls.Add(1)
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"claude non-stream fallback ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3,"totalTokenCount":7}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, makeTestAuth("claude-nonstream-fallback"), cliproxyexecutor.Request{
			Model:   "gemini-3-pro",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil {
			t.Fatalf("Execute(gemini-3-pro) error: %v", errExec)
		}
		if aicodeCalls.Load() != 1 || ccpaCalls.Load() != 1 || !strings.Contains(string(resp.Payload), "claude non-stream fallback ok") {
			t.Fatalf("aicode=%d ccpa=%d payload=%s", aicodeCalls.Load(), ccpaCalls.Load(), string(resp.Payload))
		}
	})

	t.Run("claude-sonnet-5-5-high with tools omits VALIDATED on v1alpha and applies VALIDATED on v1internal fallback", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var mu sync.Mutex
		var seenAICodeBody []byte
		var seenCCPABody []byte
		var aicodeCalls, ccpaCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-claude55-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				n := aicodeCalls.Add(1)
				mu.Lock()
				seenAICodeBody = append([]byte(nil), body...)
				mu.Unlock()
				if n == 1 {
					sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"claude v1alpha ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}` + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
				ccpaCalls.Add(1)
				mu.Lock()
				seenCCPABody = append([]byte(nil), body...)
				mu.Unlock()
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"claude v1internal fallback ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":4,"totalTokenCount":9}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		claudePayload := []byte(`{
			"contents":[{"role":"user","parts":[{"text":"check weather in Tokyo"}]}],
			"tools":[{"functionDeclarations":[{"name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}]
		}`)
		req := cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5-high",
			Payload: claudePayload,
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		}

		// 1) Direct v1alpha success must NOT inject VALIDATED mode.
		resp1, err1 := exec.Execute(ctx, makeTestAuth("claude55-v1alpha-ok"), req, opts)
		if err1 != nil {
			t.Fatalf("Execute(v1alpha) error: %v", err1)
		}
		if !strings.Contains(string(resp1.Payload), "claude v1alpha ok") {
			t.Fatalf("Execute(v1alpha) payload = %s", string(resp1.Payload))
		}
		mu.Lock()
		v1AlphaBody := append([]byte(nil), seenAICodeBody...)
		mu.Unlock()
		if !ojson.GetBytesNoCopy(v1AlphaBody, "tools").Exists() {
			t.Fatalf("expected tools in v1alpha payload: %s", string(v1AlphaBody))
		}
		if gotMode := ojson.GetBytesNoCopy(v1AlphaBody, "toolConfig.functionCallingConfig.mode").String(); strings.EqualFold(gotMode, "VALIDATED") {
			t.Fatalf("v1alpha Claude request must NOT inject VALIDATED mode: %s", string(v1AlphaBody))
		}

		// 2) Same-request fallback on 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT MUST apply VALIDATED on v1internal.
		resp2, err2 := exec.Execute(ctx, makeTestAuth("claude55-v1internal-fb"), req, opts)
		if err2 != nil {
			t.Fatalf("Execute(fallback) error: %v", err2)
		}
		if !strings.Contains(string(resp2.Payload), "claude v1internal fallback ok") {
			t.Fatalf("Execute(fallback) payload = %s", string(resp2.Payload))
		}
		mu.Lock()
		v1AlphaBody2 := append([]byte(nil), seenAICodeBody...)
		v1InternalBody := append([]byte(nil), seenCCPABody...)
		mu.Unlock()
		if gotMode := ojson.GetBytesNoCopy(v1AlphaBody2, "toolConfig.functionCallingConfig.mode").String(); strings.EqualFold(gotMode, "VALIDATED") {
			t.Fatalf("v1alpha attempt before fallback must NOT have VALIDATED mode: %s", string(v1AlphaBody2))
		}
		if gotMode := ojson.GetBytesNoCopy(v1InternalBody, "request.toolConfig.functionCallingConfig.mode").String(); gotMode != "VALIDATED" {
			t.Fatalf("v1internal fallback mode = %q, want VALIDATED (body=%s)", gotMode, string(v1InternalBody))
		}
		if aicodeCalls.Load() != 2 || ccpaCalls.Load() != 1 {
			t.Fatalf("counts: aicode=%d ccpa=%d, want 2/1", aicodeCalls.Load(), ccpaCalls.Load())
		}
	})

	t.Run("businessaicode base_url fallback never sends broad token to aicode host on invalid_scope or 403", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			invalidScope bool
		}{
			{name: "token_mint_invalid_scope", invalidScope: true},
			{name: "upstream_403_scope_insufficient", invalidScope: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var mu sync.Mutex
				var bizAICodeCalls, ccpaCalls atomic.Int32
				var seenBizAuth, seenCCPAAuth, seenCCPAURL string
				var seenBizBody []byte

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(req.Body)
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						if tc.invalidScope {
							return &http.Response{
								StatusCode: http.StatusBadRequest,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_scope"}`)),
							}, nil
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-biz-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case "https://businessaicode.googleapis.com/v1alpha:generateContent":
						bizAICodeCalls.Add(1)
						mu.Lock()
						seenBizAuth = req.Header.Get("Authorization")
						seenBizBody = append([]byte(nil), body...)
						mu.Unlock()
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
						ccpaCalls.Add(1)
						mu.Lock()
						seenCCPAURL = req.URL.String()
						seenCCPAAuth = req.Header.Get("Authorization")
						mu.Unlock()
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ccpa fallback safe"}]},"finishReason":"STOP"}]}}`)),
						}, nil
					default:
						t.Fatalf("unexpected URL (broad token must NEVER hit v1internal on an AICode host): %s (Authorization=%q)", req.URL.String(), req.Header.Get("Authorization"))
						return nil, nil
					}
				})

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := makeTestAuth("biz-" + tc.name)
				auth.Attributes = map[string]string{"base_url": "https://businessaicode.googleapis.com"}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatGemini,
					ResponseFormat: sdktranslator.FormatGemini,
				})
				if errExec != nil {
					t.Fatalf("Execute error: %v", errExec)
				}
				if !strings.Contains(string(resp.Payload), "ccpa fallback safe") {
					t.Fatalf("payload = %s, want ccpa fallback safe", string(resp.Payload))
				}
				mu.Lock()
				defer mu.Unlock()
				if seenCCPAURL != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
					t.Fatalf("fallback URL = %q, want daily-cloudcode-pa v1internal", seenCCPAURL)
				}
				if seenCCPAAuth != "Bearer broad-access-tok" {
					t.Fatalf("fallback Authorization = %q, want Bearer broad-access-tok", seenCCPAAuth)
				}
				if tc.invalidScope {
					if bizAICodeCalls.Load() != 0 || ccpaCalls.Load() != 1 {
						t.Fatalf("invalid_scope counts: biz=%d ccpa=%d, want 0/1", bizAICodeCalls.Load(), ccpaCalls.Load())
					}
				} else {
					if bizAICodeCalls.Load() != 1 || ccpaCalls.Load() != 1 {
						t.Fatalf("403 counts: biz=%d ccpa=%d, want 1/1", bizAICodeCalls.Load(), ccpaCalls.Load())
					}
					if seenBizAuth != "Bearer downscoped-biz-tok" {
						t.Fatalf("businessaicode Authorization = %q, want Bearer downscoped-biz-tok", seenBizAuth)
					}
					if ojson.GetBytesNoCopy(seenBizBody, "sessionId").Exists() {
						t.Fatalf("businessaicode v1alpha payload must omit sessionId: %s", string(seenBizBody))
					}
				}
			})
		}
	})

	t.Run("v1alpha executes cleanly without project_id with and without quota_project", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			quotaProject string
			wantHeader   string
		}{
			{name: "with_quota_project", quotaProject: "qp-aicode-only", wantHeader: "qp-aicode-only"},
			{name: "without_quota_project", quotaProject: "", wantHeader: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")

				var mu sync.Mutex
				var seenQuotaHeader string
				var seenBody []byte
				var loadCodeAssistCalls atomic.Int32

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(req.Body)
					if strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
						loadCodeAssistCalls.Add(1)
						t.Fatalf("pure v1alpha request must not trigger loadCodeAssist project discovery: %s", req.URL.String())
					}
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-noproj-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case "https://aicode.googleapis.com/v1alpha:generateContent":
						mu.Lock()
						seenQuotaHeader = req.Header.Get("X-Goog-User-Project")
						seenBody = append([]byte(nil), body...)
						mu.Unlock()
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"no project_id ok"}]},"finishReason":"STOP"}]}`)),
						}, nil
					default:
						t.Fatalf("unexpected URL: %s", req.URL.String())
						return nil, nil
					}
				})

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := &cliproxyauth.Auth{
					ID:                "no-proj-" + tc.name,
					Provider:          "antigravity",
					RegistrationEpoch: 1,
					Metadata: map[string]any{
						"access_token":  "broad-access-tok",
						"refresh_token": "rt-noproj-" + tc.name,
						"paid_tier":     "g1-pro-tier",
						"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
					},
				}
				if tc.quotaProject != "" {
					auth.Attributes = map[string]string{"quota_project": tc.quotaProject}
				}
				if exec.ShouldPrepareRequestAuth(auth) {
					t.Fatal("ShouldPrepareRequestAuth() = true for v1alpha auth without project_id, want false")
				}

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatGemini,
					ResponseFormat: sdktranslator.FormatGemini,
				})
				if errExec != nil {
					t.Fatalf("Execute without project_id failed: %v", errExec)
				}
				if !strings.Contains(string(resp.Payload), "no project_id ok") {
					t.Fatalf("payload = %s, want no project_id ok", string(resp.Payload))
				}
				mu.Lock()
				defer mu.Unlock()
				if seenQuotaHeader != tc.wantHeader {
					t.Fatalf("X-Goog-User-Project = %q, want %q", seenQuotaHeader, tc.wantHeader)
				}
				if ojson.GetBytesNoCopy(seenBody, "project").Exists() {
					t.Fatalf("v1alpha payload must not emit project field: %s", string(seenBody))
				}
				if got := loadCodeAssistCalls.Load(); got != 0 {
					t.Fatalf("loadCodeAssistCalls on pure v1alpha = %d, want 0", got)
				}
			})
		}

		// When v1alpha falls back to v1internal without project_id in metadata,
		// lazy project discovery runs in the same request so fallback succeeds end-to-end.
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		authNoProj := &cliproxyauth.Auth{
			ID:                "no-proj-lazy-discovery",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-access-tok",
				"refresh_token": "rt-noproj-lazy",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		var loadCodeAssistCalls, ccpaCalls atomic.Int32
		var mu sync.Mutex
		var seenCCPABody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-lazy-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCodeAssistCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"discovered-lazy-proj"}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				ccpaCalls.Add(1)
				mu.Lock()
				seenCCPABody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"lazy discovery fallback ok"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, authNoProj, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			ExperimentFlags:  map[string]bool{cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authNoProj, cfg),
		})
		resp, errExec := exec.Execute(ctx, authNoProj, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil {
			t.Fatalf("Execute fallback with lazy project discovery failed: %v", errExec)
		}
		if !strings.Contains(string(resp.Payload), "lazy discovery fallback ok") {
			t.Fatalf("payload = %s, want lazy discovery fallback ok", string(resp.Payload))
		}
		// Hub 2.36.0 FetchProjectID runs 2-pass loadCodeAssist when pass 1 omits paidTier.
		if loadCodeAssistCalls.Load() != 2 || ccpaCalls.Load() != 1 {
			t.Fatalf("counts: loadCodeAssist=%d ccpa=%d, want 2/1", loadCodeAssistCalls.Load(), ccpaCalls.Load())
		}
		mu.Lock()
		if gotProj := ojson.GetBytesNoCopy(seenCCPABody, "project").String(); gotProj != "discovered-lazy-proj" {
			mu.Unlock()
			t.Fatalf("fallback project = %q, want discovered-lazy-proj (body=%s)", gotProj, string(seenCCPABody))
		}
		mu.Unlock()
		if !exec.ShouldPrepareRequestAuth(authNoProj) {
			t.Fatal("ShouldPrepareRequestAuth() = false after auth entered AICode cooldown without persisted project_id, want true")
		}

		// Second request on same auth during cooldown reuses cached lazy project_id without repeating loadCodeAssist.
		resp2, errExec2 := exec.Execute(ctx, authNoProj, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi again"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec2 != nil {
			t.Fatalf("second Execute after lazy discovery failed: %v", errExec2)
		}
		if !strings.Contains(string(resp2.Payload), "lazy discovery fallback ok") {
			t.Fatalf("second payload = %s, want lazy discovery fallback ok", string(resp2.Payload))
		}
		if loadCodeAssistCalls.Load() != 2 || ccpaCalls.Load() != 2 {
			t.Fatalf("counts after cached reuse: loadCodeAssist=%d ccpa=%d, want 2/2", loadCodeAssistCalls.Load(), ccpaCalls.Load())
		}
	})

	t.Run("incoming continuationToken request stays on v1internal even in v1alpha mode", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var ccpaCalls atomic.Int32
		var mu sync.Mutex
		var seenAuth string
		var seenBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse" {
				t.Fatalf("continuation request must stay on v1internal, got URL %s", req.URL.String())
			}
			ccpaCalls.Add(1)
			mu.Lock()
			seenAuth = req.Header.Get("Authorization")
			seenBody = append([]byte(nil), body...)
			mu.Unlock()
			sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"continuation resumed"}]},"finishReason":"STOP"}]}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		streamRes, errStream := exec.ExecuteStream(ctx, makeTestAuth("cont-stays-v1internal"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"continuationToken":"cont-leg-2-tok"}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream error: %v", errStream)
		}
		var out strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("chunk error: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if !strings.Contains(out.String(), "continuation resumed") {
			t.Fatalf("stream output = %q, want continuation resumed", out.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if ccpaCalls.Load() != 1 || seenAuth != "Bearer broad-access-tok" {
			t.Fatalf("ccpaCalls=%d seenAuth=%q", ccpaCalls.Load(), seenAuth)
		}
		if got := ojson.GetBytesNoCopy(seenBody, "request.continuationToken").String(); got != "cont-leg-2-tok" {
			t.Fatalf("request.continuationToken = %q, want cont-leg-2-tok", got)
		}
	})

	t.Run("ExecuteStream reconnect 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT before downstream output falls back to v1internal", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		origSleep := antigravityTPURetrySleep
		antigravityTPURetrySleep = func(context.Context, time.Duration) error { return nil }
		t.Cleanup(func() { antigravityTPURetrySleep = origSleep })

		var aicodeCalls, ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-reconnect-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				n := aicodeCalls.Add(1)
				if n == 1 {
					// Pre-first-byte retryable in-band 503 triggers dialStreamLeg reconnect.
					sseErr := `data: {"error":{"code":503,"message":"PREFILL_QUEUE_OVERLOADED","status":"UNAVAILABLE"}}` + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sseErr)),
					}, nil
				}
				// Reconnect attempt gets HTTP 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT before any downstream chunk was emitted.
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
				ccpaCalls.Add(1)
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"reconnect fallback ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":3,"totalTokenCount":6}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		streamRes, errStream := exec.ExecuteStream(ctx, makeTestAuth("stream-reconnect-fallback"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream error: %v", errStream)
		}
		var out strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if !strings.Contains(out.String(), "reconnect fallback ok") {
			t.Fatalf("stream output = %q, want reconnect fallback ok", out.String())
		}
		if aicodeCalls.Load() != 2 || ccpaCalls.Load() != 1 {
			t.Fatalf("counts: aicode=%d ccpa=%d, want 2/1", aicodeCalls.Load(), ccpaCalls.Load())
		}
	})

	t.Run("executeClaudeNonStream falls back on in-band 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT after buffered metadata frame", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var aicodeCalls, ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-claude-buf-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				aicodeCalls.Add(1)
				// Frame 1 buffers a usageMetadata chunk into legRawPayloads; Frame 2 delivers in-band 403 scope error.
				sse := `data: {"usageMetadata":{"promptTokenCount":5}}` + "\n\n" +
					`data: {"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
				ccpaCalls.Add(1)
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"claude buffered fallback ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":4,"totalTokenCount":9}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, makeTestAuth("claude-buffered-inband-fb"), cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil {
			t.Fatalf("Execute(claude-sonnet-5-5-high) error: %v", errExec)
		}
		if !strings.Contains(string(resp.Payload), "claude buffered fallback ok") {
			t.Fatalf("payload = %s, want claude buffered fallback ok", string(resp.Payload))
		}
		if aicodeCalls.Load() != 1 || ccpaCalls.Load() != 1 {
			t.Fatalf("counts: aicode=%d ccpa=%d, want 1/1", aicodeCalls.Load(), ccpaCalls.Load())
		}
	})

	t.Run("v1alpha payload filter rule on request.tools does not resurrect top-level tools alias", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var mu sync.Mutex
		var seenAICodeBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-filter-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				mu.Lock()
				seenAICodeBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"filtered ok"}]},"finishReason":"STOP"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
						Params: []string{"tools"},
					},
				},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, makeTestAuth("filter-no-resurrect"), cliproxyexecutor.Request{
			Model: "gemini-2.5-flash",
			Payload: []byte(`{
				"tools":[{"functionDeclarations":[{"name":"top_level_tool"}]}],
				"request":{
					"contents":[{"role":"user","parts":[{"text":"hi"}]}],
					"tools":[{"functionDeclarations":[{"name":"nested_tool"}]}]
				}
			}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		if !strings.Contains(string(resp.Payload), "filtered ok") {
			t.Fatalf("payload = %s, want filtered ok", string(resp.Payload))
		}
		mu.Lock()
		defer mu.Unlock()
		if ojson.GetBytesNoCopy(seenAICodeBody, "tools").Exists() {
			t.Fatalf("filtered tools was resurrected in v1alpha payload: %s", string(seenAICodeBody))
		}
	})

	t.Run("host isolation catches trailing DNS dot and matching custom AICODE_ENDPOINT_URL on fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			baseURL        string
			aicodeEnvURL   string
			expectAICodeEP string
		}{
			{
				name:         "trailing_dns_dot_businessaicode",
				baseURL:      "https://businessaicode.googleapis.com.",
				aicodeEnvURL: "",
				// Trailing-dot credential base_url is rejected as a custom AICode target
				// (falling back to the validated HTTPS default) while still being isolated
				// from CCPA fallback.
				expectAICodeEP: "https://aicode.googleapis.com/v1alpha:generateContent",
			},
			{
				name:           "matching_custom_aicode_endpoint_url",
				baseURL:        "https://custom-aicode-proxy.internal",
				aicodeEnvURL:   "https://custom-aicode-proxy.internal",
				expectAICodeEP: "https://custom-aicode-proxy.internal/v1alpha:generateContent",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", tc.aicodeEnvURL)

				var aicodeCalls, ccpaCalls atomic.Int32
				var mu sync.Mutex
				var seenCCPAAuth string
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-iso-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case tc.expectAICodeEP:
						aicodeCalls.Add(1)
						if got := req.Header.Get("Authorization"); got != "Bearer downscoped-iso-tok" {
							t.Fatalf("AICode host received unexpected token %q", got)
						}
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
						ccpaCalls.Add(1)
						mu.Lock()
						seenCCPAAuth = req.Header.Get("Authorization")
						mu.Unlock()
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"isolated ccpa ok"}]},"finishReason":"STOP"}]}}`)),
						}, nil
					default:
						t.Fatalf("unexpected URL (broad token leaked to AICode host?): %s (Authorization=%q)", req.URL.String(), req.Header.Get("Authorization"))
						return nil, nil
					}
				})

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := makeTestAuth("iso-" + tc.name)
				auth.Attributes = map[string]string{"base_url": tc.baseURL}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatGemini,
					ResponseFormat: sdktranslator.FormatGemini,
				})
				if errExec != nil {
					t.Fatalf("Execute error: %v", errExec)
				}
				if !strings.Contains(string(resp.Payload), "isolated ccpa ok") {
					t.Fatalf("payload = %s, want isolated ccpa ok", string(resp.Payload))
				}
				if aicodeCalls.Load() != 1 || ccpaCalls.Load() != 1 {
					t.Fatalf("counts: aicode=%d ccpa=%d, want 1/1", aicodeCalls.Load(), ccpaCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				if seenCCPAAuth != "Bearer broad-access-tok" {
					t.Fatalf("CCPA Authorization = %q, want Bearer broad-access-tok", seenCCPAAuth)
				}
			})
		}
	})

	t.Run("incoming explicit VALIDATED mode routes to v1internal and never hits v1alpha", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
		}{
			{
				name:    "camelCase_VALIDATED",
				payload: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"ping"}]}],"toolConfig":{"functionCallingConfig":{"mode":"VALIDATED"}}}`,
			},
			{
				name:    "snake_case_validated",
				payload: `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"ping"}]}],"tool_config":{"function_calling_config":{"mode":"validated"}}}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")

				var ccpaCalls atomic.Int32
				var mu sync.Mutex
				var seenCCPABody []byte
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(req.Body)
					if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
						t.Fatalf("incoming VALIDATED request must route to v1internal, got URL %s", req.URL.String())
					}
					ccpaCalls.Add(1)
					mu.Lock()
					seenCCPABody = append([]byte(nil), body...)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"validated ccpa ok"}]},"finishReason":"STOP"}]}}`)),
					}, nil
				})

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
					},
				}
				exec := NewAntigravityExecutor(cfg)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				srcFmt := sdktranslator.FormatGemini
				if strings.Contains(tc.payload, `"request"`) {
					srcFmt = sdktranslator.FormatAntigravity
				}
				resp, errExec := exec.Execute(ctx, makeTestAuth("validated-"+tc.name), cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(tc.payload),
				}, cliproxyexecutor.Options{
					SourceFormat:   srcFmt,
					ResponseFormat: srcFmt,
				})
				if errExec != nil {
					t.Fatalf("Execute error: %v", errExec)
				}
				if !strings.Contains(string(resp.Payload), "validated ccpa ok") {
					t.Fatalf("payload = %s, want validated ccpa ok", string(resp.Payload))
				}
				if ccpaCalls.Load() != 1 {
					t.Fatalf("ccpaCalls = %d, want 1", ccpaCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				gotMode := ojson.GetBytesNoCopy(seenCCPABody, "request.toolConfig.functionCallingConfig.mode").String()
				if gotMode == "" {
					gotMode = ojson.GetBytesNoCopy(seenCCPABody, "request.tool_config.function_calling_config.mode").String()
				}
				if !strings.EqualFold(gotMode, "VALIDATED") {
					t.Fatalf("CCPA request lost VALIDATED mode: %s", string(seenCCPABody))
				}
			})
		}
	})

	t.Run("v1alpha leg 1 -> v1internal leg 2 -> v1internal leg 3 retains Claude VALIDATED and CCPA project across 2 consecutive continuations", func(t *testing.T) {
		for _, streamMode := range []bool{false, true} {
			name := "claude_nonstream"
			if streamMode {
				name = "execute_stream"
			}
			t.Run(name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")

				var loadCodeAssistCalls, aicodeCalls, ccpaCalls atomic.Int32
				var mu sync.Mutex
				var ccpaBodies [][]byte

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(req.Body)
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-cont3-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
						aicodeCalls.Add(1)
						sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"part1-"}]},"finishReason":"CONTINUATION","continuationToken":"cont-tok-leg2"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}` + "\n\n"
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sse)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
						loadCodeAssistCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"discovered-cont3-proj"}`)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
						n := ccpaCalls.Add(1)
						mu.Lock()
						ccpaBodies = append(ccpaBodies, append([]byte(nil), body...))
						mu.Unlock()
						if n == 1 {
							sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part2-"}]},"finishReason":"CONTINUATION","continuationToken":"cont-tok-leg3"}],"usageMetadata":{"promptTokenCount":0,"candidatesTokenCount":3,"totalTokenCount":3}}}` + "\n\n"
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
								Body:       io.NopCloser(strings.NewReader(sse)),
							}, nil
						}
						sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part3"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":0,"candidatesTokenCount":4,"totalTokenCount":4}}}` + "\n\n"
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sse)),
						}, nil
					default:
						t.Fatalf("unexpected URL: %s", req.URL.String())
						return nil, nil
					}
				})

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := &cliproxyauth.Auth{
					ID:                "cont3-" + name,
					Provider:          "antigravity",
					RegistrationEpoch: 1,
					Metadata: map[string]any{
						"access_token":  "broad-access-tok",
						"refresh_token": "rt-cont3-" + name,
						"paid_tier":     "g1-pro-tier",
						"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
					},
				}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				req := cliproxyexecutor.Request{
					Model: "claude-sonnet-5-5-high",
					Payload: []byte(`{
						"model":"claude-sonnet-5-5-high",
						"max_tokens":1024,
						"messages":[{"role":"user","content":"check weather"}],
						"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]
					}`),
				}
				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatClaude,
					ResponseFormat: sdktranslator.FormatClaude,
					Stream:         streamMode,
				}

				var combined string
				if streamMode {
					streamRes, errStream := exec.ExecuteStream(ctx, auth, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream error: %v", errStream)
					}
					var out strings.Builder
					for chunk := range streamRes.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error: %v", chunk.Err)
						}
						out.Write(chunk.Payload)
					}
					combined = out.String()
				} else {
					resp, errExec := exec.Execute(ctx, auth, req, opts)
					if errExec != nil {
						t.Fatalf("Execute error: %v", errExec)
					}
					combined = string(resp.Payload)
				}

				if !strings.Contains(combined, "part1-") || !strings.Contains(combined, "part2-") || !strings.Contains(combined, "part3") {
					t.Fatalf("combined output missing continuation parts: %s", combined)
				}
				// Leg 2 runs 2-pass loadCodeAssist (pass 1 omitted paidTier); leg 3 reuses discovered project.
				if aicodeCalls.Load() != 1 || ccpaCalls.Load() != 2 || loadCodeAssistCalls.Load() != 2 {
					t.Fatalf("counts: aicode=%d ccpa=%d loadCodeAssist=%d, want 1/2/2", aicodeCalls.Load(), ccpaCalls.Load(), loadCodeAssistCalls.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				if len(ccpaBodies) != 2 {
					t.Fatalf("len(ccpaBodies) = %d, want 2", len(ccpaBodies))
				}
				for idx, wantTok := range []string{"cont-tok-leg2", "cont-tok-leg3"} {
					body := ccpaBodies[idx]
					if gotTok := ojson.GetBytesNoCopy(body, "request.continuationToken").String(); gotTok != wantTok {
						t.Fatalf("leg %d continuationToken = %q, want %q (body=%s)", idx+2, gotTok, wantTok, string(body))
					}
					if gotProj := ojson.GetBytesNoCopy(body, "project").String(); gotProj != "discovered-cont3-proj" {
						t.Fatalf("leg %d project = %q, want discovered-cont3-proj (body=%s)", idx+2, gotProj, string(body))
					}
					if gotMode := ojson.GetBytesNoCopy(body, "request.toolConfig.functionCallingConfig.mode").String(); gotMode != "VALIDATED" {
						t.Fatalf("leg %d toolConfig mode = %q, want VALIDATED (body=%s)", idx+2, gotMode, string(body))
					}
				}
			})
		}
	})

	t.Run("session_id alias is normalized before envelope construction and preserved instead of overwritten", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var mu sync.Mutex
		var seenBodies [][]byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-sess-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				mu.Lock()
				seenBodies = append(seenBodies, append([]byte(nil), body...))
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"session ok"}]},"finishReason":"STOP"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeTestAuth("sess-preserve-auth")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		// Two requests with different user prompts but the same incoming session_id
		// must resolve to the exact same scoped sessionId (never overwritten by a
		// freshly content-derived session ID).
		for _, prompt := range []string{"first unrelated prompt", "second totally different prompt"} {
			payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"` + prompt + `"}]}],"session_id":"caller-snake-session-99"}}`)
			if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-2.5-flash",
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			}); errExec != nil {
				t.Fatalf("Execute(%q) error: %v", prompt, errExec)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(seenBodies) != 2 {
			t.Fatalf("len(seenBodies) = %d, want 2", len(seenBodies))
		}
		sess1 := ojson.GetBytesNoCopy(seenBodies[0], "sessionId").String()
		sess2 := ojson.GetBytesNoCopy(seenBodies[1], "sessionId").String()
		if sess1 == "" || sess1 != sess2 {
			t.Fatalf("incoming session_id was not preserved across distinct prompts: sess1=%q sess2=%q", sess1, sess2)
		}
		if ojson.GetBytesNoCopy(seenBodies[0], "session_id").Exists() {
			t.Fatalf("session_id alias leaked into v1alpha payload: %s", string(seenBodies[0]))
		}

		// Direct envelope check without authID preserves the literal incoming session_id.
		doc := ojson.NewDocString(`{"session_id":"literal-top-sess-42","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-2.5-flash"}, "proj-1", nil)
		if got := doc.Get("request.sessionId").String(); got != "literal-top-sess-42" {
			t.Fatalf("request.sessionId = %q, want literal-top-sess-42 (doc=%s)", got, doc.String())
		}
		if doc.Get("session_id").Exists() || doc.Get("request.session_id").Exists() {
			t.Fatalf("session_id alias was not removed: %s", doc.String())
		}
	})

	t.Run("v1alpha filters top_p alias and rejects post-finalization thinkingLevel + thinkingBudget conflict with 400", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var mu sync.Mutex
		var seenAICodeBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-alias-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				mu.Lock()
				seenAICodeBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"alias filtered ok"}]},"finishReason":"STOP"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		// 1) Filter generationConfig.topP removes incoming snake_case top_p.
		cfgFilter := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
						Params: []string{"generationConfig.topP"},
					},
				},
			},
		}
		execFilter := NewAntigravityExecutor(cfgFilter)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		if _, errExec := execFilter.Execute(ctx, makeTestAuth("filter-topp"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"top_p":0.9,"temperature":0.5}}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		}); errExec != nil {
			t.Fatalf("Execute(top_p filter) error: %v", errExec)
		}
		mu.Lock()
		if ojson.GetBytesNoCopy(seenAICodeBody, "generationConfig.topP").Exists() || ojson.GetBytesNoCopy(seenAICodeBody, "generationConfig.top_p").Exists() {
			mu.Unlock()
			t.Fatalf("filtered top_p/topP survived into v1alpha payload: %s", string(seenAICodeBody))
		}
		mu.Unlock()

		// 2) User override injecting thinkingBudget alongside active thinkingLevel (on a level-thinking model) returns 400 validation error.
		cfgConflict := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
						Params: map[string]any{
							"generationConfig.thinkingConfig.thinkingBudget": 4096,
						},
					},
				},
			},
		}
		execConflict := NewAntigravityExecutor(cfgConflict)
		_, errConflict := execConflict.Execute(ctx, makeTestAuth("conflict-thinking"), cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errConflict == nil {
			t.Fatal("expected 400 validation error when user payload override causes thinkingLevel + thinkingBudget conflict")
		}
		if sc, ok := errConflict.(interface{ StatusCode() int }); !ok || sc.StatusCode() != http.StatusBadRequest {
			t.Fatalf("conflict error = %T (%v), want 400 Bad Request", errConflict, errConflict)
		}

		// 3) User filter removing thinkingLevel + override setting thinkingBudget preserves thinkingBudget cleanly.
		cfgPreserve := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
						Params: []string{"generationConfig.thinkingConfig.thinkingLevel"},
					},
				},
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
						Params: map[string]any{
							"generationConfig.thinkingConfig.thinkingBudget": 4096,
						},
					},
				},
			},
		}
		execPreserve := NewAntigravityExecutor(cfgPreserve)
		if _, errPreserve := execPreserve.Execute(ctx, makeTestAuth("preserve-thinking"), cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		}); errPreserve != nil {
			t.Fatalf("Execute(preserve thinkingBudget) error: %v", errPreserve)
		}
		mu.Lock()
		defer mu.Unlock()
		if gotBudget := ojson.GetBytesNoCopy(seenAICodeBody, "generationConfig.thinkingConfig.thinkingBudget").Int(); gotBudget != 4096 {
			t.Fatalf("preserved thinkingBudget = %d, want 4096 (body=%s)", gotBudget, string(seenAICodeBody))
		}
		if ojson.GetBytesNoCopy(seenAICodeBody, "generationConfig.thinkingConfig.thinkingLevel").Exists() {
			t.Fatalf("filtered thinkingLevel survived: %s", string(seenAICodeBody))
		}
	})
}

func TestAntigravityAICodeMendelAutoAndPreprodRouting(t *testing.T) {
	makeAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "proj-mendel",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("auto mode cold start without Mendel snapshot stays on v1internal and prepares auth", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL on cold-start auto mode: %s", req.URL.String())
			}
			ccpaCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"cold start ccpa"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})
		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto}}
		exec := NewAntigravityExecutor(cfg)
		authNoProj := makeAuth("auto-cold-start-noproj")
		delete(authNoProj.Metadata, "project_id")
		if !exec.ShouldPrepareRequestAuth(authNoProj) {
			t.Fatal("ShouldPrepareRequestAuth() = false on cold-start auto mode without Mendel flags, want true")
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, makeAuth("auto-cold-start"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		if ccpaCalls.Load() != 1 || !strings.Contains(string(resp.Payload), "cold start ccpa") {
			t.Fatalf("ccpaCalls=%d payload=%s", ccpaCalls.Load(), string(resp.Payload))
		}
	})

	t.Run("auto mode with jetski=false stays on v1internal", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		var ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL when jetski=false: %s", req.URL.String())
			}
			ccpaCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"jetski disabled"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})
		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("auto-jetski-false")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			ExperimentFlags:  map[string]bool{cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: false},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})
		resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		if ccpaCalls.Load() != 1 || !strings.Contains(string(resp.Payload), "jetski disabled") {
			t.Fatalf("ccpaCalls=%d payload=%s", ccpaCalls.Load(), string(resp.Payload))
		}
	})

	t.Run("auto mode with jetski=true and preprod=true routes to preprod-aicode with catalog experience and userTier", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var seenURL string
		var seenBody []byte
		var mu sync.Mutex
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"preprod-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:generateContent":
				mu.Lock()
				seenURL = req.URL.String()
				seenBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"preprod ok"}]},"finishReason":"STOP"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("auto-preprod-on")
		delete(auth.Metadata, "project_id")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			Experiences: map[string]string{"gemini-2.5-flash": "exp-flash-preprod"},
			UserTier:    "g1-ultra-tier",
			ExperimentFlags: map[string]bool{
				cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  true,
				cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: true,
			},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})
		if exec.ShouldPrepareRequestAuth(auth) {
			t.Fatal("ShouldPrepareRequestAuth() = true when auto mode has jetski=true, want false")
		}
		resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		if !strings.Contains(string(resp.Payload), "preprod ok") {
			t.Fatalf("payload = %s", string(resp.Payload))
		}
		mu.Lock()
		defer mu.Unlock()
		if seenURL != "https://preprod-aicode.sandbox.googleapis.com/v1alpha:generateContent" {
			t.Fatalf("seenURL = %q, want preprod endpoint", seenURL)
		}
		if got := ojson.GetBytesNoCopy(seenBody, "aicode.experience").String(); got != "exp-flash-preprod" {
			t.Fatalf("aicode.experience = %q, want exp-flash-preprod (body=%s)", got, string(seenBody))
		}
		if ojson.GetBytesNoCopy(seenBody, "model").Exists() {
			t.Fatalf("model must not coexist with aicode: %s", string(seenBody))
		}
		if got := ojson.GetBytesNoCopy(seenBody, "entitlement.userTier").String(); got != "g1-ultra-tier" {
			t.Fatalf("entitlement.userTier = %q, want g1-ultra-tier", got)
		}
	})

	t.Run("USE_AICODE=false overrides auto mode even when Mendel jetski=true", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "false")

		var ccpaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL when USE_AICODE=false: %s", req.URL.String())
			}
			ccpaCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"env override off"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})
		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("auto-env-override-false")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			ExperimentFlags:  map[string]bool{cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute error: %v", errExec)
		}
		if ccpaCalls.Load() != 1 {
			t.Fatalf("ccpaCalls = %d, want 1", ccpaCalls.Load())
		}
	})
}

func TestAntigravityAICodeBusinessParentFinalizeBarrierAndFallbackIsolation(t *testing.T) {
	makeBizAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Attributes: map[string]string{
				"base_url":      "https://businessaicode.googleapis.com",
				"auth_mode":     "business_licensed_enterprise",
				"quota_project": "projects/biz-proj-42",
			},
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "legacy-proj-99",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("businessaicode emits parent, honors Payload Override and Filter, and never leaks parent on v1internal fallback", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var mu sync.Mutex
		var seenBizBody, seenFallbackBody []byte
		var seenQuotaHdr string
		force403 := false
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"biz-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://businessaicode.googleapis.com/v1alpha:generateContent":
				mu.Lock()
				seenBizBody = append([]byte(nil), body...)
				seenQuotaHdr = req.Header.Get("X-Goog-User-Project")
				do403 := force403
				mu.Unlock()
				if do403 {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"biz ok"}]},"finishReason":"STOP"}]}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				mu.Lock()
				seenFallbackBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback ok"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		// 1) Default businessaicode emits parent="projects/biz-proj-42" and normalized X-Goog-User-Project="biz-proj-42".
		cfgDefault := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
		execDefault := NewAntigravityExecutor(cfgDefault)
		if _, errExec := execDefault.Execute(ctx, makeBizAuth("biz-default"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute(biz default) error: %v", errExec)
		}
		mu.Lock()
		if got := ojson.GetBytesNoCopy(seenBizBody, "parent").String(); got != "projects/biz-proj-42" {
			mu.Unlock()
			t.Fatalf("biz parent = %q, want projects/biz-proj-42 (body=%s)", got, string(seenBizBody))
		}
		if seenQuotaHdr != "biz-proj-42" {
			mu.Unlock()
			t.Fatalf("X-Goog-User-Project = %q, want biz-proj-42", seenQuotaHdr)
		}
		mu.Unlock()

		// 1b) Payload.Override overrides parent, entitlement.userTier, and aicode.experience as final semantic barrier.
		cfgOverride := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: map[string]any{
						"parent":               "projects/override-biz-99",
						"entitlement.userTier": "override-biz-tier",
						"aicode.experience":    "override-biz-exp",
					},
				}},
			},
		}
		execOverride := NewAntigravityExecutor(cfgOverride)
		authOverride := makeBizAuth("biz-override")
		authOverride.Attributes["aicode_user_tier"] = "default-tier"
		authOverride.Attributes["aicode_experience"] = "default-exp"
		if _, errExec := execOverride.Execute(ctx, authOverride, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute(biz override) error: %v", errExec)
		}
		mu.Lock()
		if got := ojson.GetBytesNoCopy(seenBizBody, "parent").String(); got != "projects/override-biz-99" {
			mu.Unlock()
			t.Fatalf("override parent = %q, want projects/override-biz-99 (body=%s)", got, string(seenBizBody))
		}
		if got := ojson.GetBytesNoCopy(seenBizBody, "entitlement.userTier").String(); got != "override-biz-tier" {
			mu.Unlock()
			t.Fatalf("override userTier = %q, want override-biz-tier", got)
		}
		if got := ojson.GetBytesNoCopy(seenBizBody, "aicode.experience").String(); got != "override-biz-exp" {
			mu.Unlock()
			t.Fatalf("override experience = %q, want override-biz-exp", got)
		}
		if ojson.GetBytesNoCopy(seenBizBody, "model").Exists() {
			mu.Unlock()
			t.Fatalf("model must be omitted when aicode.experience is overridden: %s", string(seenBizBody))
		}
		mu.Unlock()

		// 2a) Payload.Filter removing aicode while GOOGLE_ONE_AI credits remain active
		// must fail fast with an explicit error instead of silently dropping paid credits.
		cfgFilterKeepCredits := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: []string{"parent", "entitlement", "aicode"},
				}},
			},
		}
		execFilterKeepCredits := NewAntigravityExecutor(cfgFilterKeepCredits)
		authFilterErr := makeBizAuth("biz-filter-err")
		authFilterErr.Attributes["aicode_user_tier"] = "tier-should-filter"
		if _, errExec := execFilterKeepCredits.Execute(ctx, authFilterErr, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec == nil || !strings.Contains(errExec.Error(), "aicode request requires a non-empty experience") {
			t.Fatalf("expected non-empty experience error when aicode filtered with active credits, got: %v", errExec)
		}

		// 2b) Payload.Filter removing parent, entitlement, aicode, AND enabledCreditTypes
		// cleanly emits top-level model with none of those fields present.
		cfgFilter := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: []string{"parent", "entitlement", "aicode", "enabledCreditTypes"},
				}},
			},
		}
		execFilter := NewAntigravityExecutor(cfgFilter)
		authFilter := makeBizAuth("biz-filter")
		authFilter.Attributes["aicode_user_tier"] = "tier-should-filter"
		if _, errExec := execFilter.Execute(ctx, authFilter, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec != nil {
			t.Fatalf("Execute(biz filter) error: %v", errExec)
		}
		mu.Lock()
		for _, filtered := range []string{"parent", "entitlement", "aicode"} {
			if ojson.GetBytesNoCopy(seenBizBody, filtered).Exists() {
				mu.Unlock()
				t.Fatalf("filtered %q was resurrected: %s", filtered, string(seenBizBody))
			}
		}
		if got := ojson.GetBytesNoCopy(seenBizBody, "model").String(); got != "gemini-2.5-flash" {
			mu.Unlock()
			t.Fatalf("model after aicode filter = %q, want gemini-2.5-flash", got)
		}
		mu.Unlock()

		// 3) 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT fallback to v1internal must NOT leak parent/entitlement/aicode
		// even when unscoped Payload.Override sets those v1alpha fields, and must preserve enabledCreditTypes.
		mu.Lock()
		force403 = true
		mu.Unlock()
		authFallback := makeBizAuth("biz-fallback-403")
		authFallback.Attributes["aicode_user_tier"] = "tier-biz"
		authFallback.Attributes["aicode_experience"] = "exp-biz"
		if _, errExec := execOverride.Execute(ctx, authFallback, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec != nil {
			t.Fatalf("Execute(biz 403 fallback) error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, leaked := range []string{"parent", "request.parent", "entitlement", "request.entitlement", "aicode", "request.aicode"} {
			if ojson.GetBytesNoCopy(seenFallbackBody, leaked).Exists() {
				t.Fatalf("v1internal fallback leaked v1alpha field %q: %s", leaked, string(seenFallbackBody))
			}
		}
		if got := ojson.GetBytesNoCopy(seenFallbackBody, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
			t.Fatalf("v1internal fallback lost enabledCreditTypes: %s", string(seenFallbackBody))
		}
	})
}

func TestAntigravityAICodeCreditsFallbackExperienceEndToEnd(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	var seenBodies [][]byte
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"cred-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			mu.Lock()
			seenBodies = append(seenBodies, append([]byte(nil), body...))
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"credits ok"}]},"finishReason":"STOP"}]}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})
	cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
	exec := NewAntigravityExecutor(cfg)
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	// Case 1: Unmapped model + GOOGLE_ONE_AI credits + SurfaceConfig -> uses SurfaceConfig default experience.
	authWithSurface := &cliproxyauth.Auth{
		ID:                "credits-fallback-surface",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-credits-surface",
			"project_id":    "proj-c1",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, authWithSurface, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		SurfaceConfig: &cliproxyauth.AntigravityAICodeSurfaceConfig{
			AgentExperiences: &cliproxyauth.AntigravityAICodeExperienceGroup{DefaultExperience: "exp-surface-agent"},
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authWithSurface, cfg),
	})
	if _, errExec := exec.Execute(ctx, authWithSurface, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec != nil {
		t.Fatalf("Execute(surface fallback) error: %v", errExec)
	}

	// Case 2: Unmapped model + GOOGLE_ONE_AI credits + NO SurfaceConfig -> uses AntigravityAICodeFallbackCreditExperience.
	authNoSurface := &cliproxyauth.Auth{
		ID:                "credits-fallback-const",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-credits-const",
			"project_id":    "proj-c2",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	if _, errExec := exec.Execute(ctx, authNoSurface, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec != nil {
		t.Fatalf("Execute(const fallback) error: %v", errExec)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenBodies) != 2 {
		t.Fatalf("seenBodies len = %d, want 2", len(seenBodies))
	}
	if got := ojson.GetBytesNoCopy(seenBodies[0], "aicode.experience").String(); got != "exp-surface-agent" {
		t.Fatalf("body[0] aicode.experience = %q, want exp-surface-agent (body=%s)", got, string(seenBodies[0]))
	}
	if ojson.GetBytesNoCopy(seenBodies[0], "model").Exists() {
		t.Fatalf("body[0] must omit model: %s", string(seenBodies[0]))
	}
	if got := ojson.GetBytesNoCopy(seenBodies[1], "aicode.experience").String(); got != helps.AntigravityAICodeFallbackCreditExperience {
		t.Fatalf("body[1] aicode.experience = %q, want %q (body=%s)", got, helps.AntigravityAICodeFallbackCreditExperience, string(seenBodies[1]))
	}
	if got := ojson.GetBytesNoCopy(seenBodies[1], "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
		t.Fatalf("body[1] enabledCredits missing: %s", string(seenBodies[1]))
	}
	if ojson.GetBytesNoCopy(seenBodies[1], "model").Exists() {
		t.Fatalf("body[1] must omit model: %s", string(seenBodies[1]))
	}
}

func TestAntigravityAICodeCreditsRefreshViaQuotaStatus(t *testing.T) {
	makeCreditsAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "proj-credits",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("v1alpha refreshes credits via GET /v1alpha:fetchQuotaStatus", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"quota-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				if req.Method != http.MethodGet {
					t.Fatalf("method = %s, want GET", req.Method)
				}
				if got := req.Header.Get("Authorization"); got != "Bearer quota-tok" {
					t.Fatalf("Authorization = %q, want Bearer quota-tok", got)
				}
				quotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1500","minimumUsableCreditAmount":"25"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-v1alpha")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if quotaCalls.Load() != 1 {
			t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
		}
		hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !ok || !hint.Known || !hint.Available || hint.CreditAmount != 1500 || hint.MinCreditAmount != 25 {
			t.Fatalf("credits hint = (%+v, %v), want Available=true CreditAmount=1500 MinCreditAmount=25", hint, ok)
		}
	})

	t.Run("auto mode with dark-launch-aicode-quota-status and preprod calls preprod fetchQuotaStatus", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var preprodQuotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"dl-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchQuotaStatus":
				preprodQuotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"900","minimumUsableCreditAmount":"10"}]}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-dark-launch")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			ExperimentFlags: map[string]bool{
				cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
				cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: true,
				helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
			},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if preprodQuotaCalls.Load() != 1 {
			t.Fatalf("preprodQuotaCalls = %d, want 1", preprodQuotaCalls.Load())
		}
		hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !ok || !hint.Known || !hint.Available || hint.CreditAmount != 900 {
			t.Fatalf("credits hint = (%+v, %v), want Available=true CreditAmount=900", hint, ok)
		}
	})

	t.Run("businessaicode fetchQuotaStatus sends ?parent= and parses overageInfo", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var bizQuotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"biz-quota-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://businessaicode.googleapis.com/v1alpha:fetchQuotaStatus?parent=projects%2Fbiz-q-1":
				if got := req.Header.Get("X-Goog-User-Project"); got != "biz-q-1" {
					t.Fatalf("X-Goog-User-Project = %q, want biz-q-1", got)
				}
				bizQuotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"overageInfo":{"enabled":true}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-biz")
		auth.Attributes = map[string]string{
			"base_url":      "https://businessaicode.googleapis.com",
			"auth_mode":     "business_licensed_enterprise",
			"quota_project": "projects/biz-q-1",
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if bizQuotaCalls.Load() != 1 {
			t.Fatalf("bizQuotaCalls = %d, want 1", bizQuotaCalls.Load())
		}
		hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !ok || !hint.Known || !hint.Available {
			t.Fatalf("business overage credits hint = (%+v, %v), want Known=true Available=true", hint, ok)
		}
	})

	t.Run("scope-insufficient on fetchQuotaStatus stops without probing loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls, loadCalls atomic.Int32
		var totalCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			totalCalls.Add(1)
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"scoped-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"2000","minimumCreditAmountForUsage":"20"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-scope-fallback")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if totalCalls.Load() != 2 || quotaCalls.Load() != 1 || loadCalls.Load() != 0 {
			t.Errorf("calls total/quota/load = %d/%d/%d, want 2/1/0", totalCalls.Load(), quotaCalls.Load(), loadCalls.Load())
		}
		if hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth); ok && (hint.Known || hint.Available) {
			t.Errorf("refusal unexpectedly published a credits hint: %+v", hint)
		}
	})

	t.Run("v1internal mode makes zero v1alpha calls and sends FULL_ELIGIBILITY_CHECK to loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var loadCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
				t.Fatalf("v1internal mode must not call %s", req.URL.String())
			}
			if got := ojson.GetBytesNoCopy(body, "mode").String(); got != "FULL_ELIGIBILITY_CHECK" {
				t.Fatalf("loadCodeAssist mode = %q, want FULL_ELIGIBILITY_CHECK", got)
			}
			loadCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"500","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-v1internal-only")
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if loadCalls.Load() != 1 {
			t.Fatalf("loadCalls = %d, want 1", loadCalls.Load())
		}
	})

	t.Run("403 TOS_VIOLATION on fetchQuotaStatus stops without falling back to loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var quotaCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"tos-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected fallback call after TOS_VIOLATION: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makeCreditsAuth("quota-tos-stop")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		if quotaCalls.Load() != 1 {
			t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
		}
	})
}

func TestAntigravityAICodeBidirectionalCreditsAndNonEmptyAICodeErrorE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	var lastAICodeBody []byte
	var aicodeCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"bidir-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			aicodeCalls.Add(1)
			mu.Lock()
			lastAICodeBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	makeAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "proj-bidir",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	// 1) Filter enabledCreditTypes on an unmapped model with incoming credits ->
	// retracts synthesized aicode and emits top-level model.
	cfgFilterCredits := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{
			Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
			Params: []string{"enabledCreditTypes"},
		}}},
	}
	if _, err := NewAntigravityExecutor(cfgFilterCredits).Execute(ctx, makeAuth("bidir-filter"), cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); err != nil {
		t.Fatalf("Execute(filter credits) error: %v", err)
	}
	mu.Lock()
	if ojson.GetBytesNoCopy(lastAICodeBody, "aicode").Exists() {
		mu.Unlock()
		t.Fatalf("expected aicode retracted after enabledCreditTypes filtered: %s", string(lastAICodeBody))
	}
	if got := ojson.GetBytesNoCopy(lastAICodeBody, "model").String(); got != "gemini-2.5-flash" {
		mu.Unlock()
		t.Fatalf("model = %q, want gemini-2.5-flash (body=%s)", got, string(lastAICodeBody))
	}
	mu.Unlock()

	// 2) Override enabledCreditTypes: ["GOOGLE_ONE_AI"] on an unmapped model with NO incoming credits ->
	// activates fallback experience and emits aicode.enabledCredits, omitting model.
	cfgEnableCredits := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
			Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
		}}},
	}
	if _, err := NewAntigravityExecutor(cfgEnableCredits).Execute(ctx, makeAuth("bidir-enable"), cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); err != nil {
		t.Fatalf("Execute(override enable credits) error: %v", err)
	}
	mu.Lock()
	if ojson.GetBytesNoCopy(lastAICodeBody, "model").Exists() {
		mu.Unlock()
		t.Fatalf("model must be omitted when override enables GOOGLE_ONE_AI: %s", string(lastAICodeBody))
	}
	if got := ojson.GetBytesNoCopy(lastAICodeBody, "aicode.experience").String(); got != helps.AntigravityAICodeFallbackCreditExperience {
		mu.Unlock()
		t.Fatalf("aicode.experience = %q, want %q (body=%s)", got, helps.AntigravityAICodeFallbackCreditExperience, string(lastAICodeBody))
	}
	if got := ojson.GetBytesNoCopy(lastAICodeBody, "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
		mu.Unlock()
		t.Fatalf("aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(lastAICodeBody))
	}
	mu.Unlock()

	// 3) Filter aicode.experience when aicode.files remains -> returns explicit error and sends zero upstream calls.
	beforeCalls := aicodeCalls.Load()
	cfgFilterExp := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{
			Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
			Params: []string{"aicode.experience"},
		}}},
	}
	authFiles := makeAuth("bidir-files-err")
	authFiles.Attributes = map[string]string{"aicode_experience": "exp-mapped"}
	if _, err := NewAntigravityExecutor(cfgFilterExp).Execute(ctx, authFiles, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"aicode":{"files":[{"path":"main.go"}]},"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); err == nil || !strings.Contains(err.Error(), "aicode request requires a non-empty experience") {
		t.Fatalf("expected non-empty experience error when aicode.files remains, got: %v", err)
	}
	if aicodeCalls.Load() != beforeCalls {
		t.Fatalf("expected zero upstream calls on framing error, got %d extra", aicodeCalls.Load()-beforeCalls)
	}
}

func TestAntigravityAICodeAutoModePreprodOnlyActivation(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "auto-preprod-only",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-auto-preprod-only",
			"project_id":    "proj-preprod",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

	// 1) FlagsLoaded=false with Preprod=true must stay on v1internal.
	if mode, useAICode, usePreprod := resolveAntigravityAICodeTarget(cfg, auth, cliproxyauth.AntigravityModelSelection{
		AICodeFlagsLoaded:    false,
		AICodeJetskiEnabled:  false,
		AICodePreprodEnabled: true,
	}); mode != config.AntigravityAICodeEndpointModeAuto || useAICode || usePreprod {
		t.Fatalf("unloaded flags resolved to (%q, %v, %v), want (auto, false, false)", mode, useAICode, usePreprod)
	}

	// 2) FlagsLoaded=true, Jetski=false, Preprod=true must activate AICode on preprod
	// across resolveAntigravityAICodeTarget, ShouldPrepareRequestAuth, Execute, ExecuteStream, and credits refresh.
	var mu sync.Mutex
	var seenURLs []string
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		mu.Lock()
		seenURLs = append(seenURLs, req.URL.String())
		mu.Unlock()
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"preprod-narrow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:generateContent":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"preprod non-stream"}]},"finishReason":"STOP"}]}`)),
			}, nil
		case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"preprod stream\"}]},\"finishReason\":\"STOP\"}]}\n\n")),
			}, nil
		case "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchQuotaStatus":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"777","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL (expected preprod AICode only): %s", req.URL.String())
			return nil, nil
		}
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	// ShouldPrepareRequestAuth returns false (defers legacy project_id discovery)
	// when auto mode activates preprod-only AICode, even without project_id.
	authNoProj := auth.Clone()
	authNoProj.ID = "auto-preprod-only-noproj"
	delete(authNoProj.Metadata, "project_id")
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, authNoProj, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authNoProj, cfg),
	})
	if exec.ShouldPrepareRequestAuth(authNoProj) {
		t.Fatal("ShouldPrepareRequestAuth = true for auto preprod-only mode without project_id, want false (defer loadCodeAssist)")
	}
	authNoProjUnloaded := authNoProj.Clone()
	authNoProjUnloaded.ID = "auto-preprod-unloaded"
	if !exec.ShouldPrepareRequestAuth(authNoProjUnloaded) {
		t.Fatal("ShouldPrepareRequestAuth = false when flags are not loaded and project_id is missing, want true")
	}
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); err != nil {
		t.Fatalf("Execute(auto preprod-only) error: %v", err)
	}
	streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream(auto preprod-only) error: %v", errStream)
	}
	for ch := range streamRes.Chunks {
		if ch.Err != nil {
			t.Fatalf("stream chunk error: %v", ch.Err)
		}
	}
	exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")

	mu.Lock()
	joined := strings.Join(seenURLs, ",")
	mu.Unlock()
	for _, want := range []string{
		"https://preprod-aicode.sandbox.googleapis.com/v1alpha:generateContent",
		"https://preprod-aicode.sandbox.googleapis.com/v1alpha:streamGenerateContent?alt=sse",
		"https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchQuotaStatus",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected preprod URL %q in %v", want, seenURLs)
		}
	}
}

func TestAntigravitySubagentParentCascadeAndTopLevelLabelsE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	var seenBodies [][]byte
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		seenBodies = append(seenBodies, append([]byte(nil), body...))
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal}}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "subagent-top-labels",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-sub",
			"project_id":    "proj-sub",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}

	// 1) Establish parent turn to populate session cascade_id.
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen-high",
		Payload: []byte(`{"request":{"sessionId":"shared-sub-sess","contents":[{"role":"user","parts":[{"text":"parent"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); err != nil {
		t.Fatalf("parent Execute error: %v", err)
	}
	mu.Lock()
	parentCascade := ojson.GetBytesNoCopy(seenBodies[0], "request.labels.cascade_id").String()
	mu.Unlock()
	if parentCascade == "" {
		t.Fatal("expected non-empty parent cascade_id")
	}

	// 2) Subagent turn supplies flat top-level labels with parent_cascade_id only (no root_cascade_id, no cascade_id).
	// Top-level labels must be merged BEFORE ApplyAntigravityAgentEnvelope so parent_cascade_id is preserved,
	// requestType is promoted to custom_agent, top-level labels is removed, and synthesized cascade_id != parent_cascade_id.
	subPayload := `{"labels":{"parent_cascade_id":"` + parentCascade + `"},"request":{"sessionId":"shared-sub-sess","contents":[{"role":"user","parts":[{"text":"child"}]}]}}`
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen-high",
		Payload: []byte(subPayload),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); err != nil {
		t.Fatalf("subagent Execute error: %v", err)
	}

	mu.Lock()
	subBody := seenBodies[1]
	mu.Unlock()
	if got := ojson.GetBytesNoCopy(subBody, "requestType").String(); got != "custom_agent" {
		t.Fatalf("requestType = %q, want custom_agent (body=%s)", got, string(subBody))
	}
	if ojson.GetBytesNoCopy(subBody, "labels").Exists() {
		t.Fatalf("flat top-level labels must be canonicalized into request.labels: %s", string(subBody))
	}
	if got := ojson.GetBytesNoCopy(subBody, "request.labels.parent_cascade_id").String(); got != parentCascade {
		t.Fatalf("request.labels.parent_cascade_id = %q, want %q (body=%s)", got, parentCascade, string(subBody))
	}
	if gotChild := ojson.GetBytesNoCopy(subBody, "request.labels.cascade_id").String(); gotChild == "" || gotChild == parentCascade {
		t.Fatalf("subagent cascade_id = %q, want non-empty distinct from %q", gotChild, parentCascade)
	}
}

func TestAntigravityV1InternalDirectAndContinuationNeverLeakV1AlphaFields(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	var seenBodies [][]byte
	var legCount atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		seenBodies = append(seenBodies, append([]byte(nil), body...))
		mu.Unlock()
		switch {
		case strings.Contains(req.URL.String(), ":streamGenerateContent"):
			n := legCount.Add(1)
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"leg1 \"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"tok-leg-2\"}]}}\n\n")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"leg2\"}]},\"finishReason\":\"STOP\"}]}}\n\n")),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		}
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		Payload: config.PayloadConfig{
			// Even unscoped antigravity override rules setting v1alpha-only fields
			// must never leak onto v1internal wire payloads.
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
				Params: map[string]any{
					"parent":               "projects/should-not-leak",
					"entitlement.userTier": "tier-should-not-leak",
					"aicode.experience":    "exp-should-not-leak",
				},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "v1internal-no-leak",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-v1i",
			"project_id":    "proj-v1i",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}

	assertPureV1Internal := func(t *testing.T, label string, body []byte) {
		t.Helper()
		for _, forbidden := range []string{"parent", "request.parent", "entitlement", "request.entitlement", "aicode", "request.aicode"} {
			if ojson.GetBytesNoCopy(body, forbidden).Exists() {
				t.Fatalf("%s leaked v1alpha field %q: %s", label, forbidden, string(body))
			}
		}
	}

	// 1) Direct v1internal non-stream with incoming v1alpha fields.
	dirtyPayload := []byte(`{"parent":"projects/in-1","entitlement":{"userTier":"in-tier"},"aicode":{"experience":"in-exp"},"request":{"parent":"projects/in-2","entitlement":{"userTier":"in-tier-2"},"aicode":{"experience":"in-exp-2"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: dirtyPayload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); err != nil {
		t.Fatalf("direct v1internal Execute error: %v", err)
	}
	// 2) Direct compact continuation request on v1internal with incoming v1alpha fields.
	compactPayload := []byte(`{"parent":"projects/in-c","entitlement":{"userTier":"in-c"},"aicode":{"experience":"in-c"},"request":{"continuationToken":"compact-tok-1","contents":[{"role":"user","parts":[{"text":"resume"}]}]}}`)
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: compactPayload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); err != nil {
		t.Fatalf("compact continuation Execute error: %v", err)
	}
	// 3) Streaming multi-leg continuation (leg 1 + leg 2) on v1internal.
	// Use ResponseFormat: FormatOpenAI so the executor resumes leg 2 internally.
	streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"parent":"projects/in-s","entitlement":{"userTier":"in-s"},"aicode":{"experience":"in-s"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatOpenAI, Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream error: %v", errStream)
	}
	for ch := range streamRes.Chunks {
		if ch.Err != nil {
			t.Fatalf("stream chunk error: %v", ch.Err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenBodies) != 4 {
		t.Fatalf("expected 4 v1internal requests (direct + compact + stream leg1 + stream leg2), got %d", len(seenBodies))
	}
	assertPureV1Internal(t, "direct v1internal", seenBodies[0])
	assertPureV1Internal(t, "compact continuation", seenBodies[1])
	assertPureV1Internal(t, "stream leg1", seenBodies[2])
	assertPureV1Internal(t, "stream leg2", seenBodies[3])
	if got := ojson.GetBytesNoCopy(seenBodies[3], "request.continuationToken").String(); got != "tok-leg-2" {
		t.Fatalf("stream leg2 continuationToken = %q, want tok-leg-2", got)
	}
}

func TestAntigravityAICodeCreditsProbeIsolatedTransportAndContextPolicy(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("probe client uses dedicated proxy-aware HTTP/1.1 no-ALPN transport with ErrUseLastResponse", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.ProxyURL = "http://127.0.0.1:18080"
		auth := &cliproxyauth.Auth{ID: "probe-transport-iso", Provider: "antigravity"}

		sharedClient := newAntigravityHTTPClient(context.Background(), cfg, auth, 0)
		probeClient, cleanup := newAntigravityAICodeCreditsProbeHTTPClient(context.Background(), cfg, auth)
		defer cleanup()

		probeTr, ok := probeClient.Transport.(*http.Transport)
		if !ok || probeTr == nil {
			t.Fatalf("probeClient.Transport = %T, want non-nil *http.Transport", probeClient.Transport)
		}
		if sharedTr, okShared := sharedClient.Transport.(*http.Transport); okShared && sharedTr == probeTr {
			t.Fatal("probeClient must not share *http.Transport with inference client")
		}
		if probeTr.ForceAttemptHTTP2 {
			t.Fatal("probeClient transport must keep ForceAttemptHTTP2=false (HTTP/1.1)")
		}
		if probeTr.TLSNextProto == nil || len(probeTr.TLSNextProto) != 0 {
			t.Fatalf("probeClient transport must disable ALPN HTTP/2 (TLSNextProto=%v)", probeTr.TLSNextProto)
		}
		if probeTr.MaxIdleConnsPerHost != -1 {
			t.Fatalf("probeClient MaxIdleConnsPerHost = %d, want -1", probeTr.MaxIdleConnsPerHost)
		}
		if probeClient.CheckRedirect == nil || probeClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Fatal("probeClient.CheckRedirect must return http.ErrUseLastResponse")
		}
		if probeTr.Proxy == nil {
			t.Fatal("probeClient transport must preserve proxy configuration")
		}
		testReq, _ := http.NewRequest(http.MethodGet, "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus", nil)
		proxyURL, errProxy := probeTr.Proxy(testReq)
		if errProxy != nil || proxyURL == nil || proxyURL.String() != "http://127.0.0.1:18080" {
			t.Fatalf("probeClient proxy = (%v, %v), want http://127.0.0.1:18080", proxyURL, errProxy)
		}
	})

	t.Run("token acquisition is bounded while fetchQuotaStatus has no deadline and cancels on superseding", func(t *testing.T) {
		var tokenHadDeadline atomic.Bool
		var quotaHadDeadline atomic.Bool
		quotaStarted := make(chan struct{}, 1)
		quotaCanceled := make(chan struct{}, 1)

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				_, hasDeadline := req.Context().Deadline()
				tokenHadDeadline.Store(hasDeadline)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"iso-probe-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				_, hasDeadline := req.Context().Deadline()
				quotaHadDeadline.Store(hasDeadline)
				select {
				case quotaStarted <- struct{}{}:
				default:
				}
				<-req.Context().Done()
				select {
				case quotaCanceled <- struct{}{}:
				default:
				}
				return nil, req.Context().Err()
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		authOld := &cliproxyauth.Auth{
			ID:                "probe-ctx-policy-" + t.Name(),
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-probe-old",
				"project_id":    "proj-probe",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.queueAntigravityCreditsRefresh(ctx, authOld, "broad-tok", antigravityCreditsHintRefreshTimeout)

		select {
		case <-quotaStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fetchQuotaStatus to start")
		}
		if !tokenHadDeadline.Load() {
			t.Fatal("expected credential acquisition (/token) to have a bounded timeout deadline")
		}
		if quotaHadDeadline.Load() {
			t.Fatal("expected post-connection v1alpha:fetchQuotaStatus request context to have NO timeout deadline")
		}

		// Superseding with a newer auth scope must cancel the in-flight fetchQuotaStatus request immediately.
		authNew := authOld.Clone()
		authNew.RegistrationEpoch = 2
		authNew.Metadata["refresh_token"] = "rt-probe-new"
		_, _ = advanceAntigravityCreditsRefreshRegistry(authNew, false)

		select {
		case <-quotaCanceled:
		case <-time.After(5 * time.Second):
			t.Fatal("expected superseding task to cancel in-flight fetchQuotaStatus immediately")
		}
	})
}

func TestAntigravityAICodeDarkLaunchQuotaStatusShadowOnly(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var loadCalls, quotaCalls atomic.Int32
	shadowSawRequest := make(chan struct{}, 1)
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			loadCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"0","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			quotaCalls.Add(1)
			select {
			case shadowSawRequest <- struct{}{}:
			default:
			}
			// Return a conflicting positive balance from shadow probe; must NEVER mutate production state.
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"9999","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "shadow-only-quota",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-shadow-only",
			"project_id":    "proj-shadow",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: false,
			helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
	select {
	case <-shadowSawRequest:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for decoupled shadow fetchQuotaStatus probe")
	}
	if rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth)); okState {
		if st, okCast := rawState.(*antigravityCreditsHintRefreshState); okCast && st != nil {
			st.mu.Lock()
			doneCh := st.shadowDone
			st.mu.Unlock()
			if doneCh != nil {
				select {
				case <-doneCh:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for decoupled shadow probe completion")
				}
			}
		}
	}
	if loadCalls.Load() != 1 || quotaCalls.Load() != 1 {
		t.Fatalf("loadCalls=%d quotaCalls=%d, want 1/1 (authoritative loadCodeAssist + shadow fetchQuotaStatus)", loadCalls.Load(), quotaCalls.Load())
	}
	hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !ok || !hint.Known || hint.Available || hint.CreditAmount != 0 {
		t.Fatalf("shadow probe mutated production credits hint: (%+v, %v), want Available=false CreditAmount=0 from loadCodeAssist", hint, ok)
	}
	avail, errBal := antigravityAuthHasCreditsRequired(ctx, auth)
	if errBal != nil || avail {
		t.Fatalf("antigravityAuthHasCreditsRequired = (%v, %v), want (false, nil)", avail, errBal)
	}
}

func TestAntigravityCreditsExactInt64ComparisonAndPersistence(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	// 9007199254740992 (2^53) and 9007199254740993 (2^53 + 1) collapse to the
	// same float64 value (9007199254740992.0). Exact int64 comparison must report
	// unavailable when balance < min both immediately and after cache/Home KV reload.
	const (
		belowMin = "9007199254740992"
		exactMin = "9007199254740993"
	)

	runCase := func(t *testing.T, name string, useHomeKV bool, creditStr, minStr string, wantAvail bool) {
		t.Run(name, func(t *testing.T) {
			if useHomeKV {
				kv := newFakeAntigravityKVClient()
				useFakeAntigravityKVClient(t, kv, true, nil)
			}
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					_, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"int64-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"` + creditStr + `","minimumUsableCreditAmount":"` + minStr + `"}]}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})
			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "exact-int64-" + name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-" + name,
					"project_id":    "proj-int64",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")

			hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !ok || !hint.Known || hint.Available != wantAvail {
				t.Fatalf("immediate hint = (%+v, %v), want Known=true Available=%v", hint, ok, wantAvail)
			}
			// Clear the hint so antigravityAuthHasCreditsRequired must reload the
			// persisted balance from in-memory cache or Home KV and recompute availability.
			if useHomeKV {
				if hintKey := cliproxyauth.AntigravityCreditsHintKVKey(auth); hintKey != "" {
					if kvClient, homeMode, errClient := currentAntigravityKVClient(); homeMode && errClient == nil && kvClient != nil {
						_, _ = kvClient.KVDel(ctx, hintKey)
					}
				}
			}
			cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{})

			reloadedAvail, errReload := antigravityAuthHasCreditsRequired(ctx, auth)
			if errReload != nil || reloadedAvail != wantAvail {
				t.Fatalf("reloaded antigravityAuthHasCreditsRequired = (%v, %v), want (%v, nil)", reloadedAvail, errReload, wantAvail)
			}
			hintAfterReload, okAfter := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !okAfter || !hintAfterReload.Known || hintAfterReload.Available != wantAvail {
				t.Fatalf("post-reload hint = (%+v, %v), want Available=%v", hintAfterReload, okAfter, wantAvail)
			}
		})
	}

	runCase(t, "in_memory_below_min_2pow53", false, belowMin, exactMin, false)
	runCase(t, "in_memory_exact_min_2pow53_plus_1", false, exactMin, exactMin, true)
	runCase(t, "home_kv_below_min_2pow53", true, belowMin, exactMin, false)
	runCase(t, "home_kv_exact_min_2pow53_plus_1", true, exactMin, exactMin, true)

	// Also verify v1internal loadCodeAssist path preserves exact int64 comparison across reload.
	t.Run("loadCodeAssist_below_min_2pow53", func(t *testing.T) {
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"` + belowMin + `","minimumCreditAmountForUsage":"` + exactMin + `"}]}}`)),
			}, nil
		})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "exact-int64-loadcodeassist",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-lca",
				"project_id":    "proj-lca",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
		cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{})
		if avail, err := antigravityAuthHasCreditsRequired(ctx, auth); err != nil || avail {
			t.Fatalf("loadCodeAssist reloaded availability = (%v, %v), want (false, nil)", avail, err)
		}
	})
}

func TestAntigravityV1InternalAnd403FallbackEnabledCreditTypesRulesE2E(t *testing.T) {
	makeAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "proj-ect-fb",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	cases := []struct {
		name    string
		payload config.PayloadConfig
	}{
		{
			name: "filter enabledCreditTypes blocks credits on both v1alpha and 403 v1internal fallback",
			payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: []string{"enabledCreditTypes"},
				}},
			},
		},
		{
			name: "override enabledCreditTypes empty blocks credits on both v1alpha and 403 v1internal fallback",
			payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: map[string]any{"enabledCreditTypes": []any{}},
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			var mu sync.Mutex
			var seenV1AlphaBody []byte
			var seenV1InternalBody []byte
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(req.Body)
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"ect-fb-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:generateContent":
					mu.Lock()
					seenV1AlphaBody = append([]byte(nil), body...)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
					mu.Lock()
					seenV1InternalBody = append([]byte(nil), body...)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback ok"}]},"finishReason":"STOP"}]}}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})
			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				Payload:     tc.payload,
			}
			exec := NewAntigravityExecutor(cfg)
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			auth := makeAuth("ect-fb-" + tc.name)
			if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-2.5-flash",
				Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec != nil {
				t.Fatalf("Execute() error: %v", errExec)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(seenV1AlphaBody) == 0 || len(seenV1InternalBody) == 0 {
				t.Fatalf("expected both v1alpha and v1internal requests, got len=(%d, %d)", len(seenV1AlphaBody), len(seenV1InternalBody))
			}
			for _, forbidden := range []string{"aicode.enabledCredits", "enabledCreditTypes", "request.enabledCreditTypes"} {
				if ojson.GetBytesNoCopy(seenV1AlphaBody, forbidden).Exists() {
					t.Fatalf("first v1alpha wire body unexpectedly contains %q: %s", forbidden, string(seenV1AlphaBody))
				}
			}
			for _, forbidden := range []string{"enabledCreditTypes", "request.enabledCreditTypes", "aicode.enabledCredits"} {
				if ojson.GetBytesNoCopy(seenV1InternalBody, forbidden).Exists() {
					t.Fatalf("403 v1internal fallback wire body re-enabled %q: %s", forbidden, string(seenV1InternalBody))
				}
			}
		})
	}

	t.Run("direct v1internal honors Override enabledCreditTypes without leaking request.enabledCreditTypes", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var seenBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
				}},
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		if _, errExec := NewAntigravityExecutor(cfg).Execute(ctx, makeAuth("ect-direct-enable"), cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec != nil {
			t.Fatalf("Execute(direct override enable) error: %v", errExec)
		}
		if got := ojson.GetBytesNoCopy(seenBody, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
			t.Fatalf("direct v1internal enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(seenBody))
		}
		if ojson.GetBytesNoCopy(seenBody, "request.enabledCreditTypes").Exists() {
			t.Fatalf("direct v1internal wire body leaked request.enabledCreditTypes: %s", string(seenBody))
		}
	})
}

func TestAntigravityAICodeFilterAICodeWithOverrideCreditsConsistentErrorE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var inferenceCalls atomic.Int32
	var mu sync.Mutex
	var lastAICodeBody []byte
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"filter-consist-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			inferenceCalls.Add(1)
			mu.Lock()
			lastAICodeBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	makeAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-" + id,
				"project_id":    "proj-fc",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	// 1) Original request with GOOGLE_ONE_AI credits + Filter: ["aicode"] -> 400 error, zero inference calls.
	cfgOrigFilter := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
				Params: []string{"aicode"},
			}},
		},
	}
	_, errOrig := NewAntigravityExecutor(cfgOrigFilter).Execute(ctx, makeAuth("fc-orig"), cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
	if errOrig == nil || !strings.Contains(errOrig.Error(), "aicode request requires a non-empty experience") {
		t.Fatalf("original credits + Filter[aicode] err = %v, want non-empty experience error", errOrig)
	}

	// 2) No initial credits + Override: {"enabledCreditTypes": ["GOOGLE_ONE_AI"]} + Filter: ["aicode"] ->
	// exact same rejection error and zero inference calls (never reconstructs filtered aicode).
	cfgOverrideFilter := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
				Params: []string{"aicode"},
			}},
		},
	}
	_, errOverride := NewAntigravityExecutor(cfgOverrideFilter).Execute(ctx, makeAuth("fc-override"), cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
	if errOverride == nil || errOverride.Error() != errOrig.Error() {
		t.Fatalf("override credits + Filter[aicode] err = %v, want identical error %q", errOverride, errOrig.Error())
	}
	if inferenceCalls.Load() != 0 {
		t.Fatalf("expected zero upstream inference calls on Filter[aicode]+credits errors, got %d", inferenceCalls.Load())
	}

	// 3) No credits + Filter: ["aicode"] -> cleanly emits top-level model.
	if _, errNoCredits := NewAntigravityExecutor(cfgOrigFilter).Execute(ctx, makeAuth("fc-nocredits"), cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errNoCredits != nil {
		t.Fatalf("no credits + Filter[aicode] error: %v", errNoCredits)
	}
	mu.Lock()
	defer mu.Unlock()
	if ojson.GetBytesNoCopy(lastAICodeBody, "aicode").Exists() {
		t.Fatalf("filtered aicode was emitted on wire: %s", string(lastAICodeBody))
	}
	if got := ojson.GetBytesNoCopy(lastAICodeBody, "model").String(); got != "gemini-2.5-flash" {
		t.Fatalf("model = %q, want gemini-2.5-flash (body=%s)", got, string(lastAICodeBody))
	}
}

func TestAntigravityAICodeSlowQuotaStatus403FallbackUsesNonExpiredContext(t *testing.T) {
	resetAntigravityAICodeCaches()
	resetAntigravityCreditsRetryState()
	t.Cleanup(func() {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	synctest.Test(t, func(t *testing.T) {
		var quotaCalls, loadCalls atomic.Int32
		var loadCtxErr error
		var loadHadDeadline atomic.Bool
		quotaEntered := make(chan struct{}, 1)
		releaseQuota := make(chan struct{})
		var releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(releaseQuota) }) }
		defer closeRelease()

		auth := &cliproxyauth.Auth{
			ID:                "slow-quota-403-fallback",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-slow-quota-403",
				"project_id":    "proj-slow-403",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"slow-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				quotaCalls.Add(1)
				select {
				case quotaEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseQuota:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				loadCtxErr = req.Context().Err()
				_, hasDeadline := req.Context().Deadline()
				loadHadDeadline.Store(hasDeadline)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"2500","minimumCreditAmountForUsage":"25"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.queueAntigravityCreditsRefresh(ctx, auth, "broad-tok", antigravityCreditsHintRefreshTimeout)

		<-quotaEntered
		// Advance virtual bubble clock beyond the initial 5s refreshCtx timeout
		// while fetchQuotaStatus is still in flight.
		timer := time.NewTimer(antigravityCreditsHintRefreshTimeout + time.Second)
		defer timer.Stop()
		<-timer.C
		synctest.Wait()

		rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth))
		if !okState {
			t.Fatal("expected refresh state registered for auth")
		}
		state := rawState.(*antigravityCreditsHintRefreshState)
		state.mu.Lock()
		task := state.task
		state.mu.Unlock()
		if task == nil || task.ctx == nil || task.ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("expected initial 5s refreshCtx to have expired before 403 fallback started, got task=%v err=%v", task, func() error {
				if task != nil && task.ctx != nil {
					return task.ctx.Err()
				}
				return nil
			}())
		}
		if !task.isActive() {
			t.Fatal("expected task.isActive()=true while v1alpha probe and fallback remain active on taskCtx")
		}

		// Release fetchQuotaStatus to return 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT;
		// fallback loadCodeAssist must still reach upstream on cancel-only taskCtx.
		closeRelease()
		synctest.Wait()

		if quotaCalls.Load() != 1 || loadCalls.Load() != 1 {
			t.Fatalf("quotaCalls=%d loadCalls=%d, want 1/1", quotaCalls.Load(), loadCalls.Load())
		}
		if loadCtxErr != nil {
			t.Fatalf("fallback loadCodeAssist received expired/canceled context: %v", loadCtxErr)
		}
		if loadHadDeadline.Load() {
			t.Fatal("fallback loadCodeAssist must run on cancel-only taskCtx without a 5s deadline")
		}
		hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !ok || !hint.Known || !hint.Available || hint.CreditAmount != 2500 {
			t.Fatalf("fallback credits hint = (%+v, %v), want Available=true CreditAmount=2500", hint, ok)
		}
	})
}

func TestAntigravityAICodeDarkLaunchShadowDecoupledFromStateTask(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var loadCalls, quotaCalls atomic.Int32
	shadowEntered := make(chan struct{}, 1)
	releaseShadow := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseShadow) }) }
	t.Cleanup(closeRelease)

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-decoupled-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			callNum := loadCalls.Add(1)
			amt := "100"
			if callNum >= 2 {
				amt = "500"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"` + amt + `","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			quotaCalls.Add(1)
			select {
			case shadowEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseShadow:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"9999","minimumUsableCreditAmount":"10"}]}`)),
				}, nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "shadow-decoupled-auth",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-shadow-decoupled",
			"project_id":    "proj-shadow-dec",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: false,
			helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	// 1) First authoritative refresh completes promptly and launches decoupled shadow probe.
	exec.queueAntigravityCreditsRefresh(ctx, auth, "broad-tok", antigravityCreditsHintRefreshTimeout)
	select {
	case <-shadowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shadow fetchQuotaStatus probe to start")
	}

	rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth))
	if !okState {
		t.Fatal("expected refresh state registered for auth")
	}
	state := rawState.(*antigravityCreditsHintRefreshState)
	state.mu.Lock()
	task1 := state.task
	shadowDone := state.shadowDone
	state.mu.Unlock()
	if task1 != nil {
		select {
		case <-task1.done:
		case <-time.After(5 * time.Second):
			t.Fatal("authoritative task 1 blocked on hung shadow probe")
		}
	}
	state.mu.Lock()
	if state.task != nil {
		state.mu.Unlock()
		t.Fatal("state.task must be released while shadow probe is still blocked")
	}
	if !state.shadowInFlight || shadowDone == nil {
		state.mu.Unlock()
		t.Fatal("expected shadowInFlight=true while shadow probe is blocked")
	}
	// Clear rate-limit timestamp so a second authoritative refresh can run immediately.
	state.lastAttempt = time.Time{}
	state.mu.Unlock()

	// 2) While shadow probe #1 is STILL blocked, a second authoritative refresh MUST succeed via loadCodeAssist
	// and duplicate shadow probes must be deduplicated.
	exec.queueAntigravityCreditsRefresh(ctx, auth, "broad-tok", antigravityCreditsHintRefreshTimeout)
	state.mu.Lock()
	task2 := state.task
	state.mu.Unlock()
	if task2 != nil {
		select {
		case <-task2.done:
		case <-time.After(5 * time.Second):
			t.Fatal("second authoritative refresh did not complete while shadow probe was blocked")
		}
	}
	if loadCalls.Load() != 2 {
		t.Fatalf("loadCalls = %d, want 2 (second authoritative refresh must not be blocked by hung shadow)", loadCalls.Load())
	}
	if quotaCalls.Load() != 1 {
		t.Fatalf("quotaCalls = %d, want 1 (duplicate shadow probe must be deduplicated)", quotaCalls.Load())
	}
	hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 500 {
		t.Fatalf("second authoritative credits hint = (%+v, %v), want CreditAmount=500", hint, okHint)
	}

	// 3) Unblock shadow probe cleanly and verify slot cleanup without mutating production balance.
	closeRelease()
	select {
	case <-shadowDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shadow probe to exit after unblock")
	}
	state.mu.Lock()
	stillInFlight := state.shadowInFlight
	state.mu.Unlock()
	if stillInFlight {
		t.Fatal("expected shadowInFlight=false after shadow probe exited")
	}
	hintAfter, okAfter := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !okAfter || !hintAfter.Known || !hintAfter.Available || hintAfter.CreditAmount != 500 {
		t.Fatalf("shadow probe mutated production credits hint after unblock: (%+v, %v), want CreditAmount=500", hintAfter, okAfter)
	}
}

func TestAntigravityAICodeDarkLaunchShadowHonors403TOSViolation(t *testing.T) {
	resetAntigravityAICodeCaches()
	resetAntigravityCreditsRetryState()
	t.Cleanup(func() {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var loadCalls, quotaCalls atomic.Int32
	shadowEntered := make(chan struct{}, 1)
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"shadow-tos-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			loadCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"300","minimumCreditAmountForUsage":"10"}]}}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			quotaCalls.Add(1)
			select {
			case shadowEntered <- struct{}{}:
			default:
			}
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(antigravityTOSBody)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity: config.AntigravityConfig{
			AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto,
			TOSPauseWindow:     "1h",
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "shadow-tos-violation",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-shadow-tos",
			"project_id":    "proj-shadow-tos",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:  false,
			cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint: false,
			helps.AntigravityAICodeFlagDarkLaunchQuotaStatus:     true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	if antigravityInTOSPause(cfg, auth) {
		t.Fatal("antigravityInTOSPause() = true before shadow probe")
	}
	exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
	select {
	case <-shadowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shadow probe to hit fetchQuotaStatus")
	}
	if rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth)); okState {
		if st, okCast := rawState.(*antigravityCreditsHintRefreshState); okCast && st != nil {
			st.mu.Lock()
			doneCh := st.shadowDone
			st.mu.Unlock()
			if doneCh != nil {
				select {
				case <-doneCh:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for shadow TOS probe completion")
				}
			}
		}
	}

	if loadCalls.Load() != 1 || quotaCalls.Load() != 1 {
		t.Fatalf("loadCalls=%d quotaCalls=%d, want 1/1", loadCalls.Load(), quotaCalls.Load())
	}
	if antigravityInTOSPause(cfg, auth) {
		t.Fatal("dark-launch shadow probe 403 TOS_VIOLATION must NOT mutate production pool TOS pause state")
	}
	hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
	if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 300 {
		t.Fatalf("shadow TOS probe mutated production credits hint: (%+v, %v), want Available=true CreditAmount=300 from loadCodeAssist", hint, okHint)
	}

	// Authoritative v1alpha fetchQuotaStatus 403 TOS_VIOLATION MUST still arm the protection pause.
	authCfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity: config.AntigravityConfig{
			AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			TOSPauseWindow:     "1h",
		},
	}
	authExec := NewAntigravityExecutor(authCfg)
	authExec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
	if !antigravityInTOSPause(authCfg, auth) {
		t.Fatal("expected authoritative v1alpha 403 TOS_VIOLATION to arm production protection pause")
	}
}

func TestAntigravityCountTokensStripsAICodeFieldsEvenWithOverride(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var capturedBody []byte
	var capturedPath string
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		capturedPath = req.URL.Path
		capturedBody, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"totalTokens":42}`)),
		}, nil
	})
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
				Params: map[string]any{
					"parent":                       "projects/override-leak",
					"entitlement.userTier":         "tier-override-leak",
					"aicode.experience":            "exp-override-leak",
					"enabledCreditTypes":           []any{"GOOGLE_ONE_AI"},
					"enabled_credit_types":         []any{"GOOGLE_ONE_AI"},
					"generationConfig.temperature": 0.3,
				},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "count-tokens-strip-aicode",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-ct-strip",
			"project_id":    "proj-ct",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	inPayload := []byte(`{"parent":"projects/in-top","entitlement":{"userTier":"in-top"},"aicode":{"experience":"in-top"},"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"parent":"projects/in-req","entitlement":{"userTier":"in-req"},"aicode":{"experience":"in-req"},"enabledCreditTypes":["GOOGLE_ONE_AI"],"contents":[{"role":"user","parts":[{"text":"hello count tokens"}]}]}}`)
	resp, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: inPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatGemini,
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error: %v", errCount)
	}
	if capturedPath != antigravityCountTokensPath {
		t.Fatalf("capturedPath = %q, want %q", capturedPath, antigravityCountTokensPath)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "totalTokens").Int(); got != 42 {
		t.Fatalf("CountTokens response totalTokens = %d, want 42 (resp=%s)", got, string(resp.Payload))
	}
	for _, forbidden := range []string{
		"parent", "request.parent",
		"entitlement", "request.entitlement",
		"aicode", "request.aicode",
		"enabledCreditTypes", "request.enabledCreditTypes",
		"enabled_credit_types", "request.enabled_credit_types",
	} {
		if ojson.GetBytesNoCopy(capturedBody, forbidden).Exists() {
			t.Fatalf("v1internal:countTokens leaked forbidden field %q: %s", forbidden, string(capturedBody))
		}
	}
	if got := ojson.GetBytesNoCopy(capturedBody, "request.generationConfig.temperature").Float(); got != 0.3 {
		t.Fatalf("expected legitimate override temperature=0.3 preserved, got %v (body=%s)", got, string(capturedBody))
	}
}

func TestAntigravityAICodeCrossAliasCreditsFilterE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	cases := []struct {
		name           string
		model          string
		overrideKey    string
		filterKey      string
		wantExperience string
	}{
		{
			name:           "mapped Override enabledCreditTypes + Filter aicode.enabledCredits",
			model:          "gemini-2.5-pro",
			overrideKey:    "enabledCreditTypes",
			filterKey:      "aicode.enabledCredits",
			wantExperience: "antigravity",
		},
		{
			name:           "unmapped Override enabledCreditTypes + Filter aicode.enabledCredits",
			model:          "gemini-unmapped-cross-1",
			overrideKey:    "enabledCreditTypes",
			filterKey:      "aicode.enabledCredits",
			wantExperience: "",
		},
		{
			name:           "mapped Override aicode.enabledCredits + Filter enabledCreditTypes",
			model:          "gemini-2.5-pro",
			overrideKey:    "aicode.enabledCredits",
			filterKey:      "enabledCreditTypes",
			wantExperience: "antigravity",
		},
		{
			name:           "unmapped Override aicode.enabledCredits + Filter enabledCreditTypes",
			model:          "gemini-unmapped-cross-2",
			overrideKey:    "aicode.enabledCredits",
			filterKey:      "enabledCreditTypes",
			wantExperience: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			var capturedBody []byte
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(req.Body)
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-cross-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:generateContent":
					capturedBody = body
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				Payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: tc.model, Protocol: "antigravity"}},
						Params: map[string]any{tc.overrideKey: []any{"GOOGLE_ONE_AI"}},
					}},
					Filter: []config.PayloadFilterRule{{
						Models: []config.PayloadModelRule{{Name: tc.model, Protocol: "antigravity"}},
						Params: []string{tc.filterKey},
					}},
				},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "cross-alias-" + tc.model,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-cross-alias",
					"project_id":    "proj-cross",
					"paid_tier":     "g1-pro-tier",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			if tc.wantExperience != "" {
				cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{tc.model: tc.model}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
					Experiences: map[string]string{tc.model: tc.wantExperience},
				})
			}

			_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   tc.model,
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatGemini,
			})
			if errExec != nil {
				t.Fatalf("Execute() error: %v", errExec)
			}
			if ojson.GetBytesNoCopy(capturedBody, "aicode.enabledCredits").Exists() || ojson.GetBytesNoCopy(capturedBody, "enabledCreditTypes").Exists() {
				t.Fatalf("paid credits leaked despite cross-alias filter: %s", string(capturedBody))
			}
			if tc.wantExperience != "" {
				if got := ojson.GetBytesNoCopy(capturedBody, "aicode.experience").String(); got != tc.wantExperience {
					t.Fatalf("aicode.experience = %q, want %q (body=%s)", got, tc.wantExperience, string(capturedBody))
				}
			} else {
				if ojson.GetBytesNoCopy(capturedBody, "aicode").Exists() || ojson.GetBytesNoCopy(capturedBody, "model").String() != tc.model {
					t.Fatalf("expected top-level model %q without aicode: %s", tc.model, string(capturedBody))
				}
			}
		})
	}
}

func TestAntigravity403FallbackHonorsAICodeEnabledCreditsFilterE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	const denial = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
	var v1AlphaBody []byte
	var totalCalls atomic.Int32
	var deny atomic.Bool
	deny.Store(true)
	var v1AlphaCalls, v1InternalCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		totalCalls.Add(1)
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-filter-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			v1AlphaCalls.Add(1)
			v1AlphaBody = body
			if deny.Load() {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(denial)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
			v1InternalCalls.Add(1)
			return nil, fmt.Errorf("unexpected v1internal generation")
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits"},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "fb-filter-aicode-ec",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-fb-aicode-ec",
			"project_id":    "proj-fb-aicode-ec",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	ctx = cliproxyauth.WithAntigravityCredits(ctx)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello fallback"}]}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}
	_, errExec := exec.Execute(ctx, auth, req, opts)
	var refusal interface{ StatusCode() int }
	if !errors.As(errExec, &refusal) || refusal.StatusCode() != http.StatusForbidden || errExec.Error() != denial {
		t.Errorf("first Execute() error = %v, want original 403 denial", errExec)
	}
	if totalCalls.Load() != 3 || v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 0 {
		t.Errorf("calls total=%d v1alpha=%d v1internal=%d, want 3/1/0 (token, quota, denial)", totalCalls.Load(), v1AlphaCalls.Load(), v1InternalCalls.Load())
	}

	// A separate authorized request must still apply the configured payload rules.
	deny.Store(false)
	response, errExec := exec.Execute(ctx, auth, req, opts)
	if errExec != nil || !strings.Contains(string(response.Payload), "ok") {
		t.Fatalf("independent Execute() = (%s, %v), want success", response.Payload, errExec)
	}
	if v1AlphaCalls.Load() != 2 || v1InternalCalls.Load() != 0 {
		t.Fatalf("generation calls v1alpha=%d v1internal=%d, want 2/0", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
	if ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits").Exists() || ojson.GetBytesNoCopy(v1AlphaBody, "enabledCreditTypes").Exists() {
		t.Fatalf("v1alpha attempt leaked credits despite Filter[aicode.enabledCredits]: %s", string(v1AlphaBody))
	}
}

func TestAntigravity403FallbackHonorsOverrideAICodeEnabledCreditsEmptyE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	const denial = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
	var v1AlphaBody []byte
	var totalCalls atomic.Int32
	var deny atomic.Bool
	deny.Store(true)
	var v1AlphaCalls, v1InternalCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		totalCalls.Add(1)
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-override-empty-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			v1AlphaCalls.Add(1)
			mu.Lock()
			v1AlphaBody = append([]byte(nil), body...)
			mu.Unlock()
			if deny.Load() {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(denial)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
			v1InternalCalls.Add(1)
			return nil, fmt.Errorf("unexpected v1internal generation")
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: map[string]any{"aicode.enabledCredits": []any{}},
				},
				{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
				},
			},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "fb-override-aicode-ec-empty",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-fb-override-empty",
			"project_id":    "proj-fb-override-empty",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	paidCtx := cliproxyauth.WithAntigravityCredits(ctx)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello fallback override empty"}]}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}
	_, errExec := exec.Execute(paidCtx, auth, req, opts)
	var refusal interface{ StatusCode() int }
	if !errors.As(errExec, &refusal) || refusal.StatusCode() != http.StatusForbidden || errExec.Error() != denial {
		t.Errorf("first Execute() error = %v, want original 403 denial", errExec)
	}
	if totalCalls.Load() != 3 || v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 0 {
		t.Errorf("calls total=%d v1alpha=%d v1internal=%d, want 3/1/0 (token, quota, denial)", totalCalls.Load(), v1AlphaCalls.Load(), v1InternalCalls.Load())
	}

	// A separate authorized request must still apply the configured payload rules.
	deny.Store(false)
	response, errExec := exec.Execute(paidCtx, auth, req, opts)
	if errExec != nil || !strings.Contains(string(response.Payload), "ok") {
		t.Fatalf("independent Execute() = (%s, %v), want success", response.Payload, errExec)
	}
	if v1AlphaCalls.Load() != 2 || v1InternalCalls.Load() != 0 {
		t.Fatalf("generation calls v1alpha=%d v1internal=%d, want 2/0", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
	if strings.Contains(string(v1AlphaBody), "enabledCredits") || strings.Contains(string(v1AlphaBody), "enabledCreditTypes") {
		t.Fatalf("v1alpha attempt leaked credits despite Override[aicode.enabledCredits=[]]: %s", string(v1AlphaBody))
	}

	// Explicit user configuration still authorizes billing on a normal request.
	req.Model = "gemini-2.5-flash"
	if _, errPaid := exec.Execute(ctx, auth, req, opts); errPaid != nil {
		t.Fatalf("explicitly billed Execute() error = %v", errPaid)
	}
	if v1AlphaCalls.Load() != 3 || v1InternalCalls.Load() != 0 {
		t.Errorf("generation calls v1alpha=%d v1internal=%d, want 3/0", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
	if got := ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
		t.Errorf("explicit aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI", got)
	}
}

func TestAntigravity403FallbackHonorsFilterAICodeEnabledCreditsIndexZeroE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	const denial = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
	var v1AlphaBody []byte
	var totalCalls atomic.Int32
	var deny atomic.Bool
	deny.Store(true)
	var v1AlphaCalls, v1InternalCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		totalCalls.Add(1)
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-filter-idx0-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			v1AlphaCalls.Add(1)
			mu.Lock()
			v1AlphaBody = append([]byte(nil), body...)
			mu.Unlock()
			if deny.Load() {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(denial)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
			v1InternalCalls.Add(1)
			return nil, fmt.Errorf("unexpected v1internal generation")
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits.0"},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "fb-filter-aicode-ec-idx0",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-fb-filter-idx0",
			"project_id":    "proj-fb-filter-idx0",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	ctx = cliproxyauth.WithAntigravityCredits(ctx)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello fallback filter idx0"}]}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}
	_, errExec := exec.Execute(ctx, auth, req, opts)
	var refusal interface{ StatusCode() int }
	if !errors.As(errExec, &refusal) || refusal.StatusCode() != http.StatusForbidden || errExec.Error() != denial {
		t.Errorf("first Execute() error = %v, want original 403 denial", errExec)
	}
	if totalCalls.Load() != 3 || v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 0 {
		t.Errorf("calls total=%d v1alpha=%d v1internal=%d, want 3/1/0 (token, quota, denial)", totalCalls.Load(), v1AlphaCalls.Load(), v1InternalCalls.Load())
	}

	// A separate authorized request must still apply the configured payload rules.
	deny.Store(false)
	response, errExec := exec.Execute(ctx, auth, req, opts)
	if errExec != nil || !strings.Contains(string(response.Payload), "ok") {
		t.Fatalf("independent Execute() = (%s, %v), want success", response.Payload, errExec)
	}
	if v1AlphaCalls.Load() != 2 || v1InternalCalls.Load() != 0 {
		t.Fatalf("generation calls v1alpha=%d v1internal=%d, want 2/0", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
	if strings.Contains(string(v1AlphaBody), "enabledCredits") || strings.Contains(string(v1AlphaBody), "enabledCreditTypes") {
		t.Fatalf("v1alpha attempt leaked credits despite Filter[aicode.enabledCredits.0]: %s", string(v1AlphaBody))
	}
}

func TestAntigravity403FallbackHonorsOverrideAICodeEnabledCreditsEnableE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	var v1AlphaBody, v1InternalBody []byte
	var v1AlphaCalls, v1InternalCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-override-enable-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			v1AlphaCalls.Add(1)
			mu.Lock()
			v1AlphaBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
			v1InternalCalls.Add(1)
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-override-enable-ok"}]}}]}}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "fb-override-aicode-ec-enable",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-fb-override-enable",
			"project_id":    "proj-fb-override-enable",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello fallback override enable"}]}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	})
	if errExec != nil {
		t.Fatalf("Execute() error: %v", errExec)
	}
	if v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 1 {
		t.Fatalf("v1AlphaCalls=%d v1InternalCalls=%d, want 1/1", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if got := ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
		t.Fatalf("v1alpha aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(v1AlphaBody))
	}
	if got := ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
		t.Fatalf("v1internal fallback enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(v1InternalBody))
	}
	if ojson.GetBytesNoCopy(v1InternalBody, "aicode").Exists() || ojson.GetBytesNoCopy(v1InternalBody, "request.aicode").Exists() || ojson.GetBytesNoCopy(v1InternalBody, "request.enabledCreditTypes").Exists() {
		t.Fatalf("v1internal 403 fallback leaked internal/aicode fields: %s", string(v1InternalBody))
	}
}

func TestAntigravityAICodeExplicitEmptyExperienceOverrideRejectsLocallyE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var generateCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-empty-exp-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			generateCalls.Add(1)
			t.Fatalf("request with explicit empty aicode.experience override and active credits must be rejected locally without hitting upstream")
			return nil, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped-empty-exp", Protocol: "antigravity"}},
				Params: map[string]any{
					"enabledCreditTypes": []any{"GOOGLE_ONE_AI"},
					"aicode.experience":  "",
				},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "explicit-empty-exp-override-reject",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-empty-exp-reject",
			"project_id":    "proj-empty-exp-reject",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-unmapped-empty-exp",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	})
	if errExec == nil || !strings.Contains(errExec.Error(), "aicode request requires a non-empty experience") {
		t.Fatalf("Execute() error = %v, want explicit non-empty experience error", errExec)
	}
	if generateCalls.Load() != 0 {
		t.Fatalf("generateCalls = %d, want 0 (must reject locally and never send fallback experience)", generateCalls.Load())
	}
}

func TestAntigravityAICodeExplicitExperienceOverridePreservedWhenCreditsFilteredE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var capturedBody []byte
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-exp-override-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			capturedBody = body
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped-exp-keep", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.experience": helps.AntigravityAICodeFallbackCreditExperience},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped-exp-keep", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes"},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "explicit-exp-override-keep",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-exp-keep",
			"project_id":    "proj-exp-keep",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	ctx = cliproxyauth.WithAntigravityCredits(ctx)

	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-unmapped-exp-keep",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	})
	if errExec != nil {
		t.Fatalf("Execute() error: %v", errExec)
	}
	if got := ojson.GetBytesNoCopy(capturedBody, "aicode.experience").String(); got != helps.AntigravityAICodeFallbackCreditExperience {
		t.Fatalf("aicode.experience = %q, want %q preserved (body=%s)", got, helps.AntigravityAICodeFallbackCreditExperience, string(capturedBody))
	}
	if ojson.GetBytesNoCopy(capturedBody, "aicode.enabledCredits").Exists() || ojson.GetBytesNoCopy(capturedBody, "enabledCreditTypes").Exists() {
		t.Fatalf("expected credits stripped when enabledCreditTypes filtered: %s", string(capturedBody))
	}
	if ojson.GetBytesNoCopy(capturedBody, "model").Exists() {
		t.Fatalf("expected no top-level model when explicit aicode.experience preserved: %s", string(capturedBody))
	}
}

func TestAntigravityAICodeSlowQuotaStatus403FallbackBlocksExpiredTokenWhenRefreshFails(t *testing.T) {
	resetAntigravityAICodeCaches()
	resetAntigravityCreditsRetryState()
	t.Cleanup(func() {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("expired_token_refresh_failure_skips_loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		synctest.Test(t, func(t *testing.T) {
			var quotaCalls, broadRefreshCalls, loadCalls atomic.Int32
			quotaEntered := make(chan struct{}, 1)
			releaseQuota := make(chan struct{})
			var releaseOnce sync.Once
			closeRelease := func() { releaseOnce.Do(func() { close(releaseQuota) }) }
			defer closeRelease()

			auth := &cliproxyauth.Auth{
				ID:                "slow-quota-expired-broad-fail",
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-soon-expired-tok",
					"refresh_token": "rt-expired-broad-fail",
					"project_id":    "proj-expired-broad",
					"expired":       time.Now().Add(3 * time.Second).Format(time.RFC3339),
				},
			}
			t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					if strings.Contains(string(body), "aicode") {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-narrow-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					broadRefreshCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":"server_error"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
					quotaCalls.Add(1)
					select {
					case quotaEntered <- struct{}{}:
					default:
					}
					select {
					case <-releaseQuota:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
					loadCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumCreditAmountForUsage":"10"}]}}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})

			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			}
			exec := NewAntigravityExecutor(cfg)
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec.queueAntigravityCreditsRefresh(ctx, auth, "broad-soon-expired-tok", antigravityCreditsHintRefreshTimeout)

			<-quotaEntered
			// Advance virtual clock by 6s so both the 5s refreshCtx and the 3s broad token expire.
			timer := time.NewTimer(antigravityCreditsHintRefreshTimeout + time.Second)
			defer timer.Stop()
			<-timer.C
			synctest.Wait()

			closeRelease()
			synctest.Wait()

			if quotaCalls.Load() != 1 {
				t.Fatalf("quotaCalls = %d, want 1", quotaCalls.Load())
			}
			if broadRefreshCalls.Load() != 1 {
				t.Fatalf("broadRefreshCalls = %d, want 1", broadRefreshCalls.Load())
			}
			if loadCalls.Load() != 0 {
				t.Fatalf("loadCalls = %d, want 0 (must not send already-expired broad token to loadCodeAssist after refresh failure)", loadCalls.Load())
			}
		})
	})

	t.Run("near_expiry_still_valid_token_proceeds_when_refresh_fails", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		synctest.Test(t, func(t *testing.T) {
			var quotaCalls, broadRefreshCalls, loadCalls atomic.Int32
			var loadAuthHeader string
			quotaEntered := make(chan struct{}, 1)
			releaseQuota := make(chan struct{})
			var releaseOnce sync.Once
			closeRelease := func() { releaseOnce.Do(func() { close(releaseQuota) }) }
			defer closeRelease()

			auth := &cliproxyauth.Auth{
				ID:                "slow-quota-near-expiry-valid",
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-near-expiry-valid-tok",
					"refresh_token": "rt-near-expiry-valid",
					"project_id":    "proj-near-expiry",
					"expired":       time.Now().Add(time.Minute).Format(time.RFC3339),
				},
			}
			t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					if strings.Contains(string(body), "aicode") {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-narrow-tok-2","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					broadRefreshCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":"server_error"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
					quotaCalls.Add(1)
					select {
					case quotaEntered <- struct{}{}:
					default:
					}
					select {
					case <-releaseQuota:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
					loadCalls.Add(1)
					loadAuthHeader = req.Header.Get("Authorization")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1800","minimumCreditAmountForUsage":"20"}]}}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})

			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			}
			exec := NewAntigravityExecutor(cfg)
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec.queueAntigravityCreditsRefresh(ctx, auth, "broad-near-expiry-valid-tok", antigravityCreditsHintRefreshTimeout)

			<-quotaEntered
			// Advance virtual clock by 6s: past 5s refreshCtx, within 5m safety window, but still 54s before expiry.
			timer := time.NewTimer(antigravityCreditsHintRefreshTimeout + time.Second)
			defer timer.Stop()
			<-timer.C
			synctest.Wait()

			closeRelease()
			synctest.Wait()

			if quotaCalls.Load() != 1 || broadRefreshCalls.Load() != 1 || loadCalls.Load() != 1 {
				t.Fatalf("quotaCalls=%d broadRefreshCalls=%d loadCalls=%d, want 1/1/1", quotaCalls.Load(), broadRefreshCalls.Load(), loadCalls.Load())
			}
			if loadAuthHeader != "Bearer broad-near-expiry-valid-tok" {
				t.Fatalf("loadCodeAssist Authorization = %q, want Bearer broad-near-expiry-valid-tok", loadAuthHeader)
			}
			hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !ok || !hint.Known || !hint.Available || hint.CreditAmount != 1800 {
				t.Fatalf("fallback credits hint = (%+v, %v), want Available=true CreditAmount=1800", hint, ok)
			}
		})
	})
}

func TestAntigravity403FallbackPreservesConditionalExistPaidCreditsSuppressionE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	const denial = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
	var v1AlphaBody []byte
	var totalCalls atomic.Int32
	var deny atomic.Bool
	deny.Store(true)
	var v1AlphaCalls, v1InternalCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		totalCalls.Add(1)
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-cond-exist-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{"groups":[{"buckets":[{"bucketId":"test-quota","remainingFraction":1}]}]},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumUsableCreditAmount":"10"}]}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			v1AlphaCalls.Add(1)
			mu.Lock()
			v1AlphaBody = append([]byte(nil), body...)
			mu.Unlock()
			if deny.Load() {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(denial)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
			v1InternalCalls.Add(1)
			return nil, fmt.Errorf("unexpected v1internal generation")
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						Exist:    []string{"aicode.experience"},
					}},
					Params: map[string]any{"aicode.enabledCredits": []any{}},
				},
				{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
					}},
					Params: map[string]any{"generationConfig.temperature": 0.25},
				},
			},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "fb-cond-exist-suppress-credits",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-fb-cond-exist",
			"project_id":    "proj-fb-cond-exist",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	ctx = cliproxyauth.WithAntigravityCredits(ctx)
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-pro": "MODEL_GEMINI_25_PRO"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		Experiences:      map[string]string{"gemini-2.5-pro": "antigravity"},
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello conditional exist fallback"}]}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}
	_, errExec := exec.Execute(ctx, auth, req, opts)
	var refusal interface{ StatusCode() int }
	if !errors.As(errExec, &refusal) || refusal.StatusCode() != http.StatusForbidden || errExec.Error() != denial {
		t.Errorf("first Execute() error = %v, want original 403 denial", errExec)
	}
	if totalCalls.Load() != 3 || v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 0 {
		t.Errorf("calls total=%d v1alpha=%d v1internal=%d, want 3/1/0 (token, quota, denial)", totalCalls.Load(), v1AlphaCalls.Load(), v1InternalCalls.Load())
	}

	// A separate authorized request must still apply the configured payload rules.
	deny.Store(false)
	response, errExec := exec.Execute(ctx, auth, req, opts)
	if errExec != nil || !strings.Contains(string(response.Payload), "ok") {
		t.Fatalf("independent Execute() = (%s, %v), want success", response.Payload, errExec)
	}
	if v1AlphaCalls.Load() != 2 || v1InternalCalls.Load() != 0 {
		t.Fatalf("generation calls v1alpha=%d v1internal=%d, want 2/0", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
	if strings.Contains(string(v1AlphaBody), "GOOGLE_ONE_AI") || ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits").Exists() {
		t.Fatalf("v1alpha attempt leaked paid credits despite Exist[aicode.experience] override: %s", string(v1AlphaBody))
	}
	if got := ojson.GetBytesNoCopy(v1AlphaBody, "generationConfig.temperature").Float(); got != 0.25 {
		t.Fatalf("independent request dropped temperature override: got %v, want 0.25 (body=%s)", got, v1AlphaBody)
	}
}

func TestAntigravity403FallbackNormalizedAICodeEnabledCreditsIndexZeroFilterE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("403_scope_fallback_parity", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1AlphaBody, v1InternalBody []byte
		var v1AlphaCalls, v1InternalCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-two-credits-idx0-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				v1AlphaCalls.Add(1)
				mu.Lock()
				v1AlphaBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				v1InternalCalls.Add(1)
				mu.Lock()
				v1InternalBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-two-credits-idx0-ok"}]}}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: []string{"aicode.enabledCredits.0"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "fb-two-credits-idx0",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-fb-two-credits-idx0",
				"project_id":    "proj-fb-two-credits-idx0",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"enabledCreditTypes":["OTHER","GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello two credits idx0"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		if v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 1 {
			t.Fatalf("v1AlphaCalls=%d v1InternalCalls=%d, want 1/1", v1AlphaCalls.Load(), v1InternalCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(v1AlphaBody), "GOOGLE_ONE_AI") || ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits").Exists() {
			t.Fatalf("v1alpha leaked GOOGLE_ONE_AI despite Filter[aicode.enabledCredits.0]: %s", string(v1AlphaBody))
		}
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") || ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() {
			t.Fatalf("v1internal 403 fallback leaked GOOGLE_ONE_AI despite Filter[aicode.enabledCredits.0]: %s", string(v1InternalBody))
		}
		if ojson.GetBytesNoCopy(v1InternalBody, "aicode").Exists() || ojson.GetBytesNoCopy(v1InternalBody, "request.aicode").Exists() {
			t.Fatalf("v1internal 403 fallback leaked aicode field: %s", string(v1InternalBody))
		}
	})

	t.Run("direct_v1internal_parity", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1InternalBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"direct-v1internal-idx0-ok"}]}}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: []string{"aicode.enabledCredits.0"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "direct-two-credits-idx0",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-direct-two-credits-idx0",
				"project_id":    "proj-direct-two-credits-idx0",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"enabledCreditTypes":["OTHER","GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello direct two credits idx0"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") || ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() {
			t.Fatalf("direct v1internal leaked GOOGLE_ONE_AI despite Filter[aicode.enabledCredits.0]: %s", string(v1InternalBody))
		}
	})
}

func TestAntigravity403FallbackSnakeCaseAICodeEnabledCreditsParityE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("403_scope_fallback_parity", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1AlphaBody, v1InternalBody []byte
		var v1AlphaCalls, v1InternalCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-snake-ec-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				v1AlphaCalls.Add(1)
				mu.Lock()
				v1AlphaBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				v1InternalCalls.Add(1)
				mu.Lock()
				v1InternalBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-snake-ec-ok"}]}}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: map[string]any{"aicode.enabled_credits": []any{"GOOGLE_ONE_AI"}},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "fb-snake-aicode-ec",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-fb-snake-ec",
				"project_id":    "proj-fb-snake-ec",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-pro": "MODEL_GEMINI_25_PRO"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			Experiences:      map[string]string{"gemini-2.5-pro": "antigravity"},
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello snake enabled_credits fallback"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		if v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 1 {
			t.Fatalf("v1AlphaCalls=%d v1InternalCalls=%d, want 1/1", v1AlphaCalls.Load(), v1InternalCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(v1AlphaBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits").Exists() ||
			ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabled_credits").Exists() {
			t.Fatalf("v1alpha unexpectedly emitted paid credits for snake_case aicode.enabled_credits: %s", string(v1AlphaBody))
		}
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() ||
			ojson.GetBytesNoCopy(v1InternalBody, "request.enabledCreditTypes").Exists() {
			t.Fatalf("v1internal 403 fallback disagreed with v1alpha and emitted paid credits for snake_case aicode.enabled_credits: %s", string(v1InternalBody))
		}
		if ojson.GetBytesNoCopy(v1InternalBody, "aicode").Exists() || ojson.GetBytesNoCopy(v1InternalBody, "request.aicode").Exists() {
			t.Fatalf("v1internal 403 fallback leaked aicode field: %s", string(v1InternalBody))
		}
	})

	t.Run("direct_v1internal_parity", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1InternalBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"direct-snake-ec-ok"}]}}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: map[string]any{"aicode.enabled_credits": []any{"GOOGLE_ONE_AI"}},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "direct-snake-aicode-ec",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-direct-snake-ec",
				"project_id":    "proj-direct-snake-ec",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello direct snake enabled_credits"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() {
			t.Fatalf("direct v1internal unexpectedly emitted paid credits for snake_case aicode.enabled_credits: %s", string(v1InternalBody))
		}
	})
}

func TestAntigravity403FallbackPreservesConditionalExistPaidCreditsEnableE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	for _, tc := range []struct {
		name  string
		param string
	}{
		{name: "override_aicode_enabledCredits", param: "aicode.enabledCredits"},
		{name: "override_enabledCreditTypes", param: "enabledCreditTypes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			var mu sync.Mutex
			var v1AlphaBody, v1InternalBody []byte
			var v1AlphaCalls, v1InternalCalls atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-403-cond-exist-enable-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:generateContent":
					v1AlphaCalls.Add(1)
					mu.Lock()
					v1AlphaBody = append([]byte(nil), body...)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
					v1InternalCalls.Add(1)
					mu.Lock()
					v1InternalBody = append([]byte(nil), body...)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-cond-exist-enable-ok"}]}}]}}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				Payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{
							Name:     "gemini-2.5-pro",
							Protocol: "antigravity",
							Exist:    []string{"aicode.experience"},
						}},
						Params: map[string]any{tc.param: []any{"GOOGLE_ONE_AI"}},
					}},
				},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "fb-cond-exist-enable-" + tc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-fb-cond-exist-enable",
					"project_id":    "proj-fb-cond-exist-enable",
					"paid_tier":     "g1-pro-tier",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-pro": "MODEL_GEMINI_25_PRO"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
				Experiences:      map[string]string{"gemini-2.5-pro": "antigravity"},
				RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
			})

			_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-2.5-pro",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello conditional exist enable fallback"}]}]}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatGemini,
			})
			if errExec != nil {
				t.Fatalf("Execute() error: %v", errExec)
			}
			if v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 1 {
				t.Fatalf("v1AlphaCalls=%d v1InternalCalls=%d, want 1/1", v1AlphaCalls.Load(), v1InternalCalls.Load())
			}
			mu.Lock()
			defer mu.Unlock()
			if got := ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("v1alpha aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(v1AlphaBody))
			}
			if got := ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("v1internal 403 fallback lost GOOGLE_ONE_AI enabled under Exist[aicode.experience]: got %q (body=%s)", got, string(v1InternalBody))
			}
			for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
				if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
					t.Fatalf("v1internal 403 fallback leaked %q: %s", forbidden, string(v1InternalBody))
				}
			}
		})
	}
}

func TestAntigravityDirectV1InternalConditionalExistDisablesPaidCreditsE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("mapped_experience", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1InternalBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"direct-cond-exist-disable-ok"}]}}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						Exist:    []string{"aicode.experience"},
					}},
					Params: map[string]any{"aicode.enabledCredits": []any{}},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "direct-v1internal-cond-exist-mapped",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-direct-cond-exist-mapped",
				"project_id":    "proj-direct-cond-exist-mapped",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-pro": "MODEL_GEMINI_25_PRO"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			Experiences:      map[string]string{"gemini-2.5-pro": "antigravity"},
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello direct cond exist mapped"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() {
			t.Fatalf("direct v1internal leaked GOOGLE_ONE_AI despite Exist[aicode.experience] disable rule: %s", string(v1InternalBody))
		}
		for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
			if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
				t.Fatalf("direct v1internal leaked %q: %s", forbidden, string(v1InternalBody))
			}
		}
	})

	t.Run("caller_provided_experience", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1InternalBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"direct-cond-exist-caller-ok"}]}}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-unmapped-caller-exp",
						Protocol: "antigravity",
						Exist:    []string{"aicode.experience"},
					}},
					Params: map[string]any{"aicode.enabledCredits": []any{}},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "direct-v1internal-cond-exist-caller",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-direct-cond-exist-caller",
				"project_id":    "proj-direct-cond-exist-caller",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-unmapped-caller-exp",
			Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"aicode":{"experience":"caller-exp"},"request":{"contents":[{"role":"user","parts":[{"text":"hello direct cond exist caller"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() {
			t.Fatalf("direct v1internal leaked GOOGLE_ONE_AI despite caller aicode.experience + Exist disable rule: %s", string(v1InternalBody))
		}
		for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
			if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
				t.Fatalf("direct v1internal leaked %q: %s", forbidden, string(v1InternalBody))
			}
		}
	})
}

func TestAntigravityDirectV1InternalOverrideEnabledCreditTypesEmptyE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	var v1InternalBody []byte
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
		mu.Lock()
		v1InternalBody = append([]byte(nil), body...)
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"direct-ect-snake-empty-ok"}]}}]}}`)),
		}, nil
	})

	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: map[string]any{"enabled_credit_types": []any{}},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "direct-v1internal-ect-snake-empty",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-direct-ect-snake-empty",
			"project_id":    "proj-direct-ect-snake-empty",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello direct snake enabled_credit_types empty"}]}]}}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	})
	if errExec != nil {
		t.Fatalf("Execute() error: %v", errExec)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") ||
		ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() ||
		ojson.GetBytesNoCopy(v1InternalBody, "enabled_credit_types").Exists() {
		t.Fatalf("direct v1internal leaked credits despite Override[enabled_credit_types=[]]: %s", string(v1InternalBody))
	}
	for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes", "request.enabled_credit_types"} {
		if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
			t.Fatalf("direct v1internal leaked %q: %s", forbidden, string(v1InternalBody))
		}
	}
}

func TestAntigravityContinuationRuleDisablesPaidCreditsAfterLeg1EnableE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	resetAntigravityCreditsRetryState()
	t.Cleanup(func() {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	type creditSource int
	const (
		creditSourceExistOverride creditSource = iota
		creditSourceInitialCredits
	)

	cases := []struct {
		name          string
		fallbackOn403 bool
		streamMode    bool
		creditMode    creditSource
	}{
		{name: "direct_v1internal_continuation_execute_exist_override", fallbackOn403: false, streamMode: false, creditMode: creditSourceExistOverride},
		{name: "direct_v1internal_continuation_stream_exist_override", fallbackOn403: false, streamMode: true, creditMode: creditSourceExistOverride},
		{name: "after_403_fallback_continuation_execute_exist_override", fallbackOn403: true, streamMode: false, creditMode: creditSourceExistOverride},
		{name: "after_403_fallback_continuation_stream_exist_override", fallbackOn403: true, streamMode: true, creditMode: creditSourceExistOverride},
		{name: "direct_v1internal_continuation_stream_initial_credits", fallbackOn403: false, streamMode: true, creditMode: creditSourceInitialCredits},
		{name: "after_403_fallback_continuation_execute_initial_credits", fallbackOn403: true, streamMode: false, creditMode: creditSourceInitialCredits},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			var mu sync.Mutex
			var v1AlphaBody []byte
			var v1InternalBodies [][]byte
			var v1AlphaCalls, v1InternalCalls atomic.Int32

			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-cont-disable-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"quotaSummary":{},"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumUsableCreditAmount":"10"}]}`)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
					// Background credits refresh may fall back to v1internal:loadCodeAssist
					// after leg 1 arms AICode scope cooldown on 403 fallback.
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100","minimumCreditAmountForUsage":"10"}]}}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
					v1AlphaCalls.Add(1)
					mu.Lock()
					v1AlphaBody = append([]byte(nil), body...)
					mu.Unlock()
					if tc.fallbackOn403 {
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
						}, nil
					}
					sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"part1-"}]},"finishReason":"CONTINUATION","continuationToken":"cont-tok-leg2"}]}` + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
					callNum := v1InternalCalls.Add(1)
					mu.Lock()
					v1InternalBodies = append(v1InternalBodies, append([]byte(nil), body...))
					mu.Unlock()
					if tc.fallbackOn403 && callNum == 1 {
						sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1-"}]},"finishReason":"CONTINUATION","continuationToken":"cont-tok-leg2"}]}}` + "\n\n"
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sse)),
						}, nil
					}
					sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}]}}` + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})

			overrides := make([]config.PayloadRule, 0, 2)
			if tc.creditMode == creditSourceExistOverride {
				overrides = append(overrides, config.PayloadRule{
					Models: []config.PayloadModelRule{{
						Name:     "claude-sonnet-5-5-high",
						Protocol: "antigravity",
						Exist:    []string{"aicode.experience"},
					}},
					Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
				})
			}
			overrides = append(overrides, config.PayloadRule{
				Models: []config.PayloadModelRule{{
					Name:     "claude-sonnet-5-5-high",
					Protocol: "antigravity",
					Exist:    []string{"continuationToken"},
				}},
				Params: map[string]any{"aicode.enabledCredits": []any{}},
			})

			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: tc.creditMode == creditSourceInitialCredits},
				Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				Payload:       config.PayloadConfig{Override: overrides},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "cont-disable-credits-" + tc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-cont-disable-" + tc.name,
					"project_id":    "proj-cont-disable",
					"paid_tier":     "g1-pro-tier",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			if tc.creditMode == creditSourceInitialCredits {
				ctx = cliproxyauth.WithAntigravityCredits(ctx)
			}
			cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"claude-sonnet-5-5-high": "MODEL_CLAUDE_SONNET_5_5_HIGH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
				Experiences:      map[string]string{"claude-sonnet-5-5-high": "antigravity"},
				RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
			})

			req := cliproxyexecutor.Request{
				Model: "claude-sonnet-5-5-high",
				Payload: []byte(`{
					"model":"claude-sonnet-5-5-high",
					"max_tokens":1024,
					"messages":[{"role":"user","content":"continue without credits"}]
				}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatClaude,
				ResponseFormat: sdktranslator.FormatClaude,
				Stream:         tc.streamMode,
			}

			var combined string
			if tc.streamMode {
				streamRes, errStream := exec.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error: %v", errStream)
				}
				var out strings.Builder
				for chunk := range streamRes.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error: %v", chunk.Err)
					}
					out.Write(chunk.Payload)
				}
				combined = out.String()
			} else {
				resp, errExec := exec.Execute(ctx, auth, req, opts)
				if errExec != nil {
					t.Fatalf("Execute() error: %v", errExec)
				}
				combined = string(resp.Payload)
			}

			if !strings.Contains(combined, "part1-") || !strings.Contains(combined, "part2") {
				t.Fatalf("combined output missing continuation parts: %s", combined)
			}
			wantV1InternalCalls := int32(1)
			if tc.fallbackOn403 {
				wantV1InternalCalls = 2
			}
			if v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != wantV1InternalCalls {
				t.Fatalf("v1AlphaCalls=%d v1InternalCalls=%d, want 1/%d", v1AlphaCalls.Load(), v1InternalCalls.Load(), wantV1InternalCalls)
			}

			mu.Lock()
			defer mu.Unlock()
			if got := ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("leg 1 v1alpha aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(v1AlphaBody))
			}
			if len(v1InternalBodies) != int(wantV1InternalCalls) {
				t.Fatalf("len(v1InternalBodies) = %d, want %d", len(v1InternalBodies), wantV1InternalCalls)
			}
			var leg2Body []byte
			if tc.fallbackOn403 {
				fbLeg1Body := v1InternalBodies[0]
				if got := ojson.GetBytesNoCopy(fbLeg1Body, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
					t.Fatalf("403 fallback leg 1 v1internal enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(fbLeg1Body))
				}
				for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
					if ojson.GetBytesNoCopy(fbLeg1Body, forbidden).Exists() {
						t.Fatalf("403 fallback leg 1 leaked %q: %s", forbidden, string(fbLeg1Body))
					}
				}
				leg2Body = v1InternalBodies[1]
			} else {
				leg2Body = v1InternalBodies[0]
			}

			if gotTok := ojson.GetBytesNoCopy(leg2Body, "request.continuationToken").String(); gotTok != "cont-tok-leg2" {
				t.Fatalf("leg 2 request.continuationToken = %q, want cont-tok-leg2 (body=%s)", gotTok, string(leg2Body))
			}
			if strings.Contains(string(leg2Body), "GOOGLE_ONE_AI") ||
				ojson.GetBytesNoCopy(leg2Body, "enabledCreditTypes").Exists() {
				t.Fatalf("leg 2 continuation re-added GOOGLE_ONE_AI despite Exist[continuationToken] disable override: %s", string(leg2Body))
			}
			for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
				if ojson.GetBytesNoCopy(leg2Body, forbidden).Exists() {
					t.Fatalf("leg 2 continuation leaked %q: %s", forbidden, string(leg2Body))
				}
			}
		})
	}
}

func TestAntigravityDirectV1InternalUnmappedModelWithInitialCreditsStagesFallbackExperienceE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("fallback_credit_experience_parity", func(t *testing.T) {
		for _, mode := range []string{
			config.AntigravityAICodeEndpointModeV1Internal,
			config.AntigravityAICodeEndpointModeV1Alpha,
		} {
			t.Run(mode, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				var mu sync.Mutex
				var seenBody []byte
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					var body []byte
					if req.Body != nil {
						body, _ = io.ReadAll(req.Body)
					}
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-unmapped-parity-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
						if mode != config.AntigravityAICodeEndpointModeV1Internal {
							t.Fatalf("unexpected v1internal call in mode %s", mode)
						}
						mu.Lock()
						seenBody = append([]byte(nil), body...)
						mu.Unlock()
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"v1internal-ok"}]}}]}}`)),
						}, nil
					case "https://aicode.googleapis.com/v1alpha:generateContent":
						if mode != config.AntigravityAICodeEndpointModeV1Alpha {
							t.Fatalf("unexpected v1alpha call in mode %s", mode)
						}
						mu.Lock()
						seenBody = append([]byte(nil), body...)
						mu.Unlock()
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"v1alpha-ok"}]}}]}`)),
						}, nil
					default:
						t.Fatalf("unexpected URL: %s", req.URL.String())
						return nil, nil
					}
				})

				cfg := &config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: mode},
					Payload: config.PayloadConfig{
						Override: []config.PayloadRule{{
							Models: []config.PayloadModelRule{{
								Name:     "gemini-unmapped-credit-fallback",
								Protocol: "antigravity",
								Exist:    []string{"aicode.experience"},
							}},
							Params: map[string]any{"aicode.enabledCredits": []any{}},
						}},
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := &cliproxyauth.Auth{
					ID:                "unmapped-initial-credits-" + mode,
					Provider:          "antigravity",
					RegistrationEpoch: 1,
					Metadata: map[string]any{
						"access_token":  "broad-tok",
						"refresh_token": "rt-unmapped-initial-" + mode,
						"project_id":    "proj-unmapped-initial",
						"paid_tier":     "g1-pro-tier",
						"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
					},
				}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-unmapped-credit-fallback",
					Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello unmapped credits"}]}]}}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec != nil {
					t.Fatalf("Execute(%s) error: %v", mode, errExec)
				}

				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(string(seenBody), "GOOGLE_ONE_AI") ||
					ojson.GetBytesNoCopy(seenBody, "enabledCreditTypes").Exists() ||
					ojson.GetBytesNoCopy(seenBody, "aicode.enabledCredits").Exists() {
					t.Fatalf("%s leaked GOOGLE_ONE_AI on unmapped model with initial credits despite Exist[aicode.experience] disable rule: %s", mode, string(seenBody))
				}
				if mode == config.AntigravityAICodeEndpointModeV1Internal {
					for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
						if ojson.GetBytesNoCopy(seenBody, forbidden).Exists() {
							t.Fatalf("direct v1internal leaked %q: %s", forbidden, string(seenBody))
						}
					}
				}
			})
		}
	})

	t.Run("surface_config_default_experience", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1InternalBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"surface-default-ok"}]}}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-unmapped-surface-default",
						Protocol: "antigravity",
						Exist:    []string{"aicode.experience"},
					}},
					Params: map[string]any{"aicode.enabledCredits": []any{}},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "unmapped-surface-default",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-unmapped-surface-default",
				"project_id":    "proj-unmapped-surface-default",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, nil, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
			SurfaceConfig: &cliproxyauth.AntigravityAICodeSurfaceConfig{
				AgentExperiences: &cliproxyauth.AntigravityAICodeExperienceGroup{DefaultExperience: "exp-surface-agent"},
			},
			FlagsLoaded:      true,
			RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
		})

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-unmapped-surface-default",
			Payload: []byte(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello surface default"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() {
			t.Fatalf("direct v1internal with SurfaceConfig leaked GOOGLE_ONE_AI: %s", string(v1InternalBody))
		}
		for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
			if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
				t.Fatalf("direct v1internal with SurfaceConfig leaked %q: %s", forbidden, string(v1InternalBody))
			}
		}
	})

	t.Run("unmapped_without_initial_credits_does_not_stage_experience", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1InternalBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"no-credits-ok"}]}}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-unmapped-no-credits",
						Protocol: "antigravity",
						Exist:    []string{"aicode.experience"},
					}},
					Params: map[string]any{"generationConfig.temperature": 0.42},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "unmapped-no-credits",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-unmapped-no-credits",
				"project_id":    "proj-unmapped-no-credits",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-unmapped-no-credits",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello unmapped no credits"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute() error: %v", errExec)
		}
		mu.Lock()
		defer mu.Unlock()
		if ojson.GetBytesNoCopy(v1InternalBody, "request.generationConfig.temperature").Exists() {
			t.Fatalf("direct v1internal unexpectedly staged aicode.experience on unmapped model without initial credits: %s", string(v1InternalBody))
		}
	})

	t.Run("stagedExperienceForV1InternalDoc_priority", func(t *testing.T) {
		withCredits := ojson.NewDocString(`{"enabledCreditTypes":["GOOGLE_ONE_AI"]}`)
		withoutCredits := ojson.NewDocString(`{"request":{"contents":[]}}`)
		if got := (antigravityBuiltRequest{fallbackStagedExperience: "mapped-exp", fallbackDefaultExperience: "exp-surface-agent"}).stagedExperienceForV1InternalDoc(withoutCredits); got != "mapped-exp" {
			t.Fatalf("stagedExperienceForV1InternalDoc(mapped) = %q, want mapped-exp", got)
		}
		if got := (antigravityBuiltRequest{fallbackDefaultExperience: "exp-surface-agent"}).stagedExperienceForV1InternalDoc(withCredits); got != "exp-surface-agent" {
			t.Fatalf("stagedExperienceForV1InternalDoc(default) = %q, want exp-surface-agent", got)
		}
		if got := (antigravityBuiltRequest{}).stagedExperienceForV1InternalDoc(withCredits); got != helps.AntigravityAICodeFallbackCreditExperience {
			t.Fatalf("stagedExperienceForV1InternalDoc(fallback) = %q, want %q", got, helps.AntigravityAICodeFallbackCreditExperience)
		}
		if got := (antigravityBuiltRequest{fallbackDefaultExperience: "exp-surface-agent"}).stagedExperienceForV1InternalDoc(withoutCredits); got != "" {
			t.Fatalf("stagedExperienceForV1InternalDoc(no credits) = %q, want empty", got)
		}
	})
}

func TestAntigravityDirectV1InternalSoleAICodeEnabledCreditsUnmappedModelE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	payloadCases := []struct {
		name    string
		payload string
	}{
		{
			name:    "request_aicode_enabledCredits",
			payload: `{"request":{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"contents":[{"role":"user","parts":[{"text":"sole aicode credit"}]}]}}`,
		},
		{
			name:    "top_level_aicode_enabledCredits",
			payload: `{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"request":{"contents":[{"role":"user","parts":[{"text":"sole top aicode credit"}]}]}}`,
		},
	}

	for _, pc := range payloadCases {
		t.Run(pc.name+"_exist_aicode_experience_disable_parity", func(t *testing.T) {
			for _, mode := range []string{
				config.AntigravityAICodeEndpointModeV1Internal,
				config.AntigravityAICodeEndpointModeV1Alpha,
			} {
				t.Run(mode, func(t *testing.T) {
					resetAntigravityAICodeCaches()
					var mu sync.Mutex
					var seenBody []byte
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						var body []byte
						if req.Body != nil {
							body, _ = io.ReadAll(req.Body)
						}
						switch req.URL.String() {
						case "https://oauth2.googleapis.com/token":
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-sole-credit-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
							}, nil
						case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
							if mode != config.AntigravityAICodeEndpointModeV1Internal {
								t.Fatalf("unexpected v1internal call in mode %s", mode)
							}
							mu.Lock()
							seenBody = append([]byte(nil), body...)
							mu.Unlock()
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"v1internal-sole-ok"}]}}]}}`)),
							}, nil
						case "https://aicode.googleapis.com/v1alpha:generateContent":
							if mode != config.AntigravityAICodeEndpointModeV1Alpha {
								t.Fatalf("unexpected v1alpha call in mode %s", mode)
							}
							mu.Lock()
							seenBody = append([]byte(nil), body...)
							mu.Unlock()
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"v1alpha-sole-ok"}]}}]}`)),
							}, nil
						default:
							t.Fatalf("unexpected URL: %s", req.URL.String())
							return nil, nil
						}
					})

					cfg := &config.Config{
						Antigravity: config.AntigravityConfig{AICodeEndpointMode: mode},
						Payload: config.PayloadConfig{
							Override: []config.PayloadRule{{
								Models: []config.PayloadModelRule{{
									Name:     "gemini-unmapped-sole-credit",
									Protocol: "antigravity",
									Exist:    []string{"aicode.experience"},
								}},
								Params: map[string]any{"aicode.enabledCredits": []any{}},
							}},
						},
					}
					exec := NewAntigravityExecutor(cfg)
					auth := &cliproxyauth.Auth{
						ID:                "unmapped-sole-credit-disable-" + pc.name + "-" + mode,
						Provider:          "antigravity",
						RegistrationEpoch: 1,
						Metadata: map[string]any{
							"access_token":  "broad-tok",
							"refresh_token": "rt-sole-credit-disable-" + pc.name + "-" + mode,
							"project_id":    "proj-sole-credit",
							"paid_tier":     "g1-pro-tier",
							"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
						},
					}
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

					_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
						Model:   "gemini-unmapped-sole-credit",
						Payload: []byte(pc.payload),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatAntigravity,
						ResponseFormat: sdktranslator.FormatAntigravity,
					})
					if errExec != nil {
						t.Fatalf("Execute(%s) error: %v", mode, errExec)
					}

					mu.Lock()
					defer mu.Unlock()
					if strings.Contains(string(seenBody), "GOOGLE_ONE_AI") ||
						ojson.GetBytesNoCopy(seenBody, "enabledCreditTypes").Exists() ||
						ojson.GetBytesNoCopy(seenBody, "aicode").Exists() ||
						ojson.GetBytesNoCopy(seenBody, "request.aicode").Exists() {
						t.Fatalf("%s leaked credits or aicode despite Exist[aicode.experience] disable rule: %s", mode, string(seenBody))
					}
				})
			}
		})

		t.Run(pc.name+"_no_disable_rule_emits_enabledCreditTypes_on_v1internal", func(t *testing.T) {
			resetAntigravityAICodeCaches()
			var mu sync.Mutex
			var v1InternalBody []byte
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent" {
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
				mu.Lock()
				v1InternalBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"v1internal-sole-keep-ok"}]}}]}}`)),
				}, nil
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "unmapped-sole-credit-keep-" + pc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-sole-credit-keep-" + pc.name,
					"project_id":    "proj-sole-credit-keep",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

			_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-unmapped-sole-credit",
				Payload: []byte(pc.payload),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			if errExec != nil {
				t.Fatalf("Execute() error: %v", errExec)
			}

			mu.Lock()
			defer mu.Unlock()
			if got := ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("direct v1internal enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(v1InternalBody))
			}
			for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
				if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
					t.Fatalf("direct v1internal leaked %q: %s", forbidden, string(v1InternalBody))
				}
			}
		})
	}
}

func TestAntigravity403FallbackPreservesSoleAICodeEnabledCreditsE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	payloadCases := []struct {
		name    string
		payload string
	}{
		{
			name:    "request_aicode_enabledCredits",
			payload: `{"request":{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"contents":[{"role":"user","parts":[{"text":"sole credit 403 fallback"}]}]}}`,
		},
		{
			name:    "top_level_aicode_enabledCredits",
			payload: `{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"request":{"contents":[{"role":"user","parts":[{"text":"sole top credit 403 fallback"}]}]}}`,
		},
	}

	for _, pc := range payloadCases {
		t.Run(pc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			var mu sync.Mutex
			var v1AlphaBody []byte
			var v1InternalBody []byte
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-sole-403-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:generateContent":
					mu.Lock()
					v1AlphaBody = append([]byte(nil), body...)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`[{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com"}]}}]`)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
					mu.Lock()
					v1InternalBody = append([]byte(nil), body...)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-sole-credit-ok"}]}}]}}`)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "sole-credit-403-fb-" + pc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-sole-credit-403-fb-" + pc.name,
					"project_id":    "proj-sole-credit-403",
					"paid_tier":     "g1-pro-tier",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

			_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-unmapped-sole-credit-fb",
				Payload: []byte(pc.payload),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			if errExec != nil {
				t.Fatalf("Execute() error: %v", errExec)
			}

			mu.Lock()
			defer mu.Unlock()
			if got := ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("v1alpha aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(v1AlphaBody))
			}
			if got := ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("403 fallback v1internal enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, string(v1InternalBody))
			}
			for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
				if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
					t.Fatalf("403 fallback v1internal leaked %q: %s", forbidden, string(v1InternalBody))
				}
			}
		})
	}
}

func TestAntigravityAICodeInitialCreditsAliasPrecedenceParityE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	executeForMode := func(t *testing.T, mode, authSuffix, model, payload string, trigger403Fallback bool) ([]byte, []byte) {
		t.Helper()
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var v1AlphaBody []byte
		var v1InternalBody []byte
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var body []byte
			if req.Body != nil {
				body, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-alias-parity-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				if mode != config.AntigravityAICodeEndpointModeV1Alpha {
					t.Fatalf("unexpected v1alpha call in mode %s", mode)
				}
				mu.Lock()
				v1AlphaBody = append([]byte(nil), body...)
				mu.Unlock()
				if trigger403Fallback {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`[{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com"}]}}]`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"v1alpha-alias-ok"}]}}]}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				if mode != config.AntigravityAICodeEndpointModeV1Internal && !trigger403Fallback {
					t.Fatalf("unexpected v1internal call in mode %s", mode)
				}
				mu.Lock()
				v1InternalBody = append([]byte(nil), body...)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"v1internal-alias-ok"}]}}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: mode},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "alias-parity-" + authSuffix + "-" + mode,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-alias-parity-" + authSuffix + "-" + mode,
				"project_id":    "proj-alias-parity",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(payload),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute(%s, fallback=%v) error: %v", mode, trigger403Fallback, errExec)
		}

		mu.Lock()
		defer mu.Unlock()
		return append([]byte(nil), v1AlphaBody...), append([]byte(nil), v1InternalBody...)
	}

	t.Run("request_empty_enabledCredits_does_not_fall_through_to_top_level_enabledCredits", func(t *testing.T) {
		const payload = `{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"request":{"aicode":{"enabledCredits":[]},"contents":[{"role":"user","parts":[{"text":"empty request beats top-level"}]}]}}`

		v1AlphaBody, _ := executeForMode(t, config.AntigravityAICodeEndpointModeV1Alpha, "empty-req", "gemini-unmapped-alias-empty", payload, false)
		_, v1InternalBody := executeForMode(t, config.AntigravityAICodeEndpointModeV1Internal, "empty-req", "gemini-unmapped-alias-empty", payload, false)

		if len(v1AlphaBody) == 0 || len(v1InternalBody) == 0 {
			t.Fatalf("missing captured wire body: v1alpha=%q v1internal=%q", string(v1AlphaBody), string(v1InternalBody))
		}
		if strings.Contains(string(v1AlphaBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits").Exists() ||
			ojson.GetBytesNoCopy(v1AlphaBody, "enabledCreditTypes").Exists() {
			t.Fatalf("v1alpha unexpectedly emitted paid credits when request.aicode.enabledCredits=[]: %s", string(v1AlphaBody))
		}
		if strings.Contains(string(v1InternalBody), "GOOGLE_ONE_AI") ||
			ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Exists() {
			t.Fatalf("direct v1internal unexpectedly emitted paid credits when request.aicode.enabledCredits=[]: %s", string(v1InternalBody))
		}
		for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
			if ojson.GetBytesNoCopy(v1InternalBody, forbidden).Exists() {
				t.Fatalf("direct v1internal leaked %q: %s", forbidden, string(v1InternalBody))
			}
		}
	})

	t.Run("sole_request_aicode_enabled_credits_emits_GOOGLE_ONE_AI_across_v1alpha_v1internal_and_403_fallback", func(t *testing.T) {
		const payload = `{"request":{"aicode":{"enabled_credits":["GOOGLE_ONE_AI"]},"contents":[{"role":"user","parts":[{"text":"sole snake enabled_credits"}]}]}}`

		v1AlphaBody, _ := executeForMode(t, config.AntigravityAICodeEndpointModeV1Alpha, "sole-snake", "gemini-unmapped-alias-snake", payload, false)
		_, v1InternalBody := executeForMode(t, config.AntigravityAICodeEndpointModeV1Internal, "sole-snake", "gemini-unmapped-alias-snake", payload, false)
		fbAlphaBody, fbInternalBody := executeForMode(t, config.AntigravityAICodeEndpointModeV1Alpha, "sole-snake-403", "gemini-unmapped-alias-snake", payload, true)

		for label, body := range map[string][]byte{
			"v1alpha":              v1AlphaBody,
			"403 fallback v1alpha": fbAlphaBody,
		} {
			if got := ojson.GetBytesNoCopy(body, "aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("%s aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI (body=%s)", label, got, string(body))
			}
			if ojson.GetBytesNoCopy(body, "aicode.enabled_credits").Exists() {
				t.Fatalf("%s leaked non-canonical aicode.enabled_credits: %s", label, string(body))
			}
		}
		for label, body := range map[string][]byte{
			"direct v1internal":       v1InternalBody,
			"403 fallback v1internal": fbInternalBody,
		} {
			if got := ojson.GetBytesNoCopy(body, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("%s enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (body=%s)", label, got, string(body))
			}
			for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes"} {
				if ojson.GetBytesNoCopy(body, forbidden).Exists() {
					t.Fatalf("%s leaked %q: %s", label, forbidden, string(body))
				}
			}
		}
	})
}

func TestAntigravityHomeDispatchedAICodeTokenHandoffCachingAndFallbackE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	origFetcher := antigravityHomeAICodeTokenFetcher
	origNow := antigravityNow
	currentTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time { return currentTime }
	t.Cleanup(func() {
		antigravityHomeAICodeTokenFetcher = origFetcher
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var homeFetchCalls atomic.Int32
	var homeFetchMode atomic.Int32 // 0=ok, 1=transient, 2=scope_insufficient, 3=auth_mismatch
	type homeFetchCall struct {
		authIndex                 string
		grantScope                string
		observedAccessTokenSHA256 string
	}
	var seenCalls []homeFetchCall
	var mu sync.Mutex

	antigravityHomeAICodeTokenFetcher = func(ctx context.Context, authIndex, grantScope, observedAccessTokenSHA256 string) (string, int, error) {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			t.Error("expected bounded acquisition deadline on Home aicode-token fetch")
		}
		callNum := homeFetchCalls.Add(1)
		mu.Lock()
		seenCalls = append(seenCalls, homeFetchCall{
			authIndex:                 authIndex,
			grantScope:                grantScope,
			observedAccessTokenSHA256: observedAccessTokenSHA256,
		})
		mu.Unlock()
		switch homeFetchMode.Load() {
		case 1:
			return "", 0, errors.New("home aicode-token error (refresh_temporarily_unavailable): upstream 503")
		case 2:
			return "", 0, home.ErrAntigravityAICodeScopeInsufficient
		case 3:
			return "", 0, home.ErrAuthNotFound
		default:
			return "home-downscoped-tok-" + string(rune('0'+callNum)), 3600, nil
		}
	}

	var v1AlphaCalls, v1InternalCalls atomic.Int32
	var lastAICodeAuth, lastV1InternalAuth string
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			v1AlphaCalls.Add(1)
			mu.Lock()
			lastAICodeAuth = req.Header.Get("Authorization")
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"home-v1alpha-ok"}]}}]}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
			v1InternalCalls.Add(1)
			mu.Lock()
			lastV1InternalAuth = req.Header.Get("Authorization")
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"home-v1internal-fallback-ok"}]}}]}}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{
		Home:        config.HomeConfig{Enabled: true},
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)

	// Home-dispatched sanitized Antigravity credential: NO refresh_token, valid Index + stamped signature grant.
	auth := &cliproxyauth.Auth{
		ID:                "home-sanitized-ag-1",
		Index:             "home-idx-ag-1",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":                      "broad-dispatched-tok",
			"project_id":                        "proj-home-1",
			"paid_tier":                         "g1-pro-tier",
			"expired":                           currentTime.Add(time.Hour).Format(time.RFC3339),
			"cpa_signature_cache_grant":         "home-grant-scope-cred-a",
			"cpa_signature_cache_grant_binding": "",
		},
	}
	auth.Metadata["cpa_signature_cache_grant_binding"] = antigravitySignatureGrantBinding(auth)
	wantGrantA := antigravitySignatureGrantIdentity(auth)
	wantHashA := cliproxyauth.AccessTokenSHA256(auth)
	if wantGrantA != "home-grant-scope-cred-a" || wantHashA == "" {
		t.Fatalf("unexpected fixture identity: grant=%q hash=%q", wantGrantA, wantHashA)
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		Experiences: map[string]string{"gemini-2.5-flash": "antigravity"},
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
	})

	// ShouldPrepareRequestAuth defers loadCodeAssist for a sanitized Home auth without project_id
	// when its KV snapshot selects AICode and a Home aicode-token fetcher is available.
	authNoProject := &cliproxyauth.Auth{
		ID:                "home-sanitized-ag-noproj",
		Index:             "home-idx-ag-noproj",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token": "broad-noproj-tok",
			"paid_tier":    "g1-pro-tier",
			"expired":      currentTime.Add(time.Hour).Format(time.RFC3339),
		},
	}
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, authNoProject, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		Experiences: map[string]string{"gemini-2.5-flash": "antigravity"},
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authNoProject, cfg),
	})
	if exec.ShouldPrepareRequestAuth(authNoProject) {
		t.Fatal("ShouldPrepareRequestAuth(sanitized Home auth) = true, want false when Home aicode-token fetcher is available")
	}

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello home aicode"}]}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}

	// 1. Transient Home error fails without poisoning scope cooldown.
	homeFetchMode.Store(1)
	if _, errTransient := exec.Execute(ctx, auth, req, opts); errTransient == nil {
		t.Fatal("expected transient error on Home refresh_temporarily_unavailable")
	}
	if exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
		t.Fatal("transient Home error poisoned aicodeScopeCooldownCache")
	}
	if homeFetchCalls.Load() != 1 || v1AlphaCalls.Load() != 0 || v1InternalCalls.Load() != 0 {
		t.Fatalf("after transient error: home=%d v1alpha=%d v1internal=%d, want 1/0/0", homeFetchCalls.Load(), v1AlphaCalls.Load(), v1InternalCalls.Load())
	}

	// 2. Subsequent request succeeds via Home aicode-token handoff and completes v1alpha end-to-end.
	homeFetchMode.Store(0)
	if _, errOK := exec.Execute(ctx, auth, req, opts); errOK != nil {
		t.Fatalf("Execute(1) via Home aicode-token error: %v", errOK)
	}
	if homeFetchCalls.Load() != 2 || v1AlphaCalls.Load() != 1 {
		t.Fatalf("after first success: home=%d v1alpha=%d, want 2/1", homeFetchCalls.Load(), v1AlphaCalls.Load())
	}
	mu.Lock()
	gotAuth1 := lastAICodeAuth
	mu.Unlock()
	if gotAuth1 != "Bearer home-downscoped-tok-2" {
		t.Fatalf("v1alpha Authorization = %q, want Bearer home-downscoped-tok-2", gotAuth1)
	}
	// Ensure downscoped token is never persisted back into auth.Metadata.
	if _, leaked := auth.Metadata["aicode_access_token"]; leaked || auth.Metadata["access_token"] != "broad-dispatched-tok" {
		t.Fatalf("Home aicode token mutated auth.Metadata: %+v", auth.Metadata)
	}

	// 3. Second request hits local cache with ZERO additional Home calls.
	if _, errCached := exec.Execute(ctx, auth, req, opts); errCached != nil {
		t.Fatalf("Execute(2) cached error: %v", errCached)
	}
	if homeFetchCalls.Load() != 2 || v1AlphaCalls.Load() != 2 {
		t.Fatalf("cached request should not hit Home again: home=%d v1alpha=%d, want 2/2", homeFetchCalls.Load(), v1AlphaCalls.Load())
	}

	// 4. Separate sanitized auth receiving scope_insufficient marks cooldown and falls back cleanly to v1internal.
	authNoScope := &cliproxyauth.Auth{
		ID:                "home-sanitized-ag-noscope",
		Index:             "home-idx-ag-noscope",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token": "broad-noscope-tok",
			"project_id":   "proj-home-noscope",
			"paid_tier":    "g1-pro-tier",
			"expired":      currentTime.Add(time.Hour).Format(time.RFC3339),
		},
	}
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, authNoScope, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authNoScope, cfg),
	})
	homeFetchMode.Store(2)
	if _, errFB := exec.Execute(ctx, authNoScope, req, opts); errFB != nil {
		t.Fatalf("Execute(scope_insufficient fallback) error: %v", errFB)
	}
	if homeFetchCalls.Load() != 3 || v1InternalCalls.Load() != 1 {
		t.Fatalf("after scope_insufficient fallback: home=%d v1internal=%d, want 3/1", homeFetchCalls.Load(), v1InternalCalls.Load())
	}
	if !exec.isInAICodeScopeCooldown(authNoScope, antigravityNow()) {
		t.Fatal("scope_insufficient did not arm aicodeScopeCooldownCache")
	}
	mu.Lock()
	gotV1Auth := lastV1InternalAuth
	mu.Unlock()
	if gotV1Auth != "Bearer broad-noscope-tok" {
		t.Fatalf("v1internal fallback Authorization = %q, want Bearer broad-noscope-tok", gotV1Auth)
	}

	// 5. Next request during scope cooldown skips Home completely and routes straight to v1internal.
	if _, errCD := exec.Execute(ctx, authNoScope, req, opts); errCD != nil {
		t.Fatalf("Execute(during scope cooldown) error: %v", errCD)
	}
	if homeFetchCalls.Load() != 3 || v1InternalCalls.Load() != 2 {
		t.Fatalf("during scope cooldown: home=%d v1internal=%d, want 3/2", homeFetchCalls.Load(), v1InternalCalls.Load())
	}

	// Verify grant_scope and access_token_sha256 were transmitted on Home aicode-token requests.
	mu.Lock()
	firstCall := seenCalls[0]
	mu.Unlock()
	if firstCall.authIndex != "home-idx-ag-1" || firstCall.grantScope != wantGrantA || firstCall.observedAccessTokenSHA256 != wantHashA {
		t.Fatalf("Home aicode-token call = %+v, want authIndex=home-idx-ag-1 grantScope=%q hash=%q", firstCall, wantGrantA, wantHashA)
	}

	// 6. Credential replacement / mismatch on same auth_index returns credential-scoped 401
	// without caching any token, hitting upstream, or poisoning scope cooldown.
	authMismatch := &cliproxyauth.Auth{
		ID:                "home-sanitized-ag-mismatch",
		Index:             "home-idx-ag-rotated",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token": "broad-stale-cred-a-tok",
			"project_id":   "proj-stale-a",
			"paid_tier":    "g1-pro-tier",
			"expired":      currentTime.Add(time.Hour).Format(time.RFC3339),
		},
	}
	cliproxyauth.StoreAntigravityModelCatalogFull(ctx, authMismatch, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authMismatch, cfg),
	})
	homeFetchMode.Store(3)
	_, errMismatch := exec.Execute(ctx, authMismatch, req, opts)
	var mismatchStatus statusErr
	if !errors.As(errMismatch, &mismatchStatus) || mismatchStatus.code != http.StatusUnauthorized || !mismatchStatus.credentialScoped {
		t.Fatalf("Execute(auth_mismatch) err = %v, want credential-scoped 401 statusErr", errMismatch)
	}
	if exec.isInAICodeScopeCooldown(authMismatch, antigravityNow()) {
		t.Fatal("auth_mismatch must NOT poison aicodeScopeCooldownCache")
	}
	if _, cached := aicodeAccessTokenCache.Get(antigravityAICodeCacheKey(authMismatch)); cached {
		t.Fatal("auth_mismatch must NOT populate aicodeAccessTokenCache")
	}
	if v1AlphaCalls.Load() != 2 || v1InternalCalls.Load() != 2 {
		t.Fatalf("auth_mismatch unexpectedly called upstream: v1alpha=%d v1internal=%d, want 2/2", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
}

func TestAntigravity403FallbackMixedCreditsExplicitAICodeOverrideE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var mu sync.Mutex
	var v1AlphaBody, v1InternalBody []byte
	var v1AlphaCalls, v1InternalCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-mixed-override-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			v1AlphaCalls.Add(1)
			mu.Lock()
			v1AlphaBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
			}, nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
			v1InternalCalls.Add(1)
			mu.Lock()
			v1InternalBody = append([]byte(nil), body...)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-explicit-override-ok"}]}}]}}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	// Rule 1 disables paid credits on leg 1 (v1alpha, where aicode.enabledCredits is staged).
	// Rule 2 explicitly re-enables GOOGLE_ONE_AI via aicode.enabledCredits on the 403 v1internal
	// fallback (where pre-finalization suppression omitted aicode.enabledCredits while preserving ["OTHER"]).
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						Exist:    []string{"aicode.enabledCredits"},
					}},
					Params: map[string]any{"aicode.enabledCredits": []any{}},
				},
				{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						NotExist: []string{"aicode.enabledCredits"},
					}},
					Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
				},
			},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:                "fb-mixed-explicit-override",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "broad-tok",
			"refresh_token": "rt-fb-mixed-explicit-override",
			"project_id":    "proj-fb-mixed-override",
			"paid_tier":     "g1-pro-tier",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: []byte(`{"enabledCreditTypes":["OTHER","GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello mixed explicit override"}]}]}}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	})
	if errExec != nil {
		t.Fatalf("Execute() error: %v", errExec)
	}
	if v1AlphaCalls.Load() != 1 || v1InternalCalls.Load() != 1 {
		t.Fatalf("v1AlphaCalls=%d v1InternalCalls=%d, want 1/1", v1AlphaCalls.Load(), v1InternalCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits").Exists() {
		t.Fatalf("leg 1 v1alpha unexpectedly sent paid credits: %s", string(v1AlphaBody))
	}
	credits := ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Array()
	var hasOther, hasGoogleOne bool
	for _, item := range credits {
		switch item.String() {
		case "OTHER":
			hasOther = true
		case "GOOGLE_ONE_AI":
			hasGoogleOne = true
		}
	}
	if !hasOther || !hasGoogleOne || len(credits) != 2 {
		t.Fatalf("403 fallback enabledCreditTypes = %s, want both OTHER and GOOGLE_ONE_AI (body=%s)", ojson.GetBytesNoCopy(v1InternalBody, "enabledCreditTypes").Raw, string(v1InternalBody))
	}
	if ojson.GetBytesNoCopy(v1InternalBody, "aicode").Exists() || ojson.GetBytesNoCopy(v1InternalBody, "request.aicode").Exists() {
		t.Fatalf("403 fallback leaked aicode field: %s", string(v1InternalBody))
	}
}

func TestAntigravityExecutorSkipsInvalidCustomAICodeBaseURLCandidates(t *testing.T) {
	t.Setenv("AICODE_ENDPOINT_URL", "")
	auth := &cliproxyauth.Auth{
		ID:         "exec-skip-http-to-meta",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if base, biz := resolveAntigravityAICodeBaseURL(auth); base != "https://aicode.googleapis.com" || biz {
		t.Fatalf("resolveAntigravityAICodeBaseURL() = (%q, %v), want (https://aicode.googleapis.com, false)", base, biz)
	}
	if base, preprod := resolveAntigravityAICodeBaseURLWithPreprod(auth, true); base != "https://preprod-aicode.sandbox.googleapis.com" || !preprod {
		t.Fatalf("resolveAntigravityAICodeBaseURLWithPreprod() = (%q, %v), want (https://preprod-aicode.sandbox.googleapis.com, true)", base, preprod)
	}
	crlfAuth := &cliproxyauth.Auth{
		ID:         "exec-crlf-only",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if base, biz := resolveAntigravityAICodeBaseURL(crlfAuth); base != "https://aicode.googleapis.com" || biz {
		t.Fatalf("resolveAntigravityAICodeBaseURL(crlf only) = (%q, %v), want (https://aicode.googleapis.com, false)", base, biz)
	}
}

func TestAntigravityContinuationRuleEnablesPaidCreditsAfterLeg1WithoutCreditsE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	cases := []struct {
		name          string
		fallbackOn403 bool
		streamMode    bool
	}{
		{name: "v1alpha_leg1_to_v1internal_leg2_execute", fallbackOn403: false, streamMode: false},
		{name: "v1alpha_leg1_to_v1internal_leg2_stream", fallbackOn403: false, streamMode: true},
		{name: "403_fallback_leg1_to_v1internal_leg2_execute", fallbackOn403: true, streamMode: false},
		{name: "403_fallback_leg1_to_v1internal_leg2_stream", fallbackOn403: true, streamMode: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			var mu sync.Mutex
			var v1AlphaBody []byte
			var v1InternalBodies [][]byte
			var v1InternalCalls atomic.Int32

			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				switch req.URL.String() {
				case "https://oauth2.googleapis.com/token":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-cont-enable-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
					mu.Lock()
					v1AlphaBody = append([]byte(nil), body...)
					mu.Unlock()
					if tc.fallbackOn403 {
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)),
						}, nil
					}
					sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"part1-"}]},"finishReason":"CONTINUATION","continuationToken":"cont-enable-leg2"}]}` + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
					}, nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
					callNum := v1InternalCalls.Add(1)
					mu.Lock()
					v1InternalBodies = append(v1InternalBodies, append([]byte(nil), body...))
					mu.Unlock()
					if tc.fallbackOn403 && callNum == 1 {
						sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1-"}]},"finishReason":"CONTINUATION","continuationToken":"cont-enable-leg2"}]}}` + "\n\n"
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sse)),
						}, nil
					}
					sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}]}}` + "\n\n"
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(sse)),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				Payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{
							Name:     "claude-sonnet-5-5-high",
							Protocol: "antigravity",
							Exist:    []string{"continuationToken"},
						}},
						Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
					}},
				},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "cont-enable-credits-" + tc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-tok",
					"refresh_token": "rt-cont-enable-" + tc.name,
					"project_id":    "proj-cont-enable",
					"paid_tier":     "g1-pro-tier",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			cliproxyauth.StoreAntigravityModelCatalogFull(ctx, auth, map[string]string{"claude-sonnet-5-5-high": "MODEL_CLAUDE_SONNET_5_5_HIGH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
				Experiences:      map[string]string{"claude-sonnet-5-5-high": "antigravity"},
				RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
			})

			req := cliproxyexecutor.Request{
				Model:   "claude-sonnet-5-5-high",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"continue with credits on leg2"}]}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatOpenAI,
				Stream:         tc.streamMode,
			}

			if tc.streamMode {
				streamRes, errStream := exec.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error: %v", errStream)
				}
				for chunk := range streamRes.Chunks {
					if chunk.Err != nil {
						t.Fatalf("ExecuteStream chunk error: %v", chunk.Err)
					}
				}
			} else {
				if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
					t.Fatalf("Execute() error: %v", errExec)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if ojson.GetBytesNoCopy(v1AlphaBody, "aicode.enabledCredits").Exists() {
				t.Fatalf("leg 1 v1alpha unexpectedly included credits: %s", string(v1AlphaBody))
			}
			wantV1Calls := 1
			if tc.fallbackOn403 {
				wantV1Calls = 2
			}
			if len(v1InternalBodies) != wantV1Calls {
				t.Fatalf("v1InternalBodies count = %d, want %d", len(v1InternalBodies), wantV1Calls)
			}
			if tc.fallbackOn403 {
				if ojson.GetBytesNoCopy(v1InternalBodies[0], "enabledCreditTypes").Exists() {
					t.Fatalf("leg 1 403 fallback unexpectedly included credits: %s", string(v1InternalBodies[0]))
				}
			}
			leg2Body := v1InternalBodies[len(v1InternalBodies)-1]
			if got := ojson.GetBytesNoCopy(leg2Body, "enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
				t.Fatalf("leg 2 continuation dropped user-configured enabledCreditTypes: got %q, want GOOGLE_ONE_AI (body=%s)", got, string(leg2Body))
			}
			if gotTok := ojson.GetBytesNoCopy(leg2Body, "request.continuationToken").String(); gotTok != "cont-enable-leg2" {
				t.Fatalf("leg 2 continuationToken = %q, want cont-enable-leg2", gotTok)
			}
		})
	}
}

func TestAntigravityCreditsLoadCodeAssistHTTP200InBandRPCErrorPreservesBalance(t *testing.T) {
	resetAntigravityAICodeCaches()
	resetAntigravityCreditsRetryState()
	t.Cleanup(func() {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	cases := []struct {
		name string
		body string
	}{
		{name: "top_level_503", body: `{"error":{"code":503,"status":"UNAVAILABLE","message":"backend down"}}`},
		{name: "response_wrapped_503", body: `{"response":{"error":{"code":14,"status":"UNAVAILABLE","message":"wrapped down"}}}`},
		{name: "array_wrapped_503", body: `[{"error":{"code":503,"status":"UNAVAILABLE","message":"array down"}}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var loadCalls atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					_, _ = io.ReadAll(req.Body)
				}
				if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
				if loadCalls.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"250","minimumCreditAmountForUsage":"10"}]}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})

			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "credits-rpc-200-" + tc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token": "broad-tok",
					"project_id":   "proj-rpc-200",
					"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

			// 1. Seed valid credits balance = 250.
			exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
			hintBefore, okBefore := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !okBefore || !hintBefore.Known || !hintBefore.Available || hintBefore.CreditAmount != 250 {
				t.Fatalf("seeded hint = (%+v, %v), want Available=true CreditAmount=250", hintBefore, okBefore)
			}

			// 2. Refresh receives HTTP 200 in-band RPC 503 error -> MUST preserve prior balance!
			exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
			if loadCalls.Load() != 2 {
				t.Fatalf("loadCalls = %d, want 2", loadCalls.Load())
			}
			hintAfter, okAfter := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
			if !okAfter || !hintAfter.Known || !hintAfter.Available || hintAfter.CreditAmount != 250 {
				t.Fatalf("HTTP 200 in-band RPC error wiped prior credits balance: (%+v, %v), want Available=true CreditAmount=250", hintAfter, okAfter)
			}
		})
	}
}

func TestAntigravityHomeAICodeTokenVerifiedBindingE2E(t *testing.T) {
	resetAntigravityAICodeCaches()
	origFetcher := antigravityHomeAICodeTokenFetcher
	origNow := antigravityNow
	antigravityHomeAICodeTokenFetcher = nil
	currentTime := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time { return currentTime }
	t.Cleanup(func() {
		antigravityHomeAICodeTokenFetcher = origFetcher
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var homeCalls atomic.Int32
	var mu sync.Mutex
	var replyPayload string
	var lastHomeKey string
	homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
		if ojson.Get(key, "type").String() != "aicode-token" {
			return nil
		}
		homeCalls.Add(1)
		mu.Lock()
		lastHomeKey = key
		defer mu.Unlock()
		return []byte(replyPayload)
	})
	setHomeReply := func(payload string) {
		mu.Lock()
		replyPayload = payload
		mu.Unlock()
	}

	cfg := &config.Config{
		Home:        homeCfg,
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto},
	}
	exec := NewAntigravityExecutor(cfg)

	// 1. Auth with empty grantScope AND empty observedAccessTokenSHA256 is rejected locally without calling Home.
	authUnbound := &cliproxyauth.Auth{
		ID:                "home-unbound-ag",
		Index:             "home-idx-unbound",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata:          map[string]any{},
	}
	cliproxyauth.StoreAntigravityModelCatalogFull(context.Background(), authUnbound, map[string]string{"gemini-2.5-flash": "MODEL_GEMINI_25_FLASH"}, nil, nil, nil, nil, &cliproxyauth.AntigravityAICodeCatalogMetadata{
		ExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint: true,
		},
		FlagsLoaded:      true,
		RouteFingerprint: cliproxyauth.AntigravitySnapshotRouteFingerprint(authUnbound, cfg),
	})
	if !exec.ShouldPrepareRequestAuth(authUnbound) {
		t.Fatal("ShouldPrepareRequestAuth(unbound Home auth) = false, want true")
	}
	tokUnbound, errUnbound := exec.ensureAICodeAccessToken(context.Background(), authUnbound)
	var unboundStatus statusErr
	if tokUnbound != "" || !errors.As(errUnbound, &unboundStatus) || unboundStatus.code != http.StatusUnauthorized || !unboundStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(unbound) = (%q, %v), want credential-scoped 401", tokUnbound, errUnbound)
	}
	if homeCalls.Load() != 0 {
		t.Fatalf("unbound auth called Home %d time(s), want 0", homeCalls.Load())
	}
	if exec.isInAICodeScopeCooldown(authUnbound, antigravityNow()) {
		t.Fatal("unbound auth must NOT poison aicodeScopeCooldownCache")
	}

	// Build a stamped Home-dispatched credential with both grantScope and access_token hash.
	authStamped := &cliproxyauth.Auth{
		ID:                "home-stamped-ag",
		Index:             "home-idx-stamped",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":                      "broad-stamped-tok",
			"project_id":                        "proj-stamped",
			"expired":                           currentTime.Add(time.Hour).Format(time.RFC3339),
			"cpa_signature_cache_grant":         "grant-scope-stamped-1",
			"cpa_signature_cache_grant_binding": "",
		},
	}
	authStamped.Metadata["cpa_signature_cache_grant_binding"] = antigravitySignatureGrantBinding(authStamped)
	wantGrant := antigravitySignatureGrantIdentity(authStamped)
	if wantGrant != "grant-scope-stamped-1" {
		t.Fatalf("unexpected fixture grant identity = %q", wantGrant)
	}

	// 2. Older/unverified Home response omitting verified_grant_scope is rejected without caching or poisoning cooldown.
	setHomeReply(`{"access_token":"unverified-older-home-tok","expires_in":3600}`)
	tokOld, errOld := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	var oldStatus statusErr
	if tokOld != "" || !errors.As(errOld, &oldStatus) || oldStatus.code != http.StatusUnauthorized || !oldStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(unverified older Home) = (%q, %v), want credential-scoped 401", tokOld, errOld)
	}
	if exec.isInAICodeScopeCooldown(authStamped, antigravityNow()) {
		t.Fatal("unverified older Home response must NOT poison aicodeScopeCooldownCache")
	}
	if _, cached := aicodeAccessTokenCache.Get(antigravityAICodeCacheKey(authStamped)); cached {
		t.Fatal("unverified older Home response must NOT populate aicodeAccessTokenCache")
	}

	// 3. Mismatched verified_grant_scope is rejected without caching or poisoning cooldown.
	setHomeReply(`{"access_token":"mismatched-grant-tok","expires_in":3600,"verified_grant_scope":"grant-scope-other"}`)
	tokMis, errMis := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	var misStatus statusErr
	if tokMis != "" || !errors.As(errMis, &misStatus) || misStatus.code != http.StatusUnauthorized || !misStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(mismatched grant) = (%q, %v), want credential-scoped 401", tokMis, errMis)
	}
	if exec.isInAICodeScopeCooldown(authStamped, antigravityNow()) {
		t.Fatal("mismatched verified_grant_scope must NOT poison aicodeScopeCooldownCache")
	}
	if _, cached := aicodeAccessTokenCache.Get(antigravityAICodeCacheKey(authStamped)); cached {
		t.Fatal("mismatched verified_grant_scope must NOT populate aicodeAccessTokenCache")
	}

	// 4. Verified Home response echoing matching verified_grant_scope and exact single auth/aicode scope succeeds and caches cleanly.
	setHomeReply(`{"access_token":"verified-grant-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-scope-stamped-1"}`)
	callsBeforeVerified := homeCalls.Load()
	tokOK1, errOK1 := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	if errOK1 != nil || tokOK1 != "verified-grant-tok" {
		t.Fatalf("ensureAICodeAccessToken(verified grant) = (%q, %v), want (verified-grant-tok, nil)", tokOK1, errOK1)
	}
	if homeCalls.Load() != callsBeforeVerified+1 {
		t.Fatalf("homeCalls = %d, want %d", homeCalls.Load(), callsBeforeVerified+1)
	}
	tokOK2, errOK2 := exec.ensureAICodeAccessToken(context.Background(), authStamped)
	if errOK2 != nil || tokOK2 != "verified-grant-tok" {
		t.Fatalf("ensureAICodeAccessToken(cached verified grant) = (%q, %v), want (verified-grant-tok, nil)", tokOK2, errOK2)
	}
	if homeCalls.Load() != callsBeforeVerified+1 {
		t.Fatalf("cached verified grant token hit Home again: calls=%d, want %d", homeCalls.Load(), callsBeforeVerified+1)
	}

	// 5. Unstamped auth (grantScope == "", observedAccessTokenSHA256 != ""):
	//    rejects omitted verified_access_token_sha256, then succeeds & caches on matching verified_access_token_sha256.
	authHashOnly := &cliproxyauth.Auth{
		ID:                "home-hash-only-ag",
		Index:             "home-idx-hash-only",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token": "broad-hash-only-tok",
			"project_id":   "proj-hash-only",
			"expired":      currentTime.Add(time.Hour).Format(time.RFC3339),
		},
	}
	wantHash := cliproxyauth.AccessTokenSHA256(authHashOnly)
	if antigravityHomeGrantScope(authHashOnly) != "" || wantHash == "" {
		t.Fatalf("unexpected hash-only fixture: grant=%q hash=%q", antigravityHomeGrantScope(authHashOnly), wantHash)
	}

	setHomeReply(`{"access_token":"unverified-hash-tok","expires_in":3600}`)
	tokUnvHash, errUnvHash := exec.ensureAICodeAccessToken(context.Background(), authHashOnly)
	var unvHashStatus statusErr
	if tokUnvHash != "" || !errors.As(errUnvHash, &unvHashStatus) || unvHashStatus.code != http.StatusUnauthorized || !unvHashStatus.credentialScoped {
		t.Fatalf("ensureAICodeAccessToken(unverified hash-only) = (%q, %v), want credential-scoped 401", tokUnvHash, errUnvHash)
	}
	if exec.isInAICodeScopeCooldown(authHashOnly, antigravityNow()) {
		t.Fatal("unverified hash-only Home response must NOT poison aicodeScopeCooldownCache")
	}
	if _, cached := aicodeAccessTokenCache.Get(antigravityAICodeCacheKey(authHashOnly)); cached {
		t.Fatal("unverified hash-only Home response must NOT populate aicodeAccessTokenCache")
	}

	setHomeReply(`{"access_token":"verified-hash-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_access_token_sha256":"` + wantHash + `"}`)
	callsBeforeHash := homeCalls.Load()
	tokHash1, errHash1 := exec.ensureAICodeAccessToken(context.Background(), authHashOnly)
	if errHash1 != nil || tokHash1 != "verified-hash-tok" {
		t.Fatalf("ensureAICodeAccessToken(verified hash) = (%q, %v), want (verified-hash-tok, nil)", tokHash1, errHash1)
	}
	mu.Lock()
	gotHashKey := lastHomeKey
	mu.Unlock()
	if ojson.Get(gotHashKey, "grant_scope").Exists() {
		t.Fatalf("unstamped Home auth unexpectedly sent grant_scope: %s", gotHashKey)
	}
	if gotReqHash := ojson.Get(gotHashKey, "access_token_sha256").String(); gotReqHash != wantHash {
		t.Fatalf("unstamped Home auth access_token_sha256 = %q, want %q", gotReqHash, wantHash)
	}
	tokHash2, errHash2 := exec.ensureAICodeAccessToken(context.Background(), authHashOnly)
	if errHash2 != nil || tokHash2 != "verified-hash-tok" {
		t.Fatalf("ensureAICodeAccessToken(cached verified hash) = (%q, %v), want (verified-hash-tok, nil)", tokHash2, errHash2)
	}
	if homeCalls.Load() != callsBeforeHash+1 {
		t.Fatalf("cached verified hash token hit Home again: calls=%d, want %d", homeCalls.Load(), callsBeforeHash+1)
	}
}

func TestAntigravityHomePreRequestRefreshGrantVerification(t *testing.T) {
	resetAntigravityAICodeCaches()
	origFetcher := antigravityHomeAICodeTokenFetcher
	origNow := antigravityNow
	antigravityHomeAICodeTokenFetcher = nil
	currentTime := time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time { return currentTime }
	t.Cleanup(func() {
		antigravityHomeAICodeTokenFetcher = origFetcher
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	expiredAt := currentTime.Add(-time.Minute).Format(time.RFC3339)
	futureAt := currentTime.Add(time.Hour).Format(time.RFC3339)

	var mu sync.Mutex
	var refreshReply string
	var aicodeTokenReply string
	var refreshCalls, aicodeTokenCalls, v1AlphaCalls atomic.Int32
	var lastAICodeAuth string

	homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
		mu.Lock()
		defer mu.Unlock()
		switch ojson.Get(key, "type").String() {
		case "refresh":
			refreshCalls.Add(1)
			return []byte(refreshReply)
		case "aicode-token":
			aicodeTokenCalls.Add(1)
			return []byte(aicodeTokenReply)
		default:
			return nil
		}
	})
	setReplies := func(refPayload, aicodePayload string) {
		mu.Lock()
		refreshReply = refPayload
		aicodeTokenReply = aicodePayload
		mu.Unlock()
	}

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://aicode.googleapis.com/v1alpha:generateContent" {
			return nil, errors.New("unexpected upstream URL: " + req.URL.String())
		}
		v1AlphaCalls.Add(1)
		mu.Lock()
		lastAICodeAuth = req.Header.Get("Authorization")
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"rotated-grant-ok"}]}}]}`)),
		}, nil
	})

	cfg := &config.Config{
		Home:        homeCfg,
		Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
	}
	exec := NewAntigravityExecutor(cfg)
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	makeStampedAuth := func(accessToken, grantScope string) *cliproxyauth.Auth {
		a := &cliproxyauth.Auth{
			ID:                "home-prereq-ag",
			Index:             "home-idx-prereq",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token": accessToken,
				"project_id":   "proj-prereq",
				"paid_tier":    "g1-pro-tier",
				"expired":      expiredAt,
			},
		}
		if grantScope != "" {
			a.Metadata[antigravitySignatureGrantScopeMetadataKey] = grantScope
			a.Metadata[antigravitySignatureGrantBindingMetadataKey] = antigravitySignatureGrantBinding(a)
		}
		return a
	}
	makeRefreshEnvelope := func(accessToken, grantScope string) string {
		metaDoc := ojson.NewDocString("{}")
		_ = metaDoc.Set("access_token", accessToken)
		_ = metaDoc.Set("project_id", "proj-prereq")
		_ = metaDoc.Set("paid_tier", "g1-pro-tier")
		_ = metaDoc.Set("expires_in", 3600)
		_ = metaDoc.Set("expired", futureAt)
		if grantScope != "" {
			tmp := &cliproxyauth.Auth{Metadata: map[string]any{"access_token": accessToken}}
			_ = metaDoc.Set(antigravitySignatureGrantScopeMetadataKey, grantScope)
			_ = metaDoc.Set(antigravitySignatureGrantBindingMetadataKey, antigravitySignatureGrantBinding(tmp))
		}
		envDoc := ojson.NewDocString("{}")
		_ = envDoc.Set("auth.id", "home-prereq-ag")
		_ = envDoc.Set("auth.provider", "antigravity")
		_ = envDoc.Set("auth.status", "active")
		_ = envDoc.SetRaw("auth.metadata", metaDoc.String())
		_ = envDoc.Set("auth_index", "home-idx-prereq")
		return envDoc.String()
	}

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}

	t.Run("same grant normal token rotation is accepted and succeeds", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		authA := makeStampedAuth("at-a-expired", "grant-G1")
		setReplies(
			makeRefreshEnvelope("at-a-rotated", "grant-G1"),
			`{"access_token":"aicode-g1-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-G1"}`,
		)
		refBefore := refreshCalls.Load()
		aicodeBefore := aicodeTokenCalls.Load()
		v1AlphaBefore := v1AlphaCalls.Load()

		if _, errExec := exec.Execute(ctx, authA, req, opts); errExec != nil {
			t.Fatalf("Execute(same grant rotation) error = %v", errExec)
		}
		if refreshCalls.Load() != refBefore+1 || aicodeTokenCalls.Load() != aicodeBefore+1 || v1AlphaCalls.Load() != v1AlphaBefore+1 {
			t.Fatalf("unexpected call counts: refresh=%d aicode=%d v1alpha=%d", refreshCalls.Load()-refBefore, aicodeTokenCalls.Load()-aicodeBefore, v1AlphaCalls.Load()-v1AlphaBefore)
		}
		mu.Lock()
		gotAuth := lastAICodeAuth
		mu.Unlock()
		if gotAuth != "Bearer aicode-g1-tok" {
			t.Fatalf("v1alpha Authorization = %q, want Bearer aicode-g1-tok", gotAuth)
		}
	})

	t.Run("same auth_index account swap G1 to G2 is rejected and never overwrites auth", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		authA := makeStampedAuth("at-a-expired-swap", "grant-G1")
		setReplies(
			makeRefreshEnvelope("at-b-account-swap", "grant-G2"),
			`{"access_token":"aicode-g2-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-G2"}`,
		)
		refBefore := refreshCalls.Load()
		aicodeBefore := aicodeTokenCalls.Load()
		v1AlphaBefore := v1AlphaCalls.Load()

		// Direct pre-request refresh must reject Account B and return nil updatedAuth.
		tok, updated, _, errEnsure := exec.ensureAccessTokenWithOptions(ctx, authA, false)
		var stErr statusErr
		if tok != "" || updated != nil || !errors.As(errEnsure, &stErr) || stErr.code != http.StatusUnauthorized || !stErr.credentialScoped {
			t.Fatalf("ensureAccessTokenWithOptions(G1->G2 swap) = (%q, %v, %v), want credential-scoped 401 and nil updated auth", tok, updated, errEnsure)
		}
		if authA.Metadata["access_token"] != "at-a-expired-swap" || antigravityHomeGrantScope(authA) != "grant-G1" {
			t.Fatalf("authA was mutated after rejected swap: access_token=%v grant=%q", authA.Metadata["access_token"], antigravityHomeGrantScope(authA))
		}

		// Full Execute must reject before downstream aicode-token or inference.
		_, errExec := exec.Execute(ctx, authA, req, opts)
		var execErr statusErr
		if !errors.As(errExec, &execErr) || execErr.code != http.StatusUnauthorized || !execErr.credentialScoped {
			t.Fatalf("Execute(G1->G2 swap) err = %v, want credential-scoped 401", errExec)
		}
		if refreshCalls.Load() != refBefore+2 {
			t.Fatalf("refreshCalls = %d, want %d", refreshCalls.Load()-refBefore, 2)
		}
		if aicodeTokenCalls.Load() != aicodeBefore {
			t.Fatalf("rejected account swap leaked into downstream aicode-token (%d calls)", aicodeTokenCalls.Load()-aicodeBefore)
		}
		if v1AlphaCalls.Load() != v1AlphaBefore {
			t.Fatalf("rejected account swap leaked into upstream inference (%d calls)", v1AlphaCalls.Load()-v1AlphaBefore)
		}
		if authA.Metadata["access_token"] != "at-a-expired-swap" || antigravityHomeGrantScope(authA) != "grant-G1" {
			t.Fatalf("authA was mutated during Execute swap rejection: access_token=%v grant=%q", authA.Metadata["access_token"], antigravityHomeGrantScope(authA))
		}
	})

	t.Run("grant G1 to missing grant and empty grant to unexpected G2 are both rejected", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		authStamped := makeStampedAuth("at-a-expired-nogrant", "grant-G1")
		setReplies(makeRefreshEnvelope("at-b-no-grant", ""), "")
		tokMissing, updMissing, _, errMissing := exec.ensureAccessTokenWithOptions(ctx, authStamped, false)
		var missingErr statusErr
		if tokMissing != "" || updMissing != nil || !errors.As(errMissing, &missingErr) || missingErr.code != http.StatusUnauthorized || !missingErr.credentialScoped {
			t.Fatalf("G1->empty grant = (%q, %v, %v), want credential-scoped 401", tokMissing, updMissing, errMissing)
		}

		authUnstamped := makeStampedAuth("at-a-unstamped", "")
		setReplies(makeRefreshEnvelope("at-b-with-grant", "grant-G2"), "")
		tokUnexpected, updUnexpected, _, errUnexpected := exec.ensureAccessTokenWithOptions(ctx, authUnstamped, false)
		var unexpectedErr statusErr
		if tokUnexpected != "" || updUnexpected != nil || !errors.As(errUnexpected, &unexpectedErr) || unexpectedErr.code != http.StatusUnauthorized || !unexpectedErr.credentialScoped {
			t.Fatalf("empty->G2 grant = (%q, %v, %v), want credential-scoped 401", tokUnexpected, updUnexpected, errUnexpected)
		}
	})

	t.Run("both grant-less on same auth_index with different AccessTokenSHA256 is rejected on ensureAccessTokenWithOptions and Refresh", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		authA := makeStampedAuth("at-grantless-account-a", "")
		setReplies(makeRefreshEnvelope("at-grantless-account-b", ""), "")

		tokEnsure, updEnsure, _, errEnsure := exec.ensureAccessTokenWithOptions(ctx, authA, false)
		var ensureErr statusErr
		if tokEnsure != "" || updEnsure != nil || !errors.As(errEnsure, &ensureErr) || ensureErr.code != http.StatusUnauthorized || !ensureErr.credentialScoped {
			t.Fatalf("ensureAccessTokenWithOptions(grant-less different digest) = (%q, %v, %v), want credential-scoped 401 and nil updated auth", tokEnsure, updEnsure, errEnsure)
		}
		if authA.Metadata["access_token"] != "at-grantless-account-a" {
			t.Fatalf("authA mutated after rejected ensureAccessTokenWithOptions: access_token=%v", authA.Metadata["access_token"])
		}

		refreshed, errRefresh := exec.Refresh(ctx, authA)
		var refreshErr statusErr
		if refreshed != nil || !errors.As(errRefresh, &refreshErr) || refreshErr.code != http.StatusUnauthorized || !refreshErr.credentialScoped {
			t.Fatalf("Refresh(grant-less different digest) = (%v, %v), want nil auth and credential-scoped 401", refreshed, errRefresh)
		}
		if authA.Metadata["access_token"] != "at-grantless-account-a" {
			t.Fatalf("authA mutated after rejected Refresh: access_token=%v", authA.Metadata["access_token"])
		}

		// Empty access_token digest on either side must also fail closed.
		authEmpty := makeStampedAuth("", "")
		setReplies(makeRefreshEnvelope("", ""), "")
		tokEmpty, updEmpty, _, errEmptyEnsure := exec.ensureAccessTokenWithOptions(ctx, authEmpty, false)
		var emptyEnsureErr statusErr
		if tokEmpty != "" || updEmpty != nil || !errors.As(errEmptyEnsure, &emptyEnsureErr) || emptyEnsureErr.code != http.StatusUnauthorized || !emptyEnsureErr.credentialScoped {
			t.Fatalf("ensureAccessTokenWithOptions(grant-less empty digest) = (%q, %v, %v), want credential-scoped 401", tokEmpty, updEmpty, errEmptyEnsure)
		}
		refEmpty, errEmptyRefresh := exec.Refresh(ctx, authEmpty)
		var emptyRefreshErr statusErr
		if refEmpty != nil || !errors.As(errEmptyRefresh, &emptyRefreshErr) || emptyRefreshErr.code != http.StatusUnauthorized || !emptyRefreshErr.credentialScoped {
			t.Fatalf("Refresh(grant-less empty digest) = (%v, %v), want credential-scoped 401", refEmpty, errEmptyRefresh)
		}
	})

	t.Run("both grant-less on same auth_index with identical non-empty AccessTokenSHA256 is accepted", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		authA := makeStampedAuth("at-grantless-identical", "")
		setReplies(makeRefreshEnvelope("at-grantless-identical", ""), "")

		tokEnsure, updEnsure, _, errEnsure := exec.ensureAccessTokenWithOptions(ctx, authA, false)
		if errEnsure != nil || tokEnsure != "at-grantless-identical" || updEnsure == nil {
			t.Fatalf("ensureAccessTokenWithOptions(grant-less identical digest) = (%q, %v, %v), want accepted token and non-nil auth", tokEnsure, updEnsure, errEnsure)
		}
		if gotExp := updEnsure.Metadata["expired"]; gotExp != futureAt {
			t.Fatalf("ensureAccessTokenWithOptions updated expired = %v, want %q", gotExp, futureAt)
		}

		refreshed, errRefresh := exec.Refresh(ctx, authA)
		if errRefresh != nil || refreshed == nil {
			t.Fatalf("Refresh(grant-less identical digest) = (%v, %v), want non-nil auth and nil error", refreshed, errRefresh)
		}
		if refreshed.Metadata["access_token"] != "at-grantless-identical" || refreshed.Metadata["expired"] != futureAt {
			t.Fatalf("Refresh(grant-less identical digest) metadata = %+v, want token=at-grantless-identical expired=%q", refreshed.Metadata, futureAt)
		}
	})

	t.Run("public Refresh accepts same grant G1 to G1 rotation and rejects G1 to G2 swap", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		authG1 := makeStampedAuth("at-refresh-g1-old", "grant-G1")

		// Same grant G1 -> G1 rotation succeeds on public Refresh.
		setReplies(makeRefreshEnvelope("at-refresh-g1-new", "grant-G1"), "")
		refreshedG1, errG1 := exec.Refresh(ctx, authG1)
		if errG1 != nil || refreshedG1 == nil {
			t.Fatalf("Refresh(G1->G1) = (%v, %v), want non-nil auth and nil error", refreshedG1, errG1)
		}
		if refreshedG1.Metadata["access_token"] != "at-refresh-g1-new" || antigravityHomeGrantScope(refreshedG1) != "grant-G1" {
			t.Fatalf("Refresh(G1->G1) returned access_token=%v grant=%q, want at-refresh-g1-new/grant-G1", refreshedG1.Metadata["access_token"], antigravityHomeGrantScope(refreshedG1))
		}

		// Swapped grant G1 -> G2 is rejected on public Refresh without mutating authG1.
		setReplies(makeRefreshEnvelope("at-refresh-g2-swap", "grant-G2"), "")
		refreshedG2, errG2 := exec.Refresh(ctx, authG1)
		var swapErr statusErr
		if refreshedG2 != nil || !errors.As(errG2, &swapErr) || swapErr.code != http.StatusUnauthorized || !swapErr.credentialScoped {
			t.Fatalf("Refresh(G1->G2) = (%v, %v), want nil auth and credential-scoped 401", refreshedG2, errG2)
		}
		if authG1.Metadata["access_token"] != "at-refresh-g1-old" || antigravityHomeGrantScope(authG1) != "grant-G1" {
			t.Fatalf("authG1 mutated after rejected Refresh(G1->G2): access_token=%v grant=%q", authG1.Metadata["access_token"], antigravityHomeGrantScope(authG1))
		}
	})
}

func TestAntigravityAICodeCacheAndSingleflightBindingIsolation(t *testing.T) {
	resetAntigravityAICodeCaches()
	origFetcher := antigravityHomeAICodeTokenFetcher
	origNow := antigravityNow
	currentTime := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time { return currentTime }
	t.Cleanup(func() {
		antigravityHomeAICodeTokenFetcher = origFetcher
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})

	exec := NewAntigravityExecutor(&config.Config{
		Home: config.HomeConfig{Enabled: true},
	})

	// Two credentials with identical ID, Index, and RegistrationEpoch, NO grant
	// scope, and different nested Metadata["token"]["access_token"].
	authNestedA := &cliproxyauth.Auth{
		ID:                "shared-ag-id",
		Index:             "shared-ag-index",
		Provider:          "antigravity",
		RegistrationEpoch: 5,
		Metadata: map[string]any{
			"token": map[string]any{
				"access_token": "nested-broad-token-A",
			},
		},
	}
	authNestedB := &cliproxyauth.Auth{
		ID:                "shared-ag-id",
		Index:             "shared-ag-index",
		Provider:          "antigravity",
		RegistrationEpoch: 5,
		Metadata: map[string]any{
			"token": map[string]any{
				"access_token": "nested-broad-token-B",
			},
		},
	}
	digestA := cliproxyauth.AccessTokenSHA256(authNestedA)
	digestB := cliproxyauth.AccessTokenSHA256(authNestedB)
	keyA := antigravityAICodeCacheKey(authNestedA)
	keyB := antigravityAICodeCacheKey(authNestedB)
	if keyA == "" || keyB == "" || keyA == keyB {
		t.Fatalf("nested auth cache keys must be distinct and non-empty: keyA=%q keyB=%q", keyA, keyB)
	}
	if !strings.Contains(keyA, "access_sha256:"+digestA) || !strings.Contains(keyB, "access_sha256:"+digestB) {
		t.Fatalf("cache keys must carry exact full access_sha256 digest: keyA=%q keyB=%q", keyA, keyB)
	}

	// 1. Warm cache and scope cooldown isolation between nested-token credentials.
	var fetchCalls atomic.Int32
	antigravityHomeAICodeTokenFetcher = func(_ context.Context, authIndex, grantScope, observedSHA256 string) (string, int, error) {
		fetchCalls.Add(1)
		if grantScope != "" {
			t.Errorf("unexpected grantScope %q for unstamped nested-token auth", grantScope)
		}
		switch observedSHA256 {
		case digestA:
			return "aicode-tok-for-A", 3600, nil
		case digestB:
			return "aicode-tok-for-B", 3600, nil
		default:
			return "", 0, home.ErrAuthNotFound
		}
	}

	tokA, errA := exec.ensureAICodeAccessToken(context.Background(), authNestedA)
	if errA != nil || tokA != "aicode-tok-for-A" {
		t.Fatalf("ensureAICodeAccessToken(A) = (%q, %v), want (aicode-tok-for-A, nil)", tokA, errA)
	}
	tokB, errB := exec.ensureAICodeAccessToken(context.Background(), authNestedB)
	if errB != nil || tokB != "aicode-tok-for-B" {
		t.Fatalf("ensureAICodeAccessToken(B) = (%q, %v), want (aicode-tok-for-B, nil) without hitting A warm cache", tokB, errB)
	}
	if fetchCalls.Load() != 2 {
		t.Fatalf("fetchCalls = %d, want 2 (A and B must not share warm cache)", fetchCalls.Load())
	}

	// Marking A in scope cooldown must not put B in cooldown.
	exec.markAICodeScopeMissing(authNestedA, currentTime)
	if !exec.isInAICodeScopeCooldown(authNestedA, currentTime) {
		t.Fatal("authNestedA should be in scope cooldown")
	}
	if exec.isInAICodeScopeCooldown(authNestedB, currentTime) {
		t.Fatal("authNestedB must NOT inherit authNestedA scope cooldown")
	}
	tokBCached, errBCached := exec.ensureAICodeAccessToken(context.Background(), authNestedB)
	if errBCached != nil || tokBCached != "aicode-tok-for-B" {
		t.Fatalf("authNestedB after A cooldown = (%q, %v), want cached (aicode-tok-for-B, nil)", tokBCached, errBCached)
	}

	// 2. Concurrent singleflight calls for A and B must NOT coalesce in aicodeRefreshGroup.
	resetAntigravityAICodeCaches()
	entered := make(chan string, 2)
	release := make(chan struct{})
	antigravityHomeAICodeTokenFetcher = func(_ context.Context, _, _, observedSHA256 string) (string, int, error) {
		entered <- observedSHA256
		<-release
		switch observedSHA256 {
		case digestA:
			return "concurrent-tok-A", 3600, nil
		case digestB:
			return "concurrent-tok-B", 3600, nil
		default:
			return "", 0, home.ErrAuthNotFound
		}
	}

	type callResult struct {
		token string
		err   error
	}
	resA := make(chan callResult, 1)
	resB := make(chan callResult, 1)
	go func() {
		tok, errCall := exec.ensureAICodeAccessToken(context.Background(), authNestedA)
		resA <- callResult{token: tok, err: errCall}
	}()
	go func() {
		tok, errCall := exec.ensureAICodeAccessToken(context.Background(), authNestedB)
		resB <- callResult{token: tok, err: errCall}
	}()

	seenDigests := make(map[string]bool, 2)
	for range 2 {
		select {
		case d := <-entered:
			seenDigests[d] = true
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("authNestedA and authNestedB coalesced in aicodeRefreshGroup instead of running concurrently")
		}
	}
	close(release)
	rA := <-resA
	rB := <-resB
	if !seenDigests[digestA] || !seenDigests[digestB] {
		t.Fatalf("concurrent digests seen = %+v, want both A and B", seenDigests)
	}
	if rA.err != nil || rA.token != "concurrent-tok-A" || rB.err != nil || rB.token != "concurrent-tok-B" {
		t.Fatalf("concurrent results = A:(%q,%v) B:(%q,%v), want isolated tokens", rA.token, rA.err, rB.token, rB.err)
	}

	// 3. An auth with NO binding at all (refresh_token="", grantScope="", access_token="")
	//    must NEVER hit warm cache even if legacy bare keys or empty key are pre-seeded.
	resetAntigravityAICodeCaches()
	authUnbound := &cliproxyauth.Auth{
		ID:                "shared-ag-id",
		Index:             "shared-ag-index",
		Provider:          "antigravity",
		RegistrationEpoch: 5,
		Metadata:          map[string]any{},
	}
	if got := antigravityAICodeCacheKey(authUnbound); got != "" {
		t.Fatalf("unbound auth cache key = %q, want empty", got)
	}
	for _, poisonedKey := range []string{"", "id:shared-ag-id||epoch:5", "index:shared-ag-index||epoch:5"} {
		aicodeAccessTokenCache.Set(poisonedKey, antigravityAICodeTokenEntry{
			accessToken: "poisoned-warm-token",
			expiresAt:   currentTime.Add(time.Hour),
		})
	}
	var unboundHomeCalls atomic.Int32
	antigravityHomeAICodeTokenFetcher = func(_ context.Context, _, _, _ string) (string, int, error) {
		unboundHomeCalls.Add(1)
		return "should-never-be-called", 3600, nil
	}
	tokUnbound, errUnbound := exec.ensureAICodeAccessToken(context.Background(), authUnbound)
	var unboundErr statusErr
	if tokUnbound != "" || !errors.As(errUnbound, &unboundErr) || unboundErr.code != http.StatusUnauthorized || !unboundErr.credentialScoped {
		t.Fatalf("unbound auth ensureAICodeAccessToken = (%q, %v), want credential-scoped 401", tokUnbound, errUnbound)
	}
	if unboundHomeCalls.Load() != 0 {
		t.Fatalf("unbound auth called Home %d time(s), want 0", unboundHomeCalls.Load())
	}

	// 4. Standalone mode without refresh_token must NEVER hit warm cache populated
	//    under the same auth access_sha256 key.
	antigravityHomeAICodeTokenFetcher = nil
	standaloneExec := NewAntigravityExecutor(&config.Config{})
	aicodeAccessTokenCache.Set(antigravityAICodeCacheKey(authNestedA), antigravityAICodeTokenEntry{
		accessToken: "warm-token-must-not-be-reused-standalone",
		expiresAt:   currentTime.Add(time.Hour),
	})
	tokStandalone, errStandalone := standaloneExec.ensureAICodeAccessToken(context.Background(), authNestedA)
	if tokStandalone != "" || !errors.Is(errStandalone, errAICodeScopeMissing) {
		t.Fatalf("standalone without refresh_token = (%q, %v), want (\"\", errAICodeScopeMissing)", tokStandalone, errStandalone)
	}
}

type antigravityEnsureAccessTokenHarness struct {
	*AntigravityExecutor
	mu         sync.Mutex
	gotToken   string
	gotUpdated *cliproxyauth.Auth
	gotErr     error
}

func (h *antigravityEnsureAccessTokenHarness) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, _ *http.Request) (*http.Response, error) {
	token, updated, _, errEnsure := h.AntigravityExecutor.ensureAccessTokenWithOptions(ctx, auth, false)
	h.mu.Lock()
	h.gotToken = token
	h.gotUpdated = updated
	h.gotErr = errEnsure
	h.mu.Unlock()
	if errEnsure != nil {
		return nil, errEnsure
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestAntigravityHomeRefreshRejectsConcurrentlyReplacedManagerSnapshot(t *testing.T) {
	resetAntigravityAICodeCaches()
	origNow := antigravityNow
	now := time.Now().UTC()
	antigravityNow = func() time.Time { return now }
	t.Cleanup(func() {
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})

	expiredAt := now.Add(-time.Minute).Format(time.RFC3339)
	futureAt := now.Add(time.Hour).Format(time.RFC3339)

	refreshInFlight := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	closeRelease := func() {
		releaseOnce.Do(func() {
			close(releaseRefresh)
		})
	}
	defer closeRelease()

	var refreshCalls atomic.Int32
	makeRefreshEnvelope := func(accessToken, grantScope string) []byte {
		metaDoc := ojson.NewDocString("{}")
		_ = metaDoc.Set("access_token", accessToken)
		_ = metaDoc.Set("project_id", "proj-concurrent-a")
		_ = metaDoc.Set("expires_in", 3600)
		_ = metaDoc.Set("expired", futureAt)
		if grantScope != "" {
			tmp := &cliproxyauth.Auth{Metadata: map[string]any{"access_token": accessToken}}
			_ = metaDoc.Set(antigravitySignatureGrantScopeMetadataKey, grantScope)
			_ = metaDoc.Set(antigravitySignatureGrantBindingMetadataKey, antigravitySignatureGrantBinding(tmp))
		}
		envDoc := ojson.NewDocString("{}")
		_ = envDoc.Set("auth.id", "ag-concurrent-replace-home")
		_ = envDoc.Set("auth.provider", "antigravity")
		_ = envDoc.Set("auth.status", "active")
		_ = envDoc.SetRaw("auth.metadata", metaDoc.String())
		_ = envDoc.Set("auth_index", "home-idx-concurrent-replace")
		return envDoc.Bytes()
	}

	homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
		if ojson.Get(key, "type").String() != "refresh" {
			return nil
		}
		refreshCalls.Add(1)
		enteredOnce.Do(func() {
			close(refreshInFlight)
		})
		<-releaseRefresh
		// Home returns a valid rotated Account A token so the callback's own
		// continuity check passes before RefreshExecutionAuth detects baseSuperseded.
		return makeRefreshEnvelope("at-account-a-rotated", "grant-G1")
	})

	cfg := &config.Config{Home: homeCfg}
	harness := &antigravityEnsureAccessTokenHarness{
		AntigravityExecutor: NewAntigravityExecutor(cfg),
	}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(harness)

	authA := &cliproxyauth.Auth{
		ID:       "ag-concurrent-replace-home",
		Index:    "home-idx-concurrent-replace",
		Provider: "antigravity",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"access_token": "at-account-a-expired",
			"project_id":   "proj-concurrent-a",
			"expired":      expiredAt,
		},
	}
	authA.Metadata[antigravitySignatureGrantScopeMetadataKey] = "grant-G1"
	authA.Metadata[antigravitySignatureGrantBindingMetadataKey] = antigravitySignatureGrantBinding(authA)

	registeredA, errReg := manager.Register(context.Background(), authA)
	if errReg != nil || registeredA == nil {
		t.Fatalf("manager.Register(authA) = (%v, %v), want registered auth", registeredA, errReg)
	}

	req, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.test/antigravity", nil)
	if errReq != nil {
		t.Fatalf("http.NewRequestWithContext() error = %v", errReq)
	}

	type httpCallResult struct {
		resp *http.Response
		err  error
	}
	doneCh := make(chan httpCallResult, 1)
	go func() {
		resp, errHTTP := manager.HttpRequest(context.Background(), registeredA, req)
		doneCh <- httpCallResult{resp: resp, err: errHTTP}
	}()

	select {
	case <-refreshInFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Home refresh to start inside RefreshExecutionAuth")
	}

	// Concurrently replace the registered credential in Manager with Account B
	// (different grant) while RefreshExecutionAuth is in flight.
	authB := registeredA.Clone()
	authB.Metadata = map[string]any{
		"access_token": "at-account-b-fresh",
		"project_id":   "proj-concurrent-b",
		"expired":      futureAt,
	}
	authB.Metadata[antigravitySignatureGrantScopeMetadataKey] = "grant-G2"
	authB.Metadata[antigravitySignatureGrantBindingMetadataKey] = antigravitySignatureGrantBinding(authB)

	savedB, errUpdate := manager.Update(context.Background(), authB)
	if errUpdate != nil || savedB == nil {
		t.Fatalf("manager.Update(authB) = (%v, %v), want committed Account B", savedB, errUpdate)
	}
	if savedB.CredentialVersion <= registeredA.CredentialVersion {
		t.Fatalf("Account B CredentialVersion = %d, want > %d", savedB.CredentialVersion, registeredA.CredentialVersion)
	}

	closeRelease()

	var callRes httpCallResult
	select {
	case callRes = <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for manager.HttpRequest to finish")
	}
	if callRes.resp != nil && callRes.resp.Body != nil {
		if errClose := callRes.resp.Body.Close(); errClose != nil {
			t.Errorf("close response body error = %v", errClose)
		}
	}

	var stErr statusErr
	if !errors.As(callRes.err, &stErr) || stErr.code != http.StatusUnauthorized || !stErr.credentialScoped {
		t.Fatalf("manager.HttpRequest error = %v, want credential-scoped 401", callRes.err)
	}

	harness.mu.Lock()
	gotToken := harness.gotToken
	gotUpdated := harness.gotUpdated
	gotErr := harness.gotErr
	harness.mu.Unlock()

	if gotToken != "" || gotUpdated != nil {
		t.Fatalf("ensureAccessTokenWithOptions returned (%q, %v), want empty token and nil auth (must never return Account B token)", gotToken, gotUpdated)
	}
	var ensureErr statusErr
	if !errors.As(gotErr, &ensureErr) || ensureErr.code != http.StatusUnauthorized || !ensureErr.credentialScoped {
		t.Fatalf("ensureAccessTokenWithOptions error = %v, want credential-scoped 401", gotErr)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("Home refresh calls = %d, want 1", refreshCalls.Load())
	}
	if registeredA.Metadata["access_token"] != "at-account-a-expired" || antigravityHomeGrantScope(registeredA) != "grant-G1" {
		t.Fatalf("registeredA mutated after rejected snapshot: access_token=%v grant=%q", registeredA.Metadata["access_token"], antigravityHomeGrantScope(registeredA))
	}
	currentInMgr, okCurrent := manager.GetByID("ag-concurrent-replace-home")
	if !okCurrent || currentInMgr == nil || currentInMgr.Metadata["access_token"] != "at-account-b-fresh" || antigravityHomeGrantScope(currentInMgr) != "grant-G2" {
		t.Fatalf("manager current auth = %+v (ok=%v), want Account B preserved in manager", currentInMgr, okCurrent)
	}
}

func TestAntigravityHomeRefreshConsecutiveGrantlessIdentityPreserved(t *testing.T) {
	resetAntigravityAICodeCaches()
	origNow := antigravityNow
	var timeMu sync.Mutex
	currentTime := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	antigravityNow = func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return currentTime
	}
	setCurrentTime := func(next time.Time) {
		timeMu.Lock()
		currentTime = next
		timeMu.Unlock()
	}
	t.Cleanup(func() {
		antigravityNow = origNow
		resetAntigravityAICodeCaches()
	})

	expiredAt := currentTime.Add(-time.Minute).Format(time.RFC3339)
	future1 := currentTime.Add(time.Hour).Format(time.RFC3339)
	future2 := currentTime.Add(3 * time.Hour).Format(time.RFC3339)

	var replyMu sync.Mutex
	var refreshReply []byte
	var refreshCalls atomic.Int32
	setReply := func(expired string) {
		metaDoc := ojson.NewDocString("{}")
		_ = metaDoc.Set("access_token", "at-grantless-consecutive")
		_ = metaDoc.Set("project_id", "proj-grantless")
		_ = metaDoc.Set("email", "grantless@example.com")
		_ = metaDoc.Set("expires_in", 3600)
		_ = metaDoc.Set("expired", expired)
		envDoc := ojson.NewDocString("{}")
		_ = envDoc.Set("auth.id", "ag-grantless-consecutive")
		_ = envDoc.Set("auth.provider", "antigravity")
		_ = envDoc.Set("auth.status", "active")
		_ = envDoc.SetRaw("auth.metadata", metaDoc.String())
		_ = envDoc.Set("auth_index", "home-idx-grantless-consecutive")
		replyMu.Lock()
		refreshReply = envDoc.Bytes()
		replyMu.Unlock()
	}

	homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
		if ojson.Get(key, "type").String() != "refresh" {
			return nil
		}
		refreshCalls.Add(1)
		replyMu.Lock()
		defer replyMu.Unlock()
		return append([]byte(nil), refreshReply...)
	})

	exec := NewAntigravityExecutor(&config.Config{Home: homeCfg})

	makeGrantlessAuth := func() *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       "ag-grantless-consecutive",
			Index:    "home-idx-grantless-consecutive",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token": "at-grantless-consecutive",
				"project_id":   "proj-grantless",
				"email":        "grantless@example.com",
				"expired":      expiredAt,
			},
		}
	}

	assertGrantlessUnchanged := func(t *testing.T, label string, auth *cliproxyauth.Auth, wantExpired, wantScope string) {
		t.Helper()
		if auth == nil {
			t.Fatalf("%s returned nil auth", label)
		}
		if gotGrant := antigravityHomeGrantScope(auth); gotGrant != "" {
			t.Fatalf("%s synthesized local grant %q onto grant-less auth", label, gotGrant)
		}
		if _, hasScope := auth.Metadata[antigravitySignatureGrantScopeMetadataKey]; hasScope {
			t.Fatalf("%s unexpectedly wrote %s metadata key", label, antigravitySignatureGrantScopeMetadataKey)
		}
		if _, hasBinding := auth.Metadata[antigravitySignatureGrantBindingMetadataKey]; hasBinding {
			t.Fatalf("%s unexpectedly wrote %s metadata key", label, antigravitySignatureGrantBindingMetadataKey)
		}
		if auth.Metadata["access_token"] != "at-grantless-consecutive" || auth.Metadata["expired"] != wantExpired {
			t.Fatalf("%s metadata = %+v, want access_token=at-grantless-consecutive expired=%q", label, auth.Metadata, wantExpired)
		}
		if gotScope := antigravitySignatureCacheScope(auth); gotScope != wantScope {
			t.Fatalf("%s signature cache scope = %q, want %q", label, gotScope, wantScope)
		}
	}

	t.Run("Refresh succeeds across two consecutive grant-less Home refreshes", func(t *testing.T) {
		initial := makeGrantlessAuth()
		scopeBefore := antigravitySignatureCacheScope(initial)
		refBefore := refreshCalls.Load()

		setReply(future1)
		first, errFirst := exec.Refresh(context.Background(), initial)
		if errFirst != nil {
			t.Fatalf("first Refresh() error = %v", errFirst)
		}
		assertGrantlessUnchanged(t, "first Refresh()", first, future1, scopeBefore)

		setReply(future2)
		second, errSecond := exec.Refresh(context.Background(), first)
		if errSecond != nil {
			t.Fatalf("second Refresh() with first Refresh output error = %v", errSecond)
		}
		assertGrantlessUnchanged(t, "second Refresh()", second, future2, scopeBefore)

		if gotCalls := refreshCalls.Load() - refBefore; gotCalls != 2 {
			t.Fatalf("Refresh() Home refresh calls = %d, want 2", gotCalls)
		}
	})

	t.Run("ensureAccessTokenWithOptions succeeds across two consecutive grant-less Home refreshes", func(t *testing.T) {
		setCurrentTime(time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC))
		initial := makeGrantlessAuth()
		scopeBefore := antigravitySignatureCacheScope(initial)
		refBefore := refreshCalls.Load()

		setReply(future1)
		tok1, upd1, _, errFirst := exec.ensureAccessTokenWithOptions(context.Background(), initial, false)
		if errFirst != nil || tok1 != "at-grantless-consecutive" {
			t.Fatalf("first ensureAccessTokenWithOptions() = (%q, %v, %v), want token and nil error", tok1, upd1, errFirst)
		}
		assertGrantlessUnchanged(t, "first ensureAccessTokenWithOptions()", upd1, future1, scopeBefore)

		// Advance the deterministic clock past future1 so the returned auth
		// naturally requires a second Home refresh without mutating upd1.
		setCurrentTime(time.Date(2026, 6, 5, 14, 0, 0, 0, time.UTC))
		setReply(future2)
		tok2, upd2, _, errSecond := exec.ensureAccessTokenWithOptions(context.Background(), upd1, false)
		if errSecond != nil || tok2 != "at-grantless-consecutive" {
			t.Fatalf("second ensureAccessTokenWithOptions() = (%q, %v, %v), want token and nil error", tok2, upd2, errSecond)
		}
		assertGrantlessUnchanged(t, "second ensureAccessTokenWithOptions()", upd2, future2, scopeBefore)

		if gotCalls := refreshCalls.Load() - refBefore; gotCalls != 2 {
			t.Fatalf("ensureAccessTokenWithOptions() Home refresh calls = %d, want 2", gotCalls)
		}
	})
}

func TestAICodeLocationNotEligibleAndBackendPermissionDeniedFallback(t *testing.T) {
	const locationErrBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Location is not eligible","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com","metadata":{"detected_location":"CN"}}]}}`
	const backend403Body = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller does not have permission to call aicode"}}`
	const tos403Body = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"suspended","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	const aiPolicy403Body = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"policy","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"pa-99"}}]}}`
	const validation403Body = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"verify","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`

	makeAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-" + id,
				"refresh_token": "rt-" + id,
				"project_id":    "proj-" + id,
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("Execute 403 LOCATION_NOT_ELIGIBLE falls back to v1internal without banning and clears on AICode success", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var aicodeCalls, v1internalCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-geo-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				aicodeCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(locationErrBody)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				v1internalCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-ok"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})
		cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
		exec := NewAntigravityExecutor(cfg)
		auth := makeAuth("geo-exec")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec != nil {
			t.Fatalf("Execute() error = %v, want seamless v1internal fallback", errExec)
		}
		if !strings.Contains(string(resp.Payload), "fallback-ok") {
			t.Fatalf("payload = %s, want fallback-ok", string(resp.Payload))
		}
		if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 1 {
			t.Fatalf("calls aicode=%d v1internal=%d, want 1/1", aicodeCalls.Load(), v1internalCalls.Load())
		}
		if !exec.isAICodeLocationBlocked(auth) {
			t.Fatal("expected auth marked location-blocked after LOCATION_NOT_ELIGIBLE")
		}
		if antigravityInTOSPause(cfg, auth) {
			t.Fatal("LOCATION_NOT_ELIGIBLE must NEVER arm TOS pause")
		}
		if exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
			t.Fatal("LOCATION_NOT_ELIGIBLE must NOT arm scope cooldown")
		}

		// Second request routes straight to v1internal without hitting aicode again.
		resp2, errExec2 := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi 2"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec2 != nil || !strings.Contains(string(resp2.Payload), "fallback-ok") {
			t.Fatalf("2nd Execute() = (%s, %v), want fallback-ok", string(resp2.Payload), errExec2)
		}
		if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 2 {
			t.Fatalf("after 2nd call aicode=%d v1internal=%d, want 1/2", aicodeCalls.Load(), v1internalCalls.Load())
		}

		// Clearing on AICode success works cleanly.
		exec.clearAICodeLocationBlocked(auth)
		if exec.isAICodeLocationBlocked(auth) {
			t.Fatal("expected location-blocked cleared")
		}
	})

	t.Run("ExecuteStream 403 LOCATION_NOT_ELIGIBLE array-wrapped and wire HTTP 403 zero-ErrorInfo PERMISSION_DENIED fall back while HTTP 200 in-band does not", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			status       int
			body         string
			inBand       bool
			wantFallback bool
		}{
			{
				name:         "http_403_array_location_not_eligible",
				status:       http.StatusForbidden,
				body:         "[" + locationErrBody + "]",
				wantFallback: true,
			},
			{
				name:         "http_403_zero_errorinfo_permission_denied",
				status:       http.StatusForbidden,
				body:         backend403Body,
				wantFallback: true,
			},
			{
				name:         "sse_inband_403_zero_errorinfo_permission_denied_no_fallback",
				status:       http.StatusOK,
				body:         "data: " + backend403Body + "\n\n",
				inBand:       true,
				wantFallback: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var aicodeCalls, v1internalCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-stream-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
						aicodeCalls.Add(1)
						ct := "application/json"
						if tc.inBand {
							ct = "text/event-stream"
						}
						return &http.Response{
							StatusCode: tc.status,
							Header:     http.Header{"Content-Type": []string{ct}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse":
						v1internalCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"stream-fb-ok"}]},"finishReason":"STOP"}]}}` + "\n\n")),
						}, nil
					default:
						t.Fatalf("unexpected URL: %s", req.URL.String())
						return nil, nil
					}
				})
				cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
				exec := NewAntigravityExecutor(cfg)
				auth := makeAuth("stream-" + tc.name)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				stream, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: true})
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				var out strings.Builder
				var chunkErr error
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						chunkErr = chunk.Err
						continue
					}
					out.Write(chunk.Payload)
				}
				if tc.wantFallback {
					if chunkErr != nil {
						t.Fatalf("stream chunk error = %v", chunkErr)
					}
					if !strings.Contains(out.String(), "stream-fb-ok") {
						t.Fatalf("stream output = %q, want stream-fb-ok", out.String())
					}
					if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 1 {
						t.Fatalf("calls aicode=%d v1internal=%d, want 1/1", aicodeCalls.Load(), v1internalCalls.Load())
					}
				} else {
					if chunkErr == nil {
						t.Fatalf("expected stream chunk error for %s without fallback, got nil", tc.name)
					}
					if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 0 {
						t.Fatalf("calls aicode=%d v1internal=%d, want 1/0", aicodeCalls.Load(), v1internalCalls.Load())
					}
				}
			})
		}
	})

	t.Run("structured ErrorInfo 403s NEVER fall back to v1internal", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "TOS_VIOLATION", body: tos403Body},
			{name: "AI_POLICY_REQUIRED", body: aiPolicy403Body},
			{name: "VALIDATION_REQUIRED", body: validation403Body},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var v1internalCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-struct403-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case "https://aicode.googleapis.com/v1alpha:generateContent":
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
						v1internalCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"must-not-reach"}]}}]}}`)),
						}, nil
					default:
						t.Fatalf("unexpected URL: %s", req.URL.String())
						return nil, nil
					}
				})
				cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
				exec := NewAntigravityExecutor(cfg)
				auth := makeAuth("struct-" + tc.name)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errExec == nil {
					t.Fatalf("Execute(%s) error = nil, want 403 error", tc.name)
				}
				if v1internalCalls.Load() != 0 {
					t.Fatalf("v1internalCalls = %d, want 0 for structured %s", v1internalCalls.Load(), tc.name)
				}
			})
		}
	})

	t.Run("X-Goog-User-Project omitted for paygo, enterprise cloudcode-pa, and non-AICode Google hosts", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		for _, tc := range []struct {
			name     string
			authMode string
			baseURL  string
			wantHdr  string
		}{
			{name: "paygo_omits", authMode: "business_agent_platform_paygo", baseURL: "https://aicode.googleapis.com", wantHdr: ""},
			{name: "enterprise_cloudcode_pa_omits", authMode: "business_licensed_enterprise", baseURL: "https://daily-cloudcode-pa.googleapis.com", wantHdr: ""},
			{name: "enterprise_businessaicode_keeps", authMode: "business_licensed_enterprise", baseURL: "https://businessaicode.googleapis.com", wantHdr: "proj-hdr-1"},
			{name: "rep_googleapis_omits", authMode: "", baseURL: "https://us-central1.rep.googleapis.com", wantHdr: ""},
			{name: "aiplatform_omits", authMode: "", baseURL: "https://aiplatform.googleapis.com", wantHdr: ""},
		} {
			auth := makeAuth("hdr-" + tc.name)
			if tc.authMode != "" {
				auth.Attributes = map[string]string{"auth_mode": tc.authMode}
			}
			req, errBuild := exec.buildAntigravityUpstreamHTTPRequest(
				context.Background(),
				auth,
				tc.baseURL,
				"/v1alpha:generateContent",
				false,
				"",
				"tok-1",
				[]byte("{}"),
				antigravityRequestOptions{},
				"proj-hdr-1",
				nil,
			)
			if errBuild != nil {
				t.Fatalf("%s buildAntigravityUpstreamHTTPRequest error: %v", tc.name, errBuild)
			}
			if got := req.Header.Get("X-Goog-User-Project"); got != tc.wantHdr {
				t.Fatalf("%s X-Goog-User-Project = %q, want %q", tc.name, got, tc.wantHdr)
			}
		}
	})

	t.Run("fetchQuotaStatus 403 LOCATION_NOT_ELIGIBLE and zero-ErrorInfo PERMISSION_DENIED fall back to loadCodeAssist without banning", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			body           string
			wantLocBlocked bool
		}{
			{name: "location_not_eligible", body: locationErrBody, wantLocBlocked: true},
			{name: "zero_errorinfo_permission_denied", body: backend403Body, wantLocBlocked: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var quotaCalls, loadCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"quota-fb-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					case "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus":
						quotaCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
						loadCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1200","minimumCreditAmountForUsage":"10"}]}}`)),
						}, nil
					default:
						t.Fatalf("unexpected URL: %s", req.URL.String())
						return nil, nil
					}
				})
				cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
				exec := NewAntigravityExecutor(cfg)
				auth := makeAuth("quota-fb-" + tc.name)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				var published *antigravityCreditsBalance
				done := exec.updateAntigravityCreditsBalanceViaAICode(
					ctx,
					auth,
					cliproxyauth.AntigravityModelSelection{},
					false,
					func() bool { return true },
					func(fn func()) { fn() },
					func(b *antigravityCreditsBalance, _ cliproxyauth.AntigravityCreditsHint) { published = b },
				)
				if done {
					t.Fatal("updateAntigravityCreditsBalanceViaAICode() returned done=true, want false to fall back to loadCodeAssist")
				}
				if published != nil {
					t.Fatalf("unexpected published balance %+v", published)
				}
				if quotaCalls.Load() != 1 || loadCalls.Load() != 0 {
					t.Fatalf("quotaCalls=%d loadCalls=%d, want 1/0", quotaCalls.Load(), loadCalls.Load())
				}
				if gotBlocked := exec.isAICodeLocationBlocked(auth); gotBlocked != tc.wantLocBlocked {
					t.Fatalf("isAICodeLocationBlocked() = %v, want %v", gotBlocked, tc.wantLocBlocked)
				}
				if antigravityInTOSPause(cfg, auth) {
					t.Fatal("must NOT arm TOS pause")
				}
				if exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
					t.Fatal("must NOT arm scope cooldown")
				}
			})
		}
	})
}

func TestResolveAntigravityAICodeTarget_TrafficMigrationFlag(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			AICodeEndpointMode: config.AntigravityAICodeEndpointModeAuto,
		},
	}
	// enable-inference-traffic-migration=true routes auto mode to v1alpha even when use-aicode-jetski-endpoint=false.
	sel := cliproxyauth.AntigravityModelSelection{
		AICodeFlagsLoaded:             true,
		AICodeJetskiEnabled:           false,
		AICodeTrafficMigrationEnabled: true,
		AICodeExperimentFlags: map[string]bool{
			cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint:               false,
			cliproxyauth.AntigravityAICodeFlagEnableInferenceTrafficMigration: true,
		},
	}
	mode, useAICode, usePreprod := resolveAntigravityAICodeTarget(cfg, nil, sel)
	if mode != config.AntigravityAICodeEndpointModeAuto || !useAICode || usePreprod {
		t.Fatalf("resolveAntigravityAICodeTarget(trafficMigration=true) = (%q, %v, %v), want (auto, true, false)", mode, useAICode, usePreprod)
	}

	// Cold start (AICodeFlagsLoaded=false) stays on v1internal even if flag map is populated.
	selUnloaded := sel
	selUnloaded.AICodeFlagsLoaded = false
	_, useUnloaded, _ := resolveAntigravityAICodeTarget(cfg, nil, selUnloaded)
	if useUnloaded {
		t.Fatal("resolveAntigravityAICodeTarget(FlagsLoaded=false) = true, want false")
	}
}

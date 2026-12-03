package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func newAntigravity401TestAuth(id, baseURL, accessToken, refreshToken string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:         id,
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": baseURL},
		Metadata: map[string]any{
			"project_id":    "proj-401-test",
			"paid_tier":     "g1-pro-tier",
			"access_token":  accessToken,
			"refresh_token": refreshToken,
			"expires_in":    int64(3600),
			"timestamp":     time.Now().UnixMilli(),
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			"type":          antigravityAuthType,
		},
	}
}

func TestAntigravity401PreFirstByteForceRefreshRetryOnce_Execute(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32
	var seenAuthHeaders []string
	var mu sync.Mutex

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-token-exec","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://ag-401-exec.test/v1internal:generateContent":
			n := upstreamCalls.Add(1)
			mu.Lock()
			seenAuthHeaders = append(seenAuthHeaders, req.Header.Get("Authorization"))
			mu.Unlock()
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered on same auth"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newAntigravity401TestAuth("auth-401-exec", "https://ag-401-exec.test", "stale-token-exec", "rt-401-exec")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)

	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery after 401 force refresh", errExec)
	}
	if got := ojson.GetBytes(resp.Payload, "response.candidates.0.content.parts.0.text").String(); got != "recovered on same auth" {
		t.Fatalf("response text = %q, want %q", got, "recovered on same auth")
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("oauthCalls = %d, want 1", oauthCalls.Load())
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstreamCalls = %d, want 2", upstreamCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenAuthHeaders) != 2 || seenAuthHeaders[0] != "Bearer stale-token-exec" || seenAuthHeaders[1] != "Bearer fresh-token-exec" {
		t.Fatalf("seenAuthHeaders = %v, want [Bearer stale-token-exec Bearer fresh-token-exec]", seenAuthHeaders)
	}
}

func TestAntigravity401PreFirstByteForceRefreshRetryOnce_ExecuteStream(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32
	var seenAuthHeaders []string
	var mu sync.Mutex

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-token-stream","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://ag-401-stream.test/v1internal:streamGenerateContent?alt=sse":
			n := upstreamCalls.Add(1)
			mu.Lock()
			seenAuthHeaders = append(seenAuthHeaders, req.Header.Get("Authorization"))
			mu.Unlock()
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired token","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"stream recovered"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}` + "\n\n"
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

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newAntigravity401TestAuth("auth-401-stream", "https://ag-401-stream.test", "stale-token-stream", "rt-401-stream")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello stream"}]}]}}`)

	res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v, want recovery after 401 force refresh", errStream)
	}
	var gotText string
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		if txt := ojson.GetBytes(chunk.Payload, "response.candidates.0.content.parts.0.text").String(); txt != "" {
			gotText += txt
		}
	}
	if !strings.Contains(gotText, "stream recovered") {
		t.Fatalf("stream text = %q, want to contain %q", gotText, "stream recovered")
	}
	if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
		t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenAuthHeaders) != 2 || seenAuthHeaders[0] != "Bearer stale-token-stream" || seenAuthHeaders[1] != "Bearer fresh-token-stream" {
		t.Fatalf("seenAuthHeaders = %v", seenAuthHeaders)
	}
}

func TestAntigravity401PreFirstByteForceRefreshRetryOnce_ClaudeNonStream(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-token-claude","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://ag-401-claude.test/v1internal:streamGenerateContent?alt=sse":
			n := upstreamCalls.Add(1)
			if n == 1 {
				if req.Header.Get("Authorization") != "Bearer stale-token-claude" {
					t.Errorf("attempt 1 Authorization = %q", req.Header.Get("Authorization"))
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			if req.Header.Get("Authorization") != "Bearer fresh-token-claude" {
				t.Errorf("attempt 2 Authorization = %q, want Bearer fresh-token-claude", req.Header.Get("Authorization"))
			}
			sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"claude ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}` + "\n\n"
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

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newAntigravity401TestAuth("auth-401-claude", "https://ag-401-claude.test", "stale-token-claude", "rt-401-claude")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi claude"}]}]}}`)

	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "fable-5-1",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	})
	if errExec != nil {
		t.Fatalf("Execute(fable-5-1) error = %v", errExec)
	}
	if got := ojson.GetBytes(resp.Payload, "response.candidates.0.content.parts.0.text").String(); got != "claude ok" {
		t.Fatalf("response text = %q, want claude ok", got)
	}
	if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
		t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
	}
}

func TestAntigravity401PreFirstByteForceRefreshRetryOnce_AICodeV1Alpha(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")

	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32
	var seenHeaders []string
	var mu sync.Mutex

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			n := oauthCalls.Add(1)
			tok := "aicode-stale-1"
			if n >= 2 {
				tok = "aicode-fresh-2"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"` + tok + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			n := upstreamCalls.Add(1)
			mu.Lock()
			seenHeaders = append(seenHeaders, req.Header.Get("Authorization"))
			mu.Unlock()
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"Invalid credentials","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"v1alpha recovered"}]},"finishReason":"STOP"}]}`)),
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
	auth := newAntigravity401TestAuth("auth-401-aicode", "", "outer-tok", "rt-401-aicode")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi aicode"}]}]}}`)

	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	})
	if errExec != nil {
		t.Fatalf("Execute(v1alpha) error = %v", errExec)
	}
	if got := ojson.GetBytes(resp.Payload, "response.candidates.0.content.parts.0.text").String(); got != "v1alpha recovered" {
		t.Fatalf("response text = %q, want v1alpha recovered", got)
	}
	if oauthCalls.Load() != 2 || upstreamCalls.Load() != 2 {
		t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 2 and 2", oauthCalls.Load(), upstreamCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenHeaders) != 2 || seenHeaders[0] != "Bearer aicode-stale-1" || seenHeaders[1] != "Bearer aicode-fresh-2" {
		t.Fatalf("seenHeaders = %v, want [Bearer aicode-stale-1 Bearer aicode-fresh-2]", seenHeaders)
	}
}

func TestAntigravity401RetryBoundedToOnceAndRejectsIdenticalToken(t *testing.T) {
	t.Run("double 401 retries strictly once then returns 401", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-but-still-401","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"still unauthorized","status":"UNAUTHENTICATED"}}`)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-twice", "https://ag-401-twice.test", "stale-1", "rt-401-twice")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errExec == nil || antigravityStatusCodeFromError(errExec) != http.StatusUnauthorized {
			t.Fatalf("Execute() err = %v, want 401", errExec)
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
		}
	})

	t.Run("identical token from refresh does not retry upstream", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"identical-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"invalid","status":"UNAUTHENTICATED"}}`)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-same", "https://ag-401-same.test", "identical-tok", "rt-401-same")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errExec == nil || antigravityStatusCodeFromError(errExec) != http.StatusUnauthorized {
			t.Fatalf("Execute() err = %v, want 401", errExec)
		}
		if oauthCalls.Load() != 1 {
			t.Fatalf("oauthCalls = %d, want 1", oauthCalls.Load())
		}
		if upstreamCalls.Load() != 1 {
			t.Fatalf("upstreamCalls = %d, want 1 (must not retry with identical token)", upstreamCalls.Load())
		}
	})
}

func TestAntigravity401ExcludesAIPolicyRequired(t *testing.T) {
	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == "https://oauth2.googleapis.com/token" {
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"should-not-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		}
		upstreamCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"Policy required","status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`)),
		}, nil
	})

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newAntigravity401TestAuth("auth-401-policy", "https://ag-401-policy.test", "tok-policy", "rt-401-policy")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
	if errExec == nil || antigravityStatusCodeFromError(errExec) != http.StatusUnauthorized {
		t.Fatalf("Execute() err = %v, want 401", errExec)
	}
	if oauthCalls.Load() != 0 {
		t.Fatalf("oauthCalls = %d, want 0 for AI_POLICY_REQUIRED", oauthCalls.Load())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstreamCalls = %d, want 1 for AI_POLICY_REQUIRED", upstreamCalls.Load())
	}
}

func TestAntigravity401ManagerCoalescesConcurrentRefreshesWithoutFailover(t *testing.T) {
	const workers = 4
	const model = "gemini-4-carbon-high"
	var oauthCalls atomic.Int32
	var accountBCalls atomic.Int32

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"coalesced-fresh-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://ag-401-mgr-b.test/v1internal:generateContent":
			accountBCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"from B"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		case "https://ag-401-mgr-a.test/v1internal:generateContent":
			if req.Header.Get("Authorization") == "Bearer stale-mgr-tok" {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok from A"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	cfg := &config.Config{}
	selector := cliproxyauth.NewSessionAffinitySelectorWithConfig(cliproxyauth.SessionAffinityConfig{
		Fallback: &cliproxyauth.RoundRobinSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	mgr := cliproxyauth.NewManager(nil, selector, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

	authA := newAntigravity401TestAuth("auth-401-mgr-a", "https://ag-401-mgr-a.test", "stale-mgr-tok", "rt-401-mgr-a")
	authB := newAntigravity401TestAuth("auth-401-mgr-b", "https://ag-401-mgr-b.test", "valid-b-tok", "rt-401-mgr-b")
	if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
		t.Fatalf("register authA: %v", errReg)
	}
	if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
		t.Fatalf("register authB: %v", errReg)
	}
	registerAntigravityTestModels(t, authA.ID, model)
	registerAntigravityTestModels(t, authB.ID, model)

	// Bind session explicitly to authA via a valid first turn on a distinct session? Instead, force authA selection by setting authB unavailable during bind or using a single session after binding.
	// Simpler: use only authA first to bind session, then register authB — or bind via pick order (authA registered first, round robin picks authA on turn 1).
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"request":{"labels":{"cascade_id":"casc-401-mgr-shared"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	// First request binds the session to authA and recovers from 401 on authA without failing over to authB.
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	// Run 1st call to establish session binding on authA, then verify concurrent 401s coalesce cleanly.
	if _, errFirst := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		OriginalRequest: payload,
	}); errFirst != nil {
		t.Fatalf("first Execute() error = %v", errFirst)
	}
	if accountBCalls.Load() != 0 {
		t.Fatalf("accountBCalls = %d, want 0 (401 must recover on same account A, not fail over to B)", accountBCalls.Load())
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("oauthCalls = %d, want 1", oauthCalls.Load())
	}

	// Now expire authA's token on upstream again and send 4 concurrent requests on the same bound session.
	authACurrent, okGet := mgr.GetByID(authA.ID)
	if !okGet {
		t.Fatal("missing authA in manager")
	}
	authACurrent.Metadata["access_token"] = "stale-mgr-tok"
	if _, errUpd := mgr.Update(context.Background(), authACurrent); errUpd != nil {
		t.Fatalf("update authA: %v", errUpd)
	}

	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: payload,
			})
			errs <- errExec
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for errExec := range errs {
		if errExec != nil {
			t.Fatalf("concurrent Execute() error = %v", errExec)
		}
	}
	if accountBCalls.Load() != 0 {
		t.Fatalf("accountBCalls = %d, want 0 during concurrent 401 recovery", accountBCalls.Load())
	}
	if oauthCalls.Load() != 2 {
		t.Fatalf("oauthCalls = %d, want 2 total (1 initial + 1 coalesced across %d concurrent 401s)", oauthCalls.Load(), workers)
	}
}

type trackingReadCloser struct {
	remaining int
	readBytes int
	closed    atomic.Bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	r.remaining -= n
	r.readBytes += n
	return n, nil
}

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

func TestAntigravity401DrainsBounded4096BytesAndClosesBody(t *testing.T) {
	if antigravity401MaxErrorBodyBytes != 4096 {
		t.Fatalf("antigravity401MaxErrorBodyBytes = %d, want 4096", antigravity401MaxErrorBodyBytes)
	}
	t.Run("exact 4096B with matching Content-Length drains, closes, refreshes once, and succeeds", func(t *testing.T) {
		body401 := &trackingReadCloser{remaining: 4096}
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-after-drain","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			if upstreamCalls.Add(1) == 1 {
				return &http.Response{
					StatusCode:    http.StatusUnauthorized,
					ContentLength: 4096,
					Header:        http.Header{"Content-Type": []string{"text/plain"}},
					Body:          body401,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"drained ok"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-drain-ok", "https://ag-401-drain.test", "stale-drain", "rt-401-drain")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if !body401.closed.Load() {
			t.Fatal("401 response body was not closed")
		}
		if body401.readBytes > antigravity401MaxErrorBodyBytes {
			t.Fatalf("401 response body read %d bytes, want strictly <= %d", body401.readBytes, antigravity401MaxErrorBodyBytes)
		}
	})

	t.Run("4095B with unknown Content-Length drains, refreshes once, and succeeds", func(t *testing.T) {
		body401 := &trackingReadCloser{remaining: 4095}
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-after-4095","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			if upstreamCalls.Add(1) == 1 {
				return &http.Response{
					StatusCode:    http.StatusUnauthorized,
					ContentLength: -1,
					Header:        http.Header{"Content-Type": []string{"text/plain"}},
					Body:          body401,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"drained 4095 ok"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-drain-4095", "https://ag-401-drain.test", "stale-drain", "rt-401-drain")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if body401.readBytes != 4095 {
			t.Fatalf("401 response body read %d bytes, want 4095", body401.readBytes)
		}
	})

	t.Run("exact 4096B with unknown Content-Length conservatively marks truncated and refuses refresh", func(t *testing.T) {
		body401 := &trackingReadCloser{remaining: 4096}
		var oauthCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"never","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))}, nil
			}
			return &http.Response{
				StatusCode:    http.StatusUnauthorized,
				ContentLength: -1,
				Header:        http.Header{"Content-Type": []string{"text/plain"}},
				Body:          body401,
			}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-drain-4096-unknown", "https://ag-401-drain.test", "stale-drain", "rt-401-drain")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errExec == nil {
			t.Fatal("expected 401 error")
		}
		if body401.readBytes != antigravity401MaxErrorBodyBytes {
			t.Fatalf("401 response body read %d bytes, want strictly %d", body401.readBytes, antigravity401MaxErrorBodyBytes)
		}
		if oauthCalls.Load() != 0 {
			t.Fatalf("oauthCalls = %d, want 0 when exact 4096B has unknown Content-Length", oauthCalls.Load())
		}
		var sErr statusErr
		if !errors.As(errExec, &sErr) || !sErr.unclassifiedUnauthorized {
			t.Fatalf("expected unclassifiedUnauthorized error, got %v", errExec)
		}
	})

	t.Run("oversized >4096B body stops strictly at 4096 bytes, closes body, and refuses refresh", func(t *testing.T) {
		body401 := &trackingReadCloser{remaining: 64 * 1024}
		var oauthCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"never-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode:    http.StatusUnauthorized,
				ContentLength: 64 * 1024,
				Header:        http.Header{"Content-Type": []string{"text/plain"}},
				Body:          body401,
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-drain-oversized", "https://ag-401-drain.test", "stale-drain", "rt-401-drain")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errExec == nil {
			t.Fatal("expected 401 error for oversized >4096B body")
		}
		if !body401.closed.Load() {
			t.Fatal("401 response body was not closed")
		}
		if body401.readBytes > antigravity401MaxErrorBodyBytes {
			t.Fatalf("401 response body read %d bytes, want strictly <= %d", body401.readBytes, antigravity401MaxErrorBodyBytes)
		}
		if oauthCalls.Load() != 0 {
			t.Fatalf("oauthCalls = %d, want 0 for truncated >4096B 401", oauthCalls.Load())
		}
	})
}

func TestAntigravity401ManagerDoesNotDoubleRefreshAfterExecutorRetryFails(t *testing.T) {
	const model = "gemini-4-carbon-high"
	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == "https://oauth2.googleapis.com/token" {
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-still-401","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		}
		upstreamCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"permanently rejected","status":"UNAUTHENTICATED"}}`)),
		}, nil
	})

	cfg := &config.Config{}
	mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

	authA := newAntigravity401TestAuth("auth-401-no-double", "https://ag-401-no-double.test", "stale-no-double", "rt-401-no-double")
	if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
		t.Fatalf("register authA: %v", errReg)
	}
	registerAntigravityTestModels(t, authA.ID, model)

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		OriginalRequest: payload,
	})
	if errExec == nil || antigravityStatusCodeFromError(errExec) != http.StatusUnauthorized {
		t.Fatalf("mgr.Execute() err = %v, want 401", errExec)
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("oauthCalls = %d, want 1 (Manager must not double-refresh after executor 401 retry)", oauthCalls.Load())
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstreamCalls = %d, want 2 (1 initial + 1 retry)", upstreamCalls.Load())
	}
}

func TestAntigravity401ContinuationLeg2ForceRefreshRetryOnce_ExecuteStream(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32
	var seenHeaders []string
	var mu sync.Mutex

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-leg2-token","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://ag-401-cont.test/v1internal:streamGenerateContent?alt=sse":
			n := upstreamCalls.Add(1)
			mu.Lock()
			seenHeaders = append(seenHeaders, req.Header.Get("Authorization"))
			mu.Unlock()
			switch n {
			case 1:
				// Leg 1 emits partial chunk + CONTINUATION token.
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1-"}]},"finishReason":"CONTINUATION","continuationToken":"cont-tok-1"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12},"modelVersion":"gemini-4-carbon-high","responseId":"resp-cont-401"}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			case 2:
				// Leg 2 initial dial hits HTTP 401 (mid-session token expiry between legs).
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired between legs","status":"UNAUTHENTICATED"}}`)),
				}, nil
			default:
				// Leg 2 retry succeeds with refreshed token.
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":0,"candidatesTokenCount":4,"totalTokenCount":4},"modelVersion":"gemini-4-carbon-high","responseId":"resp-cont-401"}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			}
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newAntigravity401TestAuth("auth-401-cont", "https://ag-401-cont.test", "stale-leg1-token", "rt-401-cont")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"model":"gemini-4-carbon-high","messages":[{"role":"user","content":"long answer"}],"stream":true}`)

	res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var combined strings.Builder
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		combined.Write(chunk.Payload)
	}
	if !strings.Contains(combined.String(), "part1-") || !strings.Contains(combined.String(), "part2") {
		t.Fatalf("combined stream output = %q, want both part1- and part2", combined.String())
	}
	if oauthCalls.Load() != 1 || upstreamCalls.Load() != 3 {
		t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 3", oauthCalls.Load(), upstreamCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenHeaders) != 3 || seenHeaders[0] != "Bearer stale-leg1-token" || seenHeaders[1] != "Bearer stale-leg1-token" || seenHeaders[2] != "Bearer fresh-leg2-token" {
		t.Fatalf("seenHeaders = %v", seenHeaders)
	}
}

func TestAntigravityRefresh408And429PreserveTransientStatusCodes(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"transient_error","error_description":"retry later"}`)),
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := newAntigravity401TestAuth("auth-refresh-transient", "https://ag.test", "tok", "rt-transient-"+http.StatusText(status))
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			_, errRefresh := exec.Refresh(ctx, auth)
			if errRefresh == nil {
				t.Fatalf("Refresh() error = nil, want status %d", status)
			}
			if got := antigravityStatusCodeFromError(errRefresh); got != status {
				t.Fatalf("Refresh() status = %d, want %d (err=%v)", got, status, errRefresh)
			}
		})
	}
}

func TestAntigravity401ReviewFixes(t *testing.T) {
	t.Run("long >4096B AI_POLICY_REQUIRED 401 does not trigger refresh retry", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		longPadding := strings.Repeat("x", 6000)
		longPolicyBody := `{"error":{"code":401,"message":"` + longPadding + `","status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"never-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))}, nil
			}
			upstreamCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(longPolicyBody)),
			}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-long-policy", "https://ag-long-policy.test", "tok", "rt-long-policy")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec == nil {
			t.Fatal("expected error for >4096B AI_POLICY_REQUIRED")
		}
		if oauthCalls.Load() != 0 || upstreamCalls.Load() != 1 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 0 and 1", oauthCalls.Load(), upstreamCalls.Load())
		}
	})

	t.Run("configured continue and continue-and-cooldown 401 rules do not trigger refresh retry", func(t *testing.T) {
		for _, action := range []string{"continue", "continue-and-cooldown"} {
			t.Run(action, func(t *testing.T) {
				var oauthCalls atomic.Int32
				var upstreamCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						oauthCalls.Add(1)
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"never-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))}, nil
					}
					upstreamCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"custom_rule_marker_401","status":"UNAUTHENTICATED"}}`)),
					}, nil
				})
				cfg := &config.Config{
					OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
						"antigravity": {
							{
								Status: http.StatusUnauthorized,
								Match:  []string{"custom_rule_marker_401"},
								Action: action,
							},
						},
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := newAntigravity401TestAuth("auth-rule-"+action, "https://ag-rule.test", "tok", "rt-rule-"+action)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errExec == nil {
					t.Fatal("expected 401 error")
				}
				if oauthCalls.Load() != 0 || upstreamCalls.Load() != 1 {
					t.Fatalf("action=%s: oauthCalls=%d upstreamCalls=%d, want 0 and 1", action, oauthCalls.Load(), upstreamCalls.Load())
				}
			})
		}
	})

	t.Run("final 401 bounds error body read and does not call unbounded io.ReadAll", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var bodies []*trackingReadCloser
		var mu sync.Mutex
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"fresh-final-bound","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))}, nil
			}
			mu.Lock()
			n := len(bodies)
			mu.Unlock()
			if n == 0 {
				rc := &trackingReadCloser{remaining: 64}
				mu.Lock()
				bodies = append(bodies, rc)
				mu.Unlock()
				return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: rc}, nil
			}
			rc := &trackingReadCloser{remaining: 400 << 10}
			mu.Lock()
			bodies = append(bodies, rc)
			mu.Unlock()
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: rc}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-final-bound", "https://ag-final-bound.test", "stale-tok", "rt-final-bound")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec == nil {
			t.Fatal("expected 401 error on final attempt")
		}
		if len(bodies) != 2 {
			t.Fatalf("upstream attempts = %d, want 2", len(bodies))
		}
		if !bodies[1].closed.Load() {
			t.Fatal("final 401 response body was not closed")
		}
		if got := bodies[1].readBytes; got > antigravity401MaxErrorBodyBytes+1 {
			t.Fatalf("final 401 read %d bytes, want bounded <= %d", got, antigravity401MaxErrorBodyBytes+1)
		}
	})

	t.Run("rotated refresh_token is committed even when access_token is unchanged and replay is skipped", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"same-access-tok","refresh_token":"rotated-rt-v2","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"stale","status":"UNAUTHENTICATED"}}`)),
			}, nil
		})
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		exec := NewAntigravityExecutor(&config.Config{})
		mgr.RegisterExecutor(exec)
		auth := newAntigravity401TestAuth("auth-rotated-rt", "https://ag-rot-rt.test", "same-access-tok", "orig-rt-v1")
		if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register: %v", errReg)
		}
		registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec == nil {
			t.Fatal("expected 401 error when access_token unchanged")
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 1 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 1 (no replay with unchanged token)", oauthCalls.Load(), upstreamCalls.Load())
		}
		stored, ok := mgr.GetByID(auth.ID)
		if !ok || stored == nil {
			t.Fatal("auth missing from manager")
		}
		if gotRT, _ := stored.Metadata["refresh_token"].(string); gotRT != "rotated-rt-v2" {
			t.Fatalf("persisted refresh_token = %q, want %q", gotRT, "rotated-rt-v2")
		}
	})

	t.Run("AICode normal mint and 401 force-refresh share singleflight and never delete a newer cached token", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		var tokenCalls atomic.Int32
		mintStarted := make(chan struct{})
		releaseMint := make(chan struct{})
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				n := tokenCalls.Add(1)
				if n == 1 {
					close(mintStarted)
					<-releaseMint
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-shared-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-aicode-sf", "https://ag-sf.test", "std-tok", "rt-aicode-sf")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		// Start normal mint in goroutine 1; once in flight, start 401 refresh with old token in goroutine 2.
		var tok1, tok2 string
		var err1, err2 error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			tok1, err1 = exec.ensureAICodeAccessToken(ctx, auth)
		}()
		<-mintStarted
		go func() {
			defer wg.Done()
			tok2, _, err2 = exec.forceRefreshAntigravityTokenOn401(ctx, auth, true, "stale-old-aicode-tok")
		}()
		close(releaseMint)
		wg.Wait()
		if err1 != nil || err2 != nil {
			t.Fatalf("errors: normal=%v force401=%v", err1, err2)
		}
		if tok1 != "fresh-shared-aicode-tok" || tok2 != "fresh-shared-aicode-tok" {
			t.Fatalf("tokens = (%q, %q), want fresh-shared-aicode-tok", tok1, tok2)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("tokenCalls = %d, want 1 (shared singleflight between normal mint and 401 refresh)", got)
		}

		// Late 401 refresh carrying stale-old-aicode-tok must NOT delete fresh-shared-aicode-tok from cache.
		tok3, _, err3 := exec.forceRefreshAntigravityTokenOn401(ctx, auth, true, "stale-old-aicode-tok")
		if err3 != nil || tok3 != "fresh-shared-aicode-tok" {
			t.Fatalf("late 401 refresh = (%q, %v), want (fresh-shared-aicode-tok, nil)", tok3, err3)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("late 401 refresh unexpectedly called /token (%d calls), deleted newer cached token!", got)
		}
	})

	t.Run("AICode v1alpha 401 through Manager never condemns standard OAuth or cools credential for v1internal", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		var aicodeTokenCalls atomic.Int32
		var v1internalCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				n := aicodeTokenCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-tok-` + string(rune('0'+n)) + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			if strings.Contains(req.URL.Path, "v1internal") {
				v1internalCalls.Add(1)
				if gotAuth := req.Header.Get("Authorization"); gotAuth != "Bearer valid-standard-oauth-token" {
					t.Errorf("v1internal Authorization = %q, want Bearer valid-standard-oauth-token", gotAuth)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"v1internal healthy"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"aicode rejected","status":"UNAUTHENTICATED"}}`)),
			}, nil
		})
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		mgr.SetConfig(cfg)
		exec := NewAntigravityExecutor(cfg)
		mgr.RegisterExecutor(exec)
		auth := newAntigravity401TestAuth("auth-aicode-no-condemn", "", "valid-standard-oauth-token", "rt-aicode-no-condemn")
		if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register: %v", errReg)
		}
		registerAntigravityTestModels(t, auth.ID, "gemini-2.5-flash")

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errExec == nil {
			t.Fatal("expected 401 error from permanently rejecting aicode upstream")
		}
		stored, ok := mgr.GetByID(auth.ID)
		if !ok || stored == nil {
			t.Fatal("auth missing from manager")
		}
		if stored.RejectedAccessToken != "" {
			t.Fatalf("standard OAuth RejectedAccessToken = %q, want empty (v1alpha aicode 401 must not condemn standard token)", stored.RejectedAccessToken)
		}
		if stored.Unavailable {
			t.Fatalf("stored.Unavailable = true, want false (v1alpha aicode 401 must not disable account)")
		}
		if stored.Status == cliproxyauth.StatusError {
			t.Fatalf("stored.Status = %q, want non-error (v1alpha aicode 401 must not cool account)", stored.Status)
		}

		// A subsequent v1internal request (using VALIDATED mode, which routes to v1internal)
		// on the exact same account MUST succeed without waiting on a 30-min cooldown!
		respV1, errV1 := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"toolConfig":{"functionCallingConfig":{"mode":"VALIDATED"}},"contents":[{"role":"user","parts":[{"text":"v1internal check"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errV1 != nil {
			t.Fatalf("subsequent v1internal Execute() error = %v, want success on healthy standard OAuth", errV1)
		}
		if v1internalCalls.Load() != 1 {
			t.Fatalf("v1internalCalls = %d, want 1", v1internalCalls.Load())
		}
		if got := ojson.GetBytes(respV1.Payload, "response.candidates.0.content.parts.0.text").String(); got != "v1internal healthy" {
			t.Fatalf("v1internal response text = %q, want v1internal healthy", got)
		}
	})

	t.Run("ExecuteStream preserves 401 retry budget across pre-first-byte TPU redial of the same logical leg", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		origSleep := antigravityTPURetrySleep
		antigravityTPURetrySleep = func(context.Context, time.Duration) error { return nil }
		t.Cleanup(func() { antigravityTPURetrySleep = origSleep })

		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				n := oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-leg1-` + string(rune('0'+n)) + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			n := upstreamCalls.Add(1)
			switch n {
			case 1:
				// Initial dial hits 401 -> consumes Leg 1's single 401 refresh retry.
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired","status":"UNAUTHENTICATED"}}`)),
				}, nil
			case 2:
				// Retry gets HTTP 200 with pre-first-byte in-band 503 TPU retryable error -> triggers dialStreamLeg redial of SAME Leg 1.
				sse := `data: {"error":{"code":503,"status":"UNAVAILABLE","message":"TPU_EXECUTE_ERROR"}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				// TPU redial hits 401 again -> MUST NOT refresh a second time on the same logical leg!
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"still unauthorized","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-tpu-budget", "https://ag-tpu-budget.test", "stale-tok", "rt-tpu-budget")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		res, errStart := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: true})
		if errStart != nil {
			t.Fatalf("ExecuteStream initial start err = %v", errStart)
		}
		var streamErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
		}
		if streamErr == nil {
			t.Fatal("expected stream 401 error after TPU redial")
		}
		if oauthCalls.Load() != 1 {
			t.Fatalf("oauthCalls = %d, want 1 (401 retry budget must NOT reset on same-leg TPU redial)", oauthCalls.Load())
		}
		if upstreamCalls.Load() != 3 {
			t.Fatalf("upstreamCalls = %d, want 3 (401 -> 200 in-band 503 -> redial 401)", upstreamCalls.Load())
		}
	})

	t.Run("HTTP 200-wrapped in-band 401 after 401 retry propagates IsUnauthorizedRefreshAttempted", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-inband-401","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			if upstreamCalls.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			// Retry returns HTTP 200 with in-band JSON 401 error!
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"in-band unauthenticated","status":"UNAUTHENTICATED"}}`)),
			}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-inband-401", "https://ag-inband-401.test", "stale-tok", "rt-inband-401")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec == nil {
			t.Fatal("expected in-band 401 error")
		}
		var attempted interface{ IsUnauthorizedRefreshAttempted() bool }
		if !errors.As(errExec, &attempted) || !attempted.IsUnauthorizedRefreshAttempted() {
			t.Fatalf("in-band 401 after refresh retry missing IsUnauthorizedRefreshAttempted=true: %T %v", errExec, errExec)
		}
	})

	t.Run("Manager -> Execute -> 401 -> /token 429 preserves transient 429 and Retry-After without disabling auth or repeating refresh", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header: http.Header{
						"Content-Type": []string{"application/json"},
						"Retry-After":  []string{"45"},
					},
					Body: io.NopCloser(strings.NewReader(`{"error":"rate_limit_exceeded","error_description":"slow down"}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired","status":"UNAUTHENTICATED"}}`)),
			}, nil
		})
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		exec := NewAntigravityExecutor(&config.Config{})
		mgr.RegisterExecutor(exec)
		auth := newAntigravity401TestAuth("auth-token-429-e2e", "https://ag-tok429.test", "stale-tok", "rt-tok429")
		if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register: %v", errReg)
		}
		registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec == nil {
			t.Fatal("expected error from 401 -> /token 429")
		}
		if gotCode := antigravityStatusCodeFromError(errExec); gotCode != http.StatusTooManyRequests {
			t.Fatalf("error status = %d, want 429 (err=%v)", gotCode, errExec)
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 1 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 1", oauthCalls.Load(), upstreamCalls.Load())
		}
		stored, ok := mgr.GetByID(auth.ID)
		if !ok || stored == nil {
			t.Fatal("auth missing from manager")
		}
		if stored.Disabled || stored.RequiresSignIn {
			t.Fatalf("auth unexpectedly disabled/revoked on /token 429: disabled=%v requiresSignIn=%v status=%s", stored.Disabled, stored.RequiresSignIn, stored.Status)
		}
		if stored.RejectedAccessToken != "" {
			t.Fatalf("RejectedAccessToken = %q, want empty on transient /token 429", stored.RejectedAccessToken)
		}
	})

	t.Run("oversized >256KiB initial 401 truncates safely and refuses refresh retry", func(t *testing.T) {
		var oauthCalls atomic.Int32
		body401 := &trackingReadCloser{remaining: 400 << 10}
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"never","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`))}, nil
			}
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: body401}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-oversized-init", "https://ag-oversized.test", "tok", "rt-oversized")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec == nil {
			t.Fatal("expected 401 error")
		}
		if !body401.closed.Load() {
			t.Fatal("oversized 401 body was not closed")
		}
		if body401.readBytes > antigravity401MaxErrorBodyBytes {
			t.Fatalf("oversized 401 read %d bytes, want strictly <= %d", body401.readBytes, antigravity401MaxErrorBodyBytes)
		}
		if oauthCalls.Load() != 0 {
			t.Fatalf("oauthCalls = %d, want 0 when initial 401 body was truncated", oauthCalls.Load())
		}
	})

	t.Run("Home v1alpha 401 forwards rejected token SHA-256 fingerprint (never raw token) and retries once", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		origForceFetcher := antigravityHomeAICodeForceRefreshFetcher
		t.Cleanup(func() { antigravityHomeAICodeForceRefreshFetcher = origForceFetcher })

		var seenRejectedFingerprints []string
		var mu sync.Mutex
		antigravityHomeAICodeForceRefreshFetcher = func(_ context.Context, _, _, _, rejectedSHA256 string) (string, int, error) {
			mu.Lock()
			seenRejectedFingerprints = append(seenRejectedFingerprints, rejectedSHA256)
			callNum := len(seenRejectedFingerprints)
			mu.Unlock()
			if callNum == 1 {
				return "home-aicode-secret-stale-1", 3600, nil
			}
			return "home-aicode-secret-fresh-2", 3600, nil
		}

		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if upstreamCalls.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired aicode","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"home v1alpha recovered"}]},"finishReason":"STOP"}]}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "auth-home-aicode-401",
			Index:    "home-idx-aicode-401",
			Provider: "antigravity",
			Metadata: map[string]any{
				"project_id":   "proj-home-aicode",
				"paid_tier":    "g1-pro-tier",
				"access_token": "std-home-access-tok",
				"expires_in":   int64(3600),
				"timestamp":    time.Now().UnixMilli(),
				"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity})
		if errExec != nil {
			t.Fatalf("Execute(home v1alpha 401) error = %v", errExec)
		}
		if got := ojson.GetBytes(resp.Payload, "response.candidates.0.content.parts.0.text").String(); got != "home v1alpha recovered" {
			t.Fatalf("response text = %q, want home v1alpha recovered", got)
		}
		wantFP := sha256HexTokenFingerprint("home-aicode-secret-stale-1")
		mu.Lock()
		defer mu.Unlock()
		if len(seenRejectedFingerprints) != 2 || seenRejectedFingerprints[0] != "" || seenRejectedFingerprints[1] != wantFP {
			t.Fatalf("seenRejectedFingerprints = %v, want [\"\" %q]", seenRejectedFingerprints, wantFP)
		}
		if strings.Contains(seenRejectedFingerprints[1], "home-aicode-secret-stale-1") {
			t.Fatal("raw token leaked into rejected fingerprint")
		}
	})

	t.Run("Manager unclassified >4096B AI_POLICY_REQUIRED and malformed JSON 401s trigger 0 OAuth calls and 0 credential cooldown", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "oversized_AI_POLICY_REQUIRED_past_4096B",
				body: `{"error":{"code":401,"message":"` + strings.Repeat("p", 5000) + `","status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`,
			},
			{
				name: "malformed_json_401",
				body: `{"error":{"code":401,"message":"truncated corrupt payload`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var oauthCalls atomic.Int32
				var upstreamCalls atomic.Int32
				returnOK := atomic.Bool{}
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						oauthCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"must-not-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					upstreamCalls.Add(1)
					if returnOK.Load() {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"still healthy"}]},"finishReason":"STOP"}]}}`)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})
				mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
				exec := NewAntigravityExecutor(&config.Config{})
				mgr.RegisterExecutor(exec)
				auth := newAntigravity401TestAuth("auth-unsafe-"+tc.name, "https://ag-unsafe.test", "valid-tok", "rt-unsafe-"+tc.name)
				if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("Register: %v", errReg)
				}
				registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errExec == nil {
					t.Fatal("expected 401 error")
				}
				if oauthCalls.Load() != 0 {
					t.Fatalf("oauthCalls = %d, want 0 (neither executor nor Manager may refresh)", oauthCalls.Load())
				}
				if upstreamCalls.Load() != 1 {
					t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls.Load())
				}
				stored, ok := mgr.GetByID(auth.ID)
				if !ok || stored == nil {
					t.Fatal("auth missing from manager")
				}
				if stored.Unavailable {
					t.Fatalf("stored.Unavailable = true, want false")
				}
				if stored.Status == cliproxyauth.StatusError {
					t.Fatalf("stored.Status = %q, want non-error", stored.Status)
				}
				if stored.RejectedAccessToken != "" {
					t.Fatalf("stored.RejectedAccessToken = %q, want empty", stored.RejectedAccessToken)
				}

				// Subsequent request on the same credential succeeds immediately.
				returnOK.Store(true)
				if _, errNext := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"next"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errNext != nil {
					t.Fatalf("subsequent Execute() after unclassified 401 failed: %v", errNext)
				}
			})
		}
	})

	t.Run("AICode singleflight differentiates forced vs non-forced shared results cleanly", func(t *testing.T) {
		t.Run("two concurrent 401 callers with same rejectedToken fire only 1 /token call when token is unchanged", func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			origHook := antigravityAICodeFlightRegisteredHook
			t.Cleanup(func() { antigravityAICodeFlightRegisteredHook = origHook })

			var regCount atomic.Int32
			secondJoined := make(chan struct{})
			antigravityAICodeFlightRegisteredHook = func(_ string) {
				if regCount.Add(1) == 2 {
					close(secondJoined)
				}
			}

			var tokenCalls atomic.Int32
			mintStarted := make(chan struct{})
			releaseMint := make(chan struct{})
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == "https://oauth2.googleapis.com/token" {
					if tokenCalls.Add(1) == 1 {
						close(mintStarted)
						<-releaseMint
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"same-rejected-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				}
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := newAntigravity401TestAuth("auth-sf-two-401", "https://ag-sf2.test", "std-tok", "rt-sf-two-401")
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

			var err1, err2 error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _, err1 = exec.forceRefreshAntigravityTokenOn401(ctx, auth, true, "same-rejected-aicode-tok")
			}()
			<-mintStarted
			go func() {
				defer wg.Done()
				_, _, err2 = exec.forceRefreshAntigravityTokenOn401(ctx, auth, true, "same-rejected-aicode-tok")
			}()
			// Deterministically wait until caller 2 has synchronously joined the active flight.
			<-secondJoined
			close(releaseMint)
			wg.Wait()

			if !errors.Is(err1, errAntigravity401UnchangedToken) || !errors.Is(err2, errAntigravity401UnchangedToken) {
				t.Fatalf("errors = (%v, %v), want both errAntigravity401UnchangedToken", err1, err2)
			}
			if got := tokenCalls.Load(); got != 1 {
				t.Fatalf("tokenCalls = %d, want 1 (two concurrent 401 callers with same rejectedToken must not trigger duplicate /token call)", got)
			}
			cacheKey := antigravityAICodeCacheKey(auth)
			if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); ok || cached != "" {
				t.Fatalf("rejectedFresh token unexpectedly cached: %q", cached)
			}
		})

		t.Run("normal caller joining force-refresh flight with rejectedFresh does not cache rejected token as valid", func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			origHook := antigravityAICodeFlightRegisteredHook
			t.Cleanup(func() { antigravityAICodeFlightRegisteredHook = origHook })

			var regCount atomic.Int32
			secondJoined := make(chan struct{})
			antigravityAICodeFlightRegisteredHook = func(_ string) {
				if regCount.Add(1) == 2 {
					close(secondJoined)
				}
			}

			var tokenCalls atomic.Int32
			mintStarted := make(chan struct{})
			releaseMint := make(chan struct{})
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == "https://oauth2.googleapis.com/token" {
					if tokenCalls.Add(1) == 1 {
						close(mintStarted)
						<-releaseMint
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"rejected-fresh-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				}
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := newAntigravity401TestAuth("auth-sf-norm-join", "https://ag-sf-nj.test", "std-tok", "rt-sf-norm-join")
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

			// Pre-seed cache with the rejected token so force-refresh evicts it before calling /token.
			cacheKey := antigravityAICodeCacheKey(auth)
			setAICodeCachedToken(cacheKey, "rejected-fresh-tok", antigravityNow().Add(time.Hour))

			var tokNorm string
			var errForce, errNorm error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _, errForce = exec.forceRefreshAntigravityTokenOn401(ctx, auth, true, "rejected-fresh-tok")
			}()
			<-mintStarted
			go func() {
				defer wg.Done()
				tokNorm, errNorm = exec.ensureAICodeAccessToken(ctx, auth)
			}()
			<-secondJoined
			close(releaseMint)
			wg.Wait()

			if !errors.Is(errForce, errAntigravity401UnchangedToken) {
				t.Fatalf("force-refresh err = %v, want errAntigravity401UnchangedToken", errForce)
			}
			if !errors.Is(errNorm, errAntigravity401UnchangedToken) || tokNorm != "" {
				t.Fatalf("normal caller = (%q, %v), want (\"\", errAntigravity401UnchangedToken)", tokNorm, errNorm)
			}
			if got := tokenCalls.Load(); got != 1 {
				t.Fatalf("tokenCalls = %d, want 1", got)
			}
			if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); ok || cached != "" {
				t.Fatalf("cache must NOT hold rejectedFresh token as valid, got cached=%q ok=%v", cached, ok)
			}
		})

		t.Run("401 caller joining non-forced Home flight returning rejected token retries once with rejected fingerprint", func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			origHook := antigravityAICodeFlightRegisteredHook
			t.Cleanup(func() { antigravityAICodeFlightRegisteredHook = origHook })
			origForceFetcher := antigravityHomeAICodeForceRefreshFetcher
			t.Cleanup(func() { antigravityHomeAICodeForceRefreshFetcher = origForceFetcher })

			var regCount atomic.Int32
			secondJoined := make(chan struct{})
			antigravityAICodeFlightRegisteredHook = func(_ string) {
				if regCount.Add(1) == 2 {
					close(secondJoined)
				}
			}

			var homeCalls atomic.Int32
			var seenFPs []string
			var mu sync.Mutex
			mintStarted := make(chan struct{})
			releaseMint := make(chan struct{})
			antigravityHomeAICodeForceRefreshFetcher = func(_ context.Context, _, _, _, rejectedSHA256 string) (string, int, error) {
				mu.Lock()
				seenFPs = append(seenFPs, rejectedSHA256)
				mu.Unlock()
				if homeCalls.Add(1) == 1 {
					close(mintStarted)
					<-releaseMint
					return "stale-home-cached-tok", 3600, nil
				}
				return "fresh-home-minted-tok", 3600, nil
			}

			exec := NewAntigravityExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:       "auth-sf-home-join",
				Index:    "idx-sf-home-join",
				Provider: "antigravity",
				Metadata: map[string]any{
					"project_id":   "proj-sf-home",
					"access_token": "std-home-tok",
					"expires_in":   int64(3600),
					"timestamp":    time.Now().UnixMilli(),
					"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}

			var tokNorm, tokForce string
			var errNorm, errForce error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				tokNorm, errNorm = exec.ensureAICodeAccessToken(context.Background(), auth)
			}()
			<-mintStarted
			go func() {
				defer wg.Done()
				tokForce, _, errForce = exec.forceRefreshAntigravityTokenOn401(context.Background(), auth, true, "stale-home-cached-tok")
			}()
			<-secondJoined
			close(releaseMint)
			wg.Wait()

			if errNorm != nil || tokNorm != "stale-home-cached-tok" {
				t.Fatalf("normal caller = (%q, %v), want (stale-home-cached-tok, nil)", tokNorm, errNorm)
			}
			if errForce != nil || tokForce != "fresh-home-minted-tok" {
				t.Fatalf("401 caller = (%q, %v), want (fresh-home-minted-tok, nil)", tokForce, errForce)
			}
			if got := homeCalls.Load(); got != 2 {
				t.Fatalf("homeCalls = %d, want 2 (1 non-forced + 1 forced retry)", got)
			}
			wantFP := sha256HexTokenFingerprint("stale-home-cached-tok")
			mu.Lock()
			defer mu.Unlock()
			if len(seenFPs) != 2 || seenFPs[0] != "" || seenFPs[1] != wantFP {
				t.Fatalf("seenFPs = %v, want [\"\" %q]", seenFPs, wantFP)
			}
		})
	})
}

func TestAntigravity401Round3ReviewFixes(t *testing.T) {
	t.Run("JSON Content-Type with non-object/non-array malformed JSON is unclassified with 0 OAuth refreshes and 0 credential penalty", func(t *testing.T) {
		cases := []struct {
			name        string
			contentType string
			body        string
		}{
			{name: "unclosed_json_string", contentType: "application/json", body: `"unclosed`},
			{name: "bare_word_json_ct", contentType: "application/json; charset=utf-8", body: `not-json`},
			{name: "problem_plus_json_malformed", contentType: "application/problem+json; charset=utf-8", body: `123oops`},
			{name: "text_json_malformed", contentType: "text/json", body: `tru`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var oauthCalls atomic.Int32
				var upstreamCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						oauthCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"must-not-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					upstreamCalls.Add(1)
					return &http.Response{
						StatusCode:    http.StatusUnauthorized,
						ContentLength: int64(len(tc.body)),
						Header:        http.Header{"Content-Type": []string{tc.contentType}},
						Body:          io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})
				mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
				mgr.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))
				auth := newAntigravity401TestAuth("auth-ct-malformed-"+tc.name, "https://ag-ct-malformed.test", "valid-tok", "rt-ct-"+tc.name)
				if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("Register: %v", errReg)
				}
				registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errExec == nil {
					t.Fatal("expected 401 error")
				}
				if oauthCalls.Load() != 0 {
					t.Fatalf("oauthCalls = %d, want 0", oauthCalls.Load())
				}
				if upstreamCalls.Load() != 1 {
					t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls.Load())
				}
				var sErr statusErr
				if !errors.As(errExec, &sErr) || !sErr.unclassifiedUnauthorized {
					t.Fatalf("expected unclassifiedUnauthorized error, got %v", errExec)
				}
				stored, ok := mgr.GetByID(auth.ID)
				if !ok || stored == nil {
					t.Fatal("auth missing from manager")
				}
				if stored.Unavailable {
					t.Fatalf("stored.Unavailable = true, want false")
				}
				if stored.RejectedAccessToken != "" {
					t.Fatalf("stored.RejectedAccessToken = %q, want empty", stored.RejectedAccessToken)
				}
			})
		}

		t.Run("legitimate text/plain 401 still refreshes once and succeeds", func(t *testing.T) {
			var oauthCalls atomic.Int32
			var upstreamCalls atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == "https://oauth2.googleapis.com/token" {
					oauthCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-plain-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				}
				if upstreamCalls.Add(1) == 1 {
					return &http.Response{
						StatusCode:    http.StatusUnauthorized,
						ContentLength: int64(len("Unauthorized")),
						Header:        http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
						Body:          io.NopCloser(strings.NewReader("Unauthorized")),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"plain recovered"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := newAntigravity401TestAuth("auth-ct-text-plain", "https://ag-ct-plain.test", "stale-tok", "rt-ct-plain")
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
			if errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}
			if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
				t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
			}
			if !strings.Contains(string(resp.Payload), "plain recovered") {
				t.Fatalf("unexpected payload: %s", resp.Payload)
			}
		})
	})

	t.Run("final 401 after retry budget exhaustion evicts rejected AICode token across Execute, executeClaudeNonStream, and ExecuteStream", func(t *testing.T) {
		runScenario := func(t *testing.T, mode string) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)

			var tokenCalls atomic.Int32
			var upstreamCalls atomic.Int32
			var seenAuthHeaders []string
			var mu sync.Mutex

			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == "https://oauth2.googleapis.com/token" {
					n := tokenCalls.Add(1)
					tok := "aicode-T" + string(rune('0'+n))
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"` + tok + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				}
				mu.Lock()
				seenAuthHeaders = append(seenAuthHeaders, req.Header.Get("Authorization"))
				mu.Unlock()
				call := upstreamCalls.Add(1)
				// Calls 1 (T0) and 2 (T1) both fail with 401 -> T1 MUST be evicted from cache.
				// Call 3 (next request) must mint fresh T2 and succeed.
				if call <= 2 {
					body := `{"error":{"code":401,"message":"aicode token rejected","status":"UNAUTHENTICATED"}}`
					return &http.Response{
						StatusCode:    http.StatusUnauthorized,
						ContentLength: int64(len(body)),
						Header:        http.Header{"Content-Type": []string{"application/json"}},
						Body:          io.NopCloser(strings.NewReader(body)),
					}, nil
				}
				if mode == "Execute" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered-T2"}]},"finishReason":"STOP"}]}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"recovered-T2\"}]},\"finishReason\":\"STOP\"}]}\n\n")),
				}, nil
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{
					AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
				},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := newAntigravity401TestAuth("auth-aicode-evict-"+mode, "https://ag-aicode-evict.test", "std-tok", "rt-aicode-evict-"+mode)
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			cacheKey := antigravityAICodeCacheKey(auth)

			// Pre-seed T0 into cache so first attempt uses T0 (0 /token calls before first upstream 401).
			setAICodeCachedToken(cacheKey, "aicode-T0-initial", antigravityNow().Add(time.Hour))

			model := "gemini-2.5-flash"
			payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}
			if mode == "executeClaudeNonStream" {
				model = "claude-sonnet-4-6"
				payload = []byte(`{"model":"claude-sonnet-4-6","max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`)
				opts = cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude}
			}

			// First request: T0 -> 401 -> refreshes to aicode-T1 -> 401 (final) -> evicts aicode-T1 with NO extra /token call.
			if mode == "ExecuteStream" {
				opts.Stream = true
				_, err1 := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload}, opts)
				if err1 == nil {
					t.Fatalf("%s first request unexpectedly succeeded", mode)
				}
			} else {
				_, err1 := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload}, opts)
				if err1 == nil {
					t.Fatalf("%s first request unexpectedly succeeded", mode)
				}
			}

			if got := tokenCalls.Load(); got != 1 {
				t.Fatalf("%s tokenCalls after final 401 = %d, want 1 (eviction must not call /token)", mode, got)
			}
			if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); ok || cached != "" {
				t.Fatalf("%s cache still holds rejected final-401 token %q (ok=%v)", mode, cached, ok)
			}

			// Second request must mint fresh aicode-T2 and succeed.
			if mode == "ExecuteStream" {
				res2, err2 := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload}, opts)
				if err2 != nil {
					t.Fatalf("%s second request error = %v", mode, err2)
				}
				for chunk := range res2.Chunks {
					if chunk.Err != nil {
						t.Fatalf("%s second request chunk err = %v", mode, chunk.Err)
					}
				}
			} else {
				if _, err2 := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload}, opts); err2 != nil {
					t.Fatalf("%s second request error = %v", mode, err2)
				}
			}

			if got := tokenCalls.Load(); got != 2 {
				t.Fatalf("%s tokenCalls after recovery = %d, want 2", mode, got)
			}
			mu.Lock()
			defer mu.Unlock()
			wantHeaders := []string{"Bearer aicode-T0-initial", "Bearer aicode-T1", "Bearer aicode-T2"}
			if len(seenAuthHeaders) != len(wantHeaders) {
				t.Fatalf("%s seenAuthHeaders = %v, want %v", mode, seenAuthHeaders, wantHeaders)
			}
			for i := range wantHeaders {
				if seenAuthHeaders[i] != wantHeaders[i] {
					t.Fatalf("%s seenAuthHeaders[%d] = %q, want %q (all=%v)", mode, i, seenAuthHeaders[i], wantHeaders[i], seenAuthHeaders)
				}
			}
		}

		for _, mode := range []string{"Execute", "executeClaudeNonStream", "ExecuteStream"} {
			t.Run(mode, func(t *testing.T) {
				runScenario(t, mode)
			})
		}

		t.Run("atomic compare-and-delete preserves newer cached token", func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			exec := NewAntigravityExecutor(&config.Config{})
			auth := newAntigravity401TestAuth("auth-aicode-cas", "https://ag-aicode-cas.test", "std-tok", "rt-cas")
			cacheKey := antigravityAICodeCacheKey(auth)
			setAICodeCachedToken(cacheKey, "aicode-newer-T3", antigravityNow().Add(time.Hour))

			exec.evictRejectedAICodeAccessToken(auth, "aicode-older-T2")
			if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); !ok || cached != "aicode-newer-T3" {
				t.Fatalf("evictRejectedAICodeAccessToken deleted newer token: got=(%q, %v), want (aicode-newer-T3, true)", cached, ok)
			}
			exec.evictRejectedAICodeAccessToken(auth, "aicode-newer-T3")
			if cached, ok := getFreshAICodeCachedToken(cacheKey, "", antigravityNow()); ok || cached != "" {
				t.Fatalf("evictRejectedAICodeAccessToken failed to evict matching token: got=(%q, %v)", cached, ok)
			}
		})
	})
}

func TestAntigravity401Round4ReviewFixes(t *testing.T) {
	t.Run("normal singleflight waiter hitting rejectedFresh preserves AlternateTokenUnauthorized and keeps Manager credential healthy for v1internal", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		origHook := antigravityAICodeFlightRegisteredHook
		t.Cleanup(func() { antigravityAICodeFlightRegisteredHook = origHook })

		var regCount atomic.Int32
		secondJoined := make(chan struct{})
		antigravityAICodeFlightRegisteredHook = func(_ string) {
			if regCount.Add(1) == 2 {
				close(secondJoined)
			}
		}

		var tokenCalls atomic.Int32
		var v1internalCalls atomic.Int32
		mintStarted := make(chan struct{})
		releaseMint := make(chan struct{})
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				if tokenCalls.Add(1) == 1 {
					close(mintStarted)
					<-releaseMint
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"rejected-fresh-mgr-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			if strings.Contains(req.URL.Host, "ag-r4-mgr.test") {
				v1internalCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"v1internal still healthy"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			}
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		mgr.RegisterExecutor(exec)
		auth := newAntigravity401TestAuth("auth-r4-sf-mgr", "https://ag-r4-mgr.test", "valid-std-oauth-tok", "rt-r4-sf-mgr")
		auth.Status = cliproxyauth.StatusActive
		if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register: %v", errReg)
		}
		registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")

		cacheKey := antigravityAICodeCacheKey(auth)
		setAICodeCachedToken(cacheKey, "rejected-fresh-mgr-tok", antigravityNow().Add(time.Hour))

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		var errForce, errMgr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, errForce = exec.forceRefreshAntigravityTokenOn401(ctx, auth, true, "rejected-fresh-mgr-tok")
		}()
		<-mintStarted
		go func() {
			defer wg.Done()
			_, errMgr = mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"normal waiter"}]}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		}()
		<-secondJoined
		close(releaseMint)
		wg.Wait()

		if !errors.Is(errForce, errAntigravity401UnchangedToken) {
			t.Fatalf("force-refresh err = %v, want errors.Is(errAntigravity401UnchangedToken)", errForce)
		}
		if !errors.Is(errMgr, errAntigravity401UnchangedToken) {
			t.Fatalf("normal Manager waiter err = %v, want errors.Is(errAntigravity401UnchangedToken)", errMgr)
		}
		var altErr interface{ IsAlternateTokenUnauthorized() bool }
		if !errors.As(errMgr, &altErr) || !altErr.IsAlternateTokenUnauthorized() {
			t.Fatalf("normal Manager waiter err missing IsAlternateTokenUnauthorized=true: %T %v", errMgr, errMgr)
		}
		var attemptedErr interface{ IsUnauthorizedRefreshAttempted() bool }
		if !errors.As(errMgr, &attemptedErr) || !attemptedErr.IsUnauthorizedRefreshAttempted() {
			t.Fatalf("normal Manager waiter err missing IsUnauthorizedRefreshAttempted=true: %T %v", errMgr, errMgr)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("tokenCalls = %d, want 1", got)
		}

		stored, ok := mgr.GetByID(auth.ID)
		if !ok || stored == nil {
			t.Fatal("auth missing from manager")
		}
		if stored.Unavailable {
			t.Fatalf("stored.Unavailable = true, want false after alternate-token rejectedFresh")
		}
		if stored.Status != cliproxyauth.StatusActive {
			t.Fatalf("stored.Status = %q, want active", stored.Status)
		}
		if stored.RejectedAccessToken != "" {
			t.Fatalf("stored.RejectedAccessToken = %q, want empty", stored.RejectedAccessToken)
		}
		if ms := stored.ModelStates["gemini-4-carbon-high"]; ms != nil && ms.Unavailable {
			t.Fatalf("model state marked Unavailable=true after alternate-token rejectedFresh: %+v", ms)
		}

		// Standard v1internal OAuth request (explicit VALIDATED mode routes directly to v1internal) MUST immediately succeed on the same healthy credential.
		respV1, errV1 := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"toolConfig":{"functionCallingConfig":{"mode":"VALIDATED"}},"contents":[{"role":"user","parts":[{"text":"standard v1internal"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errV1 != nil {
			t.Fatalf("standard v1internal Execute() failed on credential after rejectedFresh: %v", errV1)
		}
		if v1internalCalls.Load() != 1 || !strings.Contains(string(respV1.Payload), "v1internal still healthy") {
			t.Fatalf("unexpected v1internal recovery: calls=%d payload=%s", v1internalCalls.Load(), respV1.Payload)
		}
	})

	t.Run("non-empty JSON Content-Type 401 validates raw bytes directly without TrimSpace", func(t *testing.T) {
		unclassifiedCases := []struct {
			name        string
			contentType string
			body        string
		}{
			{name: "spaces_only", contentType: "application/json", body: "   "},
			{name: "json_ws_only", contentType: "application/json; charset=utf-8", body: "\t\r\n "},
			{name: "vtab_padded_json", contentType: "application/json", body: "\v{\"error\":{}}"},
			{name: "formfeed_padded_json", contentType: "application/problem+json", body: "\f{\"error\":{}}"},
			{name: "nbsp_padded_json", contentType: "application/json", body: "\u00a0{\"error\":{}}"},
		}
		for _, tc := range unclassifiedCases {
			t.Run(tc.name, func(t *testing.T) {
				var oauthCalls atomic.Int32
				var upstreamCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						oauthCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"must-not-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					upstreamCalls.Add(1)
					return &http.Response{
						StatusCode:    http.StatusUnauthorized,
						ContentLength: int64(len(tc.body)),
						Header:        http.Header{"Content-Type": []string{tc.contentType}},
						Body:          io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})
				mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
				mgr.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))
				auth := newAntigravity401TestAuth("auth-r4-rawjson-"+tc.name, "https://ag-r4-rawjson.test", "valid-tok", "rt-r4-"+tc.name)
				if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("Register: %v", errReg)
				}
				registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				_, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errExec == nil {
					t.Fatal("expected 401 error")
				}
				if oauthCalls.Load() != 0 {
					t.Fatalf("oauthCalls = %d, want 0", oauthCalls.Load())
				}
				if upstreamCalls.Load() != 1 {
					t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls.Load())
				}
				var sErr statusErr
				if !errors.As(errExec, &sErr) || !sErr.unclassifiedUnauthorized {
					t.Fatalf("expected unclassifiedUnauthorized error, got %v", errExec)
				}
				stored, ok := mgr.GetByID(auth.ID)
				if !ok || stored == nil {
					t.Fatal("auth missing from manager")
				}
				if stored.Unavailable {
					t.Fatalf("stored.Unavailable = true, want false")
				}
				if stored.RejectedAccessToken != "" {
					t.Fatalf("stored.RejectedAccessToken = %q, want empty", stored.RejectedAccessToken)
				}
			})
		}

		// Positive controls: truly zero-length body and RFC 8259 whitespace-padded valid JSON still refresh once and recover.
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "zero_length_json_ct", body: ""},
			{name: "rfc8259_ws_padded_valid_json", body: " \t\n{\"error\":{\"code\":401}}\r\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var oauthCalls atomic.Int32
				var upstreamCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						oauthCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-r4-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					if upstreamCalls.Add(1) == 1 {
						return &http.Response{
							StatusCode:    http.StatusUnauthorized,
							ContentLength: int64(len(tc.body)),
							Header:        http.Header{"Content-Type": []string{"application/json"}},
							Body:          io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered"}]},"finishReason":"STOP"}]}}`)),
					}, nil
				})
				exec := NewAntigravityExecutor(&config.Config{})
				auth := newAntigravity401TestAuth("auth-r4-pos-"+tc.name, "https://ag-r4-pos.test", "stale-tok", "rt-r4-pos-"+tc.name)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
				if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
					t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
				}
				if !strings.Contains(string(resp.Payload), "recovered") {
					t.Fatalf("unexpected payload: %s", resp.Payload)
				}
			})
		}
	})
}

func TestAntigravity401PreFirstByteInBandStreamRefreshRetryOnce(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	t.Run("v1internal leg 1 pre-first-byte in-band 401 refreshes once and redials", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		var seenAuthHeaders []string
		var firstReqAuthAtClose string
		var firstBodyClosed atomic.Bool
		var mu sync.Mutex

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-token-inband-v1","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://ag-inband-401-v1.test/v1internal:streamGenerateContent?alt=sse":
				n := upstreamCalls.Add(1)
				mu.Lock()
				seenAuthHeaders = append(seenAuthHeaders, req.Header.Get("Authorization"))
				mu.Unlock()
				if n == 1 {
					sse := `data: {"error":{"code":401,"message":"expired token","status":"UNAUTHENTICATED"}}` + "\n\n"
					firstReq := req
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body: &antigravityCloseInspectReadCloser{
							Reader: strings.NewReader(sse),
							onClose: func() {
								mu.Lock()
								firstReqAuthAtClose = firstReq.Header.Get("Authorization")
								mu.Unlock()
								firstBodyClosed.Store(true)
							},
						},
					}, nil
				}
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"stream inband recovered"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}` + "\n\n"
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

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-inband-401-v1", "https://ag-inband-401-v1.test", "stale-token-inband-v1", "rt-inband-401-v1")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello stream"}]}]}}`)

		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var gotText string
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v, want recovery after in-band 401 refresh", chunk.Err)
			}
			if txt := ojson.GetBytes(chunk.Payload, "response.candidates.0.content.parts.0.text").String(); txt != "" {
				gotText += txt
			}
		}
		if !strings.Contains(gotText, "stream inband recovered") {
			t.Fatalf("stream text = %q, want to contain %q", gotText, "stream inband recovered")
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenAuthHeaders) != 2 || seenAuthHeaders[0] != "Bearer stale-token-inband-v1" || seenAuthHeaders[1] != "Bearer fresh-token-inband-v1" {
			t.Fatalf("seenAuthHeaders = %v, want [Bearer stale-token-inband-v1 Bearer fresh-token-inband-v1]", seenAuthHeaders)
		}
		if !firstBodyClosed.Load() {
			t.Fatal("expected initial HTTP 200 response body to be closed before redial")
		}
		if firstReqAuthAtClose != "Bearer stale-token-inband-v1" {
			t.Fatalf("firstReq Authorization at Close() = %q, want %q (must not mutate in-flight request header)", firstReqAuthAtClose, "Bearer stale-token-inband-v1")
		}
	})

	t.Run("aicode v1alpha leg 1 pre-first-byte in-band 401 evicts token refreshes once and redials", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		var seenAuthHeaders []string
		var mu sync.Mutex

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				n := oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-inband-tok-` + string(rune('0'+n)) + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			n := upstreamCalls.Add(1)
			mu.Lock()
			seenAuthHeaders = append(seenAuthHeaders, req.Header.Get("Authorization"))
			mu.Unlock()
			if n == 1 {
				sse := `data: {"error":{"code":401,"message":"aicode token expired","status":"UNAUTHENTICATED"}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			}
			sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"aicode inband recovered"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}` + "\n\n"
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
		auth := newAntigravity401TestAuth("auth-inband-401-aicode", "", "valid-std-oauth", "rt-inband-401-aicode")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello aicode"}]}]}}`)

		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var gotText string
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v, want recovery after aicode in-band 401 refresh", chunk.Err)
			}
			if txt := ojson.GetBytes(chunk.Payload, "response.candidates.0.content.parts.0.text").String(); txt != "" {
				gotText += txt
			}
		}
		if !strings.Contains(gotText, "aicode inband recovered") {
			t.Fatalf("stream text = %q, want to contain %q", gotText, "aicode inband recovered")
		}
		if oauthCalls.Load() != 2 || upstreamCalls.Load() != 2 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 2 and 2", oauthCalls.Load(), upstreamCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenAuthHeaders) != 2 || seenAuthHeaders[0] != "Bearer aicode-inband-tok-1" || seenAuthHeaders[1] != "Bearer aicode-inband-tok-2" {
			t.Fatalf("seenAuthHeaders = %v, want [Bearer aicode-inband-tok-1 Bearer aicode-inband-tok-2]", seenAuthHeaders)
		}
	})

	t.Run("continuation leg 2 pre-first-byte in-band 401 refreshes once and resumes", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32
		var seenAuthHeaders []string
		var seenBodies []string
		var mu sync.Mutex

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-leg2-inband","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			bodyBytes, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatalf("failed reading upstream request body: %v", errRead)
			}
			n := upstreamCalls.Add(1)
			mu.Lock()
			seenAuthHeaders = append(seenAuthHeaders, req.Header.Get("Authorization"))
			seenBodies = append(seenBodies, string(bodyBytes))
			mu.Unlock()
			switch n {
			case 1:
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg1 "}]},"finishReason":"CONTINUATION","continuationToken":"cont-tok-inband-401"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			case 2:
				sse := `data: {"error":{"code":401,"message":"expired between legs","status":"UNAUTHENTICATED"}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg2 recovered"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":4,"totalTokenCount":9}}}` + "\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-inband-401-leg2", "https://ag-inband-401-leg2.test", "stale-leg2-inband", "rt-inband-401-leg2")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		payload := []byte(`{"model":"gemini-4-carbon-high","messages":[{"role":"user","content":"continue me"}],"stream":true}`)

		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var combined strings.Builder
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v, want leg 2 recovery after in-band 401 refresh", chunk.Err)
			}
			combined.Write(chunk.Payload)
		}
		if !strings.Contains(combined.String(), "leg1 ") || !strings.Contains(combined.String(), "leg2 recovered") {
			t.Fatalf("stream output = %q, want both leg1 and leg2 recovered", combined.String())
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 3 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 3", oauthCalls.Load(), upstreamCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenAuthHeaders) != 3 || seenAuthHeaders[0] != "Bearer stale-leg2-inband" || seenAuthHeaders[1] != "Bearer stale-leg2-inband" || seenAuthHeaders[2] != "Bearer fresh-leg2-inband" {
			t.Fatalf("seenAuthHeaders = %v", seenAuthHeaders)
		}
		if len(seenBodies) != 3 {
			t.Fatalf("len(seenBodies) = %d, want 3", len(seenBodies))
		}
		if !strings.Contains(seenBodies[1], "cont-tok-inband-401") || !strings.Contains(seenBodies[2], "cont-tok-inband-401") {
			t.Fatalf("continuation leg payloads missing cont-tok-inband-401: leg2=%s redial=%s", seenBodies[1], seenBodies[2])
		}
		if seenBodies[1] != seenBodies[2] {
			t.Fatalf("continuation leg 2 redial payload mismatch:\nwant: %s\ngot:  %s", seenBodies[1], seenBodies[2])
		}
	})

	t.Run("repeated in-band 401 does not refresh twice and sets IsUnauthorizedRefreshAttempted", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				n := oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-inband-repeat-` + string(rune('0'+n)) + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			sse := `data: {"error":{"code":401,"message":"still unauthenticated","status":"UNAUTHENTICATED"}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-inband-401-repeat", "https://ag-inband-401-repeat.test", "stale-inband-repeat", "rt-inband-401-repeat")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() initial error = %v", errStream)
		}
		var streamErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
		}
		if streamErr == nil {
			t.Fatal("expected stream 401 error after repeated in-band 401")
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
		}
		var attempted interface{ IsUnauthorizedRefreshAttempted() bool }
		if !errors.As(streamErr, &attempted) || !attempted.IsUnauthorizedRefreshAttempted() {
			t.Fatalf("repeated in-band 401 error missing IsUnauthorizedRefreshAttempted=true: %T %v", streamErr, streamErr)
		}
	})

	t.Run("post-first-byte in-band 401 does not refresh or redial", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"must-not-refresh","expires_in":3600}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}]}}` + "\n\n" +
				`data: {"error":{"code":401,"message":"mid-stream unauthenticated","status":"UNAUTHENTICATED"}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-inband-401-post", "https://ag-inband-401-post.test", "tok-inband-post", "rt-inband-401-post")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() initial error = %v", errStream)
		}
		var gotText string
		var streamErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
				continue
			}
			gotText += ojson.GetBytes(chunk.Payload, "response.candidates.0.content.parts.0.text").String()
		}
		if !strings.Contains(gotText, "partial") {
			t.Fatalf("expected partial text before mid-stream 401, got %q", gotText)
		}
		if streamErr == nil {
			t.Fatal("expected stream error on post-first-byte in-band 401")
		}
		if oauthCalls.Load() != 0 || upstreamCalls.Load() != 1 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 0 and 1", oauthCalls.Load(), upstreamCalls.Load())
		}
	})

	t.Run("non-retryable policy 401 in-band does not refresh or redial", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"must-not-refresh","expires_in":3600}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			sse := `data: {"error":{"code":401,"message":"Policy required","status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-inband-401-policy", "https://ag-inband-401-policy.test", "tok-inband-policy", "rt-inband-401-policy")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() initial error = %v", errStream)
		}
		var streamErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
		}
		if streamErr == nil {
			t.Fatal("expected stream error on policy 401")
		}
		if oauthCalls.Load() != 0 || upstreamCalls.Load() != 1 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 0 and 1", oauthCalls.Load(), upstreamCalls.Load())
		}
	})
}

type antigravityCloseInspectReadCloser struct {
	io.Reader
	onClose func()
}

func (c *antigravityCloseInspectReadCloser) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

func TestAntigravity401PreFirstByteForceRefreshRetryOnce_CountTokens(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	var oauthCalls atomic.Int32
	var upstreamCalls atomic.Int32
	var seenAuthHeaders []string
	var mu sync.Mutex

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-token-count","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		case "https://ag-401-count.test/v1internal:countTokens":
			n := upstreamCalls.Add(1)
			mu.Lock()
			seenAuthHeaders = append(seenAuthHeaders, req.Header.Get("Authorization"))
			mu.Unlock()
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"totalTokens":42}`)),
			}, nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL.String())
			return nil, nil
		}
	})

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newAntigravity401TestAuth("auth-401-count", "https://ag-401-count.test", "stale-token-count", "rt-401-count")
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)

	resp, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v, want recovery after 401 force refresh", errCount)
	}
	if got := ojson.GetBytes(resp.Payload, "totalTokens").Int(); got != 42 {
		t.Fatalf("totalTokens = %d, want 42 (payload=%s)", got, resp.Payload)
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("oauthCalls = %d, want 1", oauthCalls.Load())
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstreamCalls = %d, want 2", upstreamCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenAuthHeaders) != 2 || seenAuthHeaders[0] != "Bearer stale-token-count" || seenAuthHeaders[1] != "Bearer fresh-token-count" {
		t.Fatalf("seenAuthHeaders = %v, want [Bearer stale-token-count Bearer fresh-token-count]", seenAuthHeaders)
	}
}

func TestAntigravity401CountTokens_RetryFailureAndAnnotations(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	t.Run("repeated 401 after refresh retry annotates unauthorizedRefreshAttempted and avoids duplicate Manager refresh", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-still-401","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://ag-401-count-fail.test/v1internal:countTokens":
				upstreamCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"invalid credentials","status":"UNAUTHENTICATED"}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		mgr.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))
		auth := newAntigravity401TestAuth("auth-401-count-fail", "https://ag-401-count-fail.test", "stale-tok-fail", "rt-count-fail")
		if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register: %v", errReg)
		}
		registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errCount := mgr.ExecuteCount(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errCount == nil {
			t.Fatal("expected 401 error after retry failure")
		}
		if oauthCalls.Load() != 1 {
			t.Fatalf("oauthCalls = %d, want 1", oauthCalls.Load())
		}
		if upstreamCalls.Load() != 2 {
			t.Fatalf("upstreamCalls = %d, want 2", upstreamCalls.Load())
		}
		var attempted interface{ IsUnauthorizedRefreshAttempted() bool }
		if !errors.As(errCount, &attempted) || !attempted.IsUnauthorizedRefreshAttempted() {
			t.Fatalf("expected IsUnauthorizedRefreshAttempted()=true, got %T %v", errCount, errCount)
		}
	})

	t.Run("unclassified 401 skips refresh, annotates unclassifiedUnauthorized, and preserves healthy auth in Manager", func(t *testing.T) {
		cases := []struct {
			name        string
			contentType string
			body        string
		}{
			{name: "malformed_json", contentType: "application/json", body: `{"error":`},
			{name: "oversize_401_body", contentType: "text/plain", body: strings.Repeat("x", antigravity401MaxErrorBodyBytes+32)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var oauthCalls atomic.Int32
				var upstreamCalls atomic.Int32

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						oauthCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"must-not-mint","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					upstreamCalls.Add(1)
					return &http.Response{
						StatusCode:    http.StatusUnauthorized,
						ContentLength: int64(len(tc.body)),
						Header:        http.Header{"Content-Type": []string{tc.contentType}},
						Body:          io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})

				mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
				mgr.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))
				auth := newAntigravity401TestAuth("auth-401-count-unclass-"+tc.name, "https://ag-401-count-unclass.test", "valid-tok", "rt-unclass-"+tc.name)
				if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("Register: %v", errReg)
				}
				registerAntigravityTestModels(t, auth.ID, "gemini-4-carbon-high")

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				_, errCount := mgr.ExecuteCount(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errCount == nil {
					t.Fatal("expected 401 error")
				}
				if oauthCalls.Load() != 0 {
					t.Fatalf("oauthCalls = %d, want 0", oauthCalls.Load())
				}
				if upstreamCalls.Load() != 1 {
					t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls.Load())
				}
				var sErr statusErr
				if !errors.As(errCount, &sErr) || !sErr.unclassifiedUnauthorized {
					t.Fatalf("expected unclassifiedUnauthorized error, got %T %v", errCount, errCount)
				}
				if sErr.IsUnauthorizedRefreshAttempted() {
					t.Fatal("expected unauthorizedRefreshAttempted=false")
				}
				stored, ok := mgr.GetByID(auth.ID)
				if !ok || stored == nil {
					t.Fatal("auth missing from manager")
				}
				if stored.Unavailable {
					t.Fatal("stored.Unavailable = true, want false")
				}
				if stored.RejectedAccessToken != "" {
					t.Fatalf("stored.RejectedAccessToken = %q, want empty", stored.RejectedAccessToken)
				}
			})
		}
	})

	t.Run("non-refreshable 401 policy error skips refresh", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"must-not-mint","expires_in":3600}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"API key not valid.","status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-count-policy", "https://ag-401-count-policy.test", "stale-tok-policy", "rt-policy")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errCount == nil {
			t.Fatal("expected 401 policy error")
		}
		if oauthCalls.Load() != 0 {
			t.Fatalf("oauthCalls = %d, want 0", oauthCalls.Load())
		}
		if upstreamCalls.Load() != 1 {
			t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls.Load())
		}
		var sErr statusErr
		if !errors.As(errCount, &sErr) || sErr.IsUnauthorizedRefreshAttempted() {
			t.Fatalf("expected statusErr without unauthorizedRefreshAttempted, got %T %v", errCount, errCount)
		}
	})

	t.Run("terminal OAuth refresh failure replaces upstream 401", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)),
				}, nil
			case "https://ag-401-count-revoked.test/v1internal:countTokens":
				upstreamCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired token","status":"UNAUTHENTICATED"}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-count-revoked", "https://ag-401-count-revoked.test", "stale-tok-revoked", "rt-revoked")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errCount == nil {
			t.Fatal("expected terminal refresh error")
		}
		if _, terminal := errors.AsType[antigravity.TerminalOAuthGrantError](errCount); !terminal {
			t.Fatalf("expected TerminalOAuthGrantError, got %T: %v", errCount, errCount)
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 1 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 1", oauthCalls.Load(), upstreamCalls.Load())
		}
	})

	t.Run("read error blocked on 401 annotates unclassifiedUnauthorized", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return nil, errors.New("unexpected oauth refresh")
			}
			upstreamCalls.Add(1)
			partial := `{"error":{"code":401,"message":"billing disabled","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: &partialErrReadCloser{
					data: []byte(partial),
					err:  io.ErrUnexpectedEOF,
				},
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-count-readerr", "https://ag-401-count-readerr.test", "stale-tok-readerr", "rt-readerr")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errCount == nil {
			t.Fatal("expected 401 error on blocked read failure")
		}
		if oauthCalls.Load() != 0 || upstreamCalls.Load() != 1 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 0 and 1", oauthCalls.Load(), upstreamCalls.Load())
		}
		var sErr statusErr
		if !errors.As(errCount, &sErr) || sErr.StatusCode() != http.StatusUnauthorized || !sErr.IsUnclassifiedUnauthorized() {
			t.Fatalf("expected statusErr 401 with unclassifiedUnauthorized=true, got %#v", errCount)
		}
	})

	t.Run("HTTP 200 in-band 401 after 401 retry propagates unauthorizedRefreshAttempted", func(t *testing.T) {
		var oauthCalls atomic.Int32
		var upstreamCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-inband-401","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://ag-401-count-inband.test/v1internal:countTokens":
				if upstreamCalls.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired token","status":"UNAUTHENTICATED"}}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"still unauthorized","status":"UNAUTHENTICATED"}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-401-count-inband", "https://ag-401-count-inband.test", "stale-tok-inband", "rt-inband")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errCount == nil {
			t.Fatal("expected in-band 401 error")
		}
		if oauthCalls.Load() != 1 || upstreamCalls.Load() != 2 {
			t.Fatalf("oauthCalls=%d upstreamCalls=%d, want 1 and 2", oauthCalls.Load(), upstreamCalls.Load())
		}
		var attempted interface{ IsUnauthorizedRefreshAttempted() bool }
		if !errors.As(errCount, &attempted) || !attempted.IsUnauthorizedRefreshAttempted() {
			t.Fatalf("expected IsUnauthorizedRefreshAttempted()=true, got %T %v", errCount, errCount)
		}
	})
}

type partialErrReadCloser struct {
	data []byte
	off  int
	err  error
}

func (r *partialErrReadCloser) Read(p []byte) (int, error) {
	if r.off < len(r.data) {
		n := copy(p, r.data[r.off:])
		r.off += n
		return n, nil
	}
	return 0, r.err
}

func (r *partialErrReadCloser) Close() error { return nil }

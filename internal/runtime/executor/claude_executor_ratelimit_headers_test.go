package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeRateLimitErrorHeadersOnlyRatelimit(t *testing.T) {
	headers := http.Header{
		"Anthropic-Ratelimit-Unified-Status":         []string{"rejected"},
		"anthropic-ratelimit-unified-5h-utilization": []string{"1.00"},
		"Retry-After": []string{"120"},
		"Set-Cookie":  []string{"session=secret"},
	}

	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`))

	var carrier interface{ Headers() http.Header }
	if !errors.As(err, &carrier) || carrier == nil {
		t.Fatalf("expected %T to expose Headers()", err)
	}
	got := carrier.Headers()
	if len(got) != 2 {
		t.Fatalf("Headers() = %v, want exactly the two anthropic-ratelimit-* entries", got)
	}
	if v := got.Get("Anthropic-Ratelimit-Unified-Status"); v != "rejected" {
		t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected", v)
	}
	if v := got.Get("Anthropic-Ratelimit-Unified-5h-Utilization"); v != "1.00" {
		t.Fatalf("Anthropic-Ratelimit-Unified-5h-Utilization = %q, want 1.00", v)
	}
	// The returned header set must be a copy.
	got.Set("Anthropic-Ratelimit-Unified-Status", "mutated")
	if v := carrier.Headers().Get("Anthropic-Ratelimit-Unified-Status"); v != "rejected" {
		t.Fatalf("Headers() aliased internal state, got %q", v)
	}
}

func TestClaudeRateLimitErrorHeadersNilWithoutRatelimit(t *testing.T) {
	headers := http.Header{"Retry-After": []string{"30"}}

	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error"}}`))

	var carrier interface{ Headers() http.Header }
	if !errors.As(err, &carrier) || carrier == nil {
		t.Fatalf("expected %T to expose Headers()", err)
	}
	if got := carrier.Headers(); got != nil {
		t.Fatalf("Headers() = %v, want nil", got)
	}
}

func TestClaudeEntitlementErrorDoesNotExposeRatelimitHeaders(t *testing.T) {
	headers := http.Header{"Anthropic-Ratelimit-Unified-Status": []string{"allowed"}}

	err := classifyClaudeUpstreamError(http.StatusTooManyRequests, headers, []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fast request rejected: usage credits required"}}`))

	var carrier interface{ Headers() http.Header }
	if errors.As(err, &carrier) && carrier != nil {
		t.Fatalf("entitlement error %T unexpectedly exposes Headers()", err)
	}
}

func TestClaudeExecutor_AuthManager_429PassesRatelimitHeaders(t *testing.T) {
	// Scope: the non-pool path, where cooling is disabled and the upstream 429
	// reaches the caller directly. The pool-exhausted path (default cooling with
	// every candidate cooling) is deliberately not asserted here.
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
				w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
				w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "1.0")
				w.Header().Set("Set-Cookie", "session=secret")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`))
			}))
			defer server.Close()

			// Retries off; cooling is disabled on the auth itself (metadata
			// disable_cooling) so the manager does not route the 429 through the
			// pool-cooldown path, without touching global cooldown state.
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(NewClaudeExecutor(&config.Config{}))

			auth := &cliproxyauth.Auth{
				ID:       uuid.NewString() + "-ratelimit-headers",
				Provider: "claude",
				Attributes: map[string]string{
					"api_key":  "sanitized-test-key",
					"base_url": server.URL,
				},
				Metadata: map[string]any{"disable_cooling": true},
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5"}})
			t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
			if _, err := manager.Register(context.Background(), auth); err != nil {
				t.Fatalf("register auth: %v", err)
			}

			req := cliproxyexecutor.Request{
				Model:   "claude-opus-5",
				Payload: []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`),
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: stream}
			var err error
			if stream {
				_, err = manager.ExecuteStream(context.Background(), []string{"claude"}, req, opts)
			} else {
				_, err = manager.Execute(context.Background(), []string{"claude"}, req, opts)
			}
			if err == nil {
				t.Fatal("expected a rate limit error")
			}

			var cooldown interface{ IsModelCooldown() bool }
			if errors.As(err, &cooldown) && cooldown.IsModelCooldown() {
				t.Fatalf("error %T came through the pool-cooldown path; this test must exercise the non-pool path", err)
			}

			var carrier interface{ Headers() http.Header }
			if !errors.As(err, &carrier) || carrier == nil {
				t.Fatalf("expected %T to expose Headers()", err)
			}
			got := carrier.Headers()
			if v := got.Get("Anthropic-Ratelimit-Unified-Status"); v != "rejected" {
				t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected (headers=%v)", v, got)
			}
			if v := got.Get("Anthropic-Ratelimit-Unified-5h-Utilization"); v != "1.0" {
				t.Fatalf("Anthropic-Ratelimit-Unified-5h-Utilization = %q, want 1.0", v)
			}
			if v := got.Get("Set-Cookie"); v != "" {
				t.Fatalf("Set-Cookie leaked through Headers(): %q", v)
			}
		})
	}
}

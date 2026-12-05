package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkhandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeRateLimitError_HeadersFiltersToAnthropicRatelimit(t *testing.T) {
	t.Run("credential-scoped unified 429 exposes only anthropic-ratelimit headers", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status":         []string{"rejected"},
			"anthropic-ratelimit-unified-5h-status":      []string{"rejected"},
			"anthropic-ratelimit-unified-5h-utilization": []string{"1.00"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       []string{"1776000000"},
			"Anthropic-Ratelimit-Unified-Empty":          []string{},
			"Retry-After":                                []string{"120"},
			"Set-Cookie":                                 []string{"session=secret"},
			"X-Request-Id":                               []string{"req-123"},
		}

		errClassified := classifyClaudeUpstreamError(
			http.StatusTooManyRequests,
			headers,
			[]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`),
		)

		var carrier interface{ Headers() http.Header }
		if !errors.As(errClassified, &carrier) || carrier == nil {
			t.Fatalf("expected %T to implement Headers() http.Header", errClassified)
		}
		got := carrier.Headers()
		want := http.Header{
			"Anthropic-Ratelimit-Unified-Status":         []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"1.00"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       []string{"1776000000"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Headers() = %#v, want %#v", got, want)
		}

		// Mutating the returned map must not alias internal error state.
		got.Set("Anthropic-Ratelimit-Unified-Status", "mutated")
		if gotAfter := carrier.Headers().Get("Anthropic-Ratelimit-Unified-Status"); gotAfter != "rejected" {
			t.Fatalf("Headers() aliased internal state, got %q", gotAfter)
		}
	})

	t.Run("model-scoped 429 also exposes anthropic-ratelimit headers", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status":         []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.42"},
			"Retry-After": []string{"30"},
		}

		errClassified := classifyClaudeUpstreamErrorWithCooling(
			http.StatusTooManyRequests,
			headers,
			[]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"per-minute limit"}}`),
			true,
		)

		var carrier interface{ Headers() http.Header }
		if !errors.As(errClassified, &carrier) || carrier == nil {
			t.Fatalf("expected %T to implement Headers() http.Header", errClassified)
		}
		got := carrier.Headers()
		if len(got) != 2 {
			t.Fatalf("Headers() = %#v, want 2 anthropic-ratelimit-* entries", got)
		}
		if v := got.Get("Anthropic-Ratelimit-Unified-5h-Utilization"); v != "0.42" {
			t.Fatalf("Anthropic-Ratelimit-Unified-5h-Utilization = %q, want 0.42", v)
		}
		if v := got.Get("Retry-After"); v != "" {
			t.Fatalf("Retry-After leaked via Headers(): %q", v)
		}
	})

	t.Run("nil headers when no anthropic-ratelimit headers exist", func(t *testing.T) {
		headers := http.Header{
			"Retry-After":                       []string{"30"},
			"Anthropic-Ratelimit-Unified-Empty": []string{},
		}

		errClassified := classifyClaudeUpstreamError(
			http.StatusTooManyRequests,
			headers,
			[]byte(`{"type":"error","error":{"type":"rate_limit_error"}}`),
		)

		var carrier interface{ Headers() http.Header }
		if !errors.As(errClassified, &carrier) || carrier == nil {
			t.Fatalf("expected %T to implement Headers() http.Header", errClassified)
		}
		if got := carrier.Headers(); got != nil {
			t.Fatalf("Headers() = %#v, want nil", got)
		}
	})

	t.Run("fast-mode entitlement error does not expose ratelimit headers", func(t *testing.T) {
		headers := http.Header{
			"Anthropic-Ratelimit-Unified-Status": []string{"allowed"},
		}

		errClassified := classifyClaudeUpstreamError(
			http.StatusTooManyRequests,
			headers,
			[]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Fast request rejected: usage credits are required for fast mode"}}`),
		)

		var carrier interface{ Headers() http.Header }
		if errors.As(errClassified, &carrier) && carrier != nil {
			t.Fatalf("entitlement error %T unexpectedly exposes Headers()", errClassified)
		}
	})
}

func TestClaudeExecutor_AuthManager_429ExposesRatelimitHeaders(t *testing.T) {
	modes := []string{"execute", "stream"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
				w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
				w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "1.0")
				w.Header().Set("Anthropic-Ratelimit-Unified-5h-Reset", "1776000000")
				w.Header().Set("Retry-After", "120")
				w.Header().Set("Set-Cookie", "session=secret")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`))
			}))
			defer server.Close()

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
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}

			req := cliproxyexecutor.Request{
				Model:   "claude-opus-5",
				Payload: []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Stream:       mode == "stream",
			}

			var errExec error
			switch mode {
			case "execute":
				_, errExec = manager.Execute(context.Background(), []string{"claude"}, req, opts)
			case "stream":
				_, errExec = manager.ExecuteStream(context.Background(), []string{"claude"}, req, opts)
			}
			if errExec == nil {
				t.Fatal("expected a 429 rate limit error, got nil")
			}

			var cooldown interface{ IsModelCooldown() bool }
			if errors.As(errExec, &cooldown) && cooldown.IsModelCooldown() {
				t.Fatalf("error %T came through pool-cooldown path; expected ordinary 429 path", errExec)
			}

			var carrier interface{ Headers() http.Header }
			if !errors.As(errExec, &carrier) || carrier == nil {
				t.Fatalf("expected %T to expose Headers()", errExec)
			}
			got := carrier.Headers()
			if v := got.Get("Anthropic-Ratelimit-Unified-Status"); v != "rejected" {
				t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected (headers=%v)", v, got)
			}
			if v := got.Get("Anthropic-Ratelimit-Unified-5h-Utilization"); v != "1.0" {
				t.Fatalf("Anthropic-Ratelimit-Unified-5h-Utilization = %q, want 1.0", v)
			}
			if v := got.Get("Anthropic-Ratelimit-Unified-5h-Reset"); v != "1776000000" {
				t.Fatalf("Anthropic-Ratelimit-Unified-5h-Reset = %q, want 1776000000", v)
			}
			if v := got.Get("Set-Cookie"); v != "" {
				t.Fatalf("Set-Cookie leaked through Headers(): %q", v)
			}
			if v := got.Get("Retry-After"); v != "" {
				t.Fatalf("Retry-After leaked through Headers(): %q", v)
			}
		})
	}
}

func TestClaudeMessagesRoute_Ordinary429PassthroughRatelimitHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "1.0")
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Reset", "1776000000")
		w.Header().Set("Retry-After", "120")
		w.Header().Set("Set-Cookie", "session=secret")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`))
	}))
	defer server.Close()

	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(&config.Config{}))

	model := "claude-issue-8727-" + uuid.NewString()
	auth := &cliproxyauth.Auth{
		ID:       uuid.NewString() + "-route-ratelimit-headers",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sanitized-test-key",
			"base_url": server.URL,
		},
		Metadata: map[string]any{"disable_cooling": true},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	for _, passthrough := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			name := "passthrough_" + strconv.FormatBool(passthrough) + "_stream_" + strconv.FormatBool(streaming)
			t.Run(name, func(t *testing.T) {
				base := sdkhandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{PassthroughHeaders: passthrough}, manager)
				handler := claudehandlers.NewClaudeCodeAPIHandler(base)
				router := gin.New()
				router.POST("/v1/messages", handler.ClaudeMessages)

				reqBody := `{"model":"` + model + `","max_tokens":16,"stream":` + strconv.FormatBool(streaming) + `,"messages":[{"role":"user","content":"hi"}]}`
				httpReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody))
				httpReq.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httpReq)

				if recorder.Code != http.StatusTooManyRequests {
					t.Fatalf("status = %d, want 429; body=%s", recorder.Code, recorder.Body.String())
				}
				if got := recorder.Header().Get("Set-Cookie"); got != "" {
					t.Fatalf("Set-Cookie leaked to client: %q", got)
				}

				if !passthrough {
					if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "" {
						t.Fatalf("passthrough=false leaked Anthropic-Ratelimit-Unified-Status = %q", got)
					}
					return
				}

				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-Status"); got != "rejected" {
					t.Fatalf("Anthropic-Ratelimit-Unified-Status = %q, want rejected", got)
				}
				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-5h-Utilization"); got != "1.0" {
					t.Fatalf("Anthropic-Ratelimit-Unified-5h-Utilization = %q, want 1.0", got)
				}
				if got := recorder.Header().Get("Anthropic-Ratelimit-Unified-5h-Reset"); got != "1776000000" {
					t.Fatalf("Anthropic-Ratelimit-Unified-5h-Reset = %q, want 1776000000", got)
				}
			})
		}
	}
}

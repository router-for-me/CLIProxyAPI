package openai

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexQuotaExhaustionHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "codex-pool-quota-test"
	for _, tc := range []struct {
		name             string
		transientAttempt int32
		transientCode    string
	}{
		{"all exhausted", 0, ""},
		{"quota last", 1, "rate_limit_exceeded"},
		{"quota first", 2, "rate_limit_exceeded"},
		{"turn capacity", 1, "turn_rate_limit_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			reset := time.Now().Add(2 * time.Hour).Unix()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				if n == tc.transientAttempt {
					_, _ = fmt.Fprintf(w, `{"error":{"type":"rate_limit_error","code":%q,"message":"temporary"}}`, tc.transientCode)
					return
				}
				resetsIn := int64(2*3600) + int64(n-1)*3600
				_, _ = fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","message":"plan exhausted","resets_at":%d,"resets_in_seconds":%d}}`, reset+int64(n-1)*3600, resetsIn)
			}))
			t.Cleanup(upstream.Close)
			cfg := &config.Config{}
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			for _, id := range []string{"quota-test-a", "quota-test-b"} {
				a := &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive,
					Attributes: map[string]string{"api_key": "test-" + id, "base_url": upstream.URL}}
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, err := manager.Register(t.Context(), a); err != nil {
					t.Fatal(err)
				}
			}
			for _, passthrough := range []bool{false, true} {
				cfg.PassthroughHeaders = passthrough
				base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
				router := gin.New()
				router.POST("/v1/responses", NewOpenAIResponsesAPIHandler(base).Responses)
				router.POST("/v1/chat/completions", NewOpenAIAPIHandler(base).ChatCompletions)
				for _, path := range []string{"/v1/responses", "/v1/responses", "/v1/chat/completions"} {
					input := `"input":"hi","stream":true`
					if path == "/v1/chat/completions" {
						input = `"messages":[{"role":"user","content":"hi"}]`
					}
					request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"model":%q,%s}`, model, input)))
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
					recorder := httptest.NewRecorder()
					router.ServeHTTP(recorder, request)
					headers := recorder.Header()
					body := ojson.Parse(recorder.Body.String()).Get("error")
					if recorder.Code != 429 || !body.IsObject() {
						t.Fatalf("%s: got %d %s", path, recorder.Code, recorder.Body.String())
					}
					if tc.transientAttempt != 0 {
						if body.Get("type").String() == "usage_limit_reached" || body.Get("code").String() != "model_cooldown" || headers.Get("Retry-After") == "" || headers.Get("X-Should-Retry") != "" {
							t.Fatalf("%s: mixed pool: %v %s", path, headers, body.Raw)
						}
					} else {
						if body.Get("type").String() != "usage_limit_reached" || body.Get("resets_at").Type != ojson.Number ||
							body.Get("resets_at").Int() != reset || body.Get("retryable").Raw != "false" || headers.Get("X-Should-Retry") != "false" || headers.Get("Retry-After") != "" {
							t.Fatalf("%s: exhausted pool: %v %s", path, headers, body.Raw)
						}
						if resetsIn := body.Get("resets_in_seconds"); resetsIn.Exists() {
							// Fresh exhaustion must reflect the pool's earliest reset (~2h),
							// never the last credential's longer 3h window.
							if got := resetsIn.Int(); got <= 0 || got > 2*3600+5 {
								t.Fatalf("%s: contradictory resets_in_seconds=%d (want <= 7205): %s", path, got, body.Raw)
							}
						}
					}
				}
			}
			if attempts.Load() != 2 {
				t.Fatalf("got %d upstream attempts, want one per credential", attempts.Load())
			}
		})
	}
}

func TestCodexQuotaExhaustionSurvivesOverlapping503HTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, withRetryAfter := range []bool{true, false} {
		name := "with_retry_after"
		if !withRetryAfter {
			name = "without_retry_after"
		}
		t.Run(name, func(t *testing.T) {
			model := "codex-overlap-quota-test-" + name
			reset := time.Now().Add(48 * time.Hour).Unix()
			var n atomic.Int32
			arrived, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseBlocked := func() { releaseOnce.Do(func() { close(release) }) }
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if n.Add(1) == 1 {
					close(arrived)
					<-release
					if withRetryAfter {
						w.Header().Set("Retry-After", "30")
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"overloaded"}}`))
					return
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","message":"plan exhausted","resets_at":%d}}`, reset)
			}))
			t.Cleanup(upstream.Close)
			t.Cleanup(releaseBlocked)

			cfg := &config.Config{}
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			authID := "overlap-one-" + name
			registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
			if _, err := manager.Register(t.Context(), &coreauth.Auth{
				ID:         authID,
				Provider:   "codex",
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"api_key": "test-overlap", "base_url": upstream.URL},
			}); err != nil {
				t.Fatal(err)
			}

			router := gin.New()
			router.POST("/v1/responses", NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).Responses)
			doReq := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"hi","stream":true}`, model)))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}

			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- doReq() }()
			<-arrived

			first := doReq()
			if first.Code != http.StatusTooManyRequests || first.Header().Get("X-Should-Retry") != "false" || first.Header().Get("Retry-After") != "" {
				t.Fatalf("quota response: %d %v %s", first.Code, first.Header(), first.Body.String())
			}

			releaseBlocked()
			overlap := <-done
			overlapBody := ojson.Parse(overlap.Body.String()).Get("error")
			if overlap.Code != http.StatusTooManyRequests || overlap.Header().Get("X-Should-Retry") != "false" || overlap.Header().Get("Retry-After") != "" ||
				overlapBody.Get("type").String() != "usage_limit_reached" || overlapBody.Get("retryable").Raw != "false" || overlapBody.Get("resets_at").Int() != reset {
				t.Fatalf("overlapping 503 should report terminal exhaustion once pool is exhausted: %d %v %s", overlap.Code, overlap.Header(), overlap.Body.String())
			}

			after := doReq()
			body := ojson.Parse(after.Body.String()).Get("error")
			if after.Code != http.StatusTooManyRequests || after.Header().Get("X-Should-Retry") != "false" || after.Header().Get("Retry-After") != "" ||
				body.Get("type").String() != "usage_limit_reached" || body.Get("retryable").Raw != "false" || body.Get("resets_at").Int() != reset {
				t.Fatalf("after overlapping 503, expected terminal quota: %d %v %s", after.Code, after.Header(), after.Body.String())
			}
		})
	}
}

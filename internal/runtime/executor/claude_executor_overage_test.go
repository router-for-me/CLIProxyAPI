package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Anthropic answers 200 and bills extra usage once a model's subscription window
// is exhausted. The only sign is in the response headers, which arrive before the
// body on both paths.
func TestClaudeExecutor_AuthManager_SuccessOverageHeadersSteerSelection(t *testing.T) {
	const (
		model      = "claude-opus-5"
		streamBody = "event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5","stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
			"event: content_block_start\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}` + "\n\n" +
			"event: content_block_stop\n" +
			`data: {"type":"content_block_stop","index":0}` + "\n\n" +
			"event: message_delta\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}` + "\n\n" +
			"event: message_stop\n" +
			`data: {"type":"message_stop"}` + "\n\n"
		messageBody = `{"id":"msg_1","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
	)
	for _, mode := range []string{"execute", "stream"} {
		t.Run(mode, func(t *testing.T) {
			reset := strconv.FormatInt(time.Now().Add(24*time.Hour).Unix(), 10)
			newUpstream := func(hits *atomic.Int64, headers map[string]string) *httptest.Server {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					for name, value := range headers {
						w.Header().Set(name, value)
					}
					if mode == "stream" {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte(streamBody))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(messageBody))
				}))
				t.Cleanup(server.Close)
				return server
			}
			var overageHits, subscriptionHits atomic.Int64
			overage := newUpstream(&overageHits, map[string]string{
				"anthropic-ratelimit-unified-status":               "rejected",
				"anthropic-ratelimit-unified-overage-in-use":       "true",
				"anthropic-ratelimit-unified-overage-status":       "allowed",
				"anthropic-ratelimit-unified-representative-claim": "seven_day_overage_included",
				"anthropic-ratelimit-unified-7d_oi-status":         "rejected",
				"anthropic-ratelimit-unified-7d_oi-reset":          reset,
				"anthropic-ratelimit-unified-reset":                reset,
				"anthropic-ratelimit-unified-5h-status":            "allowed",
				"anthropic-ratelimit-unified-7d-status":            "allowed_warning",
			})
			subscription := newUpstream(&subscriptionHits, map[string]string{
				"anthropic-ratelimit-unified-status":         "allowed",
				"anthropic-ratelimit-unified-5h-status":      "allowed",
				"anthropic-ratelimit-unified-7d-status":      "allowed",
				"anthropic-ratelimit-unified-overage-status": "allowed",
			})

			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(NewClaudeExecutor(&config.Config{}))
			reg := registry.GetGlobalRegistry()
			for _, upstream := range []*httptest.Server{overage, subscription} {
				auth := &cliproxyauth.Auth{
					ID:       uuid.NewString() + "-overage-" + mode,
					Provider: "claude",
					Attributes: map[string]string{
						"api_key":  "sanitized-test-key",
						"base_url": upstream.URL,
					},
				}
				reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
				if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
					t.Fatalf("register auth: %v", errRegister)
				}
			}

			req := cliproxyexecutor.Request{
				Model:   model,
				Payload: []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatClaude,
				ResponseFormat: sdktranslator.FormatClaude,
				Stream:         mode == "stream",
			}
			const requests = 8
			for i := 0; i < requests; i++ {
				if mode == "execute" {
					if _, errExec := manager.Execute(context.Background(), []string{"claude"}, req, opts); errExec != nil {
						t.Fatalf("request %d: %v", i, errExec)
					}
					continue
				}
				result, errExec := manager.ExecuteStream(context.Background(), []string{"claude"}, req, opts)
				if errExec != nil {
					t.Fatalf("request %d: %v", i, errExec)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("request %d: stream error: %v", i, chunk.Err)
					}
				}
			}

			// Round-robin may reach the overage auth once before its first response is seen.
			if got := overageHits.Load(); got > 1 {
				t.Fatalf("auth drawing extra usage served %d of %d requests, want at most 1 (subscription auth served %d)", got, requests, subscriptionHits.Load())
			}
			if got := overageHits.Load() + subscriptionHits.Load(); got != requests {
				t.Fatalf("upstream requests = %d, want %d", got, requests)
			}
		})
	}
}

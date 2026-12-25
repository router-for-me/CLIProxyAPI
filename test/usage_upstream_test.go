package test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestUsageSubscriberObservesTranslatedCodexTarget(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"response.completed","response":{"id":"resp_9265","status":"completed","model":"gpt-5.5","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}` + "\n\n"))
	}))
	t.Cleanup(upstream.Close)
	enabled, stats := redisqueue.Enabled(), redisqueue.UsageStatisticsEnabled()
	redisqueue.SetEnabled(true)
	redisqueue.SetUsageStatisticsEnabled(true)
	t.Cleanup(func() {
		redisqueue.SetUsageStatisticsEnabled(stats)
		redisqueue.SetEnabled(enabled)
	})
	events, unsubscribe := redisqueue.SubscribeUsage()
	t.Cleanup(unsubscribe)
	ctx := logging.WithEndpoint(logging.WithRequestID(t.Context(), t.Name()), "POST /v1/chat/completions")
	auth := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"base_url": upstream.URL + "/v1", "api_key": "sk-test"}}
	_, err := runtimeexecutor.NewCodexExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{
		Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"hello"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case payload, ok := <-events:
			if !ok {
				t.Fatal("usage subscriber closed")
			}
			if ojson.GetBytes(payload, "request_id").String() != t.Name() {
				continue
			}
			for key, want := range map[string]string{
				"endpoint": "POST /v1/chat/completions", "base_url": upstream.URL + "/v1",
				"upstream_endpoint": "POST /v1/responses", "upstream_origin": upstream.URL,
				"upstream_transport": "http", "tokens.total_tokens": "5",
			} {
				if got := ojson.GetBytes(payload, key).String(); got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			return
		case <-deadline:
			t.Fatal("missing Codex usage event")
		}
	}
}

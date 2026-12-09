package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotResponsesMultiAgentV2Input(t *testing.T) {
	const model = "gpt-6.1-sol"
	const payload = `{"input":[{"type":"agent_message","id":"amsg_019f92ae-84fd-76f0-aa66-5a722dee382e","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"Task:\n"},{"type":"encrypted_content","encrypted_content":"Reply only OK"}],"internal_chat_message_metadata_passthrough":{"turn_id":"turn_1"}},{"type":"message","role":"user","author":"/root","recipient":"/root/worker","content":"Follow the task","internal_chat_message_metadata_passthrough":{"turn_id":"turn_2"}}]}`
	for _, tc := range []struct {
		name, userAgent, ginUserAgent  string
		enabled, override, wantRewrite bool
	}{
		{name: "enabled", userAgent: "Codex Desktop/0.174.0-alpha.17", enabled: true, wantRewrite: true},
		{name: "disabled", userAgent: "Codex Desktop/0.174.0-alpha.17"},
		{name: "other client", userAgent: "test-client", enabled: true},
		{name: "unofficial codex client", userAgent: "custom-codex-client/1.0", enabled: true},
		{name: "gin user agent", ginUserAgent: "Codex Desktop/0.174.0-alpha.17", enabled: true, wantRewrite: true},
		{name: "official gin overrides headers", userAgent: "custom-codex-client/1.0", ginUserAgent: "codex-tui/0.174.0", enabled: true, wantRewrite: true},
		{name: "unofficial gin overrides headers", userAgent: "Codex Desktop/0.174.0-alpha.17", ginUserAgent: "custom-codex-client/1.0", enabled: true},
		{name: "payload remains final", userAgent: "Codex Desktop/0.174.0-alpha.17", enabled: true, override: true, wantRewrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Client.Codex.OptimizeMultiAgentV2 = tc.enabled
			if tc.override {
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: model}}, Params: map[string]any{"input.0.content.1.text": "configured task"}}}
			}
			e := NewCopilotExecutor(cfg)
			ctx := context.Background()
			if tc.ginUserAgent != "" {
				ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				ginCtx.Request.Header.Set("User-Agent", tc.ginUserAgent)
				ctx = context.WithValue(ctx, "gin", ginCtx)
			}
			var headers http.Header
			if tc.userAgent != "" {
				headers = http.Header{"User-Agent": []string{tc.userAgent}}
			}
			for _, stream := range []bool{false, true} {
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
				opts := cliproxyexecutor.Options{SourceFormat: tr.FormatOpenAIResponse, Headers: headers}
				p, err := e.prepare(ctx, copilotTestAuth(t, "account", model, copilot.Responses), req, opts, stream, false)
				if err != nil {
					t.Fatal(err)
				}
				item := ojson.GetBytesNoCopy(p.body, "input.0")
				if tc.wantRewrite {
					want := "Reply only OK"
					if tc.override {
						want = "configured task"
					}
					if item.Get("type").String() != "message" || item.Get("role").String() != "user" || item.Get("content.1.type").String() != "input_text" || item.Get("content.1.text").String() != want {
						t.Fatalf("stream=%t: nonportable agent task: %s", stream, item.Raw)
					}
					if item.Get("content.1.encrypted_content").Exists() {
						t.Fatalf("stream=%t: private agent fields remain: %s", stream, item.Raw)
					}
					for _, message := range ojson.GetBytesNoCopy(p.body, "input").Array() {
						if message.Get("author").Exists() || message.Get("recipient").Exists() || message.Get("internal_chat_message_metadata_passthrough").Exists() {
							t.Fatalf("stream=%t: private message metadata remains: %s", stream, message.Raw)
						}
					}
				} else {
					if item.Get("type").String() != "agent_message" || item.Get("content.1.encrypted_content").String() != "Reply only OK" {
						t.Fatalf("stream=%t: unrequested normalization: %s", stream, item.Raw)
					}
					for _, message := range ojson.GetBytesNoCopy(p.body, "input").Array() {
						if message.Get("author").String() != "/root" || message.Get("recipient").String() != "/root/worker" || !message.Get("internal_chat_message_metadata_passthrough").Exists() {
							t.Fatalf("stream=%t: unrequested metadata removal: %s", stream, message.Raw)
						}
					}
				}
				if item.Get("id").String() != "amsg_019f92ae-84fd-76f0-aa66-5a722dee382e" {
					t.Fatalf("stream=%t: agent message ID changed: %s", stream, item.Raw)
				}
				if string(req.Payload) != payload {
					t.Fatal("normalization mutated the caller's input")
				}
			}
		})
	}
}

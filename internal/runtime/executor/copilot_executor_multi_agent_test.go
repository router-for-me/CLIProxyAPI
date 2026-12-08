package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotResponsesMultiAgentV2Input(t *testing.T) {
	const model = "gpt-6.1-sol"
	const payload = `{"input":[{"type":"agent_message","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"Task:\n"},{"type":"encrypted_content","encrypted_content":"Reply only OK"}]}]}`
	for _, tc := range []struct {
		name, userAgent   string
		enabled, override bool
	}{
		{"enabled", "Codex Desktop/0.174.0-alpha.17", true, false},
		{"disabled", "Codex Desktop/0.174.0-alpha.17", false, false},
		{"other client", "test-client", true, false},
		{"payload remains final", "Codex Desktop/0.174.0-alpha.17", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Client.Codex.OptimizeMultiAgentV2 = tc.enabled
			if tc.override {
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: model}}, Params: map[string]any{"input.0.content.1.text": "configured task"}}}
			}
			e := NewCopilotExecutor(cfg)
			for _, stream := range []bool{false, true} {
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
				opts := cliproxyexecutor.Options{SourceFormat: tr.FormatOpenAIResponse, Headers: http.Header{"User-Agent": []string{tc.userAgent}}}
				p, err := e.prepare(context.Background(), copilotTestAuth(t, "account", model, copilot.Responses), req, opts, stream, false)
				if err != nil {
					t.Fatal(err)
				}
				item := ojson.GetBytesNoCopy(p.body, "input.0")
				if tc.enabled && tc.userAgent != "test-client" {
					want := "Reply only OK"
					if tc.override {
						want = "configured task"
					}
					if item.Get("type").String() != "message" || item.Get("role").String() != "user" || item.Get("content.1.type").String() != "input_text" || item.Get("content.1.text").String() != want {
						t.Fatalf("stream=%t: nonportable agent task: %s", stream, item.Raw)
					}
					if item.Get("author").Exists() || item.Get("recipient").Exists() || item.Get("content.1.encrypted_content").Exists() {
						t.Fatalf("stream=%t: private agent fields remain: %s", stream, item.Raw)
					}
				} else if item.Get("type").String() != "agent_message" || item.Get("content.1.encrypted_content").String() != "Reply only OK" {
					t.Fatalf("stream=%t: unrequested normalization: %s", stream, item.Raw)
				}
				if string(req.Payload) != payload {
					t.Fatal("normalization mutated the caller's input")
				}
			}
		})
	}
}

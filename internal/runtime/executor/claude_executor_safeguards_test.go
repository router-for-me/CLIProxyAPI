package executor

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeGatewayPreservesSafeguardWireContract(t *testing.T) {
	const safeguards = `[{"type":"dangerous_tool_use","classifier_context":{"protocol_fixture":true}}]`
	const result = `"safeguard_results":[{"relay_fixture":"uninterpreted"}]`
	const message = `{"id":"msg_fixture","type":"message","model":"claude-fable-5-2","role":"assistant","content":[{"type":"tool_use","id":"toolu_fixture","name":"Read","input":{"file_path":"fixture.txt"}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":2},` + result + `}`
	for _, beta := range []string{"dangerous-tool-use-2026-09-03", "dangerous-tool-use-2026-10-15"} {
		for _, native := range []bool{true, false} {
			for _, stream := range []bool{true, false} {
				name := beta
				if native {
					name += "/cli-headers"
				} else {
					name += "/generic"
				}
				if stream {
					name += "/stream"
				} else {
					name += "/json"
				}
				t.Run(name, func(t *testing.T) {
					auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "claude", Metadata: map[string]any{"access_token": "sk-ant-oat01-fixture", "account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}}
					rq := cliproxyexecutor.Request{Model: "claude-fable-5-2", Payload: []byte(`{"model":"claude-fable-5-2","max_tokens":512,"safeguards":` + safeguards + `,"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"Fixture."}]}`)}
					headers := http.Header{"Anthropic-Beta": {beta}, "Anthropic-Version": {"2023-06-01"}}
					if native {
						headers.Set("User-Agent", "claude-cli/2.1.336 (external, cli)")
						headers.Set("X-App", "cli")
					}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: headers}
					calls := 0
					mock := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						calls++
						var body map[string]json.RawMessage
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							t.Fatal(err)
						}
						if string(body["safeguards"]) != safeguards {
							t.Errorf("upstream safeguards changed: %s", body["safeguards"])
						}
						var variants []string
						for _, value := range strings.Split(strings.Join(helps.HeaderValuesCaseInsensitive(req.Header, "Anthropic-Beta"), ","), ",") {
							if strings.HasPrefix(strings.TrimSpace(value), "dangerous-tool-use-") {
								variants = append(variants, strings.TrimSpace(value))
							}
						}
						if len(variants) != 1 || variants[0] != beta {
							t.Errorf("upstream safeguard beta = %v, want [%s]", variants, beta)
						}
						if !stream {
							return claudeThreadTestResponse(req, http.StatusOK, "application/json", message), nil
						}
						events := "data: " + `{"type":"message_start","message":{"id":"msg_fixture","type":"message","model":"claude-fable-5-2","role":"assistant","content":[],"usage":{"input_tokens":2,"output_tokens":0}}}` + "\n\n" +
							"data: " + `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_fixture","name":"Read","input":{}}}` + "\n\n" +
							"data: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
							"data: " + `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":2},` + result + `}` + "\n\n" +
							"data: " + `{"type":"message_stop"}` + "\n\n"
						return claudeThreadTestResponse(req, http.StatusOK, "text/event-stream", events), nil
					})
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(mock))
					exec := NewClaudeExecutor(&config.Config{})
					var payload bytes.Buffer
					if stream {
						resp, err := exec.ExecuteStream(ctx, auth, rq, opts)
						if err != nil {
							t.Fatal(err)
						}
						for c := range resp.Chunks {
							if c.Err != nil {
								t.Fatal(c.Err)
							}
							payload.Write(c.Payload)
						}
					} else {
						resp, err := exec.Execute(ctx, auth, rq, opts)
						if err != nil {
							t.Fatal(err)
						}
						payload.Write(resp.Payload)
					}
					if calls != 1 || !strings.Contains(payload.String(), result) || !strings.Contains(payload.String(), "toolu_fixture") {
						t.Errorf("native response lost safeguard evidence or tool ID; upstream calls=%d", calls)
					}
				})
			}
		}
	}
}

package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// copilotCodexAdditionalToolsRequest mirrors a Codex multi-agent v2 request (#8854):
// the reserved collaboration namespace and the wait tool arrive in input[0].
const copilotCodexAdditionalToolsRequest = `{"stream":false,"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"collaboration","description":"agents","tools":[{"type":"function","name":"wait_agent","strict":false,"description":"Wait","parameters":{"type":"object","properties":{"timeout_ms":{"type":"number","description":"Timeout in milliseconds. Defaults to 30000, min 10000, max 3600000."}},"additionalProperties":false}}]},{"type":"function","name":"wait","strict":false,"description":"Wait for a cell","parameters":{"type":"object","properties":{"cell_id":{"type":"string"},"yield_time_ms":{"type":"number"},"max_tokens":{"type":"number"}},"required":["cell_id"],"additionalProperties":false}}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`

const copilotCodexUserAgent = "codex_cli_rs/0.174.0 (Mac OS 27.2.0; arm64)"

func TestCopilotExecutor_DoesNotNormalizeToolIntegerTypesForCodexUserAgent_Responses(t *testing.T) {
	const model = "gpt-6.2-astra"
	executor := NewCopilotExecutor(&config.Config{})
	auth := copilotTestAuth(t, "account", model, copilot.Responses)
	req := cliproxyexecutor.Request{Model: copilot.ModelPrefix + model, Payload: []byte(copilotCodexAdditionalToolsRequest)}
	for _, stream := range []bool{false, true} {
		var body []byte
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != copilot.Responses {
				t.Errorf("stream=%t: upstream path = %s, want %s", stream, r.URL.Path, copilot.Responses)
			}
			body, _ = io.ReadAll(r.Body)
			wire := `{"id":"resp_1","object":"response","model":"gpt-6.2-astra","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`
			if stream {
				wire = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-6.2-astra\",\"status\":\"in_progress\"}}\n\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-6.2-astra\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n"
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire)), Request: r}, nil
		}))
		opts := cliproxyexecutor.Options{SourceFormat: tr.FormatOpenAIResponse, Stream: stream, OriginalRequest: req.Payload, Headers: http.Header{"User-Agent": {copilotCodexUserAgent}}}
		if stream {
			result, err := executor.ExecuteStream(ctx, auth, req, opts)
			if err != nil {
				t.Fatalf("ExecuteStream() error = %v", err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
			}
		} else if _, err := executor.Execute(ctx, auth, req, opts); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}

		// OpenAI rejects a reserved tool whose schema differs from the configured one,
		// so Codex tool declarations must reach the Responses API unchanged.
		tools := ojson.GetBytes(body, `input.#(type=="additional_tools").tools`)
		for _, path := range []string{
			`#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`,
			`#(name=="wait").parameters.properties.yield_time_ms.type`,
			`#(name=="wait").parameters.properties.max_tokens.type`,
		} {
			if got := tools.Get(path).String(); got != "number" {
				t.Errorf("stream=%t: additional_tools %s = %q, want number; body=%s", stream, path, got, body)
			}
		}
	}
}

func TestCopilotExecutor_CodexToolIntegerTypesFollowRoute(t *testing.T) {
	const chatRequest = `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"wait","parameters":{"type":"object","properties":{"cell_id":{"type":"string"},"yield_time_ms":{"type":"number"}}}}}]}`
	for _, tc := range []struct {
		model, endpoint string
		source          tr.Format
		payload, want   string
		paths           []string
	}{
		// Chat clients reach the Responses route through the Copilot-specific converters.
		{"gpt-6.2-astra", copilot.Responses, tr.FormatOpenAI, chatRequest, "number", []string{
			`tools.#(name=="wait").parameters.properties.yield_time_ms.type`,
		}},
		// Models behind these routes may emit integral floats such as 25000.0,
		// which Codex cannot parse as integers (#6237).
		{"claude-sonnet-5", copilot.Messages, tr.FormatOpenAIResponse, copilotCodexAdditionalToolsRequest, "integer", []string{
			`tools.#(name=="collaboration__wait_agent").input_schema.properties.timeout_ms.type`,
			`tools.#(name=="wait").input_schema.properties.yield_time_ms.type`,
		}},
		{"gemini-4-neon", copilot.Chat, tr.FormatOpenAIResponse, copilotCodexAdditionalToolsRequest, "integer", []string{
			`tools.#(function.name=="collaboration__wait_agent").function.parameters.properties.timeout_ms.type`,
			`tools.#(function.name=="wait").function.parameters.properties.yield_time_ms.type`,
		}},
		{"grok-4.7", copilot.Responses, tr.FormatOpenAIResponse, copilotCodexAdditionalToolsRequest, "integer", []string{
			`tools.#(name=="collaboration-wait_agent").parameters.properties.timeout_ms.type`,
			`tools.#(name=="wait").parameters.properties.yield_time_ms.type`,
		}},
	} {
		t.Run(tc.model, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: copilot.ModelPrefix + tc.model, Payload: []byte(tc.payload)}
			opts := cliproxyexecutor.Options{SourceFormat: tc.source, OriginalRequest: req.Payload, Headers: http.Header{"User-Agent": {copilotCodexUserAgent}}}
			p, err := NewCopilotExecutor(&config.Config{}).prepare(t.Context(), copilotTestAuth(t, "account", tc.model, tc.endpoint), req, opts, false, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range tc.paths {
				if got := ojson.GetBytes(p.body, path).String(); got != tc.want {
					t.Errorf("%s = %q, want %s; body=%s", path, got, tc.want, p.body)
				}
			}
		})
	}
}

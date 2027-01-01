package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Copilot Chat ignores assistant history sent as text blocks, so an openai-compatibility
// provider pointed at Copilot must send it as a string, as the native Copilot executor does.
func TestOpenAICompatExecutorFlattensAssistantTextForCopilot(t *testing.T) {
	const model = "gemini-4-neon"
	const configured = `[{"type":"text","text":"configured"}]`
	const blocks = `[{"type":"text","text":"Code: "},{"type":"text","text":"0731"}]`
	for _, tc := range []struct {
		name     string
		baseURL  string
		stream   bool
		override []config.PayloadRule
		wantRaw  string
	}{
		{name: "copilot buffered", baseURL: "https://api.githubcopilot.com", wantRaw: `"Code: 0731"`},
		{name: "copilot streaming", baseURL: "https://api.githubcopilot.com", stream: true, wantRaw: `"Code: 0731"`},
		{name: "other provider keeps blocks", baseURL: "https://api.example.com/v1", wantRaw: blocks},
		{
			name:    "payload override wins",
			baseURL: "https://api.githubcopilot.com",
			override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: model}},
				Params: map[string]any{"messages.1.content": configured},
			}},
			wantRaw: configured,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, _ = io.ReadAll(req.Body)
				resp := `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
				contentType := "application/json"
				if tc.stream {
					resp = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
					contentType = "text/event-stream"
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(bytes.NewBufferString(resp)), Request: req}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			cfg := &config.Config{}
			cfg.Payload.OverrideRaw = tc.override
			executor := NewOpenAICompatExecutor("openai-compatibility", cfg)
			auth := &cliproxyauth.Auth{Provider: "openai-compatibility", Attributes: map[string]string{"base_url": tc.baseURL, "api_key": "test-key"}}
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"gemini-4-neon","messages":[
				{"role":"user","content":"Give me a code."},
				{"role":"assistant","content":` + blocks + `},
				{"role":"user","content":"Repeat the code."}
			]}`)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: sdktranslator.FormatOpenAI, Stream: tc.stream}
			if tc.stream {
				result, err := executor.ExecuteStream(ctx, auth, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if _, err := executor.Execute(ctx, auth, req, opts); err != nil {
				t.Fatal(err)
			}
			if got := ojson.GetBytesNoCopy(body, "messages.1.content"); got.Raw != tc.wantRaw {
				t.Fatalf("upstream assistant content = %s, want %s", got.Raw, tc.wantRaw)
			}
		})
	}
}

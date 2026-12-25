package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func captureUpstreamUsage(t *testing.T) (context.Context, *multiProviderUsageCapture) {
	t.Helper()
	capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan usage.Record, 4)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
	return usage.WithRequestedModelAlias(t.Context(), t.Name()), capture
}

func TestUsageObservesProviderHTTPRequests(t *testing.T) {
	cfg := &config.Config{}
	for _, tc := range []struct {
		executor             coreauth.ProviderExecutor
		format               sdktranslator.Format
		model, payload, path string
		stream               bool
	}{
		{NewOpenAICompatExecutor("compat", cfg), sdktranslator.FormatOpenAI, "gpt-4o", `{"messages":[{"role":"user","content":"hi"}]}`, "/chat/completions", false},
		{NewClaudeExecutor(cfg), sdktranslator.FormatClaude, "claude-sonnet-4", `{"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, "/v1/messages", false},
		{NewGeminiExecutor(cfg), sdktranslator.FormatGemini, "gemini-2.5-pro", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, "/v1beta/models/gemini-2.5-pro:streamGenerateContent", true},
	} {
		t.Run(tc.executor.Identifier(), func(t *testing.T) {
			ctx, capture := captureUpstreamUsage(t)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/gateway"+tc.path {
					t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
				}
				if !tc.stream {
					http.Error(w, "rejected", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}` + "\n\n"))
			}))
			t.Cleanup(upstream.Close)
			auth := &coreauth.Auth{ID: t.Name(), Provider: tc.executor.Identifier(), Attributes: map[string]string{"base_url": upstream.URL + "/gateway", "api_key": "sk-test"}}
			req := coreexecutor.Request{Model: tc.model, Payload: []byte(tc.payload)}
			opts := coreexecutor.Options{SourceFormat: tc.format, Stream: tc.stream}
			if tc.stream {
				result, errStream := tc.executor.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatal(errStream)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if _, errExecute := tc.executor.Execute(ctx, auth, req, opts); errExecute == nil {
				t.Fatal("expected upstream rejection")
			}
			record := capture.await(t)
			if record.UpstreamOrigin != upstream.URL || record.UpstreamEndpoint != "POST /gateway"+tc.path || record.UpstreamTransport != "http" {
				t.Errorf("destination = %+v", record.UpstreamTarget)
			}
			if tc.stream {
				if record.Failed || record.Detail.TotalTokens != 5 {
					t.Errorf("SSE failed = %t, tokens = %d", record.Failed, record.Detail.TotalTokens)
				}
			} else if !record.Failed {
				t.Error("upstream rejection not recorded as a failure")
			}
		})
	}
}

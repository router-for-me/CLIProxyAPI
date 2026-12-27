package executor

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// The public Responses API rejects nested input_audio with "Missing required
// parameter: 'input[0].content[0].audio_url'", so a chat request that fails over
// from Codex OAuth to an OpenAI API key must be sent with audio_url.
func TestCodexOpenAIAPIKeyChatInputAudioUsesAudioURL(t *testing.T) {
	const payload = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			server, requests := codexAudioCaptureUpstream(t, true)
			target, errParse := parseTestURL(t, server.URL)
			if errParse != nil {
				t.Fatal(errParse)
			}
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.Proxy = nil
			t.Cleanup(transport.CloseIdleConnections)
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", issue6258RedirectTransport{target: target, base: transport})

			exec := NewCodexExecutor(&config.Config{})
			auth := codexAPIKeyTestAuth("https://api.openai.com/v1")
			req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(payload)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream}
			if stream {
				res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			} else if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}

			part := ojson.GetBytes(<-requests, "input.0.content.0")
			if got := part.Get("audio_url").String(); got != "data:audio/wav;base64,UklGRg==" || part.Get("input_audio").Exists() {
				t.Fatalf("audio part = %s, want only audio_url", part.Raw)
			}
		})
	}
}

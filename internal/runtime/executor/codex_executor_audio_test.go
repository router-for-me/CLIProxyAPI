package executor

import (
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexInputAudioReachesUpstream(t *testing.T) {
	const audio = `{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}},{"type":"input_audio","input_audio":{"data":"SUQz","format":"mp3"}}`
	for _, tc := range []struct {
		from sdktranslator.Format
		body string
	}{
		{sdktranslator.FormatOpenAI, `{"model":"gpt-6-luna","messages":[{"role":"user","content":[{"type":"text","text":"Listen"},{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}},` + audio + `]}]}`},
		{sdktranslator.FormatOpenAIResponse, `{"model":"gpt-6-luna","input":[{"role":"user","content":[{"type":"input_text","text":"Listen"},{"type":"input_image","image_url":"data:image/png;base64,QUJD"},` + audio + `]}]}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.from, stream), func(t *testing.T) {
				server, requests := codexIncludeCaptureUpstream(t)
				exec := NewCodexExecutor(&config.Config{})
				auth := codexOAuthTestAuth(server.URL)
				req := cliproxyexecutor.Request{Model: "gpt-6-luna", Payload: []byte(tc.body)}
				opts := cliproxyexecutor.Options{SourceFormat: tc.from, Stream: stream}
				if stream {
					result, err := exec.ExecuteStream(t.Context(), auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = drainChunks(result); err != nil {
						t.Fatal(err)
					}
				} else if _, err := exec.Execute(t.Context(), auth, req, opts); err != nil {
					t.Fatal(err)
				}
				parts := ojson.GetBytes(<-requests, "input.0.content").Array()
				if len(parts) != 4 || parts[0].Get("text").Str != "Listen" || parts[1].Get("image_url").Str != "data:image/png;base64,QUJD" {
					t.Fatalf("unexpected mixed input: %v", parts)
				}
				for i, want := range []string{"data:audio/wav;base64,UklGRg==", "data:audio/mpeg;base64,SUQz"} {
					part := parts[i+2]
					if part.Get("type").Str != "input_audio" || part.Get("audio_url").Str != want || part.Get("input_audio").Exists() {
						t.Errorf("audio part = %s, want audio_url %q", part.Raw, want)
					}
				}
			})
		}
	}
}

func TestCodexInputAudioBeforePayloadRules(t *testing.T) {
	const path = "input.0.content.0.audio_url"
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "gpt-6-luna", Protocol: "codex", Match: []map[string]any{{path: "data:audio/wav;base64,UklGRg=="}}}},
		Params: map[string]any{path: "data:audio/wav;base64,QUJD"},
	}}}}
	payload := []byte(`{"model":"gpt-6-luna","input":[{"type":"message","role":"user","content":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`)
	body := runCodexCaptureRequest(t, "websocket", true, cfg, codexOAuthTestAuth(""), "gpt-6-luna", payload)
	if got := ojson.GetBytes(body, path).Str; got != "data:audio/wav;base64,QUJD" {
		t.Fatalf("configured audio_url was not applied: %q", got)
	}
}

func TestCodexInputAudioScope(t *testing.T) {
	const wav = `"input_audio":{"data":"UklGRg==","format":"wav"}`
	const payload = `{"input":[{"role":"assistant","content":[{"type":"input_audio",` + wav + `}]},{"role":"user","content":[
		{"type":"input_audio","audio_url":"data:audio/wav;base64,QUJD",` + wav + `},
		{"type":"input_audio","file_id":"file-1",` + wav + `},
		{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"flac"}},
		{"type":"input_audio","input_audio":{"data":"invalid!","format":"wav"}},
		{"type":"input_audio",` + wav + `}
	]}]}`
	apply := func(target, protocol string) []byte {
		return helps.ApplyPayloadConfigWithRequestForExecutor(nil, target, "m", protocol, "", "", []byte(payload), nil, "", "", nil)
	}
	if string(apply("meta", "openai-response")) != payload || string(apply("codex", "openai")) != payload {
		t.Fatal("audio changed outside Codex Responses")
	}
	body := apply("codex", "openai-response")
	if ojson.GetBytes(body, "input.1.content.4.audio_url").Str != "data:audio/wav;base64,UklGRg==" {
		t.Fatalf("expected inline audio in Codex Responses: %s", body)
	}
	for _, path := range []string{"input.0.content.0", "input.1.content.0", "input.1.content.1", "input.1.content.2", "input.1.content.3"} {
		if got := ojson.GetBytes(body, path).Raw; got != ojson.Get(payload, path).Raw {
			t.Errorf("%s was changed: %s", path, got)
		}
	}
}

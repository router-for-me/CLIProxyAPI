package executor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/transcription"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestOpenAICompatExecutorTranscriptionUsage(t *testing.T) {
	for _, tc := range []struct {
		name, format, body string
		wantSeconds        float64
		wantTokens         int64
		wantAudioIn        *int64
		wantTextIn         *int64
	}{
		{
			name: "duration", format: "json",
			body:        `{"text":"ok","usage":{"type":"duration","seconds":30}}`,
			wantSeconds: 30,
		},
		{
			name: "verbose duration", format: "verbose_json",
			body:        `{"text":"ok","duration":4.25,"segments":[]}`,
			wantSeconds: 4.25,
		},
		{
			name: "metered duration takes precedence", format: "verbose_json",
			body:        `{"text":"ok","duration":4.25,"usage":{"type":"duration","seconds":5}}`,
			wantSeconds: 5,
		},
		{
			name: "tokens", format: "json",
			body:       `{"text":"ok","usage":{"type":"tokens","input_tokens":8,"output_tokens":2,"total_tokens":10}}`,
			wantTokens: 10,
		},
		{
			name: "verbose duration with tokens", format: "verbose_json",
			body:        `{"text":"ok","duration":2.5,"usage":{"type":"tokens","total_tokens":10}}`,
			wantSeconds: 2.5,
			wantTokens:  10,
		},
		{
			name: "singular input_token_details", format: "json",
			body:        `{"text":"ok","usage":{"type":"tokens","input_tokens":14,"input_token_details":{"text_tokens":4,"audio_tokens":10},"output_tokens":3,"total_tokens":17}}`,
			wantTokens:  17,
			wantAudioIn: usage.Int64Ptr(10),
			wantTextIn:  usage.Int64Ptr(4),
		},
		{
			name: "singular input_token_details with verbose duration", format: "verbose_json",
			body:        `{"text":"ok","duration":6.5,"usage":{"type":"tokens","input_tokens":12,"input_token_details":{"text_tokens":2,"audio_tokens":10},"output_tokens":5,"total_tokens":17}}`,
			wantSeconds: 6.5,
			wantTokens:  17,
			wantAudioIn: usage.Int64Ptr(10),
			wantTextIn:  usage.Int64Ptr(2),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan usage.Record, 1)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })

			ctx := usage.WithRequestedModelAlias(t.Context(), capture.alias)
			exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
			auth := &cliproxyauth.Auth{
				Provider:   exec.Identifier(),
				Attributes: map[string]string{"base_url": server.URL, "api_key": "test-key"},
			}
			doc := ojson.NewDocString(`{"model":"asr","file":{"filename":"clip.wav","data":"YXVkaW8="}}`)
			if err := doc.Set("response_format", tc.format); err != nil {
				t.Fatal(err)
			}
			req := cliproxyexecutor.Request{Model: "asr", Payload: doc.Bytes()}
			opts := cliproxyexecutor.Options{SourceFormat: transcription.Format}
			_, err := exec.Execute(
				ctx,
				auth,
				req,
				opts,
			)
			if err != nil {
				t.Fatal(err)
			}
			detail := capture.await(t).Detail
			if detail.TotalTokens != tc.wantTokens {
				t.Errorf("total tokens = %d, want %d", detail.TotalTokens, tc.wantTokens)
			}
			if tc.wantAudioIn != nil {
				if detail.AudioInputTokens == nil || *detail.AudioInputTokens != *tc.wantAudioIn {
					t.Errorf("audio input tokens = %v, want %d", detail.AudioInputTokens, *tc.wantAudioIn)
				}
			} else if detail.AudioInputTokens != nil {
				t.Errorf("unexpected audio input tokens: %d", *detail.AudioInputTokens)
			}
			if tc.wantTextIn != nil {
				if detail.TextInputTokens == nil || *detail.TextInputTokens != *tc.wantTextIn {
					t.Errorf("text input tokens = %v, want %d", detail.TextInputTokens, *tc.wantTextIn)
				}
			} else if detail.TextInputTokens != nil {
				t.Errorf("unexpected text input tokens: %d", *detail.TextInputTokens)
			}
			media := detail.MediaCounts
			if tc.wantSeconds == 0 {
				if media != nil && media.AudioSeconds != nil {
					t.Errorf("unexpected audio seconds: %v", *media.AudioSeconds)
				}
				return
			}
			if media == nil || media.AudioSeconds == nil || *media.AudioSeconds != tc.wantSeconds {
				t.Errorf("media counts = %+v, want %v audio seconds", media, tc.wantSeconds)
			}
		})
	}
}

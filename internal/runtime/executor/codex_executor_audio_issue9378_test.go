package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func validateOpenAIResponsesInputAudio(body []byte) string {
	for i, item := range ojson.GetBytes(body, "input").Array() {
		for j, part := range item.Get("content").Array() {
			if part.Get("type").String() != "input_audio" {
				continue
			}
			if part.Get("input_audio").Exists() {
				return fmt.Sprintf("Unknown parameter: 'input[%d].content[%d].input_audio'.", i, j)
			}
			if part.Get("data").Exists() {
				return fmt.Sprintf("Unknown parameter: 'input[%d].content[%d].data'.", i, j)
			}
			if part.Get("format").Exists() {
				return fmt.Sprintf("Unknown parameter: 'input[%d].content[%d].format'.", i, j)
			}
			if strings.TrimSpace(part.Get("audio_url").String()) == "" {
				return fmt.Sprintf("Missing required parameter: 'input[%d].content[%d].audio_url'.", i, j)
			}
		}
	}
	return ""
}

func TestShouldNormalizeCodexInputAudioToDataURL_OpenAIHosts_Issue9378(t *testing.T) {
	tests := []struct {
		name            string
		auth            *cliproxyauth.Auth
		baseURL         string
		wantNormalize   bool
		wantFullInclude bool
	}{
		{
			name:            "api key official api.openai.com",
			auth:            codexAPIKeyTestAuth("https://api.openai.com/v1"),
			baseURL:         "https://api.openai.com/v1",
			wantNormalize:   true,
			wantFullInclude: true,
		},
		{
			name:            "api key uppercase host trailing dot and port",
			auth:            codexAPIKeyTestAuth("https://API.OPENAI.COM.:443/v1/"),
			baseURL:         "https://API.OPENAI.COM.:443/v1/",
			wantNormalize:   true,
			wantFullInclude: true,
		},
		{
			name:            "api key regional us host",
			auth:            codexAPIKeyTestAuth("https://us.api.openai.com/v1"),
			baseURL:         "https://us.api.openai.com/v1",
			wantNormalize:   true,
			wantFullInclude: true,
		},
		{
			name:            "api key regional eu host",
			auth:            codexAPIKeyTestAuth("https://eu.api.openai.com/v1"),
			baseURL:         "https://eu.api.openai.com/v1",
			wantNormalize:   true,
			wantFullInclude: true,
		},
		{
			name:            "api key regional jp host over wss",
			auth:            codexAPIKeyTestAuth("wss://jp.api.openai.com/v1"),
			baseURL:         "wss://jp.api.openai.com/v1",
			wantNormalize:   true,
			wantFullInclude: true,
		},
		{
			name:            "siwc default api.openai.com",
			auth:            codexSIWCTestAuth(""),
			baseURL:         defaultOpenAISIWCBaseURL,
			wantNormalize:   true,
			wantFullInclude: true,
		},
		{
			name:            "siwc regional eu host",
			auth:            codexSIWCTestAuth("https://eu.api.openai.com/v1"),
			baseURL:         "https://eu.api.openai.com/v1",
			wantNormalize:   true,
			wantFullInclude: true,
		},
		{
			name:            "api key custom gateway keeps nested",
			auth:            codexAPIKeyTestAuth("https://proxy.example.com/v1"),
			baseURL:         "https://proxy.example.com/v1",
			wantNormalize:   false,
			wantFullInclude: true,
		},
		{
			name:            "api key lookalike suffix keeps nested",
			auth:            codexAPIKeyTestAuth("https://api.openai.com.evil.example/v1"),
			baseURL:         "https://api.openai.com.evil.example/v1",
			wantNormalize:   false,
			wantFullInclude: true,
		},
		{
			name:            "api key compat host keeps nested",
			auth:            codexAPIKeyTestAuth("https://api.openai.compat/v1"),
			baseURL:         "https://api.openai.compat/v1",
			wantNormalize:   false,
			wantFullInclude: true,
		},
		{
			name:            "api key hyphenated prefix lookalike keeps nested",
			auth:            codexAPIKeyTestAuth("https://evil-api.openai.com/v1"),
			baseURL:         "https://evil-api.openai.com/v1",
			wantNormalize:   false,
			wantFullInclude: true,
		},
		{
			name:            "api key multi-level subdomain keeps nested",
			auth:            codexAPIKeyTestAuth("https://a.b.api.openai.com/v1"),
			baseURL:         "https://a.b.api.openai.com/v1",
			wantNormalize:   false,
			wantFullInclude: true,
		},
		{
			name:            "api key double trailing dot host keeps nested",
			auth:            codexAPIKeyTestAuth("https://api.openai.com../v1"),
			baseURL:         "https://api.openai.com../v1",
			wantNormalize:   false,
			wantFullInclude: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldNormalizeCodexInputAudioToDataURL(context.Background(), tc.auth, tc.baseURL, nil); got != tc.wantNormalize {
				t.Fatalf("shouldNormalizeCodexInputAudioToDataURL(%q) = %v, want %v", tc.baseURL, got, tc.wantNormalize)
			}
			if got := shouldPreserveFullCodexOpenAIInclude(context.Background(), tc.auth, tc.baseURL, nil); got != tc.wantFullInclude {
				t.Fatalf("shouldPreserveFullCodexOpenAIInclude(%q) = %v, want %v", tc.baseURL, got, tc.wantFullInclude)
			}
		})
	}
}

func TestCodexOpenAIAPIInputAudioNormalizedToAudioURL_Issue9378(t *testing.T) {
	chatWavPayload := []byte(`{
		"model": "gpt-6.3-astra",
		"stream": false,
		"messages": [{
			"role": "user",
			"content": [
				{"type": "input_audio", "input_audio": {"data": "UklGRg==", "format": "wav"}},
				{"type": "text", "text": "Transcribe this."}
			]
		}]
	}`)
	completedSSE := "data: " + `{"type":"response.completed","response":{"id":"resp_audio_9378","object":"response","status":"completed","model":"gpt-6.3-astra","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"
	modelRule := []config.PayloadModelRule{{Name: "gpt-6.3-astra", Protocol: "codex"}}

	cases := []struct {
		name           string
		auth           *cliproxyauth.Auth
		rules          config.PayloadConfig
		wantURL        string
		wantWSURL      string
		wantAudioURL   string
		wantNestedData string
		wantNestedFmt  string
	}{
		{
			name:         "api key api.openai.com normalizes to audio_url",
			auth:         codexAPIKeyTestAuth("https://api.openai.com/v1"),
			wantURL:      "https://api.openai.com/v1/responses",
			wantWSURL:    "wss://api.openai.com/v1/responses",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "api key regional us.api.openai.com normalizes to audio_url",
			auth:         codexAPIKeyTestAuth("https://us.api.openai.com/v1"),
			wantURL:      "https://us.api.openai.com/v1/responses",
			wantWSURL:    "wss://us.api.openai.com/v1/responses",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "api key regional eu.api.openai.com normalizes to audio_url",
			auth:         codexAPIKeyTestAuth("https://eu.api.openai.com/v1"),
			wantURL:      "https://eu.api.openai.com/v1/responses",
			wantWSURL:    "wss://eu.api.openai.com/v1/responses",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "siwc default api.openai.com normalizes to audio_url",
			auth:         codexSIWCTestAuth(""),
			wantURL:      "https://api.openai.com/v1/responses",
			wantWSURL:    "wss://api.openai.com/v1/responses",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "siwc regional eu.api.openai.com normalizes to audio_url",
			auth:         codexSIWCTestAuth("https://eu.api.openai.com/v1"),
			wantURL:      "https://eu.api.openai.com/v1/responses",
			wantWSURL:    "wss://eu.api.openai.com/v1/responses",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:           "api key custom gateway preserves nested input_audio",
			auth:           codexAPIKeyTestAuth("https://proxy.example.com/v1"),
			wantURL:        "https://proxy.example.com/v1/responses",
			wantWSURL:      "wss://proxy.example.com/v1/responses",
			wantNestedData: "UklGRg==",
			wantNestedFmt:  "wav",
		},
		{
			name:           "siwc custom gateway preserves nested input_audio",
			auth:           codexSIWCTestAuth("https://proxy.example.com/v1"),
			wantURL:        "https://proxy.example.com/v1/responses",
			wantWSURL:      "wss://proxy.example.com/v1/responses",
			wantNestedData: "UklGRg==",
			wantNestedFmt:  "wav",
		},
		{
			name: "api key api.openai.com payload override remains final barrier",
			auth: codexAPIKeyTestAuth("https://api.openai.com/v1"),
			rules: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: modelRule,
					Params: map[string]any{"input.0.content.0.audio_url": "data:audio/mpeg;base64,SUQzBA=="},
				}},
			},
			wantURL:      "https://api.openai.com/v1/responses",
			wantWSURL:    "wss://api.openai.com/v1/responses",
			wantAudioURL: "data:audio/mpeg;base64,SUQzBA==",
		},
		{
			name: "api key api.openai.com payload default does not overwrite normalized audio_url",
			auth: codexAPIKeyTestAuth("https://api.openai.com/v1"),
			rules: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: modelRule,
					Params: map[string]any{"input.0.content.0.audio_url": "data:audio/mpeg;base64,SUQzBA=="},
				}},
			},
			wantURL:      "https://api.openai.com/v1/responses",
			wantWSURL:    "wss://api.openai.com/v1/responses",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
	}

	assertBody := func(t *testing.T, body []byte, wantAudioURL, wantNestedData, wantNestedFmt string) {
		t.Helper()
		parts := ojson.GetBytes(body, "input.0.content").Array()
		if len(parts) != 2 {
			t.Fatalf("content parts count = %d, want 2; raw=%s", len(parts), ojson.GetBytes(body, "input.0.content").Raw)
		}
		audioPart := parts[0]
		if audioPart.Get("type").String() != "input_audio" {
			t.Fatalf("audio part type = %q, want input_audio; raw=%s", audioPart.Get("type").String(), audioPart.Raw)
		}
		if wantAudioURL != "" {
			if errMsg := validateOpenAIResponsesInputAudio(body); errMsg != "" {
				t.Fatalf("strict OpenAI Responses validator rejected payload: %s; raw=%s", errMsg, audioPart.Raw)
			}
			if got := audioPart.Get("audio_url").String(); got != wantAudioURL {
				t.Fatalf("audio_url = %q, want %q; raw=%s", got, wantAudioURL, audioPart.Raw)
			}
			return
		}
		if audioPart.Get("audio_url").Exists() {
			t.Fatalf("expected nested input_audio without audio_url, got %s", audioPart.Raw)
		}
		if got := audioPart.Get("input_audio.data").String(); got != wantNestedData {
			t.Fatalf("input_audio.data = %q, want %q; raw=%s", got, wantNestedData, audioPart.Raw)
		}
		if got := audioPart.Get("input_audio.format").String(); got != wantNestedFmt {
			t.Fatalf("input_audio.format = %q, want %q; raw=%s", got, wantNestedFmt, audioPart.Raw)
		}
	}

	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("http/%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var capturedURL string
				var capturedBody []byte
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					capturedURL = req.URL.String()
					body, errRead := io.ReadAll(req.Body)
					if errRead != nil {
						return nil, errRead
					}
					capturedBody = body
					if tc.wantAudioURL != "" {
						if errMsg := validateOpenAIResponsesInputAudio(body); errMsg != "" {
							return &http.Response{
								StatusCode: http.StatusBadRequest,
								Header:     http.Header{"Content-Type": {"application/json"}},
								Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":%q}}`, errMsg))),
								Request:    req,
							}, nil
						}
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(completedSSE)),
						Request:    req,
					}, nil
				}))

				exec := NewCodexExecutor(&config.Config{Payload: tc.rules})
				req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: chatWavPayload}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream}

				var execErr error
				if stream {
					res, errStream := exec.ExecuteStream(ctx, tc.auth, req, opts)
					execErr = errStream
					if errStream == nil {
						for chunk := range res.Chunks {
							if chunk.Err != nil && execErr == nil {
								execErr = chunk.Err
							}
						}
					}
				} else {
					_, execErr = exec.Execute(ctx, tc.auth, req, opts)
				}
				if execErr != nil {
					t.Fatalf("execution error: %v", execErr)
				}
				if capturedURL != tc.wantURL {
					t.Fatalf("request URL = %q, want %q", capturedURL, tc.wantURL)
				}
				assertBody(t, capturedBody, tc.wantAudioURL, tc.wantNestedData, tc.wantNestedFmt)
			})
		}

		t.Run("websocket-prepare/"+tc.name, func(t *testing.T) {
			wsExec := NewCodexWebsocketsExecutor(&config.Config{Payload: tc.rules})
			req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: chatWavPayload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true}

			prepared, errPrep := wsExec.prepareCodexWebsocketStream(context.Background(), tc.auth, req, opts)
			if errPrep != nil {
				t.Fatalf("prepareCodexWebsocketStream() error = %v", errPrep)
			}
			if prepared.wsURL != tc.wantWSURL {
				t.Fatalf("wsURL = %q, want %q", prepared.wsURL, tc.wantWSURL)
			}
			assertBody(t, prepared.clientBody, tc.wantAudioURL, tc.wantNestedData, tc.wantNestedFmt)
		})
	}
}

func TestCodexCompactOpenAIAPIInputAudioNormalizedToAudioURL_Issue9378(t *testing.T) {
	compactPayload := []byte(`{
		"model": "gpt-6.3-astra",
		"input": [{
			"role": "user",
			"content": [
				{"type": "input_audio", "input_audio": {"data": "UklGRg==", "format": "wav"}},
				{"type": "input_text", "text": "Transcribe."}
			]
		}]
	}`)

	tests := []struct {
		name         string
		auth         *cliproxyauth.Auth
		wantURL      string
		wantAudioURL string
	}{
		{
			name:         "api key api.openai.com compact normalizes to audio_url",
			auth:         codexAPIKeyTestAuth("https://api.openai.com/v1"),
			wantURL:      "https://api.openai.com/v1/responses/compact",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "api key regional us.api.openai.com compact normalizes to audio_url",
			auth:         codexAPIKeyTestAuth("https://us.api.openai.com/v1"),
			wantURL:      "https://us.api.openai.com/v1/responses/compact",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "siwc default api.openai.com compact normalizes to audio_url",
			auth:         codexSIWCTestAuth(""),
			wantURL:      "https://api.openai.com/v1/responses/compact",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:    "api key custom gateway compact preserves nested input_audio",
			auth:    codexAPIKeyTestAuth("https://proxy.example.com/v1"),
			wantURL: "https://proxy.example.com/v1/responses/compact",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var capturedURL string
			var capturedBody []byte
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				capturedURL = req.URL.String()
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				capturedBody = body
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"cmp_9378","object":"response.compaction","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)),
					Request:    req,
				}, nil
			}))

			exec := NewCodexExecutor(&config.Config{})
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Alt: "responses/compact"}
			if _, errExec := exec.Execute(ctx, tc.auth, cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: compactPayload}, opts); errExec != nil {
				t.Fatalf("compact Execute() error = %v", errExec)
			}
			if capturedURL != tc.wantURL {
				t.Fatalf("compact URL = %q, want %q", capturedURL, tc.wantURL)
			}
			part := ojson.GetBytes(capturedBody, "input.0.content.0")
			if tc.wantAudioURL != "" {
				if errMsg := validateOpenAIResponsesInputAudio(capturedBody); errMsg != "" {
					t.Fatalf("strict OpenAI Responses validator rejected compact payload: %s; raw=%s", errMsg, part.Raw)
				}
				if got := part.Get("audio_url").String(); got != tc.wantAudioURL {
					t.Fatalf("compact audio_url = %q, want %q; raw=%s", got, tc.wantAudioURL, part.Raw)
				}
				return
			}
			if part.Get("audio_url").Exists() {
				t.Fatalf("expected nested input_audio without audio_url in custom compact request, got %s", part.Raw)
			}
			if got := part.Get("input_audio.data").String(); got != "UklGRg==" {
				t.Fatalf("compact input_audio.data = %q, want UklGRg==; raw=%s", got, part.Raw)
			}
		})
	}
}

package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func codexAudioCaptureUpstream(t *testing.T, requireAudioURL bool) (*httptest.Server, <-chan []byte) {
	t.Helper()
	requests := make(chan []byte, 4)
	completed := `{"type":"response.completed","response":{"id":"resp_audio_1","object":"response","status":"completed","model":"gpt-6.3-astra","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
	validateAudio := func(body []byte) string {
		if !requireAudioURL {
			return ""
		}
		for i, item := range ojson.GetBytes(body, "input").Array() {
			for j, part := range item.Get("content").Array() {
				if part.Get("type").String() != "input_audio" {
					continue
				}
				if strings.TrimSpace(part.Get("audio_url").String()) == "" {
					return fmt.Sprintf("Missing required parameter: 'input[%d].content[%d].audio_url'.", i, j)
				}
			}
		}
		return ""
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			conn, errUpgrade := upgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Errorf("close websocket: %v", errClose)
				}
			}()
			_, body, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Errorf("read websocket request: %v", errRead)
				return
			}
			requests <- body
			if errMsg := validateAudio(body); errMsg != "" {
				errPayload := fmt.Sprintf(`{"type":"error","error":{"type":"invalid_request_error","message":%q}}`, errMsg)
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(errPayload)); errWrite != nil {
					t.Errorf("write websocket error: %v", errWrite)
				}
				return
			}
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(completed)); errWrite != nil {
				t.Errorf("write websocket response: %v", errWrite)
			}
			return
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read HTTP request: %v", errRead)
			return
		}
		requests <- body
		if errMsg := validateAudio(body); errMsg != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":%q}}`, errMsg))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+completed+"\n\n")
	}))
	t.Cleanup(server.Close)
	return server, requests
}

func TestCodexChatInputAudioNormalizedToAudioURL_Issue9030(t *testing.T) {
	chatWavPayload := `{
		"model": "gpt-6.3-astra",
		"stream": false,
		"max_tokens": 512,
		"messages": [{
			"role": "user",
			"content": [
				{"type": "text", "text": "Transcribe the phrase and number."},
				{"type": "input_audio", "input_audio": {"data": "UklGRg==", "format": "wav"}}
			]
		}]
	}`
	chatMixedPayload := `{
		"model": "gpt-6.3-astra",
		"stream": false,
		"max_tokens": 512,
		"messages": [{
			"role": "user",
			"content": [
				{"type": "text", "text": "Image 1:"},
				{"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0KGgo="}},
				{"type": "text", "text": "Image 2:"},
				{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}},
				{"type": "text", "text": "Audio:"},
				{"type": "input_audio", "input_audio": {"data": "UklGRg==", "format": "wav"}}
			]
		}]
	}`
	responsesAudioURLPayload := `{
		"model": "gpt-6.3-astra",
		"stream": false,
		"store": false,
		"max_output_tokens": 512,
		"input": [{
			"role": "user",
			"content": [
				{"type": "input_text", "text": "Transcribe the phrase and number."},
				{"type": "input_audio", "audio_url": "data:audio/wav;base64,UklGRg=="}
			]
		}]
	}`

	modelRule := []config.PayloadModelRule{{Name: "gpt-6.3-astra", Protocol: "codex"}}

	cases := []struct {
		name            string
		authBuilder     func(baseURL string) *cliproxyauth.Auth
		sourceFormat    sdktranslator.Format
		payload         string
		rules           config.PayloadConfig
		requireAudioURL bool
		audioPartIndex  int
		wantPartCount   int
		wantAudioURL    string
		wantNestedData  string
		wantNestedFmt   string
	}{
		{
			name:            "codex oauth chat wav becomes audio_url",
			authBuilder:     codexOAuthTestAuth,
			sourceFormat:    sdktranslator.FormatOpenAI,
			payload:         chatWavPayload,
			requireAudioURL: true,
			audioPartIndex:  1,
			wantPartCount:   2,
			wantAudioURL:    "data:audio/wav;base64,UklGRg==",
		},
		{
			name:            "codex oauth chat images and wav preserves part order",
			authBuilder:     codexOAuthTestAuth,
			sourceFormat:    sdktranslator.FormatOpenAI,
			payload:         chatMixedPayload,
			requireAudioURL: true,
			audioPartIndex:  5,
			wantPartCount:   6,
			wantAudioURL:    "data:audio/wav;base64,UklGRg==",
		},
		{
			name:            "codex oauth responses audio_url passes through unchanged",
			authBuilder:     codexOAuthTestAuth,
			sourceFormat:    sdktranslator.FormatOpenAIResponse,
			payload:         responsesAudioURLPayload,
			requireAudioURL: true,
			audioPartIndex:  1,
			wantPartCount:   2,
			wantAudioURL:    "data:audio/wav;base64,UklGRg==",
		},
		{
			name:            "codex api key custom upstream preserves nested input_audio",
			authBuilder:     codexAPIKeyTestAuth,
			sourceFormat:    sdktranslator.FormatOpenAI,
			payload:         chatWavPayload,
			requireAudioURL: false,
			audioPartIndex:  1,
			wantPartCount:   2,
			wantNestedData:  "UklGRg==",
			wantNestedFmt:   "wav",
		},
		{
			name:            "codex siwc custom upstream preserves nested input_audio",
			authBuilder:     codexSIWCTestAuth,
			sourceFormat:    sdktranslator.FormatOpenAI,
			payload:         chatWavPayload,
			requireAudioURL: false,
			audioPartIndex:  1,
			wantPartCount:   2,
			wantNestedData:  "UklGRg==",
			wantNestedFmt:   "wav",
		},
		{
			name:         "payload override remains final barrier after audio normalization",
			authBuilder:  codexOAuthTestAuth,
			sourceFormat: sdktranslator.FormatOpenAI,
			payload:      chatWavPayload,
			rules: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: modelRule,
					Params: map[string]any{"input.0.content.1.audio_url": "data:audio/mpeg;base64,SUQzBA=="},
				}},
			},
			requireAudioURL: true,
			audioPartIndex:  1,
			wantPartCount:   2,
			wantAudioURL:    "data:audio/mpeg;base64,SUQzBA==",
		},
		{
			name:         "payload default does not overwrite normalized caller audio_url",
			authBuilder:  codexOAuthTestAuth,
			sourceFormat: sdktranslator.FormatOpenAI,
			payload:      chatWavPayload,
			rules: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: modelRule,
					Params: map[string]any{"input.0.content.1.audio_url": "data:audio/mpeg;base64,SUQzBA=="},
				}},
			},
			requireAudioURL: true,
			audioPartIndex:  1,
			wantPartCount:   2,
			wantAudioURL:    "data:audio/wav;base64,UklGRg==",
		},
	}

	for _, tc := range cases {
		for _, useWebsocket := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/websocket=%t/stream=%t", tc.name, useWebsocket, stream), func(t *testing.T) {
					server, requests := codexAudioCaptureUpstream(t, tc.requireAudioURL)
					cfg := &config.Config{Payload: tc.rules}
					var exec cliproxyauth.ProviderExecutor = NewCodexExecutor(cfg)
					if useWebsocket {
						exec = NewCodexWebsocketsExecutor(cfg)
					}
					auth := tc.authBuilder(server.URL)
					req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(tc.payload)}
					opts := cliproxyexecutor.Options{SourceFormat: tc.sourceFormat, Stream: stream}

					var execErr error
					if stream {
						res, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
						execErr = errStream
						if errStream == nil {
							for chunk := range res.Chunks {
								if chunk.Err != nil && execErr == nil {
									execErr = chunk.Err
								}
							}
						}
					} else {
						_, execErr = exec.Execute(context.Background(), auth, req, opts)
					}
					if execErr != nil {
						t.Fatalf("execution error: %v", execErr)
					}

					select {
					case body := <-requests:
						parts := ojson.GetBytes(body, "input.0.content").Array()
						if len(parts) != tc.wantPartCount {
							t.Fatalf("content parts count = %d, want %d; raw=%s", len(parts), tc.wantPartCount, ojson.GetBytes(body, "input.0.content").Raw)
						}
						if tc.wantPartCount == 6 {
							if parts[1].Get("type").String() != "input_image" || parts[3].Get("type").String() != "input_image" {
								t.Fatalf("expected input_image parts at indices 1 and 3, got %s", ojson.GetBytes(body, "input.0.content").Raw)
							}
						}
						audioPart := parts[tc.audioPartIndex]
						if audioPart.Get("type").String() != "input_audio" {
							t.Fatalf("audio part type = %q, want input_audio; raw=%s", audioPart.Get("type").String(), audioPart.Raw)
						}
						if tc.wantAudioURL != "" {
							if got := audioPart.Get("audio_url").String(); got != tc.wantAudioURL {
								t.Fatalf("audio_url = %q, want %q; raw=%s", got, tc.wantAudioURL, audioPart.Raw)
							}
							if audioPart.Get("input_audio").Exists() || audioPart.Get("data").Exists() || audioPart.Get("format").Exists() {
								t.Fatalf("unexpected legacy audio fields in %s", audioPart.Raw)
							}
							return
						}
						if audioPart.Get("audio_url").Exists() {
							t.Fatalf("expected nested input_audio without audio_url, got %s", audioPart.Raw)
						}
						if got := audioPart.Get("input_audio.data").String(); got != tc.wantNestedData {
							t.Fatalf("input_audio.data = %q, want %q; raw=%s", got, tc.wantNestedData, audioPart.Raw)
						}
						if got := audioPart.Get("input_audio.format").String(); got != tc.wantNestedFmt {
							t.Fatalf("input_audio.format = %q, want %q; raw=%s", got, tc.wantNestedFmt, audioPart.Raw)
						}
					case <-time.After(10 * time.Second):
						t.Fatal("upstream received no request within 10s")
					}
				})
			}
		}
	}
}

func TestCodexCompactInputAudioNormalizedToAudioURL_Issue9030(t *testing.T) {
	requests := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read compact request: %v", errRead)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cmp_1","object":"response.compaction","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(server.Close)

	payload := []byte(`{
		"model": "gpt-6.3-astra",
		"input": [{
			"role": "user",
			"content": [
				{"type": "input_text", "text": "Transcribe."},
				{"type": "input_audio", "input_audio": {"data": "UklGRg==", "format": "wav"}}
			]
		}]
	}`)
	modelRule := []config.PayloadModelRule{{Name: "gpt-6.3-astra", Protocol: "openai-response"}}
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: modelRule,
				Params: map[string]any{"input.0.content.1.audio_url": "data:audio/mpeg;base64,SUQzBA=="},
			}},
		},
	}

	exec := NewCodexExecutor(&config.Config{})
	auth := codexOAuthTestAuth(server.URL)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Alt: "responses/compact"}

	if _, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: payload}, opts); errExec != nil {
		t.Fatalf("compact Execute() error = %v", errExec)
	}
	body := <-requests
	part := ojson.GetBytes(body, "input.0.content.1")
	if got := part.Get("audio_url").String(); got != "data:audio/wav;base64,UklGRg==" {
		t.Fatalf("compact audio_url = %q, want data:audio/wav;base64,UklGRg==; raw=%s", got, part.Raw)
	}
	if part.Get("input_audio").Exists() {
		t.Fatalf("expected nested input_audio removed in compact request, got %s", part.Raw)
	}

	execOverride := NewCodexExecutor(cfg)
	if _, errExec := execOverride.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: payload}, opts); errExec != nil {
		t.Fatalf("compact override Execute() error = %v", errExec)
	}
	overrideBody := <-requests
	overridePart := ojson.GetBytes(overrideBody, "input.0.content.1")
	if got := overridePart.Get("audio_url").String(); got != "data:audio/mpeg;base64,SUQzBA==" {
		t.Fatalf("compact overridden audio_url = %q, want data:audio/mpeg;base64,SUQzBA==; raw=%s", got, overridePart.Raw)
	}
}

func TestShouldNormalizeCodexInputAudioToDataURL_Issue9030(t *testing.T) {
	tests := []struct {
		name    string
		auth    *cliproxyauth.Auth
		baseURL string
		want    bool
	}{
		{
			name:    "chatgpt oauth default backend",
			auth:    codexOAuthTestAuth(""),
			baseURL: "https://chatgpt.com/backend-api/codex",
			want:    true,
		},
		{
			name:    "chatgpt oauth custom proxy",
			auth:    codexOAuthTestAuth("https://proxy.example.com"),
			baseURL: "https://proxy.example.com",
			want:    true,
		},
		{
			name:    "api key targeting chatgpt codex backend",
			auth:    codexAPIKeyTestAuth("https://chatgpt.com/backend-api/codex"),
			baseURL: "https://chatgpt.com/backend-api/codex",
			want:    true,
		},
		{
			name:    "api key targeting openai responses endpoint",
			auth:    codexAPIKeyTestAuth("https://api.openai.com/v1"),
			baseURL: "https://api.openai.com/v1",
			want:    true,
		},
		{
			name:    "siwc targeting openai responses endpoint",
			auth:    codexSIWCTestAuth("https://api.openai.com/v1"),
			baseURL: "https://api.openai.com/v1",
			want:    true,
		},
		{
			name:    "api key targeting regional openai endpoint",
			auth:    codexAPIKeyTestAuth("https://eu.api.openai.com/v1"),
			baseURL: "https://eu.api.openai.com/v1",
			want:    true,
		},
		{
			name:    "api key targeting custom endpoint",
			auth:    codexAPIKeyTestAuth("https://relay.example.com/v1"),
			baseURL: "https://relay.example.com/v1",
			want:    false,
		},
		{
			name:    "api key targeting lookalike host",
			auth:    codexAPIKeyTestAuth("https://notapi.openai.com.example.com/v1"),
			baseURL: "https://notapi.openai.com.example.com/v1",
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldNormalizeCodexInputAudioToDataURL(context.Background(), tc.auth, tc.baseURL, nil); got != tc.want {
				t.Fatalf("shouldNormalizeCodexInputAudioToDataURL() = %v, want %v", got, tc.want)
			}
		})
	}
}

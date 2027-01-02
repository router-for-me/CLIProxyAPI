package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const transcriptionPath = "/v1/audio/transcriptions"

func transcriptionRequest(t *testing.T, fields url.Values, filename, data string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for key, values := range fields {
		for _, value := range values {
			if err := writer.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	if filename != "" {
		part, err := writer.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, errWrite := io.WriteString(part, data); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, transcriptionPath, &buf)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	r.Header.Set("Authorization", "Bearer test-key")
	return r
}

func TestAudioTranscriptionValidation(t *testing.T) {
	s := newTestServer(t)
	for _, tc := range []struct {
		name, filename, data string
		fields               url.Values
		status               int
	}{
		{"missing model", "test.wav", "audio", nil, 400},
		{"missing file", "", "", url.Values{"model": {"asr"}}, 400},
		{"empty", "test.mp3", "", url.Values{"model": {"asr"}}, 400},
		{"unknown file", "test.txt", "hello", url.Values{"model": {"asr"}}, 400},
		{"invalid response format", "test.mp3", "audio", url.Values{"model": {"asr"}, "response_format": {"xml"}}, 400},
		{"invalid temperature", "test.mp3", "audio", url.Values{"model": {"asr"}, "temperature": {"NaN"}}, 400},
		{"invalid timestamps", "test.mp3", "audio", url.Values{"model": {"asr"}, "timestamp_granularities[]": {"phrase"}}, 400},
		{"malformed", "", "", nil, 400},
		{"body too big", "", "", nil, 413},
		{"file too big", "test.wav", strings.Repeat("x", 25<<20+1), url.Values{"model": {"asr"}}, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := transcriptionRequest(t, tc.fields, tc.filename, tc.data)
			switch tc.name {
			case "malformed":
				r.Body = io.NopCloser(strings.NewReader("not multipart"))
			case "body too big":
				r.ContentLength = 26<<20 + 1
			}
			w := httptest.NewRecorder()
			s.engine.ServeHTTP(w, r)
			if w.Code != tc.status || ojson.Get(w.Body.String(), "error.type").String() != "invalid_request_error" {
				t.Fatalf("got %d %s", w.Code, w.Body)
			}
		})
	}
}

func registerTranscriptionProvider(t *testing.T, s *Server, provider auth.ProviderExecutor, model, endpoint, key string) {
	t.Helper()
	m := s.handlers.AuthManager
	m.RegisterExecutor(provider)
	credential := &auth.Auth{
		ID: t.Name() + "-" + key, Provider: provider.Identifier(), Status: auth.StatusActive,
		Attributes: map[string]string{
			"api_key": key, "base_url": endpoint, "header:X-Project": "voice",
		},
	}
	if provider.Identifier() == "openai-compatible-mimo" {
		credential.Attributes["provider_key"] = provider.Identifier()
		credential.Attributes["compat_name"] = "mimo"
	}
	if _, err := m.Register(t.Context(), credential); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
	m.RefreshSchedulerEntry(credential.ID)
}

func checkTranscriptionChat(t *testing.T, body []byte, model string, temperature float64) {
	t.Helper()
	root := ojson.ParseBytes(body)
	parts := root.Get("messages.0.content")
	text := parts.Get("0.text").String()
	if root.Get("model").String() != model || root.Get("response_format").Exists() || root.Get("temperature").Float() != temperature ||
		root.Get("messages.0.role").String() != "user" || !strings.Contains(text, "Language: fr") || !strings.Contains(text, "Context: Élodie") ||
		parts.Get("1.type").String() != "input_audio" || parts.Get("1.input_audio.format").String() != "wav" ||
		parts.Get("1.input_audio.data").String() != base64.StdEncoding.EncodeToString([]byte("audio")) {
		t.Errorf("unexpected chat payload: %s", body)
	}
}

func TestAudioTranscriptionCompatibleProvider(t *testing.T) {
	const model = "mimo-v2.5-asr"
	const chatResponse = `{"choices":[{"message":{"role":"assistant","content":"bonjour"}}]}`
	for _, tc := range []struct {
		name, format       string
		nativeStatus       int
		nativeBody         string
		wantStatus         int
		wantType, wantBody string
		chat, override     bool
	}{
		{"default", "", 200, `{"text":"bonjour","usage":{"total_tokens":6}}`, 200, "application/json", `{"text":"bonjour","usage":{"total_tokens":6}}`, false, false},
		{"text", "text", 200, "bonjour\n", 200, "text/plain; charset=utf-8", "bonjour\n", false, false},
		{"text literal choices json", "text", 200, `{"choices":[]}`, 200, "text/plain; charset=utf-8", `{"choices":[]}`, false, false},
		{"verbose", "verbose_json", 200, `{"text":"bonjour","segments":[]}`, 200, "application/json", `{"text":"bonjour","segments":[]}`, false, false},
		{"captions", "srt", 200, "1\n00:00:00,000 --> 00:00:01,000\nbonjour", 200, "application/x-subrip", "1\n00:00:00,000 --> 00:00:01,000\nbonjour", false, false},
		{"vtt", "vtt", 200, "WEBVTT\n", 200, "text/vtt; charset=utf-8", "WEBVTT\n", false, false},
		{"native payload rules", "json", 200, "bonjour", 200, "text/plain; charset=utf-8", "bonjour", false, true},
		{"404 fallback", "json", 404, "missing", 200, "application/json", `{"text":"bonjour"}`, true, false},
		{"404 payload rules", "text", 404, "missing", 200, "text/plain; charset=utf-8", "bonjour", true, true},
		{"405 fallback", "text", 405, "missing", 200, "text/plain; charset=utf-8", "bonjour", true, false},
		{"501 payload rules", "text", 501, "missing", 200, "text/plain; charset=utf-8", "bonjour", true, true},
		{"native only", "vtt", 404, "missing", 400, "", "without timestamps", false, false},
		{"no fallback on bad request", "json", 400, "bad audio", 400, "", "bad audio", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var nativeCalls, chatCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer upstream-key" || r.Header.Get("X-Project") != "voice" {
					t.Errorf("unexpected request headers or method: %s %v", r.Method, r.Header)
				}
				wantModel, wantFormat, temperature := model, tc.format, "0.3"
				if tc.override {
					wantModel, wantFormat, temperature = "configured", "text", "0.7"
				}
				switch r.URL.Path {
				case transcriptionPath:
					nativeCalls.Add(1)
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					values := url.Values(r.MultipartForm.Value)
					if values.Get("model") != wantModel || values.Get("language") != "fr" || values.Get("prompt") != "Élodie" ||
						values.Get("response_format") != wantFormat || values.Get("temperature") != temperature {
						t.Errorf("unexpected fields: %v", values)
					}
					if tc.format == "verbose_json" && !slices.Equal(values["timestamp_granularities[]"], []string{"word", "segment"}) {
						t.Errorf("granularities: %v", values)
					}
					f, header, err := r.FormFile("file")
					if err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					data, errRead := io.ReadAll(f)
					if errClose := f.Close(); errClose != nil {
						t.Error(errClose)
					}
					if errRead != nil || string(data) != "audio" || header.Filename != "clip.WAV" {
						t.Errorf("invalid upload: %s %v", data, errRead)
					}
					w.WriteHeader(tc.nativeStatus)
					_, _ = io.WriteString(w, tc.nativeBody)
				case "/v1/chat/completions":
					chatCalls.Add(1)
					if r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("wrong chat content type")
					}
					data, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						t.Error(errRead)
					}
					temp := 0.3
					if tc.override {
						temp = 0.7
					}
					checkTranscriptionChat(t, data, wantModel, temp)
					_, _ = io.WriteString(w, chatResponse)
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer upstream.Close()
			s := newTestServer(t)
			cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{Name: "mimo", Models: []config.OpenAICompatibilityModel{{Name: model, Alias: "voice-alias"}}}}}
			if tc.override {
				cfg.Payload.Override = []config.PayloadRule{
					{Models: []config.PayloadModelRule{{Name: model, Protocol: "openai", FromProtocol: "openai-transcription"}}, Params: map[string]any{"temperature": 0.7, "model": "configured"}},
				}
				if !tc.chat {
					cfg.Payload.Override = append(cfg.Payload.Override, config.PayloadRule{
						Models: []config.PayloadModelRule{{Name: model, FromProtocol: "openai-transcription"}},
						Params: map[string]any{"response_format": "text"},
					})
				}
			}
			s.handlers.AuthManager.SetConfig(cfg)
			registerTranscriptionProvider(t, s, executor.NewOpenAICompatExecutor("openai-compatible-mimo", cfg), "voice-alias", upstream.URL+"/v1", "upstream-key")
			fields := url.Values{"model": {"voice-alias"}, "language": {"fr"}, "prompt": {"Élodie"}, "temperature": {"0.3"}}
			if tc.format != "" {
				fields.Set("response_format", tc.format)
			}
			if tc.format == "verbose_json" {
				fields["timestamp_granularities[]"] = []string{"word", "segment"}
			}
			w := httptest.NewRecorder()
			s.engine.ServeHTTP(w, transcriptionRequest(t, fields, "clip.WAV", "audio"))
			if w.Code != tc.wantStatus || (w.Code == 200 && (w.Body.String() != tc.wantBody || w.Header().Get("Content-Type") != tc.wantType)) || (w.Code != 200 && !strings.Contains(w.Body.String(), tc.wantBody)) {
				t.Errorf("got %d %s %s", w.Code, w.Header().Get("Content-Type"), w.Body)
			}
			if nativeCalls.Load() != 1 || chatCalls.Load() > 1 || (chatCalls.Load() == 1) != tc.chat {
				t.Errorf("native=%d chat=%d", nativeCalls.Load(), chatCalls.Load())
			}
		})
	}
}

func TestAudioTranscriptionRejectsIncompleteChatFinishReasons(t *testing.T) {
	for _, tc := range []struct {
		name         string
		finishReason string
		wantMessage  string
	}{
		{"length", "length", "truncated"},
		{"content_filter", "content_filter", "content filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case transcriptionPath:
					w.WriteHeader(http.StatusNotFound)
				case "/v1/chat/completions":
					_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"`+tc.finishReason+`","message":{"content":"partial speech"}}]}`)
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
				}
			}))
			defer upstream.Close()
			s := newTestServer(t)
			provider := executor.NewOpenAICompatExecutor("openai-compatible-mimo", &config.Config{})
			registerTranscriptionProvider(
				t,
				s,
				provider,
				"limited-asr",
				upstream.URL+"/v1",
				"upstream-key",
			)
			for _, format := range []string{"json", "text"} {
				t.Run(format, func(t *testing.T) {
					fields := url.Values{"model": {"limited-asr"}, "response_format": {format}}
					w := httptest.NewRecorder()
					req := transcriptionRequest(
						t,
						fields,
						"clip.wav",
						"audio",
					)
					s.engine.ServeHTTP(w, req)
					body := ojson.ParseBytes(w.Body.Bytes())
					if w.Code != http.StatusBadGateway || body.Get("error.type").String() != "server_error" ||
						!strings.Contains(body.Get("error.message").String(), tc.wantMessage) ||
						strings.Contains(w.Body.String(), "partial speech") {
						t.Fatalf("got %d %s", w.Code, w.Body)
					}
				})
			}
		})
	}
}

func TestAudioTranscriptionGeminiInteractions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		filename string
		wantCode int
		wantMIME string
	}{
		{"wav", "clip.wav", http.StatusOK, "audio/wav"},
		{"mp3", "clip.mp3", http.StatusOK, "audio/mpeg"},
		{"flac", "clip.flac", http.StatusOK, "audio/flac"},
		{"webm rejected", "clip.webm", http.StatusBadRequest, ""},
		{"ogg rejected", "clip.ogg", http.StatusBadRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				audio := ojson.GetBytesNoCopy(data, "input.0.content.1")
				if r.URL.Path != "/v1beta/interactions" || audio.Get("type").String() != "audio" ||
					audio.Get("mime_type").String() != tc.wantMIME ||
					audio.Get("data").String() != base64.StdEncoding.EncodeToString([]byte("audio")) {
					t.Errorf("unexpected Interactions request: %s %s", r.URL.Path, data)
				}
				_, _ = io.WriteString(w, `{"id":"i1","status":"completed","steps":[
					{"type":"model_output","content":[{"type":"text","text":"bonjour"}]}
				]}`)
			}))
			defer upstream.Close()
			s := newTestServer(t)
			provider := executor.NewGeminiInteractionsExecutor(&config.Config{})
			registerTranscriptionProvider(
				t,
				s,
				provider,
				"interactions-asr",
				upstream.URL,
				"upstream-key",
			)
			w := httptest.NewRecorder()
			req := transcriptionRequest(
				t,
				url.Values{"model": {"interactions-asr"}},
				tc.filename,
				"audio",
			)
			s.engine.ServeHTTP(w, req)
			if w.Code != tc.wantCode {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body, tc.wantCode)
			}
			if tc.wantCode == http.StatusOK {
				if w.Body.String() != `{"text":"bonjour"}` || calls.Load() != 1 {
					t.Fatalf("got %d %s (calls=%d)", w.Code, w.Body, calls.Load())
				}
			} else if calls.Load() != 0 {
				t.Fatalf("expected 0 upstream calls for rejected format, got %d", calls.Load())
			}
		})
	}
}

func TestAudioTranscriptionRejectsClaudeRoute(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hallucinated"}]}`)
	}))
	defer upstream.Close()
	s := newTestServer(t)
	provider := executor.NewClaudeExecutor(&config.Config{})
	registerTranscriptionProvider(t, s, provider, "claude-asr", upstream.URL, "upstream-key")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, transcriptionRequest(t, url.Values{"model": {"claude-asr"}}, "clip.wav", "audio"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d %s, want 400", w.Code, w.Body)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for claude route, got %d", calls.Load())
	}
}

func TestAudioTranscriptionGeminiFromProtocolPayloadRules(t *testing.T) {
	var gotTemp float64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotTemp = ojson.GetBytesNoCopy(data, "generationConfig.temperature").Float()
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"bonjour"}]},"finishReason":"STOP"}]}`)
	}))
	defer upstream.Close()
	s := newTestServer(t)
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "chat-asr", Protocol: "gemini", FromProtocol: "openai-transcription"}},
					Params: map[string]any{"generationConfig.temperature": 0.9},
				},
			},
		},
	}
	s.handlers.AuthManager.SetConfig(cfg)
	registerTranscriptionProvider(t, s, executor.NewGeminiExecutor(cfg), "chat-asr", upstream.URL, "upstream-key")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, transcriptionRequest(t, url.Values{"model": {"chat-asr"}, "temperature": {"0.2"}}, "clip.wav", "audio"))
	if w.Code != http.StatusOK || w.Body.String() != `{"text":"bonjour"}` {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	if gotTemp != 0.9 {
		t.Fatalf("generationConfig.temperature = %v, want 0.9", gotTemp)
	}
}

func TestAudioTranscriptionGemini(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		parts := ojson.GetBytesNoCopy(data, "contents.0.parts")
		if r.URL.Path != "/v1beta/models/chat-asr:generateContent" || !strings.Contains(parts.Get("0.text").String(), "Élodie") ||
			parts.Get("1.inlineData.data").String() != base64.StdEncoding.EncodeToString([]byte("audio")) ||
			parts.Get("1.inlineData.mime_type").String() != "audio/wav" {
			t.Errorf("unexpected Gemini request: %s %s", r.URL.Path, data)
		}
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"bonjour"}]},"finishReason":"STOP"}]}`)
	}))
	defer upstream.Close()
	s := newTestServer(t)
	registerTranscriptionProvider(t, s, executor.NewGeminiExecutor(&config.Config{}), "chat-asr", upstream.URL, "upstream-key")
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"json", 200, `{"text":"bonjour"}`}, {"text", 200, "bonjour"}, {"verbose_json", 400, "without timestamps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := url.Values{"model": {"chat-asr"}, "response_format": {tc.name}, "language": {"fr"}, "prompt": {"Élodie"}, "temperature": {"0.3"}}
			w := httptest.NewRecorder()
			s.engine.ServeHTTP(w, transcriptionRequest(t, fields, "clip.wav", "audio"))
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) {
				t.Errorf("got %d %s", w.Code, w.Body)
			}
		})
	}
	if calls.Load() != 2 {
		t.Errorf("got %d Gemini calls", calls.Load())
	}
}

func TestAudioTranscriptionCredentialFailover(t *testing.T) {
	keys := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != transcriptionPath || r.FormValue("model") != "voice" || len(r.MultipartForm.File["file"]) != 1 {
			t.Errorf("invalid retry: %s %v", r.URL.Path, r.MultipartForm)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case keys <- r.Header.Get("Authorization"):
		default:
			t.Error("unexpected third request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(keys) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	}))
	defer upstream.Close()
	s := newTestServer(t)
	provider := executor.NewOpenAICompatExecutor("openai-compatible-mimo", &config.Config{})
	for _, key := range []string{"key-a", "key-b"} {
		registerTranscriptionProvider(t, s, provider, "voice", upstream.URL+"/v1", key)
	}
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, transcriptionRequest(t, url.Values{"model": {"voice"}}, "clip", "RIFF1234WAVEfmt "))
	if w.Code != http.StatusOK || w.Body.String() != `{"text":"ok"}` || len(keys) != 2 || <-keys == <-keys {
		t.Fatalf("expected a retry with a different credential, got %d %s", w.Code, w.Body)
	}
}

func TestAudioTranscriptionSkipsIncompatibleRouteToGemini(t *testing.T) {
	for _, tc := range []struct {
		name         string
		incompatExec func() auth.ProviderExecutor
		filename     string
		wantMIME     string
	}{
		{
			name:         "interactions and gemini with webm",
			incompatExec: func() auth.ProviderExecutor { return executor.NewGeminiInteractionsExecutor(&config.Config{}) },
			filename:     "clip.webm",
			wantMIME:     "audio/webm",
		},
		{
			name:         "claude and gemini with wav",
			incompatExec: func() auth.ProviderExecutor { return executor.NewClaudeExecutor(&config.Config{}) },
			filename:     "clip.wav",
			wantMIME:     "audio/wav",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var incompatCalls, geminiCalls atomic.Int32
			incompatUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				incompatCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer incompatUpstream.Close()

			geminiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				geminiCalls.Add(1)
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				part := ojson.GetBytesNoCopy(data, "contents.0.parts.1.inlineData")
				if part.Get("mime_type").String() != tc.wantMIME ||
					part.Get("data").String() != base64.StdEncoding.EncodeToString([]byte("audio")) {
					t.Errorf("unexpected Gemini request: %s", data)
				}
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"bonjour"}]},"finishReason":"STOP"}]}`)
			}))
			defer geminiUpstream.Close()

			s := newTestServer(t)
			registerTranscriptionProvider(t, s, tc.incompatExec(), "dual-asr", incompatUpstream.URL, "incompat-key")
			registerTranscriptionProvider(t, s, executor.NewGeminiExecutor(&config.Config{}), "dual-asr", geminiUpstream.URL, "gemini-key")

			w := httptest.NewRecorder()
			s.engine.ServeHTTP(w, transcriptionRequest(t, url.Values{"model": {"dual-asr"}}, tc.filename, "audio"))
			if w.Code != http.StatusOK || w.Body.String() != `{"text":"bonjour"}` {
				t.Fatalf("got %d %s, want 200 bonjour", w.Code, w.Body)
			}
			if incompatCalls.Load() != 0 {
				t.Fatalf("incompatible upstream calls = %d, want 0", incompatCalls.Load())
			}
			if geminiCalls.Load() != 1 {
				t.Fatalf("gemini upstream calls = %d, want 1", geminiCalls.Load())
			}
		})
	}
}

func TestAudioTranscriptionNativeOnlyFailover(t *testing.T) {
	for _, probeStatus := range []int{http.StatusNotFound, http.StatusNotImplemented} {
		t.Run(http.StatusText(probeStatus), func(t *testing.T) {
			var badCalls, goodCalls, chatCalls atomic.Int32
			badUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == transcriptionPath {
					badCalls.Add(1)
					w.WriteHeader(probeStatus)
					return
				}
				chatCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer badUpstream.Close()

			goodUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == transcriptionPath {
					goodCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"text":"native-ok","segments":[]}`)
					return
				}
				chatCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer goodUpstream.Close()

			s := newTestServer(t)
			cfg := &config.Config{}
			provider := executor.NewOpenAICompatExecutor("openai-compatible-mimo", cfg)
			registerTranscriptionProvider(t, s, provider, "native-failover-asr", badUpstream.URL+"/v1", "bad-key")
			registerTranscriptionProvider(t, s, provider, "native-failover-asr", goodUpstream.URL+"/v1", "good-key")

			fields := url.Values{"model": {"native-failover-asr"}, "response_format": {"verbose_json"}}
			w := httptest.NewRecorder()
			s.engine.ServeHTTP(w, transcriptionRequest(t, fields, "clip.wav", "audio"))
			if w.Code != http.StatusOK || w.Body.String() != `{"text":"native-ok","segments":[]}` {
				t.Fatalf("got %d %s, want 200 native-ok", w.Code, w.Body)
			}
			if goodCalls.Load() != 1 || chatCalls.Load() != 0 {
				t.Fatalf("bad=%d good=%d chat=%d", badCalls.Load(), goodCalls.Load(), chatCalls.Load())
			}
		})
	}
}

func TestAudioTranscriptionAliasPoolNativeOnlyFailover(t *testing.T) {
	var seenModels []string
	var chatCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != transcriptionPath {
			chatCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		model := r.FormValue("model")
		seenModels = append(seenModels, model)
		if model == "asr-no-native" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"pool-ok","segments":[]}`)
	}))
	defer upstream.Close()

	s := newTestServer(t)
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name: "mimo",
				Models: []config.OpenAICompatibilityModel{
					{Name: "asr-no-native", Alias: "voice-pool"},
					{Name: "asr-native", Alias: "voice-pool"},
				},
			},
		},
	}
	s.handlers.AuthManager.SetConfig(cfg)
	registerTranscriptionProvider(t, s, executor.NewOpenAICompatExecutor("openai-compatible-mimo", cfg), "voice-pool", upstream.URL+"/v1", "pool-key")

	fields := url.Values{"model": {"voice-pool"}, "response_format": {"verbose_json"}}
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, transcriptionRequest(t, fields, "clip.wav", "audio"))
	if w.Code != http.StatusOK || w.Body.String() != `{"text":"pool-ok","segments":[]}` {
		t.Fatalf("got %d %s, want 200 pool-ok", w.Code, w.Body)
	}
	if !slices.Equal(seenModels, []string{"asr-no-native", "asr-native"}) || chatCalls.Load() != 0 {
		t.Fatalf("seenModels=%v chatCalls=%d", seenModels, chatCalls.Load())
	}
}

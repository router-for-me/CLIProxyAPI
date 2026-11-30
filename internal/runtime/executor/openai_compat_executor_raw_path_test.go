package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type rawPathCapture struct {
	path        string
	rawQuery    string
	auth        string
	contentType string
	body        []byte
	hits        int
}

func newRawPathServer(t *testing.T, status *int, respond *string) (*httptest.Server, *rawPathCapture) {
	t.Helper()
	capture := &rawPathCapture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture.hits++
		capture.path = r.URL.Path
		capture.rawQuery = r.URL.RawQuery
		capture.auth = r.Header.Get("Authorization")
		capture.contentType = r.Header.Get("Content-Type")
		capture.body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(*status)
		_, _ = w.Write([]byte(*respond))
	}))
	t.Cleanup(server.Close)
	return server, capture
}

func newRawPathExecutor(serverURL string) (*OpenAICompatExecutor, *cliproxyauth.Auth) {
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name: "test-compat",
			Models: []config.OpenAICompatibilityModel{
				{Name: "upstream-model", Alias: "client-alias", UseMaxCompletionTokens: true},
			},
		}},
	}
	exec := NewOpenAICompatExecutor("openai-compatibility", cfg)
	auth := &cliproxyauth.Auth{
		Provider: "openai-compatibility",
		Attributes: map[string]string{
			"base_url":     serverURL + "/v1",
			"api_key":      "test-key",
			"compat_name":  "test-compat",
			"provider_key": "test-compat",
		},
	}
	return exec, auth
}

func rawPathOpts(path string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Metadata:     map[string]any{cliproxyexecutor.RequestPathMetadataKey: path},
	}
}

func TestOpenAICompatRawPath_Passthrough(t *testing.T) {
	status := http.StatusOK
	respond := ""
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	cases := []struct {
		name     string
		path     string
		wantPath string
		payload  string
		respond  string
	}{
		{
			name:     "embeddings",
			path:     "/v1/embeddings",
			wantPath: "/v1/embeddings",
			payload:  `{"model":"upstream-model",  "input":["hello"],"encoding_format":"float"}`,
			respond:  `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`,
		},
		{
			name:     "rerank",
			path:     "/v1/rerank",
			wantPath: "/v1/rerank",
			payload:  `{"model":"upstream-model","query":"q","documents":["a","b"],"top_n":2,"max_tokens":100}`,
			respond:  `{"id":"r1","results":[{"index":1,"relevance_score":0.9}]}`,
		},
		{
			name:     "audio transcriptions",
			path:     "/v1/audio/transcriptions",
			wantPath: "/v1/audio/transcriptions",
			payload:  `{"model":"upstream-model","file":"abc","language":"en"}`,
			respond:  `{"text":"hello world"}`,
		},
		{
			name:     "arbitrary plugin path",
			path:     "/v1/acme/thing",
			wantPath: "/v1/acme/thing",
			payload:  `{"x":1}`,
			respond:  `{"ok":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			*capture = rawPathCapture{}
			respond = tc.respond
			resp, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "upstream-model",
				Payload: []byte(tc.payload),
			}, rawPathOpts(tc.path))
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if capture.path != tc.wantPath {
				t.Fatalf("upstream path = %q, want %q", capture.path, tc.wantPath)
			}
			if capture.auth != "Bearer test-key" {
				t.Fatalf("Authorization = %q", capture.auth)
			}
			if capture.contentType != "application/json" {
				t.Fatalf("Content-Type = %q", capture.contentType)
			}
			if !bytes.Equal(capture.body, []byte(tc.payload)) {
				t.Fatalf("body = %s, want byte-identical %s", capture.body, tc.payload)
			}
			for _, key := range []string{"reasoning_effort", "thinking", "max_completion_tokens", "prompt_cache_key", "stream_options"} {
				if ojson.GetBytes(capture.body, key).Exists() {
					t.Fatalf("unexpected %q in body: %s", key, capture.body)
				}
			}
			if string(resp.Payload) != tc.respond {
				t.Fatalf("response = %s, want verbatim %s", resp.Payload, tc.respond)
			}
		})
	}
}

func TestOpenAICompatRawPath_ResolvesModelAlias(t *testing.T) {
	status := http.StatusOK
	respond := `{"ok":true}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	cases := []struct {
		name    string
		model   string
		payload string
		want    string
	}{
		{
			name:    "alias rewritten, rest untouched",
			model:   "upstream/real-x",
			payload: `{"model":"alias-x","input":"hi"}`,
			want:    `{"model":"upstream/real-x","input":"hi"}`,
		},
		{
			name:    "only top-level model rewritten, formatting preserved",
			model:   "upstream/real-x",
			payload: `{ "input": {"model":"nested"},  "model": "alias-x", "n": 1.50 }`,
			want:    `{ "input": {"model":"nested"},  "model": "upstream/real-x", "n": 1.50 }`,
		},
		{
			name:    "thinking suffix stripped from resolved model",
			model:   "upstream/real-x(high)",
			payload: `{"model":"alias-x","input":"hi"}`,
			want:    `{"model":"upstream/real-x","input":"hi"}`,
		},
		{
			name:    "already resolved is byte-identical",
			model:   "upstream/real-x",
			payload: `{"model": "upstream/real-x",  "input":"hi"}`,
			want:    `{"model": "upstream/real-x",  "input":"hi"}`,
		},
		{
			name:    "no model field is byte-identical",
			model:   "upstream/real-x",
			payload: `{"input": "hi",  "n":1}`,
			want:    `{"input": "hi",  "n":1}`,
		},
		{
			name:    "non-string model is byte-identical",
			model:   "upstream/real-x",
			payload: `{"model":123,"input":"hi"}`,
			want:    `{"model":123,"input":"hi"}`,
		},
		{
			name:    "non-JSON body is byte-identical",
			model:   "upstream/real-x",
			payload: "\x00\x01binary \"model\":\"alias-x\" data",
			want:    "\x00\x01binary \"model\":\"alias-x\" data",
		},
		{
			name:    "JSON array body is byte-identical",
			model:   "upstream/real-x",
			payload: `[{"model":"alias-x"}]`,
			want:    `[{"model":"alias-x"}]`,
		},
		{
			name:    "empty body is byte-identical",
			model:   "upstream/real-x",
			payload: ``,
			want:    ``,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			*capture = rawPathCapture{}
			if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   tc.model,
				Payload: []byte(tc.payload),
			}, rawPathOpts("/v1/embeddings")); err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if capture.path != "/v1/embeddings" {
				t.Fatalf("upstream path = %q", capture.path)
			}
			if string(capture.body) != tc.want {
				t.Fatalf("body = %q, want %q", capture.body, tc.want)
			}
		})
	}
}

func TestOpenAICompatRawPath_ForwardsQueryAndContentType(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	opts := rawPathOpts("/v1/audio/transcriptions")
	opts.Query = url.Values{"foo": {"bar"}}
	opts.Headers = http.Header{"Content-Type": {"multipart/form-data; boundary=xyz"}}
	payload := []byte("--xyz\r\nraw\r\n--xyz--\r\n")
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "m", Payload: payload}, opts); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if capture.rawQuery != "foo=bar" {
		t.Fatalf("query = %q", capture.rawQuery)
	}
	if capture.contentType != "multipart/form-data; boundary=xyz" {
		t.Fatalf("Content-Type = %q", capture.contentType)
	}
	if !bytes.Equal(capture.body, payload) {
		t.Fatalf("body changed: %q", capture.body)
	}
}

func TestOpenAICompatRawPath_NativeChatStillTranslated(t *testing.T) {
	status := http.StatusOK
	respond := `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"client-alias","messages":[{"role":"user","content":"hi"}],"max_tokens":50}`),
	}, rawPathOpts("/v1/chat/completions"))
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if capture.path != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want /v1/chat/completions", capture.path)
	}
	if got := ojson.GetBytes(capture.body, "model").String(); got != "upstream-model" {
		t.Fatalf("model = %q, want upstream-model; body=%s", got, capture.body)
	}
	if got := ojson.GetBytes(capture.body, "max_completion_tokens").Int(); got != 50 {
		t.Fatalf("max_completion_tokens = %d, want 50 (normal chat rewrite); body=%s", got, capture.body)
	}
	if ojson.GetBytes(capture.body, "max_tokens").Exists() {
		t.Fatalf("max_tokens should have been rewritten: %s", capture.body)
	}
}

func TestOpenAICompatRawPath_Upstream429PreservesStatusAndBody(t *testing.T) {
	status := http.StatusTooManyRequests
	respond := `{"error":{"message":"slow down","type":"rate_limit_error"}}`
	server, _ := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"client-alias","query":"q","documents":["a"]}`),
	}, rawPathOpts("/v1/rerank"))
	if err == nil {
		t.Fatal("expected error")
	}
	var se interface{ StatusCode() int }
	if !errors.As(err, &se) || se.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("err = %v, want status 429", err)
	}
	if err.Error() != respond {
		t.Fatalf("err.Error() = %q, want raw body %q", err.Error(), respond)
	}
}

func TestOpenAICompatRawPath_MissingBaseURL(t *testing.T) {
	exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
	_, err := exec.Execute(context.Background(), &cliproxyauth.Auth{Provider: "openai-compatibility"}, cliproxyexecutor.Request{
		Model:   "m",
		Payload: []byte(`{}`),
	}, rawPathOpts("/v1/embeddings"))
	var se interface{ StatusCode() int }
	if !errors.As(err, &se) || se.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("err = %v, want 401", err)
	}
}

func TestOpenAICompatRawPath_ExecuteStreamRejected(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	opts := rawPathOpts("/v1/embeddings")
	opts.Stream = true
	_, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"input":"x"}`),
	}, opts)
	var se interface{ StatusCode() int }
	if !errors.As(err, &se) || se.StatusCode() != http.StatusBadRequest {
		t.Fatalf("err = %v, want status 400", err)
	}
	if capture.hits != 0 {
		t.Fatalf("upstream was contacted %d times", capture.hits)
	}
}

func TestOpenAICompatRawPath_ExecuteStreamWithStreamTrueNeverHitsChat(t *testing.T) {
	status := http.StatusOK
	respond := `data: {}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	opts := rawPathOpts("/v1/audio/transcriptions")
	opts.Stream = true
	result, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"client-alias","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}, opts)
	var se interface{ StatusCode() int }
	if !errors.As(err, &se) || se.StatusCode() != http.StatusBadRequest {
		t.Fatalf("err = %v, want status 400", err)
	}
	if result != nil {
		t.Fatalf("result = %v, want nil", result)
	}
	if capture.hits != 0 || capture.path == "/v1/chat/completions" {
		t.Fatalf("upstream contacted: hits=%d path=%q", capture.hits, capture.path)
	}
}

func TestOpenAICompatRawPath_UnsafeEndpointNeverSendsCredentials(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	for _, path := range []string{"/v1@evil.com/x", "/v1foo", "/v1//x", "/v1/%2f..%2f", "/v1/a/../b"} {
		*capture = rawPathCapture{}
		_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "upstream-model",
			Payload: []byte(`{"model":"client-alias","messages":[{"role":"user","content":"hi"}]}`),
		}, rawPathOpts(path))
		_ = err
		if capture.auth != "" && capture.path != "/v1/chat/completions" {
			t.Fatalf("path %q reached upstream path %q with credentials", path, capture.path)
		}
		if capture.path != "" && capture.path != "/v1/chat/completions" {
			t.Fatalf("path %q produced raw upstream request to %q", path, capture.path)
		}
	}
}

func TestOpenAICompatRawPath_VerifyURLRejectsHostChange(t *testing.T) {
	cases := []struct {
		base, final string
		ok          bool
	}{
		{"https://api.example.com/v1", "https://api.example.com/v1/embeddings", true},
		{"https://api.example.com/v1/", "https://api.example.com/v1/embeddings", true},
		{"https://api.example.com", "https://api.example.com@evil.com/x", false},
		{"https://api.example.com", "https://api.example.comevil/x", false},
		{"https://api.example.com/v1", "http://api.example.com/v1/x", false},
		{"https://api.example.com/v1", "https://user@api.example.com/v1/x", false},
	}
	for _, tc := range cases {
		err := verifyOpenAICompatRawURL(tc.base, tc.final)
		if (err == nil) != tc.ok {
			t.Fatalf("verify(%q, %q) err=%v, want ok=%v", tc.base, tc.final, err, tc.ok)
		}
	}
}

func TestOpenAICompatRawPath_EndpointPath(t *testing.T) {
	cases := []struct {
		name   string
		format string
		path   string
		want   string
	}{
		{"empty", "openai", "", ""},
		{"image generations untouched", "openai-image", "/v1/images/generations", ""},
		{"image edits untouched", "openai-image", "/v1/images/edits", ""},
		{"image default untouched", "openai-image", "/v1/whatever", ""},
		{"chat v1", "openai", "/v1/chat/completions", ""},
		{"chat", "openai", "/chat/completions", ""},
		{"completions v1", "openai", "/v1/completions", ""},
		{"completions", "openai", "/completions", ""},
		{"responses v1", "openai", "/v1/responses", ""},
		{"responses", "openai", "/responses", ""},
		{"responses compact v1", "openai", "/v1/responses/compact", ""},
		{"responses compact", "openai", "/responses/compact", ""},
		{"messages v1", "claude", "/v1/messages", ""},
		{"messages", "claude", "/messages", ""},
		{"interactions v1", "openai", "/v1/interactions", ""},
		{"interactions", "openai", "/interactions", ""},
		{"chat trailing slash", "openai", "/v1/chat/completions/", ""},
		{"chat with query", "openai", "/v1/chat/completions?x=1", ""},
		{"gemini beta", "gemini", "/v1beta/models/foo:generateContent", ""},
		{"embeddings", "openai", "/v1/embeddings", "/embeddings"},
		{"embeddings query", "openai", "/v1/embeddings?x=1", "/embeddings"},
		{"embeddings fragment", "openai", "/v1/embeddings#frag", "/embeddings"},
		{"rerank", "openai", "/v1/rerank", "/rerank"},
		{"audio trailing slash", "openai", "/v1/audio/transcriptions/", "/audio/transcriptions"},
		{"plugin path", "openai", "/v1/acme/thing", "/acme/thing"},
		{"no v1 prefix is not raw", "openai", "/embeddings", ""},
		{"codex direct responses", "openai-response", "/backend-api/codex/responses", ""},
		{"codex direct compact", "openai-response", "/backend-api/codex/responses/compact", ""},
		{"codex direct alpha search", "openai", "/backend-api/codex/alpha/search", ""},
		{"muse-code search", "openai", "/muse-code/search", ""},
		{"muse-code browser_open", "openai", "/muse-code/browser_open", ""},
		{"muse-code models", "openai", "/muse-code/models", ""},
		{"muse-code config", "openai", "/muse-code/config", ""},
		{"openai/v1 videos", "openai", "/openai/v1/videos", ""},
		{"openai/v1 videos content", "openai", "/openai/v1/videos/:video_id/content", ""},
		{"v1 videos", "openai", "/v1/videos", ""},
		{"v1 videos generations", "openai", "/v1/videos/generations", ""},
		{"v1 videos edits", "openai", "/v1/videos/edits", ""},
		{"v1 videos extensions", "openai", "/v1/videos/extensions", ""},
		{"v1 videos retrieve", "openai", "/v1/videos/:request_id", ""},
		{"v1 audio speech", "openai", "/v1/audio/speech", ""},
		{"v1 tts", "openai", "/v1/tts", ""},
		{"v1 alpha search", "openai", "/v1/alpha/search", ""},
		{"v1 live", "openai", "/v1/live", ""},
		{"v1 messages count_tokens", "claude", "/v1/messages/count_tokens", ""},
		{"v1 images generations non-image format", "openai", "/v1/images/generations", ""},
		{"v1 images edits non-image format", "openai", "/v1/images/edits", ""},
		{"v1beta models", "gemini", "/v1beta/models/foo:generateContent", ""},
		{"bare v1", "openai", "/v1", ""},
		{"bare v1 slash", "openai", "/v1/", ""},
		{"v1foo", "openai", "/v1foo", ""},
		{"v1foo bar", "openai", "/v1foo/bar", ""},
		{"host injection", "openai", "/v1@evil.com/x", ""},
		{"host injection after slash", "openai", "/v1/@evil.com/x", ""},
		{"double slash", "openai", "/v1//x", ""},
		{"double slash host", "openai", "/v1//evil.com/x", ""},
		{"encoded traversal", "openai", "/v1/%2f..%2f", ""},
		{"percent", "openai", "/v1/a%20b", ""},
		{"dot dot segment", "openai", "/v1/a/../b", ""},
		{"backslash", "openai", "/v1/a\\b", ""},
		{"control char", "openai", "/v1/a\x00b", ""},
		{"newline", "openai", "/v1/a\nb", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FromString(tc.format),
				Metadata:     map[string]any{cliproxyexecutor.RequestPathMetadataKey: tc.path},
			}
			if got := openAICompatRawEndpointPath(opts); got != tc.want {
				t.Fatalf("openAICompatRawEndpointPath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

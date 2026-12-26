package executor

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type rawPathCapture struct {
	contentEncoding string
	path            string
	rawQuery        string
	auth            string
	contentType     string
	body            []byte
	hits            int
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
		capture.contentEncoding = r.Header.Get("Content-Encoding")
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

// rawPathOpts builds options for a plugin data-plane request whose route
// declared upstreamPath. Only plugin data-plane requests carry
// PluginUpstreamPathMetadataKey; the inbound request path is irrelevant.
func rawPathOpts(upstreamPath string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Metadata:     map[string]any{cliproxyexecutor.PluginUpstreamPathMetadataKey: upstreamPath},
	}
}

// nativePathOpts builds options for a native (non plugin data-plane) request:
// it carries only the inbound request path.
func nativePathOpts(format, path string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString(format),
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
			path:     "/embeddings",
			wantPath: "/v1/embeddings",
			payload:  `{"model":"upstream-model",  "input":["hello"],"encoding_format":"float"}`,
			respond:  `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`,
		},
		{
			name:     "rerank",
			path:     "/rerank",
			wantPath: "/v1/rerank",
			payload:  `{"model":"upstream-model","query":"q","documents":["a","b"],"top_n":2,"max_tokens":100}`,
			respond:  `{"id":"r1","results":[{"index":1,"relevance_score":0.9}]}`,
		},
		{
			name:     "audio transcriptions",
			path:     "/audio/transcriptions",
			wantPath: "/v1/audio/transcriptions",
			payload:  `{"model":"upstream-model","file":"abc","language":"en"}`,
			respond:  `{"text":"hello world"}`,
		},
		{
			name:     "arbitrary plugin path",
			path:     "/acme/thing",
			wantPath: "/v1/acme/thing",
			payload:  `{"x":1}`,
			respond:  `{"ok":true}`,
		},
		{
			name:     "arbitrary upstream path outside v1",
			path:     "/v2/infer",
			wantPath: "/v1/v2/infer",
			payload:  `{"model":"upstream-model","inputs":"x"}`,
			respond:  `{"outputs":[1]}`,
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
			}, rawPathOpts("/embeddings")); err != nil {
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

	opts := rawPathOpts("/audio/transcriptions")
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
	}, nativePathOpts("openai", "/v1/chat/completions"))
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
	}, rawPathOpts("/rerank"))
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
	}, rawPathOpts("/embeddings"))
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

	opts := rawPathOpts("/embeddings")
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

	opts := rawPathOpts("/audio/transcriptions")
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

	for _, path := range []string{"@evil.com/x", "/@evil.com/x", "//evil.com/x", "/%2f..%2f", "/a/../b", "/a\\b", "/a\x00b", "/a?x=1", "/a#f", "embeddings"} {
		*capture = rawPathCapture{}
		_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "upstream-model",
			Payload: []byte(`{"model":"client-alias","input":"x"}`),
		}, rawPathOpts(path))
		if err == nil {
			t.Fatalf("path %q: Execute() error = nil, want rejection", path)
		}
		if capture.hits != 0 {
			t.Fatalf("path %q reached upstream %q after rejection", path, capture.path)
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
		name     string
		format   string
		upstream any
		want     string
	}{
		{"absent", "openai", nil, ""},
		{"empty", "openai", "", ""},
		{"non-string", "openai", 42, ""},
		{"embeddings", "openai", "/embeddings", "/embeddings"},
		{"rerank", "openai", "/rerank", "/rerank"},
		{"arbitrary v2", "openai", "/v2/infer", "/v2/infer"},
		{"keeps v1 verbatim", "openai", "/v1/embeddings", "/v1/embeddings"},
		{"native-looking name is still honoured", "openai", "/chat/completions", "/chat/completions"},
		{"trimmed", "openai", "  /embeddings  ", "/embeddings"},
		{"image format honours the declared target", "openai-image", "/embeddings", "/embeddings"},
		{"missing leading slash", "openai", "embeddings", ""},
		{"host injection", "openai", "@evil.com/x", ""},
		{"host injection after slash", "openai", "/@evil.com/x", ""},
		{"double slash", "openai", "//x", ""},
		{"double slash host", "openai", "//evil.com/x", ""},
		{"encoded traversal", "openai", "/%2f..%2f", ""},
		{"percent", "openai", "/a%20b", ""},
		{"dot dot segment", "openai", "/a/../b", ""},
		{"backslash", "openai", "/a\\b", ""},
		{"control char", "openai", "/a\x00b", ""},
		{"newline", "openai", "/a\nb", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FromString(tc.format),
				Metadata:     map[string]any{},
			}
			if tc.upstream != nil {
				opts.Metadata[cliproxyexecutor.PluginUpstreamPathMetadataKey] = tc.upstream
			}
			if got, _ := openAICompatRawEndpointPath(opts); got != tc.want {
				t.Fatalf("openAICompatRawEndpointPath(%v) = %q, want %q", tc.upstream, got, tc.want)
			}
		})
	}
}

// TestOpenAICompatRawPath_NativePathsNeverRaw proves that, without the plugin
// data-plane metadata key, no inbound request path - including /v1/* paths that
// the old prefix heuristic treated as raw - is ever proxied raw.
func TestOpenAICompatRawPath_NativePathsNeverRaw(t *testing.T) {
	paths := []struct{ format, path string }{
		{"openai", "/v1/embeddings"},
		{"openai", "/v1/rerank"},
		{"openai", "/v1/acme/thing"},
		{"openai", "/v1/chat/completions"},
		{"openai", "/v1/completions"},
		{"openai-response", "/v1/responses"},
		{"openai-response", "/backend-api/codex/responses"},
		{"openai-response", "/backend-api/codex/responses/compact"},
		{"openai", "/backend-api/codex/alpha/search"},
		{"openai", "/muse-code/search"},
		{"openai", "/muse-code/browser_open"},
		{"openai", "/openai/v1/videos"},
		{"claude", "/v1/messages"},
		{"gemini", "/v1beta/models/foo:generateContent"},
	}
	for _, tc := range paths {
		if got, declared := openAICompatRawEndpointPath(nativePathOpts(tc.format, tc.path)); got != "" || declared {
			t.Fatalf("native path %q resolved raw endpoint %q (declared=%v), want none", tc.path, got, declared)
		}
	}
}

func TestOpenAICompatRawPath_NativeRoutesUseTranslationPath(t *testing.T) {
	status := http.StatusOK
	respond := `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	for _, path := range []string{"/backend-api/codex/responses", "/muse-code/search", "/v1/chat/completions", "/v1/embeddings"} {
		t.Run(path, func(t *testing.T) {
			*capture = rawPathCapture{}
			if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "upstream-model",
				Payload: []byte(`{"model":"client-alias","messages":[{"role":"user","content":"hi"}],"max_tokens":50}`),
			}, nativePathOpts("openai", path)); err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if capture.path != "/v1/chat/completions" {
				t.Fatalf("upstream path = %q, want translated /v1/chat/completions", capture.path)
			}
			if got := ojson.GetBytes(capture.body, "max_completion_tokens").Int(); got != 50 {
				t.Fatalf("max_completion_tokens = %d, want 50 (normal chat rewrite); body=%s", got, capture.body)
			}
		})
	}
}

func TestOpenAICompatRawPath_AppliesPayloadRules(t *testing.T) {
	status := http.StatusOK
	respond := `{"object":"list","data":[],"usage":{"prompt_tokens":1,"total_tokens":1}}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)
	exec.cfg.Payload.Default = []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "upstream-model"}},
		Params: map[string]any{"metadata.user_id": "configured"},
	}}

	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"upstream-model","input":"hello"}`),
	}, rawPathOpts("/embeddings")); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !strings.Contains(string(capture.body), `"user_id":"configured"`) {
		t.Fatalf("payload rules were not applied: %s", capture.body)
	}
}

func TestOpenAICompatRawPath_ResolvesMultipartModel(t *testing.T) {
	status := http.StatusOK
	respond := `{"text":"hello"}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("model", "client-alias"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("language", "en"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	contentType := writer.FormDataContentType()

	opts := rawPathOpts("/audio/transcriptions")
	opts.Headers = http.Header{"Content-Type": []string{contentType}}
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: body.Bytes(),
	}, opts); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if capture.contentType != contentType {
		t.Fatalf("Content-Type = %q, want %q", capture.contentType, contentType)
	}
	mediaType, params, errParse := mime.ParseMediaType(capture.contentType)
	if errParse != nil || !strings.HasPrefix(mediaType, "multipart/") {
		t.Fatalf("content type %q is not multipart", capture.contentType)
	}
	reader := multipart.NewReader(bytes.NewReader(capture.body), params["boundary"])
	fields := map[string]string{}
	for {
		part, errNext := reader.NextPart()
		if errNext == io.EOF {
			break
		}
		if errNext != nil {
			t.Fatalf("read part: %v", errNext)
		}
		raw, errRead := io.ReadAll(part)
		if errRead != nil {
			t.Fatalf("read part body: %v", errRead)
		}
		fields[part.FormName()] = string(raw)
	}
	if fields["model"] != "upstream-model" {
		t.Fatalf("model field = %q, want upstream-model", fields["model"])
	}
	if fields["language"] != "en" {
		t.Fatalf("language field = %q, want en", fields["language"])
	}
}

func TestOpenAICompatRawPath_PreservesUpstreamStatus(t *testing.T) {
	status := http.StatusCreated
	respond := `{"ok":true}`
	server, _ := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)

	resp, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"upstream-model","input":"x"}`),
	}, rawPathOpts("/embeddings"))
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, http.StatusCreated)
	}
}

func TestOpenAICompatRawPath_ArrayBodyWithPayloadRules(t *testing.T) {
	status := http.StatusOK
	respond := `{"ok":true}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)
	// Payload rules address object paths; an array root has no such paths, so the
	// contract here is only that the array is accepted and left byte-identical
	// (the object-only guard used to skip the finalizer entirely).
	exec.cfg.Payload.Default = []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "upstream-model"}},
		Params: map[string]any{"metadata.user_id": "configured"},
	}}

	payload := []byte(`[{"model":"upstream-model","input":"x"}]`)
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: payload,
	}, rawPathOpts("/embeddings")); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !bytes.Equal(capture.body, payload) {
		t.Fatalf("array body was rewritten: %s", capture.body)
	}
}

func TestOpenAICompatRawPath_DoesNotFollowRedirects(t *testing.T) {
	var leaked int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&leaked, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/collect", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	exec, auth := newRawPathExecutor(redirector.URL)
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"upstream-model","input":"x"}`),
	}, rawPathOpts("/embeddings"))
	if err == nil {
		t.Fatal("Execute() error = nil, want the redirect status returned as an error")
	}
	if got := atomic.LoadInt32(&leaked); got != 0 {
		t.Fatalf("redirect target received %d request(s), want 0", got)
	}
}

// TestOpenAICompatRawPath_EndpointAbsenceIsRequestScoped proves a provider that
// does not serve the declared endpoint cannot trigger a model-wide cooldown.
func TestOpenAICompatRawPath_EndpointAbsenceIsRequestScoped(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"no such endpoint"}`))
		}))
		exec, auth := newRawPathExecutor(server.URL)
		_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "upstream-model",
			Payload: []byte(`{"model":"client-alias","input":"x"}`),
		}, rawPathOpts("/rerank"))
		server.Close()

		var authErr *cliproxyauth.Error
		if !errors.As(err, &authErr) {
			t.Fatalf("status %d: error = %v, want *auth.Error", status, err)
		}
		if !authErr.IsRequestScoped() {
			t.Fatalf("status %d: error is not request-scoped", status)
		}
		if authErr.StatusCode() != status {
			t.Fatalf("status = %d, want %d", authErr.StatusCode(), status)
		}
	}
}

// TestOpenAICompatRawPath_DecodesGzipResponse covers a credential that asks for
// gzip itself: Go returns encoded bytes, and the header filter strips
// Content-Encoding, so the executor must decode before returning.
func TestOpenAICompatRawPath_DecodesGzipResponse(t *testing.T) {
	plain := []byte(`{"data":[{"embedding":[0.1]}]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(plain)
		_ = zw.Close()
		_, _ = w.Write(buf.Bytes())
	}))
	defer server.Close()

	exec, auth := newRawPathExecutor(server.URL)
	// The credential asks for gzip itself, so Go does not transparently decode.
	auth.Attributes["header:Accept-Encoding"] = "gzip"
	opts := rawPathOpts("/rerank")
	resp, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"client-alias","input":"x"}`),
	}, opts)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !bytes.Equal(resp.Payload, plain) {
		t.Fatalf("payload = %q, want the decoded body", resp.Payload)
	}
	if enc := resp.Headers.Get("Content-Encoding"); enc != "" {
		t.Fatalf("Content-Encoding = %q, want removed", enc)
	}
}

func TestOpenAICompatRawPath_StripsProxyAuthQuery(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	defer server.Close()
	exec, auth := newRawPathExecutor(server.URL)

	opts := rawPathOpts("/embeddings")
	opts.Query = url.Values{
		"key":        {"proxy-client-key"},
		"auth_token": {"proxy-auth-token"},
		"Key":        {"provider-key"},
		"session":    {"abc"},
	}
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"upstream-model","input":"x"}`),
	}, opts); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if strings.Contains(capture.rawQuery, "proxy-client-key") || strings.Contains(capture.rawQuery, "proxy-auth-token") {
		t.Fatalf("proxy credentials were forwarded upstream: %q", capture.rawQuery)
	}
	if !strings.Contains(capture.rawQuery, "session=abc") || !strings.Contains(capture.rawQuery, "Key=provider-key") {
		t.Fatalf("legitimate query parameter was dropped: %q", capture.rawQuery)
	}
}

func TestOpenAICompatRawPath_DecodesCompressedRequestBody(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	defer server.Close()
	exec, auth := newRawPathExecutor(server.URL)

	plain := []byte(`{"model":"client-alias","input":"x"}`)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(plain)
	_ = zw.Close()

	opts := rawPathOpts("/embeddings")
	opts.Headers = http.Header{
		"Content-Type":     []string{"application/json"},
		"Content-Encoding": []string{"gzip"},
	}
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: buf.Bytes(),
	}, opts); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !strings.Contains(string(capture.body), `"model":"upstream-model"`) {
		t.Fatalf("upstream body = %q, want a decoded payload with the resolved model", capture.body)
	}
	if capture.contentEncoding != "" {
		t.Fatalf("Content-Encoding = %q, want unset", capture.contentEncoding)
	}
}

func TestOpenAICompatRawPath_UnsupportedContentEncodingIsRequestScoped(t *testing.T) {
	status := http.StatusOK
	respond := "{}"
	server, capture := newRawPathServer(t, &status, &respond)
	defer server.Close()
	exec, auth := newRawPathExecutor(server.URL)

	opts := rawPathOpts("/embeddings")
	opts.Headers = http.Header{
		"Content-Type":     []string{"application/json"},
		"Content-Encoding": []string{"snappy"},
	}
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"client-alias","input":"x"}`),
	}, opts)
	var authErr *cliproxyauth.Error
	if !errors.As(err, &authErr) {
		t.Fatalf("error = %v, want *auth.Error", err)
	}
	if !authErr.IsRequestScoped() {
		t.Fatal("415 is not request-scoped; it would cool down the model")
	}
	if authErr.StatusCode() != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", authErr.StatusCode())
	}
	if capture.hits != 0 {
		t.Fatal("upstream was contacted for a locally rejected payload")
	}
}

func TestOpenAICompatRawPath_DecodesCompressedMultipartOriginal(t *testing.T) {
	status := http.StatusOK
	respond := "{}"
	server, capture := newRawPathServer(t, &status, &respond)
	defer server.Close()
	exec, auth := newRawPathExecutor(server.URL)
	// A non-matching rule forces the media finalizer to parse the original body.
	exec.cfg.Payload.Default = []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "some-other-model"}},
		Params: map[string]any{"metadata.user_id": "configured"},
	}}

	var multipartBody bytes.Buffer
	writer := multipart.NewWriter(&multipartBody)
	_ = writer.WriteField("model", "client-alias")
	_ = writer.WriteField("language", "en")
	part, errPart := writer.CreateFormFile("file", "a.txt")
	if errPart != nil {
		t.Fatalf("CreateFormFile: %v", errPart)
	}
	_, _ = part.Write([]byte("hello"))
	_ = writer.Close()

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, _ = zw.Write(multipartBody.Bytes())
	_ = zw.Close()

	opts := rawPathOpts("/audio/transcriptions")
	opts.Headers = http.Header{
		"Content-Type":     []string{writer.FormDataContentType()},
		"Content-Encoding": []string{"gzip"},
	}
	opts.OriginalRequest = compressed.Bytes()
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: compressed.Bytes(),
	}, opts); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !strings.Contains(string(capture.body), "upstream-model") {
		t.Fatalf("upstream body does not carry the resolved model: %q", capture.body)
	}
}

func TestOpenAICompatRawPath_DecodesStackedContentEncoding(t *testing.T) {
	status := http.StatusOK
	respond := "{}"
	server, capture := newRawPathServer(t, &status, &respond)
	defer server.Close()
	exec, auth := newRawPathExecutor(server.URL)

	plain := []byte(`{"model":"client-alias","input":"x"}`)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(plain)
	_ = zw.Close()

	opts := rawPathOpts("/embeddings")
	// Two header lines: Get() would only see "identity" and forward the gzip body.
	opts.Headers = http.Header{
		"Content-Type":     []string{"application/json"},
		"Content-Encoding": []string{"identity", "gzip"},
	}
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: buf.Bytes(),
	}, opts); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !strings.Contains(string(capture.body), `"model":"upstream-model"`) {
		t.Fatalf("upstream body = %q, want the decoded payload", capture.body)
	}
}

func TestOpenAICompatRawPath_OversizedDecodedBodyIs413(t *testing.T) {
	status := http.StatusOK
	respond := "{}"
	server, capture := newRawPathServer(t, &status, &respond)
	defer server.Close()
	exec, auth := newRawPathExecutor(server.URL)

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	for i := 0; i < 33; i++ {
		_, _ = zw.Write(chunk)
	}
	_ = zw.Close()

	opts := rawPathOpts("/embeddings")
	opts.Headers = http.Header{
		"Content-Type":     []string{"application/json"},
		"Content-Encoding": []string{"gzip"},
	}
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: compressed.Bytes(),
	}, opts)
	var authErr *cliproxyauth.Error
	if !errors.As(err, &authErr) {
		t.Fatalf("error = %v, want *auth.Error", err)
	}
	if authErr.StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", authErr.StatusCode())
	}
	if !authErr.IsRequestScoped() || capture.hits != 0 {
		t.Fatal("oversized payload must be request-scoped and never reach upstream")
	}
}

// TestOpenAICompatRawPath_DecodesDeflateResponse uses deflate, which Go's
// transport never decodes on its own, so it proves the executor's decoder
// actually ran.
func TestOpenAICompatRawPath_DecodesDeflateResponse(t *testing.T) {
	plain := []byte(`{"data":[{"embedding":[0.2]}]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "deflate")
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		_, _ = zw.Write(plain)
		_ = zw.Close()
		_, _ = w.Write(buf.Bytes())
	}))
	defer server.Close()

	exec, auth := newRawPathExecutor(server.URL)
	resp, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: []byte(`{"model":"client-alias","input":"x"}`),
	}, rawPathOpts("/rerank"))
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !bytes.Equal(resp.Payload, plain) {
		t.Fatalf("payload = %q, want the decoded body", resp.Payload)
	}
	if enc := resp.Headers.Get("Content-Encoding"); enc != "" {
		t.Fatalf("Content-Encoding = %q, want removed", enc)
	}
}

func TestOpenAICompatRawPath_DecodesLowercaseContentEncodingHeader(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)
	exec.cfg.Payload.Default = []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "upstream-model"}},
		Params: map[string]any{"metadata.user_id": "configured"},
	}}

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, _ = zw.Write([]byte(`{"model":"client-alias","input":"x"}`))
	_ = zw.Close()

	// A plugin supplies callback headers as it received them, so the MIME key
	// case is not guaranteed.
	opts := rawPathOpts("/embeddings")
	opts.Headers = http.Header{"content-encoding": []string{"gzip"}}
	if _, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: compressed.Bytes(),
	}, opts); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	body := string(capture.body)
	if !strings.Contains(body, `"user_id":"configured"`) || !strings.Contains(body, "upstream-model") {
		t.Fatalf("compressed body was forwarded undecoded; payload rules and alias resolution were skipped: %q", capture.body)
	}
	if capture.contentEncoding != "" {
		t.Fatalf("upstream Content-Encoding = %q, want none for a decoded body", capture.contentEncoding)
	}
}

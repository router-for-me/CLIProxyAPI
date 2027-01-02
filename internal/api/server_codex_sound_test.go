package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexapps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	soundPath    = "/v1/audio/generations"
	soundRequest = `{"model":"codex-sound","prompt":"quiet rain","seconds":1.5,"seed":0}`
	soundTask    = "ag_1234567890abcdef1234567890abcdef"
	soundPending = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"Pending task ` + soundTask + `"}]}}`
	soundReady   = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"resource_link","name":"sound-1.5s-0123456789ab.dat","_meta":{"openai/downloadUrl":"https://sdmnttest.oaiusercontent.com/private.dat?sig=private"}},{"type":"resource_link","name":"sound-1.5s-0123456789ab.wav","size":48,"_meta":{"openai/downloadUrl":"https://sdmnttest.oaiusercontent.com/file.wav?sig=private"}}]}}`
)

type soundFixture struct {
	t          *testing.T
	server     *Server
	seen       []string
	calls      []string
	onCall     func(string, ojson.Result) (*http.Response, error)
	onDownload func(*http.Request) (*http.Response, error)
	denied     string
}

func newSoundFixture(t *testing.T) *soundFixture {
	t.Helper()
	cfg, err := config.ParseConfigBytes([]byte("config-version: 8\nmultimedia:\n  codex-sound: true\n"))
	if err != nil || !cfg.CodexSound {
		t.Fatalf("v8 config: %v", err)
	}
	cfg.APIKeys = []string{"owner", "other"}
	s := newTestServerWithConfig(t, cfg)
	s.handlers.AuthManager.RegisterExecutor(new(codexSearchCaptureExecutor))
	s.handlers.AuthManager.SetSelector(&auth.FillFirstSelector{})
	for _, id := range []string{"a", "b"} {
		a := &auth.Auth{ID: id, Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"account_id": "account-" + id, "access_token": "token-" + id}}
		if _, err := s.handlers.AuthManager.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	return &soundFixture{t: t, server: s}
}

func soundResponse(status int, contentType, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}
}

func (f *soundFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	f.t.Helper()
	if req.URL.String() != codexapps.URL {
		if req.Method != "GET" || req.URL.String() != "https://sdmnttest.oaiusercontent.com/file.wav?sig=private" || f.onDownload == nil {
			f.t.Fatalf("unexpected storage request to %s", req.URL.Host)
		}
		for _, key := range []string{"Authorization", "Cookie", "ChatGPT-Account-ID", "MCP-Session-Id"} {
			if req.Header.Get(key) != "" {
				f.t.Errorf("storage received %s", key)
			}
		}
		return f.onDownload(req)
	}
	account := req.Header.Get("ChatGPT-Account-ID")
	if req.Header.Get("Authorization") != "Bearer token-"+strings.TrimPrefix(account, "account-") || account == "" || req.Header.Get("Cookie") != "" {
		f.t.Fatal("incorrect OAuth request headers")
	}
	if req.Method == "DELETE" {
		return soundResponse(204, "", ""), nil
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	method := ojson.GetBytes(body, "method").String()
	f.seen = append(f.seen, account+"/"+method)
	if method != "tools/call" && strings.Contains(string(body), "rain") {
		f.t.Fatal("prompt in discovery")
	}
	switch method {
	case "initialize":
		resp := soundResponse(200, "application/json", `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18"}}`)
		resp.Header.Set("Mcp-Session-Id", "session")
		return resp, nil
	case "notifications/initialized":
		return soundResponse(202, "", ""), nil
	case "tools/list":
		if account == f.denied {
			return soundResponse(200, "application/json", `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`), nil
		}
		if ojson.GetBytes(body, "params.cursor").String() != "more" {
			return soundResponse(200, "application/json", `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"other"}],"nextCursor":"more"}}`), nil
		}
		return soundResponse(200, "application/json", `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"sound.generate_audio","_meta":{"_codex_apps":{"resource_uri":"fixture"}}},{"name":"sound.get_audio_result"}]}}`), nil
	case "tools/call":
		tool := ojson.GetBytes(body, "params.name").String()
		if req.Header.Get("Mcp-Session-Id") != "session" {
			f.t.Fatal("missing MCP session")
		}
		if tool == "sound.generate_audio" && ojson.GetBytes(body, "params._meta._codex_apps.resource_uri").String() != "fixture" {
			f.t.Fatal("missing resource URI")
		}
		f.calls = append(f.calls, account+"/"+tool)
		if f.onCall != nil {
			return f.onCall(tool, ojson.GetBytes(body, "params.arguments"))
		}
		return soundResponse(200, "application/json", soundPending), nil
	}
	f.t.Fatalf("unexpected method %s", method)
	return nil, nil
}

func (f *soundFixture) request(method, path, key, body string, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	ctx := context.WithValue(f.t.Context(), "cliproxy.roundtripper", http.RoundTripper(f))
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Cookie", "private")
	req.Header.Set("ChatGPT-Account-ID", "spoofed")
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	if w.Code != want {
		f.t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	for _, secret := range []string{soundTask, "token-", "sig=private", "oaiusercontent.com", "private.dat"} {
		if strings.Contains(w.Body.String(), secret) {
			f.t.Fatal("leaked upstream data")
		}
	}
	return w
}

func TestCodexSoundLifecycle(t *testing.T) {
	f := newSoundFixture(t)
	f.denied = "account-a"
	cfg := f.server.getConfig()
	rules := []config.PayloadModelRule{{Name: "codex-sound", Protocol: "codex-sound", Exist: []string{"caption.description"}}}
	cfg.Payload.Override = []config.PayloadRule{{Models: rules, Params: map[string]any{"seconds": 2.5, "caption.description": "loud rain"}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: rules, Params: []string{"seed"}}}
	f.onCall = func(tool string, args ojson.Result) (*http.Response, error) {
		switch tool {
		case "sound.generate_audio":
			if args.Get("caption.description").String() != "loud rain" || args.Get("seconds").Float() != 2.5 || args.Get("seed").Exists() || args.Get("model").Exists() || args.Get("prompt").Exists() {
				t.Fatalf("final arguments: %s", args.Raw)
			}
			return soundResponse(200, "text/event-stream", "data: "+soundPending+"\n\n"), nil
		case "sound.get_audio_result":
			if args.Get("task_id").String() != soundTask || args.Get("caption").Exists() {
				t.Fatalf("lookup arguments: %s", args.Raw)
			}
			return soundResponse(200, "application/json", soundReady), nil
		default:
			t.Fatal("unexpected tool")
			return nil, nil
		}
	}
	before := helps.PayloadConfigEvaluationCount()
	created := f.request("POST", soundPath, "owner", soundRequest, 202)
	path := created.Header().Get("Location")
	if !strings.HasPrefix(path, soundPath+"/sound_") || ojson.GetBytes(created.Body.Bytes(), "status").String() != "pending" || created.Header().Get("Retry-After") == "" {
		t.Fatal(created.Body.String())
	}
	if got := helps.PayloadConfigEvaluationCount() - before; got != 1 {
		t.Fatalf("generation evaluated payload %d times", got)
	}
	f.request("GET", path, "other", "", 404)
	f.request("GET", path+"/content", "other", "", 404)
	f.request("GET", soundPath+"/"+soundTask, "owner", "", 404)
	f.denied = ""
	ready := f.request("GET", path, "owner", "", 200)
	if ojson.GetBytes(ready.Body.Bytes(), "content_url").String() != path+"/content" {
		t.Fatal(ready.Body.String())
	}
	if got := helps.PayloadConfigEvaluationCount() - before; got != 2 {
		t.Fatalf("expected one payload evaluation per tool call, got %d", got)
	}
	if strings.Join(f.calls, ",") != "account-b/sound.generate_audio,account-b/sound.get_audio_result" || f.seen[0] != "account-a/initialize" {
		t.Fatalf("selection: %v, %v", f.calls, f.seen)
	}

	wav := "RIFF\x28\x00\x00\x00WAVE" + strings.Repeat("\x00", 36)
	downloads := 0
	f.onDownload = func(*http.Request) (*http.Response, error) {
		downloads++
		if downloads == 1 {
			return soundResponse(403, "text/plain", "expired"), nil
		}
		return soundResponse(200, "audio/wav", wav), nil
	}
	out := f.request("GET", path+"/content", "owner", "", 200)
	if out.Body.String() != wav || out.Header().Get("Content-Type") != "audio/wav" || len(f.calls) != 3 || f.calls[2] != "account-b/sound.get_audio_result" || downloads != 2 {
		t.Fatalf("bad download, calls=%v", f.calls)
	}
}

func TestCodexSoundNoReplay(t *testing.T) {
	for _, test := range []struct {
		name     string
		response *http.Response
		err      error
		want     int
	}{
		{"disconnect", nil, errors.New("lost response: sig=private"), 502},
		{"gateway", soundResponse(503, "text/plain", "sig=private"), nil, 502},
		{"quota", soundResponse(429, "text/plain", "sig=private"), nil, 429},
		{"blocked", soundResponse(200, "application/json", `{"id":1,"result":{"isError":true,"structuredContent":{"error_code":"moderation_blocked"},"content":[{"type":"text","text":"sig=private"}]}}`), nil, 400},
		{"invalid link", soundResponse(200, "application/json", strings.ReplaceAll(soundReady, "sdmnttest.oaiusercontent.com", "127.0.0.1")), nil, 502},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSoundFixture(t)
			f.onCall = func(string, ojson.Result) (*http.Response, error) { return test.response, test.err }
			w := f.request("POST", soundPath, "owner", soundRequest, test.want)
			if len(f.calls) != 1 || w.Header().Get("X-Should-Retry") != "false" {
				t.Fatalf("unsafe retry: %v", f.calls)
			}
		})
	}
}

func TestCodexSoundAccessAndPayloadGuards(t *testing.T) {
	f := newSoundFixture(t)
	cfg := f.server.getConfig()
	cfg.CodexSound = false
	f.request("POST", soundPath, "owner", soundRequest, 404)
	f.request("GET", soundPath+"/id", "owner", "", 404)
	f.request("GET", soundPath+"/id/content", "owner", "", 404)
	cfg.CodexSound = true
	f.request("POST", soundPath, "unknown", soundRequest, 401)
	f.request("POST", soundPath, "owner", strings.Repeat("x", 65537), 413)
	f.request("POST", soundPath, "owner", `{"model":"grok-tts","prompt":"rain","seconds":1}`, 400)
	if len(f.seen) != 0 {
		t.Fatal("unexpected discovery")
	}
	rules := []config.PayloadModelRule{{Name: "codex-sound"}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: rules, Params: []string{"caption.description"}}}
	f.request("POST", soundPath, "owner", soundRequest, 400)
	if len(f.calls) != 0 {
		t.Fatal("filtered prompt restored")
	}
	cfg.Payload.Filter = nil
	path := f.request("POST", soundPath, "owner", soundRequest, 202).Header().Get("Location")
	cfg.Payload.Override = []config.PayloadRule{{Models: rules, Params: map[string]any{"task_id": "someone-else"}}}
	f.request("GET", path, "owner", "", 400)
	cfg.Payload.Override = nil
	a, _ := f.server.handlers.AuthManager.GetByID("a")
	a.Metadata["account_id"] = "replacement"
	if _, err := f.server.handlers.AuthManager.Update(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	f.request("GET", path, "owner", "", 503)
	if len(f.calls) != 1 {
		t.Fatal("lookup escaped its original account or task")
	}
}

func TestCodexSoundImmediateResultAndInvalidDownload(t *testing.T) {
	f := newSoundFixture(t)
	f.onCall = func(tool string, args ojson.Result) (*http.Response, error) {
		if tool != "sound.generate_audio" || args.Get("caption.description").String() != "quiet rain" || args.Get("seconds").Float() != 1.5 || args.Get("seed").Raw != "0" {
			t.Fatalf("unexpected payload: %s %s", tool, args.Raw)
		}
		return soundResponse(200, "application/json", soundReady), nil
	}
	w := f.request("POST", soundPath, "owner", soundRequest, 200)
	path := ojson.GetBytes(w.Body.Bytes(), "content_url").String()
	if !strings.HasSuffix(path, "/content") {
		t.Fatal("missing content URL")
	}
	f.request("GET", path, "other", "", 404)
	for _, status := range []int{200, 307} {
		calls := 0
		f.onDownload = func(*http.Request) (*http.Response, error) {
			calls++
			resp := soundResponse(status, "audio/wav", strings.Repeat("x", 48))
			resp.Header.Set("Location", "https://example.org/redirect")
			return resp, nil
		}
		f.request("GET", path, "owner", "", 502)
		if calls != 1 || len(f.calls) != 1 {
			t.Fatal("download error triggered another request")
		}
	}
}

func TestCodexSoundNoEligibleAccounts(t *testing.T) {
	f := newSoundFixture(t)
	f.server.handlers.AuthManager.SetRetryConfig(3, 0, 1)
	f.denied = "account-a"
	f.request("POST", soundPath, "owner", soundRequest, 403)
	if len(f.calls) != 0 {
		t.Fatal("sent a prompt after failed discovery")
	}
	f.server.getConfig().OAuthExcludedModels = map[string][]string{"codex": {"codex-sound"}}
	f.request("POST", soundPath, "owner", soundRequest, 503)
	f.server.accessManager.SetProviders(nil)
	f.request("POST", soundPath, "owner", soundRequest, 401)
}

package api

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type videoRouteExecutor struct {
	codexSearchCaptureExecutor
	media    []byte
	selected string
	model    string
}

func (e *videoRouteExecutor) Execute(ctx context.Context, a *auth.Auth, req core.Request, _ core.Options) (core.Response, error) {
	e.model = req.Model
	e.selected = a.ID
	e.media = codexvideo.File(ctx)
	return core.Response{Payload: []byte(`{"id":"resp_1","object":"response","output":[]}`)}, nil
}
func TestVideoFileToResponses(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte("config-version: 8\nmultimedia:\n  codex-video: true\n"))
	if err != nil || !cfg.CodexVideo {
		t.Fatalf("v8 config: %v", err)
	}
	cfg.APIKeys = []string{"video-test-one", "video-test-two"}
	s := newTestServerWithConfig(t, cfg)
	exec := new(videoRouteExecutor)
	s.handlers.AuthManager.RegisterExecutor(exec)
	a := &auth.Auth{ID: "video-route-test", Provider: "codex", Status: auth.StatusActive, Metadata: map[string]any{"access_token": "fixture", "account_id": "fixture"}}
	key := &auth.Auth{ID: "video-api-key", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "fixture", "priority": "100"}}
	if _, err := s.handlers.AuthManager.Register(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(key.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.3-astra"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(key.ID) })
	if _, err := s.handlers.AuthManager.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.3-astra"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	request := func(method, path, key, mime string, body io.Reader, code int) string {
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", mime)
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s: want %d got %d: %s", method, path, code, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	if err := form.WriteField("purpose", "user_data"); err != nil {
		t.Fatal(err)
	}
	file, err := form.CreateFormFile("file", "test.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Minimal ISO BMFF fixture with one video track.
	box := func(name, body string) string {
		return string([]byte{0, 0, 0, byte(len(body) + 8)}) + name + body
	}
	handler := box("hdlr", strings.Repeat("\x00", 8)+"vide")
	media := []byte(box("ftyp", "isom\x00\x00\x02\x00isommp42") + box("moov", box("trak", box("mdia", handler))) + box("mdat", "X"))
	if _, err := file.Write(media); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	owner, other := cfg.APIKeys[0], cfg.APIKeys[1]
	request("POST", "/v1/files", "not-authorized", form.FormDataContentType(), bytes.NewReader(b.Bytes()), 401)
	upload := request("POST", "/v1/files", owner, form.FormDataContentType(), &b, 200)
	id := ojson.Get(upload, "id").String()
	if !strings.HasPrefix(id, "file-") {
		t.Fatal(upload)
	}
	prompt := `{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"` + id + `"},{"type":"input_text","text":"What changes?"}]}]}`
	request("POST", "/v1/responses", other, "application/json", strings.NewReader(prompt), 404)
	request("POST", "/v1/responses", owner, "application/json", strings.NewReader(prompt), 200)
	const suffixed = "gpt-6.3-astra(high)"
	request("POST", "/v1/responses", owner, "application/json", strings.NewReader(strings.Replace(prompt, "gpt-6.3-astra", suffixed, 1)), 200)
	if exec.model != suffixed {
		t.Fatalf("lost model suffix: %q", exec.model)
	}
	if exec.selected != a.ID {
		t.Fatalf("video routed to %s", exec.selected)
	}
	if !bytes.Equal(exec.media, media) {
		t.Fatal("selected executor did not receive the uploaded bytes")
	}
	request("DELETE", "/v1/files/"+id, owner, "", nil, 200)
	request("POST", "/v1/responses", owner, "application/json", strings.NewReader(prompt), 404)
}

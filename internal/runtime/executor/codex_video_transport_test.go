package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Exercise the real request translators and both HTTP protocols without network access.
type videoTransport struct {
	requests, turns, views, puts int
	uploadModel                  string
	models                       []string
	redirect, followedRedirect   bool
}

func (v *videoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	v.requests++
	if req.URL.Hostname() == "example.invalid" {
		v.followedRedirect = true
	}
	var raw []byte
	if req.Body != nil {
		var errRead error
		raw, errRead = io.ReadAll(req.Body)
		if err := errors.Join(errRead, req.Body.Close()); err != nil {
			return nil, err
		}
	}
	if req.URL.Path != "/put" && (req.Header.Get("Authorization") != "Bearer test" || req.Header.Get("ChatGPT-Account-ID") != "acct" || req.Host != "chatgpt.com") {
		return nil, fmt.Errorf("unexpected video identity")
	}
	body := ojson.ParseBytes(raw)
	mime := "application/json"
	result := ""
	switch req.URL.Path {
	case "/backend-api/files":
		v.uploadModel = body.Get("codex_model").String()
		result = `{"file_id":"file_test","upload_url":"https://acct.blob.core.windows.net/put"}`
	case "/put":
		if req.Header.Get("Authorization") != "" || string(raw) != "control" {
			return nil, fmt.Errorf("unexpected signed upload")
		}
		v.puts++
	case "/backend-api/files/file_test/uploaded":
		result = `{"status":"success","download_url":"https://files.oaiusercontent.com/file_test"}`
	case "/backend-api/ps/mcp":
		switch body.Get("method").String() {
		case "initialize":
			result = `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18"}}`
		case "tools/call":
			if body.Get("params.arguments.source_ref").String() != "sediment://file_test" {
				return nil, fmt.Errorf("wrong reference")
			}
			v.views++
			result = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"image","mimeType":"image/jpeg","data":"YWJj"}]}}`
		}
	case "/backend-api/codex/responses":
		v.turns++
		v.models = append(v.models, body.Get("model").String())
		if v.redirect && v.turns == 2 {
			return &http.Response{Request: req, StatusCode: 307, Header: http.Header{"Location": {"https://example.invalid/redirect"}}, Body: http.NoBody}, nil
		}
		mime = "text/event-stream"
		if body.Get("tools.0.name").String() != "video_read" || body.Get("tools.#").Int() != 1 || strings.Contains(string(raw), "file-control") {
			return nil, fmt.Errorf("wrong tool translation")
		}
		item := `{"type":"function_call","name":"video_read","call_id":"call_1","arguments":"{\"start\":0,\"end\":6,\"fps\":2}"}`
		if v.turns == 2 {
			if !strings.Contains(string(raw), "data:image/jpeg;base64,YWJj") {
				return nil, fmt.Errorf("no image on second turn")
			}
			item = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`
		}
		result = `data: {"type":"response.completed","response":{"id":"resp_fixture","object":"response","model":"gpt-6.3-astra","status":"completed","output":[` + item + `],"usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25}}}` + "\n\n"
	default:
		return nil, fmt.Errorf("unexpected path: %s", req.URL.Path)
	}
	return &http.Response{Request: req, StatusCode: 200, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(strings.NewReader(result))}, nil
}

func executeVideoFixture(t *testing.T, v *videoTransport, cfg *config.Config, headers map[string]string, model string) (core.Response, error) {
	t.Helper()
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", v)
	ctx = codexvideo.WithFile(ctx, "file-control", []byte("control"))
	a := &auth.Auth{ID: "test", Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}, Metadata: map[string]any{"account_id": "acct", "access_token": "test"}}
	input := []byte(`{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-control"},{"type":"input_text","text":"What changed?"}]}]}`)
	a.Metadata["headers"] = headers
	auth.ApplyCustomHeadersFromMetadata(a)
	return NewCodexExecutor(cfg).Execute(ctx, a, core.Request{Model: model, Payload: input}, core.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: input, Headers: http.Header{"X-Workspace": {"other"}}})
}

func TestVideoRejectsConflictingIdentityBeforeUpload(t *testing.T) {
	for key, value := range map[string]string{"ChatGPT-Account-ID": "$X-Workspace", "Authorization": "Bearer other", "Host": "example.invalid"} {
		t.Run(key, func(t *testing.T) {
			v := new(videoTransport)
			_, err := executeVideoFixture(t, v, &config.Config{}, map[string]string{key: value}, "gpt-6.3-astra")
			if !errors.Is(err, codexvideo.ErrUnsupported) || v.requests != 0 {
				t.Fatalf("err=%v, requests=%d; want rejection before upload", err, v.requests)
			}
		})
	}
}

func TestVideoFinalPayload(t *testing.T) {
	for _, tc := range []struct {
		name, drop, replace string
		wantTurns           int
	}{
		{name: "tool removed", drop: "tools"},
		{name: "frame message removed", drop: "input.3", wantTurns: 1},
		{name: "frame URL removed", drop: "input.3.content.0.image_url", wantTurns: 1},
		{name: "frame replaced", replace: "input.3.content.0.image_url", wantTurns: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := new(videoTransport)
			cfg := &config.Config{}
			models := []config.PayloadModelRule{{Name: "*"}}
			if tc.drop != "" {
				cfg.Payload.Filter = []config.PayloadFilterRule{{Models: models, Params: []string{tc.drop}}}
			} else {
				models[0].Exist = []string{tc.replace}
				cfg.Payload.Override = []config.PayloadRule{{Models: models, Params: map[string]any{tc.replace: "data:image/jpeg;base64,YQ=="}}}
			}
			_, err := executeVideoFixture(t, v, cfg, nil, "gpt-6.3-astra")
			stop, ok := errors.AsType[interface {
				error
				IsRequestStop() bool
			}](err)
			if !ok || !stop.IsRequestStop() || v.turns != tc.wantTurns || v.views != tc.wantTurns || (tc.wantTurns == 0 && v.requests != 0) {
				t.Fatalf("err=%v requests=%d turns=%d; want rejection before sending invalid payload", err, v.requests, v.turns)
			}
		})
	}
}

func TestVideoUploadUsesFinalModel(t *testing.T) {
	for _, override := range []string{"", "gpt-5.5"} {
		v := new(videoTransport)
		cfg := &config.Config{}
		want := "gpt-6.3-astra"
		if override != "" {
			want = override
			cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"model": override}}}
		}
		_, err := executeVideoFixture(t, v, cfg, map[string]string{"ChatGPT-Account-ID": "acct"}, "gpt-6.3-astra(high)")
		if err != nil || v.uploadModel != want || len(v.models) != 2 || v.models[0] != want || v.models[1] != want {
			t.Fatalf("err=%v upload=%q models=%v want %q", err, v.uploadModel, v.models, want)
		}
	}
}

func TestVideoInferenceDoesNotRedirectFrames(t *testing.T) {
	v := &videoTransport{redirect: true}
	_, err := executeVideoFixture(t, v, &config.Config{}, nil, "gpt-6.3-astra")
	if err == nil || v.followedRedirect || v.turns != 2 {
		t.Fatalf("err=%v requests=%d turns=%d; want no request after redirect", err, v.requests, v.turns)
	}
}

func TestVideoCodexTransport(t *testing.T) {
	v := new(videoTransport)
	resp, err := executeVideoFixture(t, v, &config.Config{}, nil, "gpt-6.3-astra")
	if err != nil || v.turns != 2 || v.views != 1 || v.puts != 1 || ojson.GetBytes(resp.Payload, "usage.total_tokens").Int() != 50 {
		t.Fatalf("%+v, err=%v body=%s", v, err, resp.Payload)
	}
}

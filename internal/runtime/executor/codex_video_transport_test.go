package executor

import (
	"context"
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
type videoTransport struct{ turns, views, puts int }

func (v *videoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var raw []byte
	if req.Body != nil {
		defer req.Body.Close()
		var err error
		raw, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
	}
	body := ojson.ParseBytes(raw)
	mime := "application/json"
	result := ""
	switch req.URL.Path {
	case "/backend-api/files":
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

func TestVideoCodexTransport(t *testing.T) {
	v := new(videoTransport)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", v)
	ctx = codexvideo.WithFile(ctx, []byte("control"))
	a := &auth.Auth{ID: "test", Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}, Metadata: map[string]any{"account_id": "acct", "access_token": "test"}}
	input := []byte(`{"model":"gpt-6.3-astra","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-control"},{"type":"input_text","text":"What changed?"}]}]}`)
	resp, err := NewCodexExecutor(&config.Config{}).Execute(ctx, a, core.Request{Model: "gpt-6.3-astra", Payload: input}, core.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: input})
	if err != nil || v.turns != 2 || v.views != 1 || v.puts != 1 || ojson.GetBytes(resp.Payload, "usage.total_tokens").Int() != 50 {
		t.Fatalf("%+v, err=%v body=%s", v, err, resp.Payload)
	}
}

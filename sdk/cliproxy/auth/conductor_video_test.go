package auth

import (
	"context"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type videoTestFailure struct {
	code     int
	uploaded bool
}

func (e videoTestFailure) Error() string         { return "video upstream error" }
func (e videoTestFailure) StatusCode() int       { return e.code }
func (e videoTestFailure) IsRequestScoped() bool { return e.uploaded }

type videoTestExecutor struct {
	issue7725UnauthorizedExecutor
	failure videoTestFailure
	calls   []string
}

func (e *videoTestExecutor) Upload(context.Context, []byte, string) (string, error) {
	return "video", nil
}
func (e *videoTestExecutor) View(context.Context, string, float64, float64, float64) ([]string, error) {
	panic("unexpected read")
}

func (e *videoTestExecutor) Execute(ctx context.Context, a *Auth, req core.Request, _ core.Options) (core.Response, error) {
	e.calls = append(e.calls, a.ID)
	if len(e.calls) == 1 {
		if e.failure.uploaded {
			body := []byte(`{"model":"video-retry-test","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","file_id":"file-test"}]}]}`)
			_, err := codexvideo.Run(ctx, body, e, func(payload []byte, turn *codexvideo.Turn) ([]byte, error) {
				if errPrepare := turn.Prepare(ctx, ojson.NewDoc(payload)); errPrepare != nil {
					return nil, errPrepare
				}
				return nil, e.failure
			})
			return core.Response{}, err
		}
		return core.Response{}, e.failure
	}
	return core.Response{Payload: []byte(`{}`)}, nil
}

func TestVideoCredentialRetryBoundary(t *testing.T) {
	for _, failure := range []videoTestFailure{{401, false}, {429, false}, {401, true}, {429, true}, {502, true}} {
		t.Run(fmt.Sprintf("code%d/uploaded%t", failure.code, failure.uploaded), func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetConfig(&config.Config{OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
				"codex": {{Status: 429, Match: []string{"Too Many Requests"}, Action: "continue"}},
			}})
			e := &videoTestExecutor{failure: failure}
			e.refreshedToken = "fresh"
			m.RegisterExecutor(e)
			const model = "video-retry-test"
			for _, id := range []string{"video-left", "video-right"} {
				a := &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": "old", "refresh_token": "test", "account_id": id}}
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, err := m.Register(t.Context(), a); err != nil {
					t.Fatal(err)
				}
			}
			_, err := m.Execute(codexvideo.WithFile(t.Context(), "file-test", []byte("control")), []string{"codex"}, core.Request{Model: model}, core.Options{})
			if failure.uploaded {
				if err == nil || len(e.calls) != 1 || e.refreshCalls != 0 {
					t.Fatalf("unsafe replay: calls=%v refresh=%d err=%v", e.calls, e.refreshCalls, err)
				}
			} else if err != nil || len(e.calls) != 2 || (failure.code == 401 && (e.refreshCalls != 1 || e.calls[0] != e.calls[1])) || (failure.code == 429 && e.calls[0] == e.calls[1]) {
				t.Fatalf("unexpected retry: calls=%v refresh=%d err=%v", e.calls, e.refreshCalls, err)
			}
		})
	}
}

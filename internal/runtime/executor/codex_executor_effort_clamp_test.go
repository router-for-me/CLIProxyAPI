package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestNormalizeCodexUpstreamReasoningEffortDoc(t *testing.T) {
	doc := ojson.NewDoc([]byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"persistent"},"input":["raw-item",{"type":"configuration_update","reasoning":{"effort":"ultra"}},{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"hi"}]}`))
	normalizeCodexUpstreamReasoningEffortDoc(doc)

	got := doc.Bytes()
	if top := ojson.GetBytes(got, "reasoning.effort").String(); top != "max" {
		t.Fatalf("reasoning.effort = %q, want max; body=%s", top, got)
	}
	if upd1 := ojson.GetBytes(got, "input.1.reasoning.effort").String(); upd1 != "max" {
		t.Fatalf("input.1.reasoning.effort = %q, want max; body=%s", upd1, got)
	}
	if upd2 := ojson.GetBytes(got, "input.2.reasoning.effort").String(); upd2 != "high" {
		t.Fatalf("input.2.reasoning.effort = %q, want high; body=%s", upd2, got)
	}
}

func TestCodexExecutorsClampClientOnlyReasoningEffortsBeforePayloadOverride(t *testing.T) {
	const completed = `{"type":"response.completed","response":{"id":"resp_clamp","object":"response","status":"completed","model":"gpt-6.2-astra","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
	for _, mode := range []string{"http", "stream", "compact", "websocket", "websocket stream preparation"} {
		for _, tc := range []struct {
			name       string
			model      string
			body       string
			siwc       bool
			override   bool
			wantEffort string
			wantUpdate string
		}{
			{
				name:       "registered gpt-6.2-astra clamps ultra and persistent updates to max",
				model:      "gpt-6.2-astra",
				body:       `{"model":"gpt-6.2-astra","reasoning":{"effort":"ultra","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"persistent"}},{"role":"user","content":"hi"}]}`,
				wantEffort: "max",
				wantUpdate: "max",
			},
			{
				name:       "siwc collapses persistent configuration_update to top-level max",
				model:      "gpt-6.2-astra",
				body:       `{"model":"gpt-6.2-astra","reasoning":{"effort":"high","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"persistent"}},{"role":"user","content":"hi"}]}`,
				siwc:       true,
				wantEffort: "max",
			},
			{
				name:       "unregistered gpt-6.3-astra clamps persistent to max",
				model:      "gpt-6.3-astra",
				body:       `{"model":"gpt-6.3-astra","reasoning":{"effort":"persistent","summary":"auto"},"input":[{"role":"user","content":"hi"}]}`,
				wantEffort: "max",
			},
			{
				name:       "user payload override remains final",
				model:      "gpt-6.2-astra",
				body:       `{"model":"gpt-6.2-astra","reasoning":{"effort":"ultra","summary":"auto"},"input":[{"role":"user","content":"hi"}]}`,
				override:   true,
				wantEffort: "high",
			},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				captured := make(chan []byte, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if websocket.IsWebSocketUpgrade(r) {
						upgrader := websocket.Upgrader{}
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
							t.Errorf("read websocket: %v", errRead)
							return
						}
						captured <- body
						if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(completed)); errWrite != nil {
							t.Errorf("write websocket: %v", errWrite)
						}
						return
					}
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						t.Errorf("read request: %v", errRead)
						return
					}
					captured <- body
					if strings.HasSuffix(r.URL.Path, "/compact") {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"id":"resp_clamp","object":"response.compaction","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+completed+"\n\n")
				}))
				defer server.Close()

				cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}}
				if tc.override {
					protocol := "codex"
					if mode == "compact" {
						protocol = "openai-response"
					}
					cfg.Payload.Override = []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: tc.model, Protocol: protocol}},
						Params: map[string]any{"reasoning.effort": "high"},
					}}
				}
				var auth *cliproxyauth.Auth
				if tc.siwc {
					auth = codexSIWCAuthForUpdateTest(server.URL)
				} else {
					auth = &cliproxyauth.Auth{
						ID:         "codex-clamp-auth",
						Provider:   "codex",
						Attributes: map[string]string{"base_url": server.URL},
						Metadata: map[string]any{
							"access_token": "oauth-access-token",
							"account_id":   "acct_clamp",
						},
					}
				}
				req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.body)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response")}
				exec := NewCodexExecutor(cfg)
				var err error
				switch mode {
				case "stream":
					var result *cliproxyexecutor.StreamResult
					result, err = exec.ExecuteStream(context.Background(), auth, req, opts)
					if err == nil {
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Errorf("stream chunk: %v", chunk.Err)
							}
						}
					}
				case "compact":
					opts.Alt = "responses/compact"
					_, err = exec.Execute(context.Background(), auth, req, opts)
				case "websocket":
					_, err = NewCodexWebsocketsExecutor(cfg).Execute(context.Background(), auth, req, opts)
				case "websocket stream preparation":
					prepared, errPrepare := NewCodexWebsocketsExecutor(cfg).prepareCodexWebsocketStream(context.Background(), auth, req, opts)
					err = errPrepare
					if err == nil {
						captured <- prepared.clientBody
					}
				default:
					_, err = exec.Execute(context.Background(), auth, req, opts)
				}
				if err != nil {
					t.Fatalf("execute %s: %v", mode, err)
				}

				body := <-captured
				if got := ojson.GetBytes(body, "reasoning.effort").String(); got != tc.wantEffort {
					t.Fatalf("upstream reasoning.effort = %q, want %q; body=%s", got, tc.wantEffort, body)
				}
				if tc.siwc {
					assertCodexSIWCUpdateStripped(t, body, tc.wantEffort)
				} else if tc.wantUpdate != "" {
					if got := ojson.GetBytes(body, "input.0.reasoning.effort").String(); got != tc.wantUpdate {
						t.Fatalf("upstream input.0.reasoning.effort = %q, want %q; body=%s", got, tc.wantUpdate, body)
					}
				}
			})
		}
	}
}

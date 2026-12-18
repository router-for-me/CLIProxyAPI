package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexDuplexLaterCredentialFailure(t *testing.T) {
	for _, kind := range []string{"error", "response.failed"} {
		for _, status := range []int{401, 403, 429} {
			for _, scenario := range []string{"idle", "active", "rejected_create"} {
				t.Run(fmt.Sprintf("%s/%d/%s", kind, status, scenario), func(t *testing.T) {
					queued := scenario != "idle"
					rejectedCreate := scenario == "rejected_create"
					var attempts atomic.Int32
					done := make(chan struct{})
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						defer close(done)
						attempts.Add(1)
						c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
						if err != nil {
							t.Error(err)
							return
						}
						defer func() { _ = c.Close() }()
						_ = c.SetReadDeadline(time.Now().Add(8 * time.Second))
						if _, _, err = c.ReadMessage(); err != nil {
							t.Error(err)
							return
						}
						write := func(p string) {
							if e := c.WriteMessage(websocket.TextMessage, []byte(p)); e != nil {
								t.Error(e)
							}
						}
						write(`{"type":"response.created","response":{"id":"started","output":[]}}`)
						if queued {
							if _, _, err = c.ReadMessage(); err != nil {
								t.Error(err)
								return
							}
						} else {
							write(`{"type":"response.completed","response":{"id":"started","output":[]}}`)
						}
						errorType := "authentication_error"
						if status == 403 {
							errorType = "permission_error"
						}
						if status == 429 {
							errorType = "usage_limit_reached"
						}
						errorBody := fmt.Sprintf(`{"type":%q,"status":%d,"message":"credential rejected","resets_in_seconds":3600}`, errorType, status)
						if kind == "error" {
							idField := ""
							if rejectedCreate {
								idField = `"response_id":"rejected",`
							}
							write(fmt.Sprintf(`{"type":"error",%s"status":%d,"headers":{"X-Request-Id":"later-rejection"},"error":%s}`, idField, status, errorBody))
						} else {
							failedID := "started"
							if rejectedCreate {
								failedID = "rejected"
							}
							write(fmt.Sprintf(`{"type":"response.failed","response":{"id":%q,"error":%s}}`, failedID, errorBody))
						}
						// The proxy must terminate this still-open socket on its own.
						_, _, _ = c.ReadMessage()
					}))
					defer upstream.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					input := make(chan core.WebsocketInput, 1)
					ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
					initialNative := kind == "error"
					wantNative := initialNative != rejectedCreate
					ctx = coreusage.WithCapturedIdentity(ctx, "client", "plugin:test:policy", initialNative)
					ctx = core.WithWebsocketTurnUsageAuthorizer(ctx, func([]byte) (*bool, []byte, error) {
						return new(!initialNative), nil, nil
					})
					cfg := &config.Config{}
					cfg.Codex.ResponseSteering = true
					cfg.CodexResponseSteering = true
					executor := NewCodexWebsocketsExecutor(cfg)
					executor.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
					manager := auth.NewManager(nil, &auth.FillFirstSelector{}, nil)
					manager.SetConfig(cfg)
					manager.SetRetryConfig(3, 30*time.Second, 0)
					manager.RegisterExecutor(executor)
					model := "later-credential-model"
					bad := &auth.Auth{ID: t.Name() + "-bad", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "test", "base_url": upstream.URL, "websockets": "true", "priority": "4"}}
					good := &auth.Auth{ID: t.Name() + "-good", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "unused", "base_url": upstream.URL, "websockets": "true", "priority": "3"}}
					for _, candidate := range []*auth.Auth{bad, good} {
						registry.GetGlobalRegistry().RegisterClient(candidate.ID, "codex", []*registry.ModelInfo{{ID: model}})
						t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(candidate.ID) })
						if _, err := manager.Register(ctx, candidate); err != nil {
							t.Fatal(err)
						}
					}
					req := core.Request{Model: model, Payload: []byte(`{"model":"later-credential-model","input":[]}`)}
					opts := core.Options{SourceFormat: translator.FromString("codex"), Metadata: map[string]any{
						core.ExecutionSessionMetadataKey: t.Name(),
						core.RequestedModelMetadataKey:   t.Name(),
					}}
					observed := 0
					opts.WebSocketResponseObserver = func(eventCtx context.Context, event core.WebSocketResponseEvent) {
						if event.EventType == kind {
							observed++
							if got, ok := coreusage.IsNativeKeyFromContext(eventCtx); !ok || got != wantNative {
								t.Errorf("observer native key = %v (set=%v), want %v", got, ok, wantNative)
							}
						}
					}
					capture := &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 2)}
					coreusage.RegisterNamedPlugin(t.Name(), capture)
					t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{}) })
					before := time.Now()
					result, err := manager.ExecuteStream(ctx, []string{"codex"}, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					payloadSeen, terminalSeen := false, false
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							terminalSeen = true
							var coded interface{ StatusCode() int }
							if !errors.As(chunk.Err, &coded) || coded.StatusCode() != status {
								t.Errorf("terminal classification lost: %v", chunk.Err)
							}
							var scoped interface{ IsRequestScoped() bool }
							if errors.As(chunk.Err, &scoped) && scoped.IsRequestScoped() {
								t.Error("credential failure became request-scoped")
							}
							if !payloadSeen {
								t.Error("original failure not forwarded before terminal error")
							}
							continue
						}
						event := ojson.GetBytes(chunk.Payload, "type").String()
						if event == "response.created" && queued {
							input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","input":[]}`)}
						}
						if event == kind {
							payloadSeen = true
							if !chunk.PairedTerminalError {
								t.Error("credential failure payload lost its paired terminal error marker")
							}
							if rejectedCreate && (chunk.NativeKeyUsage == nil || *chunk.NativeKeyUsage != wantNative) {
								t.Errorf("rejected create chunk did not carry native key = %v", wantNative)
							}
						}
					}
					if observed != 1 {
						t.Errorf("observed %d failure events, want 1", observed)
					}
					if queued {
						record := capture.await(t)
						if !record.Failed || record.IsNativeKey != wantNative {
							t.Errorf("usage failed=%t native key=%t, want true, %t", record.Failed, record.IsNativeKey, wantNative)
						}
						if rejectedCreate {
							interrupted := capture.await(t)
							if !interrupted.Failed || interrupted.IsNativeKey != initialNative || interrupted.RequestID == record.RequestID {
								t.Error("interrupted response did not retain its own failure record and native key status")
							}
						}
					}
					if !payloadSeen || !terminalSeen {
						t.Errorf("failure payload=%t terminal=%t", payloadSeen, terminalSeen)
					}
					current, _ := manager.GetByID(bad.ID)
					state := current.ModelStates[model]
					if state == nil || state.LastError == nil || state.LastError.HTTPStatus != status || !state.Unavailable {
						t.Errorf("account failure not recorded: %+v", state)
					}
					if status == 429 && (current.Quota.Reason != "credential_quota" || current.Quota.NextRecoverAt.Before(before.Add(time.Hour))) {
						t.Errorf("quota scope or retry delay lost: %+v", current.Quota)
					}
					healthy, _ := manager.GetByID(good.ID)
					if healthy.Unavailable || healthy.LastError != nil {
						t.Error("unrelated healthy account changed")
					}
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Fatal("socket cleanup stalled")
					}
					if attempts.Load() != 1 {
						t.Fatalf("started response replayed across %d attempts", attempts.Load())
					}
				})
			}
		}
	}
}

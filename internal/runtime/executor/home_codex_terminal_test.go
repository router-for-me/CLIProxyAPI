package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type terminalCodexHomeDispatcher struct {
	auth  cliproxyauth.Auth
	calls atomic.Int32
}

func (*terminalCodexHomeDispatcher) HeartbeatOK() bool { return true }
func (d *terminalCodexHomeDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	d.calls.Add(1)
	return json.Marshal(d.auth)
}
func (*terminalCodexHomeDispatcher) AbortAmbiguousDispatch() {}

func TestHomeCodexTerminalStreamFailureUsesFreshDispatchOnNextRequest(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			return
		}
		if connections.Add(1) == 1 {
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "response-1"}})
			_ = conn.WriteJSON(map[string]any{"type": "error", "status": http.StatusBadGateway, "error": map[string]any{"message": "terminal failure"}})
		} else {
			_ = conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "response-2", "output": []any{}}})
		}
		for {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				return
			}
		}
	}))
	defer server.Close()

	dispatcher := &terminalCodexHomeDispatcher{auth: cliproxyauth.Auth{
		ID:       "home-codex",
		Provider: "codex",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(NewCodexWebsocketsExecutor(&config.Config{}))

	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
	opts := cliproxyexecutor.Options{
		Stream:         true,
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: "terminal-home-session",
		},
	}
	request := cliproxyexecutor.Request{Model: "gpt-5-codex", Payload: []byte(`{"model":"gpt-5-codex","input":[]}`)}

	first, errFirst := manager.ExecuteStream(ctx, []string{"codex"}, request, opts)
	if errFirst != nil {
		t.Fatalf("first ExecuteStream() error = %v", errFirst)
	}
	for range first.Chunks {
	}

	second, errSecond := manager.ExecuteStream(ctx, []string{"codex"}, request, opts)
	if errSecond != nil {
		t.Fatalf("second ExecuteStream() error = %v", errSecond)
	}
	for range second.Chunks {
	}
	if got := dispatcher.calls.Load(); got != 2 {
		t.Fatalf("Home RPOP calls = %d, want 2 after terminal failure", got)
	}
	if got := connections.Load(); got != 2 {
		t.Fatalf("websocket connections = %d, want 2", got)
	}

	manager.CloseExecutionSession("terminal-home-session")
}

func TestHomeCodexTerminalStreamFailureDeliversErrorWithoutRetry(t *testing.T) {
	cases := []struct {
		name      string
		terminal  map[string]any
		wantError int
	}{
		{
			name: "error_event_502",
			terminal: map[string]any{
				"type":   "error",
				"status": http.StatusBadGateway,
				"error":  map[string]any{"message": "terminal failure"},
			},
			wantError: http.StatusBadGateway,
		},
		{
			name: "response_failed_502",
			terminal: map[string]any{
				"type": "response.failed",
				"response": map[string]any{
					"id": "response-1",
					"error": map[string]any{
						"type":    "server_error",
						"code":    "server_error",
						"message": "terminal failure",
					},
				},
			},
			wantError: http.StatusBadGateway,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			var connections atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, errUpgrade := upgrader.Upgrade(w, r, nil)
				if errUpgrade != nil {
					t.Errorf("upgrade websocket: %v", errUpgrade)
					return
				}
				defer func() {
					if errClose := conn.Close(); errClose != nil {
						t.Logf("close server websocket: %v", errClose)
					}
				}()
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					return
				}
				if connections.Add(1) == 1 {
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "response-1"}})
					_ = conn.WriteJSON(tc.terminal)
					for {
						if _, _, errRead := conn.ReadMessage(); errRead != nil {
							return
						}
					}
				}
				_ = conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "response-2", "output": []any{}}})
				// Fail fast instead of waiting 5 minutes if a second request erroneously reuses connection 2.
				if _, _, errRead := conn.ReadMessage(); errRead == nil {
					t.Errorf("unexpected second request on reused connection 2")
				}
			}))
			defer server.Close()

			dispatcher := &terminalCodexHomeDispatcher{auth: cliproxyauth.Auth{
				ID:       "home-codex",
				Provider: "codex",
				Status:   cliproxyauth.StatusActive,
				Attributes: map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL,
				},
			}}
			registry := executionregistry.New()
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
			manager.PublishHomeDispatch(dispatcher, registry, 1)
			exec := NewCodexWebsocketsExecutor(&config.Config{})
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			manager.RegisterExecutor(exec)

			sessionID := "terminal-home-error-delivery-" + tc.name
			ctx, cancel := context.WithTimeout(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), 10*time.Second)
			defer cancel()
			opts := cliproxyexecutor.Options{
				Stream:         true,
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Metadata: map[string]any{
					cliproxyexecutor.ExecutionSessionMetadataKey: sessionID,
				},
			}
			request := cliproxyexecutor.Request{Model: "gpt-5-codex", Payload: []byte(`{"model":"gpt-5-codex","input":[]}`)}

			first, errFirst := manager.ExecuteStream(ctx, []string{"codex"}, request, opts)
			if errFirst != nil {
				t.Fatalf("first ExecuteStream() error = %v", errFirst)
			}
			var firstErr error
			var firstPayloads int
			for chunk := range first.Chunks {
				if len(chunk.Payload) > 0 {
					firstPayloads++
				}
				if chunk.Err != nil {
					firstErr = chunk.Err
				}
			}
			if firstPayloads == 0 {
				t.Fatal("first stream emitted 0 payloads, want response.created before terminal error")
			}
			if firstErr == nil {
				t.Fatal("first stream error = nil, want terminal upstream error chunk")
			}
			if statusErr, ok := firstErr.(interface{ StatusCode() int }); !ok || statusErr.StatusCode() != tc.wantError {
				t.Fatalf("first stream error = %v (type %T), want status %d", firstErr, firstErr, tc.wantError)
			}
			if got := dispatcher.calls.Load(); got != 1 {
				t.Fatalf("Home RPOP calls after first request = %d, want 1 (must not retry after response.created)", got)
			}
			if got := connections.Load(); got != 1 {
				t.Fatalf("websocket connections after first request = %d, want 1", got)
			}

			second, errSecond := manager.ExecuteStream(ctx, []string{"codex"}, request, opts)
			if errSecond != nil {
				t.Fatalf("second ExecuteStream() error = %v", errSecond)
			}
			var secondErr error
			for chunk := range second.Chunks {
				if chunk.Err != nil {
					secondErr = chunk.Err
				}
			}
			if secondErr != nil {
				t.Fatalf("second stream chunk error = %v, want nil", secondErr)
			}
			if got := dispatcher.calls.Load(); got != 2 {
				t.Fatalf("Home RPOP calls = %d, want 2 after terminal failure", got)
			}
			if got := connections.Load(); got != 2 {
				t.Fatalf("websocket connections = %d, want 2", got)
			}

			manager.CloseExecutionSession(sessionID)
			drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelDrain()
			if errDrain := registry.Drain(drainCtx); errDrain != nil {
				t.Fatalf("registry.Drain() error = %v", errDrain)
			}
		})
	}
}

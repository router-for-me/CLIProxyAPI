package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// TestResponsesInterruptInFlight verifies that a Codex response.interrupt sent while
// generation is running is forwarded unchanged to the current upstream socket, and that
// the same socket accepts the next response.create. Idle, malformed, and disabled-auth
// interrupts must fail locally without opening or writing that socket.
func TestResponsesInterruptInFlight(t *testing.T) {
	for _, steering := range []bool{false, true} {
		t.Run(fmt.Sprintf("steering_%t", steering), func(t *testing.T) {
			interrupt := []byte(`{"type":"response.interrupt","response_id":"r1","mode":"discard_partial_items","extension":"keep"}`)
			var connections atomic.Int32
			upstreamDone := make(chan struct{})
			var upstreamDoneOnce sync.Once
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				connections.Add(1)
				defer upstreamDoneOnce.Do(func() { close(upstreamDone) })
				c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if errUpgrade != nil {
					t.Errorf("upgrade upstream: %v", errUpgrade)
					return
				}
				defer func() { _ = c.Close() }()
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				read := func() []byte {
					_, payload, errRead := c.ReadMessage()
					if errRead != nil {
						t.Errorf("upstream read: %v", errRead)
					}
					return payload
				}
				write := func(payload string) {
					if errWrite := c.WriteMessage(websocket.TextMessage, []byte(payload)); errWrite != nil {
						t.Errorf("upstream write: %v", errWrite)
					}
				}
				if payload := read(); ojson.GetBytesNoCopy(payload, "type").String() != "response.create" {
					t.Errorf("expected response.create, got %s", payload)
					return
				}
				write(`{"type":"response.created","response":{"id":"r1"}}`)
				// Hold completion until the in-flight interrupt arrives unchanged.
				if payload := read(); !bytes.Equal(payload, interrupt) {
					t.Errorf("interrupt changed: %s", payload)
					return
				}
				write(`{"type":"response.incomplete","response":{"id":"r1","status":"incomplete","incomplete_details":{"reason":"interrupted"},"usage":{"output_tokens":7},"output":[]}}`)
				if payload := read(); ojson.GetBytesNoCopy(payload, "type").String() != "response.create" {
					t.Errorf("expected follow-up response.create, got %s", payload)
					return
				}
				write(`{"type":"response.created","response":{"id":"r2"}}`)
				write(`{"type":"response.completed","response":{"id":"r2","status":"completed","output":[]}}`)
				_, _, _ = c.ReadMessage()
			}))
			defer upstream.Close()

			cfg := &config.Config{}
			cfg.Codex.ResponseSteering = steering
			cfg.CodexResponseSteering = steering
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			authID := fmt.Sprintf("interrupt-%t", steering)
			model := "interrupt-model-" + authID
			_, errRegister := manager.Register(context.Background(), &coreauth.Auth{
				ID:       authID,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":    "test-key",
					"base_url":   upstream.URL,
					"websockets": "true",
				},
			})
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
			defer registry.GetGlobalRegistry().UnregisterClient(authID)

			handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
			router := gin.New()
			router.GET("/v1/responses", handler.ResponsesWebsocket)
			downstream := httptest.NewServer(router)
			defer downstream.Close()

			client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
			if errDial != nil {
				t.Fatal(errDial)
			}
			defer func() { _ = client.Close() }()
			_ = client.SetReadDeadline(time.Now().Add(8 * time.Second))
			send := func(payload []byte) {
				t.Helper()
				if errSend := client.WriteMessage(websocket.TextMessage, payload); errSend != nil {
					t.Fatal(errSend)
				}
			}
			expect := func(event string) {
				t.Helper()
				_, payload, errRead := client.ReadMessage()
				if errRead != nil {
					t.Fatal(errRead)
				}
				if got := ojson.GetBytesNoCopy(payload, "type").String(); got != event {
					t.Fatalf("expected %s, got %s", event, payload)
				}
			}

			send([]byte(`{"type":"response.interrupt"}`))
			expect("error")
			send(interrupt)
			expect("error")
			if connections.Load() != 0 {
				t.Fatal("idle interrupt opened an upstream connection")
			}

			send([]byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model)))
			expect("response.created")
			send([]byte(`{"type":"response.interrupt","response_id":42}`))
			expect("error")
			auth, _ := manager.GetByID(authID)
			auth.Disabled = true
			if _, errUpdate := manager.Update(context.Background(), auth); errUpdate != nil {
				t.Fatal(errUpdate)
			}
			send(interrupt)
			expect("error")
			auth.Disabled = false
			if _, errUpdate := manager.Update(context.Background(), auth); errUpdate != nil {
				t.Fatal(errUpdate)
			}
			send(interrupt)
			expect("response.incomplete")
			send([]byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"r1","input":[]}`, model)))
			expect("response.created")
			expect("response.completed")
			_ = client.Close()
			select {
			case <-upstreamDone:
			case <-time.After(5 * time.Second):
				t.Fatal("upstream did not close")
			}
			if got := connections.Load(); got != 1 {
				t.Fatalf("upstream connections=%d, want 1", got)
			}
		})
	}
}

type homeInterruptDispatcher struct{}

func (homeInterruptDispatcher) HeartbeatOK() bool { return true }

func (homeInterruptDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return json.Marshal(coreauth.Auth{
		ID:       "home-interrupt-auth",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"websockets": "true",
		},
	})
}

func (homeInterruptDispatcher) AbortAmbiguousDispatch() {}

// homeInterruptExecutor records whether an interrupt was accepted for a Home
// session credential that is not present in the global auth map.
type homeInterruptExecutor struct {
	mu          sync.Mutex
	metadata    []map[string]any
	interrupted [][]byte
	release     chan struct{}
	releaseOnce sync.Once
}

func (*homeInterruptExecutor) Identifier() string { return "codex" }

func (*homeInterruptExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *homeInterruptExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	e.metadata = append(e.metadata, maps.Clone(opts.Metadata))
	if e.release == nil {
		e.release = make(chan struct{})
	}
	release := e.release
	e.mu.Unlock()
	if lifecycle, ok := opts.ExecutionLifecycle.(interface{ Retain() }); ok {
		lifecycle.Retain()
	}
	chunks := make(chan coreexecutor.StreamChunk, 2)
	go func() {
		defer close(chunks)
		chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.created","response":{"id":"r1"}}`)}
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`)}
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (*homeInterruptExecutor) Refresh(context.Context, *coreauth.Auth) (*coreauth.Auth, error) {
	return nil, errors.New("not implemented")
}

func (*homeInterruptExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (*homeInterruptExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (e *homeInterruptExecutor) InterruptExecutionSession(ctx context.Context, sessionID string, payload []byte) error {
	if !coreexecutor.WebsocketAuthEnabled(ctx, "home-interrupt-auth") {
		return fmt.Errorf("websocket credential is no longer enabled")
	}
	e.mu.Lock()
	var want string
	if len(e.metadata) > 0 {
		want, _ = e.metadata[0][coreexecutor.ExecutionSessionMetadataKey].(string)
	}
	e.mu.Unlock()
	if want == "" || sessionID != want {
		return fmt.Errorf("interrupt session = %q, want %q", sessionID, want)
	}
	e.mu.Lock()
	e.interrupted = append(e.interrupted, bytes.Clone(payload))
	e.mu.Unlock()
	e.releaseOnce.Do(func() {
		if e.release != nil {
			close(e.release)
		}
	})
	return nil
}

type blockingHTTPInterruptExecutor struct {
	calls      atomic.Int32
	canceled   atomic.Bool
	canceledCh chan struct{}
	cancelOnce sync.Once
}

func (*blockingHTTPInterruptExecutor) Identifier() string { return "codex" }

func (*blockingHTTPInterruptExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *blockingHTTPInterruptExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	call := e.calls.Add(1)
	chunks := make(chan coreexecutor.StreamChunk, 2)
	if call == 1 {
		context.AfterFunc(ctx, func() {
			e.canceled.Store(true)
			e.cancelOnce.Do(func() {
				if e.canceledCh != nil {
					close(e.canceledCh)
				}
			})
		})
	}
	go func() {
		defer close(chunks)
		if call > 1 {
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.created","response":{"id":"r-http-2"}}`)}
			chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"r-http-2","status":"completed","output":[]}}`)}
			return
		}
		chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.created","response":{"id":"r-http"}}`)}
		<-ctx.Done()
		e.canceled.Store(true)
		e.cancelOnce.Do(func() {
			if e.canceledCh != nil {
				close(e.canceledCh)
			}
		})
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (*blockingHTTPInterruptExecutor) Refresh(context.Context, *coreauth.Auth) (*coreauth.Auth, error) {
	return nil, errors.New("not implemented")
}

func (*blockingHTTPInterruptExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (*blockingHTTPInterruptExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (*blockingHTTPInterruptExecutor) InterruptExecutionSession(context.Context, string, []byte) error {
	return coreexecutor.ErrNoActiveUpstreamWebsocket
}

type cancelOrderTimelineAppender struct {
	onAppend func(eventType string)
}

func (a cancelOrderTimelineAppender) Append(eventType string, _ []byte, _ time.Time) {
	if a.onAppend != nil {
		a.onAppend(eventType)
	}
}

func TestCompleteResponsesWebsocketLocalInterruptCancelsBeforeWritingIncomplete(t *testing.T) {
	canceled := false
	cancelCalledBeforeWrite := false
	timeline := cancelOrderTimelineAppender{
		onAppend: func(eventType string) {
			if eventType == "response" {
				cancelCalledBeforeWrite = canceled
			}
		},
	}
	_, _, _, _, _ = completeResponsesWebsocketLocalInterrupt(
		&responsesWebsocketWriter{},
		timeline,
		func(...any) { canceled = true },
		nil,
		[]byte(`{"type":"response.interrupt","response_id":"r-http"}`),
		nil,
		nil,
		nil,
	)
	if !cancelCalledBeforeWrite {
		t.Fatal("expected completeResponsesWebsocketLocalInterrupt to cancel upstream HTTP context before writing response.incomplete downstream")
	}
}

// TestResponsesInterruptStopsHTTPUpstream verifies that an in-flight interrupt
// cancels an HTTP upstream turn and lets the same socket continue.
func TestResponsesInterruptStopsHTTPUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &blockingHTTPInterruptExecutor{canceledCh: make(chan struct{})}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{})
	manager.RegisterExecutor(executor)
	const authID = "interrupt-http-auth"
	const model = "interrupt-http-model"
	_, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:         authID,
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "test-key"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	defer registry.GetGlobalRegistry().UnregisterClient(authID)

	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, manager))
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	defer downstream.Close()
	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if errSend := client.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errSend != nil {
		t.Fatal(errSend)
	}
	_, created, errRead := client.ReadMessage()
	if errRead != nil {
		t.Fatal(errRead)
	}
	if got := ojson.GetBytesNoCopy(created, "type").String(); got != "response.created" {
		t.Fatalf("expected response.created, got %s", created)
	}
	if errSend := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.interrupt","response_id":"r-http","mode":"discard_partial_items"}`)); errSend != nil {
		t.Fatal(errSend)
	}
	_, interrupted, errInterrupted := client.ReadMessage()
	if errInterrupted != nil {
		t.Fatal(errInterrupted)
	}
	if got := ojson.GetBytesNoCopy(interrupted, "type").String(); got != "response.incomplete" {
		t.Fatalf("expected response.incomplete, got %s", interrupted)
	}
	if got := ojson.GetBytesNoCopy(interrupted, "response.id").String(); got != "r-http" {
		t.Fatalf("interrupted response id = %q", got)
	}
	if got := ojson.GetBytesNoCopy(interrupted, "response.incomplete_details.reason").String(); got != "interrupted" {
		t.Fatalf("interrupt reason = %q, payload %s", got, interrupted)
	}
	select {
	case <-executor.canceledCh:
	case <-time.After(time.Second):
		t.Fatal("http upstream was not canceled")
	}
	if !executor.canceled.Load() {
		t.Fatal("http upstream was not canceled")
	}
	if errSend := client.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"r-http","input":[]}`, model))); errSend != nil {
		t.Fatal(errSend)
	}
	_, followCreated, errFollow := client.ReadMessage()
	if errFollow != nil {
		t.Fatal(errFollow)
	}
	if got := ojson.GetBytesNoCopy(followCreated, "type").String(); got != "response.created" {
		t.Fatalf("expected follow-up response.created, got %s", followCreated)
	}
	_, followDone, errDone := client.ReadMessage()
	if errDone != nil {
		t.Fatal(errDone)
	}
	if got := ojson.GetBytesNoCopy(followDone, "type").String(); got != "response.completed" {
		t.Fatalf("expected follow-up response.completed, got %s", followDone)
	}
}

func TestResponsesLateHTTPInterruptDoesNotAffectNextTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r%d\"}}\n\n", call)
		if call == 1 {
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"output\":[]}}\n\n")
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	const authID = "late-http-interrupt-auth"
	const model = "late-http-interrupt-model"
	_, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:         authID,
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "test-key", "base_url": upstream.URL},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	defer registry.GetGlobalRegistry().UnregisterClient(authID)

	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	defer downstream.Close()
	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() { _ = client.Close() }()
	if errDeadline := client.SetReadDeadline(time.Now().Add(5 * time.Second)); errDeadline != nil {
		t.Fatal(errDeadline)
	}
	send := func(payload string) {
		t.Helper()
		if errWrite := client.WriteMessage(websocket.TextMessage, []byte(payload)); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	expect := func(event, responseID string) {
		t.Helper()
		_, payload, errRead := client.ReadMessage()
		if errRead != nil {
			t.Fatal(errRead)
		}
		if ojson.GetBytesNoCopy(payload, "type").String() != event || ojson.GetBytesNoCopy(payload, "response.id").String() != responseID {
			t.Fatalf("expected %s for %q, got %s", event, responseID, payload)
		}
	}

	create := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model)
	const stale = `{"type":"response.interrupt","response_id":"r1"}`
	send(create)
	expect("response.created", "r1")
	expect("response.completed", "r1")

	send(stale)
	send(create)
	expect("response.created", "r2")
	send(stale)
	send(`{"type":"response.interrupt","response_id":"unknown"}`)
	expect("error", "")
	send(`{"type":"response.interrupt","response_id":"r2"}`)
	expect("response.incomplete", "r2")

	// A duplicate of a locally canceled response is harmless too. An unknown
	// interrupt gives the reader an ordered event we can use to check for it.
	send(`{"type":"response.interrupt","response_id":"r2"}`)
	send(`{"type":"response.interrupt","response_id":"unknown"}`)
	expect("error", "")
	send(create)
	expect("response.created", "r3")
}

// TestResponsesInterruptUsesHomeSessionAuth verifies that a credential staged only
// on the Home execution session can still authorize response.interrupt.
func TestResponsesInterruptUsesHomeSessionAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(homeInterruptDispatcher{}, executionregistry.New(), 1)
	executor := &homeInterruptExecutor{}
	manager.RegisterExecutor(executor)
	const authID = "home-interrupt-auth"
	const model = "home-interrupt-model"
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	defer registry.GetGlobalRegistry().UnregisterClient(authID)

	handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, manager))
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	defer downstream.Close()

	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(8 * time.Second))
	if errSend := client.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errSend != nil {
		t.Fatal(errSend)
	}
	_, payload, errRead := client.ReadMessage()
	if errRead != nil {
		t.Fatal(errRead)
	}
	if got := ojson.GetBytesNoCopy(payload, "type").String(); got != "response.created" {
		t.Fatalf("expected response.created, got %s", payload)
	}
	if _, ok := manager.GetByID(authID); ok {
		t.Fatal("home credential leaked into the global auth map")
	}
	executor.mu.Lock()
	if len(executor.metadata) != 1 {
		executor.mu.Unlock()
		t.Fatalf("executor calls = %d, want 1", len(executor.metadata))
	}
	sessionID, _ := executor.metadata[0][coreexecutor.ExecutionSessionMetadataKey].(string)
	executor.mu.Unlock()
	if _, ok := manager.GetExecutionSessionAuthByID(sessionID, authID); !ok {
		t.Fatal("home session auth was not staged")
	}

	interrupt := []byte(`{"type":"response.interrupt","response_id":"r1","mode":"discard_partial_items","extension":"keep"}`)
	if errSend := client.WriteMessage(websocket.TextMessage, interrupt); errSend != nil {
		t.Fatal(errSend)
	}
	_, completed, errCompleted := client.ReadMessage()
	if errCompleted != nil {
		t.Fatal(errCompleted)
	}
	if got := ojson.GetBytesNoCopy(completed, "type").String(); got != "response.completed" {
		t.Fatalf("expected response.completed after interrupt, got %s", completed)
	}
	executor.mu.Lock()
	gotInterrupt := append([][]byte(nil), executor.interrupted...)
	executor.mu.Unlock()
	if len(gotInterrupt) != 1 || !bytes.Equal(gotInterrupt[0], interrupt) {
		t.Fatalf("interrupt payload = %#v, want %s", gotInterrupt, interrupt)
	}
	if errSend := client.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errSend != nil {
		t.Fatal(errSend)
	}
	_, followCreated, errFollow := client.ReadMessage()
	if errFollow != nil {
		t.Fatal(errFollow)
	}
	if got := ojson.GetBytesNoCopy(followCreated, "type").String(); got != "response.created" {
		t.Fatalf("expected follow-up response.created, got %s", followCreated)
	}
	_, followDone, errDone := client.ReadMessage()
	if errDone != nil {
		t.Fatal(errDone)
	}
	if got := ojson.GetBytesNoCopy(followDone, "type").String(); got != "response.completed" {
		t.Fatalf("expected follow-up response.completed, got %s", followDone)
	}
}

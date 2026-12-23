package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// idleCloseRace, when racing, pauses the second create after it picked its upstream connection,
// closes that connection as idle, and holds the reader before it notifies the downstream socket.
type idleCloseRace struct {
	*CodexWebsocketsExecutor
	racing   bool
	calls    atomic.Int32
	armed    atomic.Bool
	once     sync.Once
	timedOut atomic.Bool
	teardown func()
	reached  chan struct{}
	release  chan struct{}
}

func (r *idleCloseRace) Levels() []log.Level { return []log.Level{log.InfoLevel} }

func (r *idleCloseRace) Fire(entry *log.Entry) error {
	if r.armed.Load() && strings.Contains(entry.Message, "upstream disconnected") && strings.Contains(entry.Message, "reason=upstream_disconnected") {
		r.once.Do(func() {
			close(r.reached)
			<-r.release
		})
	}
	return nil
}

func (r *idleCloseRace) closeIdle() {
	r.armed.Store(true)
	r.teardown()
	select {
	case <-r.reached:
	case <-time.After(5 * time.Second):
		r.timedOut.Store(true)
	}
}

// idleCloseFixture is one downstream client on the real handler and executor. teardown ends its
// first upstream connection.
type idleCloseFixture struct {
	*idleCloseRace
	client      *websocket.Conn
	connections atomic.Int32
	creates     atomic.Int32 // received upstream, over all connections
	holdFirst   atomic.Bool  // leave the first connection's response unfinished
	recorded    chan []*interfaces.ErrorMessage
	releaseOnce sync.Once
}

type idleCloseRaceLifecycle struct{ end func() }

func (l *idleCloseRaceLifecycle) Bind(func() error) error { return nil }
func (l *idleCloseRaceLifecycle) End(reason string) {
	if reason == "target_replaced" && l.end != nil {
		l.end()
	}
}

func (r *idleCloseRace) ForAPIKey() auth.ProviderExecutor { return r }

func (r *idleCloseRace) ExecuteStream(ctx context.Context, a *auth.Auth, req core.Request, opts core.Options) (*core.StreamResult, error) {
	if !r.racing {
		return r.CodexWebsocketsExecutor.ExecuteStream(ctx, a, req, opts)
	}
	call := r.calls.Add(1)
	if core.WebsocketInputFromContext(ctx) != nil {
		if call == 1 {
			ctx = core.WithWebsocketAuthCheck(ctx, func(string) bool {
				if r.armed.Load() {
					select {
					case <-r.reached:
					default:
						r.closeIdle()
					}
				}
				return true
			})
		}
	} else {
		lifecycle := &idleCloseRaceLifecycle{}
		if call == 1 {
			lifecycle.end = r.closeIdle
		}
		opts.ExecutionLifecycle = lifecycle
	}
	return r.CodexWebsocketsExecutor.ExecuteStream(ctx, a, req, opts)
}

// closeCode is the close frame teardown sends; 0 expires the read deadline instead.
func newIdleCloseFixture(t *testing.T, steering bool, closeCode int) *idleCloseFixture {
	t.Helper()
	cfg := &config.Config{}
	cfg.Codex.ResponseSteering = steering
	cfg.CodexResponseSteering = steering
	executor := NewCodexWebsocketsExecutor(cfg)
	executor.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	f := &idleCloseFixture{
		idleCloseRace: &idleCloseRace{CodexWebsocketsExecutor: executor, reached: make(chan struct{}), release: make(chan struct{})},
		recorded:      make(chan []*interfaces.ErrorMessage, 1),
	}
	closeUpstream := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Error(errUpgrade)
			return
		}
		defer func() { _ = c.Close() }()
		index := f.connections.Add(1)
		done := make(chan struct{})
		defer close(done)
		if index == 1 {
			go func() {
				select {
				case <-closeUpstream:
					_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(closeCode, ""), time.Now().Add(time.Second))
				case <-done:
				}
			}()
		}
		for {
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, _, errRead := c.ReadMessage(); errRead != nil {
				return
			}
			if f.creates.Add(1) > 1 && index == 1 {
				continue // the proxy stopped reading this socket
			}
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r1","output":[]}}`))
			if index == 1 && f.holdFirst.Load() {
				continue
			}
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r1","output":[]}}`))
		}
	}))
	t.Cleanup(upstream.Close)
	f.teardown = func() {
		if closeCode != 0 {
			close(closeUpstream)
			return
		}
		executor.store.mu.Lock()
		defer executor.store.mu.Unlock()
		for _, sess := range executor.store.sessions {
			sess.connMu.Lock()
			if sess.conn != nil {
				_ = sess.conn.UnderlyingConn().SetReadDeadline(time.Now().Add(-time.Second))
			}
			sess.connMu.Unlock()
		}
	}
	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	log.AddHook(f.idleCloseRace)

	manager := auth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(f.idleCloseRace)
	authID := "idle-race-" + strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	if _, errRegister := manager.Register(context.Background(), &auth.Auth{
		ID: authID, Provider: "codex", Status: auth.StatusActive,
		Attributes: map[string]string{"api_key": "key", "base_url": upstream.URL, "websockets": "true"},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: "idle-race-model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Next()
		value, _ := c.Get("API_RESPONSE_ERROR")
		apiErrors, _ := value.([]*interfaces.ErrorMessage)
		f.recorded <- apiErrors
	})
	router.GET("/v1/responses", openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	client, resp, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if errDial != nil {
		t.Fatal(errDial)
	}
	f.client = client
	t.Cleanup(func() { _ = client.Close() })
	t.Cleanup(f.releaseReader)
	return f
}

func (f *idleCloseFixture) releaseReader() { f.releaseOnce.Do(func() { close(f.release) }) }

func (f *idleCloseFixture) send(t *testing.T, eventID string) {
	t.Helper()
	if errWrite := f.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"`+eventID+`","model":"idle-race-model","input":[]}`)); errWrite != nil {
		t.Fatal(errWrite)
	}
}

func (f *idleCloseFixture) next(t *testing.T) (string, []byte) {
	t.Helper()
	_ = f.client.SetReadDeadline(time.Now().Add(8 * time.Second))
	_, p, errRead := f.client.ReadMessage()
	if errRead != nil {
		t.Fatalf("downstream socket closed: %v", errRead)
	}
	return ojson.GetBytesNoCopy(p, "type").String(), p
}

func (f *idleCloseFixture) complete(t *testing.T) {
	t.Helper()
	for {
		eventType, p := f.next(t)
		if eventType == "error" {
			t.Fatalf("unexpected error frame: %s", p)
		}
		if eventType == "response.completed" {
			return
		}
	}
}

func (f *idleCloseFixture) apiErrors(t *testing.T) []*interfaces.ErrorMessage {
	t.Helper()
	select {
	case apiErrors := <-f.recorded:
		return apiErrors
	case <-time.After(8 * time.Second):
		t.Fatal("handler did not return")
		return nil
	}
}

// An upstream close with no turn in flight ends the client socket, as before, but it is not an
// upstream failure: the session records no API error, so no error request log.
func TestCodexWebsocketIdleCloseIsNotAnError(t *testing.T) {
	for _, steering := range []bool{false, true} {
		for _, code := range []int{0, websocket.CloseNormalClosure, websocket.CloseServiceRestart} {
			t.Run(fmt.Sprintf("steering=%t/close=%d", steering, code), func(t *testing.T) {
				f := newIdleCloseFixture(t, steering, code)
				f.send(t, "first")
				f.complete(t)
				f.teardown()
				_ = f.client.SetReadDeadline(time.Now().Add(8 * time.Second))
				if _, p, errRead := f.client.ReadMessage(); errRead == nil {
					t.Fatalf("frame after idle close: %s", p)
				}
				for _, apiErr := range f.apiErrors(t) {
					t.Errorf("idle close recorded API error status=%d err=%v", apiErr.StatusCode, apiErr.Error)
				}
			})
		}
	}
}

// An upstream close while a response streams loses the turn: the client is told with the same
// turn-loss error a transport loss sends, keeps its socket, and its next create runs.
func TestCodexWebsocketInFlightCloseReportsTurnLoss(t *testing.T) {
	for _, code := range []int{websocket.CloseNormalClosure, websocket.CloseServiceRestart} {
		t.Run(fmt.Sprintf("close=%d", code), func(t *testing.T) {
			f := newIdleCloseFixture(t, false, code)
			f.holdFirst.Store(true)
			f.send(t, "first")
			if eventType, p := f.next(t); eventType != "response.created" {
				t.Fatalf("first create got %s", p)
			}
			f.teardown()
			if _, p := f.next(t); ojson.GetBytesNoCopy(p, "error.code").String() != "upstream_websocket_lost" {
				t.Fatalf("lost turn got %s", p)
			}
			f.send(t, "second")
			f.complete(t)
		})
	}
}

// A create that claims the upstream socket before the client is told about its idle close
// either runs on a new connection or is reported lost, and the client keeps its socket.
func TestCodexWebsocketCreateRacingIdleClose(t *testing.T) {
	for _, steering := range []bool{false, true} {
		for _, code := range []int{0, websocket.CloseNormalClosure} {
			t.Run(fmt.Sprintf("steering=%t/close=%d", steering, code), func(t *testing.T) {
				f := newIdleCloseFixture(t, steering, code)
				f.racing = true
				f.send(t, "first")
				f.complete(t)
				if steering {
					f.armed.Store(true)
				}
				f.send(t, "second")
				eventType, p := f.next(t)
				f.releaseReader()
				if code != 0 && !steering {
					// The write fails locally, so the create moves to a new connection.
					if eventType != "response.created" || f.connections.Load() != 2 {
						t.Fatalf("second create got %s on connection %d", p, f.connections.Load())
					}
					f.complete(t)
				} else if ojson.GetBytesNoCopy(p, "error.code").String() != "upstream_websocket_lost" || ojson.GetBytesNoCopy(p, "error.event_id").String() != "second" {
					t.Fatalf("second create got %s", p)
				}
				f.send(t, "third")
				f.complete(t)
				if f.timedOut.Load() {
					t.Fatal("upstream reader never reached the idle close")
				}
				wantCreates := int32(3)
				if code != 0 && steering {
					wantCreates = 2 // the second write failed locally
				}
				if got := f.creates.Load(); got != wantCreates {
					t.Fatalf("upstream received %d creates, want %d", got, wantCreates)
				}
				_ = f.client.Close()
				if lost := eventType == "error"; lost != (len(f.apiErrors(t)) > 0) {
					t.Fatalf("turn lost=%t but its API error record disagrees", lost)
				}
			})
		}
	}
}

// A slow client can leave the idle close queued until a follow-up create has failed to write.
// The write error then reports the loss, and the next continuation must still find it.
func TestCodexWebsocketWriteErrorClaimsQueuedIdleClose(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Error(errUpgrade)
			return
		}
		defer func() { _ = c.Close() }()
		_, _, _ = c.ReadMessage()
		// The client never reads the last frame before the close, so it blocks the stream.
		for _, payload := range []string{`{"type":"response.created","response":{"id":"r1"}}`, `{"type":"response.completed","response":{"id":"r1","output":[]}}`, `{"type":"codex.rate_limits"}`} {
			_ = c.WriteMessage(websocket.TextMessage, []byte(payload))
		}
		_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		_, _, _ = c.ReadMessage()
	}))
	defer upstream.Close()
	cfg := &config.Config{}
	cfg.Codex.ResponseSteering = true
	cfg.CodexResponseSteering = true
	exec := NewCodexWebsocketsExecutor(cfg)
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	const sessionID = "queued-idle-close"
	detached := make(chan struct{})
	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	defer log.StandardLogger().ReplaceHooks(previousHooks)
	released := make(chan struct{})
	close(released)
	log.AddHook(&disconnectLogBarrierHook{sessionID: sessionID, entered: detached, release: released})

	a := &auth.Auth{ID: "queued-idle-auth", Provider: "codex", Attributes: map[string]string{"api_key": "k", "base_url": upstream.URL, "websockets": "true"}}
	opts := core.Options{SourceFormat: translator.FormatOpenAIResponse, Metadata: map[string]any{core.ExecutionSessionMetadataKey: sessionID}}
	// The follow-up create's context ends once its write error is queued.
	writerCtx := make(chan context.Context, 1)
	opts.RequestAfterAuthInterceptor = func(ctx context.Context, _ core.RequestAfterAuthInterceptRequest) core.RequestAfterAuthInterceptResponse {
		writerCtx <- ctx
		return core.RequestAfterAuthInterceptResponse{}
	}
	ctx, cancel := context.WithTimeout(core.WithDownstreamWebsocket(context.Background()), 10*time.Second)
	defer cancel()
	input := make(chan core.WebsocketInput)
	stream, errStream := exec.ExecuteStream(core.WithWebsocketInput(ctx, input), a, core.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":[]}`)}, opts)
	if errStream != nil {
		t.Fatal(errStream)
	}
	for chunk := range stream.Chunks {
		if ojson.GetBytes(chunk.Payload, "type").String() == "response.completed" {
			break
		}
	}
	select {
	case <-detached:
	case <-ctx.Done():
		t.Fatal("the reader never recorded the idle close")
	}
	select {
	case input <- core.WebsocketInput{Payload: []byte(`{"type":"response.create","event_id":"second","model":"gpt-5.4","input":[]}`)}:
	case <-ctx.Done():
		t.Fatal("the second create was not accepted")
	}
	<-(<-writerCtx).Done()
	var errLost error
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			errLost = chunk.Err
		}
	}
	if !core.IsUpstreamWebsocketTurnError(errLost) {
		t.Fatalf("second create error = %v, want turn error", errLost)
	}
	_, errContinue := exec.ExecuteStream(core.WithRequiredUpstreamWebsocket(ctx), a, core.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","previous_response_id":"r1","input":[]}`)}, opts)
	var turnErr *core.UpstreamWebsocketTurnError
	if !errors.As(errContinue, &turnErr) || !turnErr.FullContextRequired {
		t.Fatalf("continuation error = %v, want full context required", errContinue)
	}
}

package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestResponsesWebsocketCodexDuplexQuotaFailoverReplays1012(t *testing.T) {
	gin.SetMode(gin.TestMode)

	resetAt := time.Now().Add(4 * time.Hour).Unix()
	usageLimitErrorFrame := fmt.Sprintf(
		`{"type":"error","status_code":429,"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"team","resets_at":%d,"resets_in_seconds":14400},"headers":{"X-Codex-Plan-Type":"team","X-Codex-Primary-Used-Percent":"100","X-Codex-Primary-Reset-At":"%d","X-Codex-Rate-Limit-Reached-Type":"workspace_owner_usage_limit_reached"}}`,
		resetAt, resetAt,
	)
	usageLimitFailedFrame := fmt.Sprintf(
		`{"type":"response.failed","response":{"id":"resp-2","error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"team","resets_at":%d,"resets_in_seconds":14400}}}`,
		resetAt,
	)

	newUpstream := func(t *testing.T, badFrame string, badTurn2Hits *atomic.Int32, goodHits *atomic.Int32) (*httptest.Server, *httptest.Server) {
		t.Helper()
		badUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade bad upstream: %v", err)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"bad-1","output":[]}}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"bad-1","output":[]}}`))
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			badTurn2Hits.Add(1)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(badFrame))
			_, _, _ = conn.ReadMessage()
		}))
		t.Cleanup(badUpstream.Close)

		goodUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade good upstream: %v", err)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			goodHits.Add(1)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"good-1","output":[]}}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"good-1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK_FROM_HEALTHY"}]}]}}`))
			_, _, _ = conn.ReadMessage()
		}))
		t.Cleanup(goodUpstream.Close)
		return badUpstream, goodUpstream
	}

	setupHandlerWithSelector := func(t *testing.T, model string, badURL, goodURL string, selector coreauth.Selector) (*coreauth.Manager, *httptest.Server, string) {
		t.Helper()
		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true
		if selector == nil {
			selector = &coreauth.FillFirstSelector{}
		}
		manager := coreauth.NewManager(nil, selector, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(1, 30*time.Second, 0)
		manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

		badID := "duplex-bad-" + strings.ReplaceAll(t.Name(), "/", "-")
		badAuth := &coreauth.Auth{
			ID:       badID,
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"api_key":    "bad-key",
				"base_url":   badURL,
				"websockets": "true",
				"priority":   "10",
			},
		}
		if _, err := manager.Register(context.Background(), badAuth); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(badID, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(badID) })

		if goodURL != "" {
			goodID := "duplex-good-" + strings.ReplaceAll(t.Name(), "/", "-")
			goodAuth := &coreauth.Auth{
				ID:       goodID,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":    "good-key",
					"base_url":   goodURL,
					"websockets": "true",
					"priority":   "5",
				},
			}
			if _, err := manager.Register(context.Background(), goodAuth); err != nil {
				t.Fatal(err)
			}
			registry.GetGlobalRegistry().RegisterClient(goodID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(goodID) })
		}

		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
		router := gin.New()
		router.GET("/v1/responses", h.ResponsesWebsocket)
		downstream := httptest.NewServer(router)
		t.Cleanup(downstream.Close)
		return manager, downstream, badID
	}
	setupHandler := func(t *testing.T, model string, badURL, goodURL string) (*coreauth.Manager, *httptest.Server, string) {
		return setupHandlerWithSelector(t, model, badURL, goodURL, &coreauth.FillFirstSelector{})
	}

	readUntilCompleted := func(t *testing.T, conn *websocket.Conn) []byte {
		t.Helper()
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("read before completed: %v", err)
			}
			if ojson.GetBytesNoCopy(frame, "type").String() == "response.completed" {
				return frame
			}
		}
	}

	for _, tc := range []struct {
		name  string
		frame string
	}{
		{name: "error_event_replays_1012_and_cools_down_bad_account", frame: usageLimitErrorFrame},
		{name: "response_failed_replays_1012_and_cools_down_bad_account", frame: usageLimitFailedFrame},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var badTurn2Hits, goodHits atomic.Int32
			badUpstream, goodUpstream := newUpstream(t, tc.frame, &badTurn2Hits, &goodHits)
			model := "codex-duplex-quota-failover-model"
			manager, downstream, badID := setupHandler(t, model, badUpstream.URL, goodUpstream.URL)
			wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

			conn1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				t.Fatalf("dial ws1: %v", err)
			}
			t.Cleanup(func() { _ = conn1.Close() })
			_ = conn1.SetReadDeadline(time.Now().Add(5 * time.Second))

			// Turn 1 completes on bad account and keeps duplex stream open.
			if err := conn1.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); err != nil {
				t.Fatalf("write turn 1: %v", err)
			}
			readUntilCompleted(t, conn1)

			// Turn 2 hits 429 usage_limit_reached on bad account.
			if err := conn1.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"bad-1","input":[]}`, model))); err != nil {
				t.Fatalf("write turn 2: %v", err)
			}
			_, frame2, errRead2 := conn1.ReadMessage()
			if errRead2 == nil {
				t.Fatalf("expected 1012 replay close without leaking usage_limit_reached frame, got frame: %s", frame2)
			}
			var closeErr *websocket.CloseError
			if !errors.As(errRead2, &closeErr) || closeErr.Code != websocket.CloseServiceRestart || closeErr.Text != wsHTTPReplayRequiredCloseReason {
				t.Fatalf("turn 2 close = %v, want %d %q", errRead2, websocket.CloseServiceRestart, wsHTTPReplayRequiredCloseReason)
			}

			// Bad account must already be cooled down synchronously before 1012 arrived.
			badState, ok := manager.GetByID(badID)
			if !ok || badState == nil {
				t.Fatalf("bad auth missing")
			}
			if !badState.Unavailable || badState.Quota.Reason != "credential_quota" || badState.Quota.NextRecoverAt.Before(time.Now().Add(3*time.Hour)) {
				t.Fatalf("bad auth not cooled down before 1012 close: unavailable=%v quota=%+v", badState.Unavailable, badState.Quota)
			}

			// Reconnect immediately (simulating Codex CLI replay) -> must route to healthy account.
			conn2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				t.Fatalf("dial ws2: %v", err)
			}
			t.Cleanup(func() { _ = conn2.Close() })
			_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
			if err := conn2.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); err != nil {
				t.Fatalf("write replay turn: %v", err)
			}
			completed := readUntilCompleted(t, conn2)
			if !strings.Contains(string(completed), "OK_FROM_HEALTHY") {
				t.Fatalf("replay response = %s, want OK_FROM_HEALTHY", completed)
			}
			if goodHits.Load() != 1 {
				t.Fatalf("goodHits = %d, want 1", goodHits.Load())
			}
		})
	}

	t.Run("exposes_429_when_no_alternative_account_available", func(t *testing.T) {
		var badTurn2Hits, goodHits atomic.Int32
		badUpstream, _ := newUpstream(t, usageLimitErrorFrame, &badTurn2Hits, &goodHits)
		model := "codex-duplex-quota-failover-model"
		_, downstream, _ := setupHandler(t, model, badUpstream.URL, "")
		wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

		conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

		if err := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); err != nil {
			t.Fatalf("write turn 1: %v", err)
		}
		readUntilCompleted(t, conn)

		if err := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"bad-1","input":[]}`, model))); err != nil {
			t.Fatalf("write turn 2: %v", err)
		}
		_, frame2, errRead2 := conn.ReadMessage()
		if errRead2 != nil {
			t.Fatalf("expected terminal 429 frame when no alternative exists, got err: %v", errRead2)
		}
		if got := ojson.GetBytesNoCopy(frame2, "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("frame2 error.type = %q, want usage_limit_reached: %s", got, frame2)
		}
	})

	t.Run("second_open_duplex_socket_on_same_account_also_replays_1012", func(t *testing.T) {
		var badTurn2Hits, goodHits atomic.Int32
		badUpstream, goodUpstream := newUpstream(t, usageLimitErrorFrame, &badTurn2Hits, &goodHits)
		model := "codex-duplex-quota-failover-concurrent-model"
		_, downstream, _ := setupHandler(t, model, badUpstream.URL, goodUpstream.URL)
		wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"

		// Open two concurrent duplex sockets on the same bad account.
		connA, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial connA: %v", err)
		}
		t.Cleanup(func() { _ = connA.Close() })
		_ = connA.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := connA.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); err != nil {
			t.Fatalf("write connA turn 1: %v", err)
		}
		readUntilCompleted(t, connA)

		connB, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial connB: %v", err)
		}
		t.Cleanup(func() { _ = connB.Close() })
		_ = connB.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := connB.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); err != nil {
			t.Fatalf("write connB turn 1: %v", err)
		}
		readUntilCompleted(t, connB)

		// Socket A hits 429 -> 1012.
		if err := connA.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"bad-1","input":[]}`, model))); err != nil {
			t.Fatalf("write connA turn 2: %v", err)
		}
		if _, frame, err := connA.ReadMessage(); err == nil || !websocket.IsCloseError(err, websocket.CloseServiceRestart) {
			t.Fatalf("connA turn 2: frame=%s err=%v, want 1012", frame, err)
		}

		// Socket B (still open on already-cooled bad account) hits 429 -> MUST ALSO replay 1012!
		if err := connB.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"bad-1","input":[]}`, model))); err != nil {
			t.Fatalf("write connB turn 2: %v", err)
		}
		if _, frame, err := connB.ReadMessage(); err == nil || !websocket.IsCloseError(err, websocket.CloseServiceRestart) {
			t.Fatalf("connB turn 2: frame=%s err=%v, want 1012", frame, err)
		}
	})

	t.Run("session_affinity_rebinds_after_1012_reconnect", func(t *testing.T) {
		var badTurn2Hits, goodHits atomic.Int32
		badUpstream, goodUpstream := newUpstream(t, usageLimitErrorFrame, &badTurn2Hits, &goodHits)
		model := "codex-duplex-quota-failover-model"
		selector := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
			Fallback: &coreauth.FillFirstSelector{},
			TTL:      4 * time.Hour,
		})
		t.Cleanup(selector.Stop)
		manager, downstream, badID := setupHandlerWithSelector(t, model, badUpstream.URL, goodUpstream.URL, selector)
		wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
		headers := http.Header{"session_id": {"session-duplex-failover-1"}}

		conn1, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
		if err != nil {
			t.Fatalf("dial conn1: %v", err)
		}
		t.Cleanup(func() { _ = conn1.Close() })
		_ = conn1.SetReadDeadline(time.Now().Add(5 * time.Second))

		if err := conn1.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"prompt_cache_key":"session-duplex-failover-1","input":[]}`, model))); err != nil {
			t.Fatalf("write turn 1: %v", err)
		}
		frame1 := readUntilCompleted(t, conn1)
		if got := ojson.GetBytesNoCopy(frame1, "response.id").String(); got != "bad-1" {
			t.Fatalf("turn 1 response.id = %q, want bad-1", got)
		}

		if err := conn1.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"prompt_cache_key":"session-duplex-failover-1","previous_response_id":"bad-1","input":[]}`, model))); err != nil {
			t.Fatalf("write turn 2: %v", err)
		}
		if _, frame2, err := conn1.ReadMessage(); err == nil || !websocket.IsCloseError(err, websocket.CloseServiceRestart) {
			t.Fatalf("turn 2: frame=%s err=%v, want 1012", frame2, err)
		}

		badAuth, ok := manager.GetByID(badID)
		if !ok || badAuth == nil || badAuth.ModelStates[model] == nil || !badAuth.ModelStates[model].Quota.Exceeded {
			t.Fatalf("expected %s to be in quota cooldown before reconnect", badID)
		}

		// Reconnect with the same session_id and prompt_cache_key; affinity must rebind to the healthy account.
		conn2, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
		if err != nil {
			t.Fatalf("dial conn2: %v", err)
		}
		t.Cleanup(func() { _ = conn2.Close() })
		_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := conn2.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"prompt_cache_key":"session-duplex-failover-1","input":[]}`, model))); err != nil {
			t.Fatalf("write reconnect turn: %v", err)
		}
		frame3 := readUntilCompleted(t, conn2)
		if got := ojson.GetBytesNoCopy(frame3, "response.id").String(); got != "good-1" {
			t.Fatalf("reconnect response.id = %q, want good-1", got)
		}
		if got := goodHits.Load(); got != 1 {
			t.Fatalf("goodHits = %d, want 1", got)
		}
	})
}

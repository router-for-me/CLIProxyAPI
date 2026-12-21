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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestResponsesWebsocketCodexDuplexQuotaFailoverReplays1012(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		authPrimaryToken  = "duplex-token-primary"
		authBackupToken   = "duplex-token-backup"
		resetsInSeconds   = 7200
		turn1ResponseID   = "resp_duplex_turn1"
		turn2ReplayRespID = "resp_duplex_turn2_backup"
	)

	newAuthPool := func(t *testing.T, model, upstreamURL string, withBackup bool) (*coreauth.Manager, *OpenAIResponsesAPIHandler, string, string) {
		t.Helper()
		cfg := &config.Config{}
		cfg.Codex.ResponseSteering = true
		cfg.CodexResponseSteering = true

		manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		manager.SetConfig(cfg)
		manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

		primaryID := t.Name() + "-primary"
		backupID := t.Name() + "-backup"
		registerAuth := func(id, token, priority string) {
			cred := &coreauth.Auth{
				ID:       id,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"base_url":   upstreamURL,
					"websockets": "true",
					"priority":   priority,
				},
				Metadata: map[string]any{
					"access_token": token,
				},
			}
			if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
				t.Fatalf("register %s: %v", id, errReg)
			}
			registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				registry.GetGlobalRegistry().UnregisterClient(id)
			})
		}
		registerAuth(primaryID, authPrimaryToken, "10")
		if withBackup {
			registerAuth(backupID, authBackupToken, "5")
		}
		handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
		return manager, handler, primaryID, backupID
	}

	failoverCases := []struct {
		name               string
		quotaFrame         string
		expectQuotaHorizon bool
	}{
		{
			name:               "error_usage_limit_reached",
			quotaFrame:         fmt.Sprintf(`{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":%d}}`, resetsInSeconds),
			expectQuotaHorizon: true,
		},
		{
			name:               "response_failed_usage_limit_reached",
			quotaFrame:         fmt.Sprintf(`{"type":"response.failed","response":{"id":"resp_duplex_failed","status":"failed","error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":%d}}}`, resetsInSeconds),
			expectQuotaHorizon: true,
		},
		{
			name:               "error_model_cooldown",
			quotaFrame:         `{"type":"error","status":429,"error":{"code":"model_cooldown","message":"model is cooling down"}}`,
			expectQuotaHorizon: false,
		},
		{
			name:               "response_failed_model_cooldown",
			quotaFrame:         `{"type":"response.failed","response":{"id":"resp_duplex_cooldown","status":"failed","error":{"code":"model_cooldown","message":"model is cooling down"}}}`,
			expectQuotaHorizon: false,
		},
		{
			name:               "error_code_usage_limit_reached",
			quotaFrame:         fmt.Sprintf(`{"type":"error","status":429,"error":{"code":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":%d}}`, resetsInSeconds),
			expectQuotaHorizon: true,
		},
		{
			name:               "response_failed_code_usage_limit_reached",
			quotaFrame:         fmt.Sprintf(`{"type":"response.failed","response":{"id":"resp_duplex_code_failed","status":"failed","error":{"code":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":%d}}}`, resetsInSeconds),
			expectQuotaHorizon: true,
		},
		{
			name:               "error_top_level_error_type_usage_limit_reached",
			quotaFrame:         fmt.Sprintf(`{"type":"error","status":429,"error_type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":%d}`, resetsInSeconds),
			expectQuotaHorizon: true,
		},
		{
			name:               "response_failed_top_level_code_model_cooldown",
			quotaFrame:         `{"type":"response.failed","code":"model_cooldown","message":"model is cooling down"}`,
			expectQuotaHorizon: false,
		},
		{
			name:               "error_subscription_sharing_usage_limit_exceeded",
			quotaFrame:         fmt.Sprintf(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"subscription_sharing_usage_limit_exceeded","message":"limit reached","resets_in_seconds":%d}}`, resetsInSeconds),
			expectQuotaHorizon: true,
		},
	}

	for _, tc := range failoverCases {
		t.Run(tc.name, func(t *testing.T) {
			model := "codex-duplex-quota-" + tc.name
			var primaryUpgrades atomic.Int32
			var backupUpgrades atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authHeader := r.Header.Get("Authorization")
				conn, errUpgrade := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
				if errUpgrade != nil {
					t.Errorf("upgrade upstream: %v", errUpgrade)
					return
				}
				defer func() {
					if errClose := conn.Close(); errClose != nil {
						t.Logf("close upstream conn: %v", errClose)
					}
				}()
				_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))

				if authHeader == "Bearer "+authPrimaryToken {
					primaryUpgrades.Add(1)
					// Turn 1 succeeds on primary duplex socket.
					if _, _, errRead := conn.ReadMessage(); errRead != nil {
						t.Errorf("primary read turn 1: %v", errRead)
						return
					}
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"`+turn1ResponseID+`","output":[]}}`)); errWrite != nil {
						t.Errorf("primary write turn 1 created: %v", errWrite)
						return
					}
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"`+turn1ResponseID+`","output":[]}}`)); errWrite != nil {
						t.Errorf("primary write turn 1 completed: %v", errWrite)
						return
					}
					// Turn 2 hits mid-session quota/cooldown error on the same duplex socket.
					if _, _, errRead := conn.ReadMessage(); errRead != nil {
						t.Errorf("primary read turn 2: %v", errRead)
						return
					}
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(tc.quotaFrame)); errWrite != nil {
						t.Errorf("primary write turn 2 quota frame: %v", errWrite)
						return
					}
					_, _, _ = conn.ReadMessage()
					return
				}

				if authHeader == "Bearer "+authBackupToken {
					backupUpgrades.Add(1)
					if _, _, errRead := conn.ReadMessage(); errRead != nil {
						t.Errorf("backup read replay turn: %v", errRead)
						return
					}
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"`+turn2ReplayRespID+`","output":[]}}`)); errWrite != nil {
						t.Errorf("backup write created: %v", errWrite)
						return
					}
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"`+turn2ReplayRespID+`","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered-on-backup"}]}]}}`)); errWrite != nil {
						t.Errorf("backup write completed: %v", errWrite)
						return
					}
					_, _, _ = conn.ReadMessage()
					return
				}

				t.Errorf("unexpected upstream Authorization header: %q", authHeader)
			}))
			defer upstream.Close()

			manager, handler, primaryID, _ := newAuthPool(t, model, upstream.URL, true)
			router := gin.New()
			router.GET("/v1/responses", handler.ResponsesWebsocket)
			downstream := httptest.NewServer(router)
			defer downstream.Close()

			wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
			conn1, _, errDial1 := websocket.DefaultDialer.Dial(wsURL, nil)
			if errDial1 != nil {
				t.Fatalf("dial downstream socket 1: %v", errDial1)
			}
			defer func() { _ = conn1.Close() }()
			_ = conn1.SetReadDeadline(time.Now().Add(8 * time.Second))

			// Turn 1 on fresh duplex socket.
			turn1Req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model)
			if errWrite := conn1.WriteMessage(websocket.TextMessage, []byte(turn1Req)); errWrite != nil {
				t.Fatalf("write turn 1: %v", errWrite)
			}
			for _, wantType := range []string{"response.created", "response.completed"} {
				_, frame, errRead := conn1.ReadMessage()
				if errRead != nil {
					t.Fatalf("read turn 1 %s: %v", wantType, errRead)
				}
				if got := ojson.GetBytesNoCopy(frame, "type").String(); got != wantType {
					t.Fatalf("turn 1 frame type = %q, want %q: %s", got, wantType, frame)
				}
			}

			// Turn 2 on the same duplex socket hits quota/cooldown 429.
			beforeQuota := time.Now()
			turn2Req := fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":%q,"input":[]}`, model, turn1ResponseID)
			if errWrite := conn1.WriteMessage(websocket.TextMessage, []byte(turn2Req)); errWrite != nil {
				t.Fatalf("write turn 2: %v", errWrite)
			}

			_, unexpectedFrame, errReadClose := conn1.ReadMessage()
			if errReadClose == nil {
				t.Fatalf("expected suppressed quota error and 1012 close, got frame: %s", unexpectedFrame)
			}
			var closeErr *websocket.CloseError
			if !errors.As(errReadClose, &closeErr) || closeErr.Code != websocket.CloseServiceRestart || closeErr.Text != wsHTTPReplayRequiredCloseReason {
				t.Fatalf("turn 2 close = %v, want %d %q", errReadClose, websocket.CloseServiceRestart, wsHTTPReplayRequiredCloseReason)
			}

			// Immediately upon receiving 1012, primary cooldown must already be recorded.
			primaryAuth, okAuth := manager.GetByID(primaryID)
			if !okAuth || primaryAuth == nil {
				t.Fatalf("primary auth %q not found", primaryID)
			}
			modelState := primaryAuth.ModelStates[model]
			if !primaryAuth.Unavailable && (modelState == nil || !modelState.Unavailable) {
				t.Fatalf("primary auth cooldown not synchronously recorded before 1012 close: auth.Unavailable=%v quota=%+v modelState=%+v", primaryAuth.Unavailable, primaryAuth.Quota, modelState)
			}
			if tc.expectQuotaHorizon {
				minRecover := beforeQuota.Add(time.Duration(resetsInSeconds-60) * time.Second)
				recoverAt := primaryAuth.Quota.NextRecoverAt
				if modelState != nil && modelState.Quota.NextRecoverAt.After(recoverAt) {
					recoverAt = modelState.Quota.NextRecoverAt
				}
				if recoverAt.Before(minRecover) {
					t.Fatalf("primary cooldown NextRecoverAt = %v, want >= %v", recoverAt, minRecover)
				}
			}

			// Immediate client reconnect must land on backup credential, never back on primary.
			conn2, _, errDial2 := websocket.DefaultDialer.Dial(wsURL, nil)
			if errDial2 != nil {
				t.Fatalf("dial downstream socket 2: %v", errDial2)
			}
			defer func() { _ = conn2.Close() }()
			_ = conn2.SetReadDeadline(time.Now().Add(8 * time.Second))

			replayReq := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model)
			if errWrite := conn2.WriteMessage(websocket.TextMessage, []byte(replayReq)); errWrite != nil {
				t.Fatalf("write replay request: %v", errWrite)
			}
			var completedFrame []byte
			for _, wantType := range []string{"response.created", "response.completed"} {
				_, frame, errRead := conn2.ReadMessage()
				if errRead != nil {
					t.Fatalf("read replay %s: %v", wantType, errRead)
				}
				if got := ojson.GetBytesNoCopy(frame, "type").String(); got != wantType {
					t.Fatalf("replay frame type = %q, want %q: %s", got, wantType, frame)
				}
				completedFrame = frame
			}
			if got := ojson.GetBytesNoCopy(completedFrame, "response.id").String(); got != turn2ReplayRespID {
				t.Fatalf("replay response.id = %q, want %q", got, turn2ReplayRespID)
			}
			if got := primaryUpgrades.Load(); got != 1 {
				t.Fatalf("primary upstream upgrades = %d, want 1 (reconnect must not reuse cooled primary)", got)
			}
			if got := backupUpgrades.Load(); got != 1 {
				t.Fatalf("backup upstream upgrades = %d, want 1", got)
			}
		})
	}

	t.Run("single_credential_exposes_terminal_429", func(t *testing.T) {
		model := "codex-duplex-quota-single"
		quotaFrame := fmt.Sprintf(`{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":%d}}`, resetsInSeconds)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, errUpgrade := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade upstream: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read turn 1: %v", errRead)
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"`+turn1ResponseID+`","output":[]}}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"`+turn1ResponseID+`","output":[]}}`))
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("read turn 2: %v", errRead)
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(quotaFrame))
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		manager, handler, primaryID, _ := newAuthPool(t, model, upstream.URL, false)
		router := gin.New()
		router.GET("/v1/responses", handler.ResponsesWebsocket)
		downstream := httptest.NewServer(router)
		defer downstream.Close()

		wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
		conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
		if errDial != nil {
			t.Fatalf("dial downstream: %v", errDial)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))

		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
			t.Fatalf("write turn 1: %v", errWrite)
		}
		for i := 0; i < 2; i++ {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Fatalf("read turn 1 frame %d: %v", i, errRead)
			}
		}

		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":%q,"input":[]}`, model, turn1ResponseID))); errWrite != nil {
			t.Fatalf("write turn 2: %v", errWrite)
		}
		_, errFrame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("expected exposed terminal 429 error frame when no alternative exists, got error: %v", errRead)
		}
		if got := ojson.GetBytesNoCopy(errFrame, "type").String(); got != wsEventTypeError {
			t.Fatalf("error frame type = %q, want %q: %s", got, wsEventTypeError, errFrame)
		}
		if got := ojson.GetBytesNoCopy(errFrame, "status").Int(); got != http.StatusTooManyRequests {
			t.Fatalf("error frame status = %d, want 429: %s", got, errFrame)
		}
		if got := ojson.GetBytesNoCopy(errFrame, "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("error frame error.type = %q, want usage_limit_reached: %s", got, errFrame)
		}
		if _, extraFrame, errClose := conn.ReadMessage(); errClose == nil {
			t.Fatalf("expected socket close after terminal 429 frame, got: %s", extraFrame)
		}
		primaryAuth, okAuth := manager.GetByID(primaryID)
		if !okAuth || primaryAuth == nil {
			t.Fatalf("primary auth %q not found", primaryID)
		}
		modelState := primaryAuth.ModelStates[model]
		if !primaryAuth.Unavailable && (modelState == nil || !modelState.Unavailable) {
			t.Fatalf("single credential cooldown was not recorded: auth.Unavailable=%v modelState=%+v", primaryAuth.Unavailable, modelState)
		}
	})

	t.Run("non_quota_client_revocation_401_preserved", func(t *testing.T) {
		model := "codex-duplex-quota-client-401"
		var upstreamCreates atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, errUpgrade := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade upstream: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			for {
				_, _, errRead := conn.ReadMessage()
				if errRead != nil {
					return
				}
				n := upstreamCreates.Add(1)
				respID := fmt.Sprintf("resp_client_401_%d", n)
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"`+respID+`","output":[]}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"`+respID+`","output":[]}}`))
			}
		}))
		defer upstream.Close()

		manager, handler, primaryID, _ := newAuthPool(t, model, upstream.URL, true)
		accessProvider := &revocableWebsocketAccessProvider{}
		accessMgr := sdkaccess.NewManager()
		accessMgr.SetProviders([]sdkaccess.Provider{accessProvider})
		handler.AccessManager = accessMgr

		router := gin.New()
		router.GET("/v1/responses", handler.ResponsesWebsocket)
		downstream := httptest.NewServer(router)
		defer downstream.Close()

		wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
		headers := http.Header{"Authorization": []string{"Bearer key-1"}}
		conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, headers)
		if errDial != nil {
			t.Fatalf("dial downstream: %v", errDial)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))

		// Turn 1 succeeds.
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
			t.Fatalf("write turn 1: %v", errWrite)
		}
		for i := 0; i < 2; i++ {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Fatalf("read turn 1 frame %d: %v", i, errRead)
			}
		}

		// Rotate/invalidate client key so Turn 2 produces a 401 error on the duplex stream.
		accessProvider.rotated.Store(true)
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
			t.Fatalf("write turn 2: %v", errWrite)
		}
		_, errFrame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("expected preserved 401 error on duplex stream, got error: %v", errRead)
		}
		if got := ojson.GetBytesNoCopy(errFrame, "type").String(); got != wsEventTypeError {
			t.Fatalf("turn 2 frame type = %q, want %q: %s", got, wsEventTypeError, errFrame)
		}
		if got := ojson.GetBytesNoCopy(errFrame, "status").Int(); got != http.StatusUnauthorized {
			t.Fatalf("turn 2 frame status = %d, want 401: %s", got, errFrame)
		}

		// Duplex socket stays open and recovers once client key is valid again.
		accessProvider.rotated.Store(false)
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
			t.Fatalf("write turn 3: %v", errWrite)
		}
		for _, wantType := range []string{"response.created", "response.completed"} {
			_, frame, errRead3 := conn.ReadMessage()
			if errRead3 != nil {
				t.Fatalf("read turn 3 %s: %v", wantType, errRead3)
			}
			if got := ojson.GetBytesNoCopy(frame, "type").String(); got != wantType {
				t.Fatalf("turn 3 frame type = %q, want %q: %s", got, wantType, frame)
			}
		}
		if got := upstreamCreates.Load(); got != 2 {
			t.Fatalf("upstream creates = %d, want 2", got)
		}
		primaryAuth, _ := manager.GetByID(primaryID)
		if primaryAuth != nil && primaryAuth.Unavailable {
			t.Fatalf("client 401 unexpectedly cooled primary upstream credential")
		}
	})

	t.Run("non_terminating_client_structured_model_cooldown_preserved", func(t *testing.T) {
		model := "codex-duplex-quota-client-cooldown"
		var upstreamCreates atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, errUpgrade := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade upstream: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			for {
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					return
				}
				n := upstreamCreates.Add(1)
				respID := fmt.Sprintf("resp_client_cooldown_%d", n)
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"`+respID+`","output":[]}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"`+respID+`","output":[]}}`))
			}
		}))
		defer upstream.Close()

		manager, handler, primaryID, _ := newAuthPool(t, model, upstream.URL, true)
		accessProvider := &structuredCooldownAccessProvider{}
		accessMgr := sdkaccess.NewManager()
		accessMgr.SetProviders([]sdkaccess.Provider{accessProvider})
		handler.AccessManager = accessMgr

		router := gin.New()
		router.GET("/v1/responses", handler.ResponsesWebsocket)
		downstream := httptest.NewServer(router)
		defer downstream.Close()

		wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
		headers := http.Header{"Authorization": []string{"Bearer client-key"}}
		conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, headers)
		if errDial != nil {
			t.Fatalf("dial downstream: %v", errDial)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

		// Turn 1 succeeds on primary duplex socket.
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
			t.Fatalf("write turn 1: %v", errWrite)
		}
		for i := 0; i < 2; i++ {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Fatalf("read turn 1 frame %d: %v", i, errRead)
			}
		}

		// Turn 2 is rejected locally by the client access provider with a structured
		// model_cooldown JSON body. Because no paired StreamChunk.Err is emitted, the
		// forwarder must not block waiting on errs or trigger 1012 failover.
		accessProvider.denyCooldown.Store(true)
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
			t.Fatalf("write turn 2: %v", errWrite)
		}
		_, errFrame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("expected preserved client structured model_cooldown error without deadlock/1012, got error: %v", errRead)
		}
		if got := ojson.GetBytesNoCopy(errFrame, "type").String(); got != wsEventTypeError {
			t.Fatalf("turn 2 frame type = %q, want %q: %s", got, wsEventTypeError, errFrame)
		}
		if got := ojson.GetBytesNoCopy(errFrame, "error.code").String(); got != "model_cooldown" {
			t.Fatalf("turn 2 error.code = %q, want model_cooldown: %s", got, errFrame)
		}

		// Duplex socket remains open and serves Turn 3 once client access recovers.
		accessProvider.denyCooldown.Store(false)
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
			t.Fatalf("write turn 3: %v", errWrite)
		}
		for _, wantType := range []string{"response.created", "response.completed"} {
			_, frame, errRead3 := conn.ReadMessage()
			if errRead3 != nil {
				t.Fatalf("read turn 3 %s: %v", wantType, errRead3)
			}
			if got := ojson.GetBytesNoCopy(frame, "type").String(); got != wantType {
				t.Fatalf("turn 3 frame type = %q, want %q: %s", got, wantType, frame)
			}
		}
		if got := upstreamCreates.Load(); got != 2 {
			t.Fatalf("upstream creates = %d, want 2", got)
		}
		primaryAuth, _ := manager.GetByID(primaryID)
		if primaryAuth != nil && primaryAuth.Unavailable {
			t.Fatalf("client structured model_cooldown unexpectedly cooled primary upstream credential")
		}
	})

	t.Run("concurrent_local_model_cooldown_with_upstream_401_does_not_replay_1012", func(t *testing.T) {
		model := "codex-duplex-concurrent-local-cooldown-401"
		deniedCh := make(chan struct{}, 1)
		var backupDialed atomic.Int32

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer "+authBackupToken {
				backupDialed.Add(1)
			}
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade upstream websocket: %v", errUpgrade)
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

			if _, _, errRead1 := conn.ReadMessage(); errRead1 != nil {
				t.Errorf("upstream read turn 1: %v", errRead1)
				return
			}
			for _, frame := range []string{
				fmt.Sprintf(`{"type":"response.created","response":{"id":"%s","status":"in_progress","output":[]}}`, turn1ResponseID),
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"%s","status":"completed","output":[]}}`, turn1ResponseID),
			} {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
					t.Errorf("upstream write turn 1: %v", errWrite)
					return
				}
			}

			// As soon as the local access provider rejects turn 2 with model_cooldown,
			// emit a concurrent upstream 401 credential failure on the same socket.
			select {
			case <-deniedCh:
			case <-time.After(5 * time.Second):
				t.Error("timed out waiting for local access provider denial")
				return
			}
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":401,"error":{"type":"authentication_error","code":"invalid_api_key","message":"upstream token revoked"}}`)); errWrite != nil {
				t.Errorf("upstream write 401: %v", errWrite)
				return
			}
			_, _, _ = conn.ReadMessage()
		}))
		defer upstream.Close()

		manager, handler, primaryID, _ := newAuthPool(t, model, upstream.URL, true)
		accessProvider := &structuredCooldownAccessProvider{onDenied: func() {
			select {
			case deniedCh <- struct{}{}:
			default:
			}
		}}
		accessMgr := sdkaccess.NewManager()
		accessMgr.SetProviders([]sdkaccess.Provider{accessProvider})
		handler.AccessManager = accessMgr

		router := gin.New()
		router.GET("/v1/responses", handler.ResponsesWebsocket)
		server := httptest.NewServer(router)
		defer server.Close()

		wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
		headers := http.Header{"Authorization": []string{"Bearer client-key"}}
		conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, headers)
		if errDial != nil {
			t.Fatalf("dial proxy websocket: %v", errDial)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"role":"user","content":"turn1"}]}`, model))); errWrite != nil {
			t.Fatalf("write turn 1: %v", errWrite)
		}
		for _, wantType := range []string{"response.created", "response.completed"} {
			_, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("read turn 1 %s: %v", wantType, errRead)
			}
			if got := ojson.GetBytesNoCopy(frame, "type").String(); got != wantType {
				t.Fatalf("turn 1 frame type = %q, want %q: %s", got, wantType, frame)
			}
		}

		accessProvider.denyCooldown.Store(true)
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":%q,"input":[{"role":"user","content":"turn2"}]}`, model, turn1ResponseID))); errWrite != nil {
			t.Fatalf("write turn 2: %v", errWrite)
		}

		var sawUpstream401 bool
		for {
			_, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				var closeErr *websocket.CloseError
				if errors.As(errRead, &closeErr) && closeErr.Code == websocket.CloseServiceRestart {
					t.Fatalf("unexpected 1012 replay close during concurrent local model_cooldown + upstream 401: %v", closeErr)
				}
				break
			}
			if ojson.GetBytesNoCopy(frame, "error.code").String() == "invalid_api_key" {
				sawUpstream401 = true
			}
		}
		if !sawUpstream401 {
			t.Fatal("upstream 401 error frame was dropped instead of delivered to client")
		}
		if got := backupDialed.Load(); got != 0 {
			t.Fatalf("backup credential dialed %d times, want 0", got)
		}
		primaryAuth, ok := manager.GetByID(primaryID)
		if !ok || primaryAuth == nil {
			t.Fatalf("primary auth %q missing", primaryID)
		}
		state := primaryAuth.ModelStates[model]
		if state == nil || state.LastError == nil || state.LastError.HTTPStatus != http.StatusUnauthorized {
			t.Fatalf("primary model state = %+v, want recorded 401 upstream failure", state)
		}
	})
}

type structuredCooldownAccessProvider struct {
	denyCooldown atomic.Bool
	onDenied     func()
}

func (*structuredCooldownAccessProvider) Identifier() string { return "structured-cooldown-ws" }

func (p *structuredCooldownAccessProvider) Authenticate(_ context.Context, r *http.Request) (*sdkaccess.Result, *sdkaccess.AuthError) {
	if r == nil || r.Header.Get("Authorization") != "Bearer client-key" {
		return nil, sdkaccess.NewNoCredentialsError()
	}
	if p.denyCooldown.Load() {
		if p.onDenied != nil {
			p.onDenied()
		}
		return nil, sdkaccess.NewDeniedError(`{"error":{"code":"model_cooldown","message":"client quota cooling down"}}`, http.StatusTooManyRequests)
	}
	return &sdkaccess.Result{
		Provider:  p.Identifier(),
		Principal: "client-key",
	}, nil
}

func TestForwardResponsesWebsocketDuplexSuppressedQuotaWaitsForTerminalErrorBeforeCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		createdFrame = `{"type":"response.created","response":{"id":"r-wait"}}`
		quotaFrame   = `{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"exhausted","resets_in_seconds":3600}}`
	)

	t.Run("waits_for_errs_before_canceling_stream_context", func(t *testing.T) {
		var cancelCalls atomic.Int32
		terminalErr := &interfaces.ErrorMessage{
			StatusCode: http.StatusTooManyRequests,
			Error:      errors.New(`{"error":{"type":"usage_limit_reached","message":"exhausted","resets_in_seconds":3600}}`),
		}

		data := make(chan []byte)
		errCh := make(chan *interfaces.ErrorMessage, 1)
		forwardDone := make(chan struct{})
		serverErrCh := make(chan error, 1)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				serverErrCh <- errUpgrade
				return
			}
			defer func() { _ = conn.Close() }()

			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = r

			_, _, _, errMsg, errForward := (*OpenAIResponsesAPIHandler)(nil).forwardResponsesWebsocket(
				ctx,
				newResponsesWebsocketWriter(conn),
				func(...interface{}) { cancelCalls.Add(1) },
				data,
				errCh,
				newInMemoryWebsocketTimelineLog(),
				"session-duplex-wait-errs",
				responsesWebsocketForwardOptions{
					duplexStream: func() bool { return true },
					suppressError: func(msg *interfaces.ErrorMessage) bool {
						return msg != nil && isResponsesWebsocketQuotaOrCooldownError(msg.Error)
					},
				},
			)
			close(forwardDone)
			if errForward != nil {
				serverErrCh <- fmt.Errorf("errForward = %v, want nil", errForward)
				return
			}
			if errMsg != terminalErr {
				serverErrCh <- fmt.Errorf("errMsg = %v, want terminalErr from errs channel", errMsg)
				return
			}
			serverErrCh <- nil
		}))
		defer server.Close()

		wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
		conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
		if errDial != nil {
			t.Fatalf("dial websocket: %v", errDial)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

		// Deliver response.created first so downstream sees the initial turn frame.
		data <- []byte(createdFrame)
		if _, frame1, errRead1 := conn.ReadMessage(); errRead1 != nil {
			t.Fatalf("read response.created: %v", errRead1)
		} else if got := ojson.GetBytesNoCopy(frame1, "type").String(); got != "response.created" {
			t.Fatalf("frame1 type = %q, want response.created", got)
		}

		// Deliver the suppressed quota payload while keeping errCh open.
		data <- []byte(quotaFrame)

		// Sending another unbuffered chunk on data can only be consumed once
		// forwardResponsesWebsocket is actively waiting for errs (draining data)
		// without having canceled or returned yet.
		select {
		case data <- []byte(`{"type":"ignored.trailing"}`):
		case <-forwardDone:
			t.Fatalf("forwardResponsesWebsocket returned early (cancelCalls=%d) before terminal error arrived on errs", cancelCalls.Load())
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for forwardResponsesWebsocket to drain while awaiting errs")
		}
		if got := cancelCalls.Load(); got != 0 {
			t.Fatalf("cancelCalls = %d before terminal error arrived on errs, want 0", got)
		}

		// Now deliver the terminal error (representing completed synchronous cooldown recording).
		errCh <- terminalErr
		close(errCh)
		close(data)

		select {
		case <-forwardDone:
		case <-time.After(3 * time.Second):
			t.Fatal("forwardResponsesWebsocket did not return after terminal error arrived on errs")
		}
		if errServer := <-serverErrCh; errServer != nil {
			t.Fatalf("server error: %v", errServer)
		}
		if got := cancelCalls.Load(); got != 1 {
			t.Fatalf("cancelCalls = %d after terminal error, want 1", got)
		}
	})

	t.Run("exits_promptly_if_client_context_cancels_while_waiting", func(t *testing.T) {
		var cancelCalls atomic.Int32
		reqCtx, cancelReq := context.WithCancelCause(context.Background())
		defer cancelReq(nil)

		data := make(chan []byte)
		errCh := make(chan *interfaces.ErrorMessage)
		done := make(chan error, 1)

		go func() {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil).WithContext(reqCtx)
			_, _, _, _, errForward := (*OpenAIResponsesAPIHandler)(nil).forwardResponsesWebsocket(
				ctx,
				newResponsesWebsocketWriter(nil),
				func(...interface{}) { cancelCalls.Add(1) },
				data,
				errCh,
				nil,
				"session-duplex-wait-cancel",
				responsesWebsocketForwardOptions{
					duplexStream: func() bool { return true },
					suppressError: func(msg *interfaces.ErrorMessage) bool {
						return msg != nil && isResponsesWebsocketQuotaOrCooldownError(msg.Error)
					},
				},
			)
			done <- errForward
		}()

		data <- []byte(quotaFrame)
		select {
		case data <- []byte(`{"type":"ignored.trailing"}`):
		case errEarly := <-done:
			t.Fatalf("forwardResponsesWebsocket returned early (%v) before context cancellation", errEarly)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out entering wait loop")
		}

		cancelReq(context.Canceled)
		select {
		case errForward := <-done:
			if !errors.Is(errForward, context.Canceled) {
				t.Fatalf("errForward = %v, want context.Canceled", errForward)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("forwardResponsesWebsocket hung after request context cancellation")
		}
		if got := cancelCalls.Load(); got != 1 {
			t.Fatalf("cancelCalls = %d, want 1", got)
		}
	})

	t.Run("frame_bound_tracker_prevents_concurrent_local_model_cooldown_misclassification", func(t *testing.T) {
		const (
			localCooldownFrame = `{"type":"error","status":429,"error":{"code":"model_cooldown","message":"client quota cooling down"}}`
			upstream401Frame   = `{"type":"error","status":401,"error":{"type":"authentication_error","code":"invalid_api_key","message":"upstream token revoked"}}`
		)

		trackerCtx := cliproxyexecutor.WithDuplexWebsocketTerminalErrorTracker(context.Background())
		// Pre-record all three chunks before the forwarder classifies chunk 2,
		// reproducing the worst-case interleaving where chunk 3 (an upstream 401
		// terminal error) has already marked the tracker while chunk 2 (a local
		// non-terminating model_cooldown error) is still in flight.
		cliproxyexecutor.RecordDuplexWebsocketDataChunk(trackerCtx, false) // chunk 1: response.created
		cliproxyexecutor.RecordDuplexWebsocketDataChunk(trackerCtx, false) // chunk 2: local model_cooldown
		cliproxyexecutor.RecordDuplexWebsocketDataChunk(trackerCtx, true)  // chunk 3: upstream 401 paired with errs

		upstreamErr := &interfaces.ErrorMessage{
			StatusCode: http.StatusUnauthorized,
			Error:      errors.New(`{"error":{"type":"authentication_error","code":"invalid_api_key","message":"upstream token revoked"}}`),
		}
		var suppressCalls atomic.Int32
		data := make(chan []byte)
		errCh := make(chan *interfaces.ErrorMessage, 1)
		serverErrCh := make(chan error, 1)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				serverErrCh <- errUpgrade
				return
			}
			defer func() { _ = conn.Close() }()

			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = r

			handler := &OpenAIResponsesAPIHandler{BaseAPIHandler: &handlers.BaseAPIHandler{}}
			_, _, _, errMsg, _ := handler.forwardResponsesWebsocket(
				ctx,
				newResponsesWebsocketWriter(conn),
				func(...interface{}) {},
				data,
				errCh,
				newInMemoryWebsocketTimelineLog(),
				"session-duplex-frame-bound",
				responsesWebsocketForwardOptions{
					duplexStream: func() bool { return true },
					duplexTerminalErrorChunk: func(chunkSeq uint64) bool {
						return cliproxyexecutor.IsDuplexWebsocketTerminalErrorChunk(trackerCtx, chunkSeq)
					},
					suppressError: func(msg *interfaces.ErrorMessage) bool {
						suppressCalls.Add(1)
						return msg != nil && isResponsesWebsocketQuotaOrCooldownError(msg.Error)
					},
				},
			)
			if errMsg != upstreamErr {
				serverErrCh <- fmt.Errorf("errMsg = %v, want upstreamErr", errMsg)
				return
			}
			serverErrCh <- nil
		}))
		defer server.Close()

		wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
		conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
		if errDial != nil {
			t.Fatalf("dial websocket: %v", errDial)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

		var gotFrames [][]byte
		for _, frameOut := range []string{createdFrame, localCooldownFrame, upstream401Frame} {
			data <- []byte(frameOut)
			_, frameIn, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("read frame %d: %v", len(gotFrames)+1, errRead)
			}
			gotFrames = append(gotFrames, frameIn)
		}
		errCh <- upstreamErr
		close(errCh)
		close(data)

		if errServer := <-serverErrCh; errServer != nil {
			t.Fatalf("server error: %v", errServer)
		}
		if got := ojson.GetBytesNoCopy(gotFrames[0], "type").String(); got != "response.created" {
			t.Fatalf("frame[0] type = %q, want response.created", got)
		}
		if got := ojson.GetBytesNoCopy(gotFrames[1], "error.code").String(); got != "model_cooldown" {
			t.Fatalf("frame[1] error.code = %q, want model_cooldown: %s", got, gotFrames[1])
		}
		if got := ojson.GetBytesNoCopy(gotFrames[2], "error.code").String(); got != "invalid_api_key" {
			t.Fatalf("frame[2] error.code = %q, want invalid_api_key: %s", got, gotFrames[2])
		}
		if got := suppressCalls.Load(); got != 1 {
			t.Fatalf("suppressCalls = %d, want 1 (only terminal handleErr for 401, never for local model_cooldown)", got)
		}
	})
}

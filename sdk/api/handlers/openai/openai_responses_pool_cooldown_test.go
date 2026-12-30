package openai

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type issue9365Upstream429 struct {
	body       string
	retryAfter time.Duration
}

func (e issue9365Upstream429) Error() string              { return e.body }
func (e issue9365Upstream429) StatusCode() int            { return http.StatusTooManyRequests }
func (e issue9365Upstream429) RetryAfter() *time.Duration { d := e.retryAfter; return &d }

type issue9365CodexMockExecutor struct {
	errFn func() error
}

func (e *issue9365CodexMockExecutor) Identifier() string { return "codex" }

func (e *issue9365CodexMockExecutor) Execute(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	coreexecutor.MarkUpstreamAttempt(ctx)
	return coreexecutor.Response{}, e.errFn()
}

func (e *issue9365CodexMockExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	coreexecutor.MarkUpstreamAttempt(ctx)
	return nil, e.errFn()
}

func (e *issue9365CodexMockExecutor) CountTokens(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	coreexecutor.MarkUpstreamAttempt(ctx)
	return coreexecutor.Response{}, e.errFn()
}

func (e *issue9365CodexMockExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue9365CodexMockExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestResponsesLastActiveCodexCredentialReportsEarliestPoolReset(t *testing.T) {
	gin.SetMode(gin.TestMode)

	shortReset := 8 * time.Minute
	longReset := 4*time.Hour + 45*time.Minute

	for _, tc := range []struct {
		name   string
		stream bool
	}{
		{name: "http_non_stream", stream: false},
		{name: "http_stream_pre_output", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "gpt-5.4-codex-9365-" + tc.name
			longDeadline := time.Now().Add(longReset)
			body429 := fmt.Sprintf(
				`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":%d}}`,
				longDeadline.Unix(),
				int64(longReset/time.Second),
			)

			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetRetryConfig(2, 30*time.Second, 0)
			manager.RegisterExecutor(&issue9365CodexMockExecutor{
				errFn: func() error {
					return issue9365Upstream429{body: body429, retryAfter: longReset}
				},
			})

			reg := registry.GetGlobalRegistry()
			for _, suffix := range []string{"a", "b"} {
				authID := "issue-9365-" + tc.name + "-" + suffix
				reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(authID) })
				if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
					ID:         authID,
					Provider:   "codex",
					Status:     coreauth.StatusActive,
					Attributes: map[string]string{"api_key": "key-" + suffix},
				}); errRegister != nil {
					t.Fatalf("register auth %s: %v", authID, errRegister)
				}
			}

			shortDeadline := time.Now().Add(shortReset)
			manager.MarkResult(context.Background(), coreauth.Result{
				AuthID:          "issue-9365-" + tc.name + "-a",
				Provider:        "codex",
				Model:           model,
				Success:         false,
				RetryAfter:      &shortReset,
				CredentialScope: true,
				Error:           &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "first credential cooling"},
			})

			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
			h := NewOpenAIResponsesAPIHandler(base)

			reqBody := fmt.Sprintf(`{"model":%q,"input":"hi","stream":%t}`, model, tc.stream)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(reqBody))
			c.Request.Header.Set("Content-Type", "application/json")

			h.Responses(c)

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429; body=%s", rec.Code, rec.Body.String())
			}
			respBody := rec.Body.Bytes()
			if gotType := ojson.GetBytesNoCopy(respBody, "error.type").String(); gotType != "usage_limit_reached" {
				t.Fatalf("error.type = %q, want usage_limit_reached; body=%s", gotType, respBody)
			}
			if gotPlan := ojson.GetBytesNoCopy(respBody, "error.plan_type").String(); gotPlan != "plus" {
				t.Fatalf("error.plan_type = %q, want plus; body=%s", gotPlan, respBody)
			}
			gotResetsAt := ojson.GetBytesNoCopy(respBody, "error.resets_at").Int()
			if gotResetsAt < shortDeadline.Unix()-10 || gotResetsAt > shortDeadline.Unix()+10 {
				t.Fatalf("error.resets_at = %d, want near %d (+/-10s); body=%s", gotResetsAt, shortDeadline.Unix(), respBody)
			}
			gotResetsIn := ojson.GetBytesNoCopy(respBody, "error.resets_in_seconds").Int()
			wantSec := int64(shortReset / time.Second)
			if gotResetsIn < wantSec-10 || gotResetsIn > wantSec+10 {
				t.Fatalf("error.resets_in_seconds = %d, want near %d (+/-10s); body=%s", gotResetsIn, wantSec, respBody)
			}
			retryAfterHeader := rec.Header().Get("Retry-After")
			retryAfterSec, errParse := strconv.ParseInt(retryAfterHeader, 10, 64)
			if errParse != nil || retryAfterSec <= 0 {
				t.Fatalf("Retry-After = %q, want positive integer seconds", retryAfterHeader)
			}
			if diff := gotResetsIn - retryAfterSec; diff < -1 || diff > 1 {
				t.Fatalf("error.resets_in_seconds (%d) drifted from Retry-After (%d); body=%s", gotResetsIn, retryAfterSec, respBody)
			}
		})
	}

	t.Run("websocket_exhaustion_turn", func(t *testing.T) {
		model := "gpt-5.4-codex-9365-ws"
		longDeadline := time.Now().Add(longReset)
		early429Frame := fmt.Sprintf(
			`{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":%d}}`,
			longDeadline.Unix(),
			int64(longReset/time.Second),
		)

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Error(errUpgrade)
				return
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close upstream websocket: %v", errClose)
				}
			}()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(early429Frame))
		}))
		t.Cleanup(upstream.Close)

		cfg := &config.Config{
			DisableCooling:      false,
			RequestRetry:        0,
			MaxRetryCredentials: 2,
		}
		manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(cfg.RequestRetry, 0, cfg.MaxRetryCredentials)
		manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

		reg := registry.GetGlobalRegistry()
		for _, suffix := range []string{"a", "b"} {
			authID := "issue-9365-ws-" + suffix
			reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { reg.UnregisterClient(authID) })
			if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
				ID:       authID,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":    "key-" + suffix,
					"base_url":   upstream.URL,
					"websockets": "true",
				},
			}); errRegister != nil {
				t.Fatalf("register auth %s: %v", authID, errRegister)
			}
		}

		shortDeadline := time.Now().Add(shortReset)
		manager.MarkResult(context.Background(), coreauth.Result{
			AuthID:          "issue-9365-ws-a",
			Provider:        "codex",
			Model:           model,
			Success:         false,
			RetryAfter:      &shortReset,
			CredentialScope: true,
			Error:           &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "first credential cooling"},
		})

		base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
		h := NewOpenAIResponsesAPIHandler(base)
		router := gin.New()
		router.GET("/v1/responses", h.ResponsesWebsocket)
		downstream := httptest.NewServer(router)
		t.Cleanup(downstream.Close)

		wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
		conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
		if resp != nil && resp.Body != nil {
			defer func() {
				if errClose := resp.Body.Close(); errClose != nil {
					t.Logf("close websocket handshake body: %v", errClose)
				}
			}()
		}
		if errDial != nil {
			t.Fatalf("dial websocket: %v", errDial)
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil {
				t.Logf("close downstream websocket: %v", errClose)
			}
		}()

		reqFrame := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"hi"}]}`, model)
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(reqFrame)); errWrite != nil {
			t.Fatalf("write response.create: %v", errWrite)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, errFrame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read terminal 429 frame: %v", errRead)
		}
		if gotStatus := ojson.GetBytesNoCopy(errFrame, "status").Int(); gotStatus != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429; frame=%s", gotStatus, errFrame)
		}
		if gotType := ojson.GetBytesNoCopy(errFrame, "error.type").String(); gotType != "usage_limit_reached" {
			t.Fatalf("error.type = %q, want usage_limit_reached; frame=%s", gotType, errFrame)
		}
		gotResetsAt := ojson.GetBytesNoCopy(errFrame, "error.resets_at").Int()
		if gotResetsAt < shortDeadline.Unix()-10 || gotResetsAt > shortDeadline.Unix()+10 {
			t.Fatalf("error.resets_at = %d, want near %d (+/-10s); frame=%s", gotResetsAt, shortDeadline.Unix(), errFrame)
		}
		gotResetsIn := ojson.GetBytesNoCopy(errFrame, "error.resets_in_seconds").Int()
		wantSec := int64(shortReset / time.Second)
		if gotResetsIn < wantSec-10 || gotResetsIn > wantSec+10 {
			t.Fatalf("error.resets_in_seconds = %d, want near %d (+/-10s); frame=%s", gotResetsIn, wantSec, errFrame)
		}
		retryAfterHeader := ojson.GetBytesNoCopy(errFrame, "headers.Retry-After").String()
		retryAfterSec, errParse := strconv.ParseInt(retryAfterHeader, 10, 64)
		if errParse != nil || retryAfterSec <= 0 {
			t.Fatalf("headers.Retry-After = %q, want positive integer seconds; frame=%s", retryAfterHeader, errFrame)
		}
		if diff := gotResetsIn - retryAfterSec; diff < -1 || diff > 1 {
			t.Fatalf("error.resets_in_seconds (%d) drifted from headers.Retry-After (%d); frame=%s", gotResetsIn, retryAfterSec, errFrame)
		}
	})
}

func assertResponsesWebsocketPoolCooldownFrame(t *testing.T, errFrame []byte, wantDeadline time.Time, wantReset time.Duration) {
	t.Helper()
	if gotType := ojson.GetBytesNoCopy(errFrame, "type").String(); gotType != wsEventTypeError {
		t.Fatalf("type = %q, want %q; frame=%s", gotType, wsEventTypeError, errFrame)
	}
	if gotStatus := ojson.GetBytesNoCopy(errFrame, "status").Int(); gotStatus != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; frame=%s", gotStatus, errFrame)
	}
	if gotErrType := ojson.GetBytesNoCopy(errFrame, "error.type").String(); gotErrType != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached; frame=%s", gotErrType, errFrame)
	}
	gotResetsAt := ojson.GetBytesNoCopy(errFrame, "error.resets_at").Int()
	if gotResetsAt < wantDeadline.Unix()-10 || gotResetsAt > wantDeadline.Unix()+10 {
		t.Fatalf("error.resets_at = %d, want near %d (+/-10s); frame=%s", gotResetsAt, wantDeadline.Unix(), errFrame)
	}
	gotResetsIn := ojson.GetBytesNoCopy(errFrame, "error.resets_in_seconds").Int()
	wantSec := int64(wantReset / time.Second)
	if gotResetsIn < wantSec-10 || gotResetsIn > wantSec+10 {
		t.Fatalf("error.resets_in_seconds = %d, want near %d (+/-10s); frame=%s", gotResetsIn, wantSec, errFrame)
	}
	retryAfterHeader := ojson.GetBytesNoCopy(errFrame, "headers.Retry-After").String()
	retryAfterSec, errParse := strconv.ParseInt(retryAfterHeader, 10, 64)
	if errParse != nil || retryAfterSec <= 0 {
		t.Fatalf("headers.Retry-After = %q, want positive integer seconds; frame=%s", retryAfterHeader, errFrame)
	}
	if diff := gotResetsIn - retryAfterSec; diff < -1 || diff > 1 {
		t.Fatalf("error.resets_in_seconds (%d) drifted from headers.Retry-After (%d); frame=%s", gotResetsIn, retryAfterSec, errFrame)
	}
}

type issue9365PinnedTurnMockExecutor struct {
	longDeadline      time.Time
	longReset         time.Duration
	turnCalls         int
	turn2PinnedAuthID string
}

func (e *issue9365PinnedTurnMockExecutor) Identifier() string { return "codex" }

func (e *issue9365PinnedTurnMockExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, fmt.Errorf("unexpected non-stream execute")
}

func (e *issue9365PinnedTurnMockExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	coreexecutor.MarkUpstreamAttempt(ctx)
	e.turnCalls++
	if e.turnCalls == 1 {
		ch := make(chan coreexecutor.StreamChunk, 2)
		ch <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.created","response":{"id":"resp_pinned_turn1","output":[]}}`)}
		ch <- coreexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"resp_pinned_turn1","output":[]}}`)}
		close(ch)
		return &coreexecutor.StreamResult{Chunks: ch}, nil
	}
	if pinned, ok := opts.Metadata[coreexecutor.PinnedAuthMetadataKey].(string); ok {
		e.turn2PinnedAuthID = pinned
	}
	body := fmt.Sprintf(
		`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":%d}}`,
		e.longDeadline.Unix(),
		int64(e.longReset/time.Second),
	)
	return nil, issue9365Upstream429{body: body, retryAfter: e.longReset}
}

func (e *issue9365PinnedTurnMockExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue9365PinnedTurnMockExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *issue9365PinnedTurnMockExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestResponsesWebsocketPinnedSubsequentTurnExhaustionRewritesBodyResetFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	shortReset := 8 * time.Minute
	longReset := 4*time.Hour + 45*time.Minute

	cases := []struct {
		name      string
		turn2JSON func(model string) string
	}{
		{
			name: "continuation_with_previous_response_id",
			turn2JSON: func(model string) string {
				return fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"resp_pinned_turn1","input":[{"type":"message","id":"msg-2","role":"user","content":"follow up"}]}`, model)
			},
		},
		{
			name: "self_contained_full_create",
			turn2JSON: func(model string) string {
				return fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-2","role":"user","content":"second turn"}]}`, model)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := "gpt-5.4-codex-ws-pinned-9365-" + tc.name
			now := time.Now()
			shortDeadline := now.Add(shortReset).Truncate(time.Second)
			longDeadline := now.Add(longReset).Truncate(time.Second)

			coolingAuth := &coreauth.Auth{
				ID:         "ws-pinned-cooling-" + tc.name,
				Provider:   "codex",
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"api_key": "k-cooling", "websockets": "true"},
				ModelStates: map[string]*coreauth.ModelState{
					model: {
						Status:         coreauth.StatusActive,
						Unavailable:    true,
						NextRetryAfter: shortDeadline,
						Quota: coreauth.QuotaState{
							Exceeded:      true,
							Reason:        "quota",
							NextRecoverAt: shortDeadline,
						},
					},
				},
			}
			activeAuth := &coreauth.Auth{
				ID:         "ws-pinned-active-" + tc.name,
				Provider:   "codex",
				Status:     coreauth.StatusActive,
				Attributes: map[string]string{"api_key": "k-active", "websockets": "true"},
			}

			mockExec := &issue9365PinnedTurnMockExecutor{
				longDeadline: longDeadline,
				longReset:    longReset,
			}
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetConfig(&config.Config{})
			manager.RegisterExecutor(mockExec)
			for _, cred := range []*coreauth.Auth{coolingAuth, activeAuth} {
				if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
					t.Fatalf("register %s: %v", cred.ID, errReg)
				}
				registry.GetGlobalRegistry().RegisterClient(cred.ID, "codex", []*registry.ModelInfo{{ID: model}})
				credID := cred.ID
				t.Cleanup(func() {
					registry.GetGlobalRegistry().UnregisterClient(credID)
				})
			}

			handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
			router := gin.New()
			router.GET("/v1/responses", handler.ResponsesWebsocket)
			server := httptest.NewServer(router)
			defer server.Close()

			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
			conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if errDial != nil {
				t.Fatalf("dial websocket: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close downstream websocket: %v", errClose)
				}
			}()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

			turn1 := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"hi"}]}`, model)
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(turn1)); errWrite != nil {
				t.Fatalf("write turn 1: %v", errWrite)
			}
			for i := 0; i < 2; i++ {
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					t.Fatalf("read turn 1 frame %d: %v", i, errRead)
				}
			}

			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(tc.turn2JSON(model))); errWrite != nil {
				t.Fatalf("write turn 2: %v", errWrite)
			}
			_, errFrame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("read turn 2 terminal 429 frame: %v", errRead)
			}
			if mockExec.turn2PinnedAuthID != activeAuth.ID {
				t.Fatalf("turn 2 PinnedAuthMetadataKey = %q, want %q (turn 2 must execute under pinned websocket auth)", mockExec.turn2PinnedAuthID, activeAuth.ID)
			}
			assertResponsesWebsocketPoolCooldownFrame(t, errFrame, shortDeadline, shortReset)
		})
	}
}

func TestResponsesWebsocketDuplexSubsequentTurnQuota429RewritesBodyResetFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	shortReset := 8 * time.Minute
	longReset := 4*time.Hour + 45*time.Minute

	cases := []struct {
		name       string
		quotaFrame func(longDeadline time.Time, longReset time.Duration) string
	}{
		{
			name: "error_frame",
			quotaFrame: func(longDeadline time.Time, longReset time.Duration) string {
				return fmt.Sprintf(
					`{"type":"error","status":429,"headers":{"Retry-After":"%d","X-Upstream-Trace":"keep"},"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","headers":{"retry-after":"%d","x-nested":"keep"},"resets_at":%d,"resets_in_seconds":%d}}`,
					int64(longReset/time.Second),
					int64(longReset/time.Second),
					longDeadline.Unix(),
					int64(longReset/time.Second),
				)
			},
		},
		{
			name: "response_failed_frame",
			quotaFrame: func(longDeadline time.Time, longReset time.Duration) string {
				return fmt.Sprintf(
					`{"type":"response.failed","response":{"id":"resp_duplex_failed","status":"failed","error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":%d}}}`,
					longDeadline.Unix(),
					int64(longReset/time.Second),
				)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := "gpt-5.4-codex-ws-duplex-9365-" + tc.name
			now := time.Now()
			shortDeadline := now.Add(shortReset).Truncate(time.Second)
			longDeadline := now.Add(longReset).Truncate(time.Second)
			quotaFrame := tc.quotaFrame(longDeadline, longReset)

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, errUpgrade := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
				if errUpgrade != nil {
					t.Errorf("upgrade upstream: %v", errUpgrade)
					return
				}
				defer func() {
					if errClose := conn.Close(); errClose != nil {
						t.Logf("close upstream websocket: %v", errClose)
					}
				}()
				_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					t.Errorf("read turn 1: %v", errRead)
					return
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_duplex_9365_turn1","output":[]}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_duplex_9365_turn1","output":[]}}`))
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					t.Errorf("read turn 2: %v", errRead)
					return
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(quotaFrame))
				_, _, _ = conn.ReadMessage()
			}))
			defer upstream.Close()

			cfg := &config.Config{}
			cfg.Codex.ResponseSteering = true
			cfg.CodexResponseSteering = true

			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))

			coolingAuth := &coreauth.Auth{
				ID:       "ws-duplex-cooling-" + tc.name,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"base_url":   upstream.URL,
					"websockets": "true",
					"priority":   "5",
				},
				Metadata: map[string]any{"access_token": "duplex-cooling-token"},
				ModelStates: map[string]*coreauth.ModelState{
					model: {
						Status:         coreauth.StatusActive,
						Unavailable:    true,
						NextRetryAfter: shortDeadline,
						Quota: coreauth.QuotaState{
							Exceeded:      true,
							Reason:        "quota",
							NextRecoverAt: shortDeadline,
						},
					},
				},
			}
			activeAuth := &coreauth.Auth{
				ID:       "ws-duplex-active-" + tc.name,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"base_url":   upstream.URL,
					"websockets": "true",
					"priority":   "10",
				},
				Metadata: map[string]any{"access_token": "duplex-active-token"},
			}
			for _, cred := range []*coreauth.Auth{coolingAuth, activeAuth} {
				if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
					t.Fatalf("register %s: %v", cred.ID, errReg)
				}
				registry.GetGlobalRegistry().RegisterClient(cred.ID, "codex", []*registry.ModelInfo{{ID: model}})
				credID := cred.ID
				t.Cleanup(func() {
					registry.GetGlobalRegistry().UnregisterClient(credID)
				})
			}

			handler := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
			router := gin.New()
			router.GET("/v1/responses", handler.ResponsesWebsocket)
			downstream := httptest.NewServer(router)
			defer downstream.Close()

			wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
			conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if errDial != nil {
				t.Fatalf("dial downstream: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close downstream websocket: %v", errClose)
				}
			}()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))

			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"input":[]}`, model))); errWrite != nil {
				t.Fatalf("write turn 1: %v", errWrite)
			}
			for i := 0; i < 2; i++ {
				if _, _, errRead := conn.ReadMessage(); errRead != nil {
					t.Fatalf("read turn 1 frame %d: %v", i, errRead)
				}
			}

			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"previous_response_id":"resp_duplex_9365_turn1","input":[]}`, model))); errWrite != nil {
				t.Fatalf("write turn 2: %v", errWrite)
			}
			_, errFrame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("read turn 2 terminal 429 frame: %v", errRead)
			}
			assertResponsesWebsocketPoolCooldownFrame(t, errFrame, shortDeadline, shortReset)
			if tc.name == "error_frame" {
				if got := ojson.GetBytesNoCopy(errFrame, "headers.X-Upstream-Trace").String(); got != "keep" {
					t.Fatalf("headers.X-Upstream-Trace = %q, want keep; frame=%s", got, errFrame)
				}
				if got := ojson.GetBytesNoCopy(errFrame, "error.headers.x-nested").String(); got != "keep" {
					t.Fatalf("error.headers.x-nested = %q, want keep; frame=%s", got, errFrame)
				}
				wantRetryAfter := ojson.GetBytesNoCopy(errFrame, "headers.Retry-After").String()
				if got := ojson.GetBytesNoCopy(errFrame, "error.headers.retry-after").String(); got != wantRetryAfter {
					t.Fatalf("error.headers.retry-after = %q, want %q; frame=%s", got, wantRetryAfter, errFrame)
				}
			}

			// Active credential's own cooldown must remain ~4h45m (not shortened to 8m).
			updatedActive, okAuth := manager.GetByID(activeAuth.ID)
			if !okAuth || updatedActive == nil {
				t.Fatalf("active auth %q not found", activeAuth.ID)
			}
			state := updatedActive.ModelStates[model]
			if state == nil || !state.Unavailable {
				t.Fatalf("active auth model state not marked unavailable: %+v", state)
			}
			if remain := time.Until(state.NextRetryAfter); remain < 4*time.Hour {
				t.Fatalf("active auth NextRetryAfter remaining = %v, want > 4h (must preserve per-credential cooldown)", remain)
			}
		})
	}
}

func TestNormalizeResponsesWebsocketTerminalErrorReconcilesBodyHeaders(t *testing.T) {
	shortReset := 8 * time.Minute
	longReset := 4*time.Hour + 45*time.Minute
	now := time.Now()
	shortDeadline := now.Add(shortReset).Truncate(time.Second)
	longDeadline := now.Add(longReset).Truncate(time.Second)

	coolingAuth := &coreauth.Auth{
		ID:         "ws-body-headers-cooling",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "k-cooling"},
		ModelStates: map[string]*coreauth.ModelState{
			"gpt-5.4-body-headers": {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: shortDeadline,
				Quota: coreauth.QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: shortDeadline,
				},
			},
		},
	}
	failedAuth := &coreauth.Auth{
		ID:         "ws-body-headers-failed",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "k-failed"},
	}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(&config.Config{})
	manager.RegisterExecutor(&issue9365CodexMockExecutor{})
	for _, cred := range []*coreauth.Auth{coolingAuth, failedAuth} {
		if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
			t.Fatalf("register %s: %v", cred.ID, errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(cred.ID, "codex", []*registry.ModelInfo{{ID: "gpt-5.4-body-headers"}})
		credID := cred.ID
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(credID)
		})
	}

	reconciledErr := manager.ReconcilePoolCooldownTerminalError(
		context.Background(),
		[]string{"codex"},
		"gpt-5.4-body-headers",
		coreexecutor.Options{},
		failedAuth.ID,
		issue9365Upstream429{body: `{"error":{"type":"usage_limit_reached","resets_at":1999999999,"resets_in_seconds":17100}}`, retryAfter: longReset},
	)
	errMsg := handlers.ExecutionErrorMessage(reconciledErr)

	payload := []byte(fmt.Sprintf(
		`{"type":"error","status":429,"headers":{"Retry-After":"17100","X-Top":"keep"},"body":{"headers":{"Retry-After":"17100","X-Body":"keep"},"error":{"type":"usage_limit_reached","headers":{"retry-after":"17100","retry-after-ms":"17100000","x-body-err":"keep"},"resets_at":%d,"resets_in_seconds":%d}},"error":{"type":"usage_limit_reached","headers":{"retry-after":"17100","x-err":"keep"},"resets_at":%d,"resets_in_seconds":%d}}`,
		longDeadline.Unix(),
		int64(longReset/time.Second),
		longDeadline.Unix(),
		int64(longReset/time.Second),
	))

	got, errNorm := normalizeResponsesWebsocketTerminalErrorPayloadWithSeqShift(payload, errMsg, 0)
	if errNorm != nil {
		t.Fatalf("normalizeResponsesWebsocketTerminalErrorPayloadWithSeqShift: %v", errNorm)
	}
	assertResponsesWebsocketPoolCooldownFrame(t, got, shortDeadline, shortReset)

	wantRetryAfter := ojson.GetBytesNoCopy(got, "headers.Retry-After").String()
	if gotVal := ojson.GetBytesNoCopy(got, "headers.X-Top").String(); gotVal != "keep" {
		t.Fatalf("headers.X-Top = %q, want keep; frame=%s", gotVal, got)
	}
	if gotVal := ojson.GetBytesNoCopy(got, "body.headers.X-Body").String(); gotVal != "keep" {
		t.Fatalf("body.headers.X-Body = %q, want keep; frame=%s", gotVal, got)
	}
	if gotVal := ojson.GetBytesNoCopy(got, "body.headers.retry-after").String(); gotVal != wantRetryAfter {
		t.Fatalf("body.headers.retry-after = %q, want %q; frame=%s", gotVal, wantRetryAfter, got)
	}
	if ojson.GetBytesNoCopy(got, "body.headers.Retry-After").Exists() {
		t.Fatalf("stale body.headers.Retry-After still present: %s", got)
	}
	if gotVal := ojson.GetBytesNoCopy(got, "body.error.headers.x-body-err").String(); gotVal != "keep" {
		t.Fatalf("body.error.headers.x-body-err = %q, want keep; frame=%s", gotVal, got)
	}
	if gotVal := ojson.GetBytesNoCopy(got, "body.error.headers.retry-after").String(); gotVal != wantRetryAfter {
		t.Fatalf("body.error.headers.retry-after = %q, want %q; frame=%s", gotVal, wantRetryAfter, got)
	}
	if ojson.GetBytesNoCopy(got, "body.error.headers.retry-after-ms").Exists() {
		t.Fatalf("stale body.error.headers.retry-after-ms still present: %s", got)
	}
	if gotAt := ojson.GetBytesNoCopy(got, "body.error.resets_at").Int(); gotAt < shortDeadline.Unix()-10 || gotAt > shortDeadline.Unix()+10 {
		t.Fatalf("body.error.resets_at = %d, want near %d; frame=%s", gotAt, shortDeadline.Unix(), got)
	}
	if gotIn := ojson.GetBytesNoCopy(got, "body.error.resets_in_seconds").Int(); gotIn < int64(shortReset/time.Second)-10 || gotIn > int64(shortReset/time.Second)+10 {
		t.Fatalf("body.error.resets_in_seconds = %d, want near %d; frame=%s", gotIn, int64(shortReset/time.Second), got)
	}
}

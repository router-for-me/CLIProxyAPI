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

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const issue8832AppealURL = "https://forms.gle/tos-appeal-8832"

const issue8832GoogleTOSBody = `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"https://forms.gle/tos-appeal-8832","appeal_url_link_text":"Submit appeal"}}]}}`

const issue8832GoogleTOSArrayBody = `[{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"https://forms.gle/tos-appeal-8832","appeal_url_link_text":"Submit appeal"}}]}}]`

const issue8832GoogleTOSResponseEnvelopeBody = `{"response":{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"https://forms.gle/tos-appeal-8832","appeal_url_link_text":"Submit appeal"}}]}}}`

type issue8832AntigravityTOSError struct {
	code             int
	msg              string
	tosViolation     bool
	credentialScoped bool
	requestStop      bool
	appealURL        string
	appealText       string
}

func (e issue8832AntigravityTOSError) Error() string                { return e.msg }
func (e issue8832AntigravityTOSError) StatusCode() int              { return e.code }
func (e issue8832AntigravityTOSError) IsTerminalTOSViolation() bool { return e.tosViolation }
func (e issue8832AntigravityTOSError) IsCredentialScoped() bool     { return e.credentialScoped }
func (e issue8832AntigravityTOSError) IsRequestStop() bool          { return e.requestStop }
func (e issue8832AntigravityTOSError) ErrorCode() string {
	if e.tosViolation {
		return "tos_violation"
	}
	return ""
}
func (e issue8832AntigravityTOSError) TOSAppealMetadata() map[string]string {
	if !e.tosViolation || (e.appealURL == "" && e.appealText == "") {
		return nil
	}
	return map[string]string{
		"tos_appeal_url":      e.appealURL,
		"tos_appeal_url_text": e.appealText,
	}
}

func TestShouldExposeResponsesUpstreamErrorTOSViolation(t *testing.T) {
	tests := []struct {
		name   string
		errMsg *interfaces.ErrorMessage
		want   bool
	}{
		{
			name: "typed_antigravity_403_tos_violation",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error: issue8832AntigravityTOSError{
					code:             http.StatusForbidden,
					msg:              issue8832GoogleTOSBody,
					tosViolation:     true,
					credentialScoped: true,
					requestStop:      true,
					appealURL:        issue8832AppealURL,
					appealText:       "Submit appeal",
				},
			},
			want: true,
		},
		{
			name: "coreauth_403_tos_violation",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error: &coreauth.Error{
					Code:       "tos_violation",
					Message:    "account suspended",
					HTTPStatus: http.StatusForbidden,
					Metadata: map[string]string{
						"tos_appeal_url": issue8832AppealURL,
					},
				},
			},
			want: true,
		},
		{
			name: "structured_google_403_tos_object",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error:      errors.New(issue8832GoogleTOSBody),
			},
			want: true,
		},
		{
			name: "structured_google_403_tos_array",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error:      errors.New(issue8832GoogleTOSArrayBody),
			},
			want: true,
		},
		{
			name: "structured_google_403_tos_response_envelope",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error:      errors.New(issue8832GoogleTOSResponseEnvelopeBody),
			},
			want: true,
		},
		{
			name: "prebuilt_ws_403_tos_payload",
			errMsg: responsesWebsocketErrorMessageFromPayload([]byte(
				`{"type":"error","status":403,"error":{"code":403,"message":"Account suspended","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/tos-appeal-8832"}}]}}`,
			)),
			want: true,
		},
		{
			name: "ordinary_403_permission_denied_remains_hidden",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error:      errors.New(`{"error":{"code":403,"message":"Permission denied","status":"PERMISSION_DENIED"}}`),
			},
			want: false,
		},
		{
			name: "non_403_mentioning_tos_violation_remains_hidden",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusInternalServerError,
				Error:      errors.New("internal error: TOS_VIOLATION"),
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldExposeResponsesUpstreamError(tc.errMsg); got != tc.want {
				t.Fatalf("shouldExposeResponsesUpstreamError() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestResponsesWebsocketTOSViolationExposes403FrameAndAppealURL(t *testing.T) {
	prebuiltFrame := []byte(`{"type":"error","status":403,"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/tos-appeal-8832","appeal_url_link_text":"Submit appeal"}}]}}`)
	prebuiltNestedFrame := []byte(`{"type":"error","status":403,"response":{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/tos-appeal-8832","appeal_url_link_text":"Submit appeal"}}]}}}`)

	cases := []struct {
		name          string
		viaDisconnect bool
		prebuiltFrame []byte
		errMsg        *interfaces.ErrorMessage
		expectDetails bool
		expectNoResp  bool
	}{
		{
			name: "terminal_write_google_rpc_object",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error: issue8832AntigravityTOSError{
					code:             http.StatusForbidden,
					msg:              issue8832GoogleTOSBody,
					tosViolation:     true,
					credentialScoped: true,
					requestStop:      true,
					appealURL:        issue8832AppealURL,
					appealText:       "Submit appeal",
				},
			},
			expectDetails: true,
		},
		{
			name: "terminal_write_google_rpc_array",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error: issue8832AntigravityTOSError{
					code:             http.StatusForbidden,
					msg:              issue8832GoogleTOSArrayBody,
					tosViolation:     true,
					credentialScoped: true,
					requestStop:      true,
					appealURL:        issue8832AppealURL,
					appealText:       "Submit appeal",
				},
			},
			expectDetails: true,
		},
		{
			name: "terminal_write_google_rpc_response_envelope",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error: issue8832AntigravityTOSError{
					code:             http.StatusForbidden,
					msg:              issue8832GoogleTOSResponseEnvelopeBody,
					tosViolation:     true,
					credentialScoped: true,
					requestStop:      true,
					appealURL:        issue8832AppealURL,
					appealText:       "Submit appeal",
				},
			},
			expectDetails: true,
		},
		{
			name: "terminal_write_non_json_oauth_tos_error",
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error: issue8832AntigravityTOSError{
					code:             http.StatusForbidden,
					msg:              "oauth error: account suspended for TOS violation",
					tosViolation:     true,
					credentialScoped: true,
					requestStop:      true,
					appealURL:        issue8832AppealURL,
					appealText:       "Submit appeal",
				},
			},
			expectDetails: false,
		},
		{
			name:          "terminal_write_prebuilt_ws_frame",
			prebuiltFrame: prebuiltFrame,
			errMsg:        responsesWebsocketErrorMessageFromPayload(prebuiltFrame),
			expectDetails: true,
		},
		{
			name:          "terminal_write_prebuilt_nested_response_error_ws_frame",
			prebuiltFrame: prebuiltNestedFrame,
			errMsg:        responsesWebsocketErrorMessageFromPayload(prebuiltNestedFrame),
			expectDetails: true,
			expectNoResp:  true,
		},
		{
			name:          "disconnect_channel_typed_tos_error",
			viaDisconnect: true,
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error: issue8832AntigravityTOSError{
					code:             http.StatusForbidden,
					msg:              issue8832GoogleTOSBody,
					tosViolation:     true,
					credentialScoped: true,
					requestStop:      true,
					appealURL:        issue8832AppealURL,
					appealText:       "Submit appeal",
				},
			},
			expectDetails: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverDone := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
				if errUpgrade != nil {
					serverDone <- errUpgrade
					return
				}
				defer func() {
					if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
						t.Logf("close server conn: %v", errClose)
					}
				}()
				writer := newResponsesWebsocketWriter(conn)
				if tc.viaDisconnect {
					if closed := writer.closeForUpstreamDisconnect(tc.errMsg.Error, newInMemoryWebsocketTimelineLog()); !closed {
						serverDone <- errors.New("closeForUpstreamDisconnect returned false")
						return
					}
					serverDone <- nil
					return
				}
				_, wrote, errTerminate := writeResponsesWebsocketTerminalError(writer, newInMemoryWebsocketTimelineLog(), tc.errMsg, tc.prebuiltFrame)
				if !wrote {
					serverDone <- errors.New("expected terminal TOS error frame to be written")
					return
				}
				if !errors.Is(errTerminate, websocket.ErrCloseSent) {
					serverDone <- fmt.Errorf("writeResponsesWebsocketTerminalError() err = %v, want %v", errTerminate, websocket.ErrCloseSent)
					return
				}
				serverDone <- nil
			}))
			defer srv.Close()

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
			conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if resp != nil && resp.Body != nil {
				defer func() {
					if errClose := resp.Body.Close(); errClose != nil {
						t.Logf("close handshake body: %v", errClose)
					}
				}()
			}
			if errDial != nil {
				t.Fatalf("dial websocket: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close client conn: %v", errClose)
				}
			}()

			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			msgType, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("expected TOS 403 error frame, got read error: %v", errRead)
			}
			if msgType != websocket.TextMessage {
				t.Fatalf("msgType = %d, want TextMessage", msgType)
			}

			var parsed codexWrappedWebsocketErrorEvent
			if errUnmarshal := json.Unmarshal(frame, &parsed); errUnmarshal != nil {
				t.Fatalf("strict Codex-style json.Unmarshal failed: %v; frame=%s", errUnmarshal, frame)
			}
			if parsed.Type != wsEventTypeError {
				t.Fatalf("type = %q, want %q; frame=%s", parsed.Type, wsEventTypeError, frame)
			}
			if parsed.Status == nil || *parsed.Status != http.StatusForbidden {
				t.Fatalf("status = %v, want 403; frame=%s", parsed.Status, frame)
			}
			if parsed.Error == nil {
				t.Fatalf("error object is nil; frame=%s", frame)
			}
			if parsed.Error.Code == nil || *parsed.Error.Code != "tos_violation" {
				t.Fatalf("error.code = %v, want tos_violation; frame=%s", parsed.Error.Code, frame)
			}
			if parsed.Error.Type == nil || *parsed.Error.Type != "permission_error" {
				t.Fatalf("error.type = %v, want permission_error; frame=%s", parsed.Error.Type, frame)
			}
			if parsed.Error.Message == nil || !strings.Contains(*parsed.Error.Message, issue8832AppealURL) {
				t.Fatalf("error.message = %v, want to contain appeal URL %q; frame=%s", parsed.Error.Message, issue8832AppealURL, frame)
			}
			if gotAppeal := ojson.GetBytesNoCopy(frame, "error.appeal_url").String(); gotAppeal != issue8832AppealURL {
				t.Fatalf("error.appeal_url = %q, want %q; frame=%s", gotAppeal, issue8832AppealURL, frame)
			}
			retryableNode := ojson.GetBytesNoCopy(frame, "error.retryable")
			if !retryableNode.Exists() || retryableNode.Type != ojson.False {
				t.Fatalf("error.retryable = %s (exists=%t), want false; frame=%s", retryableNode.Raw, retryableNode.Exists(), frame)
			}
			if tc.expectDetails {
				if gotReason := ojson.GetBytesNoCopy(frame, "error.details.0.reason").String(); gotReason != "TOS_VIOLATION" {
					t.Fatalf("error.details.0.reason = %q, want TOS_VIOLATION; frame=%s", gotReason, frame)
				}
			}
			if tc.expectNoResp && ojson.GetBytesNoCopy(frame, "response").Exists() {
				t.Fatalf("expected nested response wrapper to be removed after promotion; frame=%s", frame)
			}

			if errSrv := <-serverDone; errSrv != nil {
				t.Fatalf("server failed: %v", errSrv)
			}
		})
	}
}

type issue8832FakeAntigravityExecutor struct {
	calls atomic.Int32
}

func (e *issue8832FakeAntigravityExecutor) Identifier() string { return "antigravity" }

func (e *issue8832FakeAntigravityExecutor) Execute(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("unexpected non-stream Execute")
}

func (e *issue8832FakeAntigravityExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	if e.calls.Add(1) == 1 {
		ch := make(chan coreexecutor.StreamChunk, 2)
		ch <- coreexecutor.StreamChunk{Payload: []byte(`data: {"type":"response.created","response":{"id":"resp-ag-1","status":"in_progress","output":[]}}`)}
		ch <- coreexecutor.StreamChunk{Payload: []byte(`data: {"type":"response.completed","response":{"id":"resp-ag-1","status":"completed","output":[{"id":"msg-1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`)}
		close(ch)
		return &coreexecutor.StreamResult{Chunks: ch}, nil
	}
	return nil, issue8832AntigravityTOSError{
		code:             http.StatusForbidden,
		msg:              issue8832GoogleTOSBody,
		tosViolation:     true,
		credentialScoped: true,
		requestStop:      true,
		appealURL:        issue8832AppealURL,
		appealText:       "Submit appeal",
	}
}

func (e *issue8832FakeAntigravityExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue8832FakeAntigravityExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *issue8832FakeAntigravityExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestResponsesWebsocketEndToEndAntigravityTOSViolationExposes403Immediately(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{
		RequestRetry:        0,
		MaxRetryCredentials: 1,
	}
	selector := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Fallback: &coreauth.FillFirstSelector{},
		TTL:      time.Hour,
		RebindOn: coreauth.SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := coreauth.NewManager(nil, selector, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 1)
	manager.RegisterExecutor(&issue8832FakeAntigravityExecutor{})

	const (
		modelName = "antigravity-issue8832-model"
		authID    = "auth-antigravity-issue8832"
		sessionID = "session-issue8832-bound"
	)
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:       authID,
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)

	wsURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
	dialHeaders := http.Header{"Session-Id": []string{sessionID}}

	conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, dialHeaders)
	if resp != nil && resp.Body != nil {
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Logf("close handshake body: %v", errClose)
			}
		}()
	}
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Logf("close websocket: %v", errClose)
		}
	}()

	// Turn 1: succeeds and binds the session to authID.
	turn1Req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1","role":"user","content":"hello"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(turn1Req)); errWrite != nil {
		t.Fatalf("write turn 1: %v", errWrite)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, frame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read turn 1 frame: %v", errRead)
		}
		if ojson.GetBytesNoCopy(frame, "type").String() == "response.completed" {
			break
		}
	}

	// Turn 2: upstream returns 403 TOS_VIOLATION -> client must immediately receive a 403 error frame.
	turn2Req := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-2","role":"user","content":"next"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(turn2Req)); errWrite != nil {
		t.Fatalf("write turn 2: %v", errWrite)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, errFrame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected immediate 403 TOS_VIOLATION error frame, got read error (silent close): %v", errRead)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("msgType = %d, want TextMessage", msgType)
	}
	if gotType := ojson.GetBytesNoCopy(errFrame, "type").String(); gotType != wsEventTypeError {
		t.Fatalf("type = %q, want %q; frame=%s", gotType, wsEventTypeError, errFrame)
	}
	if gotStatus := int(ojson.GetBytesNoCopy(errFrame, "status").Int()); gotStatus != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; frame=%s", gotStatus, errFrame)
	}
	if gotCode := ojson.GetBytesNoCopy(errFrame, "error.code").String(); gotCode != "tos_violation" {
		t.Fatalf("error.code = %q, want tos_violation; frame=%s", gotCode, errFrame)
	}
	if gotAppeal := ojson.GetBytesNoCopy(errFrame, "error.appeal_url").String(); gotAppeal != issue8832AppealURL {
		t.Fatalf("error.appeal_url = %q, want %q; frame=%s", gotAppeal, issue8832AppealURL, errFrame)
	}
	if gotMsg := ojson.GetBytesNoCopy(errFrame, "error.message").String(); !strings.Contains(gotMsg, issue8832AppealURL) {
		t.Fatalf("error.message = %q, want to include %q; frame=%s", gotMsg, issue8832AppealURL, errFrame)
	}

	// Verify credential was deactivated with TOS_VIOLATION.
	snap, okSnap := manager.GetByID(authID)
	if !okSnap || snap == nil || !snap.Disabled {
		t.Fatalf("expected credential %s to be disabled after TOS_VIOLATION, got %+v", authID, snap)
	}

	// If a client still reconnects on the same pinned session, session_auth_unavailable must not be labeled rate_limit_exceeded.
	conn2, resp2, errDial2 := websocket.DefaultDialer.Dial(wsURL, dialHeaders)
	if resp2 != nil && resp2.Body != nil {
		defer func() {
			if errClose := resp2.Body.Close(); errClose != nil {
				t.Logf("close reconnect handshake body: %v", errClose)
			}
		}()
	}
	if errDial2 != nil {
		t.Fatalf("dial reconnect websocket: %v", errDial2)
	}
	defer func() {
		if errClose := conn2.Close(); errClose != nil {
			t.Logf("close reconnect websocket: %v", errClose)
		}
	}()
	if errWrite := conn2.WriteMessage(websocket.TextMessage, []byte(turn2Req)); errWrite != nil {
		t.Fatalf("write reconnect turn: %v", errWrite)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, reconnectFrame, errRead2 := conn2.ReadMessage()
	if errRead2 != nil {
		t.Fatalf("read reconnect error frame: %v", errRead2)
	}
	if gotCode := ojson.GetBytesNoCopy(reconnectFrame, "error.code").String(); gotCode != "session_auth_unavailable" {
		t.Fatalf("reconnect error.code = %q, want session_auth_unavailable; frame=%s", gotCode, reconnectFrame)
	}
	if gotErrType := ojson.GetBytesNoCopy(reconnectFrame, "error.type").String(); gotErrType == "rate_limit_error" {
		t.Fatalf("reconnect error.type = %q, must not be rate_limit_error; frame=%s", gotErrType, reconnectFrame)
	}
}

func TestResponsesWebsocketTOSViolationRedactsPLTTokenInFrameAndLogs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		rawPLT         = "SECRET_APPEAL_PLT_8832"
		fullAppealURL  = "https://accounts.google.com/appeal?plt=" + rawPLT + "&hl=en"
		redactedAppeal = "https://accounts.google.com/appeal?plt=[REDACTED]&hl=en"
	)
	// Mirror newAntigravityStatusErrWithHeaders: public msg already redacted while
	// internal TOSAppealMetadata retains the full operator appeal URL.
	redactedBody := `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + redactedAppeal + `","appeal_url_link_text":"Submit appeal"}}]}}`
	rawNestedPrebuilt := []byte(`{"type":"error","status":403,"response":{"error":{"code":403,"message":"Suspended","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + fullAppealURL + `"}}]}}}`)

	typedTOSErr := issue8832AntigravityTOSError{
		code:             http.StatusForbidden,
		msg:              redactedBody,
		tosViolation:     true,
		credentialScoped: true,
		requestStop:      true,
		appealURL:        fullAppealURL,
		appealText:       "Submit appeal",
	}

	cases := []struct {
		name          string
		viaDisconnect bool
		viaForward    bool
		prebuiltFrame []byte
		errMsg        *interfaces.ErrorMessage
	}{
		{
			name:       "forward_stream_error_redacts_internal_metadata_plt_and_logs",
			viaForward: true,
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error:      typedTOSErr,
			},
		},
		{
			name:          "disconnect_channel_redacts_internal_metadata_plt_and_logs",
			viaDisconnect: true,
			errMsg: &interfaces.ErrorMessage{
				StatusCode: http.StatusForbidden,
				Error:      typedTOSErr,
			},
		},
		{
			name:          "prebuilt_nested_frame_redacts_raw_plt_and_logs",
			viaForward:    true,
			prebuiltFrame: rawNestedPrebuilt,
			errMsg:        responsesWebsocketErrorMessageFromPayload(rawNestedPrebuilt),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hook := logtest.NewGlobal()
			t.Cleanup(hook.Reset)

			base := handlers.NewBaseAPIHandlers(&config.SDKConfig{}, nil)
			h := NewOpenAIResponsesAPIHandler(base)

			serverDone := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, errUpgrade := responsesWebsocketUpgrader.Upgrade(w, r, nil)
				if errUpgrade != nil {
					serverDone <- errUpgrade
					return
				}
				defer func() {
					if errClose := conn.Close(); errClose != nil && !isWebsocketConnectionClosedError(errClose) {
						t.Logf("close server conn: %v", errClose)
					}
				}()
				writer := newResponsesWebsocketWriter(conn)
				if tc.viaDisconnect {
					if closed := writer.closeForUpstreamDisconnect(tc.errMsg.Error, newInMemoryWebsocketTimelineLog()); !closed {
						serverDone <- errors.New("closeForUpstreamDisconnect returned false")
						return
					}
					serverDone <- nil
					return
				}
				if tc.viaForward {
					ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx.Request = r
					dataCh := make(chan []byte, 1)
					errCh := make(chan *interfaces.ErrorMessage, 1)
					if len(tc.prebuiltFrame) > 0 {
						dataCh <- tc.prebuiltFrame
					} else {
						errCh <- tc.errMsg
					}
					close(dataCh)
					close(errCh)
					_, _, _, _, errFwd := h.forwardResponsesWebsocket(ctx, writer, func(...any) {}, dataCh, errCh, newInMemoryWebsocketTimelineLog(), "sess-plt-test")
					if !errors.Is(errFwd, websocket.ErrCloseSent) {
						serverDone <- fmt.Errorf("forwardResponsesWebsocket() err = %v, want %v", errFwd, websocket.ErrCloseSent)
						return
					}
					serverDone <- nil
					return
				}
				_, wrote, errTerminate := writeResponsesWebsocketTerminalError(writer, newInMemoryWebsocketTimelineLog(), tc.errMsg, tc.prebuiltFrame)
				if !wrote || !errors.Is(errTerminate, websocket.ErrCloseSent) {
					serverDone <- fmt.Errorf("writeResponsesWebsocketTerminalError() = (wrote=%t, err=%v)", wrote, errTerminate)
					return
				}
				serverDone <- nil
			}))
			defer srv.Close()

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
			conn, resp, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if resp != nil && resp.Body != nil {
				defer func() {
					if errClose := resp.Body.Close(); errClose != nil {
						t.Logf("close handshake body: %v", errClose)
					}
				}()
			}
			if errDial != nil {
				t.Fatalf("dial websocket: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Logf("close client conn: %v", errClose)
				}
			}()

			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("read frame: %v", errRead)
			}
			if errSrv := <-serverDone; errSrv != nil {
				t.Fatalf("server error: %v", errSrv)
			}

			if strings.Contains(string(frame), rawPLT) {
				t.Fatalf("downstream websocket frame leaked raw plt token: %s", frame)
			}
			if ojson.GetBytesNoCopy(frame, "response").Exists() {
				t.Fatalf("expected nested response wrapper removed; frame=%s", frame)
			}
			if gotCode := ojson.GetBytesNoCopy(frame, "error.code").String(); gotCode != "tos_violation" {
				t.Fatalf("error.code = %q, want tos_violation; frame=%s", gotCode, frame)
			}
			if gotAppeal := ojson.GetBytesNoCopy(frame, "error.appeal_url").String(); gotAppeal != redactedAppeal {
				t.Fatalf("error.appeal_url = %q, want %q; frame=%s", gotAppeal, redactedAppeal, frame)
			}
			if gotMsg := ojson.GetBytesNoCopy(frame, "error.message").String(); !strings.Contains(gotMsg, redactedAppeal) {
				t.Fatalf("error.message = %q, want to include %q; frame=%s", gotMsg, redactedAppeal, frame)
			}
			sawDownstreamOut := false
			for _, entry := range hook.AllEntries() {
				if strings.Contains(entry.Message, "downstream_out") {
					sawDownstreamOut = true
				}
				if strings.Contains(entry.Message, rawPLT) {
					t.Fatalf("log output leaked raw plt token: %s", entry.Message)
				}
			}
			if !sawDownstreamOut {
				t.Fatalf("expected downstream_out log entry to be captured and checked for redaction")
			}
		})
	}
}

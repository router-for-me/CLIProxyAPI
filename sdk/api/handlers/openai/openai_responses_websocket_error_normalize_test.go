package openai

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
)

type codexWrappedWebsocketError struct {
	Type    *string `json:"type"`
	Code    *string `json:"code"`
	Message *string `json:"message"`
	Param   *string `json:"param"`
}

type codexWrappedWebsocketErrorEvent struct {
	Type   string                      `json:"type"`
	Status *int                        `json:"status"`
	Error  *codexWrappedWebsocketError `json:"error"`
}

func TestBuildResponsesWebsocketErrorPayloadNormalizesGoogleError(t *testing.T) {
	tests := []struct {
		name            string
		status          int
		body            string
		wantStatus      int
		wantCodeType    ojson.Type
		wantCode        string
		wantCodeAbsent  bool
		wantMessage     string
		wantPlanType    string
		wantResetsInSec int64
	}{
		{
			name:         "google_429_with_status",
			status:       http.StatusTooManyRequests,
			body:         `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`,
			wantStatus:   http.StatusTooManyRequests,
			wantCodeType: ojson.String,
			wantCode:     "RESOURCE_EXHAUSTED",
			wantMessage:  "Resource has been exhausted (e.g. check quota).",
		},
		{
			name:         "numeric_code_without_status",
			status:       http.StatusTooManyRequests,
			body:         `{"error":{"code":429,"message":"Too many requests"}}`,
			wantStatus:   http.StatusTooManyRequests,
			wantCodeType: ojson.String,
			wantCode:     "429",
			wantMessage:  "Too many requests",
		},
		{
			name:         "google_array_wrapped_429",
			status:       http.StatusTooManyRequests,
			body:         `[{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}]`,
			wantStatus:   http.StatusTooManyRequests,
			wantCodeType: ojson.String,
			wantCode:     "RESOURCE_EXHAUSTED",
			wantMessage:  "Quota exceeded",
		},
		{
			name:         "flat_google_error_object_without_wrapper",
			status:       http.StatusBadRequest,
			body:         `{"code":400,"message":"Invalid argument","status":"INVALID_ARGUMENT"}`,
			wantStatus:   http.StatusBadRequest,
			wantCodeType: ojson.String,
			wantCode:     "INVALID_ARGUMENT",
			wantMessage:  "Invalid argument",
		},
		{
			name:           "non_scalar_code_without_status_removed",
			status:         http.StatusBadRequest,
			body:           `{"error":{"code":{"nested":1},"message":"Bad request"}}`,
			wantStatus:     http.StatusBadRequest,
			wantCodeAbsent: true,
			wantMessage:    "Bad request",
		},
		{
			name:            "openai_string_code_and_extension_fields_preserved",
			status:          http.StatusTooManyRequests,
			body:            `{"error":{"type":"usage_limit_reached","code":"model_cooldown","message":"The usage limit has been reached","plan_type":"team","resets_in_seconds":3600}}`,
			wantStatus:      http.StatusTooManyRequests,
			wantCodeType:    ojson.String,
			wantCode:        "model_cooldown",
			wantMessage:     "The usage limit has been reached",
			wantPlanType:    "team",
			wantResetsInSec: 3600,
		},
		{
			name:         "openai_null_code_preserved",
			status:       http.StatusBadRequest,
			body:         `{"error":{"type":"invalid_request_error","code":null,"param":null,"message":"Invalid input"}}`,
			wantStatus:   http.StatusBadRequest,
			wantCodeType: ojson.Null,
			wantMessage:  "Invalid input",
		},
		{
			name:           "multi_element_google_error_array_preserves_full_body",
			status:         http.StatusTooManyRequests,
			body:           `[{"error":{"code":429,"message":"first","status":"RESOURCE_EXHAUSTED"}},{"error":{"code":429,"message":"second","status":"RESOURCE_EXHAUSTED"}}]`,
			wantStatus:     http.StatusTooManyRequests,
			wantCodeAbsent: true,
			wantMessage:    `[{"error":{"code":429,"message":"first","status":"RESOURCE_EXHAUSTED"}},{"error":{"code":429,"message":"second","status":"RESOURCE_EXHAUSTED"}}]`,
		},
		{
			name:           "non_object_json_array_falls_back_to_error_object",
			status:         http.StatusTooManyRequests,
			body:           `["unexpected"]`,
			wantStatus:     http.StatusTooManyRequests,
			wantCodeAbsent: true,
			wantMessage:    `["unexpected"]`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
				StatusCode: tc.status,
				Error:      errors.New(tc.body),
			})
			if errBuild != nil {
				t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
			}

			if gotType := ojson.GetBytesNoCopy(payload, "type").String(); gotType != wsEventTypeError {
				t.Fatalf("type = %q, want %q; payload=%s", gotType, wsEventTypeError, payload)
			}
			statusNode := ojson.GetBytesNoCopy(payload, "status")
			if statusNode.Type != ojson.Number || int(statusNode.Int()) != tc.wantStatus {
				t.Fatalf("status = %s (type=%v), want %d; payload=%s", statusNode.Raw, statusNode.Type, tc.wantStatus, payload)
			}
			errObj := ojson.GetBytesNoCopy(payload, "error")
			if !errObj.IsObject() {
				t.Fatalf("error node is not a JSON object; payload=%s", payload)
			}

			codeNode := ojson.GetBytesNoCopy(payload, "error.code")
			if tc.wantCodeAbsent {
				if codeNode.Exists() {
					t.Fatalf("error.code = %s, want absent; payload=%s", codeNode.Raw, payload)
				}
			} else {
				if !codeNode.Exists() || codeNode.Type != tc.wantCodeType {
					t.Fatalf("error.code exists=%t type=%v (raw=%s), want exists=true type=%v; payload=%s", codeNode.Exists(), codeNode.Type, codeNode.Raw, tc.wantCodeType, payload)
				}
				if tc.wantCodeType == ojson.String && codeNode.String() != tc.wantCode {
					t.Fatalf("error.code = %q, want %q; payload=%s", codeNode.String(), tc.wantCode, payload)
				}
			}

			if gotMsg := ojson.GetBytesNoCopy(payload, "error.message").String(); gotMsg != tc.wantMessage {
				t.Fatalf("error.message = %q, want %q; payload=%s", gotMsg, tc.wantMessage, payload)
			}
			if tc.wantPlanType != "" {
				if gotPlan := ojson.GetBytesNoCopy(payload, "error.plan_type").String(); gotPlan != tc.wantPlanType {
					t.Fatalf("error.plan_type = %q, want %q; payload=%s", gotPlan, tc.wantPlanType, payload)
				}
			}
			if tc.wantResetsInSec != 0 {
				if gotResets := ojson.GetBytesNoCopy(payload, "error.resets_in_seconds").Int(); gotResets != tc.wantResetsInSec {
					t.Fatalf("error.resets_in_seconds = %d, want %d; payload=%s", gotResets, tc.wantResetsInSec, payload)
				}
			}

			// Verify strict Codex-style deserialization succeeds.
			var parsed codexWrappedWebsocketErrorEvent
			if errUnmarshal := json.Unmarshal(payload, &parsed); errUnmarshal != nil {
				t.Fatalf("strict Codex-style json.Unmarshal failed: %v; payload=%s", errUnmarshal, payload)
			}
			if parsed.Status == nil || *parsed.Status != tc.wantStatus {
				t.Fatalf("parsed.Status = %v, want %d; payload=%s", parsed.Status, tc.wantStatus, payload)
			}
			if parsed.Error == nil {
				t.Fatalf("parsed.Error is nil; payload=%s", payload)
			}
			if tc.wantCodeType == ojson.String {
				if parsed.Error.Code == nil || *parsed.Error.Code != tc.wantCode {
					t.Fatalf("parsed.Error.Code = %v, want %q; payload=%s", parsed.Error.Code, tc.wantCode, payload)
				}
			}
		})
	}
}

func TestWriteResponsesWebsocketTerminalErrorNormalizesGoogle429Frame(t *testing.T) {
	googleBody := `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`
	googleFrame := []byte(`{"type":"error","status":429,"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`)

	cases := []struct {
		name    string
		payload []byte
	}{
		{name: "built_from_err_msg", payload: nil},
		{name: "prebuilt_google_error_frame", payload: googleFrame},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverDone := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if errUpgrade != nil {
					serverDone <- errUpgrade
					return
				}
				defer func() { _ = conn.Close() }()
				writer := newResponsesWebsocketWriter(conn)
				errMsg := &interfaces.ErrorMessage{
					StatusCode: http.StatusTooManyRequests,
					Error:      errors.New(googleBody),
				}
				_, wrote, errTerminate := writeResponsesWebsocketTerminalError(writer, nil, errMsg, tc.payload)
				if !wrote {
					serverDone <- errors.New("expected terminal error frame to be written")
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
			conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if errDial != nil {
				t.Fatalf("Dial() error = %v", errDial)
			}
			defer func() { _ = conn.Close() }()

			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			msgType, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatalf("ReadMessage() error = %v", errRead)
			}
			if msgType != websocket.TextMessage {
				t.Fatalf("msgType = %d, want TextMessage", msgType)
			}

			var parsed codexWrappedWebsocketErrorEvent
			if errUnmarshal := json.Unmarshal(frame, &parsed); errUnmarshal != nil {
				t.Fatalf("Codex-style json.Unmarshal failed: %v; frame=%s", errUnmarshal, frame)
			}
			if parsed.Status == nil || *parsed.Status != http.StatusTooManyRequests {
				t.Fatalf("parsed.Status = %v, want 429; frame=%s", parsed.Status, frame)
			}
			if parsed.Error == nil || parsed.Error.Code == nil || *parsed.Error.Code != "RESOURCE_EXHAUSTED" {
				t.Fatalf("parsed.Error.Code = %v, want RESOURCE_EXHAUSTED; frame=%s", parsed.Error, frame)
			}
			if parsed.Error.Message == nil || *parsed.Error.Message != "Resource has been exhausted (e.g. check quota)." {
				t.Fatalf("parsed.Error.Message = %v; frame=%s", parsed.Error.Message, frame)
			}

			if errSrv := <-serverDone; errSrv != nil {
				t.Fatalf("server terminal write failed: %v", errSrv)
			}
		})
	}
}

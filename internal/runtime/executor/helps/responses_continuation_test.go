package helps

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestRejectUnforwardedResponsesContinuationReturnsFullReplayContract(t *testing.T) {
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

	err := RejectUnforwardedResponsesContinuation(context.Background(), opts, []byte(`{"previous_response_id":"resp_prior","input":"next"}`))

	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("want an HTTP 400 status error, got %v", err)
	}
	body := []byte(err.Error())
	if code := ojson.GetBytesNoCopy(body, "error.code").String(); code != "full_replay_required" {
		t.Fatalf("error.code = %q, want full_replay_required", code)
	}
	if param := ojson.GetBytesNoCopy(body, "error.param").String(); param != "previous_response_id" {
		t.Fatalf("error.param = %q, want previous_response_id", param)
	}
	if typ := ojson.GetBytesNoCopy(body, "error.type").String(); typ != "invalid_request_error" {
		t.Fatalf("error.type = %q, want invalid_request_error", typ)
	}
	// Classify explicitly so the conductor never rotates or cools credentials
	// based on how it happens to read the message text.
	if scoped, ok := errors.AsType[cliproxyexecutor.RequestScopedError](err); !ok || !scoped.IsRequestScoped() {
		t.Fatalf("want a request-scoped error, got %T", err)
	}
}

func TestRejectUnforwardedResponsesContinuationAllowsRequestsItCanServe(t *testing.T) {
	responses := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	cases := []struct {
		name    string
		ctx     context.Context
		opts    cliproxyexecutor.Options
		payload string
	}{
		{"full_history_without_pointer", context.Background(), responses, `{"input":[{"role":"user","content":"hi"}]}`},
		{"blank_pointer", context.Background(), responses, `{"previous_response_id":"  ","input":"next"}`},
		{"downstream_websocket_without_pointer", cliproxyexecutor.WithDownstreamWebsocket(context.Background()), responses, `{"input":[{"role":"user","content":"hi"}]}`},
		{"other_source_protocol", context.Background(), cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}, `{"previous_response_id":"resp_prior","messages":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := RejectUnforwardedResponsesContinuation(tc.ctx, tc.opts, []byte(tc.payload)); err != nil {
				t.Fatalf("want no rejection, got %v", err)
			}
		})
	}
}

// A downstream WebSocket turn that reaches an HTTP executor with a pointer
// (an HTTP fallback or an interceptor-added pointer) gets the WebSocket
// replay contract, so the socket stays open and the client resends full input.
func TestRejectUnforwardedResponsesContinuationUsesWebsocketReplayContract(t *testing.T) {
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

	err := RejectUnforwardedResponsesContinuation(ctx, opts, []byte(`{"previous_response_id":"resp_prior","event_id":"evt_1","input":"next"}`))

	var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
	if !errors.As(err, &turnErr) || !turnErr.FullContextRequired {
		t.Fatalf("want a full-context-required websocket turn error, got %v", err)
	}
	if turnErr.EventID != "evt_1" {
		t.Fatalf("EventID = %q, want evt_1", turnErr.EventID)
	}
}

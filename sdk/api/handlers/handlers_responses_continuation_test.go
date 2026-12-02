package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func continuationHTTPContext(method string) context.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(method, "/v1/responses", nil)
	return context.WithValue(context.Background(), "gin", c)
}

func isFullReplayRequired(errMsg *interfaces.ErrorMessage) bool {
	return errMsg != nil && errMsg.StatusCode == http.StatusBadRequest &&
		ojson.Get(errMsg.Error.Error(), "error.code").String() == "full_replay_required"
}

func TestHTTPResponsesContinuationValidationScope(t *testing.T) {
	const pointer = `{"previous_response_id":"resp_fixture"}`
	const triggerPointer = `{"previous_response_id":"resp_fixture","input":[{"type":"compaction_trigger"}]}`
	post := continuationHTTPContext(http.MethodPost)
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		protocol     string
		alt          string
		stream       bool
		providers    []string
		payload      string
		wantRejected bool
	}{
		{"codex", post, "openai-response", "", false, []string{"codex"}, pointer, true},
		{"claude", post, "openai-response", "", false, []string{"claude"}, pointer, true},
		{"xai", post, "openai-response", "", false, []string{"xai"}, pointer, true},
		{"antigravity", post, "openai-response", "", false, []string{"antigravity"}, pointer, true},
		{"mixed_with_native", post, "openai-response", "", false, []string{"openai", "claude"}, pointer, true},
		{"provider_outside_native_set", post, "openai-response", "", false, []string{"openai"}, pointer, false},
		{"websocket_get", continuationHTTPContext(http.MethodGet), "openai-response", "", false, []string{"codex"}, pointer, false},
		{"sdk_context", context.Background(), "openai-response", "", false, []string{"codex"}, pointer, false},
		{"other_protocol", post, "openai", "", false, []string{"claude"}, pointer, false},
		{"full_history", post, "openai-response", "", false, []string{"claude"}, `{"input":[{"role":"user","content":"fixture"}]}`, false},
		{"xai_compact", post, "openai-response", "responses/compact", false, []string{"xai"}, pointer, false},
		{"xai_stream_compaction_trigger", post, "openai-response", "", true, []string{"xai"}, triggerPointer, false},
		{"xai_nonstream_compaction_trigger", post, "openai-response", "", false, []string{"xai"}, triggerPointer, true},
		{"codex_compact", post, "openai-response", "responses/compact", false, []string{"codex"}, pointer, false},
		{"mixed_compact_with_claude", post, "openai-response", "responses/compact", false, []string{"xai", "claude"}, pointer, true},
		{"empty_pointer", post, "openai-response", "", false, []string{"claude"}, `{"previous_response_id":" "}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errMsg := validateHTTPResponsesContinuation(tc.ctx, tc.protocol, tc.alt, tc.stream, tc.providers, []byte(tc.payload))
			if !tc.wantRejected {
				if errMsg != nil {
					t.Fatalf("valid route was rejected: %v", errMsg.Error)
				}
				return
			}
			if !isFullReplayRequired(errMsg) {
				t.Fatalf("want full_replay_required HTTP 400, got %+v", errMsg)
			}
		})
	}
}

// TestHTTPResponsesContinuationHandlersValidateExecutedRequest checks that both
// execution paths pass their stream mode and alt to the guard and validate the
// request after request interceptors, which is what the executor receives.
func TestHTTPResponsesContinuationHandlersValidateExecutedRequest(t *testing.T) {
	const (
		pointer        = `{"model":"%s","previous_response_id":"resp_fixture"}`
		triggerPointer = `{"model":"%s","previous_response_id":"resp_fixture","input":[{"type":"compaction_trigger"}]}`
		fullHistory    = `{"model":"%s","input":[{"role":"user","content":"fixture"}]}`
	)
	for _, tc := range []struct {
		name         string
		provider     string
		alt          string
		stream       bool
		payload      string
		interceptTo  string
		wantRejected bool
	}{
		{name: "xai_compact", provider: "xai", alt: "responses/compact", payload: pointer},
		{name: "xai_stream_compaction_trigger", provider: "xai", stream: true, payload: triggerPointer},
		{name: "xai_nonstream_compaction_trigger", provider: "xai", payload: triggerPointer, wantRejected: true},
		{name: "interceptor_replays_history", provider: "claude", payload: pointer, interceptTo: fullHistory},
		{name: "interceptor_replays_history_stream", provider: "claude", stream: true, payload: pointer, interceptTo: fullHistory},
		{name: "interceptor_adds_pointer", provider: "claude", payload: fullHistory, interceptTo: pointer, wantRejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "fixture-continuation-" + tc.name
			executor := &interceptorCaptureExecutor{provider: tc.provider}
			executor.stream = func(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, 1)
				chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
				close(chunks)
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			}
			handler := newInterceptorHandler(t, model, executor, &sdkconfig.SDKConfig{})
			if tc.interceptTo != "" {
				rewritten := []byte(fmt.Sprintf(tc.interceptTo, model))
				handler.SetPluginHost(&handlerInterceptorTestHost{
					interceptRequestBeforeAuth: func(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
						return pluginapi.RequestInterceptResponse{Headers: req.Headers, Body: rewritten}
					},
				})
			}
			ctx := continuationHTTPContext(http.MethodPost)
			payload := []byte(fmt.Sprintf(tc.payload, model))
			protocol := sdktranslator.FormatOpenAIResponse.String()
			var errMsg *interfaces.ErrorMessage
			if tc.stream {
				data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, protocol, model, payload, tc.alt)
				if data != nil {
					for range data {
					}
				}
				errMsg = <-errs
			} else {
				_, _, errMsg = handler.ExecuteWithAuthManager(ctx, protocol, model, payload, tc.alt)
			}
			_, opts := executor.captured()
			executed := opts.SourceFormat != ""
			if tc.wantRejected {
				if !isFullReplayRequired(errMsg) || executed {
					t.Fatalf("want full_replay_required before execution (error %v, executed %t)", errMsg, executed)
				}
				return
			}
			if errMsg != nil {
				t.Fatalf("request was rejected: %v", errMsg.Error)
			}
			if opts.Alt != tc.alt || opts.Stream != tc.stream {
				t.Fatalf("executor got alt %q stream %t, want alt %q stream %t", opts.Alt, opts.Stream, tc.alt, tc.stream)
			}
		})
	}
}

func TestHTTPResponsesContinuationPreservesPluginOwnedExecution(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", stream), func(t *testing.T) {
			host := &handlerDirectExecutorRouteHost{}
			host.hasRouters = true
			host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
				return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "fixture-plugin"}, true
			}
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
			handler.SetModelRouterHost(host)
			ctx := continuationHTTPContext(http.MethodPost)
			payload := []byte(`{"model":"fixture","previous_response_id":"resp_fixture"}`)
			if stream {
				data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, sdktranslator.FormatOpenAIResponse.String(), "fixture", payload, "")
				if data == nil {
					t.Fatalf("plugin stream was not dispatched: %+v", <-errs)
				}
				for range data {
				}
				if errMsg := <-errs; errMsg != nil {
					t.Fatalf("plugin stream was rejected: %v", errMsg.Error)
				}
			} else {
				if _, _, errMsg := handler.ExecuteWithAuthManager(ctx, sdktranslator.FormatOpenAIResponse.String(), "fixture", payload, ""); errMsg != nil {
					t.Fatalf("plugin request was rejected: %v", errMsg.Error)
				}
			}
			if host.lastPluginID != "fixture-plugin" || string(host.lastRequest.Payload) != string(payload) {
				t.Fatal("plugin-owned continuation was not passed through unchanged")
			}
		})
	}
}

package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func continuationHTTPContext(method string) context.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(method, "/v1/responses", nil)
	return context.WithValue(context.Background(), "gin", c)
}

func TestHTTPResponsesContinuationValidationScope(t *testing.T) {
	const pointer = `{"previous_response_id":"resp_fixture"}`
	post := continuationHTTPContext(http.MethodPost)
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		protocol     string
		providers    []string
		payload      string
		wantRejected bool
	}{
		{"codex", post, "openai-response", []string{"codex"}, pointer, true},
		{"claude", post, "openai-response", []string{"claude"}, pointer, true},
		{"xai", post, "openai-response", []string{"xai"}, pointer, true},
		{"antigravity", post, "openai-response", []string{"antigravity"}, pointer, true},
		{"mixed_with_native", post, "openai-response", []string{"openai", "claude"}, pointer, true},
		{"compatible_route", post, "openai-response", []string{"openai"}, pointer, false},
		{"websocket_get", continuationHTTPContext(http.MethodGet), "openai-response", []string{"codex"}, pointer, false},
		{"sdk_context", context.Background(), "openai-response", []string{"codex"}, pointer, false},
		{"other_protocol", post, "openai", []string{"claude"}, pointer, false},
		{"full_history", post, "openai-response", []string{"claude"}, `{"input":[{"role":"user","content":"fixture"}]}`, false},
		{"empty_pointer", post, "openai-response", []string{"claude"}, `{"previous_response_id":" "}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errMsg := validateHTTPResponsesContinuation(tc.ctx, tc.protocol, tc.providers, []byte(tc.payload))
			if !tc.wantRejected {
				if errMsg != nil {
					t.Fatalf("valid route was rejected: %v", errMsg.Error)
				}
				return
			}
			if errMsg == nil {
				t.Fatal("unsupported pointer was accepted")
			}
			if errMsg.StatusCode != http.StatusBadRequest || ojson.Get(errMsg.Error.Error(), "error.code").String() != "full_replay_required" {
				t.Fatalf("want full_replay_required HTTP400, got %+v", errMsg)
			}
		})
	}
}

func TestHTTPResponsesContinuationPreservesPluginOwnedExecution(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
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

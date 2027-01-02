package pluginhost

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/transcription"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAudioTranscriptionRealPluginHostOpenAIOnlyExecutor(t *testing.T) {
	var calls atomic.Int32
	var gotReq pluginapi.ExecutorRequest
	host := newHostWithRecords(capabilityRecord{
		id: "audio-openai-plugin",
		plugin: pluginapi.Plugin{
			Capabilities: pluginapi.Capabilities{
				ModelRouter: modelRouterFunc(func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
					if req.RequestedModel == "plugin-only-asr" {
						return pluginapi.ModelRouteResponse{
							Handled:    true,
							TargetKind: pluginapi.ModelRouteTargetSelf,
						}, nil
					}
					return pluginapi.ModelRouteResponse{}, nil
				}),
				Executor: &fakeExecutor{
					identifier: "audio-openai-plugin",
					execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
						calls.Add(1)
						gotReq = req
						return pluginapi.ExecutorResponse{
							Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"bonjour"}}]}`),
						}, nil
					},
				},
				ExecutorInputFormats:  []string{sdktranslator.FormatOpenAI.String()},
				ExecutorOutputFormats: []string{sdktranslator.FormatOpenAI.String()},
				ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
			},
		},
	})

	handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
	handler.SetModelRouterHost(host)

	payload := []byte(`{"model":"plugin-only-asr","file":{"filename":"clip.mp3","data":"QUJD"}}`)
	var mode transcription.Mode
	ctx := transcription.WithModeCallback(t.Context(), func(m transcription.Mode) { mode = m })
	body, _, errMsg := handler.ExecuteWithAuthManager(ctx, transcription.Format, "plugin-only-asr", payload, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager failed: status=%d err=%v", errMsg.StatusCode, errMsg.Error)
	}
	if calls.Load() != 1 {
		t.Fatalf("plugin executor calls = %d, want 1", calls.Load())
	}
	if mode != transcription.ModeChat {
		t.Fatalf("reported mode = %q, want %q", mode, transcription.ModeChat)
	}
	if gotReq.SourceFormat != sdktranslator.FormatOpenAI.String() {
		t.Fatalf("executor SourceFormat = %q, want %q", gotReq.SourceFormat, sdktranslator.FormatOpenAI.String())
	}
	if got := ojson.GetBytesNoCopy(gotReq.Payload, "messages.0.content.1.input_audio.data").String(); got != "QUJD" {
		t.Fatalf("executor input_audio.data = %q, want QUJD (payload=%s)", got, gotReq.Payload)
	}
	if got := ojson.GetBytesNoCopy(body, "choices.0.message.content").String(); got != "bonjour" {
		t.Fatalf("response content = %q, want bonjour (body=%s)", got, body)
	}
}

func TestAudioTranscriptionRealPluginHostSkipsIncompatibleExecutor(t *testing.T) {
	var claudeCalls, openaiCalls atomic.Int32
	host := newHostWithRecords(
		capabilityRecord{
			id: "claude-only-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRouter: modelRouterFunc(func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
						if req.RequestedModel == "fallback-asr" {
							return pluginapi.ModelRouteResponse{
								Handled:    true,
								TargetKind: pluginapi.ModelRouteTargetSelf,
							}, nil
						}
						return pluginapi.ModelRouteResponse{}, nil
					}),
					Executor: &fakeExecutor{
						identifier: "claude-only-plugin",
						execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
							claudeCalls.Add(1)
							return pluginapi.ExecutorResponse{Payload: []byte(`{}`)}, nil
						},
					},
					ExecutorInputFormats:  []string{sdktranslator.FormatClaude.String()},
					ExecutorOutputFormats: []string{sdktranslator.FormatClaude.String()},
					ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
				},
			},
		},
		capabilityRecord{
			id: "openai-fallback-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRouter: modelRouterFunc(func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
						if req.RequestedModel == "fallback-asr" {
							return pluginapi.ModelRouteResponse{
								Handled:    true,
								TargetKind: pluginapi.ModelRouteTargetSelf,
							}, nil
						}
						return pluginapi.ModelRouteResponse{}, nil
					}),
					Executor: &fakeExecutor{
						identifier: "openai-fallback-plugin",
						execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
							openaiCalls.Add(1)
							return pluginapi.ExecutorResponse{
								Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"salut"}}]}`),
							}, nil
						},
					},
					ExecutorInputFormats:  []string{sdktranslator.FormatOpenAI.String()},
					ExecutorOutputFormats: []string{sdktranslator.FormatOpenAI.String()},
					ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
				},
			},
		},
	)

	handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
	handler.SetModelRouterHost(host)

	payload := []byte(`{"model":"fallback-asr","file":{"filename":"clip.wav","data":"QUJD"}}`)
	body, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), transcription.Format, "fallback-asr", payload, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager failed: status=%d err=%v", errMsg.StatusCode, errMsg.Error)
	}
	if claudeCalls.Load() != 0 {
		t.Fatalf("claude-only plugin calls = %d, want 0", claudeCalls.Load())
	}
	if openaiCalls.Load() != 1 {
		t.Fatalf("openai-fallback plugin calls = %d, want 1", openaiCalls.Load())
	}
	if got := ojson.GetBytesNoCopy(body, "choices.0.message.content").String(); got != "salut" {
		t.Fatalf("response content = %q, want salut (body=%s)", got, body)
	}
}

func TestAudioTranscriptionRealPluginHostInteractionsReadiness(t *testing.T) {
	host := newHostWithRecords(capabilityRecord{
		id: "interactions-plugin",
		plugin: pluginapi.Plugin{
			Capabilities: pluginapi.Capabilities{
				Executor:              &fakeExecutor{identifier: "interactions-plugin"},
				ExecutorInputFormats:  []string{sdktranslator.FormatInteractions.String()},
				ExecutorOutputFormats: []string{sdktranslator.FormatInteractions.String()},
				ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
			},
		},
	})

	wavReq := pluginapi.ModelRouteRequest{
		RequestedModel: "interactions-asr",
		SourceFormat:   transcription.Format,
		Body:           []byte(`{"model":"interactions-asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
	}
	if !host.executorPluginReady("interactions-plugin", wavReq) {
		t.Fatal("executorPluginReady returned false for wav on interactions-only plugin")
	}

	webmReq := pluginapi.ModelRouteRequest{
		RequestedModel: "interactions-asr",
		SourceFormat:   transcription.Format,
		Body:           []byte(`{"model":"interactions-asr","file":{"filename":"clip.webm","data":"QUJD"}}`),
	}
	if host.executorPluginReady("interactions-plugin", webmReq) {
		t.Fatal("executorPluginReady returned true for webm on interactions-only plugin")
	}
}

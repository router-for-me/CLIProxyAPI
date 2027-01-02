package pluginhost

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/transcription"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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

type nativeTranscriptionStubExecutor struct {
	id    string
	calls *atomic.Int32
}

func (e *nativeTranscriptionStubExecutor) Identifier() string { return e.id }

func (e *nativeTranscriptionStubExecutor) SupportsAudioTranscriptions() bool { return true }

func (e *nativeTranscriptionStubExecutor) Execute(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	if e.calls != nil {
		e.calls.Add(1)
	}
	return coreexecutor.Response{Payload: []byte(`{"text":"native-ok","segments":[]}`)}, nil
}

func (e *nativeTranscriptionStubExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, nil
}

func (e *nativeTranscriptionStubExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}

func (e *nativeTranscriptionStubExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *nativeTranscriptionStubExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestAudioTranscriptionRealPluginHostFallsBackToNativeForUnsupportedChatPayload(t *testing.T) {
	for _, responseFormat := range []string{"verbose_json", "srt", "vtt"} {
		t.Run("falls back to native for "+responseFormat, func(t *testing.T) {
			var pluginCalls, nativeCalls atomic.Int32
			host := newHostWithRecords(capabilityRecord{
				id: "openai-only-plugin",
				plugin: pluginapi.Plugin{
					Capabilities: pluginapi.Capabilities{
						ModelRouter: modelRouterFunc(func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
							if req.RequestedModel == "dual-native-asr" {
								return pluginapi.ModelRouteResponse{
									Handled:    true,
									TargetKind: pluginapi.ModelRouteTargetSelf,
								}, nil
							}
							return pluginapi.ModelRouteResponse{}, nil
						}),
						Executor: &fakeExecutor{
							identifier: "openai-only-plugin",
							execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
								pluginCalls.Add(1)
								return pluginapi.ExecutorResponse{Payload: []byte(`{}`)}, nil
							},
						},
						ExecutorInputFormats:  []string{sdktranslator.FormatOpenAI.String()},
						ExecutorOutputFormats: []string{sdktranslator.FormatOpenAI.String()},
						ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
					},
				},
			})

			manager := coreauth.NewManager(nil, nil, nil)
			nativeExec := &nativeTranscriptionStubExecutor{id: "openai-compatible-native", calls: &nativeCalls}
			manager.RegisterExecutor(nativeExec)
			authID := t.Name() + "-native"
			if _, err := manager.Register(t.Context(), &coreauth.Auth{
				ID:       authID,
				Provider: nativeExec.Identifier(),
				Status:   coreauth.StatusActive,
			}); err != nil {
				t.Fatalf("Register native auth: %v", err)
			}
			registry.GetGlobalRegistry().RegisterClient(authID, nativeExec.Identifier(), []*registry.ModelInfo{{ID: "dual-native-asr"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
			manager.RefreshSchedulerEntry(authID)

			handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
			handler.SetModelRouterHost(host)

			payload := []byte(`{"model":"dual-native-asr","response_format":"` + responseFormat + `","file":{"filename":"clip.wav","data":"QUJD"}}`)
			var mode transcription.Mode
			ctx := transcription.WithModeCallback(t.Context(), func(m transcription.Mode) { mode = m })
			body, _, errMsg := handler.ExecuteWithAuthManager(ctx, transcription.Format, "dual-native-asr", payload, "")
			if errMsg != nil {
				t.Fatalf("ExecuteWithAuthManager failed: status=%d err=%v", errMsg.StatusCode, errMsg.Error)
			}
			if pluginCalls.Load() != 0 {
				t.Fatalf("plugin executor calls = %d, want 0", pluginCalls.Load())
			}
			if nativeCalls.Load() != 1 {
				t.Fatalf("native executor calls = %d, want 1", nativeCalls.Load())
			}
			if mode != transcription.ModeNative {
				t.Fatalf("reported mode = %q, want %q", mode, transcription.ModeNative)
			}
			if got := ojson.GetBytesNoCopy(body, "text").String(); got != "native-ok" {
				t.Fatalf("response text = %q, want native-ok (body=%s)", got, body)
			}
		})
	}

	t.Run("plugin only without native returns error", func(t *testing.T) {
		var pluginCalls atomic.Int32
		host := newHostWithRecords(capabilityRecord{
			id: "openai-only-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRouter: modelRouterFunc(func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
						if req.RequestedModel == "plugin-only-verbose" {
							return pluginapi.ModelRouteResponse{
								Handled:    true,
								TargetKind: pluginapi.ModelRouteTargetSelf,
							}, nil
						}
						return pluginapi.ModelRouteResponse{}, nil
					}),
					Executor: &fakeExecutor{
						identifier: "openai-only-plugin",
						execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
							pluginCalls.Add(1)
							return pluginapi.ExecutorResponse{Payload: []byte(`{}`)}, nil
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

		payload := []byte(`{"model":"plugin-only-verbose","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`)
		_, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), transcription.Format, "plugin-only-verbose", payload, "")
		if errMsg == nil {
			t.Fatal("expected error for unsupported chat response_format with plugin-only model, got nil")
		}
		if pluginCalls.Load() != 0 {
			t.Fatalf("plugin executor calls = %d, want 0", pluginCalls.Load())
		}
	})
}

func TestAudioTranscriptionRealPluginHostMultiFormatSelectsCompatibleInput(t *testing.T) {
	for _, tc := range []struct {
		name       string
		filename   string
		wantFormat sdktranslator.Format
		wantMIME   string
	}{
		{"webm selects gemini over interactions", "clip.webm", sdktranslator.FormatGemini, "audio/webm"},
		{"wav preserves interactions priority", "clip.wav", sdktranslator.FormatInteractions, "audio/wav"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var gotReq pluginapi.ExecutorRequest
			host := newHostWithRecords(capabilityRecord{
				id: "multi-format-plugin",
				plugin: pluginapi.Plugin{
					Capabilities: pluginapi.Capabilities{
						ModelRouter: modelRouterFunc(func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
							if req.RequestedModel == "multi-fmt-asr" {
								return pluginapi.ModelRouteResponse{
									Handled:    true,
									TargetKind: pluginapi.ModelRouteTargetSelf,
								}, nil
							}
							return pluginapi.ModelRouteResponse{}, nil
						}),
						Executor: &fakeExecutor{
							identifier: "multi-format-plugin",
							execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
								calls.Add(1)
								gotReq = req
								return pluginapi.ExecutorResponse{
									Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"bonjour"}}]}`),
								}, nil
							},
						},
						ExecutorInputFormats: []string{
							sdktranslator.FormatInteractions.String(),
							sdktranslator.FormatGemini.String(),
						},
						ExecutorOutputFormats: []string{sdktranslator.FormatOpenAI.String()},
						ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
					},
				},
			})

			handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
			handler.SetModelRouterHost(host)

			payload := []byte(`{"model":"multi-fmt-asr","file":{"filename":"` + tc.filename + `","data":"QUJD"}}`)
			body, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), transcription.Format, "multi-fmt-asr", payload, "")
			if errMsg != nil {
				t.Fatalf("ExecuteWithAuthManager failed: status=%d err=%v", errMsg.StatusCode, errMsg.Error)
			}
			if calls.Load() != 1 {
				t.Fatalf("plugin executor calls = %d, want 1", calls.Load())
			}
			if gotReq.SourceFormat != tc.wantFormat.String() {
				t.Fatalf("executor SourceFormat = %q, want %q", gotReq.SourceFormat, tc.wantFormat)
			}
			if gotReq.Format != sdktranslator.FormatOpenAI.String() {
				t.Fatalf("executor output Format = %q, want %q", gotReq.Format, sdktranslator.FormatOpenAI)
			}
			if tc.wantFormat == sdktranslator.FormatGemini {
				inlineData := ojson.GetBytesNoCopy(gotReq.Payload, "contents.0.parts.1.inlineData")
				if inlineData.Get("mime_type").String() != tc.wantMIME || inlineData.Get("data").String() != "QUJD" {
					t.Fatalf("unexpected gemini payload: %s", gotReq.Payload)
				}
			} else {
				audio := ojson.GetBytesNoCopy(gotReq.Payload, "input.0.content.1")
				if audio.Get("mime_type").String() != tc.wantMIME || audio.Get("data").String() != "QUJD" {
					t.Fatalf("unexpected interactions payload: %s", gotReq.Payload)
				}
			}
			if got := ojson.GetBytesNoCopy(body, "choices.0.message.content").String(); got != "bonjour" {
				t.Fatalf("response content = %q, want bonjour (body=%s)", got, body)
			}
		})
	}
}

type transcriptionAfterAuthInterceptor struct {
	afterAuth func(context.Context, pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error)
}

func (i *transcriptionAfterAuthInterceptor) InterceptRequestBeforeAuth(_ context.Context, _ pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	return pluginapi.RequestInterceptResponse{}, nil
}

func (i *transcriptionAfterAuthInterceptor) InterceptRequestAfterAuth(ctx context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if i.afterAuth == nil {
		return pluginapi.RequestInterceptResponse{}, nil
	}
	return i.afterAuth(ctx, req)
}

func TestAudioTranscriptionRealPluginHostInteractionsAfterInterceptorMessageEdits(t *testing.T) {
	var interceptorCalls, executorCalls atomic.Int32
	var gotReq pluginapi.ExecutorRequest
	host := newHostWithRecords(
		capabilityRecord{
			id: "message-reorder-interceptor",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					RequestInterceptor: &transcriptionAfterAuthInterceptor{
						afterAuth: func(_ context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
							interceptorCalls.Add(1)
							textPart := ojson.GetBytesNoCopy(req.Body, "messages.0.content.0").Raw
							audioPart := ojson.GetBytesNoCopy(req.Body, "messages.0.content.1").Raw
							edited := `{"model":"interactions-asr","messages":[{"role":"system","content":"You are a verbatim transcriber."},{"role":"user","content":[` + audioPart + `,` + textPart + `]}]}`
							return pluginapi.RequestInterceptResponse{Body: []byte(edited)}, nil
						},
					},
				},
			},
		},
		capabilityRecord{
			id: "interactions-only-plugin",
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					ModelRouter: modelRouterFunc(func(_ context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
						if req.RequestedModel == "interactions-asr" {
							return pluginapi.ModelRouteResponse{
								Handled:    true,
								TargetKind: pluginapi.ModelRouteTargetSelf,
							}, nil
						}
						return pluginapi.ModelRouteResponse{}, nil
					}),
					Executor: &fakeExecutor{
						identifier: "interactions-only-plugin",
						execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
							executorCalls.Add(1)
							gotReq = req
							return pluginapi.ExecutorResponse{
								Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"bonjour"}}]}`),
							}, nil
						},
					},
					ExecutorInputFormats:  []string{sdktranslator.FormatInteractions.String()},
					ExecutorOutputFormats: []string{sdktranslator.FormatOpenAI.String()},
					ExecutorModelScope:    pluginapi.ExecutorModelScopeStatic,
				},
			},
		},
	)

	handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
	handler.SetPluginHost(host)
	handler.SetModelRouterHost(host)

	payload := []byte(`{"model":"interactions-asr","file":{"filename":"clip.wav","data":"QUJD"}}`)
	body, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), transcription.Format, "interactions-asr", payload, "")
	if errMsg != nil {
		t.Fatalf("ExecuteWithAuthManager failed: status=%d err=%v", errMsg.StatusCode, errMsg.Error)
	}
	if interceptorCalls.Load() != 1 {
		t.Fatalf("interceptor calls = %d, want 1", interceptorCalls.Load())
	}
	if executorCalls.Load() != 1 {
		t.Fatalf("executor calls = %d, want 1", executorCalls.Load())
	}
	if gotReq.SourceFormat != sdktranslator.FormatInteractions.String() {
		t.Fatalf("executor SourceFormat = %q, want %q", gotReq.SourceFormat, sdktranslator.FormatInteractions)
	}
	audio := ojson.GetBytesNoCopy(gotReq.Payload, "input.0.content.0")
	if audio.Get("type").String() != "audio" || audio.Get("mime_type").String() != "audio/wav" || audio.Get("data").String() != "QUJD" {
		t.Fatalf("unexpected interactions payload after interceptor edit: %s", gotReq.Payload)
	}
	if got := ojson.GetBytesNoCopy(body, "choices.0.message.content").String(); got != "bonjour" {
		t.Fatalf("response content = %q, want bonjour (body=%s)", got, body)
	}
}

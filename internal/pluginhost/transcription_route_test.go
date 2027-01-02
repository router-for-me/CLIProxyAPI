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

type geminiStubProviderExecutor struct {
	calls *atomic.Int32
}

func (*geminiStubProviderExecutor) Identifier() string { return "gemini" }

func (e *geminiStubProviderExecutor) Execute(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	if e.calls != nil {
		e.calls.Add(1)
	}
	return coreexecutor.Response{Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"gemini-ok"}}]}`)}, nil
}

func (*geminiStubProviderExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, nil
}

func (*geminiStubProviderExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}

func (*geminiStubProviderExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (*geminiStubProviderExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func statusCodeOf(err error) int {
	for unwrapped := err; unwrapped != nil; {
		if s, ok := unwrapped.(interface{ StatusCode() int }); ok {
			return s.StatusCode()
		}
		u, ok := unwrapped.(interface{ Unwrap() error })
		if !ok {
			break
		}
		unwrapped = u.Unwrap()
	}
	return 0
}

func TestAudioTranscriptionCredentialBackedPluginManagerExecute(t *testing.T) {
	registerCredPlugin := func(t *testing.T, m *coreauth.Manager, pluginID string, inputFormats []string, model string, execFn func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error)) string {
		t.Helper()
		host := newHostWithRecords(capabilityRecord{
			id: pluginID,
			plugin: pluginapi.Plugin{
				Capabilities: pluginapi.Capabilities{
					Executor: &fakeExecutor{
						identifier: pluginID,
						execute:    execFn,
					},
					ExecutorInputFormats:  inputFormats,
					ExecutorOutputFormats: []string{sdktranslator.FormatOpenAI.String()},
					ExecutorModelScope:    pluginapi.ExecutorModelScopeOAuth,
				},
			},
		})
		host.RegisterExecutors(m, nil)
		authID := t.Name() + "-" + pluginID
		if _, err := m.Register(t.Context(), &coreauth.Auth{
			ID:       authID,
			Provider: pluginID,
			Status:   coreauth.StatusActive,
		}); err != nil {
			t.Fatalf("Register(%s): %v", authID, err)
		}
		registry.GetGlobalRegistry().RegisterClient(authID, pluginID, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		m.RefreshSchedulerEntry(authID)
		return authID
	}

	t.Run("interactions-only plugin rejects webm with 400 and no cooldown then accepts wav", func(t *testing.T) {
		m := coreauth.NewManager(nil, nil, nil)
		var pluginCalls atomic.Int32
		authID := registerCredPlugin(t, m, "interactions-cred-plugin", []string{sdktranslator.FormatInteractions.String()}, "cred-asr",
			func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				pluginCalls.Add(1)
				return pluginapi.ExecutorResponse{
					Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"bonjour"}}]}`),
				}, nil
			})

		opts := coreexecutor.Options{SourceFormat: transcription.Format, ResponseFormat: transcription.Format}
		webmReq := coreexecutor.Request{
			Model:   "cred-asr",
			Payload: []byte(`{"model":"cred-asr","file":{"filename":"clip.webm","data":"QUJD"}}`),
		}
		_, err := m.Execute(t.Context(), []string{"interactions-cred-plugin"}, webmReq, opts)
		if err == nil {
			t.Fatal("expected 400 error for webm on interactions-only plugin, got nil")
		}
		if code := statusCodeOf(err); code != http.StatusBadRequest {
			t.Fatalf("status = %d (%v), want 400", code, err)
		}
		if pluginCalls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", pluginCalls.Load())
		}
		if cred, ok := m.GetByID(authID); !ok || cred.Unavailable || cred.Status != coreauth.StatusActive {
			t.Fatalf("plugin credential cooled down after webm rejection: ok=%v unavailable=%v status=%v", ok, cred.Unavailable, cred.Status)
		}

		wavReq := coreexecutor.Request{
			Model:   "cred-asr",
			Payload: []byte(`{"model":"cred-asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		resp, err := m.Execute(t.Context(), []string{"interactions-cred-plugin"}, wavReq, opts)
		if err != nil {
			t.Fatalf("subsequent wav Execute failed: %v", err)
		}
		if pluginCalls.Load() != 1 {
			t.Fatalf("plugin calls after wav = %d, want 1", pluginCalls.Load())
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); got != "bonjour" {
			t.Fatalf("wav response content = %q, want bonjour", got)
		}
	})

	t.Run("interactions-only plugin with gemini skips plugin for webm", func(t *testing.T) {
		m := coreauth.NewManager(nil, nil, nil)
		var pluginCalls, geminiCalls atomic.Int32
		pluginAuthID := registerCredPlugin(t, m, "interactions-cred-plugin", []string{sdktranslator.FormatInteractions.String()}, "dual-cred-asr",
			func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				pluginCalls.Add(1)
				return pluginapi.ExecutorResponse{Payload: []byte(`{}`)}, nil
			})
		m.RegisterExecutor(&geminiStubProviderExecutor{calls: &geminiCalls})
		geminiAuthID := t.Name() + "-gemini"
		if _, err := m.Register(t.Context(), &coreauth.Auth{
			ID:       geminiAuthID,
			Provider: "gemini",
			Status:   coreauth.StatusActive,
		}); err != nil {
			t.Fatalf("Register(gemini): %v", err)
		}
		registry.GetGlobalRegistry().RegisterClient(geminiAuthID, "gemini", []*registry.ModelInfo{{ID: "dual-cred-asr"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(geminiAuthID) })
		m.RefreshSchedulerEntry(geminiAuthID)

		opts := coreexecutor.Options{SourceFormat: transcription.Format, ResponseFormat: transcription.Format}
		webmReq := coreexecutor.Request{
			Model:   "dual-cred-asr",
			Payload: []byte(`{"model":"dual-cred-asr","file":{"filename":"clip.webm","data":"QUJD"}}`),
		}
		resp, err := m.Execute(t.Context(), []string{"interactions-cred-plugin", "gemini"}, webmReq, opts)
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if pluginCalls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", pluginCalls.Load())
		}
		if geminiCalls.Load() != 1 {
			t.Fatalf("gemini calls = %d, want 1", geminiCalls.Load())
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); got != "gemini-ok" {
			t.Fatalf("response content = %q, want gemini-ok", got)
		}
		if cred, ok := m.GetByID(pluginAuthID); !ok || cred.Unavailable || cred.Status != coreauth.StatusActive {
			t.Fatalf("plugin credential penalized: ok=%v unavailable=%v status=%v", ok, cred.Unavailable, cred.Status)
		}
	})

	t.Run("claude-only credential-backed plugin rejects wav with 400 and no cooldown", func(t *testing.T) {
		m := coreauth.NewManager(nil, nil, nil)
		var pluginCalls atomic.Int32
		authID := registerCredPlugin(t, m, "claude-cred-plugin", []string{sdktranslator.FormatClaude.String()}, "claude-cred-asr",
			func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				pluginCalls.Add(1)
				return pluginapi.ExecutorResponse{Payload: []byte(`{}`)}, nil
			})
		opts := coreexecutor.Options{SourceFormat: transcription.Format, ResponseFormat: transcription.Format}
		req := coreexecutor.Request{
			Model:   "claude-cred-asr",
			Payload: []byte(`{"model":"claude-cred-asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		_, err := m.Execute(t.Context(), []string{"claude-cred-plugin"}, req, opts)
		if err == nil {
			t.Fatal("expected 400 error, got nil")
		}
		if code := statusCodeOf(err); code != http.StatusBadRequest {
			t.Fatalf("status = %d (%v), want 400", code, err)
		}
		if pluginCalls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", pluginCalls.Load())
		}
		if cred, ok := m.GetByID(authID); !ok || cred.Unavailable || cred.Status != coreauth.StatusActive {
			t.Fatalf("claude plugin credential penalized: ok=%v unavailable=%v status=%v", ok, cred.Unavailable, cred.Status)
		}
	})

	t.Run("multi-format credential-backed plugin selects gemini for webm", func(t *testing.T) {
		m := coreauth.NewManager(nil, nil, nil)
		var gotReq pluginapi.ExecutorRequest
		registerCredPlugin(t, m, "multi-cred-plugin", []string{sdktranslator.FormatInteractions.String(), sdktranslator.FormatGemini.String()}, "multi-cred-asr",
			func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				gotReq = req
				return pluginapi.ExecutorResponse{
					Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"multi-ok"}}]}`),
				}, nil
			})
		opts := coreexecutor.Options{SourceFormat: transcription.Format, ResponseFormat: transcription.Format}
		req := coreexecutor.Request{
			Model:   "multi-cred-asr",
			Payload: []byte(`{"model":"multi-cred-asr","file":{"filename":"clip.webm","data":"QUJD"}}`),
		}
		resp, err := m.Execute(t.Context(), []string{"multi-cred-plugin"}, req, opts)
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if gotReq.SourceFormat != sdktranslator.FormatGemini.String() {
			t.Fatalf("executor SourceFormat = %q, want gemini", gotReq.SourceFormat)
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); got != "multi-ok" {
			t.Fatalf("response content = %q, want multi-ok", got)
		}
	})

	t.Run("post-interceptor incompatible audio returns 400 without cooldown", func(t *testing.T) {
		m := coreauth.NewManager(nil, nil, nil)
		var pluginCalls atomic.Int32
		authID := registerCredPlugin(t, m, "interactions-post-plugin", []string{sdktranslator.FormatInteractions.String()}, "post-asr",
			func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				pluginCalls.Add(1)
				return pluginapi.ExecutorResponse{Payload: []byte(`{}`)}, nil
			})
		opts := coreexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
			RequestAfterAuthInterceptor: func(_ context.Context, _ coreexecutor.RequestAfterAuthInterceptRequest) coreexecutor.RequestAfterAuthInterceptResponse {
				return coreexecutor.RequestAfterAuthInterceptResponse{
					Body: []byte(`{"model":"post-asr","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"webm","data":"QUJD"}}]}]}`),
				}
			},
		}
		req := coreexecutor.Request{
			Model:   "post-asr",
			Payload: []byte(`{"model":"post-asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		_, err := m.Execute(t.Context(), []string{"interactions-post-plugin"}, req, opts)
		if err == nil {
			t.Fatal("expected 400 error, got nil")
		}
		if code := statusCodeOf(err); code != http.StatusBadRequest {
			t.Fatalf("status = %d (%v), want 400", code, err)
		}
		if pluginCalls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", pluginCalls.Load())
		}
		if cred, ok := m.GetByID(authID); !ok || cred.Unavailable || cred.Status != coreauth.StatusActive {
			t.Fatalf("plugin credential penalized: ok=%v unavailable=%v status=%v", ok, cred.Unavailable, cred.Status)
		}
	})
}

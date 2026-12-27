package openai

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type issue5874RecordingImageExecutor struct {
	provider string
	mu       sync.Mutex
	calls    []string
}

func (e *issue5874RecordingImageExecutor) Identifier() string { return e.provider }

func (e *issue5874RecordingImageExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.mu.Unlock()
	return coreexecutor.Response{
		Payload: []byte(`{"created":1700000000,"data":[{"b64_json":"aW1hZ2U="}]}`),
	}, nil
}

func (e *issue5874RecordingImageExecutor) ExecuteStream(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.mu.Unlock()
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{
		Payload: []byte("event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aW1hZ2U=\"}\n\n"),
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *issue5874RecordingImageExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue5874RecordingImageExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *issue5874RecordingImageExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *issue5874RecordingImageExecutor) recordedCalls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.calls))
	copy(out, e.calls)
	return out
}

func registerIssue5874Auth(t *testing.T, manager *coreauth.Manager, auth *coreauth.Auth, models []*registry.ModelInfo) {
	t.Helper()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(%s): %v", auth.ID, errRegister)
	}
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(auth.ID, auth.Provider, models)
	manager.RefreshSchedulerEntry(auth.ID)
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(auth.ID)
	})
}

func TestImagesEndpoints_GlobalDisableAllWithCodexCredentialOverride(t *testing.T) {
	for _, overrideMode := range []string{"false", "chat", "passthrough"} {
		t.Run("override_"+overrideMode, func(t *testing.T) {
			codexExec := &issue5874RecordingImageExecutor{provider: "codex"}
			xaiExec := &issue5874RecordingImageExecutor{provider: "xai"}
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.RegisterExecutor(codexExec)
			manager.RegisterExecutor(xaiExec)

			inheritAuth := &coreauth.Auth{
				ID:       "codex-inherit-5874-" + overrideMode,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					coreauth.AttributeAPIKey: "sk-inherit",
					"priority":               "10",
				},
			}
			overrideAuth := &coreauth.Auth{
				ID:       "codex-override-5874-" + overrideMode,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					coreauth.AttributeAPIKey:                      "sk-override",
					coreauth.AttributeCodexDisableImageGeneration: overrideMode,
					"priority": "1",
				},
			}
			xaiAuth := &coreauth.Auth{
				ID:       "xai-inherit-5874-" + overrideMode,
				Provider: "xai",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					coreauth.AttributeAPIKey: "sk-xai",
				},
			}

			codexModels := []*registry.ModelInfo{
				{ID: gptImage15Model, Object: "model", OwnedBy: "codex", Type: "codex"},
			}
			xaiModels := []*registry.ModelInfo{
				{ID: defaultXAIImagesModel, Object: "model", OwnedBy: "xai", Type: "xai"},
			}
			registerIssue5874Auth(t, manager, inheritAuth, codexModels)
			registerIssue5874Auth(t, manager, overrideAuth, codexModels)
			registerIssue5874Auth(t, manager, xaiAuth, xaiModels)

			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
				DisableImageGeneration: internalconfig.DisableImageGenerationAll,
			}, manager)
			handler := NewOpenAIAPIHandler(base)

			// 1. /v1/images/generations routes only to the overriding Codex credential.
			genResp := performImagesEndpointRequest(
				t,
				imagesGenerationsPath,
				"application/json",
				strings.NewReader(`{"model":"gpt-image-1.5","prompt":"a red square"}`),
				handler.ImagesGenerations,
			)
			if genResp.Code != http.StatusOK {
				t.Fatalf("generations status = %d, want %d: %s", genResp.Code, http.StatusOK, genResp.Body.String())
			}
			if got := ojson.GetBytes(genResp.Body.Bytes(), "data.0.b64_json").String(); got != "aW1hZ2U=" {
				t.Fatalf("generations body = %s, want b64_json", genResp.Body.String())
			}

			// 2. /v1/images/edits also succeeds via the overriding Codex credential.
			editResp := performImagesEndpointRequest(
				t,
				imagesEditsPath,
				"application/json",
				strings.NewReader(`{"model":"gpt-image-1.5","prompt":"edit","images":[{"image_url":"data:image/png;base64,AA=="}]}`),
				handler.ImagesEdits,
			)
			if editResp.Code != http.StatusOK {
				t.Fatalf("edits status = %d, want %d: %s", editResp.Code, http.StatusOK, editResp.Body.String())
			}

			calls := codexExec.recordedCalls()
			if len(calls) != 2 || calls[0] != overrideAuth.ID || calls[1] != overrideAuth.ID {
				t.Fatalf("codex executor calls = %v, want [%s %s]", calls, overrideAuth.ID, overrideAuth.ID)
			}

			// 3. Models owned only by non-overriding credentials still return 404 when global=true.
			xaiResp := performImagesEndpointRequest(
				t,
				imagesGenerationsPath,
				"application/json",
				strings.NewReader(`{"model":"grok-imagine-image","prompt":"blocked"}`),
				handler.ImagesGenerations,
			)
			if xaiResp.Code != http.StatusNotFound {
				t.Fatalf("xai status = %d, want %d: %s", xaiResp.Code, http.StatusNotFound, xaiResp.Body.String())
			}
			if len(xaiExec.recordedCalls()) != 0 {
				t.Fatalf("xai executor should not have been called under global=true, got %v", xaiExec.recordedCalls())
			}
		})
	}

	t.Run("disabled_override_credential_still_returns_early_404", func(t *testing.T) {
		codexExec := &issue5874RecordingImageExecutor{provider: "codex"}
		manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
		manager.RegisterExecutor(codexExec)

		disabledOverride := &coreauth.Auth{
			ID:       "codex-disabled-override-5874",
			Provider: "codex",
			Status:   coreauth.StatusDisabled,
			Disabled: true,
			Attributes: map[string]string{
				coreauth.AttributeAPIKey:                      "sk-disabled-override",
				coreauth.AttributeCodexDisableImageGeneration: "false",
			},
		}
		registerIssue5874Auth(t, manager, disabledOverride, []*registry.ModelInfo{
			{ID: gptImage15Model, Object: "model", OwnedBy: "codex", Type: "codex"},
		})

		base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
			DisableImageGeneration: internalconfig.DisableImageGenerationAll,
		}, manager)
		handler := NewOpenAIAPIHandler(base)

		resp := performImagesEndpointRequest(
			t,
			imagesGenerationsPath,
			"application/json",
			strings.NewReader(`{"model":"gpt-image-1.5","prompt":"blocked"}`),
			handler.ImagesGenerations,
		)
		if resp.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d: %s", resp.Code, http.StatusNotFound, resp.Body.String())
		}
		if len(codexExec.recordedCalls()) != 0 {
			t.Fatalf("disabled override should not be called, got %v", codexExec.recordedCalls())
		}
	})
}

func TestImagesEndpoints_PerCredentialDisableAllSkipsWithoutCooldown(t *testing.T) {
	t.Run("mixed_pool_skips_disabled_credential_in_non_stream_and_stream", func(t *testing.T) {
		codexExec := &issue5874RecordingImageExecutor{provider: "codex"}
		manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		manager.RegisterExecutor(codexExec)

		disabledAuth := &coreauth.Auth{
			ID:       "codex-disabled-mixed-5874",
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				coreauth.AttributeAPIKey:                      "sk-disabled",
				coreauth.AttributeCodexDisableImageGeneration: "true",
				"priority": "10",
			},
		}
		enabledAuth := &coreauth.Auth{
			ID:       "codex-enabled-mixed-5874",
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				coreauth.AttributeAPIKey: "sk-enabled",
				"priority":               "1",
			},
		}
		models := []*registry.ModelInfo{
			{ID: gptImage15Model, Object: "model", OwnedBy: "codex", Type: "codex"},
		}
		registerIssue5874Auth(t, manager, disabledAuth, models)
		registerIssue5874Auth(t, manager, enabledAuth, models)

		base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
			DisableImageGeneration: internalconfig.DisableImageGenerationOff,
		}, manager)
		handler := NewOpenAIAPIHandler(base)

		resp := performImagesEndpointRequest(
			t,
			imagesGenerationsPath,
			"application/json",
			strings.NewReader(`{"model":"gpt-image-1.5","prompt":"a red square"}`),
			handler.ImagesGenerations,
		)
		if resp.Code != http.StatusOK {
			t.Fatalf("non-stream status = %d, want %d: %s", resp.Code, http.StatusOK, resp.Body.String())
		}

		streamResp := performImagesEndpointRequest(
			t,
			imagesGenerationsPath,
			"application/json",
			strings.NewReader(`{"model":"gpt-image-1.5","prompt":"a blue square","stream":true}`),
			handler.ImagesGenerations,
		)
		if streamResp.Code != http.StatusOK {
			t.Fatalf("stream status = %d, want %d: %s", streamResp.Code, http.StatusOK, streamResp.Body.String())
		}

		calls := codexExec.recordedCalls()
		if len(calls) != 2 || calls[0] != enabledAuth.ID || calls[1] != enabledAuth.ID {
			t.Fatalf("codex calls = %v, want [%s %s]", calls, enabledAuth.ID, enabledAuth.ID)
		}

		gotDisabled, ok := manager.GetByID(disabledAuth.ID)
		if !ok || gotDisabled == nil {
			t.Fatal("disabledAuth missing from manager")
		}
		if gotDisabled.Unavailable || !gotDisabled.NextRetryAfter.IsZero() {
			t.Fatalf("disabledAuth should never be cooled: unavailable=%v nextRetry=%v", gotDisabled.Unavailable, gotDisabled.NextRetryAfter)
		}
		if ms := gotDisabled.ModelStates[gptImage15Model]; ms != nil && (ms.Unavailable || !ms.NextRetryAfter.IsZero()) {
			t.Fatalf("disabledAuth model state should never be cooled: %+v", ms)
		}
	})

	t.Run("all_disabled_pool_returns_404_without_cooldown_and_keeps_chat_working", func(t *testing.T) {
		codexExec := &issue5874RecordingImageExecutor{provider: "codex"}
		manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
		manager.RegisterExecutor(codexExec)

		disabledAuth := &coreauth.Auth{
			ID:       "codex-only-disabled-5874",
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				coreauth.AttributeAPIKey:                      "sk-only-disabled",
				coreauth.AttributeCodexDisableImageGeneration: "true",
			},
		}
		models := []*registry.ModelInfo{
			{ID: gptImage15Model, Object: "model", OwnedBy: "codex", Type: "codex"},
			{ID: "gpt-5.4", Object: "model", OwnedBy: "codex", Type: "codex"},
		}
		registerIssue5874Auth(t, manager, disabledAuth, models)

		base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{
			DisableImageGeneration: internalconfig.DisableImageGenerationOff,
		}, manager)
		handler := NewOpenAIAPIHandler(base)

		resp := performImagesEndpointRequest(
			t,
			imagesGenerationsPath,
			"application/json",
			strings.NewReader(`{"model":"gpt-image-1.5","prompt":"blocked"}`),
			handler.ImagesGenerations,
		)
		if resp.Code != http.StatusNotFound {
			t.Fatalf("all-disabled status = %d, want %d: %s", resp.Code, http.StatusNotFound, resp.Body.String())
		}
		if len(codexExec.recordedCalls()) != 0 {
			t.Fatalf("disabled credential should not have been invoked, got %v", codexExec.recordedCalls())
		}

		gotDisabled, ok := manager.GetByID(disabledAuth.ID)
		if !ok || gotDisabled == nil {
			t.Fatal("disabledAuth missing from manager")
		}
		if gotDisabled.Unavailable || !gotDisabled.NextRetryAfter.IsZero() {
			t.Fatalf("disabledAuth should not be cooled after 404: unavailable=%v nextRetry=%v", gotDisabled.Unavailable, gotDisabled.NextRetryAfter)
		}

		// Subsequent non-image request on the same credential succeeds immediately.
		_, errChat := manager.Execute(context.Background(), []string{"codex"}, coreexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`),
		}, coreexecutor.Options{
			Metadata: map[string]any{coreexecutor.RequestPathMetadataKey: "/v1/responses"},
		})
		if errChat != nil {
			t.Fatalf("subsequent chat Execute() error = %v, want nil", errChat)
		}
		if calls := codexExec.recordedCalls(); len(calls) != 1 || calls[0] != disabledAuth.ID {
			t.Fatalf("chat calls = %v, want [%s]", calls, disabledAuth.ID)
		}
	})
}

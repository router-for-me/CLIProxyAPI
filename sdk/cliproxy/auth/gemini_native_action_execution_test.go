package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type nativeActionSDKTestExecutor struct {
	id             string
	supportsNative bool

	mu    sync.Mutex
	calls int
}

func (e *nativeActionSDKTestExecutor) SupportsGeminiNativeAction() bool { return e.supportsNative }

func (e *nativeActionSDKTestExecutor) Identifier() string { return e.id }

func (e *nativeActionSDKTestExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (e *nativeActionSDKTestExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	chunks := make(chan cliproxyexecutor.StreamChunk)
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (*nativeActionSDKTestExecutor) Refresh(context.Context, *Auth) (*Auth, error) { return nil, nil }

func (*nativeActionSDKTestExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (*nativeActionSDKTestExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *nativeActionSDKTestExecutor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func newNativeActionSDKTestManager(t *testing.T, provider, model string, executor *nativeActionSDKTestExecutor) *Manager {
	t.Helper()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetConfig(&internalconfig.Config{})
	manager.RegisterExecutor(executor)
	authID := provider + "-auth"
	registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: provider, Status: StatusActive}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	return manager
}

func TestSDKExecutionRejectsNativeActionForChatOnlyExecutor(t *testing.T) {
	const model = "gemini-embedding-001"
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "executeStream"
		}
		t.Run(name, func(t *testing.T) {
			provider := "native-action-chat-only-" + name
			executor := &nativeActionSDKTestExecutor{id: provider}
			manager := newNativeActionSDKTestManager(t, provider, model, executor)
			req := cliproxyexecutor.Request{
				Model:    model,
				Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
				Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: "embedContent"},
			}
			opts := cliproxyexecutor.Options{SourceFormat: "gemini", ResponseFormat: "gemini"}
			var errExecute error
			if stream {
				_, errExecute = manager.ExecuteStream(context.Background(), []string{provider}, req, opts)
			} else {
				_, errExecute = manager.Execute(context.Background(), []string{provider}, req, opts)
			}
			var authErr *Error
			if !errors.As(errExecute, &authErr) || authErr.HTTPStatus != http.StatusBadRequest || authErr.Code != "native_action_unsupported" {
				t.Fatalf("Execute error = %v, want native_action_unsupported HTTP 400", errExecute)
			}
			if calls := executor.callCount(); calls != 0 {
				t.Fatalf("chat-only executor calls = %d, want 0", calls)
			}
		})
	}
}

func TestSDKExecutionFiltersNativeActionProviders(t *testing.T) {
	const model = "gemini-embedding-001"
	const chatProvider = "native-action-mixed-chat"
	const nativeProvider = "native-action-mixed-native"
	chatExecutor := &nativeActionSDKTestExecutor{id: chatProvider}
	nativeExecutor := &nativeActionSDKTestExecutor{id: nativeProvider, supportsNative: true}
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetConfig(&internalconfig.Config{})
	manager.RegisterExecutor(chatExecutor)
	manager.RegisterExecutor(nativeExecutor)
	for i, provider := range []string{chatProvider, nativeProvider} {
		authID := provider + "-auth"
		registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: provider, Status: StatusActive}); errRegister != nil {
			t.Fatalf("register auth %d: %v", i, errRegister)
		}
	}
	req := cliproxyexecutor.Request{
		Model:    model,
		Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: "embedContent"},
	}
	resp, errExecute := manager.Execute(context.Background(), []string{chatProvider, nativeProvider}, req, cliproxyexecutor.Options{SourceFormat: "gemini", ResponseFormat: "gemini"})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if string(resp.Payload) != "ok" {
		t.Fatalf("payload = %q, want ok", resp.Payload)
	}
	if calls := chatExecutor.callCount(); calls != 0 {
		t.Fatalf("chat-only executor calls = %d, want 0", calls)
	}
	if calls := nativeExecutor.callCount(); calls != 1 {
		t.Fatalf("native executor calls = %d, want 1", calls)
	}
}

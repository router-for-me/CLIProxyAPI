package handlers

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type issue8745BootstrapExecutor struct {
	mu    sync.Mutex
	calls []string
}

func (e *issue8745BootstrapExecutor) Identifier() string { return "antigravity" }

func (e *issue8745BootstrapExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "Execute not implemented"}
}

func (e *issue8745BootstrapExecutor) ExecuteStream(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	first := len(e.calls) == 0 || e.calls[0] == auth.ID
	e.calls = append(e.calls, auth.ID)
	e.mu.Unlock()
	chunks := make(chan coreexecutor.StreamChunk, 1)
	if first {
		chunks <- coreexecutor.StreamChunk{Err: &coreauth.Error{Code: "service_unavailable", Message: "No capacity available", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}}
	} else {
		chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *issue8745BootstrapExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *issue8745BootstrapExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "CountTokens not implemented"}
}

func (e *issue8745BootstrapExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "HttpRequest not implemented"}
}

func TestExecuteStreamWithAuthManager_BoundAntigravityBootstrapRetryStaysOnCommittedCredential(t *testing.T) {
	const model = "issue8745-handler-bound-model"
	bound := []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"synthetic-signature"}]},{"role":"user","parts":[{"text":"continue"}]}]}`)
	unbound := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	for _, tc := range []struct {
		name                string
		bound               bool
		maxRetryCredentials int
	}{
		{name: "bound/all-credentials", bound: true},
		{name: "bound/max-retry-credentials-1", bound: true, maxRetryCredentials: 1},
		{name: "unbound/max-retry-credentials-1", maxRetryCredentials: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &issue8745BootstrapExecutor{}
			manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
			manager.SetRetryConfig(0, 0, tc.maxRetryCredentials)
			manager.RegisterExecutor(executor)
			for _, id := range []string{"issue8745-handler-a", "issue8745-handler-b"} {
				if _, errReg := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "antigravity", Status: coreauth.StatusActive}); errReg != nil {
					t.Fatalf("Register(%s): %v", id, errReg)
				}
				registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 1}}, manager)
			payload := unbound
			if tc.bound {
				payload = bound
			}

			dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "gemini", model, payload, "")
			var got []byte
			if dataChan != nil {
				for chunk := range dataChan {
					got = append(got, chunk...)
				}
			}
			var gotErr *interfaces.ErrorMessage
			for msg := range errChan {
				if msg != nil {
					gotErr = msg
				}
			}

			executor.mu.Lock()
			calls := append([]string(nil), executor.calls...)
			executor.mu.Unlock()
			if !tc.bound {
				if len(calls) != 2 || calls[0] == calls[1] || gotErr != nil || string(got) != `{"ok":true}` {
					t.Fatalf("calls = %v, payload = %q, error = %+v; want an unbound bootstrap retry to succeed on another credential", calls, got, gotErr)
				}
				return
			}
			if len(calls) != 1 {
				t.Fatalf("stream calls = %v, want only the committed credential once", calls)
			}
			if len(got) != 0 {
				t.Fatalf("payload = %q, want none", got)
			}
			if gotErr == nil || gotErr.StatusCode != http.StatusServiceUnavailable || gotErr.Error == nil || !strings.Contains(gotErr.Error.Error(), "No capacity available") {
				t.Fatalf("error = %+v, want the committed credential's upstream 503 No capacity available", gotErr)
			}
		})
	}
}

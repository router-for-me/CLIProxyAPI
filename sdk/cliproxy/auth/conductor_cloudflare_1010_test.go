package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type cf1010StatusErr struct {
	code int
	msg  string
}

func (e cf1010StatusErr) Error() string   { return e.msg }
func (e cf1010StatusErr) StatusCode() int { return e.code }

type cloudflare1010HeaderExecutor struct {
	id       string
	mu       sync.Mutex
	attempts []string
}

func (e *cloudflare1010HeaderExecutor) Identifier() string { return e.id }

func (e *cloudflare1010HeaderExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.attempts = append(e.attempts, auth.ID)
	e.mu.Unlock()
	if opts.Headers.Get("User-Agent") == "Python-urllib/3.11" {
		return cliproxyexecutor.Response{}, cf1010StatusErr{code: http.StatusForbidden, msg: "error code: 1010"}
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *cloudflare1010HeaderExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.attempts = append(e.attempts, auth.ID)
	e.mu.Unlock()
	if opts.Headers.Get("User-Agent") == "Python-urllib/3.11" {
		return nil, cf1010StatusErr{code: http.StatusForbidden, msg: "error code: 1010"}
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *cloudflare1010HeaderExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *cloudflare1010HeaderExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *cloudflare1010HeaderExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *cloudflare1010HeaderExecutor) attemptCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.attempts)
}

func TestManager_Execute_Cloudflare1010DoesNotCoolModelOrBlockOtherClients(t *testing.T) {
	prev := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(prev) })

	provider := "openai-compatible-testif"
	model := "test-model-cf-1010-execute"
	exec := &cloudflare1010HeaderExecutor{id: provider}
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	for _, id := range []string{"auth-cf-1010-1", "auth-cf-1010-2"} {
		auth := &Auth{ID: id, Provider: provider, Status: StatusActive}
		if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register auth %s: %v", id, errRegister)
		}
		reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
		authID := id
		t.Cleanup(func() { reg.UnregisterClient(authID) })
	}

	_, errBlocked := m.Execute(
		context.Background(),
		[]string{provider},
		cliproxyexecutor.Request{Model: model},
		cliproxyexecutor.Options{Headers: http.Header{"User-Agent": []string{"Python-urllib/3.11"}}},
	)
	if errBlocked == nil {
		t.Fatal("expected Cloudflare 1010 error to be returned to blocked client")
	}
	if statusCodeFromError(errBlocked) != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", statusCodeFromError(errBlocked), http.StatusForbidden)
	}
	if gotAttempts := exec.attemptCount(); gotAttempts != 1 {
		t.Fatalf("attempts = %d, want 1 (must not rotate credentials on Cloudflare 1010 request fault)", gotAttempts)
	}

	for _, id := range []string{"auth-cf-1010-1", "auth-cf-1010-2"} {
		updated, ok := m.GetByID(id)
		if !ok || updated == nil {
			t.Fatalf("expected auth %s to exist", id)
		}
		if state := updated.ModelStates[model]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
			t.Fatalf("auth %s model state cooled after Cloudflare 1010: unavailable=%v nextRetry=%v", id, state.Unavailable, state.NextRetryAfter)
		}
		if reg.IsModelSuspendedForClient(id, model) {
			t.Fatalf("auth %s model %s suspended in registry after Cloudflare 1010", id, model)
		}
	}

	resp, errClean := m.Execute(
		context.Background(),
		[]string{provider},
		cliproxyexecutor.Request{Model: model},
		cliproxyexecutor.Options{Headers: http.Header{"User-Agent": []string{"curl/8.5.0"}}},
	)
	if errClean != nil {
		t.Fatalf("subsequent clean client request failed: %v", errClean)
	}
	if string(resp.Payload) != `{"ok":true}` {
		t.Fatalf("payload = %q, want %q", string(resp.Payload), `{"ok":true}`)
	}
}

func TestManager_ExecuteStream_Cloudflare1010DoesNotCoolModel(t *testing.T) {
	prev := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(prev) })

	provider := "openai-compatible-testif-stream"
	model := "test-model-cf-1010-stream"
	exec := &cloudflare1010HeaderExecutor{id: provider}
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	auth := &Auth{ID: "auth-cf-1010-stream", Provider: provider, Status: StatusActive}
	if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	reg.RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

	_, errBlocked := m.ExecuteStream(
		context.Background(),
		[]string{provider},
		cliproxyexecutor.Request{Model: model},
		cliproxyexecutor.Options{Stream: true, Headers: http.Header{"User-Agent": []string{"Python-urllib/3.11"}}},
	)
	if errBlocked == nil {
		t.Fatal("expected Cloudflare 1010 stream error to reach caller")
	}
	if statusCodeFromError(errBlocked) != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", statusCodeFromError(errBlocked), http.StatusForbidden)
	}

	updated, ok := m.GetByID(auth.ID)
	if !ok || updated == nil {
		t.Fatal("expected auth to exist")
	}
	if state := updated.ModelStates[model]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
		t.Fatalf("model cooled on streaming Cloudflare 1010: unavailable=%v nextRetry=%v", state.Unavailable, state.NextRetryAfter)
	}
	if reg.IsModelSuspendedForClient(auth.ID, model) {
		t.Fatal("model suspended in registry after streaming Cloudflare 1010")
	}

	streamRes, errClean := m.ExecuteStream(
		context.Background(),
		[]string{provider},
		cliproxyexecutor.Request{Model: model},
		cliproxyexecutor.Options{Stream: true, Headers: http.Header{"User-Agent": []string{"curl/8.5.0"}}},
	)
	if errClean != nil {
		t.Fatalf("subsequent clean stream request failed: %v", errClean)
	}
	for range streamRes.Chunks {
	}
}

func TestApplyCredentialFeedback_Cloudflare1010DoesNotCoolCredential(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		err  *Error
	}{
		{
			name: "raw 403 error code 1010",
			err:  &Error{HTTPStatus: http.StatusForbidden, Message: "error code: 1010"},
		},
		{
			name: "request_scoped 403 error code 1010",
			err:  &Error{Code: ErrorCodeRequestScoped, HTTPStatus: http.StatusForbidden, Message: "error code: 1010"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &Auth{ID: "auth-cf-feedback", Provider: "openai-compatible-testif", Status: StatusActive}
			feedback := ApplyCredentialFeedback(auth, Result{
				AuthID:     auth.ID,
				Provider:   auth.Provider,
				Model:      "real-model",
				Success:    false,
				Error:      tc.err,
				ObservedAt: now,
			}, now, CredentialResultPolicy{})
			if feedback.SchedulingChanged {
				t.Fatalf("SchedulingChanged = true, want false")
			}
			if auth.Unavailable || !auth.NextRetryAfter.IsZero() {
				t.Fatalf("auth cooled: unavailable=%v nextRetry=%v", auth.Unavailable, auth.NextRetryAfter)
			}
			if state := auth.ModelStates["real-model"]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
				t.Fatalf("model cooled: unavailable=%v nextRetry=%v", state.Unavailable, state.NextRetryAfter)
			}
		})
	}
}

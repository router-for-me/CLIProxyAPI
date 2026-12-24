package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue9274Executor struct {
	mu         sync.Mutex
	refreshes  int
	sawRequest bool
}

func (e *issue9274Executor) Identifier() string { return "claude" }

func (e *issue9274Executor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	return cliproxyexecutor.Response{Payload: []byte(`{"id":"msg_1","type":"message","stop_reason":"end_turn"}`)}, nil
}

func (e *issue9274Executor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"message_stop\"}\n\n")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *issue9274Executor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	if !baseauth.HasRequestRefreshReadiness(ctx) {
		return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	}
	cloned := auth.Clone()
	if cloned.Metadata == nil {
		cloned.Metadata = make(map[string]any)
	}
	cloned.Metadata["access_token"] = "refreshed-access"
	cloned.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
	return cloned, nil
}

func (e *issue9274Executor) CountTokens(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	return cliproxyexecutor.Response{Payload: []byte(`{"input_tokens":1}`)}, nil
}

func (e *issue9274Executor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestClaudeExpiredTokenRequestRefresh_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	auth := &Auth{
		ID:       "claude-standby-expired",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	}
	registered, errRegister := manager.Register(ctx, auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(ctx), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want standby deferral")
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after expired Claude token error = %v, want on-demand refresh and success", errExec)
	}

	exec.mu.Lock()
	refreshes := exec.refreshes
	sawRequest := exec.sawRequest
	exec.mu.Unlock()
	if refreshes < 2 {
		t.Fatalf("refresh calls = %d, want background deferral plus request refresh", refreshes)
	}
	if !sawRequest {
		t.Fatal("request refresh context missing HasRequestRefreshReadiness")
	}

	updated, ok := manager.GetByID(registered.ID)
	if !ok || updated == nil {
		t.Fatal("refreshed credential missing")
	}
	if got, _ := updated.Metadata["access_token"].(string); got != "refreshed-access" {
		t.Fatalf("access_token = %q, want refreshed-access", got)
	}
}

func TestClaudeExpiredTokenRequestRefreshStopsAfterPickSucceeds_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	expired := time.Now().Add(-time.Minute).Format(time.RFC3339)
	for _, id := range []string{"claude-standby-expired-a", "claude-standby-expired-b"} {
		registered, errRegister := manager.Register(ctx, &Auth{
			ID:       id,
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  id + "-expired",
				"refresh_token": id + "-refresh",
				"expired":       expired,
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		t.Cleanup(func() { reg.UnregisterClient(registered.ID) })
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want success after on-demand refresh", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 after pick can succeed", refreshes)
	}
}

func TestClaudeCooldownPickFailureDoesNotRefreshExpiredSibling_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	ready, errReady := manager.Register(ctx, &Auth{
		ID:       "claude-standby-cooling",
		Provider: "claude",
		Status:   StatusError,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh-ready",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Unavailable:    true,
		NextRetryAfter: time.Now().Add(10 * time.Minute),
	})
	if errReady != nil {
		t.Fatal(errReady)
	}
	expired, errExpired := manager.Register(ctx, &Auth{
		ID:       "claude-standby-expired-other-model",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh-expired",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errExpired != nil {
		t.Fatal(errExpired)
	}
	reg.RegisterClient(ready.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(expired.ID, "claude", []*registry.ModelInfo{{ID: "claude-sonnet-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(ready.ID)
		reg.UnregisterClient(expired.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded, want cooldown pick failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 when pick failed for cooldown and the expired sibling cannot serve the model", refreshes)
	}
}

func TestClaudeExpiredTokenConcurrentExecuteRefreshesOnce_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	exec := &issue9274BlockingExecutor{started: started, release: release}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-expired-concurrent",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	errCh := make(chan error, 2)
	go func() {
		_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
		errCh <- errExec
	}()
	<-started
	go func() {
		_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
		errCh <- errExec
	}()
	close(release)
	for i := 0; i < 2; i++ {
		if errExec := <-errCh; errExec != nil {
			t.Fatalf("concurrent Execute() error = %v", errExec)
		}
	}
	if got := exec.refreshCount(); got != 1 {
		t.Fatalf("refresh calls = %d, want 1", got)
	}
}

type issue9274BlockingExecutor struct {
	issue9274Executor
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *issue9274BlockingExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.once.Do(func() { close(e.started) })
	<-e.release
	return e.issue9274Executor.Refresh(ctx, auth)
}

func (e *issue9274BlockingExecutor) refreshCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.refreshes
}

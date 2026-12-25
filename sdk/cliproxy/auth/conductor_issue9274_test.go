package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type issue9274Executor struct {
	mu         sync.Mutex
	refreshes  int
	sawRequest bool
	lastAuthID string
}

func (e *issue9274Executor) Identifier() string { return "claude" }

func (e *issue9274Executor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if auth != nil {
		e.mu.Lock()
		e.lastAuthID = auth.ID
		e.mu.Unlock()
	}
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

func TestClaudeTransientRefreshFailureRecoversOnLaterRequest_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-backoff",
		Provider: "claude",
		Status:   StatusError,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Unavailable:              true,
		NextRefreshAfter:         time.Now().Add(-time.Second),
		refreshFailureRetryAfter: time.Now().Add(-time.Second),
		StatusMessage:            "token expired",
		RefreshError:             &Error{Message: "temporary oauth failure"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after transient refresh backoff error = %v, want request recovery", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery refresh", refreshes)
	}
	updated, ok := manager.GetByID(registered.ID)
	if !ok || updated == nil {
		t.Fatal("recovered credential missing")
	}
	manager.mu.Lock()
	cleared := manager.auths[registered.ID].refreshFailureRetryAfter
	manager.mu.Unlock()
	if !cleared.IsZero() {
		t.Fatalf("refreshFailureRetryAfter = %s, want cleared after successful refresh", cleared)
	}
}

func TestClaudeRefreshFailureRetryAfterExtendsWithRetryAfter_Issue9274(t *testing.T) {
	now := time.Now()
	auth := &Auth{
		ID:       "claude-retry-after",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       now.Add(-time.Minute).Format(time.RFC3339),
		},
	}
	ApplyCredentialRefreshFailure(auth, &issue9274RetryAfterError{retryAfter: 10 * time.Minute}, now, RefreshFailureOptions{})
	if auth.refreshFailureRetryAfter.Before(now.Add(9*time.Minute)) || auth.refreshFailureRetryAfter.After(now.Add(11*time.Minute)) {
		t.Fatalf("refreshFailureRetryAfter = %s, want about 10 minutes after Retry-After", auth.refreshFailureRetryAfter)
	}
}

type issue9274RetryAfterError struct {
	retryAfter time.Duration
}

func (e *issue9274RetryAfterError) Error() string { return "temporary oauth failure" }

func (e *issue9274RetryAfterError) RetryAfter() *time.Duration {
	if e == nil {
		return nil
	}
	d := e.retryAfter
	return &d
}

func TestClaudeTransientRefreshFailureHonorsBackoff_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-backoff-active",
		Provider: "claude",
		Status:   StatusError,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Unavailable:              true,
		NextRefreshAfter:         time.Now().Add(5 * time.Minute),
		refreshFailureRetryAfter: time.Now().Add(5 * time.Minute),
		StatusMessage:            "token expired",
		RefreshError:             &Error{Message: "temporary oauth failure"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded during refresh backoff, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 while refresh backoff is active", refreshes)
	}
}

func TestClaudeTransientRefreshFailureHonorsBackoffAfterModelStates_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-backoff-model-states",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("seed Execute() error = %v, want success so ModelStates is populated", errExec)
	}

	manager.mu.Lock()
	current := manager.auths[registered.ID]
	if current == nil || len(current.ModelStates) == 0 {
		manager.mu.Unlock()
		t.Fatal("successful request did not populate ModelStates")
	}
	current.Metadata["access_token"] = "expired-access"
	current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	ApplyCredentialRefreshFailure(current, fmt.Errorf("temporary oauth failure"), time.Now(), RefreshFailureOptions{})
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded during refresh backoff after ModelStates existed, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 while refresh backoff is active after ModelStates exists", refreshes)
	}

	manager.mu.Lock()
	current = manager.auths[registered.ID]
	current.NextRefreshAfter = time.Now().Add(-time.Second)
	current.refreshFailureRetryAfter = time.Now().Add(-time.Second)
	manager.mu.Unlock()

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after ModelStates refresh backoff error = %v, want request recovery", errExec)
	}
	exec.mu.Lock()
	refreshes = exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery refresh after ModelStates backoff", refreshes)
	}
}

func TestClaudeFailedRequestRefreshHonorsBackoffAfterModelStates_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274FailOnceExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-live-refresh-failure",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("seed Execute() error = %v, want success so ModelStates is populated", errExec)
	}

	manager.mu.Lock()
	current := manager.auths[registered.ID]
	if current == nil || len(current.ModelStates) == 0 {
		manager.mu.Unlock()
		t.Fatal("successful request did not populate ModelStates")
	}
	current.Metadata["access_token"] = "expired-access"
	current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded after the first request refresh failed, want failure")
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded during refresh backoff after a live refresh failure, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 failed refresh and no backoff retry", refreshes)
	}

	manager.mu.Lock()
	current = manager.auths[registered.ID]
	current.NextRefreshAfter = time.Now().Add(-time.Second)
	current.refreshFailureRetryAfter = time.Now().Add(-time.Second)
	snapshot = current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after live refresh backoff error = %v, want request recovery", errExec)
	}
	exec.mu.Lock()
	refreshes = exec.refreshes
	exec.mu.Unlock()
	if refreshes != 2 {
		t.Fatalf("refresh calls = %d, want failed refresh plus later recovery", refreshes)
	}
}

type issue9274FailOnceExecutor struct {
	issue9274Executor
}

func (e *issue9274FailOnceExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	count := e.refreshes
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	if count == 1 {
		return nil, fmt.Errorf("temporary oauth failure")
	}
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

func TestClaudeRefreshRecoverySurvivesStandbyDeferralAfterBackoff_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-deferral-after-backoff",
		Provider: "claude",
		Status:   StatusError,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Unavailable:      true,
		NextRefreshAfter: time.Now().Add(-time.Second),
		StatusMessage:    "token expired",
		RefreshError:     &Error{Message: "temporary oauth failure"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(ctx), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want standby deferral")
	}
	deferred, ok := manager.GetByID(registered.ID)
	if !ok || deferred == nil {
		t.Fatal("deferred credential missing")
	}
	if deferred.NextRefreshAfter.Before(time.Now()) {
		t.Fatalf("standby deferral did not re-arm NextRefreshAfter: %s", deferred.NextRefreshAfter)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after expired failure backoff and standby deferral error = %v, want request recovery", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	sawRequest := exec.sawRequest
	exec.mu.Unlock()
	if refreshes < 2 {
		t.Fatalf("refresh calls = %d, want background deferral plus request recovery", refreshes)
	}
	if !sawRequest {
		t.Fatal("request recovery context missing HasRequestRefreshReadiness")
	}
}

func TestClaudeRefreshFailureBackoffSurvivesFileSnapshotReload_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-backoff-snapshot",
		Provider: "claude",
		Status:   StatusError,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Unavailable:              true,
		NextRefreshAfter:         time.Now().Add(5 * time.Minute),
		refreshFailureRetryAfter: time.Now().Add(5 * time.Minute),
		StatusMessage:            "token expired",
		RefreshError:             &Error{Message: "temporary oauth failure"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	path := filepath.Join(t.TempDir(), registered.ID+".json")
	data := []byte(`{"type":"claude"}`)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	snapshot := &Auth{
		ID:       registered.ID,
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Attributes: map[string]string{AttributePath: path},
	}
	snapshot.BindFileSnapshot(path, data)
	if _, errUpdate := manager.Update(WithSkipPersist(ctx), snapshot); errUpdate != nil {
		t.Fatalf("file snapshot reload error = %v", errUpdate)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded after file-snapshot reload during refresh backoff, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 while refresh backoff remains active after snapshot reload", refreshes)
	}
}

func TestClaudeInboundInvalidGrantStaysRetryable_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274InvalidGrantExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-inbound-invalid-grant",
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

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded after inbound invalid_grant refresh, want failure")
	}
	manager.mu.Lock()
	live := manager.auths[registered.ID]
	statusMessage := live.StatusMessage
	rejected := live.RejectedAccessToken
	nextRefresh := live.NextRefreshAfter
	retryAfter := live.refreshFailureRetryAfter
	manager.mu.Unlock()
	if statusMessage != "invalid grant (retrying)" {
		t.Fatalf("StatusMessage = %q, want invalid grant (retrying)", statusMessage)
	}
	if rejected != "" {
		t.Fatalf("RejectedAccessToken = %q, want empty for an expired unrejected access token", rejected)
	}
	if nextRefresh.Before(time.Now()) {
		t.Fatalf("NextRefreshAfter = %s, want retryable invalid_grant backoff", nextRefresh)
	}
	if retryAfter.Before(time.Now()) {
		t.Fatalf("refreshFailureRetryAfter = %s, want retryable invalid_grant backoff", retryAfter)
	}
}

func TestClaudeInvalidGrantBackoffBlocksInboundRefreshAfterModelStates_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-invalid-grant-model-states",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("seed Execute() error = %v, want success so ModelStates is populated", errExec)
	}

	manager.mu.Lock()
	current := manager.auths[registered.ID]
	if current == nil || len(current.ModelStates) == 0 {
		manager.mu.Unlock()
		t.Fatal("successful request did not populate ModelStates")
	}
	current.Metadata["access_token"] = "expired-access"
	current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	grantExec := &issue9274InvalidGrantExecutor{}
	manager.RegisterExecutor(grantExec)
	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(baseauth.WithRequestRefreshReadiness(ctx)), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want retryable invalid_grant")
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded during invalid_grant backoff after ModelStates existed, want failure")
	}
	grantExec.mu.Lock()
	refreshes := grantExec.refreshes
	grantExec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 invalid_grant refresh and no inbound retry during backoff", refreshes)
	}
	manager.mu.Lock()
	statusMessage := manager.auths[registered.ID].StatusMessage
	manager.mu.Unlock()
	if statusMessage != "invalid grant (retrying)" {
		t.Fatalf("StatusMessage = %q, want invalid grant (retrying)", statusMessage)
	}
}

func TestClaudeInvalidGrantBackoffBlocksInboundRefresh_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274InvalidGrantExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-invalid-grant-backoff",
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

	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(baseauth.WithRequestRefreshReadiness(ctx)), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want retryable invalid_grant")
	}
	manager.mu.Lock()
	live := manager.auths[registered.ID]
	if live.StatusMessage != "invalid grant (retrying)" {
		manager.mu.Unlock()
		t.Fatalf("StatusMessage = %q, want invalid grant (retrying)", live.StatusMessage)
	}
	if live.refreshFailureRetryAfter.Before(time.Now()) {
		manager.mu.Unlock()
		t.Fatalf("refreshFailureRetryAfter = %s, want retryable invalid_grant backoff", live.refreshFailureRetryAfter)
	}
	manager.mu.Unlock()

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded during invalid_grant backoff, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 invalid_grant refresh and no inbound retry during backoff", refreshes)
	}
}

func TestClaudeInvalidGrantBackoffExpiresThenInboundRetries_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274InvalidGrantThenSuccessExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-invalid-grant-retry",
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

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded after inbound invalid_grant refresh, want failure")
	}

	manager.mu.Lock()
	current := manager.auths[registered.ID]
	if current.StatusMessage != "invalid grant (retrying)" {
		manager.mu.Unlock()
		t.Fatalf("StatusMessage = %q, want invalid grant (retrying)", current.StatusMessage)
	}
	current.NextRefreshAfter = time.Now().Add(-time.Second)
	current.refreshFailureRetryAfter = time.Now().Add(-time.Second)
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after invalid_grant backoff error = %v, want request recovery", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 2 {
		t.Fatalf("refresh calls = %d, want failed invalid_grant plus later recovery", refreshes)
	}
}

func TestClaudeInvalidGrantRecoverySurvivesStandbyDeferralAfterBackoff_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274InvalidGrantThenSuccessExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-invalid-grant-deferral",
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

	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(baseauth.WithRequestRefreshReadiness(ctx)), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want retryable invalid_grant")
	}
	manager.mu.Lock()
	if manager.auths[registered.ID].refreshFailureRetryAfter.Before(time.Now()) {
		manager.mu.Unlock()
		t.Fatal("retryable invalid_grant did not write refreshFailureRetryAfter")
	}
	current := manager.auths[registered.ID]
	current.NextRefreshAfter = time.Now().Add(-time.Second)
	current.refreshFailureRetryAfter = time.Now().Add(-time.Second)
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(ctx), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want standby deferral")
	}
	deferred, ok := manager.GetByID(registered.ID)
	if !ok || deferred == nil {
		t.Fatal("deferred credential missing")
	}
	if deferred.NextRefreshAfter.Before(time.Now()) {
		t.Fatalf("standby deferral did not re-arm NextRefreshAfter: %s", deferred.NextRefreshAfter)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after invalid_grant backoff and standby deferral error = %v, want request recovery", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	sawRequest := exec.sawRequest
	exec.mu.Unlock()
	if refreshes < 3 {
		t.Fatalf("refresh calls = %d, want invalid_grant, deferral, plus request recovery", refreshes)
	}
	if !sawRequest {
		t.Fatal("request recovery context missing HasRequestRefreshReadiness")
	}
}

func TestClaudeInvalidGrantRecoveryIgnoresRewrittenNextRefreshAfter_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274InvalidGrantThenSuccessExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-invalid-grant-next-refresh",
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

	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(baseauth.WithRequestRefreshReadiness(ctx)), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want retryable invalid_grant")
	}

	manager.mu.Lock()
	current := manager.auths[registered.ID]
	current.refreshFailureRetryAfter = time.Time{}
	current.NextRefreshAfter = time.Now().Add(-time.Second)
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	if _, errRefresh := manager.refreshAuthForRequestAtEpoch(withBackgroundRefresh(ctx), registered.ID, "", registered.RegistrationEpoch); errRefresh == nil {
		t.Fatal("background refresh succeeded, want standby deferral")
	}
	deferred, ok := manager.GetByID(registered.ID)
	if !ok || deferred == nil {
		t.Fatal("deferred credential missing")
	}
	if deferred.NextRefreshAfter.Before(time.Now()) {
		t.Fatalf("standby deferral did not re-arm NextRefreshAfter: %s", deferred.NextRefreshAfter)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after rewritten NextRefreshAfter error = %v, want request recovery", errExec)
	}
}

type issue9274InvalidGrantExecutor struct {
	issue9274Executor
}

func (e *issue9274InvalidGrantExecutor) Refresh(ctx context.Context, _ *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	return nil, fmt.Errorf(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Bad Request"}`)
}

type issue9274InvalidGrantThenSuccessExecutor struct {
	issue9274Executor
}

func (e *issue9274InvalidGrantThenSuccessExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	count := e.refreshes
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	if count == 1 {
		return nil, fmt.Errorf(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Bad Request"}`)
	}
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

func TestClaudeRefreshFailureBackoffSurvivesPersistMerge_Issue9274(t *testing.T) {
	saveStarted := make(chan struct{})
	releaseSave := make(chan struct{})
	var saveOnce sync.Once
	store := &blockingTestAuthStore{
		onSave: func() {
			saveOnce.Do(func() {
				close(saveStarted)
				<-releaseSave
			})
		},
	}
	ctx := context.Background()
	manager := NewManager(store, nil, nil)
	exec := &issue9274FailOnceExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(WithSkipPersist(ctx), &Auth{
		ID:       "claude-standby-refresh-backoff-persist",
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

	path := filepath.Join(t.TempDir(), registered.ID+".json")
	data := []byte(`{"type":"claude"}`)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	snapshot := &Auth{
		ID:       registered.ID,
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Attributes: map[string]string{AttributePath: path},
	}
	snapshot.BindFileSnapshot(path, data)

	done := make(chan error, 1)
	go func() {
		_, errUpdate := manager.Update(ctx, snapshot)
		done <- errUpdate
	}()
	<-saveStarted
	manager.mu.Lock()
	live := manager.auths[registered.ID]
	base := live.Clone()
	manager.mu.Unlock()
	if errRefresh := manager.recordRefreshFailure(ctx, registered.ID, base, "expired-access", 0, false, time.Now(), fmt.Errorf("temporary oauth failure")); errRefresh == nil {
		close(releaseSave)
		t.Fatal("recordRefreshFailure() = nil, want transient failure")
	}
	close(releaseSave)
	if errUpdate := <-done; errUpdate != nil {
		t.Fatalf("snapshot persist error = %v", errUpdate)
	}

	got, ok := manager.GetByID(registered.ID)
	if !ok || got == nil {
		t.Fatal("credential missing after persist merge")
	}
	manager.mu.Lock()
	deadline := manager.auths[registered.ID].refreshFailureRetryAfter
	manager.mu.Unlock()
	if deadline.IsZero() || !deadline.After(time.Now()) {
		t.Fatalf("refreshFailureRetryAfter = %s, want concurrent failure backoff preserved across persist", deadline)
	}
}

func TestClaudeTransientRefreshFailureRecoversWithoutRefreshError_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-persisted",
		Provider: "claude",
		Status:   StatusError,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Unavailable:      true,
		NextRefreshAfter: time.Now().Add(-time.Second),
		StatusMessage:    "token expired",
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() after persisted refresh failure error = %v, want request recovery", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery refresh without in-memory RefreshError", refreshes)
	}
}

func TestClaudeExpiredTokenRequestRefreshUsesSingleSchedulerPick_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-expired-scheduler",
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

	scheduler := &fakePluginScheduler{
		handled: true,
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want success after on-demand refresh", errExec)
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 successful selection reused after refresh", scheduler.calls)
	}
}

func TestClaudeConcurrentFailedRefreshHonorsBackoff_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	exec := &issue9274BlockingFailExecutor{started: started, release: release}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-fail",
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
		_, errRefresh := manager.refreshAuthForRequest(withExpiredAccessTokenRefresh(ctx), registered.ID, "expired-access")
		errCh <- errRefresh
	}()
	<-started
	go func() {
		_, errRefresh := manager.refreshAuthForRequest(withExpiredAccessTokenRefresh(ctx), registered.ID, "expired-access")
		errCh <- errRefresh
	}()
	close(release)
	for i := 0; i < 2; i++ {
		if errRefresh := <-errCh; errRefresh == nil {
			t.Fatal("concurrent refresh succeeded, want failure")
		}
	}
	if got := exec.refreshCount(); got != 1 {
		t.Fatalf("refresh calls = %d, want 1 failed refresh shared by queued requests", got)
	}
}

func TestClaudeRefreshBackoffSurvivesSuccessfulMarkResult_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274FailOnceExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-backoff-after-success",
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

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded after the first request refresh failed, want failure")
	}
	manager.mu.Lock()
	live := manager.auths[registered.ID]
	retryAfter := live.refreshFailureRetryAfter
	version := live.CredentialVersion
	epoch := live.RegistrationEpoch
	manager.mu.Unlock()
	if retryAfter.Before(time.Now()) {
		t.Fatalf("refreshFailureRetryAfter = %s, want future backoff", retryAfter)
	}

	manager.MarkResult(ctx, Result{
		AuthID:            registered.ID,
		Provider:          "claude",
		Model:             "claude-opus-5-5",
		Success:           true,
		CompletedResponse: true,
		AccessToken:       "expired-access",
		CredentialVersion: version,
		RegistrationEpoch: epoch,
	})
	manager.mu.Lock()
	live = manager.auths[registered.ID]
	statusMessage := live.StatusMessage
	unavailable := live.Unavailable
	retryAfter = live.refreshFailureRetryAfter
	manager.mu.Unlock()
	if retryAfter.Before(time.Now()) {
		t.Fatalf("refreshFailureRetryAfter = %s, want backoff preserved after successful MarkResult", retryAfter)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded during refresh backoff after a late successful result, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 failed refresh; status=%q unavailable=%v", refreshes, statusMessage, unavailable)
	}
}

func TestClaudeZeroWeightExpiredAuthIsNotRequestRefreshed_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &WeightedRoundRobinSelector{}, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-zero-weight",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeWeight: "0",
		},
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

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded with only a zero-weight Claude credential, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 for a zero-weight credential the selector cannot pick", refreshes)
	}
}

func TestPublicRequestRefreshReadinessMarker_Issue9274(t *testing.T) {
	ctx := WithRequestRefreshReadiness(context.Background())
	if !HasRequestRefreshReadiness(ctx) {
		t.Fatal("HasRequestRefreshReadiness() = false, want true for the public request marker")
	}
	if !baseauth.HasRequestRefreshReadiness(ctx) {
		t.Fatal("public WithRequestRefreshReadiness did not set the platform readiness marker")
	}
}

type issue9274BlockingFailExecutor struct {
	issue9274Executor
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *issue9274BlockingFailExecutor) Refresh(ctx context.Context, _ *Auth) (*Auth, error) {
	e.once.Do(func() { close(e.started) })
	<-e.release
	e.mu.Lock()
	e.refreshes++
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	return nil, fmt.Errorf("temporary oauth failure")
}

func (e *issue9274BlockingFailExecutor) refreshCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.refreshes
}

func TestClaudeSessionAffinityCooldownDoesNotPickTwice_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-session-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-session-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	scheduler := &fakePluginScheduler{handled: false}
	manager.SetPluginScheduler(scheduler)

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-never"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID == "" {
		t.Fatal("initial Execute() did not record a bound credential")
	}
	if scheduler.calls != 1 {
		t.Fatalf("initial scheduler picks = %d, want 1", scheduler.calls)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	live, ok := manager.GetByID(boundID)
	if !ok || live == nil {
		t.Fatalf("bound credential %s missing after cooldown", boundID)
	}
	blocked, _, _ := isAuthBlockedForModel(live, "claude-opus-5-5", time.Now())
	if !blocked {
		t.Fatalf("bound credential %s was not blocked after quota failure", boundID)
	}

	before := scheduler.calls
	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errExec == nil {
		t.Fatal("Execute() succeeded after bound credential cooldown, want session_auth_unavailable")
	}
	if got := scheduler.calls - before; got != 1 {
		t.Fatalf("scheduler picks after bound cooldown = %d, want 1", got)
	}
}

func TestClaudeSessionAffinityCooldownDoesNotRefreshExpiredSibling_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-session-expired-sibling-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-session-expired-sibling-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	scheduler := &fakePluginScheduler{handled: false}
	manager.SetPluginScheduler(scheduler)
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-expired-sibling"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID != authA.ID {
		t.Fatalf("bound credential = %s, want %s so the sibling stays expired", boundID, authA.ID)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	before := scheduler.calls
	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errExec == nil {
		t.Fatal("Execute() succeeded after bound cooldown with an expired sibling, want refusal")
	}
	if got := scheduler.calls - before; got > 1 {
		t.Fatalf("scheduler picks after bound cooldown = %d, want at most 1", got)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 for an expired sibling the session cannot use", refreshes)
	}
}

func TestClaudeSessionAffinityExpiredBoundAuthPicksOnce_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-session-expired-bound-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-session-expired-bound-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-expired-bound"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() after bound token expiry error = %v, want refresh and success", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the expired bound credential", refreshes)
	}
	if served != boundID {
		t.Fatalf("served credential = %s, want bound %s", served, boundID)
	}
}

func TestClaudeCountTokensRebindNeverRefreshesExpiredSibling_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-count-session-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-count-session-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-count"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID != authA.ID {
		t.Fatalf("bound credential = %s, want %s", boundID, authA.ID)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errCount := manager.ExecuteCount(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errCount != nil {
		t.Fatalf("ExecuteCount() error = %v, want sibling refresh and success", errCount)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 expired sibling renewal for count-tokens", refreshes)
	}
}

func TestClaudePinnedRequestDoesNotRefreshConflictingAffinityBinding_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-pin-session-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-pin-session-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-pin"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	pinnedID := authB.ID
	if boundID == authB.ID {
		pinnedID = authA.ID
	}

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	pinOpts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-pin"}},
		Metadata: map[string]any{
			cliproxyexecutor.PinnedAuthMetadataKey: pinnedID,
		},
	}
	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, pinOpts); errExec != nil {
		t.Fatalf("pinned Execute() error = %v, want success on the healthy pinned credential", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 when the request is pinned to a different healthy credential", refreshes)
	}
	if served != pinnedID {
		t.Fatalf("served credential = %s, want pinned %s", served, pinnedID)
	}
}

func TestClaudeAffinityDoesNotRefreshIndependentlyBlockedBinding_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-blocked-bind-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-blocked-bind-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-blocked-bind"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want failover to the healthy sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 when the bound credential is independently blocked", refreshes)
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want healthy sibling %s", served, siblingID)
	}
}

func TestClaudeAffinityDoesNotRefreshZeroWeightBinding_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &WeightedRoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-zero-bind-a",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeWeight: "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-zero-bind-b",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeWeight: "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-zero-bind"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	manager.mu.Lock()
	bound := manager.auths[boundID]
	if bound.Attributes == nil {
		bound.Attributes = make(map[string]string)
	}
	bound.Attributes[AttributeWeight] = "0"
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want failover to the positive-weight sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 when the bound credential has weight 0", refreshes)
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want positive-weight sibling %s", served, siblingID)
	}
}

func TestClaudeAffinityDoesNotRefreshUnsupportedModelBinding_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-model-bind-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-model-bind-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-model-bind"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	reg.RegisterClient(boundID, "claude", []*registry.ModelInfo{{ID: "claude-sonnet-4-5"}})
	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}
	if manager.authSupportsRouteModel(reg, snapshot, "claude-opus-5-5") {
		t.Fatal("bound credential still supports claude-opus-5-5 after model reregistration")
	}

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want failover to the sibling that still supports the model", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 when the bound credential no longer supports the route model", refreshes)
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want model-supporting sibling %s", served, siblingID)
	}
}

func TestClaudeRefreshSelectorReloadDoesNotRace_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-selector-reload",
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

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			manager.SetSelector(&WeightedRoundRobinSelector{})
			manager.SetSelector(&RoundRobinSelector{})
		}
	}()
	for i := 0; i < 20; i++ {
		exec.mu.Lock()
		beforeRefresh := exec.refreshes
		exec.mu.Unlock()
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
			t.Fatalf("Execute() iteration %d error = %v, want request-driven recovery", i, errExec)
		}
		exec.mu.Lock()
		refreshes := exec.refreshes - beforeRefresh
		exec.mu.Unlock()
		if refreshes == 0 {
			t.Fatalf("Execute() iteration %d refreshed 0 times, want recovery of the re-expired token", i)
		}
		manager.mu.Lock()
		var snapshot *Auth
		if current := manager.auths[registered.ID]; current != nil {
			current.Metadata["access_token"] = "expired-access"
			current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			snapshot = current.Clone()
		}
		manager.mu.Unlock()
		if snapshot != nil && manager.scheduler != nil {
			manager.scheduler.upsertAuth(snapshot)
		}
	}
	<-done
}

type issue9274CodexExecutor struct {
	issue9274Executor
}

func (e *issue9274CodexExecutor) Identifier() string { return "codex" }

func TestClaudeAffinityDoesNotRefreshBindingOutsideProviderSet_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	claudeExec := &issue9274Executor{}
	codexExec := &issue9274CodexExecutor{}
	manager.RegisterExecutor(claudeExec)
	manager.RegisterExecutor(codexExec)

	claudeAuth, errClaude := manager.Register(ctx, &Auth{
		ID:       "claude-standby-provider-bind",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-claude",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errClaude != nil {
		t.Fatal(errClaude)
	}
	codexAuth, errCodex := manager.Register(ctx, &Auth{
		ID:       "codex-standby-provider-bind",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token": "valid-access-codex",
			"expired":      time.Now().Add(4 * time.Hour).Format(time.RFC3339),
		},
	})
	if errCodex != nil {
		t.Fatal(errCodex)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(claudeAuth.ID, "claude", []*registry.ModelInfo{{ID: "shared-alias-9274"}})
	reg.RegisterClient(codexAuth.ID, "codex", []*registry.ModelInfo{{ID: "shared-alias-9274"}})
	t.Cleanup(func() {
		reg.UnregisterClient(claudeAuth.ID)
		reg.UnregisterClient(codexAuth.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-provider-bind"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "shared-alias-9274"}, opts); errExec != nil {
		t.Fatalf("initial Claude Execute() error = %v, want session bind", errExec)
	}

	manager.mu.Lock()
	bound := manager.auths[claudeAuth.ID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	claudeExec.mu.Lock()
	beforeRefresh := claudeExec.refreshes
	claudeExec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: "shared-alias-9274"}, opts); errExec != nil {
		t.Fatalf("Codex Execute() error = %v, want success on the Codex credential", errExec)
	}
	claudeExec.mu.Lock()
	refreshes := claudeExec.refreshes - beforeRefresh
	claudeExec.mu.Unlock()
	codexExec.mu.Lock()
	served := codexExec.lastAuthID
	codexExec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("Claude refresh calls = %d, want 0 when the request provider set excludes Claude", refreshes)
	}
	if served != codexAuth.ID {
		t.Fatalf("served credential = %s, want Codex %s", served, codexAuth.ID)
	}
}

func TestClaudePostRefreshSchedulerRejectIsPropagated_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-reject-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-reject-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	var picks int
	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			picks++
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{
				Handled:                 true,
				Reject:                  true,
				RejectCode:              "usage_limit_reached",
				RejectReason:            "Plan quota exhausted",
				RejectHTTPStatus:        http.StatusTooManyRequests,
				RejectRetryAfterSeconds: 3600,
			}, true, nil
		},
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want scheduler rejection after refresh")
	}
	if !IsExplicitSchedulerRejection(errExec) {
		t.Fatalf("Execute() error = %v, want explicit scheduler rejection", errExec)
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusTooManyRequests {
		t.Fatalf("statusCodeFromError() = %d, want 429", gotStatus)
	}
	if gotRetry := SafeResponseHeaders(errExec).Get("Retry-After"); gotRetry != "3600" {
		t.Fatalf("Retry-After = %q, want 3600", gotRetry)
	}
	if picks != 1 {
		t.Fatalf("scheduler picks = %d, want 1 rejection after the recovered pool is ready", picks)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 2 {
		t.Fatalf("refresh calls = %d, want 2 so the plugin can reject from the full post-refresh pool", refreshes)
	}
}

func TestClaudePluginSchedulerDoesNotRefreshNativeAffinityBinding_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-bind-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-bind-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-plugin-bind"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == siblingID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: siblingID}, true, nil
				}
			}
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin selection of the healthy sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 when a full scheduler plugin owns selection", refreshes)
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want healthy sibling %s", served, siblingID)
	}
}

func TestClaudeDecliningPluginSchedulerRefreshesExpiredNeverBoundAuth_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-decline-bound-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-decline-bound-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-decline-bound"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{handled: false})
	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want native affinity recovery after the plugin declined", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the expired bound credential", refreshes)
	}
	if served != boundID {
		t.Fatalf("served credential = %s, want bound %s", served, boundID)
	}
}

func TestClaudeFullSchedulerNeverRebindRecoversExpiredPool_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-never-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-never-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-plugin-never"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	manager.mu.Lock()
	for _, id := range []string{authA.ID, authB.ID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-access"
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		snapshot := current.Clone()
		if manager.scheduler != nil {
			manager.scheduler.upsertAuth(snapshot)
		}
	}
	manager.mu.Unlock()

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery after expired tokens", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if refreshes == 0 {
		t.Fatal("refresh calls = 0, want recovery of an expired credential while the full scheduler owns selection")
	}
}

func TestClaudeFullSchedulerNeverRebindRecoversExpiredSibling_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	cases := []struct {
		name  string
		setup func(*testing.T, *Manager, string)
	}{
		{
			name: "bound quota cooldown",
			setup: func(t *testing.T, manager *Manager, boundID string) {
				t.Helper()
				retryAfter := time.Hour
				manager.MarkResult(context.Background(), Result{
					AuthID:     boundID,
					Provider:   "claude",
					Model:      "claude-opus-5-5",
					Success:    false,
					RetryAfter: &retryAfter,
					Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
				})
			},
		},
		{
			name: "bound expired without refresh token",
			setup: func(t *testing.T, manager *Manager, boundID string) {
				t.Helper()
				manager.mu.Lock()
				bound := manager.auths[boundID]
				bound.Metadata["access_token"] = "expired-access"
				bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
				delete(bound.Metadata, "refresh_token")
				snapshot := bound.Clone()
				manager.mu.Unlock()
				if manager.scheduler != nil {
					manager.scheduler.upsertAuth(snapshot)
				}
			},
		},
		{
			name: "bound refresh backoff",
			setup: func(t *testing.T, manager *Manager, boundID string) {
				t.Helper()
				manager.mu.Lock()
				bound := manager.auths[boundID]
				bound.Metadata["access_token"] = "expired-access"
				bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
				bound.refreshFailureRetryAfter = time.Now().Add(5 * time.Minute)
				snapshot := bound.Clone()
				manager.mu.Unlock()
				if manager.scheduler != nil {
					manager.scheduler.upsertAuth(snapshot)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &RoundRobinSelector{},
				RebindOn: SessionAffinityRebindOnNever,
			})
			t.Cleanup(selector.Stop)
			manager := NewManager(nil, selector, nil)
			exec := &issue9274Executor{}
			manager.RegisterExecutor(exec)

			authA, errA := manager.Register(ctx, &Auth{
				ID:       "claude-standby-plugin-sibling-a-" + strings.ReplaceAll(tc.name, " ", "-"),
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-access-a",
					"refresh_token": "claude-refresh-a",
					"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
					"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				},
			})
			if errA != nil {
				t.Fatal(errA)
			}
			authB, errB := manager.Register(ctx, &Auth{
				ID:       "claude-standby-plugin-sibling-b-" + strings.ReplaceAll(tc.name, " ", "-"),
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-access-b",
					"refresh_token": "claude-refresh-b",
					"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
					"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
				},
			})
			if errB != nil {
				t.Fatal(errB)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			t.Cleanup(func() {
				reg.UnregisterClient(authA.ID)
				reg.UnregisterClient(authB.ID)
			})

			opts := cliproxyexecutor.Options{
				Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-plugin-sibling-" + tc.name}},
				Metadata: map[string]any{},
			}
			if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
				t.Fatalf("initial Execute() error = %v, want session bind", errExec)
			}
			exec.mu.Lock()
			boundID := exec.lastAuthID
			exec.mu.Unlock()
			siblingID := authB.ID
			if boundID == authB.ID {
				siblingID = authA.ID
			}

			tc.setup(t, manager, boundID)
			manager.mu.Lock()
			sibling := manager.auths[siblingID]
			sibling.Metadata["access_token"] = "expired-access"
			sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			siblingSnapshot := sibling.Clone()
			manager.mu.Unlock()
			if manager.scheduler != nil {
				manager.scheduler.upsertAuth(siblingSnapshot)
			}

			manager.SetPluginScheduler(&fakePluginScheduler{
				pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					if len(req.Candidates) == 0 {
						return pluginapi.SchedulerPickResponse{}, false, nil
					}
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
				},
			})

			exec.mu.Lock()
			beforeRefresh := exec.refreshes
			exec.mu.Unlock()
			if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
				t.Fatalf("Execute() error = %v, want plugin recovery of the expired sibling", errExec)
			}
			exec.mu.Lock()
			refreshes := exec.refreshes - beforeRefresh
			served := exec.lastAuthID
			exec.mu.Unlock()
			if refreshes == 0 {
				t.Fatal("refresh calls = 0, want recovery of the expired sibling")
			}
			if served != siblingID {
				t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
			}
		})
	}
}

func TestClaudeStatusAwarePluginSchedulerRecoversExpiredSibling_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-status-plugin-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-status-plugin-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-status-plugin"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.mu.Lock()
	sibling := manager.auths[siblingID]
	sibling.Metadata["access_token"] = "expired-access"
	sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	siblingSnapshot := sibling.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(siblingSnapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			for _, candidate := range req.Candidates {
				if candidate.Status != string(StatusActive) {
					return pluginapi.SchedulerPickResponse{}, false, nil
				}
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want status-aware plugin recovery of the expired sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes == 0 {
		t.Fatal("refresh calls = 0, want recovery of the expired sibling")
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
	}
}

func TestClaudeRejectingPluginSchedulerDoesNotRefreshBeforeReject_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-reject-plugin-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-reject-plugin-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-reject-plugin"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.mu.Lock()
	sibling := manager.auths[siblingID]
	sibling.Metadata["access_token"] = "expired-access"
	sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	siblingSnapshot := sibling.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(siblingSnapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{
				Handled:                 true,
				Reject:                  true,
				RejectCode:              "usage_limit_reached",
				RejectReason:            "Plan quota exhausted",
				RejectHTTPStatus:        http.StatusTooManyRequests,
				RejectRetryAfterSeconds: 3600,
			}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errExec == nil {
		t.Fatal("Execute() succeeded, want scheduler rejection")
	}
	if !IsExplicitSchedulerRejection(errExec) {
		t.Fatalf("Execute() error = %v, want explicit scheduler rejection", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 before propagating the scheduler rejection", refreshes)
	}
}

func TestClaudeStatusAwarePluginSchedulerRecoversRefreshFailedSibling_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-status-refresh-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-status-refresh-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-status-refresh"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.mu.Lock()
	sibling := manager.auths[siblingID]
	sibling.Metadata["access_token"] = "expired-access"
	sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	sibling.Status = StatusError
	sibling.Unavailable = true
	sibling.StatusMessage = "token expired"
	sibling.refreshFailureRetryAfter = time.Now().Add(-time.Second)
	siblingSnapshot := sibling.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(siblingSnapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			for _, candidate := range req.Candidates {
				if candidate.Status != string(StatusActive) {
					return pluginapi.SchedulerPickResponse{}, false, nil
				}
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want status-aware plugin recovery of the refresh-failed sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes == 0 {
		t.Fatal("refresh calls = 0, want recovery of the refresh-failed sibling")
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
	}
}

func TestClaudePluginSchedulerProbeOmitsUnrefreshableExpiredAuth_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-omit-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-omit-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-omit"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	delete(bound.Metadata, "refresh_token")
	boundSnapshot := bound.Clone()
	sibling := manager.auths[siblingID]
	sibling.Metadata["access_token"] = "expired-access"
	sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	siblingSnapshot := sibling.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(boundSnapshot)
		manager.scheduler.upsertAuth(siblingSnapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) != 1 || req.Candidates[0].ID != siblingID {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: siblingID}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery of the refreshable sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes == 0 {
		t.Fatal("refresh calls = 0, want recovery of the refreshable sibling")
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
	}
}

func TestClaudePluginSchedulerProbeMatchesPostRefreshPick_Issue9274(t *testing.T) {
	handleExactSet := func(wantIDs ...string) *fakePluginScheduler {
		want := make(map[string]struct{}, len(wantIDs))
		for _, id := range wantIDs {
			want[id] = struct{}{}
		}
		return &fakePluginScheduler{
			pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				if len(req.Candidates) != len(want) {
					return pluginapi.SchedulerPickResponse{}, false, nil
				}
				for _, candidate := range req.Candidates {
					if _, ok := want[candidate.ID]; !ok {
						return pluginapi.SchedulerPickResponse{}, false, nil
					}
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
			},
		}
	}

	t.Run("pin", func(t *testing.T) {
		ctx := context.Background()
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager := NewManager(nil, selector, nil)
		exec := &issue9274Executor{}
		manager.RegisterExecutor(exec)

		authA, errA := manager.Register(ctx, &Auth{
			ID:       "claude-standby-probe-pin-a",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "valid-access-a",
				"refresh_token": "claude-refresh-a",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errA != nil {
			t.Fatal(errA)
		}
		authB, errB := manager.Register(ctx, &Auth{
			ID:       "claude-standby-probe-pin-b",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "valid-access-b",
				"refresh_token": "claude-refresh-b",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errB != nil {
			t.Fatal(errB)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		t.Cleanup(func() {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
		})

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-pin"}},
			Metadata: map[string]any{},
		}
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
			t.Fatalf("initial Execute() error = %v, want session bind", errExec)
		}

		manager.mu.Lock()
		for _, id := range []string{authA.ID, authB.ID} {
			current := manager.auths[id]
			current.Metadata["access_token"] = "expired-access"
			current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			snapshot := current.Clone()
			if manager.scheduler != nil {
				manager.scheduler.upsertAuth(snapshot)
			}
		}
		manager.mu.Unlock()

		manager.SetPluginScheduler(handleExactSet(authB.ID))
		pinOpts := cliproxyexecutor.Options{
			Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-pin"}},
			Metadata: map[string]any{
				cliproxyexecutor.PinnedAuthMetadataKey: authB.ID,
			},
		}
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, pinOpts); errExec != nil {
			t.Fatalf("pinned Execute() error = %v, want plugin recovery of the pinned credential", errExec)
		}
		exec.mu.Lock()
		served := exec.lastAuthID
		exec.mu.Unlock()
		if served != authB.ID {
			t.Fatalf("served credential = %s, want pinned %s", served, authB.ID)
		}
	})

	t.Run("zero weight", func(t *testing.T) {
		ctx := context.Background()
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &WeightedRoundRobinSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager := NewManager(nil, selector, nil)
		exec := &issue9274Executor{}
		manager.RegisterExecutor(exec)

		authA, errA := manager.Register(ctx, &Auth{
			ID:       "claude-standby-probe-weight-a",
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				AttributeWeight: "1",
			},
			Metadata: map[string]any{
				"access_token":  "valid-access-a",
				"refresh_token": "claude-refresh-a",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errA != nil {
			t.Fatal(errA)
		}
		authB, errB := manager.Register(ctx, &Auth{
			ID:       "claude-standby-probe-weight-b",
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				AttributeWeight: "1",
			},
			Metadata: map[string]any{
				"access_token":  "valid-access-b",
				"refresh_token": "claude-refresh-b",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errB != nil {
			t.Fatal(errB)
		}
		authC, errC := manager.Register(ctx, &Auth{
			ID:       "claude-standby-probe-weight-c",
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				AttributeWeight: "0",
			},
			Metadata: map[string]any{
				"access_token":  "valid-access-c",
				"refresh_token": "claude-refresh-c",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
			},
		})
		if errC != nil {
			t.Fatal(errC)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(authC.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		t.Cleanup(func() {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
			reg.UnregisterClient(authC.ID)
		})

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-weight"}},
			Metadata: map[string]any{},
		}
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
			t.Fatalf("initial Execute() error = %v, want session bind", errExec)
		}
		exec.mu.Lock()
		boundID := exec.lastAuthID
		exec.mu.Unlock()
		if boundID == authC.ID {
			t.Fatal("zero-weight credential should not receive the initial bind")
		}
		siblingID := authB.ID
		if boundID == authB.ID {
			siblingID = authA.ID
		}

		manager.mu.Lock()
		bound := manager.auths[boundID]
		bound.Metadata["access_token"] = "expired-access"
		bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		delete(bound.Metadata, "refresh_token")
		boundSnapshot := bound.Clone()
		sibling := manager.auths[siblingID]
		sibling.Metadata["access_token"] = "expired-access"
		sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		siblingSnapshot := sibling.Clone()
		zero := manager.auths[authC.ID]
		zero.Metadata["access_token"] = "expired-access"
		zero.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		zeroSnapshot := zero.Clone()
		manager.mu.Unlock()
		if manager.scheduler != nil {
			manager.scheduler.upsertAuth(boundSnapshot)
			manager.scheduler.upsertAuth(siblingSnapshot)
			manager.scheduler.upsertAuth(zeroSnapshot)
		}

		manager.SetPluginScheduler(handleExactSet(siblingID))
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
			t.Fatalf("Execute() error = %v, want plugin recovery of the positive-weight sibling", errExec)
		}
		exec.mu.Lock()
		served := exec.lastAuthID
		exec.mu.Unlock()
		if served != siblingID {
			t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
		}
	})

	t.Run("mixed providers", func(t *testing.T) {
		ctx := context.Background()
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		t.Cleanup(selector.Stop)
		manager := NewManager(nil, selector, nil)
		claudeExec := &issue9274Executor{}
		codexExec := &issue9274CodexExecutor{}
		manager.RegisterExecutor(claudeExec)
		manager.RegisterExecutor(codexExec)

		authA, errA := manager.Register(ctx, &Auth{
			ID:       "claude-standby-probe-mixed-a",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "valid-access-a",
				"refresh_token": "claude-refresh-a",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errA != nil {
			t.Fatal(errA)
		}
		authB, errB := manager.Register(ctx, &Auth{
			ID:       "claude-standby-probe-mixed-b",
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "valid-access-b",
				"refresh_token": "claude-refresh-b",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errB != nil {
			t.Fatal(errB)
		}
		codexAuth, errCodex := manager.Register(ctx, &Auth{
			ID:       "codex-standby-probe-mixed",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "expired-codex",
				"refresh_token": "codex-refresh",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			},
		})
		if errCodex != nil {
			t.Fatal(errCodex)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "shared-alias-9274-probe"}})
		reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "shared-alias-9274-probe"}})
		reg.RegisterClient(codexAuth.ID, "codex", []*registry.ModelInfo{{ID: "shared-alias-9274-probe"}})
		t.Cleanup(func() {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
			reg.UnregisterClient(codexAuth.ID)
		})

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-mixed"}},
			Metadata: map[string]any{},
		}
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "shared-alias-9274-probe"}, opts); errExec != nil {
			t.Fatalf("initial Execute() error = %v, want session bind", errExec)
		}
		claudeExec.mu.Lock()
		boundID := claudeExec.lastAuthID
		claudeExec.mu.Unlock()
		siblingID := authB.ID
		if boundID == authB.ID {
			siblingID = authA.ID
		}

		manager.mu.Lock()
		bound := manager.auths[boundID]
		bound.Metadata["access_token"] = "expired-access"
		bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		delete(bound.Metadata, "refresh_token")
		boundSnapshot := bound.Clone()
		sibling := manager.auths[siblingID]
		sibling.Metadata["access_token"] = "expired-access"
		sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		siblingSnapshot := sibling.Clone()
		manager.mu.Unlock()
		if manager.scheduler != nil {
			manager.scheduler.upsertAuth(boundSnapshot)
			manager.scheduler.upsertAuth(siblingSnapshot)
		}

		manager.SetPluginScheduler(handleExactSet(siblingID))
		if _, errExec := manager.Execute(ctx, []string{"claude", "codex"}, cliproxyexecutor.Request{Model: "shared-alias-9274-probe"}, opts); errExec != nil {
			t.Fatalf("Execute() error = %v, want plugin recovery of the Claude sibling", errExec)
		}
		claudeExec.mu.Lock()
		served := claudeExec.lastAuthID
		claudeExec.mu.Unlock()
		if served != siblingID {
			t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
		}
	})
}

func TestClaudeNeverRebindPluginRecoveryUsesSingleSchedulerPick_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-never-single-pick",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-never-single-pick"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	manager.mu.Lock()
	current := manager.auths[registered.ID]
	current.Metadata["access_token"] = "expired-access"
	current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the expired bound credential", errExec)
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 successful selection after refresh", scheduler.calls)
	}
}

func TestClaudePluginSchedulerProbeExcludesTriedAuth_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-tried-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-tried-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-tried"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	manager.mu.Lock()
	for _, id := range []string{authA.ID, authB.ID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-access"
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		snapshot := current.Clone()
		if manager.scheduler != nil {
			manager.scheduler.upsertAuth(snapshot)
		}
	}
	manager.mu.Unlock()

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) != 1 || req.Candidates[0].ID != siblingID {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: siblingID}, true, nil
		},
	})

	tried := map[string]struct{}{boundID: {}}
	auth, _, _, errPick := manager.pickNextMixedWithLazyDiscovery(ctx, []string{"claude"}, "claude-opus-5-5", opts, tried)
	if errPick != nil {
		t.Fatalf("pickNextMixedWithLazyDiscovery() error = %v, want recovery of the untried sibling", errPick)
	}
	if auth == nil || auth.ID != siblingID {
		t.Fatalf("picked credential = %v, want sibling %s", auth, siblingID)
	}
}

func TestClaudePluginSchedulerProbeRequiresSelectionID_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-selection-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-selection-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-selection"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authB.ID
	if boundID == authB.ID {
		siblingID = authA.ID
	}

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	delete(bound.Metadata, "refresh_token")
	boundSnapshot := bound.Clone()
	sibling := manager.auths[siblingID]
	sibling.Metadata["access_token"] = "expired-access"
	sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	siblingSnapshot := sibling.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(boundSnapshot)
		manager.scheduler.upsertAuth(siblingSnapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			raw, _ := req.Options.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
			if strings.TrimSpace(raw) == "" || len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: siblingID}, true, nil
		},
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery that received a selection ID", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if served != siblingID {
		t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
	}
}

func TestClaudeNeverRebindDelegateBuiltinUsesSingleSchedulerPick_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-never-delegate-pick",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-never-delegate-pick"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	manager.mu.Lock()
	current := manager.auths[registered.ID]
	current.Metadata["access_token"] = "expired-access"
	current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := current.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want builtin recovery of the expired bound credential", errExec)
	}
	if scheduler.calls < 1 {
		t.Fatalf("scheduler picks = %d, want builtin delegation after refresh", scheduler.calls)
	}
}

func TestClaudeNeverRebindDelegateBuiltinHonorsExcludeCandidates_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-delegate-exclude-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-delegate-exclude-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-delegate-exclude"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	manager.mu.Lock()
	for _, id := range []string{authA.ID, authB.ID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-access"
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		snapshot := current.Clone()
		if manager.scheduler != nil {
			manager.scheduler.upsertAuth(snapshot)
		}
	}
	manager.mu.Unlock()

	excludedID := authA.ID
	wantID := authB.ID
	if authB.ID < authA.ID {
		excludedID = authB.ID
		wantID = authA.ID
	}
	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
				ExcludeCandidates: []string{excludedID},
			}, true, nil
		},
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want builtin recovery that honors ExcludeCandidates", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if served != wantID {
		t.Fatalf("served credential = %s, want %s after excluding %s", served, wantID, excludedID)
	}
}

func TestClaudeUnhandledHandledFlagDoesNotBlockBoundRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unhandled-flag-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unhandled-flag-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-unhandled-flag"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "missing-auth"}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want bound recovery after an unusable plugin response", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the expired bound credential", refreshes)
	}
	if served != boundID {
		t.Fatalf("served credential = %s, want bound %s", served, boundID)
	}
}

func TestClaudeNeverRebindDelegateBuiltinFillFirstUsesFullPostRefreshPool_Issue9274(t *testing.T) {
	for attempt := 0; attempt < 40; attempt++ {
		ctx := context.Background()
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &FillFirstSelector{},
			RebindOn: SessionAffinityRebindOnNever,
		})
		manager := NewManager(nil, selector, nil)
		exec := &issue9274Executor{}
		manager.RegisterExecutor(exec)

		authA, errA := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-delegate-fill-pool-a-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "valid-access-a",
				"refresh_token": "claude-refresh-a",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errA != nil {
			selector.Stop()
			t.Fatal(errA)
		}
		authB, errB := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-delegate-fill-pool-b-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "valid-access-b",
				"refresh_token": "claude-refresh-b",
				"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errB != nil {
			selector.Stop()
			t.Fatal(errB)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})

		opts := cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {fmt.Sprintf("sess-9274-delegate-fill-pool-%d", attempt)}},
			Metadata: map[string]any{},
		}
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
			selector.Stop()
			t.Fatalf("attempt %d: initial Execute() error = %v, want session bind", attempt, errExec)
		}

		manager.mu.Lock()
		for _, id := range []string{authA.ID, authB.ID} {
			current := manager.auths[id]
			current.Metadata["access_token"] = "expired-access"
			current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			snapshot := current.Clone()
			if manager.scheduler != nil {
				manager.scheduler.upsertAuth(snapshot)
			}
		}
		manager.mu.Unlock()

		manager.SetPluginScheduler(&fakePluginScheduler{
			pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				if len(req.Candidates) == 0 {
					return pluginapi.SchedulerPickResponse{}, false, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst}, true, nil
			},
		})

		wantID := authA.ID
		if authB.ID < authA.ID {
			wantID = authB.ID
		}
		exec.mu.Lock()
		beforeRefresh := exec.refreshes
		exec.mu.Unlock()
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
			selector.Stop()
			t.Fatalf("attempt %d: Execute() error = %v, want FillFirst recovery from the full post-refresh pool", attempt, errExec)
		}
		exec.mu.Lock()
		refreshes := exec.refreshes - beforeRefresh
		served := exec.lastAuthID
		exec.mu.Unlock()
		refreshedA, okA := manager.GetByID(authA.ID)
		refreshedB, okB := manager.GetByID(authB.ID)
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
		selector.Stop()
		if refreshes != 2 {
			t.Fatalf("attempt %d: refresh calls = %d, want 2 so FillFirst can see the full post-refresh pool", attempt, refreshes)
		}
		if !okA || refreshedA == nil || !refreshedA.HasValidAccessToken(time.Now()) {
			t.Fatalf("attempt %d: credential %s stayed expired after builtin recovery", attempt, authA.ID)
		}
		if !okB || refreshedB == nil || !refreshedB.HasValidAccessToken(time.Now()) {
			t.Fatalf("attempt %d: credential %s stayed expired after builtin recovery", attempt, authB.ID)
		}
		if served != wantID {
			t.Fatalf("attempt %d: served credential = %s, want FillFirst winner %s", attempt, served, wantID)
		}
	}
}

func TestClaudeFillFirstRequestRefreshUsesFullPostRefreshPool_Issue9274(t *testing.T) {
	for attempt := 0; attempt < 40; attempt++ {
		ctx := context.Background()
		manager := NewManager(nil, &FillFirstSelector{}, nil)
		exec := &issue9274Executor{}
		manager.RegisterExecutor(exec)

		authA, errA := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-fill-pool-a-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "expired-access-a",
				"refresh_token": "claude-refresh-a",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errA != nil {
			t.Fatal(errA)
		}
		authB, errB := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-fill-pool-b-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "expired-access-b",
				"refresh_token": "claude-refresh-b",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errB != nil {
			t.Fatal(errB)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})

		wantID := authA.ID
		if authB.ID < authA.ID {
			wantID = authB.ID
		}
		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
			t.Fatalf("attempt %d: Execute() error = %v, want FillFirst recovery from the full post-refresh pool", attempt, errExec)
		}
		exec.mu.Lock()
		refreshes := exec.refreshes
		served := exec.lastAuthID
		exec.mu.Unlock()
		refreshedA, okA := manager.GetByID(authA.ID)
		refreshedB, okB := manager.GetByID(authB.ID)
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
		if refreshes != 2 {
			t.Fatalf("attempt %d: refresh calls = %d, want 2 so FillFirst can see the full post-refresh pool", attempt, refreshes)
		}
		if !okA || refreshedA == nil || !refreshedA.HasValidAccessToken(time.Now()) {
			t.Fatalf("attempt %d: credential %s stayed expired after FillFirst recovery", attempt, authA.ID)
		}
		if !okB || refreshedB == nil || !refreshedB.HasValidAccessToken(time.Now()) {
			t.Fatalf("attempt %d: credential %s stayed expired after FillFirst recovery", attempt, authB.ID)
		}
		if served != wantID {
			t.Fatalf("attempt %d: served credential = %s, want FillFirst winner %s", attempt, served, wantID)
		}
	}
}

func TestClaudePluginPreferenceRequestRefreshUsesFullPostRefreshPool_Issue9274(t *testing.T) {
	for attempt := 0; attempt < 20; attempt++ {
		ctx := context.Background()
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &issue9274Executor{}
		manager.RegisterExecutor(exec)

		authA, errA := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-plugin-pref-a-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "expired-access-a",
				"refresh_token": "claude-refresh-a",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errA != nil {
			t.Fatal(errA)
		}
		authB, errB := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-plugin-pref-b-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "expired-access-b",
				"refresh_token": "claude-refresh-b",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errB != nil {
			t.Fatal(errB)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})

		preferID := authA.ID
		if authB.ID > authA.ID {
			preferID = authB.ID
		}
		manager.SetPluginScheduler(&fakePluginScheduler{
			pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				for _, candidate := range req.Candidates {
					if candidate.ID == preferID {
						return pluginapi.SchedulerPickResponse{Handled: true, AuthID: preferID}, true, nil
					}
				}
				if len(req.Candidates) == 0 {
					return pluginapi.SchedulerPickResponse{}, false, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
			},
		})

		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
			t.Fatalf("attempt %d: Execute() error = %v, want plugin recovery from the full post-refresh pool", attempt, errExec)
		}
		exec.mu.Lock()
		refreshes := exec.refreshes
		served := exec.lastAuthID
		exec.mu.Unlock()
		refreshedA, okA := manager.GetByID(authA.ID)
		refreshedB, okB := manager.GetByID(authB.ID)
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
		if refreshes != 2 {
			t.Fatalf("attempt %d: refresh calls = %d, want 2 so the plugin can see the full post-refresh pool", attempt, refreshes)
		}
		if !okA || refreshedA == nil || !refreshedA.HasValidAccessToken(time.Now()) {
			t.Fatalf("attempt %d: credential %s stayed expired after plugin recovery", attempt, authA.ID)
		}
		if !okB || refreshedB == nil || !refreshedB.HasValidAccessToken(time.Now()) {
			t.Fatalf("attempt %d: credential %s stayed expired after plugin recovery", attempt, authB.ID)
		}
		if served != preferID {
			t.Fatalf("attempt %d: served credential = %s, want plugin preference %s", attempt, served, preferID)
		}
	}
}

type issue9274ContinueExpireExecutor struct {
	issue9274Executor
	manager   *Manager
	expireID  string
	continued bool
}

func (e *issue9274ContinueExpireExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	shouldContinue := !e.continued && auth != nil && auth.ID == e.expireID
	if shouldContinue {
		e.continued = true
	}
	e.mu.Unlock()
	if shouldContinue {
		e.manager.mu.Lock()
		if current := e.manager.auths[e.expireID]; current != nil {
			if current.Metadata == nil {
				current.Metadata = make(map[string]any)
			}
			current.Metadata["access_token"] = "expired-during-attempt"
			current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		}
		e.manager.mu.Unlock()
		return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "server_busy"}
	}
	return e.issue9274Executor.Execute(ctx, auth, req, opts)
}

func TestClaudeAffinityDoesNotRenewTriedBoundCredential_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{
		OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
			"claude": {{
				Status: http.StatusTooManyRequests,
				Match:  []string{"server_busy"},
				Action: RequestScopedActionContinue,
			}},
		},
	})
	exec := &issue9274ContinueExpireExecutor{manager: manager}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-tried-bound-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-tried-bound-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-tried-bound"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authA.ID
	if boundID == authA.ID {
		siblingID = authB.ID
	}
	exec.expireID = boundID

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want sibling failover after request-scoped continue", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 for a tried bound credential that cannot serve this request", refreshes)
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
	}
}

func TestClaudeRoundRobinRecoveryPrefersHigherPriority_Issue9274(t *testing.T) {
	for attempt := 0; attempt < 40; attempt++ {
		ctx := context.Background()
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &issue9274Executor{}
		manager.RegisterExecutor(exec)

		primary, errPrimary := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-priority-primary-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				"priority": "10",
			},
			Metadata: map[string]any{
				"access_token":  "expired-primary",
				"refresh_token": "claude-refresh-primary",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errPrimary != nil {
			t.Fatal(errPrimary)
		}
		backup, errBackup := manager.Register(ctx, &Auth{
			ID:       fmt.Sprintf("claude-standby-priority-backup-%d", attempt),
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				"priority": "1",
			},
			Metadata: map[string]any{
				"access_token":  "expired-backup",
				"refresh_token": "claude-refresh-backup",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errBackup != nil {
			t.Fatal(errBackup)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})

		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
			reg.UnregisterClient(primary.ID)
			reg.UnregisterClient(backup.ID)
			t.Fatalf("attempt %d: Execute() error = %v, want recovery of the higher-priority credential", attempt, errExec)
		}
		exec.mu.Lock()
		refreshes := exec.refreshes
		served := exec.lastAuthID
		exec.mu.Unlock()
		recoveredPrimary, okPrimary := manager.GetByID(primary.ID)
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
		if served != primary.ID {
			t.Fatalf("attempt %d: served credential = %s, want higher-priority %s", attempt, served, primary.ID)
		}
		if refreshes != 1 {
			t.Fatalf("attempt %d: refresh calls = %d, want 1 recovery of the higher-priority credential", attempt, refreshes)
		}
		if !okPrimary || recoveredPrimary == nil || !recoveredPrimary.HasValidAccessToken(time.Now()) {
			t.Fatalf("attempt %d: higher-priority credential %s stayed expired", attempt, primary.ID)
		}
	}
}

type issue9274RequestStopError struct{}

func (issue9274RequestStopError) Error() string { return "claude refresh request stopped" }
func (issue9274RequestStopError) IsRequestStop() bool {
	return true
}

type issue9274RequestStopRefreshExecutor struct {
	issue9274Executor
}

func (e *issue9274RequestStopRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	if !baseauth.HasRequestRefreshReadiness(ctx) {
		return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	}
	return nil, issue9274RequestStopError{}
}

func TestClaudeExpiredTokenRecoveryPropagatesRequestStop_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274RequestStopRefreshExecutor{}
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	expired := time.Now().Add(-time.Minute).Format(time.RFC3339)
	for _, id := range []string{"claude-standby-stop-a", "claude-standby-stop-b"} {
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

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-stop from expired-token renewal")
	}
	if !isRequestStopError(errExec) {
		t.Fatalf("Execute() error = %v, want request-stop from expired-token renewal", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 before the request-stop ends recovery", refreshes)
	}
	if served != "" {
		t.Fatalf("served credential = %s, want none after request-stop", served)
	}
}

func TestClaudeBoundRefreshPropagatesRequestStop_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274RequestStopRefreshExecutor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-bound-stop-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-bound-stop-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-bound-stop"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.lastAuthID = ""
	exec.mu.Unlock()
	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-stop from bound expired-token renewal")
	}
	if !isRequestStopError(errExec) {
		t.Fatalf("Execute() error = %v, want request-stop from bound expired-token renewal", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 bound renewal that returns request-stop", refreshes)
	}
	if served != "" {
		t.Fatalf("served credential = %s, want none after bound request-stop", served)
	}
}

func TestClaudeNeverRebindDelegateBuiltinRecoversExpiredSibling_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-delegate-fail-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-delegate-fail-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-delegate-fail"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authA.ID
	if boundID == authA.ID {
		siblingID = authB.ID
	}

	manager.mu.Lock()
	sibling := manager.auths[siblingID]
	sibling.Metadata["access_token"] = "expired-access"
	sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := sibling.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
				ExcludeCandidates: []string{boundID},
			}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want builtin recovery of the expired sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the expired sibling", refreshes)
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
	}
}

func TestClaudePostRefreshSchedulerCallErrorIsPropagated_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	expired := time.Now().Add(-time.Minute).Format(time.RFC3339)
	for _, id := range []string{"claude-standby-sched-err-a", "claude-standby-sched-err-b"} {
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

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{}, true, issue9274HostSchedulerError{
				code:   "scheduler_denied",
				msg:    "scheduler pick denied by plugin configuration",
				status: http.StatusForbidden,
			}
		},
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want scheduler call error after refresh")
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusForbidden {
		t.Fatalf("Execute() error = %v, status = %d, want scheduler_denied 403", errExec, gotStatus)
	}
	if !strings.Contains(errExec.Error(), "scheduler pick denied by plugin configuration") {
		t.Fatalf("Execute() error = %v, want scheduler_denied message", errExec)
	}
}

type issue9274HostSchedulerError struct {
	code   string
	msg    string
	status int
}

func (e issue9274HostSchedulerError) Error() string     { return e.msg }
func (e issue9274HostSchedulerError) ErrorCode() string { return e.code }
func (e issue9274HostSchedulerError) StatusCode() int   { return e.status }

func TestClaudeHostSchedulerDenyDoesNotRefreshExpiredSibling_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	ready, errReady := manager.Register(ctx, &Auth{
		ID:       "claude-standby-host-deny-ready",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh-ready",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errReady != nil {
		t.Fatal(errReady)
	}
	expired, errExpired := manager.Register(ctx, &Auth{
		ID:       "claude-standby-host-deny-expired",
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
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(ready.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(expired.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(ready.ID)
		reg.UnregisterClient(expired.ID)
	})

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{}, true, issue9274HostSchedulerError{
				code:   "scheduler_denied",
				msg:    "scheduler pick denied by plugin configuration",
				status: http.StatusForbidden,
			}
		},
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want host scheduler deny")
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusForbidden {
		t.Fatalf("Execute() error = %v, status = %d, want scheduler_denied 403", errExec, gotStatus)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 after a host scheduler deny", refreshes)
	}
}

func TestClaudeHostSchedulerDenyIsNotRetried_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(3, 0, 0)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-host-deny-retry",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{}, true, issue9274HostSchedulerError{
				code:   "scheduler_denied",
				msg:    "scheduler pick denied by plugin configuration",
				status: http.StatusForbidden,
			}
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want host scheduler deny")
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusForbidden {
		t.Fatalf("Execute() error = %v, status = %d, want scheduler_denied 403", errExec, gotStatus)
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 deny without request-retry", scheduler.calls)
	}
}

type issue9274CountingErrorExecutor struct {
	issue9274Executor
	err   error
	calls int
}

func (e *issue9274CountingErrorExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	return cliproxyexecutor.Response{}, e.err
}

func TestClaudeTransientTransportStillRequestRetries_Issue9274(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(true)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(3, 0, 0)
	exec := &issue9274CountingErrorExecutor{
		err: issue9274HostSchedulerError{
			code:   ErrorCodeTransientTransport,
			msg:    "upstream transport failed",
			status: http.StatusBadGateway,
		},
	}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-transient-retry",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want transient transport failure")
	}
	exec.mu.Lock()
	calls := exec.calls
	exec.mu.Unlock()
	if calls != 4 {
		t.Fatalf("executor calls = %d, want 4 request-retry attempts for transient_transport", calls)
	}
}

func TestClaudePluginExecutorHostErrorStillRequestRetries_Issue9274(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(true)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(3, 0, 0)
	exec := &issue9274CountingErrorExecutor{
		err: issue9274HostSchedulerError{
			code:   "plugin_executor_failed",
			msg:    "plugin executor failed",
			status: http.StatusBadGateway,
		},
	}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-exec-retry",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want plugin executor failure")
	}
	exec.mu.Lock()
	calls := exec.calls
	exec.mu.Unlock()
	if calls != 4 {
		t.Fatalf("executor calls = %d, want 4 request-retry attempts for a plugin executor host error", calls)
	}
}

func TestClaudeNeverRebindHostSchedulerDenyIsPreserved_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-never-host-deny",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-never-host-deny"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{}, true, issue9274HostSchedulerError{
				code: "scheduler_denied",
				msg:  "scheduler pick denied by plugin configuration",
			}
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errExec == nil {
		t.Fatal("Execute() succeeded, want host scheduler deny")
	}
	if strings.Contains(errExec.Error(), "session_auth_retry") || strings.Contains(errExec.Error(), "bound session credential is transiently unavailable") {
		t.Fatalf("Execute() error = %v, want preserved scheduler deny", errExec)
	}
	if !strings.Contains(errExec.Error(), "scheduler pick denied by plugin configuration") {
		t.Fatalf("Execute() error = %v, want scheduler_denied message", errExec)
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 deny", scheduler.calls)
	}

	_, errCount := manager.ExecuteCount(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errCount == nil {
		t.Fatal("ExecuteCount() succeeded, want host scheduler deny")
	}
	if !strings.Contains(errCount.Error(), "scheduler pick denied by plugin configuration") {
		t.Fatalf("ExecuteCount() error = %v, want scheduler_denied message", errCount)
	}

	_, errStream := manager.ExecuteStream(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errStream == nil {
		t.Fatal("ExecuteStream() succeeded, want host scheduler deny")
	}
	if !strings.Contains(errStream.Error(), "scheduler pick denied by plugin configuration") {
		t.Fatalf("ExecuteStream() error = %v, want scheduler_denied message", errStream)
	}
}

func TestClaudeFillFirstRecoverySkipsLowerPriorityBackup_Issue9274(t *testing.T) {
	selectors := []Selector{&FillFirstSelector{}, &WeightedRoundRobinSelector{}}
	for _, selector := range selectors {
		for attempt := 0; attempt < 20; attempt++ {
			ctx := context.Background()
			manager := NewManager(nil, selector, nil)
			exec := &issue9274Executor{}
			manager.RegisterExecutor(exec)

			primary, errPrimary := manager.Register(ctx, &Auth{
				ID:       fmt.Sprintf("claude-standby-fill-priority-primary-%d", attempt),
				Provider: "claude",
				Status:   StatusActive,
				Attributes: map[string]string{
					"priority": "10",
				},
				Metadata: map[string]any{
					"access_token":  "expired-primary",
					"refresh_token": "claude-refresh-primary",
					"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
					"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				},
			})
			if errPrimary != nil {
				t.Fatal(errPrimary)
			}
			backup, errBackup := manager.Register(ctx, &Auth{
				ID:       fmt.Sprintf("claude-standby-fill-priority-backup-%d", attempt),
				Provider: "claude",
				Status:   StatusActive,
				Attributes: map[string]string{
					"priority": "1",
				},
				Metadata: map[string]any{
					"access_token":  "expired-backup",
					"refresh_token": "claude-refresh-backup",
					"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
					"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
				},
			})
			if errBackup != nil {
				t.Fatal(errBackup)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})

			if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
				reg.UnregisterClient(primary.ID)
				reg.UnregisterClient(backup.ID)
				t.Fatalf("attempt %d: Execute() error = %v, want recovery of the higher-priority credential", attempt, errExec)
			}
			exec.mu.Lock()
			refreshes := exec.refreshes
			served := exec.lastAuthID
			exec.mu.Unlock()
			recoveredPrimary, okPrimary := manager.GetByID(primary.ID)
			recoveredBackup, okBackup := manager.GetByID(backup.ID)
			reg.UnregisterClient(primary.ID)
			reg.UnregisterClient(backup.ID)
			if served != primary.ID {
				t.Fatalf("attempt %d: served credential = %s, want higher-priority %s", attempt, served, primary.ID)
			}
			if refreshes != 1 {
				t.Fatalf("attempt %d: refresh calls = %d, want 1 recovery of the preferred priority tier", attempt, refreshes)
			}
			if !okPrimary || recoveredPrimary == nil || !recoveredPrimary.HasValidAccessToken(time.Now()) {
				t.Fatalf("attempt %d: higher-priority credential %s stayed expired", attempt, primary.ID)
			}
			if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
				t.Fatalf("attempt %d: lower-priority backup %s was renewed after the preferred tier recovered", attempt, backup.ID)
			}
		}
	}
}

type issue9274FailAuthRefreshExecutor struct {
	issue9274Executor
	failID string
}

func (e *issue9274FailAuthRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil && auth.ID == e.failID {
		e.mu.Lock()
		e.refreshes++
		e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
		e.mu.Unlock()
		if !baseauth.HasRequestRefreshReadiness(ctx) {
			return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
		}
		return nil, fmt.Errorf("forced refresh failure for %s", auth.ID)
	}
	return e.issue9274Executor.Refresh(ctx, auth)
}

func TestClaudeFillFirstRecoveryDescendsWhenPreferredTierFails_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	primaryID := "claude-standby-fill-priority-fail-primary"
	backupID := "claude-standby-fill-priority-fail-backup"
	exec := &issue9274FailAuthRefreshExecutor{failID: primaryID}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       primaryID,
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       backupID,
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want backup recovery after the preferred tier failed", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 2 {
		t.Fatalf("refresh calls = %d, want 2 after preferred-tier recovery failed", refreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want backup %s", served, backup.ID)
	}
}

func TestClaudeSchedulerExcludeAllDoesNotRepickWithoutRenewal_Issue9274(t *testing.T) {
	cases := []struct {
		name    string
		handled bool
	}{
		{name: "delegated", handled: true},
		{name: "unhandled", handled: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			exec := &issue9274Executor{}
			manager.RegisterExecutor(exec)

			authA, errA := manager.Register(ctx, &Auth{
				ID:       "claude-standby-exclude-all-a-" + tc.name,
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-access-a",
					"refresh_token": "claude-refresh-a",
					"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
					"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				},
			})
			if errA != nil {
				t.Fatal(errA)
			}
			authB, errB := manager.Register(ctx, &Auth{
				ID:       "claude-standby-exclude-all-b-" + tc.name,
				Provider: "claude",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "valid-access-b",
					"refresh_token": "claude-refresh-b",
					"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
					"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
				},
			})
			if errB != nil {
				t.Fatal(errB)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			t.Cleanup(func() {
				reg.UnregisterClient(authA.ID)
				reg.UnregisterClient(authB.ID)
			})

			scheduler := &fakePluginScheduler{
				pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
					excluded := make([]string, 0, len(req.Candidates))
					for _, candidate := range req.Candidates {
						excluded = append(excluded, candidate.ID)
					}
					resp := pluginapi.SchedulerPickResponse{
						Handled:           tc.handled,
						ExcludeCandidates: excluded,
					}
					if tc.handled {
						resp.DelegateBuiltin = pluginapi.SchedulerBuiltinRoundRobin
					}
					return resp, tc.handled, nil
				},
			}
			manager.SetPluginScheduler(scheduler)

			_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
			if errExec == nil {
				t.Fatal("Execute() succeeded, want selection failure after every valid candidate was excluded")
			}
			exec.mu.Lock()
			refreshes := exec.refreshes
			exec.mu.Unlock()
			if refreshes != 0 {
				t.Fatalf("refresh calls = %d, want 0 when every candidate already has a valid token", refreshes)
			}
			if scheduler.calls != 1 {
				t.Fatalf("scheduler picks = %d, want 1 pick when recovery renewed nothing", scheduler.calls)
			}
		})
	}
}

func TestClaudePluginExcludePrimaryDescendsToBackup_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-exclude-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-exclude-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			var backupCandidate string
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					backupCandidate = candidate.ID
				}
			}
			if backupCandidate != "" {
				return pluginapi.SchedulerPickResponse{
					Handled:           true,
					AuthID:            backupCandidate,
					ExcludeCandidates: []string{primary.ID},
				}, true, nil
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: []string{primary.ID},
				DelegateBuiltin:   pluginapi.SchedulerBuiltinRoundRobin,
			}, true, nil
		},
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want backup recovery after the plugin excluded the renewed primary", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if served != backup.ID {
		t.Fatalf("served credential = %s, want backup %s", served, backup.ID)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if !okBackup || recoveredBackup == nil || !recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("backup credential %s stayed expired after the plugin excluded the primary", backup.ID)
	}
}

func TestClaudePreExpiryRetryAfterSetsRefreshFailureDeadline_Issue9274(t *testing.T) {
	now := time.Now()
	auth := &Auth{
		ID:       "claude-pre-expiry-retry-after",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       now.Add(time.Minute).Format(time.RFC3339),
		},
	}
	ApplyCredentialRefreshFailure(auth, &issue9274RetryAfterError{retryAfter: 10 * time.Minute}, now, RefreshFailureOptions{})
	if auth.refreshFailureRetryAfter.IsZero() {
		t.Fatal("refreshFailureRetryAfter stayed zero after a pre-expiry Retry-After failure")
	}
	if auth.refreshFailureRetryAfter.Before(now.Add(9*time.Minute)) || auth.refreshFailureRetryAfter.After(now.Add(11*time.Minute)) {
		t.Fatalf("refreshFailureRetryAfter = %s, want about 10 minutes after Retry-After", auth.refreshFailureRetryAfter)
	}
}

func TestClaudeNeverRebindPluginProbeClearsRejectedSiblingToken_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-rejected-sibling-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-rejected-sibling-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-rejected-sibling"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authA.ID
	if boundID == authA.ID {
		siblingID = authB.ID
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	manager.mu.Lock()
	sibling := manager.auths[siblingID]
	sibling.Metadata["access_token"] = "expired-rejected-access"
	sibling.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	sibling.RejectedAccessToken = "expired-rejected-access"
	siblingSnapshot := sibling.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(siblingSnapshot)
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	exec.mu.Lock()
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery of the rejected expired sibling", errExec)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the rejected expired sibling", refreshes)
	}
	if served != siblingID {
		t.Fatalf("served credential = %s, want sibling %s", served, siblingID)
	}
}

type issue9274AntigravityExecutor struct {
	mu         sync.Mutex
	lastAuthID string
}

func (e *issue9274AntigravityExecutor) Identifier() string { return "antigravity" }

func (e *issue9274AntigravityExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if auth != nil {
		e.mu.Lock()
		e.lastAuthID = auth.ID
		e.mu.Unlock()
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *issue9274AntigravityExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	_, err := e.Execute(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *issue9274AntigravityExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth.Clone(), nil
}

func (e *issue9274AntigravityExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func (e *issue9274AntigravityExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestAntigravityKeepaliveDoesNotProbePluginDuringRecovery_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274AntigravityExecutor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "ag-standby-keepalive-a",
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token": "valid-access-a",
			"expired":      time.Now().Add(4 * time.Hour).Format(time.RFC3339),
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "ag-standby-keepalive-b",
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token": "valid-access-b",
			"expired":      time.Now().Add(4 * time.Hour).Format(time.RFC3339),
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "antigravity", []*registry.ModelInfo{{ID: "gemini-4-carbon-high"}})
	reg.RegisterClient(authB.ID, "antigravity", []*registry.ModelInfo{{ID: "gemini-4-carbon-high"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	bindPayload := []byte(`{"request":{"sessionId":"sess-9274-keepalive","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	opts := cliproxyexecutor.Options{
		OriginalRequest: bindPayload,
		Metadata:        map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: bindPayload}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authA.ID
	if boundID == authA.ID {
		siblingID = authB.ID
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "antigravity",
		Model:      "gemini-4-carbon-high",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == siblingID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: siblingID}, true, nil
				}
			}
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	keepalivePayload := []byte(`{"request":{"sessionId":"sess-9274-keepalive","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	_, errKeepalive := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: keepalivePayload}, cliproxyexecutor.Options{
		OriginalRequest: keepalivePayload,
		Metadata:        map[string]any{},
	})
	if errKeepalive == nil {
		exec.mu.Lock()
		served := exec.lastAuthID
		exec.mu.Unlock()
		t.Fatalf("keepalive Execute() served %s, want bound-credential refusal", served)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if served != boundID {
		t.Fatalf("keepalive served credential = %s, want bound %s only", served, boundID)
	}
}

func TestClaudeProbeReuseRechecksLiveRestrictions_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-quota",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     registered.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	if _, _, _, ok := manager.resolvedAvailableAuth(ctx, registered.ID, "claude-opus-5-5", cliproxyexecutor.Options{}); ok {
		t.Fatal("resolvedAvailableAuth() reused a quota-blocked credential")
	}

	multi, errMulti := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-quota-multi",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-multi",
			"refresh_token": "claude-refresh-multi",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errMulti != nil {
		t.Fatal(errMulti)
	}
	reg.RegisterClient(multi.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-sonnet-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(multi.ID) })
	manager.MarkResult(ctx, Result{
		AuthID:     multi.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.mu.Lock()
	currentMulti := manager.auths[multi.ID]
	currentMulti.Unavailable = false
	currentMulti.Quota = QuotaState{}
	currentMulti.NextRetryAfter = time.Time{}
	if currentMulti.ModelStates == nil {
		currentMulti.ModelStates = make(map[string]*ModelState)
	}
	currentMulti.ModelStates["claude-opus-5-5"] = &ModelState{
		Unavailable:    true,
		NextRetryAfter: time.Now().Add(time.Hour),
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "quota",
			NextRecoverAt: time.Now().Add(time.Hour),
		},
	}
	currentMulti.ModelStates["claude-sonnet-5-5"] = &ModelState{}
	snapshotMulti := currentMulti.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshotMulti)
	}
	liveMulti, _ := manager.GetByID(multi.ID)
	opusBlocked, _, _ := isAuthBlockedForModel(liveMulti, "claude-opus-5-5", time.Now())
	emptyBlocked, _, _ := isAuthBlockedForModel(liveMulti, "", time.Now())
	if !opusBlocked {
		t.Fatal("opus model was not quota-blocked")
	}
	if emptyBlocked {
		t.Fatal("credential-wide check treated a single-model quota as blocking")
	}
	if _, _, _, ok := manager.resolvedAvailableAuth(ctx, multi.ID, "claude-opus-5-5", cliproxyexecutor.Options{}); ok {
		t.Fatal("resolvedAvailableAuth() reused a credential quota-blocked for the request model")
	}
}

func TestClaudeNeverRebindProbeExcludesTerminalUnauthorizedPrimary_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-terminal-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-terminal-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-terminal-primary"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID != primary.ID {
		t.Fatalf("bound credential = %s, want high-priority primary %s", boundID, primary.ID)
	}

	manager.mu.Lock()
	currentPrimary := manager.auths[primary.ID]
	currentPrimary.Metadata["access_token"] = "expired-primary"
	currentPrimary.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	currentPrimary.Status = StatusError
	currentPrimary.Unavailable = true
	currentPrimary.LastError = &Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized}
	currentPrimary.NextRefreshAfter = time.Time{}
	currentPrimary.NextRetryAfter = time.Time{}
	primarySnapshot := currentPrimary.Clone()
	currentBackup := manager.auths[backup.ID]
	currentBackup.Metadata["access_token"] = "expired-backup"
	currentBackup.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	backupSnapshot := currentBackup.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(primarySnapshot)
		manager.scheduler.upsertAuth(backupSnapshot)
	}
	if !hasUnauthorizedAuthFailure(primarySnapshot) {
		t.Fatal("primary was not marked terminally unauthorized")
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery of the renewable backup", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != backup.ID {
		t.Fatalf("served credential = %s, want backup %s", served, backup.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the renewable backup", refreshes)
	}
}

type issue9274RefreshOrderExecutor struct {
	issue9274Executor
	refreshed []string
}

func (e *issue9274RefreshOrderExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	cloned, errRefresh := e.issue9274Executor.Refresh(ctx, auth)
	if auth != nil {
		e.mu.Lock()
		e.refreshed = append(e.refreshed, auth.ID)
		e.mu.Unlock()
	}
	return cloned, errRefresh
}

func TestClaudeProbeRefreshesSelectedAuthBeforePool_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274RefreshOrderExecutor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-selected-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-selected-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-selected"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authA.ID
	if boundID == authA.ID {
		siblingID = authB.ID
	}

	manager.mu.Lock()
	for _, id := range []string{boundID, siblingID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-" + id
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		snapshot := current.Clone()
		if manager.scheduler != nil {
			manager.scheduler.upsertAuth(snapshot)
		}
	}
	manager.mu.Unlock()

	manager.SetPluginScheduler(&fakePluginScheduler{
		acrossPriorities: true,
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == boundID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: boundID}, true, nil
				}
			}
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	exec.refreshed = nil
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the probed selection", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshed := append([]string(nil), exec.refreshed...)
	exec.mu.Unlock()
	if served != boundID {
		t.Fatalf("served credential = %s, want probed selection %s", served, boundID)
	}
	if len(refreshed) != 1 || refreshed[0] != boundID {
		t.Fatalf("refresh order = %v, want only probed selection %s", refreshed, boundID)
	}
}

func TestClaudeUnboundAffinityRecoverySkipsLowerPriorityBackup_Issue9274(t *testing.T) {
	selectors := []Selector{&FillFirstSelector{}, &WeightedRoundRobinSelector{}}
	for _, fallback := range selectors {
		ctx := context.Background()
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: fallback,
		})
		t.Cleanup(selector.Stop)
		manager := NewManager(nil, selector, nil)
		exec := &issue9274Executor{}
		manager.RegisterExecutor(exec)

		primary, errPrimary := manager.Register(ctx, &Auth{
			ID:       "claude-standby-unbound-affinity-primary",
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				"priority": "10",
			},
			Metadata: map[string]any{
				"access_token":  "expired-primary",
				"refresh_token": "claude-refresh-primary",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			},
		})
		if errPrimary != nil {
			t.Fatal(errPrimary)
		}
		backup, errBackup := manager.Register(ctx, &Auth{
			ID:       "claude-standby-unbound-affinity-backup",
			Provider: "claude",
			Status:   StatusActive,
			Attributes: map[string]string{
				"priority": "1",
			},
			Metadata: map[string]any{
				"access_token":  "expired-backup",
				"refresh_token": "claude-refresh-backup",
				"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
				"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			},
		})
		if errBackup != nil {
			t.Fatal(errBackup)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
		reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})

		if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
			reg.UnregisterClient(primary.ID)
			reg.UnregisterClient(backup.ID)
			t.Fatalf("Execute() error = %v, want recovery of the higher-priority credential", errExec)
		}
		exec.mu.Lock()
		refreshes := exec.refreshes
		served := exec.lastAuthID
		exec.mu.Unlock()
		recoveredBackup, okBackup := manager.GetByID(backup.ID)
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
		if served != primary.ID {
			t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
		}
		if refreshes != 1 {
			t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
		}
		if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
			t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
		}
	}
}

func TestClaudePluginExcludePrimaryDoesNotRepickUnchangedPool_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	primaryID := "claude-standby-plugin-exclude-fail-primary"
	backupID := "claude-standby-plugin-exclude-fail-backup"
	exec := &issue9274FailAuthRefreshExecutor{failID: backupID}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       primaryID,
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       backupID,
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: []string{primary.ID},
				DelegateBuiltin:   pluginapi.SchedulerBuiltinRoundRobin,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the plugin excluded the renewed primary and backup renewal failed")
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 after the unchanged recovered pool", scheduler.calls)
	}
}

func TestClaudeNeverRebindProbeExcludesRetainedAccessRejectedGrant_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-rejected-grant-bound",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "5",
		},
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-rejected-grant"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID != bound.ID {
		t.Fatalf("bound credential = %s, want %s", boundID, bound.ID)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-rejected-grant-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		RequiresSignIn:       true,
		RejectedRefreshToken: "claude-refresh-primary",
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-rejected-grant-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})
	primarySnapshot, _ := manager.GetByID(primary.ID)
	if hasUnauthorizedAuthFailure(primarySnapshot) {
		t.Fatal("retained-access rejected grant should not look terminally unauthorized")
	}
	if !authHasUnchangedRejectedRefreshToken(primarySnapshot) {
		t.Fatal("primary refresh grant was not marked unchanged and rejected")
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery of the renewable backup", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != backup.ID {
		t.Fatalf("served credential = %s, want backup %s", served, backup.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the renewable backup", refreshes)
	}
}

func TestClaudeCountTokensAffinityRecoverySkipsLowerPriorityBackup_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-count-tier-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-count-tier-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-count-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	manager.mu.Lock()
	for _, id := range []string{primary.ID, backup.ID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-" + id
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
		snapshot := current.Clone()
		if manager.scheduler != nil {
			manager.scheduler.upsertAuth(snapshot)
		}
	}
	manager.mu.Unlock()

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errCount := manager.ExecuteCount(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errCount != nil {
		t.Fatalf("ExecuteCount() error = %v, want recovery of the higher-priority credential", errCount)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

func TestClaudeBlockedAffinityBindingKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-blocked-bind-tier",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-blocked-bind-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     bound.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-blocked-bind-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-blocked-bind-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the higher-priority replacement", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

func TestClaudeNeverRebindProbeReplacesExpiredJWTSibling_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-jwt-bound",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	sibling, errSibling := manager.Register(ctx, &Auth{
		ID:       "claude-standby-jwt-sibling",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "eyJhbGciOiJub25lIn0.eyJleHAiOjF9.sig",
			"refresh_token": "claude-refresh-sibling",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errSibling != nil {
		t.Fatal(errSibling)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(sibling.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(bound.ID)
		reg.UnregisterClient(sibling.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-jwt-sibling"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID != bound.ID {
		t.Fatalf("bound credential = %s, want %s", boundID, bound.ID)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     boundID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == sibling.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: sibling.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery of the expired JWT sibling", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != sibling.ID {
		t.Fatalf("served credential = %s, want sibling %s", served, sibling.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the expired JWT sibling", refreshes)
	}
}

func TestClaudeZeroWeightAffinityBindingKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &WeightedRoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-zero-weight-bind-tier",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeWeight: "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-zero-weight-bind-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	manager.mu.Lock()
	currentBound := manager.auths[bound.ID]
	if currentBound.Attributes == nil {
		currentBound.Attributes = make(map[string]string)
	}
	currentBound.Attributes[AttributeWeight] = "0"
	boundSnapshot := currentBound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(boundSnapshot)
	}
	if boundID, okBound := selector.boundAuthForRequest([]string{"claude"}, "claude-opus-5-5", opts); !okBound || boundID != bound.ID {
		t.Fatalf("bound credential = %s, want zero-weight bind %s", boundID, bound.ID)
	}

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-zero-weight-bind-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority":      "10",
			AttributeWeight: "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-zero-weight-bind-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority":      "1",
			AttributeWeight: "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the higher-priority replacement", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

func TestClaudeTriedAffinityBindingKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{
		OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
			"claude": {{
				Status: http.StatusTooManyRequests,
				Match:  []string{"server_busy"},
				Action: RequestScopedActionContinue,
			}},
		},
	})
	exec := &issue9274ContinueExpireExecutor{manager: manager}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-tried-bind-tier",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-tried-bind-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.expireID = bound.ID

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-tried-bind-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-tried-bind-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the higher-priority replacement", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

func TestClaudePostRefreshSchedulerDeadlineIsPropagated_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	expired := time.Now().Add(-time.Minute).Format(time.RFC3339)
	for _, id := range []string{"claude-standby-sched-deadline-a", "claude-standby-sched-deadline-b"} {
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

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{}, true, context.DeadlineExceeded
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want scheduler deadline after refresh")
	}
	if !errors.Is(errExec, context.DeadlineExceeded) {
		t.Fatalf("Execute() error = %v, want scheduler context.DeadlineExceeded", errExec)
	}
	if ctx.Err() != nil {
		t.Fatalf("request context error = %v, want live request context", ctx.Err())
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes == 0 {
		t.Fatal("refresh calls = 0, want recovery before the post-refresh scheduler deadline")
	}
	if scheduler.calls == 0 {
		t.Fatal("scheduler picks = 0, want a post-refresh scheduler consultation")
	}
}

func TestClaudeUnsupportedAffinityBindingKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unsupported-bind-tier",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-unsupported-bind-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-sonnet-4-5"}})
	if manager.authSupportsRouteModel(reg, bound, "claude-opus-5-5") {
		t.Fatal("bound credential still supports claude-opus-5-5 after model reregistration")
	}
	if boundID, okBound := selector.boundAuthForRequest([]string{"claude"}, "claude-opus-5-5", opts); !okBound || boundID != bound.ID {
		t.Fatalf("bound credential = %s, want unsupported bind %s", boundID, bound.ID)
	}

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unsupported-bind-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unsupported-bind-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the higher-priority replacement", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

type issue9274RequestStopSelector struct {
	mu          sync.Mutex
	sawValidTok bool
}

func (s *issue9274RequestStopSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	now := time.Now()
	for _, auth := range auths {
		if auth != nil && auth.HasValidAccessToken(now) {
			s.mu.Lock()
			s.sawValidTok = true
			s.mu.Unlock()
			return nil, issue9274RequestStopError{}
		}
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no auth available"}
}

func TestClaudePostRefreshSelectorRequestStopIsPropagated_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274RequestStopSelector{}
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	expired := time.Now().Add(-time.Minute).Format(time.RFC3339)
	for _, id := range []string{"claude-standby-pick-stop-a", "claude-standby-pick-stop-b"} {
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

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-stop from post-refresh selection")
	}
	if !isRequestStopError(errExec) {
		t.Fatalf("Execute() error = %v, want request-stop from post-refresh selection", errExec)
	}
	selector.mu.Lock()
	sawValid := selector.sawValidTok
	selector.mu.Unlock()
	if !sawValid {
		t.Fatal("selector never saw a renewed credential, want a post-refresh pick")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 before the request-stop ends recovery", refreshes)
	}
	if served != "" {
		t.Fatalf("served credential = %s, want none after request-stop", served)
	}
}

func TestClaudeOutOfProviderAffinityBindingKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	claudeExec := &issue9274Executor{}
	codexExec := &issue9274CodexExecutor{}
	manager.RegisterExecutor(claudeExec)
	manager.RegisterExecutor(codexExec)

	codexAuth, errCodex := manager.Register(ctx, &Auth{
		ID:       "codex-standby-provider-bind-tier",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token": "valid-access-codex",
			"expired":      time.Now().Add(4 * time.Hour).Format(time.RFC3339),
		},
	})
	if errCodex != nil {
		t.Fatal(errCodex)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(codexAuth.ID, "codex", []*registry.ModelInfo{{ID: "shared-alias-9274-tier"}})
	t.Cleanup(func() { reg.UnregisterClient(codexAuth.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-provider-bind-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: "shared-alias-9274-tier"}, opts); errExec != nil {
		t.Fatalf("initial Codex Execute() error = %v, want session bind", errExec)
	}
	if boundID, okBound := selector.boundAuthForRequest([]string{"claude"}, "shared-alias-9274-tier", opts); !okBound || boundID != codexAuth.ID {
		t.Fatalf("bound credential = %s, want Codex bind %s", boundID, codexAuth.ID)
	}

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-provider-bind-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-provider-bind-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "shared-alias-9274-tier"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "shared-alias-9274-tier"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	if boundID, okBound := selector.boundAuthForRequest([]string{"claude"}, "shared-alias-9274-tier", opts); !okBound || boundID != codexAuth.ID {
		t.Fatalf("bound credential before Claude recovery = %s, want Codex bind %s", boundID, codexAuth.ID)
	}

	claudeExec.mu.Lock()
	claudeExec.lastAuthID = ""
	beforeRefresh := claudeExec.refreshes
	claudeExec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "shared-alias-9274-tier"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the higher-priority Claude credential", errExec)
	}
	claudeExec.mu.Lock()
	served := claudeExec.lastAuthID
	refreshes := claudeExec.refreshes - beforeRefresh
	claudeExec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

func TestClaudeRefreshFailureBackoffSurvivesMetadataUpdate_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	deadline := time.Now().Add(5 * time.Minute)
	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-backoff-metadata",
		Provider: "claude",
		Status:   StatusError,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		Unavailable:              true,
		NextRefreshAfter:         deadline,
		refreshFailureRetryAfter: deadline,
		StatusMessage:            "token expired",
		RefreshError:             &Error{Message: "temporary oauth failure"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(registered.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(registered.ID) })

	updated := registered.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["note"] = "plugin-host-metadata"
	updated.refreshFailureRetryAfter = time.Time{}
	if _, errUpdate := manager.Update(WithSkipPersist(ctx), updated); errUpdate != nil {
		t.Fatalf("metadata update error = %v", errUpdate)
	}

	manager.mu.Lock()
	preserved := manager.auths[registered.ID].refreshFailureRetryAfter
	manager.mu.Unlock()
	if preserved.IsZero() || preserved.Before(time.Now()) {
		t.Fatalf("refreshFailureRetryAfter = %s, want preserved future backoff after metadata update", preserved)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded after metadata update during refresh backoff, want failure")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 while refresh backoff remains active after metadata update", refreshes)
	}
}

func TestClaudeNeverRebindProbePreservesIndependentCooldown_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-cooldown-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-cooldown-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-cooldown-primary"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID != primary.ID {
		t.Fatalf("bound credential = %s, want high-priority primary %s", boundID, primary.ID)
	}

	manager.mu.Lock()
	currentPrimary := manager.auths[primary.ID]
	currentPrimary.Metadata["access_token"] = "expired-primary"
	currentPrimary.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	currentPrimary.ModelStates = nil
	currentPrimary.Unavailable = true
	currentPrimary.NextRetryAfter = time.Now().Add(time.Hour)
	currentPrimary.StatusMessage = "quota exhausted"
	primarySnapshot := currentPrimary.Clone()
	currentBackup := manager.auths[backup.ID]
	currentBackup.Metadata["access_token"] = "expired-backup"
	currentBackup.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	backupSnapshot := currentBackup.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(primarySnapshot)
		manager.scheduler.upsertAuth(backupSnapshot)
	}
	blockedPrimary, _, _ := isAuthBlockedForModelWithOptions(nil, primarySnapshot, "claude-opus-5-5", time.Now(), true)
	if !blockedPrimary {
		t.Fatal("primary is not blocked for claude-opus-5-5 after the independent cooldown")
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery of the renewable backup", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != backup.ID {
		t.Fatalf("served credential = %s, want backup %s", served, backup.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the renewable backup", refreshes)
	}
}

func TestClaudeNeverRebindProbeUsesRequestModelForSiblingCooldown_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-model-cooldown-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-model-cooldown-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-sonnet-4-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-sonnet-4-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-model-cooldown-primary"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	if boundID != primary.ID {
		t.Fatalf("bound credential = %s, want high-priority primary %s", boundID, primary.ID)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     primary.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.MarkResult(ctx, Result{
		AuthID:     backup.ID,
		Provider:   "claude",
		Model:      "claude-sonnet-4-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	manager.mu.Lock()
	currentBackup := manager.auths[backup.ID]
	currentBackup.Metadata["access_token"] = "expired-backup"
	currentBackup.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	backupSnapshot := currentBackup.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(backupSnapshot)
	}
	blockedForRequest, _, _ := isAuthBlockedForModelWithOptions(nil, backupSnapshot, "claude-opus-5-5", time.Now(), true)
	if blockedForRequest {
		t.Fatal("backup is blocked for claude-opus-5-5, want only the other-model cooldown")
	}
	blockedEmpty, _, _ := isAuthBlockedForModelWithOptions(nil, backupSnapshot, "", time.Now(), true)
	if !blockedEmpty {
		t.Fatal("backup is not blocked for the empty-model aggregate check")
	}

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want plugin recovery of the sibling whose request model is free", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != backup.ID {
		t.Fatalf("served credential = %s, want backup %s", served, backup.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the renewable backup", refreshes)
	}
}

func TestClaudeRefreshBackoffAffinityBindingKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-backoff-bind-tier",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-backoff-bind-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	if boundID, okBound := selector.boundAuthForRequest([]string{"claude"}, "claude-opus-5-5", opts); !okBound || boundID != bound.ID {
		t.Fatalf("bound credential = %s, want refresh-backoff bind %s", boundID, bound.ID)
	}

	manager.mu.Lock()
	currentBound := manager.auths[bound.ID]
	currentBound.Metadata["access_token"] = "expired-bound"
	currentBound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	currentBound.refreshFailureRetryAfter = time.Now().Add(time.Hour)
	boundSnapshot := currentBound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(boundSnapshot)
	}

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-backoff-bind-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-backoff-bind-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the higher-priority replacement", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

type issue9274RefuseThenAcceptSelector struct {
	mu    sync.Mutex
	calls int
}

func (s *issue9274RefuseThenAcceptSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 1 {
		return nil, &Error{Code: "auth_unavailable", Message: "selector refused the first pick"}
	}
	if len(auths) == 0 || auths[0] == nil {
		return nil, &Error{Code: "auth_unavailable", Message: "no auth available"}
	}
	return auths[0], nil
}

func TestClaudeCustomSelectorDoesNotRepickWithoutExpiry_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274RefuseThenAcceptSelector{}
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-custom-selector-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-custom-selector-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the custom selector refused the first pick, want the original refusal")
	}
	selector.mu.Lock()
	calls := selector.calls
	selector.mu.Unlock()
	if calls != 1 {
		t.Fatalf("selector picks = %d, want 1 pick when no Claude token was expired", calls)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("refresh calls = %d, want 0 when every candidate already has a valid token", refreshes)
	}
}

type issue9274HostLikeScheduler struct {
	fakePluginScheduler
}

func (s *issue9274HostLikeScheduler) HasScheduler() bool { return true }

func (s *issue9274HostLikeScheduler) SchedulerWantsAllPriorityCandidates() bool { return false }

func TestClaudeDelegatedFillFirstIgnoresNativeBindingForTierRecovery_Issue9274(t *testing.T) {
	for _, rebindOn := range []string{SessionAffinityRebindOnNever, SessionAffinityRebindOnAny} {
		t.Run(rebindOn, func(t *testing.T) {
			ctx := context.Background()
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &RoundRobinSelector{},
				RebindOn: rebindOn,
			})
			t.Cleanup(selector.Stop)
			manager := NewManager(nil, selector, nil)
			exec := &issue9274Executor{}
			manager.RegisterExecutor(exec)

			backup, errBackup := manager.Register(ctx, &Auth{
				ID:       "claude-standby-delegate-tier-backup-" + rebindOn,
				Provider: "claude",
				Status:   StatusActive,
				Attributes: map[string]string{
					"priority": "1",
				},
				Metadata: map[string]any{
					"access_token":  "valid-backup",
					"refresh_token": "claude-refresh-backup",
					"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
					"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
				},
			})
			if errBackup != nil {
				t.Fatal(errBackup)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			t.Cleanup(func() { reg.UnregisterClient(backup.ID) })

			opts := cliproxyexecutor.Options{
				Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-delegate-tier-" + rebindOn}},
				Metadata: map[string]any{},
			}
			if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
				t.Fatalf("initial Execute() error = %v, want session bind", errExec)
			}
			if boundID, okBound := selector.boundAuthForRequest([]string{"claude"}, "claude-opus-5-5", opts); !okBound || boundID != backup.ID {
				t.Fatalf("bound credential = %s, want lower-priority bind %s", boundID, backup.ID)
			}

			primary, errPrimary := manager.Register(ctx, &Auth{
				ID:       "claude-standby-delegate-tier-primary-" + rebindOn,
				Provider: "claude",
				Status:   StatusActive,
				Attributes: map[string]string{
					"priority": "10",
				},
				Metadata: map[string]any{
					"access_token":  "valid-primary",
					"refresh_token": "claude-refresh-primary",
					"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
					"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				},
			})
			if errPrimary != nil {
				t.Fatal(errPrimary)
			}
			reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
			t.Cleanup(func() { reg.UnregisterClient(primary.ID) })

			manager.mu.Lock()
			for _, id := range []string{primary.ID, backup.ID} {
				current := manager.auths[id]
				current.Metadata["access_token"] = "expired-access"
				current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
				snapshot := current.Clone()
				if manager.scheduler != nil {
					manager.scheduler.upsertAuth(snapshot)
				}
			}
			manager.mu.Unlock()

			manager.SetPluginScheduler(&issue9274HostLikeScheduler{
				fakePluginScheduler: fakePluginScheduler{
					pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
						if len(req.Candidates) == 0 {
							return pluginapi.SchedulerPickResponse{}, false, nil
						}
						return pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst}, true, nil
					},
				},
			})

			exec.mu.Lock()
			exec.lastAuthID = ""
			beforeRefresh := exec.refreshes
			exec.mu.Unlock()
			if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
				t.Fatalf("Execute() error = %v, want delegated FillFirst recovery of the preferred tier", errExec)
			}
			exec.mu.Lock()
			served := exec.lastAuthID
			refreshes := exec.refreshes - beforeRefresh
			exec.mu.Unlock()
			if served != primary.ID {
				t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
			}
			if refreshes != 1 {
				t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
			}
			recoveredBackup, okBackup := manager.GetByID(backup.ID)
			if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
				t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
			}
		})
	}
}

type issue9274RenewSiblingOnFirstPickSelector struct {
	manager   *Manager
	siblingID string
	mu        sync.Mutex
	calls     int
}

func (s *issue9274RenewSiblingOnFirstPickSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 1 {
		if s.manager != nil && s.siblingID != "" {
			s.manager.mu.Lock()
			if current := s.manager.auths[s.siblingID]; current != nil {
				if current.Metadata == nil {
					current.Metadata = make(map[string]any)
				}
				current.Metadata["access_token"] = "concurrent-renewed"
				current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
			}
			s.manager.mu.Unlock()
		}
		return nil, &Error{Code: "auth_unavailable", Message: "no auth available"}
	}
	now := time.Now()
	for _, auth := range auths {
		if auth != nil && auth.ID == s.siblingID && auth.HasValidAccessToken(now) {
			return auth, nil
		}
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no auth available"}
}

type issue9274FailNamedRefreshExecutor struct {
	issue9274Executor
	failID string
}

func (e *issue9274FailNamedRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil && auth.ID == e.failID {
		e.mu.Lock()
		e.refreshes++
		e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
		e.mu.Unlock()
		if !baseauth.HasRequestRefreshReadiness(ctx) {
			return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
		}
		return nil, fmt.Errorf("forced refresh failure for %s", auth.ID)
	}
	return e.issue9274Executor.Refresh(ctx, auth)
}

func TestClaudeConcurrentRenewalSelectsUsableSiblingWhenOtherRefreshFails_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274RenewSiblingOnFirstPickSelector{}
	manager := NewManager(nil, selector, nil)
	selector.manager = manager
	exec := &issue9274FailNamedRefreshExecutor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-renew-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-renew-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	authC, errC := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-renew-c",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-c",
			"refresh_token": "claude-refresh-c",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errC != nil {
		t.Fatal(errC)
	}
	selector.siblingID = authA.ID
	exec.failID = authB.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authC.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
		reg.UnregisterClient(authC.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the concurrently renewed sibling", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if served != authA.ID {
		t.Fatalf("served credential = %s, want concurrently renewed %s", served, authA.ID)
	}
}

func TestClaudeUnrefreshableAffinityBindingKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unrefreshable-bind-tier",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-unrefreshable-bind-tier"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	if boundID, okBound := selector.boundAuthForRequest([]string{"claude"}, "claude-opus-5-5", opts); !okBound || boundID != bound.ID {
		t.Fatalf("bound credential = %s, want unrefreshable bind %s", boundID, bound.ID)
	}

	manager.mu.Lock()
	currentBound := manager.auths[bound.ID]
	currentBound.Metadata["access_token"] = "expired-bound"
	currentBound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	delete(currentBound.Metadata, "refresh_token")
	boundSnapshot := currentBound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(boundSnapshot)
	}

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unrefreshable-bind-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-unrefreshable-bind-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	beforeRefresh := exec.refreshes
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the higher-priority replacement", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	refreshes := exec.refreshes - beforeRefresh
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery of the preferred priority tier", refreshes)
	}
	recoveredBackup, okBackup := manager.GetByID(backup.ID)
	if okBackup && recoveredBackup != nil && recoveredBackup.HasValidAccessToken(time.Now()) {
		t.Fatalf("lower-priority backup %s was renewed after the preferred tier recovered", backup.ID)
	}
}

func TestClaudeConcurrentRenewalDoesNotRepickAfterTierBoundaryPick_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &issue9274FailNamedRefreshExecutor{failID: "claude-standby-concurrent-tier-c"}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-tier-a",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-tier-b",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	authC, errC := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-tier-c",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-c",
			"refresh_token": "claude-refresh-c",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errC != nil {
		t.Fatal(errC)
	}
	authD, errD := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-tier-d",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-d",
			"refresh_token": "claude-refresh-d",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		},
	})
	if errD != nil {
		t.Fatal(errD)
	}
	reg := registry.GetGlobalRegistry()
	for _, id := range []string{authA.ID, authB.ID, authC.ID, authD.ID} {
		reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	}
	t.Cleanup(func() {
		for _, id := range []string{authA.ID, authB.ID, authC.ID, authD.ID} {
			reg.UnregisterClient(id)
		}
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			manager.mu.Lock()
			if current := manager.auths[authA.ID]; current != nil && current.Metadata != nil {
				current.Metadata["access_token"] = "concurrent-renewed-a"
				current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
			}
			manager.mu.Unlock()
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: []string{authA.ID, authB.ID, authC.ID, authD.ID},
				DelegateBuiltin:   pluginapi.SchedulerBuiltinRoundRobin,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the plugin excluded every recovered candidate, want selection failure")
	}
	if scheduler.calls != 2 {
		t.Fatalf("scheduler picks = %d, want 2 picks after the first decision and the preferred-tier recovery", scheduler.calls)
	}
}

type issue9274RequestScopedSelector struct {
	mu          sync.Mutex
	sawValidTok bool
}

func (s *issue9274RequestScopedSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	now := time.Now()
	for _, auth := range auths {
		if auth != nil && auth.HasValidAccessToken(now) {
			s.mu.Lock()
			s.sawValidTok = true
			s.mu.Unlock()
			return nil, NewRequestScopedError("request validation failed", http.StatusBadRequest)
		}
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no auth available"}
}

func TestClaudePostRefreshSelectorRequestScopedErrorIsPropagated_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274RequestScopedSelector{}
	manager := NewManager(nil, selector, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	expired := time.Now().Add(-time.Minute).Format(time.RFC3339)
	for _, id := range []string{"claude-standby-pick-scoped-a", "claude-standby-pick-scoped-b"} {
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

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-scoped error from post-refresh selection")
	}
	if !isRequestScopedError(errExec) {
		t.Fatalf("Execute() error = %v, want request-scoped error from post-refresh selection", errExec)
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusBadRequest {
		t.Fatalf("Execute() error = %v, status = %d, want request-scoped 400", errExec, gotStatus)
	}
	selector.mu.Lock()
	sawValid := selector.sawValidTok
	selector.mu.Unlock()
	if !sawValid {
		t.Fatal("selector never saw a renewed credential, want a post-refresh pick")
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	served := exec.lastAuthID
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 before the request-scoped error ends recovery", refreshes)
	}
	if served != "" {
		t.Fatalf("served credential = %s, want none after request-scoped selection failure", served)
	}
}

type issue9274DeferredThenConcurrentRenewExecutor struct {
	issue9274Executor
	manager    *Manager
	deferredID string
	failID     string
	renewID    string
}

func (e *issue9274DeferredThenConcurrentRenewExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	if !baseauth.HasRequestRefreshReadiness(ctx) {
		return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	}
	if auth != nil && auth.ID == e.deferredID {
		return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	}
	if auth != nil && auth.ID == e.failID {
		if e.manager != nil && e.renewID != "" {
			if current, ok := e.manager.GetByID(e.renewID); ok && current != nil {
				if current.Metadata == nil {
					current.Metadata = make(map[string]any)
				}
				current.Metadata["access_token"] = "concurrent-renewed"
				current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
				if _, errUpdate := e.manager.Update(ctx, current); errUpdate != nil {
					return nil, errUpdate
				}
			}
		}
		return nil, fmt.Errorf("forced refresh failure for %s", auth.ID)
	}
	return e.issue9274Executor.Refresh(ctx, auth)
}

func TestClaudeConcurrentRenewalUsesLiveExpiredSetAfterDeferredRefresh_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274DeferredThenConcurrentRenewExecutor{}
	manager.RegisterExecutor(exec)
	exec.manager = manager

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-live-expired-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-live-expired-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	exec.deferredID = authA.ID
	exec.failID = authB.ID
	exec.renewID = authA.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the concurrently renewed credential", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if served != authA.ID {
		t.Fatalf("served credential = %s, want concurrently renewed %s", served, authA.ID)
	}
}

type issue9274RenewDuringRecoveryPickSelector struct {
	manager  *Manager
	renewID  string
	acceptID string
	mu       sync.Mutex
	calls    int
}

func (s *issue9274RenewDuringRecoveryPickSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	now := time.Now()
	sawValid := false
	for _, auth := range auths {
		if auth != nil && auth.HasValidAccessToken(now) {
			sawValid = true
			if auth.ID == s.acceptID {
				return auth, nil
			}
		}
	}
	if sawValid && s.manager != nil && s.renewID != "" {
		if current, ok := s.manager.GetByID(s.renewID); ok && current != nil {
			if current.Metadata == nil {
				current.Metadata = make(map[string]any)
			}
			current.Metadata["access_token"] = "concurrent-renewed"
			current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
			if _, errUpdate := s.manager.Update(context.Background(), current); errUpdate != nil {
				return nil, errUpdate
			}
		}
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no auth available"}
}

type issue9274DeferThenRenewExecutor struct {
	issue9274Executor
	deferredID string
}

func (e *issue9274DeferThenRenewExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	if !baseauth.HasRequestRefreshReadiness(ctx) {
		return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	}
	if auth != nil && auth.ID == e.deferredID {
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

func TestClaudeConcurrentRenewalDuringSelectorPickIsPreserved_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274RenewDuringRecoveryPickSelector{}
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	selector.manager = manager
	exec := &issue9274DeferThenRenewExecutor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-pick-race-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-pick-race-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	selector.renewID = authA.ID
	selector.acceptID = authA.ID
	exec.deferredID = authA.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the credential renewed during the selector call", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if served != authA.ID {
		t.Fatalf("served credential = %s, want concurrently renewed %s", served, authA.ID)
	}
}

type issue9274IneffectiveRefreshExecutor struct {
	issue9274Executor
}

func (e *issue9274IneffectiveRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
	e.mu.Unlock()
	if !baseauth.HasRequestRefreshReadiness(ctx) {
		return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	}
	return auth.Clone(), nil
}

func TestClaudeIneffectiveRefreshHonorsRequestBackoff_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274IneffectiveRefreshExecutor{}
	manager.RegisterExecutor(exec)

	registered, errRegister := manager.Register(ctx, &Auth{
		ID:       "claude-standby-ineffective-refresh",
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

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded after an ineffective refresh, want unavailable")
	}
	exec.mu.Lock()
	firstRefreshes := exec.refreshes
	exec.mu.Unlock()
	if firstRefreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 ineffective recovery refresh", firstRefreshes)
	}
	live, ok := manager.GetByID(registered.ID)
	if !ok || live == nil {
		t.Fatal("credential missing after ineffective refresh")
	}
	if live.HasValidAccessToken(time.Now()) {
		t.Fatal("ineffective refresh produced a valid access token")
	}
	if live.NextRefreshAfter.Before(time.Now()) {
		t.Fatalf("NextRefreshAfter = %s, want ineffective-refresh backoff", live.NextRefreshAfter)
	}
	manager.mu.Lock()
	retryAfter := manager.auths[registered.ID].refreshFailureRetryAfter
	manager.mu.Unlock()
	if retryAfter.Before(time.Now()) {
		t.Fatalf("refreshFailureRetryAfter = %s, want ineffective-refresh backoff", retryAfter)
	}

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("second Execute() succeeded during ineffective-refresh backoff, want unavailable")
	}
	exec.mu.Lock()
	secondRefreshes := exec.refreshes
	exec.mu.Unlock()
	if secondRefreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 while ineffective-refresh backoff is active", secondRefreshes)
	}
}

type issue9274BackoffDuringPickSelector struct {
	manager *Manager
	failID  string
	mu      sync.Mutex
	calls   int
}

func (s *issue9274BackoffDuringPickSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 1 && s.manager != nil && s.failID != "" {
		s.manager.mu.Lock()
		if current := s.manager.auths[s.failID]; current != nil {
			current.refreshFailureRetryAfter = time.Now().Add(5 * time.Minute)
		}
		s.manager.mu.Unlock()
	}
	return nil, &Error{Code: "auth_unavailable", Message: "selector refused the current candidates"}
}

func TestClaudeEmptyRecoveryDoesNotRepickWithoutRenewal_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274BackoffDuringPickSelector{}
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	selector.manager = manager
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-empty-recovery-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-empty-recovery-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	selector.failID = authA.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the selector refused the already-valid credential, want the original refusal")
	}
	selector.mu.Lock()
	calls := selector.calls
	selector.mu.Unlock()
	if calls != 1 {
		t.Fatalf("selector picks = %d, want 1 pick when the expired credential entered refresh backoff without becoming selectable", calls)
	}
}

type issue9274CountingRefreshExecutor struct {
	issue9274Executor
	byID map[string]int
}

func (e *issue9274CountingRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil {
		e.mu.Lock()
		if e.byID == nil {
			e.byID = make(map[string]int)
		}
		e.byID[auth.ID]++
		e.mu.Unlock()
	}
	return e.issue9274Executor.Refresh(ctx, auth)
}

func TestClaudeConcurrentPrimaryRenewalSkipsBackupRefresh_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	decoy, errDecoy := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-decoy",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-decoy",
			"refresh_token": "claude-refresh-decoy",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errDecoy != nil {
		t.Fatal(errDecoy)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(decoy.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
		reg.UnregisterClient(decoy.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if current, ok := manager.GetByID(primary.ID); ok && current != nil && !current.HasValidAccessToken(time.Now()) {
				if current.Metadata == nil {
					current.Metadata = make(map[string]any)
				}
				current.Metadata["access_token"] = "concurrent-renewed-primary"
				current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
				if _, errUpdate := manager.Update(context.Background(), current); errUpdate != nil {
					return pluginapi.SchedulerPickResponse{}, true, errUpdate
				}
				exclude := []string{primary.ID, backup.ID, decoy.ID}
				for _, candidate := range req.Candidates {
					exclude = append(exclude, candidate.ID)
				}
				return pluginapi.SchedulerPickResponse{
					Handled:           true,
					ExcludeCandidates: exclude,
					DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
				}, true, nil
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: []string{decoy.ID},
				DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the concurrently renewed primary", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want concurrently renewed primary %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after the preferred primary was already selectable", backupRefreshes)
	}
}

func TestClaudeConcurrentBackupRenewalStillRefreshesPrimary_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-backup-renew-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-backup-renew-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	decoy, errDecoy := manager.Register(ctx, &Auth{
		ID:       "claude-standby-backup-renew-decoy",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-decoy",
			"refresh_token": "claude-refresh-decoy",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errDecoy != nil {
		t.Fatal(errDecoy)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(decoy.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
		reg.UnregisterClient(decoy.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if current, ok := manager.GetByID(backup.ID); ok && current != nil && !current.HasValidAccessToken(time.Now()) {
				if current.Metadata == nil {
					current.Metadata = make(map[string]any)
				}
				current.Metadata["access_token"] = "concurrent-renewed-backup"
				current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
				if _, errUpdate := manager.Update(context.Background(), current); errUpdate != nil {
					return pluginapi.SchedulerPickResponse{}, true, errUpdate
				}
				exclude := []string{primary.ID, backup.ID, decoy.ID}
				for _, candidate := range req.Candidates {
					exclude = append(exclude, candidate.ID)
				}
				return pluginapi.SchedulerPickResponse{
					Handled:           true,
					ExcludeCandidates: exclude,
					DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
				}, true, nil
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: []string{decoy.ID},
				DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want recovery of the still-expired preferred primary", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	primaryRefreshes := exec.byID[primary.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want preferred primary %s", served, primary.ID)
	}
	if primaryRefreshes != 1 {
		t.Fatalf("primary refresh calls = %d, want 1 after only the backup renewed concurrently", primaryRefreshes)
	}
}

func TestClaudeAcrossPrioritySchedulerRefreshesBackupAfterConcurrentPrimaryRenewal_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-across-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-across-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	decoy, errDecoy := manager.Register(ctx, &Auth{
		ID:       "claude-standby-across-decoy",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-decoy",
			"refresh_token": "claude-refresh-decoy",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errDecoy != nil {
		t.Fatal(errDecoy)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(decoy.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
		reg.UnregisterClient(decoy.ID)
	})

	scheduler := &fakePluginScheduler{
		acrossPriorities: true,
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if current, ok := manager.GetByID(primary.ID); ok && current != nil && !current.HasValidAccessToken(time.Now()) {
				if current.Metadata == nil {
					current.Metadata = make(map[string]any)
				}
				current.Metadata["access_token"] = "concurrent-renewed-primary"
				current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
				if _, errUpdate := manager.Update(context.Background(), current); errUpdate != nil {
					return pluginapi.SchedulerPickResponse{}, true, errUpdate
				}
				exclude := []string{primary.ID, backup.ID, decoy.ID}
				for _, candidate := range req.Candidates {
					exclude = append(exclude, candidate.ID)
				}
				return pluginapi.SchedulerPickResponse{
					Handled:           true,
					ExcludeCandidates: exclude,
					DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
				}, true, nil
			}
			if current, ok := manager.GetByID(backup.ID); ok && current != nil && current.HasValidAccessToken(time.Now()) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: primary.ID}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want across-priority selection after backup recovery", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so the across-priority scheduler sees the recovered backup", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want across-priority backup %s", served, backup.ID)
	}
}

func TestClaudeIneffectiveRefreshDoesNotRepickUnchangedPool_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274IneffectiveRefreshExecutor{}
	manager.RegisterExecutor(exec)

	expired, errExpired := manager.Register(ctx, &Auth{
		ID:       "claude-standby-ineffective-pool-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errExpired != nil {
		t.Fatal(errExpired)
	}
	valid, errValid := manager.Register(ctx, &Auth{
		ID:       "claude-standby-ineffective-pool-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errValid != nil {
		t.Fatal(errValid)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(expired.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(valid.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(expired.ID)
		reg.UnregisterClient(valid.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: []string{valid.ID},
				DelegateBuiltin:   pluginapi.SchedulerBuiltinRoundRobin,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after an ineffective refresh of the only remaining credential, want the original selection failure")
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 pick when the refresh left the expired credential unusable", scheduler.calls)
	}
	exec.mu.Lock()
	refreshes := exec.refreshes
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 ineffective recovery refresh", refreshes)
	}
}

type issue9274ConcurrentBackupRenewExecutor struct {
	issue9274CountingRefreshExecutor
	manager  *Manager
	primary  string
	backupID string
}

func (e *issue9274ConcurrentBackupRenewExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil && auth.ID == e.primary && e.manager != nil && e.backupID != "" {
		if current, ok := e.manager.GetByID(e.backupID); ok && current != nil {
			if current.Metadata == nil {
				current.Metadata = make(map[string]any)
			}
			current.Metadata["access_token"] = "concurrent-renewed-backup"
			current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
			if _, errUpdate := e.manager.Update(ctx, current); errUpdate != nil {
				return nil, errUpdate
			}
		}
	}
	return e.issue9274CountingRefreshExecutor.Refresh(ctx, auth)
}

func TestClaudeConcurrentBackupRenewalDoesNotRepickAfterTierBoundaryPick_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274ConcurrentBackupRenewExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-backup-tier-a",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-backup-tier-b",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	decoy, errDecoy := manager.Register(ctx, &Auth{
		ID:       "claude-standby-concurrent-backup-tier-d",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-decoy",
			"refresh_token": "claude-refresh-decoy",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		},
	})
	if errDecoy != nil {
		t.Fatal(errDecoy)
	}
	exec.manager = manager
	exec.primary = primary.ID
	exec.backupID = backup.ID

	reg := registry.GetGlobalRegistry()
	for _, id := range []string{primary.ID, backup.ID, decoy.ID} {
		reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	}
	t.Cleanup(func() {
		for _, id := range []string{primary.ID, backup.ID, decoy.ID} {
			reg.UnregisterClient(id)
		}
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			exclude := []string{primary.ID, backup.ID, decoy.ID}
			for _, candidate := range req.Candidates {
				exclude = append(exclude, candidate.ID)
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: exclude,
				DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the plugin excluded every recovered candidate, want selection failure")
	}
	exec.mu.Lock()
	primaryRefreshes := exec.byID[primary.ID]
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if primaryRefreshes != 1 {
		t.Fatalf("primary refresh calls = %d, want 1", primaryRefreshes)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after the concurrent backup renewal", backupRefreshes)
	}
	if scheduler.calls != 2 {
		t.Fatalf("scheduler picks = %d, want 2 picks after the first decision and the tier-boundary recovery", scheduler.calls)
	}
}

func TestClaudeBindingAdvisorRecoveryRenewsLowerPriorityBackup_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	advisor := &testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-advisor-new"}},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want advisor selection of the recovered backup", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so the binding advisor can see the lower-priority credential", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want advisor-selected backup %s", served, backup.ID)
	}
	advisor.mu.Lock()
	advisorCalls := advisor.advisorCalls
	advisor.mu.Unlock()
	if advisorCalls == 0 {
		t.Fatal("binding advisor was not consulted for the new explicit session")
	}
}

func TestClaudeRoundRobinBindingAdvisorRecoveryRenewsLowerPriorityBackup_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-rr-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-rr-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	advisor := &testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-advisor-rr-new"}},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want advisor selection of the recovered backup", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so the RoundRobin binding advisor can see the lower-priority credential", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want advisor-selected backup %s", served, backup.ID)
	}
	advisor.mu.Lock()
	advisorCalls := advisor.advisorCalls
	advisor.mu.Unlock()
	if advisorCalls == 0 {
		t.Fatal("binding advisor was not consulted for the new RoundRobin session")
	}
}

func TestClaudeSessionlessBindingAdvisorKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-sessionless-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-sessionless-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	advisor := &testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want preferred-tier recovery without a session", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 when the session-less request never consults the advisor", backupRefreshes)
	}
	advisor.mu.Lock()
	advisorCalls := advisor.advisorCalls
	advisor.mu.Unlock()
	if advisorCalls != 0 {
		t.Fatalf("advisor calls = %d, want 0 for a session-less request", advisorCalls)
	}
}

func TestClaudeDecliningSchedulerBindingAdvisorRecoveryRenewsLowerPriorityBackup_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-decline-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-decline-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	advisor := &testBindingAdvisorScheduler{
		fullActive:    true,
		advisorActive: true,
		fullPick: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{Handled: false}, false, nil
		},
		advise: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-advisor-decline"}},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want advisor selection after the full scheduler declined", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so the native advisor can see the lower-priority credential", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want advisor-selected backup %s", served, backup.ID)
	}
	advisor.mu.Lock()
	advisorCalls := advisor.advisorCalls
	fullCalls := advisor.fullCalls
	advisor.mu.Unlock()
	if fullCalls == 0 {
		t.Fatal("full scheduler was not consulted")
	}
	if advisorCalls == 0 {
		t.Fatal("binding advisor was not consulted after the full scheduler declined")
	}
}

func TestClaudeDeduplicatedBackupRenewalDoesNotRepickAfterTierBoundaryPick_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-dedup-tier-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-dedup-tier-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	decoy, errDecoy := manager.Register(ctx, &Auth{
		ID:       "claude-standby-dedup-tier-decoy",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-decoy",
			"refresh_token": "claude-refresh-decoy",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		},
	})
	if errDecoy != nil {
		t.Fatal(errDecoy)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(decoy.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
		reg.UnregisterClient(decoy.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			backupOffered := false
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					backupOffered = true
					break
				}
			}
			if current, ok := manager.GetByID(primary.ID); ok && current != nil && current.HasValidAccessToken(time.Now()) && !backupOffered {
				if backupAuth, okBackup := manager.GetByID(backup.ID); okBackup && backupAuth != nil && !backupAuth.HasValidAccessToken(time.Now()) {
					if backupAuth.Metadata == nil {
						backupAuth.Metadata = make(map[string]any)
					}
					backupAuth.Metadata["access_token"] = "concurrent-renewed-backup"
					backupAuth.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
					if _, errUpdate := manager.Update(context.Background(), backupAuth); errUpdate != nil {
						return pluginapi.SchedulerPickResponse{}, true, errUpdate
					}
				}
			}
			exclude := []string{decoy.ID}
			for _, candidate := range req.Candidates {
				exclude = append(exclude, candidate.ID)
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: exclude,
				DelegateBuiltin:   pluginapi.SchedulerBuiltinFillFirst,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the backup renewed during the recovery pick", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after the concurrent backup renewal", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want concurrently renewed backup %s", served, backup.ID)
	}
}

func TestClaudeDecliningSchedulerServesBackupRenewedDuringPick_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-decline-race-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-decline-race-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	decoy, errDecoy := manager.Register(ctx, &Auth{
		ID:       "claude-standby-decline-race-decoy",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-access-decoy",
			"refresh_token": "claude-refresh-decoy",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		},
	})
	if errDecoy != nil {
		t.Fatal(errDecoy)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(decoy.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
		reg.UnregisterClient(decoy.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			backupOffered := false
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID {
					backupOffered = true
					break
				}
			}
			if current, ok := manager.GetByID(primary.ID); ok && current != nil && current.HasValidAccessToken(time.Now()) && !backupOffered {
				if backupAuth, okBackup := manager.GetByID(backup.ID); okBackup && backupAuth != nil && !backupAuth.HasValidAccessToken(time.Now()) {
					if backupAuth.Metadata == nil {
						backupAuth.Metadata = make(map[string]any)
					}
					backupAuth.Metadata["access_token"] = "concurrent-renewed-backup"
					backupAuth.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
					if _, errUpdate := manager.Update(context.Background(), backupAuth); errUpdate != nil {
						return pluginapi.SchedulerPickResponse{}, false, errUpdate
					}
				}
			}
			exclude := []string{decoy.ID}
			for _, candidate := range req.Candidates {
				exclude = append(exclude, candidate.ID)
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           false,
				ExcludeCandidates: exclude,
			}, false, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the backup renewed during the declining scheduler pick", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after the concurrent backup renewal", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want concurrently renewed backup %s", served, backup.ID)
	}
}

func TestClaudeBindingRestorerRecoveryRenewsLowerPrioritySavedCredential_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-2 * time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-restorer-returning"}},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want restoration of the recovered saved credential", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so restore lookup can see the saved lower-priority credential", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want restored backup %s", served, backup.ID)
	}
	_, _, lookups, _, restored, _ := plugin.stats()
	if lookups == 0 {
		t.Fatal("restore lookup was not consulted for the returning explicit session")
	}
	if restored == 0 {
		t.Fatal("saved credential was not restored after recovery")
	}
}

func TestClaudeRoundRobinBindingRestorerRecoveryRenewsLowerPrioritySavedCredential_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-rr-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-rr-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-2 * time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-restorer-rr-returning"}},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want restoration of the recovered saved credential", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so RoundRobin restore lookup can see the saved credential", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want restored backup %s", served, backup.ID)
	}
}

func TestClaudeSessionlessBindingRestorerKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-sessionless-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-sessionless-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-2 * time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want preferred-tier recovery without a session", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 when the session-less request never consults restore", backupRefreshes)
	}
	_, _, lookups, _, _, _ := plugin.stats()
	if lookups != 0 {
		t.Fatalf("restore lookup calls = %d, want 0 for a session-less request", lookups)
	}
}

type issue9274RefuseRecoveredCustomSelector struct {
	mu        sync.Mutex
	calls     int
	recovered int
}

func (s *issue9274RefuseRecoveredCustomSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	s.mu.Lock()
	s.calls++
	now := time.Now()
	valid := 0
	for _, auth := range auths {
		if auth != nil && auth.HasValidAccessToken(now) {
			valid++
		}
	}
	if valid >= 2 {
		s.recovered++
	}
	s.mu.Unlock()
	return nil, &Error{Code: "auth_unavailable", Message: "custom selector refused the recovered pool"}
}

func TestClaudeCustomSelectorDoesNotRepickAlreadySeenConcurrentRenewal_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274RefuseRecoveredCustomSelector{}
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274ConcurrentBackupRenewExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-custom-seen-a",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-custom-seen-b",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	exec.manager = manager
	exec.primary = primary.ID
	exec.backupID = backup.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the custom selector refused the recovered pool, want selection failure")
	}
	exec.mu.Lock()
	primaryRefreshes := exec.byID[primary.ID]
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if primaryRefreshes != 1 {
		t.Fatalf("primary refresh calls = %d, want 1", primaryRefreshes)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after the concurrent backup renewal", backupRefreshes)
	}
	selector.mu.Lock()
	recovered := selector.recovered
	selector.mu.Unlock()
	if recovered != 1 {
		t.Fatalf("recovered-pool selector picks = %d, want 1 pick after the concurrent backup renewal", recovered)
	}
}

func TestClaudeBindingRestorerOutsideRestoreWindowKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
	})
	t.Cleanup(selector.Stop)
	selector.setNowFuncForTest(nil, time.Now().Add(-2*time.Hour))
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-window-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-window-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-3 * time.Hour),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-restorer-window-closed"}},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want preferred-tier recovery after the restore window", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after the native restore window closed", backupRefreshes)
	}
	_, _, lookups, _, _, _ := plugin.stats()
	if lookups != 0 {
		t.Fatalf("restore lookup calls = %d, want 0 after the native restore window closed", lookups)
	}
}

func TestClaudeNeverRebindProbePreservesIndependentErrorStatus_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-status-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-status-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-sonnet-4-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-sonnet-4-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-status"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     primary.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.MarkResult(ctx, Result{
		AuthID:     backup.ID,
		Provider:   "claude",
		Model:      "claude-sonnet-4-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	manager.mu.Lock()
	currentBackup := manager.auths[backup.ID]
	currentBackup.Metadata["access_token"] = "expired-backup"
	currentBackup.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	backupStatus := currentBackup.Status
	backupSnapshot := currentBackup.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(backupSnapshot)
	}
	blockedForRequest, _, _ := isAuthBlockedForModelWithOptions(nil, backupSnapshot, "claude-opus-5-5", time.Now(), true)
	if blockedForRequest {
		t.Fatal("backup is blocked for claude-opus-5-5, want only the other-model cooldown")
	}

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID && candidate.Status == string(StatusActive) {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	liveBackup, okBackup := manager.GetByID(backup.ID)
	liveStatus := Status("")
	if okBackup && liveBackup != nil {
		liveStatus = liveBackup.Status
	}
	if errExec == nil {
		exec.mu.Lock()
		served := exec.lastAuthID
		exec.mu.Unlock()
		t.Fatalf("Execute() served %s with live backup status %s (pre-refresh status %s), want the scheduler to refuse a non-active post-refresh credential", served, liveStatus, backupStatus)
	}
	if liveStatus == StatusActive {
		t.Fatalf("live backup status = %s, want independent cooldown to keep a non-active status after refresh", liveStatus)
	}
}

type issue9274RequestScopedRefreshExecutor struct {
	issue9274CountingRefreshExecutor
	failID string
}

func (e *issue9274RequestScopedRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil {
		e.mu.Lock()
		if e.byID == nil {
			e.byID = make(map[string]int)
		}
		e.byID[auth.ID]++
		e.refreshes++
		e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
		failID := e.failID
		e.mu.Unlock()
		if auth.ID == failID {
			return nil, NewRequestScopedError("refresh validation failed", http.StatusBadRequest)
		}
	}
	return e.issue9274Executor.Refresh(ctx, auth)
}

func TestClaudeExpiredTokenRecoveryPropagatesRequestScopedRefresh_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274RequestScopedRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-scoped-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-refresh-scoped-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	exec.failID = primary.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-scoped refresh error")
	}
	if !isRequestScopedError(errExec) {
		t.Fatalf("Execute() error = %v, want request-scoped refresh error", errExec)
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusBadRequest {
		t.Fatalf("Execute() error = %v, status = %d, want request-scoped 400", errExec, gotStatus)
	}
	exec.mu.Lock()
	primaryRefreshes := exec.byID[primary.ID]
	backupRefreshes := exec.byID[backup.ID]
	served := exec.lastAuthID
	exec.mu.Unlock()
	if primaryRefreshes != 1 {
		t.Fatalf("primary refresh calls = %d, want 1", primaryRefreshes)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after a request-scoped refresh error", backupRefreshes)
	}
	if served != "" {
		t.Fatalf("served credential = %s, want none after request-scoped refresh error", served)
	}
}

func TestClaudeBoundRefreshPropagatesRequestScoped_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274RequestScopedRefreshExecutor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-bound-scoped-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-bound-scoped-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-bound-scoped"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	exec.failID = boundID

	manager.mu.Lock()
	bound := manager.auths[boundID]
	bound.Metadata["access_token"] = "expired-access"
	bound.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	snapshot := bound.Clone()
	manager.mu.Unlock()
	if manager.scheduler != nil {
		manager.scheduler.upsertAuth(snapshot)
	}

	exec.mu.Lock()
	exec.byID = make(map[string]int)
	exec.lastAuthID = ""
	exec.mu.Unlock()
	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-scoped error from bound expired-token renewal")
	}
	if !isRequestScopedError(errExec) {
		t.Fatalf("Execute() error = %v, want request-scoped error from bound expired-token renewal", errExec)
	}
	exec.mu.Lock()
	boundRefreshes := exec.byID[boundID]
	served := exec.lastAuthID
	exec.mu.Unlock()
	if boundRefreshes != 1 {
		t.Fatalf("bound refresh calls = %d, want 1", boundRefreshes)
	}
	if served != "" {
		t.Fatalf("served credential = %s, want none after bound request-scoped refresh error", served)
	}
}

func TestClaudeProbeRefreshPropagatesRequestScoped_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274RequestScopedRefreshExecutor{}
	manager.RegisterExecutor(exec)

	authA, errA := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-scoped-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errA != nil {
		t.Fatal(errA)
	}
	authB, errB := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-scoped-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errB != nil {
		t.Fatal(errB)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(authB.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-scoped"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}
	exec.mu.Lock()
	boundID := exec.lastAuthID
	exec.mu.Unlock()
	siblingID := authA.ID
	if boundID == authA.ID {
		siblingID = authB.ID
	}
	exec.failID = siblingID

	manager.mu.Lock()
	for _, id := range []string{boundID, siblingID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-" + id
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	}
	manager.mu.Unlock()

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == siblingID {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: siblingID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	})

	exec.mu.Lock()
	exec.byID = make(map[string]int)
	exec.lastAuthID = ""
	exec.mu.Unlock()
	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-scoped error from probe refresh")
	}
	if !isRequestScopedError(errExec) {
		t.Fatalf("Execute() error = %v, want request-scoped error from probe refresh", errExec)
	}
	exec.mu.Lock()
	siblingRefreshes := exec.byID[siblingID]
	served := exec.lastAuthID
	exec.mu.Unlock()
	if siblingRefreshes != 1 {
		t.Fatalf("sibling refresh calls = %d, want 1 probe renewal", siblingRefreshes)
	}
	if served != "" {
		t.Fatalf("served credential = %s, want none after probe request-scoped refresh error", served)
	}
}

func TestClaudeWarmBindingRestorerKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnAny,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-warm-bound",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-restorer-warm"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     bound.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-warm-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-warm-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-2 * time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want preferred-tier recovery for the warm binding", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 when the warm binding never consults restore", backupRefreshes)
	}
	_, _, lookups, _, _, _ := plugin.stats()
	if lookups != 0 {
		t.Fatalf("restore lookup calls = %d, want 0 for a warm affinity binding", lookups)
	}
}

type issue9274PlanChangingRefreshExecutor struct {
	issue9274CountingRefreshExecutor
	planID string
}

func (e *issue9274PlanChangingRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	refreshed, errRefresh := e.issue9274CountingRefreshExecutor.Refresh(ctx, auth)
	if errRefresh != nil || refreshed == nil || auth == nil || auth.ID != e.planID {
		return refreshed, errRefresh
	}
	if refreshed.Attributes == nil {
		refreshed.Attributes = make(map[string]string)
	}
	refreshed.Attributes["organization_type"] = "claude_pro"
	if refreshed.Metadata == nil {
		refreshed.Metadata = make(map[string]any)
	}
	refreshed.Metadata["organization_type"] = "claude_pro"
	return refreshed, nil
}

func TestClaudeProbeReuseRejectsChangedPlanAttributes_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274PlanChangingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-plan-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority":          "10",
			"organization_type": "claude_max",
		},
		Metadata: map[string]any{
			"access_token":      "valid-primary",
			"refresh_token":     "claude-refresh-primary",
			"expired":           time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			"organization_type": "claude_max",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-plan-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority":          "1",
			"organization_type": "claude_max",
		},
		Metadata: map[string]any{
			"access_token":      "valid-backup",
			"refresh_token":     "claude-refresh-backup",
			"expired":           time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":      "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			"organization_type": "claude_max",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	exec.planID = backup.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-plan"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     primary.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.mu.Lock()
	currentBackup := manager.auths[backup.ID]
	currentBackup.Metadata["access_token"] = "expired-backup"
	currentBackup.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	manager.mu.Unlock()

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID && candidate.Attributes["organization_type"] == "claude_max" {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if errExec == nil {
		t.Fatalf("Execute() served %s after probe renewal changed organization_type, want the scheduler to refuse the post-refresh plan", served)
	}
	if served == backup.ID {
		t.Fatalf("served credential = %s, want no execution of the plan-changed backup", served)
	}
}

type issue9274DeferThenConcurrentPrimaryExecutor struct {
	issue9274CountingRefreshExecutor
	manager   *Manager
	primaryID string
}

func (e *issue9274DeferThenConcurrentPrimaryExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil {
		e.mu.Lock()
		if e.byID == nil {
			e.byID = make(map[string]int)
		}
		e.byID[auth.ID]++
		e.refreshes++
		e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
		primaryID := e.primaryID
		manager := e.manager
		e.mu.Unlock()
		if auth.ID == primaryID {
			if manager != nil {
				if current, ok := manager.GetByID(primaryID); ok && current != nil {
					if current.Metadata == nil {
						current.Metadata = make(map[string]any)
					}
					current.Metadata["access_token"] = "concurrent-renewed-primary"
					current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
					if _, errUpdate := manager.Update(context.Background(), current); errUpdate != nil {
						return nil, errUpdate
					}
				}
			}
			return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
		}
	}
	return e.issue9274Executor.Refresh(ctx, auth)
}

func TestClaudeConcurrentPrimaryRenewalSkipsBackupAfterDeferredRefresh_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274DeferThenConcurrentPrimaryExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-deferred-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-deferred-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	exec.manager = manager
	exec.primaryID = primary.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the concurrently renewed primary", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want concurrently renewed primary %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 after the deferred primary became selectable", backupRefreshes)
	}
}

type issue9274DeferPreferredTierExecutor struct {
	issue9274CountingRefreshExecutor
	manager  *Manager
	renewID  string
	deferIDs map[string]struct{}
}

func (e *issue9274DeferPreferredTierExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil {
		e.mu.Lock()
		if e.byID == nil {
			e.byID = make(map[string]int)
		}
		e.byID[auth.ID]++
		e.refreshes++
		e.sawRequest = baseauth.HasRequestRefreshReadiness(ctx)
		_, deferRefresh := e.deferIDs[auth.ID]
		renewID := e.renewID
		manager := e.manager
		e.mu.Unlock()
		if deferRefresh {
			if manager != nil && renewID != "" && auth.ID == renewID {
				if current, ok := manager.GetByID(renewID); ok && current != nil {
					if current.Metadata == nil {
						current.Metadata = make(map[string]any)
					}
					current.Metadata["access_token"] = "concurrent-renewed-primary"
					current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
					if _, errUpdate := manager.Update(context.Background(), current); errUpdate != nil {
						return nil, errUpdate
					}
				}
			}
			return nil, fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
		}
	}
	return e.issue9274Executor.Refresh(ctx, auth)
}

func TestClaudeConcurrentPreferredRenewalSkipsBackupWithExpiredSibling_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274DeferPreferredTierExecutor{}
	manager.RegisterExecutor(exec)

	renewed, errRenewed := manager.Register(ctx, &Auth{
		ID:       "claude-standby-deferred-preferred-a",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-preferred-a",
			"refresh_token": "claude-refresh-preferred-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errRenewed != nil {
		t.Fatal(errRenewed)
	}
	sibling, errSibling := manager.Register(ctx, &Auth{
		ID:       "claude-standby-deferred-preferred-c",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-preferred-c",
			"refresh_token": "claude-refresh-preferred-c",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errSibling != nil {
		t.Fatal(errSibling)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-deferred-preferred-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	exec.manager = manager
	exec.renewID = renewed.ID
	exec.deferIDs = map[string]struct{}{
		renewed.ID: {},
		sibling.ID: {},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(renewed.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(sibling.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(renewed.ID)
		reg.UnregisterClient(sibling.ID)
		reg.UnregisterClient(backup.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want selection of the concurrently renewed preferred credential", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != renewed.ID {
		t.Fatalf("served credential = %s, want concurrently renewed preferred %s", served, renewed.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 when a preferred credential is already selectable", backupRefreshes)
	}
}

type issue9274CooldownDuringRefreshExecutor struct {
	issue9274CountingRefreshExecutor
	manager *Manager
	model   string
}

func (e *issue9274CooldownDuringRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil && e.manager != nil {
		retryAfter := time.Hour
		e.manager.MarkResult(context.Background(), Result{
			AuthID:     auth.ID,
			Provider:   "claude",
			Model:      e.model,
			Success:    false,
			RetryAfter: &retryAfter,
			Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
		})
	}
	return e.issue9274CountingRefreshExecutor.Refresh(ctx, auth)
}

func TestClaudeCooldownDuringRefreshDoesNotRepickUnchangedPool_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CooldownDuringRefreshExecutor{model: "claude-opus-5-5"}
	manager.RegisterExecutor(exec)
	exec.manager = manager

	expired, errExpired := manager.Register(ctx, &Auth{
		ID:       "claude-standby-cooldown-refresh-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errExpired != nil {
		t.Fatal(errExpired)
	}
	valid, errValid := manager.Register(ctx, &Auth{
		ID:       "claude-standby-cooldown-refresh-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errValid != nil {
		t.Fatal(errValid)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(expired.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(valid.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(expired.ID)
		reg.UnregisterClient(valid.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: []string{valid.ID},
				DelegateBuiltin:   pluginapi.SchedulerBuiltinRoundRobin,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after refresh left the renewed credential cooling, want the original selection failure")
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 pick when the refreshed credential is not selectable", scheduler.calls)
	}
	exec.mu.Lock()
	refreshes := exec.byID[expired.ID]
	exec.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("refresh calls = %d, want 1 recovery refresh", refreshes)
	}
}

func TestClaudeReleasedSessionRestorerKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-released-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-released-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-2 * time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Session-Id": {"sess-9274-restorer-released"}},
	}
	if released := manager.InvalidateSessionAffinity("sess-9274-restorer-released"); !released.Active {
		t.Fatal("InvalidateSessionAffinity() did not release the explicit session")
	}

	manager.mu.Lock()
	for _, id := range []string{primary.ID, backup.ID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-" + id
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	}
	manager.mu.Unlock()

	exec.mu.Lock()
	exec.byID = make(map[string]int)
	exec.lastAuthID = ""
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want preferred-tier recovery after the session release", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 when the released session cannot restore", backupRefreshes)
	}
	_, _, lookups, _, _, _ := plugin.stats()
	if lookups != 0 {
		t.Fatalf("restore lookup calls = %d, want 0 for an explicitly released session", lookups)
	}
}

func TestClaudeReleasedParentSubagentRestorerStillRenewsBackup_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-subagent-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-subagent-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-2 * time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	if released := manager.InvalidateSessionAffinity("sess-9274-restorer-subagent"); !released.Active {
		t.Fatal("InvalidateSessionAffinity() did not release the parent session")
	}

	manager.mu.Lock()
	for _, id := range []string{primary.ID, backup.ID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-" + id
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	}
	manager.mu.Unlock()

	opts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Claude-Code-Session-Id": {"sess-9274-restorer-subagent"},
			"X-Claude-Code-Agent-Id":   {"worker-1"},
		},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want subagent restore after the parent release", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 because subagent restore still runs after a parent release", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want restored backup %s", served, backup.ID)
	}
	_, _, lookups, _, restored, _ := plugin.stats()
	if lookups == 0 {
		t.Fatal("restore lookup was not consulted for the subagent session")
	}
	if restored == 0 {
		t.Fatal("saved credential was not restored for the subagent session")
	}
}

func TestClaudeReleasedParentForkRestorerStillRenewsBackup_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-fork-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-fork-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "valid-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &fakeAdvisorAndRestorerPlugin{
		store:           newFakePersistedBindingStore(),
		restorerEnabled: true,
		lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			return pluginapi.SessionBindingRestoreLookupResponse{
				Handled:      true,
				AuthID:       backup.ID,
				LastActiveAt: time.Now().Add(-2 * time.Minute),
				ExpiresAt:    time.Now().Add(time.Hour),
			}, true, nil
		},
	}
	manager.SetPluginScheduler(plugin)

	if released := manager.InvalidateSessionAffinity("sess-9274-restorer-fork-parent"); !released.Active {
		t.Fatal("InvalidateSessionAffinity() did not release the parent session")
	}

	manager.mu.Lock()
	for _, id := range []string{primary.ID, backup.ID} {
		current := manager.auths[id]
		current.Metadata["access_token"] = "expired-" + id
		current.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	}
	manager.mu.Unlock()

	opts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Session-Id":        {"sess-9274-restorer-fork-child"},
			"X-Parent-Session-ID": {"sess-9274-restorer-fork-parent"},
		},
		Metadata: map[string]any{
			cliproxyexecutor.IsForkMetadataKey: true,
		},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want fork restore after the parent release", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 because fork restore still runs after a parent release", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want restored backup %s", served, backup.ID)
	}
	_, _, lookups, _, restored, _ := plugin.stats()
	if lookups == 0 {
		t.Fatal("restore lookup was not consulted for the fork session")
	}
	if restored == 0 {
		t.Fatal("saved credential was not restored for the fork session")
	}
}

func TestClaudeProbeReuseKeepsApprovedCandidateSnapshot_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		RebindOn: SessionAffinityRebindOnNever,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-snapshot-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority":          "10",
			"organization_type": "claude_max",
		},
		Metadata: map[string]any{
			"access_token":      "valid-primary",
			"refresh_token":     "claude-refresh-primary",
			"expired":           time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			"organization_type": "claude_max",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-probe-snapshot-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority":          "1",
			"organization_type": "claude_max",
		},
		Metadata: map[string]any{
			"access_token":      "valid-backup",
			"refresh_token":     "claude-refresh-backup",
			"expired":           time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":      "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			"organization_type": "claude_max",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-probe-snapshot"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     primary.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: quota exhausted"},
	})
	manager.mu.Lock()
	currentBackup := manager.auths[backup.ID]
	currentBackup.Metadata["access_token"] = "expired-backup"
	currentBackup.Metadata["expired"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	manager.mu.Unlock()

	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			approvedMax := false
			for _, candidate := range req.Candidates {
				if candidate.ID == backup.ID && candidate.Attributes["organization_type"] == "claude_max" {
					approvedMax = true
					break
				}
			}
			if !approvedMax {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			manager.mu.Lock()
			live := manager.auths[backup.ID]
			live.Metadata["access_token"] = "concurrent-renewed-backup"
			live.Metadata["expired"] = time.Now().Add(4 * time.Hour).Format(time.RFC3339)
			live.Metadata["organization_type"] = "claude_pro"
			if live.Attributes == nil {
				live.Attributes = make(map[string]string)
			}
			live.Attributes["organization_type"] = "claude_pro"
			manager.mu.Unlock()
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: backup.ID}, true, nil
		},
	})

	exec.mu.Lock()
	exec.lastAuthID = ""
	exec.mu.Unlock()
	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts)
	exec.mu.Lock()
	served := exec.lastAuthID
	exec.mu.Unlock()
	if errExec == nil {
		t.Fatalf("Execute() served %s after the probe approved Max and the live plan became Pro, want the scheduler to refuse the changed plan", served)
	}
	if served == backup.ID {
		t.Fatalf("served credential = %s, want no execution of the plan-changed backup", served)
	}
}

type issue9274UpstreamThenScopedRefreshExecutor struct {
	issue9274RequestScopedRefreshExecutor
	failExecuteID string
}

func (e *issue9274UpstreamThenScopedRefreshExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if auth != nil && auth.ID == e.failExecuteID {
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
		e.mu.Lock()
		e.lastAuthID = auth.ID
		e.mu.Unlock()
		return cliproxyexecutor.Response{}, &Error{
			Code:       "upstream_unavailable",
			Message:    "upstream 503",
			Retryable:  true,
			HTTPStatus: http.StatusServiceUnavailable,
		}
	}
	return e.issue9274Executor.Execute(ctx, auth, req, opts)
}

func TestClaudeRequestScopedRefreshKeepsValidationErrorAfterUpstreamFailure_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274UpstreamThenScopedRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-scoped-after-503-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "valid-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-scoped-after-503-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	exec.failExecuteID = primary.ID
	exec.failID = backup.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want request-scoped refresh error after the upstream 503")
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusBadRequest {
		t.Fatalf("Execute() error = %v, status = %d, want request-scoped 400 rather than the earlier 503", errExec, gotStatus)
	}
	if !isRequestScopedError(errExec) {
		t.Fatalf("Execute() error = %v, want request-scoped refresh error", errExec)
	}
	exec.mu.Lock()
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 request-scoped recovery refresh", backupRefreshes)
	}
}

func TestClaudeCustomSelectorConsumesRenewalFromPickSnapshot_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274RefuseRecoveredCustomSelector{}
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-custom-snapshot-a",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-custom-snapshot-b",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	pickCalls := 0
	previousHook := claudePickCandidateCloneHook
	claudePickCandidateCloneHook = func() {
		pickCalls++
		if pickCalls != 2 {
			return
		}
		manager.mu.Lock()
		current := manager.auths[backup.ID]
		current.Metadata["access_token"] = "concurrent-renewed-backup"
		current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
		manager.mu.Unlock()
	}
	t.Cleanup(func() { claudePickCandidateCloneHook = previousHook })

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the custom selector refused the recovered pool, want selection failure")
	}
	selector.mu.Lock()
	recovered := selector.recovered
	selector.mu.Unlock()
	if recovered != 1 {
		t.Fatalf("recovered-pool selector picks = %d, want 1 pick after the selector already saw the concurrent renewal", recovered)
	}
}

func TestClaudeQuotaAffinityTransientFailoverKeepsPreferredTierRecovery_Issue9274(t *testing.T) {
	previousCooldown := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previousCooldown) })

	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnQuota,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-transient-bound",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "5",
		},
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	advisor := &testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-advisor-transient"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID:     bound.ID,
		Provider:   "claude",
		Model:      "claude-opus-5-5",
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream 503"},
	})

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-transient-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-transient-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.byID = make(map[string]int)
	exec.lastAuthID = ""
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want preferred-tier failover while the binding is preserved", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want higher-priority %s", served, primary.ID)
	}
	if backupRefreshes != 0 {
		t.Fatalf("backup refresh calls = %d, want 0 when transient failover skips the binding advisor", backupRefreshes)
	}
}

type issue9274DecliningRestorerPlugin struct {
	*fakeAdvisorAndRestorerPlugin
}

func (p *issue9274DecliningRestorerPlugin) HasScheduler() bool { return true }

func (p *issue9274DecliningRestorerPlugin) HasSessionBindingRestorer() bool {
	return p != nil && p.fakeAdvisorAndRestorerPlugin != nil && p.restorerEnabled
}

func (p *issue9274DecliningRestorerPlugin) PickAuth(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	return pluginapi.SchedulerPickResponse{Handled: false}, false, nil
}

func TestClaudeDecliningSchedulerRestorerRecoveryRenewsLowerPrioritySavedCredential_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-decline-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-restorer-decline-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	plugin := &issue9274DecliningRestorerPlugin{
		fakeAdvisorAndRestorerPlugin: &fakeAdvisorAndRestorerPlugin{
			store:           newFakePersistedBindingStore(),
			restorerEnabled: true,
			lookupHook: func(_ context.Context, _ pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				return pluginapi.SessionBindingRestoreLookupResponse{
					Handled:      true,
					AuthID:       backup.ID,
					LastActiveAt: time.Now().Add(-2 * time.Minute),
					ExpiresAt:    time.Now().Add(time.Hour),
				}, true, nil
			},
		},
	}
	manager.SetPluginScheduler(plugin)

	opts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": {"sess-9274-restorer-decline"}},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want restoration after the full scheduler declined", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so restore lookup can see the saved lower-priority credential", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want restored backup %s", served, backup.ID)
	}
	_, _, lookups, _, restored, _ := plugin.stats()
	if lookups == 0 {
		t.Fatal("restore lookup was not consulted after the full scheduler declined")
	}
	if restored == 0 {
		t.Fatal("saved credential was not restored after declining-scheduler recovery")
	}
}

func TestClaudeFullSchedulerConsumesRenewalFromPickSnapshot_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	auth, errAuth := manager.Register(ctx, &Auth{
		ID:       "claude-standby-scheduler-snapshot-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errAuth != nil {
		t.Fatal(errAuth)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			excluded := make([]string, 0, len(req.Candidates))
			for _, candidate := range req.Candidates {
				excluded = append(excluded, candidate.ID)
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           true,
				ExcludeCandidates: excluded,
				DelegateBuiltin:   pluginapi.SchedulerBuiltinRoundRobin,
			}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	previousHook := claudePickCandidateCloneHook
	claudePickCandidateCloneHook = func() {
		manager.mu.Lock()
		current := manager.auths[auth.ID]
		if current != nil && current.Metadata != nil {
			current.Metadata["access_token"] = "concurrent-renewed-a"
			current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
		}
		manager.mu.Unlock()
	}
	t.Cleanup(func() { claudePickCandidateCloneHook = previousHook })

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the scheduler excluded every recovered candidate, want selection failure")
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 pick after the scheduler already saw the concurrent renewal", scheduler.calls)
	}
}

type issue9274RefuseValidCustomSelector struct{}

func (s *issue9274RefuseValidCustomSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	now := time.Now()
	for _, auth := range auths {
		if auth != nil && auth.HasValidAccessToken(now) {
			return nil, &Error{Code: "auth_unavailable", Message: "custom selector refused the remaining candidate"}
		}
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no valid candidate"}
}

func TestClaudeDecliningSchedulerKeepsPluginPickSnapshot_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &issue9274RefuseValidCustomSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	expired, errExpired := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-native-snapshot-a",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errExpired != nil {
		t.Fatal(errExpired)
	}
	valid, errValid := manager.Register(ctx, &Auth{
		ID:       "claude-standby-plugin-native-snapshot-b",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errValid != nil {
		t.Fatal(errValid)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(expired.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(valid.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(expired.ID)
		reg.UnregisterClient(valid.ID)
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			excluded := make([]string, 0, 1)
			for _, candidate := range req.Candidates {
				if candidate.ID == expired.ID {
					excluded = append(excluded, candidate.ID)
				}
			}
			return pluginapi.SchedulerPickResponse{
				Handled:           false,
				ExcludeCandidates: excluded,
			}, false, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	previousHook := claudePickCandidateCloneHook
	claudePickCandidateCloneHook = func() {
		manager.mu.Lock()
		current := manager.auths[expired.ID]
		if current != nil && current.Metadata != nil && current.Metadata["access_token"] == "expired-access-a" {
			current.Metadata["access_token"] = "concurrent-renewed-a"
			current.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
		}
		manager.mu.Unlock()
	}
	t.Cleanup(func() { claudePickCandidateCloneHook = previousHook })

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded after the native selector refused the remaining candidate, want selection failure")
	}
	if scheduler.calls != 1 {
		t.Fatalf("scheduler picks = %d, want 1 pick after the plugin already saw the concurrent renewal", scheduler.calls)
	}
}

type issue9274InvalidPickSelector struct{}

func (s *issue9274InvalidPickSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	now := time.Now()
	for _, auth := range auths {
		if auth != nil && auth.HasValidAccessToken(now) {
			return nil, &Error{Code: "invalid_request", Message: "selector rejected the request", HTTPStatus: http.StatusBadRequest}
		}
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no valid candidate"}
}

func TestClaudePostRefreshSelectorInvalidRequestIsPropagated_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &issue9274InvalidPickSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	auth, errAuth := manager.Register(ctx, &Auth{
		ID:       "claude-standby-post-refresh-invalid",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "expired-access",
			"refresh_token": "claude-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errAuth != nil {
		t.Fatal(errAuth)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want the selector invalid_request error after renewal")
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusBadRequest {
		t.Fatalf("Execute() error = %v, status = %d, want selector 400 rather than auth_unavailable", errExec, gotStatus)
	}
}

type issue9274CountingInvalidPickSelector struct {
	mu    sync.Mutex
	calls int
}

func (s *issue9274CountingInvalidPickSelector) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	now := time.Now()
	for _, auth := range auths {
		if auth != nil && auth.HasValidAccessToken(now) {
			return nil, &Error{Code: "invalid_request", Message: "selector rejected the request", HTTPStatus: http.StatusBadRequest}
		}
	}
	return nil, &Error{Code: "auth_unavailable", Message: "no valid candidate"}
}

func TestClaudeInitialInvalidRequestPickDoesNotRecover_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := &issue9274CountingInvalidPickSelector{}
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	valid, errValid := manager.Register(ctx, &Auth{
		ID:       "claude-standby-initial-invalid-valid",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "claude-refresh-valid",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errValid != nil {
		t.Fatal(errValid)
	}
	expired, errExpired := manager.Register(ctx, &Auth{
		ID:       "claude-standby-initial-invalid-expired",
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
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(valid.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(expired.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(valid.ID)
		reg.UnregisterClient(expired.ID)
	})

	_, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("Execute() succeeded, want the initial selector invalid_request error")
	}
	if gotStatus := statusCodeFromError(errExec); gotStatus != http.StatusBadRequest {
		t.Fatalf("Execute() error = %v, status = %d, want initial selector 400", errExec, gotStatus)
	}
	selector.mu.Lock()
	calls := selector.calls
	selector.mu.Unlock()
	if calls != 1 {
		t.Fatalf("selector picks = %d, want 1 pick after the initial request-invalid error", calls)
	}
	exec.mu.Lock()
	refreshes := exec.byID[expired.ID]
	exec.mu.Unlock()
	if refreshes != 0 {
		t.Fatalf("expired refresh calls = %d, want 0 after the initial request-invalid pick", refreshes)
	}
}

func TestClaudeUnsupportedBoundAuthKeepsAdvisorRecovery_Issue9274(t *testing.T) {
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		RebindOn: SessionAffinityRebindOnQuota,
	})
	t.Cleanup(selector.Stop)
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274CountingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	bound, errBound := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-unsupported-bound",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "5",
		},
		Metadata: map[string]any{
			"access_token":  "valid-bound",
			"refresh_token": "claude-refresh-bound",
			"expired":       time.Now().Add(4 * time.Hour).Format(time.RFC3339),
			"account_uuid":  "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		},
	})
	if errBound != nil {
		t.Fatal(errBound)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() { reg.UnregisterClient(bound.ID) })

	advisor := &testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			for _, candidate := range req.Candidates {
				if candidate.ID == "claude-standby-advisor-unsupported-backup" {
					return pluginapi.SchedulerPickResponse{Handled: true, AuthID: candidate.ID}, true, nil
				}
			}
			return pluginapi.SchedulerPickResponse{}, false, nil
		},
	}
	manager.SetPluginScheduler(advisor)

	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-9274-advisor-unsupported"}},
		Metadata: map[string]any{},
	}
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("initial Execute() error = %v, want session bind", errExec)
	}

	reg.RegisterClient(bound.ID, "claude", []*registry.ModelInfo{{ID: "claude-sonnet-4-5"}})

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-unsupported-primary",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-primary",
			"refresh_token": "claude-refresh-primary",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	backup, errBackup := manager.Register(ctx, &Auth{
		ID:       "claude-standby-advisor-unsupported-backup",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "1",
		},
		Metadata: map[string]any{
			"access_token":  "expired-backup",
			"refresh_token": "claude-refresh-backup",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errBackup != nil {
		t.Fatal(errBackup)
	}
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(backup.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(backup.ID)
	})

	exec.mu.Lock()
	exec.byID = make(map[string]int)
	exec.lastAuthID = ""
	exec.mu.Unlock()
	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, opts); errExec != nil {
		t.Fatalf("Execute() error = %v, want advisor selection after the bound credential lost model support", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	backupRefreshes := exec.byID[backup.ID]
	exec.mu.Unlock()
	if backupRefreshes != 1 {
		t.Fatalf("backup refresh calls = %d, want 1 so the binding advisor can see the lower-priority credential", backupRefreshes)
	}
	if served != backup.ID {
		t.Fatalf("served credential = %s, want advisor-selected backup %s", served, backup.ID)
	}
	advisor.mu.Lock()
	advisorCalls := advisor.advisorCalls
	advisor.mu.Unlock()
	if advisorCalls == 0 {
		t.Fatal("binding advisor was not consulted after the bound credential stopped supporting the model")
	}
}

type issue9274DisableSiblingRefreshExecutor struct {
	issue9274CountingRefreshExecutor
	manager   *Manager
	primaryID string
	siblingID string
}

func (e *issue9274DisableSiblingRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth != nil && auth.ID == e.primaryID && e.manager != nil && e.siblingID != "" {
		if current, ok := e.manager.GetByID(e.siblingID); ok && current != nil {
			current.Disabled = true
			current.Status = StatusDisabled
			if _, errUpdate := e.manager.Update(ctx, current); errUpdate != nil {
				return nil, errUpdate
			}
		}
	}
	return e.issue9274CountingRefreshExecutor.Refresh(ctx, auth)
}

func TestClaudeRecoverySkipsCredentialDisabledDuringSiblingRefresh_Issue9274(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	exec := &issue9274DisableSiblingRefreshExecutor{}
	manager.RegisterExecutor(exec)

	primary, errPrimary := manager.Register(ctx, &Auth{
		ID:       "claude-standby-disable-during-refresh-a",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-a",
			"refresh_token": "claude-refresh-a",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
	})
	if errPrimary != nil {
		t.Fatal(errPrimary)
	}
	sibling, errSibling := manager.Register(ctx, &Auth{
		ID:       "claude-standby-disable-during-refresh-b",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			"priority": "10",
		},
		Metadata: map[string]any{
			"access_token":  "expired-access-b",
			"refresh_token": "claude-refresh-b",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
			"account_uuid":  "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		},
	})
	if errSibling != nil {
		t.Fatal(errSibling)
	}
	exec.manager = manager
	exec.primaryID = primary.ID
	exec.siblingID = sibling.ID
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(primary.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	reg.RegisterClient(sibling.ID, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	t.Cleanup(func() {
		reg.UnregisterClient(primary.ID)
		reg.UnregisterClient(sibling.ID)
	})

	if _, errExec := manager.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5-5"}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Execute() error = %v, want the already-renewed primary", errExec)
	}
	exec.mu.Lock()
	served := exec.lastAuthID
	siblingRefreshes := exec.byID[sibling.ID]
	exec.mu.Unlock()
	if served != primary.ID {
		t.Fatalf("served credential = %s, want renewed primary %s", served, primary.ID)
	}
	if siblingRefreshes != 0 {
		t.Fatalf("sibling refresh calls = %d, want 0 after the sibling was disabled during the primary refresh", siblingRefreshes)
	}
}

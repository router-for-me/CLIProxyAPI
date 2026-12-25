package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const issue9274Model = "claude-opus-5-5"

// issue9274Executor defers every renewal that no client request is waiting on,
// like a Windows host in Modern Standby.
type issue9274Executor struct {
	refreshes  atomic.Int32
	refreshErr error
	servedBy   atomic.Value
}

func (e *issue9274Executor) Identifier() string { return "claude" }

func (e *issue9274Executor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.servedBy.Store(auth.ID)
	return cliproxyexecutor.Response{Payload: []byte(`{}`)}, nil
}

func (e *issue9274Executor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *issue9274Executor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *issue9274Executor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (e *issue9274Executor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	if !baseauth.IsInboundRequestRefresh(ctx) {
		return nil, baseauth.ErrRefreshDeferred
	}
	e.refreshes.Add(1)
	if e.refreshErr != nil {
		return nil, e.refreshErr
	}
	auth.Metadata["access_token"] = "renewed"
	auth.Metadata["expired"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
	return auth, nil
}

func newIssue9274Manager(t *testing.T, auths ...*Auth) (*Manager, *issue9274Executor) {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	exec := &issue9274Executor{}
	manager.RegisterExecutor(exec)
	reg := registry.GetGlobalRegistry()
	for _, auth := range auths {
		auth.Provider = "claude"
		auth.Metadata = map[string]any{
			"access_token":  auth.ID + "-old",
			"refresh_token": auth.ID + "-refresh",
			"expired":       time.Now().Add(-time.Minute).Format(time.RFC3339),
		}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
		reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: issue9274Model}})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	}
	return manager, exec
}

func executeIssue9274(manager *Manager) error {
	_, err := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: issue9274Model}, cliproxyexecutor.Options{})
	return err
}

func TestInboundRequestRenewsHighestPriorityExpiredClaudeAuth_Issue9274(t *testing.T) {
	manager, exec := newIssue9274Manager(t,
		&Auth{ID: "issue9274-backup", Status: StatusActive},
		&Auth{ID: "issue9274-primary", Status: StatusActive, Attributes: map[string]string{"priority": "10"}},
	)
	if _, err := manager.refreshAuthForRequest(withBackgroundRefresh(context.Background()), "issue9274-primary", ""); !errors.Is(err, baseauth.ErrRefreshDeferred) {
		t.Fatalf("background renewal = %v, want ErrRefreshDeferred", err)
	}
	if err := executeIssue9274(manager); err != nil {
		t.Fatalf("Execute() = %v, want success after renewal", err)
	}
	if got := exec.servedBy.Load(); got != "issue9274-primary" {
		t.Fatalf("served by %v, want issue9274-primary", got)
	}
	if got := exec.refreshes.Load(); got != 1 {
		t.Fatalf("renewals = %d, want 1", got)
	}
}

func TestInboundRenewalHonorsFailureBackoffThenRecovers_Issue9274(t *testing.T) {
	const id = "issue9274-backoff"
	manager, exec := newIssue9274Manager(t, &Auth{ID: id, Status: StatusActive})
	exec.refreshErr = errors.New("token host unreachable")
	for range 2 {
		if err := executeIssue9274(manager); err == nil {
			t.Fatal("Execute() succeeded, want failure while renewal fails")
		}
	}
	if got := exec.refreshes.Load(); got != 1 {
		t.Fatalf("renewals during backoff = %d, want 1", got)
	}

	exec.refreshErr = nil
	// Reloading an auth file with the same tokens must not lose the backoff.
	raw, path := []byte(`{"type":"claude"}`), filepath.Join(t.TempDir(), id+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	current, _ := manager.GetByID(id)
	reloaded := &Auth{ID: id, Provider: "claude", Status: StatusActive, Metadata: current.Metadata}
	reloaded.BindFileSnapshot(path, raw)
	if _, err := manager.Update(context.Background(), reloaded); err != nil {
		t.Fatal(err)
	}
	if current, _ = manager.GetByID(id); current.refreshFailureRetryAfter.IsZero() {
		t.Fatal("file reload dropped the renewal backoff")
	}

	// Standby deferrals keep NextRefreshAfter in the future after the backoff ends.
	manager.mu.Lock()
	manager.auths[id].refreshFailureRetryAfter = time.Now().Add(-time.Second)
	manager.auths[id].NextRefreshAfter = time.Now().Add(time.Minute)
	manager.mu.Unlock()
	if err := executeIssue9274(manager); err != nil {
		t.Fatalf("Execute() after backoff = %v, want success", err)
	}
}

func TestConcurrentInboundRequestsRenewOnce_Issue9274(t *testing.T) {
	manager, exec := newIssue9274Manager(t, &Auth{ID: "issue9274-concurrent", Status: StatusActive})
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- executeIssue9274(manager) }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Errorf("Execute() = %v, want success", err)
		}
	}
	if got := exec.refreshes.Load(); got != 1 {
		t.Fatalf("renewals = %d, want 1", got)
	}
}

func TestInboundRequestDoesNotRenewCoolingClaudeAuth_Issue9274(t *testing.T) {
	manager, exec := newIssue9274Manager(t, &Auth{
		ID: "issue9274-cooling", Status: StatusError, Unavailable: true, NextRetryAfter: time.Now().Add(10 * time.Minute),
	})
	if err := executeIssue9274(manager); err == nil {
		t.Fatal("Execute() succeeded, want cooldown failure")
	}
	if got := exec.refreshes.Load(); got != 0 {
		t.Fatalf("renewals = %d, want 0", got)
	}
}

func TestInboundRequestSkipsZeroWeightClaudeAuth_Issue9274(t *testing.T) {
	manager, exec := newIssue9274Manager(t,
		&Auth{ID: "issue9274-weighted", Status: StatusActive},
		&Auth{ID: "issue9274-zero-weight", Status: StatusActive, Attributes: map[string]string{"priority": "10", "weight": "0"}},
	)
	manager.SetSelector(&WeightedRoundRobinSelector{})
	if err := executeIssue9274(manager); err != nil {
		t.Fatalf("Execute() = %v, want success after renewal", err)
	}
	if got := exec.refreshes.Load(); got != 1 {
		t.Fatalf("renewals = %d, want 1", got)
	}
}

func TestInboundRenewalRequestStopEndsRequest_Issue9274(t *testing.T) {
	manager, exec := newIssue9274Manager(t,
		&Auth{ID: "issue9274-stop-a", Status: StatusActive},
		&Auth{ID: "issue9274-stop-b", Status: StatusActive},
	)
	exec.refreshErr = issue9274StopError{}
	err := executeIssue9274(manager)
	if !errors.Is(err, issue9274StopError{}) || isWrappedRequestStop(err) {
		t.Fatalf("Execute() = %T %v, want the executor's stop error", err, err)
	}
	if got := exec.refreshes.Load(); got != 1 {
		t.Fatalf("renewals = %d, want 1", got)
	}
}

type issue9274StopError struct{}

func (issue9274StopError) Error() string       { return "request refused" }
func (issue9274StopError) IsRequestStop() bool { return true }

func isWrappedRequestStop(err error) bool {
	_, wrapped := err.(requestStopError)
	return wrapped
}

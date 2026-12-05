package auth_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type claudeOnHoldFilestoreExecutor struct {
	mu        sync.Mutex
	callsByID map[string]int
	errByID   map[string]error
	notifyCh  chan string
}

func newClaudeOnHoldFilestoreExecutor() *claudeOnHoldFilestoreExecutor {
	return &claudeOnHoldFilestoreExecutor{
		callsByID: make(map[string]int),
		errByID:   make(map[string]error),
		notifyCh:  make(chan string, 16),
	}
}

func (e *claudeOnHoldFilestoreExecutor) Identifier() string { return "claude" }

func (e *claudeOnHoldFilestoreExecutor) Execute(context.Context, *coreauth.Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}

func (e *claudeOnHoldFilestoreExecutor) ExecuteStream(context.Context, *coreauth.Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
	return nil, nil
}

func (e *claudeOnHoldFilestoreExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	e.mu.Lock()
	e.callsByID[a.ID]++
	errRet := e.errByID[a.ID]
	e.mu.Unlock()
	select {
	case e.notifyCh <- a.ID:
	default:
	}
	if errRet != nil {
		return nil, errRet
	}
	out := a.Clone()
	if out.Metadata == nil {
		out.Metadata = make(map[string]any)
	}
	out.Metadata["access_token"] = "refreshed-claude-token"
	out.Metadata["expired"] = time.Now().Add(4 * time.Hour).UTC().Format(time.RFC3339)
	return out, nil
}

func (e *claudeOnHoldFilestoreExecutor) CountTokens(context.Context, *coreauth.Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}

func (e *claudeOnHoldFilestoreExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *claudeOnHoldFilestoreExecutor) callsFor(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.callsByID[id]
}

func writeClaudeAuthFile(t *testing.T, dir, filename, email string, expired time.Time) string {
	t.Helper()
	path := filepath.Join(dir, filename)
	doc := ojson.NewDoc([]byte("{}"))
	_ = doc.Set("type", "claude")
	_ = doc.Set("email", email)
	_ = doc.Set("access_token", "expired-claude-access")
	_ = doc.Set("refresh_token", "refresh-token-"+filename)
	_ = doc.Set("expired", expired.UTC().Format(time.RFC3339))
	if errWrite := os.WriteFile(path, doc.Bytes(), 0o600); errWrite != nil {
		t.Fatalf("write claude auth file %s: %v", path, errWrite)
	}
	return path
}

func TestClaudeAccountOnHoldFilestoreReloadAndReenable(t *testing.T) {
	ctx := context.Background()
	authDir := t.TempDir()
	expiredAt := time.Now().UTC().Add(-10 * time.Minute)
	holdPath := writeClaudeAuthFile(t, authDir, "claude-hold.json", "hold@example.com", expiredAt)
	writeClaudeAuthFile(t, authDir, "claude-healthy.json", "healthy@example.com", expiredAt)

	// Phase 1: trigger Claude 400 invalid_grant account_on_hold on refresh and confirm disk persistence.
	store1 := sdkauth.NewFileTokenStore()
	store1.SetBaseDir(authDir)
	m1 := coreauth.NewManager(store1, nil, nil)
	exec1 := newClaudeOnHoldFilestoreExecutor()
	exec1.errByID["claude-hold.json"] = fmt.Errorf("token refresh failed after 3 attempts: %w", errors.New(
		`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-persist"}`,
	))
	m1.RegisterExecutor(exec1)
	if errLoad := m1.Load(ctx); errLoad != nil {
		t.Fatalf("m1.Load() error = %v", errLoad)
	}

	_, _ = m1.ForceRefreshAuth(ctx, "claude-hold.json")

	rawAfterHold, errReadHold := os.ReadFile(holdPath)
	if errReadHold != nil {
		t.Fatalf("read persisted hold file: %v", errReadHold)
	}
	if !ojson.GetBytes(rawAfterHold, "disabled").Bool() {
		t.Fatalf("persisted JSON disabled = false, want true: %s", string(rawAfterHold))
	}
	if gotReason := ojson.GetBytes(rawAfterHold, "disabled_reason").String(); gotReason != "account_on_hold" {
		t.Fatalf("persisted JSON disabled_reason = %q, want account_on_hold: %s", gotReason, string(rawAfterHold))
	}

	stopAutoRefresh := func(m *coreauth.Manager, cancel context.CancelFunc) {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(ctx, 5*time.Second)
		defer stopCancel()
		if errStop := m.StopAutoRefreshContext(stopCtx); errStop != nil {
			t.Fatalf("StopAutoRefreshContext() error = %v", errStop)
		}
	}

	// Phase 2: simulate process restart with a fresh FileTokenStore and Manager.
	store2 := sdkauth.NewFileTokenStore()
	store2.SetBaseDir(authDir)
	m2 := coreauth.NewManager(store2, nil, nil)
	exec2 := newClaudeOnHoldFilestoreExecutor()
	m2.RegisterExecutor(exec2)
	if errLoad := m2.Load(ctx); errLoad != nil {
		t.Fatalf("m2.Load() error = %v", errLoad)
	}

	reloadedHold, okReload := m2.GetByID("claude-hold.json")
	if !okReload || reloadedHold == nil {
		t.Fatal("reloaded hold auth not found after restart")
	}
	if !reloadedHold.Disabled || reloadedHold.Status != coreauth.StatusDisabled {
		t.Fatalf("reloaded hold auth disabled=%v status=%q, want disabled", reloadedHold.Disabled, reloadedHold.Status)
	}
	if gotState := reloadedHold.RenewalStateAt(time.Now()); gotState != coreauth.RenewalStateDisabled {
		t.Fatalf("reloaded hold RenewalStateAt() = %q, want %q", gotState, coreauth.RenewalStateDisabled)
	}

	loopCtx2, cancel2 := context.WithCancel(ctx)
	m2.StartAutoRefresh(loopCtx2, 15*time.Minute)
	select {
	case refreshedID := <-exec2.notifyCh:
		if refreshedID != "claude-healthy.json" {
			stopAutoRefresh(m2, cancel2)
			t.Fatalf("unexpected periodic refresh for %q, want only claude-healthy.json", refreshedID)
		}
	case <-time.After(5 * time.Second):
		stopAutoRefresh(m2, cancel2)
		t.Fatal("timed out waiting for healthy control credential periodic refresh")
	}
	stopAutoRefresh(m2, cancel2)
	if got := exec2.callsFor("claude-hold.json"); got != 0 {
		t.Fatalf("periodic refresh calls for reloaded account_on_hold auth = %d, want 0", got)
	}

	// Phase 3: operator re-enables the credential -> disabled_reason must be cleared on disk,
	// and a subsequent restart resumes periodic background refresh.
	reenabled := reloadedHold.Clone()
	reenabled.Disabled = false
	reenabled.Status = coreauth.StatusActive
	reenabled.Metadata["disabled"] = false
	if _, errUpdate := m2.Update(ctx, reenabled); errUpdate != nil {
		t.Fatalf("m2.Update(reenabled) error = %v", errUpdate)
	}

	rawAfterReenable, errReadReenable := os.ReadFile(holdPath)
	if errReadReenable != nil {
		t.Fatalf("read re-enabled auth file: %v", errReadReenable)
	}
	if ojson.GetBytes(rawAfterReenable, "disabled").Bool() {
		t.Fatalf("persisted JSON disabled = true after re-enable: %s", string(rawAfterReenable))
	}
	if ojson.GetBytes(rawAfterReenable, "disabled_reason").Exists() {
		t.Fatalf("persisted JSON still contains disabled_reason after re-enable: %s", string(rawAfterReenable))
	}

	store3 := sdkauth.NewFileTokenStore()
	store3.SetBaseDir(authDir)
	m3 := coreauth.NewManager(store3, nil, nil)
	exec3 := newClaudeOnHoldFilestoreExecutor()
	m3.RegisterExecutor(exec3)
	if errLoad := m3.Load(ctx); errLoad != nil {
		t.Fatalf("m3.Load() error = %v", errLoad)
	}

	loopCtx3, cancel3 := context.WithCancel(ctx)
	m3.StartAutoRefresh(loopCtx3, 15*time.Minute)
	defer stopAutoRefresh(m3, cancel3)
	deadline := time.After(5 * time.Second)
	for exec3.callsFor("claude-hold.json") == 0 {
		select {
		case <-exec3.notifyCh:
		case <-deadline:
			t.Fatal("timed out waiting for periodic refresh after re-enable and reload")
		}
	}
}

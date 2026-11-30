package auth

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

// journalStore is a Store that also coordinates refresh grants.
type journalStore struct {
	codex.RefreshJournal
}

func (journalStore) List(context.Context) ([]*Auth, error)       { return nil, nil }
func (journalStore) Save(context.Context, *Auth) (string, error) { return "", nil }
func (journalStore) Delete(context.Context, string) error        { return nil }

// journalProbeExecutor records the refresh journal each Refresh call receives.
type journalProbeExecutor struct {
	*unauthorizedRefreshExecutor
	mu       sync.Mutex
	journals []codex.RefreshJournal
}

func (e *journalProbeExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.journals = append(e.journals, codex.RefreshJournalFromContext(ctx))
	e.mu.Unlock()
	return e.unauthorizedRefreshExecutor.Refresh(ctx, auth)
}

func TestManagerAttachesJournalForClaudeRefresh(t *testing.T) {
	ctx := context.Background()
	store := journalStore{RefreshJournal: codex.NewMemoryRefreshJournal()}
	manager := NewManager(store, nil, nil)
	executor := &journalProbeExecutor{unauthorizedRefreshExecutor: &unauthorizedRefreshExecutor{id: "claude"}}
	manager.RegisterExecutor(executor)
	auth := &Auth{ID: "claude-journal", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
		"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(time.Hour).Format(time.RFC3339),
	}}
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	if _, errRefresh := manager.ForceRefreshAuth(ctx, auth.ID); errRefresh != nil {
		t.Fatal(errRefresh)
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	if len(executor.journals) != 1 || executor.journals[0] != codex.RefreshJournal(store) {
		t.Fatalf("Claude refresh journals = %v, want the store's journal", executor.journals)
	}
}

func TestClaudeRefreshOutcomeUnknownNotUnauthorized(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	executor := &unauthorizedRefreshExecutor{id: "claude", refreshErr: &codex.RefreshOutcomeUnknownError{Stage: "transport"}}
	manager.RegisterExecutor(executor)
	auth := &Auth{ID: "claude-unknown-outcome", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
		"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339),
	}}
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	manager.refreshAuth(ctx, auth.ID)
	current, _ := manager.GetByID(auth.ID)
	if current == nil || current.LastError == nil || current.LastError.Code != "refresh_outcome_unknown" {
		t.Fatalf("expired Claude credential with an unknown refresh outcome: LastError=%#v", current.LastError)
	}
	if hasUnauthorizedAuthFailure(current) {
		t.Fatal("an unknown refresh outcome must not become a terminal unauthorized failure")
	}
	if !current.RequiresSignIn || current.NextRefreshAfter.IsZero() {
		t.Fatalf("unknown outcome must require recovery and keep a recheck scheduled: requiresSignIn=%v next=%v", current.RequiresSignIn, current.NextRefreshAfter)
	}
}

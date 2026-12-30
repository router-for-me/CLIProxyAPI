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

func TestClaudePendingRefreshOutcomeStaysEligibleForRecovery(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	executor := &unauthorizedRefreshExecutor{id: "claude", refreshErr: &codex.RefreshOutcomeUnknownError{Stage: "pending"}}
	manager.RegisterExecutor(executor)
	auth := &Auth{ID: "claude-pending-recovery", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
		"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339),
	}}
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatal(errRegister)
	}

	now := time.Now()
	manager.refreshAuth(ctx, auth.ID)
	current, _ := manager.GetByID(auth.ID)
	if current == nil || !current.Unavailable || current.Status != StatusError {
		t.Fatalf("pending expired credential = %+v, want unavailable StatusError", current)
	}
	if current.LastError == nil || current.LastError.Code != "refresh_outcome_unknown" || current.LastError.HTTPStatus != 503 {
		t.Fatalf("LastError = %#v, want 503 refresh_outcome_unknown", current.LastError)
	}
	if hasUnauthorizedAuthFailure(current) || current.RequiresSignIn || current.RejectedRefreshToken != "" || current.AllRefreshGrantsRejected() {
		t.Fatalf("pending outcome must stay eligible for journal rechecks: unauthorized=%v requiresSignIn=%v rejected=%q", hasUnauthorizedAuthFailure(current), current.RequiresSignIn, current.RejectedRefreshToken)
	}
	if current.NextRefreshAfter.IsZero() || !current.NextRefreshAfter.After(now) {
		t.Fatalf("NextRefreshAfter = %v, want future recheck after %v", current.NextRefreshAfter, now)
	}

	// A second non-forced refresh must still consult the executor/journal while pending.
	manager.refreshAuth(ctx, auth.ID)
	if executor.RefreshCalls() != 2 {
		t.Fatalf("RefreshCalls while pending = %d, want 2 so the journal is rechecked", executor.RefreshCalls())
	}

	// Once the peer writes a receipt, the next non-forced refresh adopts it and recovers.
	newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	executor.mu.Lock()
	executor.refreshErr = nil
	executor.refreshTokens = map[string]string{auth.ID: "access-1"}
	executor.refreshMeta = map[string]any{
		"refresh_token": "refresh-1",
		"expired":       newExpiry,
	}
	executor.mu.Unlock()

	manager.refreshAuth(ctx, auth.ID)
	recovered, _ := manager.GetByID(auth.ID)
	if recovered == nil || recovered.Unavailable || recovered.Status != StatusActive || recovered.LastError != nil || recovered.RefreshError != nil {
		t.Fatalf("recovered credential = %+v, want active with cleared errors", recovered)
	}
	if got := recovered.Metadata["access_token"]; got != "access-1" {
		t.Fatalf("recovered access_token = %v, want access-1", got)
	}
}

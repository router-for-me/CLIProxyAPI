package auth

import (
	"context"
	"errors"
	"net/http"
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

type staleTokenStore struct {
	mu       sync.Mutex
	reject   bool
	saveHits int
}

func (s *staleTokenStore) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *staleTokenStore) Delete(context.Context, string) error  { return nil }
func (s *staleTokenStore) Save(ctx context.Context, _ *Auth) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveHits++
	if s.reject {
		if _, hasExpected := PersistExpectedTokens(ctx); hasExpected {
			return "", ErrStaleCredentialWrite
		}
	}
	return "", nil
}

func TestManagerModifyReportsConflictOnStaleClaudeCredentialWrite(t *testing.T) {
	ctx := context.Background()
	store := &staleTokenStore{}
	manager := NewManager(store, nil, nil)
	auth := &Auth{
		ID:       "claude-stale-modify",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "access-0",
			"refresh_token": "refresh-0",
		},
	}
	registered, errRegister := manager.Register(ctx, auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	// Simulate another instance rotating the stored credential while this manager keeps tokens 0.
	store.mu.Lock()
	store.reject = true
	store.mu.Unlock()

	// Background write-backs remain quietly skipped.
	manager.MarkResult(ctx, Result{
		AuthID:   registered.ID,
		Provider: "claude",
		Model:    "claude-sonnet-4-5",
		Success:  true,
	})

	// Explicit Modify edits must fail with ErrStaleCredentialWrite and leave runtime state intact.
	_, committed, errModify := manager.Modify(ctx, registered.ID, registered.RegistrationEpoch, func(cur *Auth) error {
		cur.Disabled = true
		cur.Status = StatusDisabled
		return nil
	})
	if committed || !errors.Is(errModify, ErrStaleCredentialWrite) {
		t.Fatalf("Modify on stale credential = (committed=%v, err=%v), want (false, ErrStaleCredentialWrite)", committed, errModify)
	}
	current, _ := manager.GetByID(registered.ID)
	if current == nil || current.Disabled || current.Status == StatusDisabled {
		t.Fatalf("stale Modify mutated runtime auth despite conflict: %+v", current)
	}
}

func TestClaudeReceiptReadRefreshOutcomeStaysEligibleForRecovery(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	executor := &unauthorizedRefreshExecutor{
		id:         "claude",
		refreshErr: &codex.RefreshOutcomeUnknownError{Stage: "receipt-read", Cause: errors.New("storage timeout")},
	}
	manager.RegisterExecutor(executor)
	auth := &Auth{ID: "claude-receipt-read", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
		"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339),
	}}
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatal(errRegister)
	}

	now := time.Now()
	manager.refreshAuth(ctx, auth.ID)
	current, _ := manager.GetByID(auth.ID)
	if current == nil || !current.Unavailable || current.Status != StatusError {
		t.Fatalf("receipt-read expired credential = %+v, want unavailable StatusError", current)
	}
	if current.LastError == nil || current.LastError.Code != "refresh_outcome_unknown" || current.LastError.HTTPStatus != 503 {
		t.Fatalf("LastError = %#v, want 503 refresh_outcome_unknown", current.LastError)
	}
	if hasUnauthorizedAuthFailure(current) || current.RequiresSignIn || current.RejectedRefreshToken != "" || current.AllRefreshGrantsRejected() {
		t.Fatalf("receipt-read outcome must stay eligible for journal rechecks: unauthorized=%v requiresSignIn=%v rejected=%q", hasUnauthorizedAuthFailure(current), current.RequiresSignIn, current.RejectedRefreshToken)
	}
	if current.NextRefreshAfter.IsZero() || !current.NextRefreshAfter.After(now) {
		t.Fatalf("NextRefreshAfter = %v, want future recheck after %v", current.NextRefreshAfter, now)
	}

	manager.refreshAuth(ctx, auth.ID)
	if executor.RefreshCalls() != 2 {
		t.Fatalf("RefreshCalls after receipt-read = %d, want 2 so the journal is rechecked", executor.RefreshCalls())
	}

	newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	executor.mu.Lock()
	executor.refreshErr = nil
	executor.refreshTokens = map[string]string{auth.ID: "access-1"}
	executor.refreshMeta = map[string]any{"refresh_token": "refresh-1", "expired": newExpiry}
	executor.mu.Unlock()

	manager.refreshAuth(ctx, auth.ID)
	recovered, _ := manager.GetByID(auth.ID)
	if recovered == nil || recovered.Unavailable || recovered.Status != StatusActive || recovered.LastError != nil || recovered.RefreshError != nil {
		t.Fatalf("recovered credential = %+v, want active with cleared errors", recovered)
	}
}

func TestClaudeClaimFailureStaysEligibleForRecovery(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "claim",
			err:  &codex.RefreshOutcomeUnknownError{Stage: "claim", Cause: errors.New("postgres disconnect")},
		},
		{
			name: "claim-release",
			err:  errors.Join(&codex.RefreshPreSendError{Stage: "connect", Cause: errors.New("dial refused")}, &codex.RefreshOutcomeUnknownError{Stage: "claim-release", Cause: errors.New("postgres disconnect")}),
		},
		{
			name: "claim-storage-401",
			err:  &codex.RefreshOutcomeUnknownError{Stage: "claim", Cause: oauthStatusError{code: http.StatusUnauthorized, msg: "storage unauthorized"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			manager := NewManager(nil, nil, nil)
			executor := &unauthorizedRefreshExecutor{
				id:         "claude",
				refreshErr: tc.err,
			}
			manager.RegisterExecutor(executor)
			auth := &Auth{ID: "claude-claim-" + tc.name, Provider: "claude", Status: StatusActive, Metadata: map[string]any{
				"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339),
			}}
			if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
				t.Fatal(errRegister)
			}

			now := time.Now()
			manager.refreshAuth(ctx, auth.ID)
			current, _ := manager.GetByID(auth.ID)
			if current == nil || !current.Unavailable || current.Status != StatusError {
				t.Fatalf("expired credential after %s = %+v, want unavailable StatusError", tc.name, current)
			}
			if current.LastError == nil || current.LastError.Code != "refresh_outcome_unknown" || current.LastError.HTTPStatus != http.StatusServiceUnavailable || !current.LastError.Retryable {
				t.Fatalf("LastError = %#v, want retryable 503 refresh_outcome_unknown", current.LastError)
			}
			if hasUnauthorizedAuthFailure(current) || current.RequiresSignIn || current.RejectedRefreshToken != "" || current.AllRefreshGrantsRejected() {
				t.Fatalf("%s outcome must stay eligible for journal rechecks: unauthorized=%v requiresSignIn=%v rejected=%q", tc.name, hasUnauthorizedAuthFailure(current), current.RequiresSignIn, current.RejectedRefreshToken)
			}
			if current.NextRefreshAfter.IsZero() || !current.NextRefreshAfter.After(now) {
				t.Fatalf("NextRefreshAfter = %v, want future recheck after %v", current.NextRefreshAfter, now)
			}

			manager.refreshAuth(ctx, auth.ID)
			if executor.RefreshCalls() != 2 {
				t.Fatalf("RefreshCalls after %s = %d, want 2 so the journal is rechecked", tc.name, executor.RefreshCalls())
			}

			newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			executor.mu.Lock()
			executor.refreshErr = nil
			executor.refreshTokens = map[string]string{auth.ID: "access-1"}
			executor.refreshMeta = map[string]any{"refresh_token": "refresh-1", "expired": newExpiry}
			executor.mu.Unlock()

			manager.refreshAuth(ctx, auth.ID)
			recovered, _ := manager.GetByID(auth.ID)
			if recovered == nil || recovered.Unavailable || recovered.Status != StatusActive || recovered.LastError != nil || recovered.RefreshError != nil {
				t.Fatalf("recovered credential = %+v, want active with cleared errors", recovered)
			}
		})
	}
}

type failingJournalResolverStore struct {
	err error
}

func (s failingJournalResolverStore) List(context.Context) ([]*Auth, error)       { return nil, nil }
func (s failingJournalResolverStore) Save(context.Context, *Auth) (string, error) { return "", nil }
func (s failingJournalResolverStore) Delete(context.Context, string) error        { return nil }
func (s failingJournalResolverStore) RefreshJournalFor(*Auth) (codex.RefreshJournal, error) {
	return nil, s.err
}

func TestResolveStoreRefreshJournalFailsClosed(t *testing.T) {
	errResolver := errors.New("journal resolution failed")
	store := failingJournalResolverStore{err: errResolver}
	auth := &Auth{ID: "claude-resolve-fail", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
		"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(time.Hour).Format(time.RFC3339),
	}}

	if _, err := ResolveStoreRefreshJournal(store, auth); !errors.Is(err, errResolver) || !codex.IsRefreshPreSendError(err) {
		t.Fatalf("ResolveStoreRefreshJournal error = %v, want pre-send error wrapping %v", err, errResolver)
	}

	manager := NewManager(store, nil, nil)
	executor := &unauthorizedRefreshExecutor{id: "claude"}
	manager.RegisterExecutor(executor)
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatal(errRegister)
	}
	if _, errForce := manager.ForceRefreshAuth(context.Background(), auth.ID); !errors.Is(errForce, errResolver) || !codex.IsRefreshPreSendError(errForce) {
		t.Fatalf("ForceRefreshAuth error = %v, want pre-send error wrapping %v", errForce, errResolver)
	}
	if executor.RefreshCalls() != 0 {
		t.Fatalf("RefreshCalls = %d, want 0 when journal resolution fails", executor.RefreshCalls())
	}
}

func TestClaudeReceiptWriteFailureStaysEligibleForRecovery(t *testing.T) {
	t.Run("receipt-write without upstream error stays eligible for recovery", func(t *testing.T) {
		ctx := context.Background()
		manager := NewManager(nil, nil, nil)
		executor := &unauthorizedRefreshExecutor{
			id:         "claude",
			refreshErr: errors.Join(nil, &codex.RefreshOutcomeUnknownError{Stage: "receipt-write", Cause: errors.New("completion ack lost")}),
		}
		manager.RegisterExecutor(executor)
		auth := &Auth{ID: "claude-receipt-write-ok", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
			"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339),
		}}
		if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
			t.Fatal(errRegister)
		}

		now := time.Now()
		manager.refreshAuth(ctx, auth.ID)
		current, _ := manager.GetByID(auth.ID)
		if current == nil || !current.Unavailable || current.Status != StatusError {
			t.Fatalf("expired credential after receipt-write = %+v, want unavailable StatusError", current)
		}
		if current.LastError == nil || current.LastError.Code != "refresh_outcome_unknown" || current.LastError.HTTPStatus != http.StatusServiceUnavailable || !current.LastError.Retryable {
			t.Fatalf("LastError = %#v, want retryable 503 refresh_outcome_unknown", current.LastError)
		}
		if hasUnauthorizedAuthFailure(current) || current.RequiresSignIn || current.RejectedRefreshToken != "" || current.AllRefreshGrantsRejected() {
			t.Fatalf("receipt-write outcome must stay eligible for journal rechecks: unauthorized=%v requiresSignIn=%v rejected=%q", hasUnauthorizedAuthFailure(current), current.RequiresSignIn, current.RejectedRefreshToken)
		}
		if current.NextRefreshAfter.IsZero() || !current.NextRefreshAfter.After(now) {
			t.Fatalf("NextRefreshAfter = %v, want future recheck after %v", current.NextRefreshAfter, now)
		}

		manager.refreshAuth(ctx, auth.ID)
		if executor.RefreshCalls() != 2 {
			t.Fatalf("RefreshCalls after receipt-write = %d, want 2 so the journal is rechecked", executor.RefreshCalls())
		}

		newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		executor.mu.Lock()
		executor.refreshErr = nil
		executor.refreshTokens = map[string]string{auth.ID: "access-1"}
		executor.refreshMeta = map[string]any{"refresh_token": "refresh-1", "expired": newExpiry}
		executor.mu.Unlock()

		manager.refreshAuth(ctx, auth.ID)
		recovered, _ := manager.GetByID(auth.ID)
		if recovered == nil || recovered.Unavailable || recovered.Status != StatusActive || recovered.LastError != nil || recovered.RefreshError != nil {
			t.Fatalf("recovered credential = %+v, want active with cleared errors", recovered)
		}
	})

	t.Run("receipt-write joined with upstream rejection remains terminal", func(t *testing.T) {
		auth := &Auth{ID: "claude-receipt-write-rejected", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
			"access_token": "access-0", "refresh_token": "refresh-0", "expired": time.Now().Add(-time.Minute).Format(time.RFC3339),
		}}
		errJoined := errors.Join(
			errors.New("token refresh rejected: invalid_grant"),
			&codex.RefreshOutcomeUnknownError{Stage: "receipt-write", Cause: errors.New("write failed")},
		)
		ApplyCredentialRefreshFailure(auth, errJoined, time.Now(), RefreshFailureOptions{})
		if !auth.RequiresSignIn || auth.RejectedRefreshToken != "refresh-0" {
			t.Fatalf("joined rejection must remain terminal: requiresSignIn=%v rejected=%q", auth.RequiresSignIn, auth.RejectedRefreshToken)
		}
	})
}

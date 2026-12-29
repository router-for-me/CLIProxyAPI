package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

type mutatingManagerOwnedStore struct {
	blockingEnrichingAuthStore
}

func (s *mutatingManagerOwnedStore) Save(ctx context.Context, auth *Auth) (string, error) {
	path, err := s.blockingEnrichingAuthStore.Save(ctx, auth)
	// Simulate a misbehaving store attempting to overwrite manager-owned fields.
	auth.RequiresSignIn = true
	auth.RejectedRefreshToken = "store-forged-rt"
	auth.RejectedAccessToken = "store-forged-at"
	auth.RefreshError = &Error{Code: "store_forged", Message: "forged"}
	auth.CredentialVersion += 99
	auth.Generation += 99
	auth.InferenceVerified = true
	auth.RenewalVerified = true
	return path, err
}

func TestPersistMetadataEntry_PreservesConcurrentRefreshRevocation(t *testing.T) {
	ctx := context.Background()
	store := &blockingEnrichingAuthStore{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	manager := NewManager(store, nil, nil)
	exec := &issue8696RefreshExecutor{id: "antigravity"}
	manager.RegisterExecutor(exec)

	now := time.Now().UTC().Truncate(time.Second)
	initialRenewalAt := now.Add(-10 * time.Minute)
	base, err := manager.Register(WithSkipPersist(ctx), &Auth{
		ID:                    "ag-issue-8749",
		Provider:              "antigravity",
		Status:                StatusActive,
		RenewalVerified:       true,
		LastRenewalVerifiedAt: initialRenewalAt,
		Metadata: map[string]any{
			"access_token":  "at-live",
			"refresh_token": "rt-live",
			"expired":       now.Add(30 * time.Minute).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	type persistResult struct {
		persisted bool
		preempted bool
	}
	done := make(chan persistResult, 1)
	go func() {
		persisted, preempted := manager.PersistMetadataEntry(
			ctx,
			base.ID,
			base.RegistrationEpoch,
			"antigravity_capability_hints",
			map[string]any{"version": 1},
			nil,
		)
		done <- persistResult{persisted: persisted, preempted: preempted}
	}()

	<-store.entered

	revokeAt := now.Add(time.Second)
	revokeErr := antigravityOAuthRefreshStatusErr{
		code:                 http.StatusUnauthorized,
		msg:                  "invalid_grant: Token has been expired or revoked",
		cause:                antigravity.TerminalOAuthGrantError("invalid_grant"),
		terminalUnauthorized: true,
		credentialScoped:     true,
	}
	_ = manager.recordRefreshFailure(ctx, base.ID, base.Clone(), "at-live", 0, false, revokeAt, revokeErr)

	duringIO, ok := manager.GetByID(base.ID)
	if !ok || !duringIO.RequiresSignIn || duringIO.RejectedRefreshToken != "rt-live" || duringIO.RejectedAccessToken != "at-live" {
		t.Fatalf("expected concurrent revocation to be recorded during I/O, got %+v", duringIO)
	}

	close(store.release)
	res := <-done
	if !res.persisted || res.preempted {
		t.Fatalf("PersistMetadataEntry = (%v, %v), want (true, false)", res.persisted, res.preempted)
	}

	got, ok := manager.GetByID(base.ID)
	if !ok {
		t.Fatal("missing auth after PersistMetadataEntry")
	}
	if got.Metadata["antigravity_capability_hints"] == nil {
		t.Fatalf("expected metadata entry to be persisted, got metadata=%v", got.Metadata)
	}
	if !got.RequiresSignIn {
		t.Fatalf("RequiresSignIn was rolled back to false after PersistMetadataEntry")
	}
	if got.RejectedRefreshToken != "rt-live" {
		t.Fatalf("RejectedRefreshToken = %q, want %q", got.RejectedRefreshToken, "rt-live")
	}
	if got.RejectedAccessToken != "at-live" {
		t.Fatalf("RejectedAccessToken = %q, want %q", got.RejectedAccessToken, "at-live")
	}
	if got.RefreshError == nil {
		t.Fatalf("RefreshError was rolled back to nil")
	}
	if !got.RenewalEventAt.Equal(revokeAt) {
		t.Fatalf("RenewalEventAt = %v, want %v", got.RenewalEventAt, revokeAt)
	}
	if got.RenewalVerified {
		t.Fatalf("RenewalVerified was rolled back to true")
	}
	if !got.LastRenewalVerifiedAt.IsZero() {
		t.Fatalf("LastRenewalVerifiedAt = %v, want zero", got.LastRenewalVerifiedAt)
	}
	if got.Generation <= base.Generation {
		t.Fatalf("Generation = %d, want > %d", got.Generation, base.Generation)
	}

	// Verify a subsequent refresh attempt honors the rejected refresh token and does not hit upstream again.
	if _, errRefresh := manager.refreshAuthForRequestAtVersion(ctx, base.ID, "", base.RegistrationEpoch, 0); errRefresh == nil {
		t.Fatal("expected refresh on revoked credential to fail")
	}
	if calls := exec.refreshCalls.Load(); calls != 0 {
		t.Fatalf("upstream Refresh called %d times after concurrent revocation, want 0", calls)
	}
}

func TestPersistMetadataEntry_PreservesAllSkippedManagerOwnedFields(t *testing.T) {
	ctx := context.Background()
	store := &blockingEnrichingAuthStore{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	manager := NewManager(store, nil, nil)

	base, err := manager.Register(WithSkipPersist(ctx), &Auth{
		ID:       "codex-issue-8749",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"access_token":  "at-1",
			"refresh_token": "rt-1",
		},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	done := make(chan bool, 1)
	go func() {
		persisted, _ := manager.PersistMetadataEntry(
			ctx,
			base.ID,
			base.RegistrationEpoch,
			"custom_hint",
			"hint-val",
			nil,
		)
		done <- persisted
	}()

	<-store.entered

	eventAt := time.Now().UTC().Truncate(time.Second)
	adoptedAt := eventAt.Add(-time.Hour)
	inferAt := eventAt.Add(-5 * time.Minute)
	renewAt := eventAt.Add(-2 * time.Minute)

	manager.mu.Lock()
	live := manager.auths[base.ID]
	live.CredentialVersion = base.CredentialVersion + 2
	live.Generation = base.Generation + 3
	live.RejectedAccessToken = "at-1"
	live.RejectedSIWCAccessToken = "siwc-at-1"
	live.RejectedRefreshToken = "rt-1"
	live.RejectedSIWCRefreshToken = "siwc-rt-1"
	live.RenewalWarnedRefreshToken = "rt-1|siwc-rt-1"
	live.RequiresSignIn = true
	live.RefreshError = &Error{Code: "invalid_grant", Message: "revoked", HTTPStatus: http.StatusUnauthorized}
	live.RenewalEventAt = eventAt
	live.AdoptedAt = adoptedAt
	live.InferenceVerified = true
	live.LastInferenceVerifiedAt = inferAt
	live.RenewalVerified = true
	live.LastRenewalVerifiedAt = renewAt
	manager.mu.Unlock()

	close(store.release)
	if !<-done {
		t.Fatal("expected PersistMetadataEntry to persist")
	}

	got, ok := manager.GetByID(base.ID)
	if !ok {
		t.Fatal("missing auth after PersistMetadataEntry")
	}
	if got.Metadata["custom_hint"] != "hint-val" {
		t.Fatalf("Metadata[custom_hint] = %v, want hint-val", got.Metadata["custom_hint"])
	}
	if got.CredentialVersion != base.CredentialVersion+2 {
		t.Fatalf("CredentialVersion = %d, want %d", got.CredentialVersion, base.CredentialVersion+2)
	}
	if got.Generation != base.Generation+3 {
		t.Fatalf("Generation = %d, want %d", got.Generation, base.Generation+3)
	}
	if got.RejectedAccessToken != "at-1" || got.RejectedSIWCAccessToken != "siwc-at-1" {
		t.Fatalf("rejected access tokens = (%q, %q), want (at-1, siwc-at-1)", got.RejectedAccessToken, got.RejectedSIWCAccessToken)
	}
	if got.RejectedRefreshToken != "rt-1" || got.RejectedSIWCRefreshToken != "siwc-rt-1" || got.RenewalWarnedRefreshToken != "rt-1|siwc-rt-1" {
		t.Fatalf("rejected refresh tokens = (%q, %q, %q)", got.RejectedRefreshToken, got.RejectedSIWCRefreshToken, got.RenewalWarnedRefreshToken)
	}
	if !got.RequiresSignIn {
		t.Fatal("RequiresSignIn = false, want true")
	}
	if got.RefreshError == nil || got.RefreshError.Code != "invalid_grant" {
		t.Fatalf("RefreshError = %+v, want invalid_grant", got.RefreshError)
	}
	if !got.RenewalEventAt.Equal(eventAt) || !got.AdoptedAt.Equal(adoptedAt) {
		t.Fatalf("timestamps = (RenewalEventAt=%v, AdoptedAt=%v), want (%v, %v)", got.RenewalEventAt, got.AdoptedAt, eventAt, adoptedAt)
	}
	if !got.InferenceVerified || !got.LastInferenceVerifiedAt.Equal(inferAt) {
		t.Fatalf("inference verified = (%v, %v), want (true, %v)", got.InferenceVerified, got.LastInferenceVerifiedAt, inferAt)
	}
	if !got.RenewalVerified || !got.LastRenewalVerifiedAt.Equal(renewAt) {
		t.Fatalf("renewal verified = (%v, %v), want (true, %v)", got.RenewalVerified, got.LastRenewalVerifiedAt, renewAt)
	}
}

func TestPersistMetadataEntry_StoreSaveCannotMutateManagerOwnedFields(t *testing.T) {
	ctx := context.Background()
	store := &mutatingManagerOwnedStore{
		blockingEnrichingAuthStore: blockingEnrichingAuthStore{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		},
	}
	close(store.release)
	manager := NewManager(store, nil, nil)

	base, err := manager.Register(WithSkipPersist(ctx), &Auth{
		ID:       "store-guard-8749",
		Provider: "antigravity",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "at-1"},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	persisted, preempted := manager.PersistMetadataEntry(ctx, base.ID, base.RegistrationEpoch, "hint", "ok", nil)
	if !persisted || preempted {
		t.Fatalf("PersistMetadataEntry = (%v, %v), want (true, false)", persisted, preempted)
	}

	got, ok := manager.GetByID(base.ID)
	if !ok {
		t.Fatal("missing auth")
	}
	if got.Metadata["hint"] != "ok" {
		t.Fatalf("Metadata[hint] = %v, want ok", got.Metadata["hint"])
	}
	if got.RequiresSignIn || got.RejectedRefreshToken != "" || got.RejectedAccessToken != "" || got.RefreshError != nil {
		t.Fatalf("Store.Save mutated manager-owned revocation state: %+v", got)
	}
	if got.CredentialVersion != base.CredentialVersion || got.Generation != base.Generation {
		t.Fatalf("Store.Save mutated versions: got (cv=%d, gen=%d), want (cv=%d, gen=%d)", got.CredentialVersion, got.Generation, base.CredentialVersion, base.Generation)
	}
	if got.InferenceVerified || got.RenewalVerified {
		t.Fatalf("Store.Save mutated verification flags: inference=%v renewal=%v", got.InferenceVerified, got.RenewalVerified)
	}
}

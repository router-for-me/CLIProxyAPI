package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// expectationStore records the tokens each Save was told the store must still hold, as "refresh|access", and lists a fixed set of auths.
type expectationStore struct {
	mu           sync.Mutex
	list         []*Auth
	expectations []string
	saveErr      error
}

func (s *expectationStore) List(context.Context) ([]*Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	listed := make([]*Auth, 0, len(s.list))
	for _, auth := range s.list {
		listed = append(listed, auth.Clone())
	}
	return listed, nil
}

func (s *expectationStore) Save(ctx context.Context, _ *Auth) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	expected, ok := PersistExpectedTokens(ctx)
	if !ok {
		s.expectations = append(s.expectations, "<unconditional>")
	} else {
		s.expectations = append(s.expectations, expected.RefreshToken+"|"+expected.AccessToken)
	}
	return "", s.saveErr
}

func (s *expectationStore) Delete(context.Context, string) error { return nil }

func (s *expectationStore) last(t *testing.T) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.expectations) == 0 {
		t.Fatal("no save reached the store")
	}
	return s.expectations[len(s.expectations)-1]
}

func expectationTestAuth(id, provider, refreshToken string) *Auth {
	return &Auth{ID: id, FileName: id, Provider: provider, Status: StatusActive, Metadata: map[string]any{
		"type": provider, "access_token": "access-0", "refresh_token": refreshToken, "expired": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}}
}

func loadedExpectationManager(t *testing.T, auths ...*Auth) (*Manager, *expectationStore) {
	t.Helper()
	store := &expectationStore{list: auths}
	manager := NewManager(store, nil, nil)
	if errLoad := manager.Load(context.Background()); errLoad != nil {
		t.Fatal(errLoad)
	}
	return manager, store
}

func TestPersistExpectsBaselineRefreshTokenForUnrotatedClaudeWrite(t *testing.T) {
	auth := expectationTestAuth("claude-loaded.json", "claude", "refresh-0")
	manager, store := loadedExpectationManager(t, auth)
	manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: "claude", Model: "test-model", Success: true})
	if got := store.last(t); got != "refresh-0|access-0" {
		t.Fatalf("expectation for an unrotated write = %q, want refresh-0|access-0", got)
	}
}

func TestPersistWritesRotatedClaudeTokenUnconditionally(t *testing.T) {
	ctx := context.Background()
	auth := expectationTestAuth("claude-rotated.json", "claude", "refresh-0")
	manager, store := loadedExpectationManager(t, auth)
	rotated, _ := manager.GetByID(auth.ID)
	rotated.Metadata["refresh_token"] = "refresh-1"
	if _, errUpdate := manager.Update(ctx, rotated); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if got := store.last(t); got != "<unconditional>" {
		t.Fatalf("expectation for a rotated write = %q, want unconditional", got)
	}
	if saved, _ := manager.PersistMetadataEntry(ctx, auth.ID, 0, "email", "user@example.com", nil); !saved {
		t.Fatal("metadata entry was not persisted")
	}
	if got := store.last(t); got != "refresh-1|access-0" {
		t.Fatalf("expectation after the rotation was saved = %q, want refresh-1|access-0; all=%q", got, store.expectations)
	}
}

func TestPersistStaleCredentialWriteIsSkippedNotError(t *testing.T) {
	auth := expectationTestAuth("claude-stale.json", "claude", "refresh-0")
	manager, store := loadedExpectationManager(t, auth)
	store.saveErr = ErrStaleCredentialWrite
	changed, _ := manager.GetByID(auth.ID)
	changed.Metadata["account_uuid"] = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if _, errUpdate := manager.Update(context.Background(), changed); errUpdate != nil {
		t.Fatalf("a stale write skipped by the store surfaced as an error: %v", errUpdate)
	}
	manager.MarkResult(context.Background(), Result{AuthID: auth.ID, Provider: "claude", Model: "test-model", Success: true})
	if got := store.last(t); got != "refresh-0|access-0" {
		t.Fatalf("a skipped write advanced the baseline: expectation=%q, want refresh-0|access-0", got)
	}
}

func TestPersistExpectationExcludesCodexNewAndCreationIntentWrites(t *testing.T) {
	ctx := context.Background()
	codexAuth := expectationTestAuth("codex-loaded.json", "codex", "refresh-0")
	manager, store := loadedExpectationManager(t, codexAuth)
	manager.MarkResult(ctx, Result{AuthID: codexAuth.ID, Provider: "codex", Model: "test-model", Success: true})
	if got := store.last(t); got != "<unconditional>" {
		t.Fatalf("Codex write expectation = %q, want unconditional", got)
	}

	fresh := expectationTestAuth("claude-new.json", "claude", "refresh-0")
	if _, errRegister := manager.Register(ctx, fresh); errRegister != nil {
		t.Fatal(errRegister)
	}
	if got := store.last(t); got != "<unconditional>" {
		t.Fatalf("first write of a new credential expectation = %q, want unconditional", got)
	}
	current, _ := manager.GetByID(fresh.ID)
	if _, errUpdate := manager.Update(WithAuthCreationIntent(ctx), current); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if got := store.last(t); got != "<unconditional>" {
		t.Fatalf("creation-intent write expectation = %q, want unconditional", got)
	}
}

func TestPersistBaselineForgottenOnRemove(t *testing.T) {
	ctx := context.Background()
	auth := expectationTestAuth("claude-removed.json", "claude", "refresh-0")
	manager, store := loadedExpectationManager(t, auth)
	manager.Remove(ctx, auth.ID)
	if _, errRegister := manager.Register(ctx, expectationTestAuth("claude-removed.json", "claude", "refresh-0")); errRegister != nil {
		t.Fatal(errRegister)
	}
	if got := store.last(t); got != "<unconditional>" {
		t.Fatalf("re-registration after removal expectation = %q, want unconditional", got)
	}
}

// A refresh response without refresh_token keeps the refresh token and changes only the access token.
func TestPersistWritesAccessTokenOnlyRefreshUnconditionally(t *testing.T) {
	ctx := context.Background()
	auth := expectationTestAuth("claude-access-only.json", "claude", "refresh-0")
	manager, store := loadedExpectationManager(t, auth)
	refreshed, _ := manager.GetByID(auth.ID)
	refreshed.Metadata["access_token"] = "access-1"
	if _, errUpdate := manager.Update(ctx, refreshed); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if got := store.last(t); got != "<unconditional>" {
		t.Fatalf("expectation for an access-token-only refresh = %q, want unconditional", got)
	}
	if saved, _ := manager.PersistMetadataEntry(ctx, auth.ID, 0, "email", "user@example.com", nil); !saved {
		t.Fatal("metadata entry was not persisted")
	}
	if got := store.last(t); got != "refresh-0|access-1" {
		t.Fatalf("expectation after the access-token-only refresh was saved = %q, want refresh-0|access-1; all=%q", got, store.expectations)
	}
}

func TestIsStaleRefreshWriteComparesRefreshAndAccessTokens(t *testing.T) {
	expecting := WithPersistExpectation(context.Background(), CredentialTokens{RefreshToken: "refresh-0", AccessToken: "access-0"})
	cases := map[string]struct {
		stored string
		stale  bool
	}{
		"absent":                {stored: "", stale: false},
		"same tokens":           {stored: `{"refresh_token":"refresh-0","access_token":"access-0"}`, stale: false},
		"refresh token rotated": {stored: `{"refresh_token":"refresh-1","access_token":"access-1"}`, stale: true},
		"access token only":     {stored: `{"refresh_token":"refresh-0","access_token":"access-1"}`, stale: true},
	}
	for name, tc := range cases {
		if got := IsStaleRefreshWrite(expecting, []byte(tc.stored)); got != tc.stale {
			t.Errorf("%s: IsStaleRefreshWrite = %v, want %v", name, got, tc.stale)
		}
	}
}

func TestPersistExpectsLegacyClaudeTokenKeys(t *testing.T) {
	ctx := context.Background()
	auth := &Auth{ID: "claude-legacy.json", FileName: "claude-legacy.json", Provider: "claude", Status: StatusActive, Metadata: map[string]any{
		"type": "claude", "accessToken": "access-0", "refreshToken": "refresh-0", "expired": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}}
	manager, store := loadedExpectationManager(t, auth)
	if saved, _ := manager.PersistMetadataEntry(ctx, auth.ID, 0, "email", "user@example.com", nil); !saved {
		t.Fatal("metadata entry was not persisted")
	}
	if got := store.last(t); got != "refresh-0|access-0" {
		t.Fatalf("expectation for a legacy-keyed credential = %q, want refresh-0|access-0", got)
	}
}

func TestIsStaleRefreshWriteResolvesLegacyClaudeTokenKeys(t *testing.T) {
	expecting := WithPersistExpectation(context.Background(), CredentialTokens{RefreshToken: "refresh-0", AccessToken: "access-0"})
	cases := map[string]struct {
		stored string
		stale  bool
	}{
		"legacy keys, same tokens": {stored: `{"refreshToken":"refresh-0","accessToken":"access-0"}`, stale: false},
		"legacy keys, rotated":     {stored: `{"refreshToken":"refresh-1","accessToken":"access-1"}`, stale: true},
		// A refresh writes the snake_case keys and leaves the legacy ones behind, so the snake_case value wins.
		"rotated past legacy keys": {stored: `{"refresh_token":"refresh-1","access_token":"access-1","refreshToken":"refresh-0","accessToken":"access-0"}`, stale: true},
	}
	for name, tc := range cases {
		if got := IsStaleRefreshWrite(expecting, []byte(tc.stored)); got != tc.stale {
			t.Errorf("%s: IsStaleRefreshWrite = %v, want %v", name, got, tc.stale)
		}
	}
}

// A store joins ErrStaleCredentialWrite with the failure to restore its local mirror; only a bare skip is not an error.
func TestPersistStaleCredentialWriteWithRestoreFailureIsError(t *testing.T) {
	errRestore := errors.New("restore auth mirror failed")
	cases := map[string]struct {
		saveErr error
		wantErr bool
	}{
		"bare sentinel":           {saveErr: ErrStaleCredentialWrite},
		"wrapped sentinel":        {saveErr: fmt.Errorf("store: %w", ErrStaleCredentialWrite)},
		"sentinel joined alone":   {saveErr: errors.Join(ErrStaleCredentialWrite, nil)},
		"joined restore failure":  {saveErr: errors.Join(ErrStaleCredentialWrite, errRestore), wantErr: true},
		"wrapped restore failure": {saveErr: fmt.Errorf("store: %w", errors.Join(ErrStaleCredentialWrite, errRestore)), wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			auth := expectationTestAuth("claude-restore.json", "claude", "refresh-0")
			manager, store := loadedExpectationManager(t, auth)
			store.saveErr = tc.saveErr
			current, _ := manager.GetByID(auth.ID)
			errPersist := manager.persist(context.Background(), current)
			if tc.wantErr && !errors.Is(errPersist, errRestore) {
				t.Fatalf("persist error = %v, want the restore failure", errPersist)
			}
			if !tc.wantErr && errPersist != nil {
				t.Fatalf("a skipped stale write surfaced as an error: %v", errPersist)
			}
		})
	}
}

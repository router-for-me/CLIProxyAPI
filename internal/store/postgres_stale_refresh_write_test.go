package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const staleWriteAuthID = "claude-stale.json"

func newStaleWritePostgresStore(t *testing.T) (*PostgresStore, context.Context) {
	t.Helper()
	db := startIntegrationPostgres(t)
	ctx := context.Background()
	spool := t.TempDir()
	store := &PostgresStore{
		db:         db,
		cfg:        PostgresStoreConfig{ConfigTable: defaultConfigTable, AuthTable: defaultAuthTable, CooldownTable: defaultCooldownTable},
		spoolRoot:  spool,
		configPath: filepath.Join(spool, "config", "config.yaml"),
		authDir:    filepath.Join(spool, "auths"),
	}
	store.cooldownStore = &postgresCooldownStateStore{store: store}
	if errSchema := store.EnsureSchema(ctx); errSchema != nil {
		t.Fatal(errSchema)
	}
	return store, ctx
}

func staleWriteClaudeAuth(refreshToken string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: staleWriteAuthID, FileName: staleWriteAuthID, Provider: "claude", Metadata: map[string]any{
		"type": "claude", "email": "user@example.com", "access_token": "access", "refresh_token": refreshToken,
	}}
}

// expectStoredTokens makes a save conditional on the store still holding refreshToken
// with the access token staleWriteClaudeAuth writes.
func expectStoredTokens(ctx context.Context, refreshToken string) context.Context {
	return cliproxyauth.WithPersistExpectation(ctx, cliproxyauth.CredentialTokens{RefreshToken: refreshToken, AccessToken: "access"})
}

func storedPostgresDocument(t *testing.T, ctx context.Context, store *PostgresStore) ojson.Result {
	t.Helper()
	var content string
	if errQuery := store.db.QueryRowContext(ctx, "SELECT content FROM "+store.fullTableName(store.cfg.AuthTable)+" WHERE id = $1", staleWriteAuthID).Scan(&content); errQuery != nil {
		t.Fatal(errQuery)
	}
	return ojson.Parse(content)
}

func TestPostgresSkipsStaleRefreshWrite(t *testing.T) {
	store, ctx := newStaleWritePostgresStore(t)
	if _, errSave := store.Save(ctx, staleWriteClaudeAuth("refresh-1")); errSave != nil {
		t.Fatal(errSave)
	}
	expecting := expectStoredTokens(ctx, "refresh-0")
	if _, errSave := store.Save(expecting, staleWriteClaudeAuth("refresh-0")); !errors.Is(errSave, cliproxyauth.ErrStaleCredentialWrite) {
		t.Fatalf("stale write: error=%v, want ErrStaleCredentialWrite", errSave)
	}
	if got := storedPostgresDocument(t, ctx, store).Get("refresh_token").String(); got != "refresh-1" {
		t.Fatalf("stale write replaced the stored refresh_token with %q", got)
	}
	mirror, errRead := os.ReadFile(filepath.Join(store.authDir, staleWriteAuthID))
	if errRead != nil {
		t.Fatal(errRead)
	}
	if got := ojson.ParseBytes(mirror).Get("refresh_token").String(); got != "refresh-1" {
		t.Fatalf("local mirror after a skipped write holds %q, want the stored refresh-1", got)
	}
}

func TestPostgresAppliesExpectedAbsentAndRotatedWrites(t *testing.T) {
	store, ctx := newStaleWritePostgresStore(t)
	// No row yet: an expectation never blocks creating the record.
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), staleWriteClaudeAuth("refresh-0")); errSave != nil {
		t.Fatalf("write expecting a token when no row exists: %v", errSave)
	}
	changed := staleWriteClaudeAuth("refresh-0")
	changed.Metadata["account_uuid"] = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), changed); errSave != nil {
		t.Fatalf("write expecting the stored token: %v", errSave)
	}
	if storedPostgresDocument(t, ctx, store).Get("account_uuid").String() == "" {
		t.Fatal("a write expecting the stored refresh token was not applied")
	}
	if _, errSave := store.Save(ctx, staleWriteClaudeAuth("refresh-1")); errSave != nil {
		t.Fatalf("rotated write: %v", errSave)
	}
	if got := storedPostgresDocument(t, ctx, store).Get("refresh_token").String(); got != "refresh-1" {
		t.Fatalf("rotated write stored %q, want refresh-1", got)
	}
}

// Another instance refreshed without a new refresh token, so only the stored access token differs.
func TestPostgresSkipsStaleAccessTokenWrite(t *testing.T) {
	store, ctx := newStaleWritePostgresStore(t)
	refreshed := staleWriteClaudeAuth("refresh-0")
	refreshed.Metadata["access_token"] = "access-1"
	if _, errSave := store.Save(ctx, refreshed); errSave != nil {
		t.Fatal(errSave)
	}
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), staleWriteClaudeAuth("refresh-0")); !errors.Is(errSave, cliproxyauth.ErrStaleCredentialWrite) {
		t.Fatalf("stale write: error=%v, want ErrStaleCredentialWrite", errSave)
	}
	if got := storedPostgresDocument(t, ctx, store).Get("access_token").String(); got != "access-1" {
		t.Fatalf("stale write replaced the stored access_token with %q", got)
	}
}

func TestPostgresResolvesLegacyClaudeTokenKeys(t *testing.T) {
	store, ctx := newStaleWritePostgresStore(t)
	legacy := staleWriteClaudeAuth("")
	delete(legacy.Metadata, "refresh_token")
	delete(legacy.Metadata, "access_token")
	legacy.Metadata["refreshToken"] = "refresh-0"
	legacy.Metadata["accessToken"] = "access"
	if _, errSave := store.Save(ctx, legacy); errSave != nil {
		t.Fatal(errSave)
	}
	legacy.Metadata["account_uuid"] = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), legacy); errSave != nil {
		t.Fatalf("write expecting the stored legacy-keyed tokens: %v", errSave)
	}
	// A refresh writes the snake_case keys and leaves the legacy ones behind.
	rotated := staleWriteClaudeAuth("refresh-1")
	rotated.Metadata["refreshToken"] = "refresh-0"
	rotated.Metadata["accessToken"] = "access"
	rotated.Metadata["access_token"] = "access-1"
	if _, errSave := store.Save(ctx, rotated); errSave != nil {
		t.Fatal(errSave)
	}
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), legacy); !errors.Is(errSave, cliproxyauth.ErrStaleCredentialWrite) {
		t.Fatalf("stale legacy-keyed write: error=%v, want ErrStaleCredentialWrite", errSave)
	}
	if got := storedPostgresDocument(t, ctx, store).Get("refresh_token").String(); got != "refresh-1" {
		t.Fatalf("stale write replaced the stored refresh_token with %q", got)
	}
}

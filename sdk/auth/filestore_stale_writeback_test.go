package auth_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const staleTestAuthID = "claude-user.json"

func writeClaudeCredentialFile(t *testing.T, path, refreshToken string) {
	t.Helper()
	content := `{"type":"claude","email":"user@example.com","access_token":"access-0","refresh_token":"` + refreshToken + `","expired":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
}

func storedFileRefreshToken(t *testing.T, path string) string {
	t.Helper()
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	return ojson.ParseBytes(raw).Get("refresh_token").String()
}

func claudeFileAuth(refreshToken string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: staleTestAuthID, FileName: staleTestAuthID, Provider: "claude", Metadata: map[string]any{
		"type": "claude", "email": "user@example.com", "access_token": "access-0", "refresh_token": refreshToken,
	}}
}

func TestFileStoreSkipsStaleRefreshWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, staleTestAuthID)
	writeClaudeCredentialFile(t, path, "refresh-1")
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	ctx := cliproxyauth.WithPersistExpectation(context.Background(), cliproxyauth.CredentialTokens{RefreshToken: "refresh-0", AccessToken: "access-0"})
	if _, errSave := store.Save(ctx, claudeFileAuth("refresh-0")); !errors.Is(errSave, cliproxyauth.ErrStaleCredentialWrite) {
		t.Fatalf("stale write: error=%v, want ErrStaleCredentialWrite", errSave)
	}
	if got := storedFileRefreshToken(t, path); got != "refresh-1" {
		t.Fatalf("stale write replaced the stored refresh_token with %q", got)
	}
}

func TestFileStoreAppliesExpectedAndRotatedWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, staleTestAuthID)
	writeClaudeCredentialFile(t, path, "refresh-0")
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)

	expected := cliproxyauth.WithPersistExpectation(context.Background(), cliproxyauth.CredentialTokens{RefreshToken: "refresh-0", AccessToken: "access-0"})
	changed := claudeFileAuth("refresh-0")
	changed.Metadata["account_uuid"] = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if _, errSave := store.Save(expected, changed); errSave != nil {
		t.Fatalf("write expecting the stored token: %v", errSave)
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if ojson.ParseBytes(raw).Get("account_uuid").String() == "" {
		t.Fatal("a write expecting the stored refresh token was not applied")
	}

	if _, errSave := store.Save(context.Background(), claudeFileAuth("refresh-1")); errSave != nil {
		t.Fatalf("rotated write: %v", errSave)
	}
	if got := storedFileRefreshToken(t, path); got != "refresh-1" {
		t.Fatalf("rotated write stored %q, want refresh-1", got)
	}
}

func TestDelayedSecondInstanceDoesNotOverwriteRotatedToken(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, staleTestAuthID)
	writeClaudeCredentialFile(t, path, "refresh-0")

	newInstance := func() *cliproxyauth.Manager {
		store := sdkauth.NewFileTokenStore()
		store.SetBaseDir(dir)
		manager := cliproxyauth.NewManager(store, nil, nil)
		if errLoad := manager.Load(ctx); errLoad != nil {
			t.Fatal(errLoad)
		}
		if _, ok := manager.GetByID(staleTestAuthID); !ok {
			t.Fatalf("instance did not load %s", staleTestAuthID)
		}
		return manager
	}
	instanceA := newInstance()
	instanceB := newInstance()

	// A rotates the credential while B keeps the tokens it loaded.
	rotated, _ := instanceA.GetByID(staleTestAuthID)
	rotated.Metadata["access_token"] = "access-1"
	rotated.Metadata["refresh_token"] = "refresh-1"
	if _, errUpdate := instanceA.Update(ctx, rotated); errUpdate != nil {
		t.Fatal(errUpdate)
	}

	instanceB.MarkResult(ctx, cliproxyauth.Result{AuthID: staleTestAuthID, Provider: "claude", Model: "claude-sonnet-4-5", Success: true})
	if got := storedFileRefreshToken(t, path); got != "refresh-1" {
		t.Fatalf("MarkResult on delayed instance B wrote %q back over refresh-1", got)
	}

	instanceB.PersistMetadataEntry(ctx, staleTestAuthID, 0, "organization_name", "Org", nil)
	if got := storedFileRefreshToken(t, path); got != "refresh-1" {
		t.Fatalf("PersistMetadataEntry on delayed instance B wrote %q back over refresh-1", got)
	}

	// PrepareRequestAuth fills in the account identity and the manager persists it.
	base, _ := instanceB.GetByID(staleTestAuthID)
	prepared := base.Clone()
	prepared.Metadata["account_uuid"] = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if _, errPrepared := instanceB.UpdatePreparedAuth(ctx, base, prepared); errPrepared != nil {
		t.Fatalf("UpdatePreparedAuth on delayed instance B: %v", errPrepared)
	}
	if got := storedFileRefreshToken(t, path); got != "refresh-1" {
		t.Fatalf("UpdatePreparedAuth on delayed instance B wrote %q back over refresh-1", got)
	}

	// Once B adopts a newer rotation, its write goes through.
	adopted, _ := instanceB.GetByID(staleTestAuthID)
	adopted.Metadata["access_token"] = "access-2"
	adopted.Metadata["refresh_token"] = "refresh-2"
	if _, errUpdate := instanceB.Update(ctx, adopted); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if got := storedFileRefreshToken(t, path); got != "refresh-2" {
		t.Fatalf("B's adopted rotation stored %q, want refresh-2", got)
	}
}

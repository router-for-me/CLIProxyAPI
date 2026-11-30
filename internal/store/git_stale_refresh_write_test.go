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

func newStaleWriteGitStores(t *testing.T) (*GitTokenStore, *GitTokenStore) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "owner@local")
	if errMkdir := os.Mkdir(root, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	remote := setupGitRemoteRepository(t, root, "main", testBranchSpec{name: "main", contents: "initial\n"})
	var stores []*GitTokenStore
	for _, name := range []string{"first", "second"} {
		store := NewGitTokenStore(remote, "", "", "main")
		store.SetBaseDir(filepath.Join(root, name, "auths"))
		if errEnsure := store.EnsureRepository(); errEnsure != nil {
			t.Fatal(errEnsure)
		}
		stores = append(stores, store)
	}
	return stores[0], stores[1]
}

func gitStoredRefreshToken(t *testing.T, store *GitTokenStore) string {
	t.Helper()
	raw, errRead := os.ReadFile(filepath.Join(store.AuthDir(), staleWriteAuthID))
	if errRead != nil {
		t.Fatal(errRead)
	}
	return ojson.ParseBytes(raw).Get("refresh_token").String()
}

func TestGitSkipsStaleRefreshWrite(t *testing.T) {
	ctx := context.Background()
	first, second := newStaleWriteGitStores(t)
	if _, errSave := first.Save(ctx, staleWriteClaudeAuth("refresh-1")); errSave != nil {
		t.Fatal(errSave)
	}
	expecting := cliproxyauth.WithPersistExpectation(ctx, "refresh-0")
	if _, errSave := second.Save(expecting, staleWriteClaudeAuth("refresh-0")); !errors.Is(errSave, cliproxyauth.ErrStaleCredentialWrite) {
		t.Fatalf("stale write: error=%v, want ErrStaleCredentialWrite", errSave)
	}
	// The first mirror pulls whatever the remote now holds before its next write.
	if _, errSave := first.Save(cliproxyauth.WithPersistExpectation(ctx, "refresh-1"), staleWriteClaudeAuth("refresh-1")); errSave != nil {
		t.Fatalf("write expecting the stored token: %v", errSave)
	}
	if got := gitStoredRefreshToken(t, first); got != "refresh-1" {
		t.Fatalf("remote refresh_token = %q, want refresh-1", got)
	}
}

func TestGitAppliesRotatedWrite(t *testing.T) {
	ctx := context.Background()
	first, second := newStaleWriteGitStores(t)
	if _, errSave := first.Save(ctx, staleWriteClaudeAuth("refresh-1")); errSave != nil {
		t.Fatal(errSave)
	}
	if _, errSave := second.Save(ctx, staleWriteClaudeAuth("refresh-2")); errSave != nil {
		t.Fatalf("rotated write: %v", errSave)
	}
	if _, errSave := first.Save(cliproxyauth.WithPersistExpectation(ctx, "refresh-2"), staleWriteClaudeAuth("refresh-2")); errSave != nil {
		t.Fatalf("write expecting the rotated token: %v", errSave)
	}
	if got := gitStoredRefreshToken(t, first); got != "refresh-2" {
		t.Fatalf("remote refresh_token = %q, want refresh-2", got)
	}
}

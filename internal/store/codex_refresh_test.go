package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v6"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexRefreshWaitsForRemoteCommit(t *testing.T) {
	for _, backend := range []string{"git", "object", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "work", "auths")
			var remoteErr error
			var store cliproxyauth.Store
			switch backend {
			case "git":
				remote := setupGitRemoteRepository(t, root, "master", testBranchSpec{name: "master", contents: "initial\n"})
				s := NewGitTokenStore(remote, "", "", "")
				s.SetBaseDir(dir)
				s.pushFn = func(ctx context.Context, repo *git.Repository, opts *git.PushOptions) error {
					if remoteErr != nil {
						return remoteErr
					}
					return repo.PushContext(ctx, opts)
				}
				store = s
			case "object":
				store = &ObjectTokenStore{authDir: dir, putObjectFn: func(context.Context, string, []byte, string) error { return remoteErr }}
			case "postgres":
				store = &PostgresStore{authDir: dir, persistAuthFn: func(context.Context, string, []byte) error { return remoteErr }}
			}
			base := &cliproxyauth.Auth{ID: "codex.json", Provider: "codex", Metadata: map[string]any{
				"type": "codex", "refresh_token": "A",
			}}
			if _, errSave := store.Save(t.Context(), base); errSave != nil {
				t.Fatal(errSave)
			}
			grant := base.Clone()
			grant.Metadata["refresh_token"] = "B"
			grant.CodexRefreshPatch = codex.NewCredentialRefreshPatch(base.Metadata, grant.Metadata, true, false)
			snapshot := grant.Clone()
			remoteErr = errors.New("remote commit failed")
			if _, errSave := store.Save(t.Context(), snapshot); !errors.Is(errSave, remoteErr) {
				t.Fatalf("expected remote failure, got %v", errSave)
			}
			if snapshot.CodexRefreshPatch != grant.CodexRefreshPatch || !grant.CodexRefreshPatch.Pending() {
				t.Fatal("local mirror acknowledged a failed remote commit")
			}
			remoteErr = nil
			if _, errSave := store.Save(t.Context(), snapshot); errSave != nil {
				t.Fatal(errSave)
			}
			if snapshot.CodexRefreshPatch != nil || grant.CodexRefreshPatch.Pending() || snapshot.Metadata["refresh_token"] != "B" {
				t.Fatal("successful retry did not acknowledge the rotation across clones")
			}
		})
	}
}

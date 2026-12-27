package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/go-git/go-git/v6"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func codexRemoteTestStore(t *testing.T, root, dir, backend string, commit func([]byte) error) cliproxyauth.Store {
	t.Helper()
	switch backend {
	case "git":
		remote := setupGitRemoteRepository(t, root, "master", testBranchSpec{name: "master", contents: "initial\n"})
		s := NewGitTokenStore(remote, "", "", "")
		s.SetBaseDir(dir)
		s.pushFn = func(ctx context.Context, repo *git.Repository, opts *git.PushOptions) error {
			if err := commit(nil); err != nil {
				return err
			}
			return repo.PushContext(ctx, opts)
		}
		return s
	case "object":
		return &ObjectTokenStore{authDir: dir, putObjectFn: func(_ context.Context, _ string, data []byte, _ string) error { return commit(data) }}
	case "postgres":
		return &PostgresStore{authDir: dir, persistAuthFn: func(_ context.Context, _ string, data []byte) error { return commit(data) }}
	}
	t.Fatalf("unknown test backend %q", backend)
	return nil
}

func TestCodexDaybreakRemoteSave(t *testing.T) {
	for _, backend := range []string{"git", "object", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx, root := t.Context(), t.TempDir()
			dir := filepath.Join(root, "work", "auths")
			var saved []byte
			var reject func() error
			store := codexRemoteTestStore(t, root, dir, backend, func(data []byte) error {
				if reject != nil {
					return reject()
				}
				saved = data
				return nil
			})
			a := &cliproxyauth.Auth{ID: "codex.json", Provider: "codex", Metadata: map[string]any{
				"type": "codex", "access_token": "original", "refresh_token": "initial",
			}}
			path, err := store.Save(ctx, a)
			if err != nil {
				t.Fatal(err)
			}
			for _, enabled := range []bool{true, false} {
				edit := cliproxyauth.WithDaybreakPreferenceEdit(ctx, a.Metadata)
				a.Metadata["daybreak_blue"] = enabled
				// A watcher can read the mirror while the remote write is in flight.
				original := string(readSeedTestFile(t, path))
				remoteErr := errors.New("remote rejected edit")
				reject = func() error {
					if string(readSeedTestFile(t, path)) != original {
						t.Error("uncommitted edit visible to the watcher")
					}
					return remoteErr
				}
				if _, err := store.Save(edit, a.Clone()); !errors.Is(err, remoteErr) {
					t.Fatalf("expected remote rejection, got %v", err)
				}
				if string(readSeedTestFile(t, path)) != original {
					t.Fatal("failed save changed the mirror")
				}
				reject = nil
				if _, err := store.Save(edit, a); err != nil {
					t.Fatal(err)
				}
				before := a.Clone()
				a.Metadata["access_token"] = "new"
				a.CodexRefreshPatch = codex.NewCredentialRefreshPatch(before.Metadata, a.Metadata, true, false)
				if _, err := store.Save(ctx, a); err != nil {
					t.Fatal(err)
				}
				local := readSeedTestFile(t, path)
				if g, ok := store.(*GitTokenStore); ok {
					assertRemoteFileContents(t, g.remote, "master", "auths/codex.json", string(local))
					saved = local
				}
				for _, data := range [][]byte{local, saved} {
					if blue := ojson.GetBytes(data, "daybreak_blue"); !blue.Exists() || blue.Bool() != enabled {
						t.Fatal("Codex refresh lost the saved Daybreak preference")
					}
				}
			}
		})
	}
}

func TestCodexRefreshWaitsForRemoteCommit(t *testing.T) {
	for _, backend := range []string{"git", "object", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "work", "auths")
			var remoteErr error
			store := codexRemoteTestStore(t, root, dir, backend, func([]byte) error { return remoteErr })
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

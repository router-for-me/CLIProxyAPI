package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage/memory"
)

// go-git's file transport rewrites loose refs in place, so a concurrent reader
// can see an empty ref file. Remote reads must wait for the remote file lock
// that refresh journal writes and pushes hold.
func TestGitStoreRemoteReadsWaitForRemoteFileLock(t *testing.T) {
	root := t.TempDir()
	remote := setupGitRemoteRepository(t, root, "main", testBranchSpec{name: "main", contents: "initial\n"})
	store := NewGitTokenStore(remote, "", "", "main")
	store.SetBaseDir(filepath.Join(root, "mirror", "auths"))
	if errEnsure := store.EnsureRepository(); errEnsure != nil {
		t.Fatal(errEnsure)
	}
	probeRepo, errInit := git.Init(memory.NewStorage(), nil)
	if errInit != nil {
		t.Fatal(errInit)
	}
	if _, errRemote := probeRepo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remote}}); errRemote != nil {
		t.Fatal(errRemote)
	}
	refPath := filepath.Join(remote, "refs", "heads", "main")
	original, errRead := os.ReadFile(refPath)
	if errRead != nil {
		t.Fatalf("read loose remote ref: %v", errRead)
	}

	reads := map[string]func() error{
		"EnsureRepository": store.EnsureRepository,
		"lockedRemoteRef": func() error {
			_, errRef := store.lockedRemoteRef(context.Background(), probeRepo, plumbing.NewBranchReferenceName("main"))
			return errRef
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			readDone := make(chan error, 1)
			finishedEarly := false
			errLock := store.withGitRemoteFileLock(func() error {
				// Simulate a writer between truncating and rewriting the ref.
				if errTruncate := os.WriteFile(refPath, nil, 0o644); errTruncate != nil {
					return errTruncate
				}
				go func() { readDone <- read() }()
				select {
				case errEarly := <-readDone:
					finishedEarly = true
					t.Errorf("remote read finished while the remote lock was held: %v", errEarly)
				case <-time.After(200 * time.Millisecond):
				}
				return os.WriteFile(refPath, original, 0o644)
			})
			if errLock != nil {
				t.Fatal(errLock)
			}
			if finishedEarly {
				return
			}
			if errRead := <-readDone; errRead != nil {
				t.Fatalf("remote read after lock release: %v", errRead)
			}
		})
	}
}

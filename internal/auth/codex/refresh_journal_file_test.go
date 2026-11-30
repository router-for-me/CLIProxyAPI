package codex

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func lockRefreshTestDirectory(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if errChmod := os.Chmod(dir, mode); errChmod != nil {
		t.Fatal(errChmod)
	}
	t.Cleanup(func() {
		if errChmod := os.Chmod(dir, 0o700); errChmod != nil {
			t.Error(errChmod)
		}
	})
	if handle, errOpen := os.Open(dir); errOpen == nil {
		if errClose := handle.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		t.Skip("test requires directory read permissions to be enforced")
	}
}

func TestFileRefreshClaimRequiresParentSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory fsync is unavailable on Windows")
	}
	for _, journalExists := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "auths")
		if errMkdir := os.Mkdir(dir, 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		if journalExists {
			if errMkdir := os.Mkdir(filepath.Join(dir, ".codex-refresh"), 0o700); errMkdir != nil {
				t.Fatal(errMkdir)
			}
		}
		lockRefreshTestDirectory(t, dir, 0o300)
		journal := &FileRefreshJournal{Dir: dir}
		claimed, errClaim := journal.RefreshClaim(context.Background(), strings.Repeat("e", 64))
		if claimed || errClaim == nil {
			t.Fatalf("claim allowed OAuth without synchronizing parent directory (journal existed: %v): claimed=%v, error=%v", journalExists, claimed, errClaim)
		}
	}
}

func TestFileRefreshClaimSyncsAuthDirectoryParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory fsync is unavailable on Windows")
	}
	// Another process may have created the auth directory without syncing its
	// parent, so every claim syncs that parent, including concurrent first claims.
	for _, authExists := range []bool{false, true} {
		parent := filepath.Join(t.TempDir(), "parent")
		if errMkdir := os.Mkdir(parent, 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		dir := filepath.Join(parent, "auths")
		if authExists {
			if errMkdir := os.Mkdir(dir, 0o700); errMkdir != nil {
				t.Fatal(errMkdir)
			}
		}
		canonicalParent, errCanonical := filepath.EvalSymlinks(parent)
		if errCanonical != nil {
			t.Fatal(errCanonical)
		}
		lockRefreshTestDirectory(t, parent, 0o300)
		journal := &FileRefreshJournal{Dir: dir}
		var wg sync.WaitGroup
		claims := make([]bool, 2)
		errs := make([]error, 2)
		for i := range claims {
			wg.Add(1)
			go func() {
				defer wg.Done()
				claims[i], errs[i] = journal.RefreshClaim(context.Background(), strings.Repeat(string(rune('a'+i)), 64))
			}()
		}
		wg.Wait()
		for i := range claims {
			var pathErr *fs.PathError
			if claims[i] || !errors.As(errs[i], &pathErr) || pathErr.Op != "open" || pathErr.Path != canonicalParent {
				t.Fatalf("claim %d allowed OAuth or failed before syncing the auth directory's parent (auth existed: %v): claimed=%v, error=%v", i, authExists, claims[i], errs[i])
			}
		}
	}
}

func TestFileRefreshClaimSkipsHigherAncestors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory fsync is unavailable on Windows")
	}
	outer := filepath.Join(t.TempDir(), "outer")
	dir := filepath.Join(outer, "parent", "auths")
	if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	// Sandboxed services can traverse, but not open, directories such as "/".
	lockRefreshTestDirectory(t, outer, 0o100)
	journal := &FileRefreshJournal{Dir: dir}
	claimed, errClaim := journal.RefreshClaim(context.Background(), strings.Repeat("a", 64))
	if !claimed || errClaim != nil {
		t.Fatalf("claim synchronized a directory above the auth directory's parent: claimed=%v, error=%v", claimed, errClaim)
	}
}

func TestFileRefreshClaimRejectsMissingAuthParent(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	journal := &FileRefreshJournal{Dir: filepath.Join(missing, "auths")}
	if claimed, errClaim := journal.RefreshClaim(context.Background(), strings.Repeat("d", 64)); claimed || errClaim == nil {
		t.Fatalf("claim created an unsynced directory chain: claimed=%v, error=%v", claimed, errClaim)
	}
	if _, errStat := os.Stat(missing); !os.IsNotExist(errStat) {
		t.Fatalf("failed claim created directories: %v", errStat)
	}
}

func TestFileRefreshClaimCreatesAuthAndJournalDirectories(t *testing.T) {
	journal := &FileRefreshJournal{Dir: filepath.Join(t.TempDir(), "auths")}
	key := strings.Repeat("f", 64)
	claimed, errClaim := journal.RefreshClaim(context.Background(), key)
	if !claimed || errClaim != nil {
		t.Fatalf("create journal hierarchy: %v, %v", claimed, errClaim)
	}
	claimed, errClaim = journal.RefreshClaim(context.Background(), key)
	if claimed || errClaim != nil {
		t.Fatalf("claim was recreated: %v, %v", claimed, errClaim)
	}
	if errRelease := journal.RefreshRelease(context.Background(), key); errRelease != nil {
		t.Fatalf("release pending file claim: %v", errRelease)
	}
	reclaimed, errReclaim := journal.RefreshClaim(context.Background(), key)
	if !reclaimed || errReclaim != nil {
		t.Fatalf("reclaim after release failed: %v, %v", reclaimed, errReclaim)
	}
	if errComplete := journal.RefreshComplete(context.Background(), key, []byte(`{"stage":"transport"}`)); errComplete != nil {
		t.Fatalf("complete receipt: %v", errComplete)
	}
	if errReleaseCompleted := journal.RefreshRelease(context.Background(), key); errReleaseCompleted == nil {
		t.Fatal("completed file receipt must never be released")
	}
}

func TestFileRefreshClaimSyncsJournalSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "auths")
	locked := filepath.Join(root, "locked")
	target := filepath.Join(locked, "journal")
	for _, path := range []string{dir, target} {
		if errMkdir := os.MkdirAll(path, 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
	}
	if errLink := os.Symlink(target, filepath.Join(dir, ".codex-refresh")); errLink != nil {
		t.Fatal(errLink)
	}
	// Only the target's parent is unreadable, so walking up from the claim fails.
	lockRefreshTestDirectory(t, locked, 0o100)
	journal := &FileRefreshJournal{Dir: dir}
	key := strings.Repeat("f", 64)
	claimed, errClaim := journal.RefreshClaim(context.Background(), key)
	if !claimed || errClaim != nil {
		t.Fatalf("claim through a journal symlink synchronized directories outside the fixed set: claimed=%v, error=%v", claimed, errClaim)
	}
	if _, errStat := os.Stat(filepath.Join(target, key)); errStat != nil {
		t.Fatalf("claim not created in the symlink target: %v", errStat)
	}
}

package codex

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFileRefreshClaimRequiresParentSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory fsync is unavailable on Windows")
	}
	dir := filepath.Join(t.TempDir(), "auths")
	if errMkdir := os.Mkdir(dir, 0o300); errMkdir != nil {
		t.Fatal(errMkdir)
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
	journal := &FileRefreshJournal{Dir: dir}
	claimed, errClaim := journal.RefreshClaim(context.Background(), strings.Repeat("e", 64))
	if claimed || errClaim == nil {
		t.Fatalf("claim allowed OAuth without synchronizing parent directory: claimed=%v, error=%v", claimed, errClaim)
	}
}

func TestFileRefreshClaimCreatesDurableAncestorDirectories(t *testing.T) {
	journal := &FileRefreshJournal{Dir: filepath.Join(t.TempDir(), "new", "nested", "auths")}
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

func TestFileRefreshClaimSyncsFilesystemForDeniedAncestors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("filesystem sync fallback is Linux-only")
	}
	// Like "/" in a sandbox, an ancestor above the auth directory that cannot
	// be opened is made durable through syncfs, whether or not it is writable.
	for _, mode := range []os.FileMode{0o100, 0o300} {
		outer := filepath.Join(t.TempDir(), "outer")
		dir := filepath.Join(outer, "auths")
		if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		if errChmod := os.Chmod(outer, mode); errChmod != nil {
			t.Fatal(errChmod)
		}
		t.Cleanup(func() {
			if errChmod := os.Chmod(outer, 0o700); errChmod != nil {
				t.Error(errChmod)
			}
		})
		if handle, errOpen := os.Open(outer); errOpen == nil {
			if errClose := handle.Close(); errClose != nil {
				t.Fatal(errClose)
			}
			t.Skip("test requires directory read permissions to be enforced")
		}
		journal := &FileRefreshJournal{Dir: dir}
		claimed, errClaim := journal.RefreshClaim(context.Background(), strings.Repeat("a", 64))
		if !claimed || errClaim != nil {
			t.Fatalf("ancestor mode %o: claimed=%v, error=%v", mode, claimed, errClaim)
		}
	}
}

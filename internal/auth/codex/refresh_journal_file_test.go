package codex

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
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
	for _, mode := range []os.FileMode{0o100, 0o300} {
		supervisor := filepath.Join(t.TempDir(), "supervisor")
		destination := filepath.Join(supervisor, "destination")
		dir := filepath.Join(destination, "auth")
		if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		if errChmod := os.Chmod(destination, 0o750); errChmod != nil {
			t.Fatal(errChmod)
		}
		if errChmod := os.Chmod(supervisor, mode); errChmod != nil {
			t.Fatal(errChmod)
		}
		t.Cleanup(func() {
			if errChmod := os.Chmod(supervisor, 0o700); errChmod != nil {
				t.Error(errChmod)
			}
		})
		if handle, errOpen := os.Open(supervisor); errOpen == nil {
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

func TestSyncRefreshClaimDirectoriesDeniedAncestorAndMountBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory fsync is unavailable on Windows")
	}

	setupHierarchy := func(t *testing.T, supervisorMode os.FileMode) (supervisor, destination, claimPath string) {
		t.Helper()
		supervisor = filepath.Join(t.TempDir(), "supervisor")
		destination = filepath.Join(supervisor, "destination")
		authDir := filepath.Join(destination, "auth")
		claimPath = filepath.Join(authDir, ".codex-refresh", strings.Repeat("b", 64))
		if errMkdir := os.MkdirAll(claimPath, 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		if errChmod := os.Chmod(destination, 0o750); errChmod != nil {
			t.Fatal(errChmod)
		}
		if errChmod := os.Chmod(supervisor, supervisorMode); errChmod != nil {
			t.Fatal(errChmod)
		}
		t.Cleanup(func() {
			if errChmod := os.Chmod(supervisor, 0o700); errChmod != nil {
				t.Error(errChmod)
			}
		})
		if supervisorMode&0o400 == 0 {
			if handle, errOpen := os.Open(supervisor); errOpen == nil {
				if errClose := handle.Close(); errClose != nil {
					t.Fatal(errClose)
				}
				t.Skip("test requires directory read permissions to be enforced")
			}
		}
		canonicalSupervisor, errEval := filepath.EvalSymlinks(supervisor)
		if errEval != nil {
			t.Fatal(errEval)
		}
		canonicalDestination, errEval := filepath.EvalSymlinks(destination)
		if errEval != nil {
			t.Fatal(errEval)
		}
		return canonicalSupervisor, canonicalDestination, claimPath
	}

	t.Run("same-filesystem-denied-ancestor-uses-syncfs-fallback", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o100, 0o300} {
			supervisor, destination, claimPath := setupHierarchy(t, mode)
			var gotOpened, gotDenied string
			var calls int
			errSync := syncRefreshClaimDirectoriesWith(claimPath, syncRefreshDirectory, refreshDirectoryDevice, func(opened, denied string) error {
				calls++
				gotOpened = opened
				gotDenied = denied
				return nil
			})
			if errSync != nil {
				t.Fatalf("mode %o: syncRefreshClaimDirectoriesWith failed: %v", mode, errSync)
			}
			if calls != 1 || gotOpened != destination || gotDenied != supervisor {
				t.Fatalf("mode %o: syncFS called %d times with opened=%q denied=%q, want 1 call with opened=%q denied=%q",
					mode, calls, gotOpened, gotDenied, destination, supervisor)
			}
		}
	})

	t.Run("mount-boundary-stops-before-denied-outer-filesystem", func(t *testing.T) {
		supervisor, _, claimPath := setupHierarchy(t, 0o750)
		var syncFSCalls int
		errSync := syncRefreshClaimDirectoriesWith(claimPath, func(dir string) error {
			if dir == supervisor {
				t.Fatalf("mount boundary must stop before opening outer filesystem directory %q", dir)
			}
			return syncRefreshDirectory(dir)
		}, func(dir string) (uint64, bool, error) {
			if dir == supervisor {
				return 100, true, nil
			}
			return 200, true, nil
		}, func(opened, denied string) error {
			syncFSCalls++
			return nil
		})
		if errSync != nil {
			t.Fatalf("mount boundary sync failed: %v", errSync)
		}
		if syncFSCalls != 0 {
			t.Fatalf("expected mount boundary to stop without syncFS fallback, got %d calls", syncFSCalls)
		}
	})

	t.Run("syncfs-failure-fails-claim", func(t *testing.T) {
		_, _, claimPath := setupHierarchy(t, 0o100)
		errSync := syncRefreshClaimDirectoriesWith(claimPath, syncRefreshDirectory, refreshDirectoryDevice, func(string, string) error {
			return errors.ErrUnsupported
		})
		if errSync == nil || !errors.Is(errSync, fs.ErrPermission) || !errors.Is(errSync, errors.ErrUnsupported) {
			t.Fatalf("sync error = %v, want joined permission and ErrUnsupported", errSync)
		}
	})

	t.Run("non-permission-open-error-does-not-fallback", func(t *testing.T) {
		supervisor, _, claimPath := setupHierarchy(t, 0o750)
		ioErr := &fs.PathError{Op: "open", Path: supervisor, Err: errors.New("i/o error")}
		var syncFSCalls int
		errSync := syncRefreshClaimDirectoriesWith(claimPath, func(dir string) error {
			if dir == supervisor {
				return ioErr
			}
			return syncRefreshDirectory(dir)
		}, refreshDirectoryDevice, func(string, string) error {
			syncFSCalls++
			return nil
		})
		if !errors.Is(errSync, ioErr) {
			t.Fatalf("sync error = %v, want %v", errSync, ioErr)
		}
		if syncFSCalls != 0 {
			t.Fatalf("non-permission error must not trigger syncFS fallback, got %d calls", syncFSCalls)
		}
	})

	t.Run("sync-op-permission-error-does-not-fallback", func(t *testing.T) {
		supervisor, _, claimPath := setupHierarchy(t, 0o750)
		syncOpErr := &fs.PathError{Op: "sync", Path: supervisor, Err: fs.ErrPermission}
		var syncFSCalls int
		errSync := syncRefreshClaimDirectoriesWith(claimPath, func(dir string) error {
			if dir == supervisor {
				return syncOpErr
			}
			return syncRefreshDirectory(dir)
		}, refreshDirectoryDevice, func(string, string) error {
			syncFSCalls++
			return nil
		})
		if !errors.Is(errSync, syncOpErr) {
			t.Fatalf("sync error = %v, want %v", errSync, syncOpErr)
		}
		if syncFSCalls != 0 {
			t.Fatalf("sync-op error must not trigger syncFS fallback, got %d calls", syncFSCalls)
		}
	})

	t.Run("auth-dir-denied-does-not-fallback", func(t *testing.T) {
		authDir := filepath.Join(t.TempDir(), "auth")
		claimPath := filepath.Join(authDir, ".codex-refresh", strings.Repeat("c", 64))
		if errMkdir := os.MkdirAll(claimPath, 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		if errChmod := os.Chmod(authDir, 0o300); errChmod != nil {
			t.Fatal(errChmod)
		}
		t.Cleanup(func() {
			if errChmod := os.Chmod(authDir, 0o700); errChmod != nil {
				t.Error(errChmod)
			}
		})
		if handle, errOpen := os.Open(authDir); errOpen == nil {
			if errClose := handle.Close(); errClose != nil {
				t.Fatal(errClose)
			}
			t.Skip("test requires directory read permissions to be enforced")
		}
		var syncFSCalls int
		errSync := syncRefreshClaimDirectoriesWith(claimPath, syncRefreshDirectory, refreshDirectoryDevice, func(string, string) error {
			syncFSCalls++
			return nil
		})
		if errSync == nil || !errors.Is(errSync, fs.ErrPermission) {
			t.Fatalf("auth dir denied error = %v, want permission error", errSync)
		}
		if syncFSCalls != 0 {
			t.Fatalf("auth dir itself must never use syncFS fallback, got %d calls", syncFSCalls)
		}
	})

	t.Run("stat-error-fails-closed", func(t *testing.T) {
		supervisor, _, claimPath := setupHierarchy(t, 0o750)
		statErr := errors.New("stat failed")
		var syncFSCalls int
		errSync := syncRefreshClaimDirectoriesWith(claimPath, syncRefreshDirectory, func(dir string) (uint64, bool, error) {
			if dir == supervisor {
				return 0, false, statErr
			}
			return 200, true, nil
		}, func(string, string) error {
			syncFSCalls++
			return nil
		})
		if !errors.Is(errSync, statErr) {
			t.Fatalf("sync error = %v, want %v", errSync, statErr)
		}
		if syncFSCalls != 0 {
			t.Fatalf("stat error must not trigger syncFS fallback, got %d calls", syncFSCalls)
		}
	})
}

type failingClaimJournal struct {
	memoryRefreshJournal
	claimErr error
}

func (j *failingClaimJournal) RefreshClaim(context.Context, string) (bool, error) {
	return false, j.claimErr
}

func TestFileRefreshClaimSyncFailureIsPreSendAndRecoverable(t *testing.T) {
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
	var runs int
	_, errFirst := journalRefresh(context.Background(), journal, ClientID, "sandbox-grant", func() (string, error) {
		runs++
		return "rotated", nil
	}, func(v ojson.Result) (string, error) { return v.String(), nil })
	if errFirst == nil {
		t.Fatal("expected claim failure when parent directory cannot be synced")
	}
	if runs != 0 {
		t.Fatalf("run executed despite claim failure: runs=%d", runs)
	}
	if !IsRefreshPreSendError(errFirst) || IsRefreshOutcomeUnknown(errFirst) {
		t.Fatalf("file claim sync failure returned %v, want retryable RefreshPreSendError without RefreshOutcomeUnknownError", errFirst)
	}

	if errChmod := os.Chmod(dir, 0o700); errChmod != nil {
		t.Fatal(errChmod)
	}
	got, errSecond := journalRefresh(context.Background(), journal, ClientID, "sandbox-grant", func() (string, error) {
		runs++
		return "rotated", nil
	}, func(v ojson.Result) (string, error) { return v.String(), nil })
	if errSecond != nil || got != "rotated" || runs != 1 {
		t.Fatalf("retry after claim recovery failed: got=%q, runs=%d, err=%v", got, runs, errSecond)
	}
}

func TestFileRefreshClaimReadOnlyJournalDirIsPreSend(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory write permissions are not enforced uniformly on Windows")
	}
	dir := t.TempDir()
	journalDir := filepath.Join(dir, ".codex-refresh")
	if errMkdir := os.Mkdir(journalDir, 0o500); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	t.Cleanup(func() {
		if errChmod := os.Chmod(journalDir, 0o700); errChmod != nil {
			t.Error(errChmod)
		}
	})
	probePath := filepath.Join(journalDir, "probe")
	if errProbe := os.Mkdir(probePath, 0o700); errProbe == nil {
		_ = os.Remove(probePath)
		t.Skip("test requires directory write permissions to be enforced")
	}

	auth := NewCodexAuth(nil)
	auth.SetRefreshJournal(&FileRefreshJournal{Dir: dir})
	_, errSIWC := auth.RefreshSIWCTokens(context.Background(), "siwc-grant", "client-id", "device-id")
	if errSIWC == nil {
		t.Fatal("expected SIWC refresh to fail when .codex-refresh is read-only")
	}
	if !IsRefreshPreSendError(errSIWC) || IsRefreshOutcomeUnknown(errSIWC) {
		t.Fatalf("SIWC claim error = %v, want RefreshPreSendError without RefreshOutcomeUnknownError", errSIWC)
	}
}

func TestFileRefreshClaimUnsyncedRemovalFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory fsync is unavailable on Windows")
	}
	dir := t.TempDir()
	journalDir := filepath.Join(dir, ".codex-refresh")
	if errMkdir := os.Mkdir(journalDir, 0o300); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	t.Cleanup(func() {
		if errChmod := os.Chmod(journalDir, 0o700); errChmod != nil {
			t.Error(errChmod)
		}
	})
	if handle, errOpen := os.Open(journalDir); errOpen == nil {
		if errClose := handle.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		t.Skip("test requires directory read permissions to be enforced")
	}

	journal := &FileRefreshJournal{Dir: dir}
	_, errRefresh := journalRefresh(context.Background(), journal, ClientID, "unsynced-removal-grant", func() (string, error) {
		t.Fatal("run must not execute when RefreshClaim fails")
		return "", nil
	}, func(v ojson.Result) (string, error) { return v.String(), nil })
	var outcome *RefreshOutcomeUnknownError
	if !errors.As(errRefresh, &outcome) || outcome.Stage != "claim" {
		t.Fatalf("unsynced removal error = %v, want RefreshOutcomeUnknownError{Stage: claim}", errRefresh)
	}
	if IsRefreshPreSendError(errRefresh) {
		t.Fatalf("unsynced removal error must fail closed, got pre-send error: %v", errRefresh)
	}
}

func TestFileRefreshClaimPreCreateFailuresArePreSend(t *testing.T) {
	blockingFile := filepath.Join(t.TempDir(), "not-a-directory")
	if errWrite := os.WriteFile(blockingFile, []byte("x"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name    string
		ctx     context.Context
		journal *FileRefreshJournal
		wantErr error
	}{
		{
			name:    "canceled-context",
			ctx:     canceledCtx,
			journal: &FileRefreshJournal{Dir: t.TempDir()},
			wantErr: context.Canceled,
		},
		{
			name:    "empty-dir",
			ctx:     context.Background(),
			journal: &FileRefreshJournal{},
		},
		{
			name:    "mkdir-blocked-by-file",
			ctx:     context.Background(),
			journal: &FileRefreshJournal{Dir: blockingFile},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errRefresh := journalRefresh(tc.ctx, tc.journal, ClientID, "grant-"+tc.name, func() (string, error) {
				t.Fatal("run must not execute when RefreshClaim fails")
				return "", nil
			}, func(v ojson.Result) (string, error) { return v.String(), nil })
			if errRefresh == nil {
				t.Fatal("expected claim error")
			}
			if !IsRefreshPreSendError(errRefresh) || IsRefreshOutcomeUnknown(errRefresh) {
				t.Fatalf("claim error = %v, want RefreshPreSendError without RefreshOutcomeUnknownError", errRefresh)
			}
			if tc.wantErr != nil && !errors.Is(errRefresh, tc.wantErr) {
				t.Fatalf("claim error = %v, want errors.Is(_, %v)", errRefresh, tc.wantErr)
			}
		})
	}
}

func TestJournalRefreshWrapsAmbiguousClaimErrorAsOutcomeUnknown(t *testing.T) {
	plainErr := errors.New("postgres timeout after possible commit")
	journal := &failingClaimJournal{claimErr: plainErr}
	_, errRefresh := journalRefresh(context.Background(), journal, ClientID, "ambiguous-grant", func() (string, error) {
		t.Fatal("run must not execute when RefreshClaim fails")
		return "", nil
	}, func(v ojson.Result) (string, error) { return v.String(), nil })
	var outcome *RefreshOutcomeUnknownError
	if !errors.As(errRefresh, &outcome) || outcome.Stage != "claim" || !errors.Is(errRefresh, plainErr) {
		t.Fatalf("ambiguous claim error = %v, want RefreshOutcomeUnknownError{Stage: claim}", errRefresh)
	}
	if IsRefreshPreSendError(errRefresh) {
		t.Fatalf("ambiguous claim error must not be classified as pre-send: %v", errRefresh)
	}

	mixedErr := errors.Join(&RefreshPreSendError{Stage: "claim", Cause: plainErr}, &RefreshOutcomeUnknownError{Stage: "claim", Cause: plainErr})
	mixedJournal := &failingClaimJournal{claimErr: mixedErr}
	_, errMixed := journalRefresh(context.Background(), mixedJournal, ClientID, "mixed-grant", func() (string, error) {
		t.Fatal("run must not execute when RefreshClaim fails")
		return "", nil
	}, func(v ojson.Result) (string, error) { return v.String(), nil })
	if !IsRefreshOutcomeUnknown(errMixed) || IsRefreshPreSendError(errMixed) {
		t.Fatalf("mixed claim error must fail closed as RefreshOutcomeUnknownError: %v", errMixed)
	}
}

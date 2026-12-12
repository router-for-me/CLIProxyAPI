package codex

import (
	"context"
	"errors"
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

package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	log "github.com/sirupsen/logrus"
)

// FileRefreshJournal stores immutable claims outside credential JSON files so
// watcher reloads and credential replacement cannot erase unresolved outcomes.
type FileRefreshJournal struct{ Dir string }

func (j *FileRefreshJournal) path(key string) (string, error) {
	if j == nil || j.Dir == "" || len(key) != 64 {
		return "", fmt.Errorf("invalid refresh journal directory or key")
	}
	for _, char := range key {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return "", fmt.Errorf("invalid refresh journal key")
		}
	}
	return filepath.Join(j.Dir, ".codex-refresh", key), nil
}

func (j *FileRefreshJournal) RefreshClaim(ctx context.Context, key string) (bool, error) {
	if errContext := ctx.Err(); errContext != nil {
		return false, errContext
	}
	path, errPath := j.path(key)
	if errPath != nil {
		return false, errPath
	}
	// Create at most the auth directory and the journal directory; the auth
	// directory's parent must exist. Every directory a claim can create is then
	// covered by the fixed set syncRefreshClaimDirectories syncs.
	journalDir := filepath.Dir(path)
	for _, dir := range []string{filepath.Dir(journalDir), journalDir} {
		if errMkdir := os.Mkdir(dir, 0o700); errMkdir != nil && !errors.Is(errMkdir, os.ErrExist) {
			return false, errMkdir
		}
	}
	if errMkdir := os.Mkdir(path, 0o700); errMkdir != nil {
		if errors.Is(errMkdir, os.ErrExist) {
			return false, nil
		}
		return false, errMkdir
	}
	if errSync := syncRefreshClaimDirectories(path); errSync != nil {
		if errRemove := os.Remove(path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.Warnf("remove unsynced refresh claim: %v", errRemove)
		}
		return false, errSync
	}
	return true, nil
}

func (j *FileRefreshJournal) RefreshRead(ctx context.Context, key string) ([]byte, error) {
	if errContext := ctx.Err(); errContext != nil {
		return nil, errContext
	}
	path, errPath := j.path(key)
	if errPath != nil {
		return nil, errPath
	}
	data, errRead := os.ReadFile(filepath.Join(path, "receipt"))
	if errors.Is(errRead, os.ErrNotExist) {
		if _, errStat := os.Stat(path); errStat == nil {
			return []byte(PendingRefreshReceipt), nil
		} else if !errors.Is(errStat, os.ErrNotExist) {
			return nil, errStat
		}
		return nil, nil
	}
	return data, errRead
}

func (j *FileRefreshJournal) RefreshComplete(ctx context.Context, key string, receipt []byte) error {
	if errContext := ctx.Err(); errContext != nil {
		return errContext
	}
	path, errPath := j.path(key)
	if errPath != nil {
		return errPath
	}
	file, errCreate := os.CreateTemp(path, ".receipt-")
	if errCreate != nil {
		return errCreate
	}
	defer func() {
		if errRemove := os.Remove(file.Name()); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.Warnf("remove refresh receipt temporary file: %v", errRemove)
		}
	}()
	_, errWrite := file.Write(receipt)
	if errWrite == nil {
		errWrite = file.Sync()
	}
	errClose := file.Close()
	if errWrite != nil || errClose != nil {
		return errors.Join(errWrite, errClose)
	}
	if errRename := os.Rename(file.Name(), filepath.Join(path, "receipt")); errRename != nil {
		return errRename
	}
	return syncRefreshDirectory(path)
}

func (j *FileRefreshJournal) RefreshRelease(ctx context.Context, key string) error {
	if errContext := ctx.Err(); errContext != nil {
		return errContext
	}
	path, errPath := j.path(key)
	if errPath != nil {
		return errPath
	}
	if _, errStat := os.Stat(filepath.Join(path, "receipt")); errStat == nil {
		return fmt.Errorf("refresh receipt already exists")
	} else if !errors.Is(errStat, os.ErrNotExist) {
		return errStat
	}
	if errRemove := os.Remove(path); errRemove != nil {
		if errors.Is(errRemove, os.ErrNotExist) {
			return nil
		}
		return errRemove
	}
	return syncRefreshDirectory(filepath.Dir(path))
}

// refreshClaimSyncDepth covers the claim, the journal directory, the auth
// directory and the auth directory's parent.
const refreshClaimSyncDepth = 4

// Sync every directory entry a claim can depend on before permitting an
// exchange: the claim and the next directories above it on its physical path,
// so the journal directory, the auth directory and the auth directory's parent
// are synced wherever symlinks or relative paths point. The set is fixed
// rather than derived from which directories exist, so it also covers
// directories another process created, through any path, and has not synced
// yet. Directories above it are never created by a claim, and sandboxed
// services may be unable to open them.
func syncRefreshClaimDirectories(path string) error {
	// Resolve after making the path absolute, so a symlinked working directory
	// is resolved too.
	absolute, errAbs := filepath.Abs(path)
	if errAbs != nil {
		return errAbs
	}
	dir, errCanonical := filepath.EvalSymlinks(absolute)
	if errCanonical != nil {
		return errCanonical
	}
	for range refreshClaimSyncDepth {
		if errSync := syncRefreshDirectory(dir); errSync != nil {
			return errSync
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
	return nil
}

func syncRefreshDirectory(path string) error {
	// Windows does not support fsync on directory handles. Atomic directory
	// creation still survives a process restart without a volatile sidecar.
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, errOpen := os.Open(path)
	if errOpen != nil {
		return errOpen
	}
	errSync := dir.Sync()
	errClose := dir.Close()
	return errors.Join(errSync, errClose)
}

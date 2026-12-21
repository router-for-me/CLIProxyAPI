package codex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
		return false, &RefreshPreSendError{Stage: "claim", Cause: errContext}
	}
	path, errPath := j.path(key)
	if errPath != nil {
		return false, &RefreshPreSendError{Stage: "claim", Cause: errPath}
	}
	if errMkdir := os.MkdirAll(filepath.Dir(path), 0o700); errMkdir != nil {
		return false, &RefreshPreSendError{Stage: "claim", Cause: errMkdir}
	}
	if errMkdir := os.Mkdir(path, 0o700); errMkdir != nil {
		if errors.Is(errMkdir, os.ErrExist) {
			return false, nil
		}
		return false, classifyClaimMkdirError(errMkdir)
	}
	if errSync := syncRefreshClaimDirectories(path); errSync != nil {
		if errRemove := os.Remove(path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.Warnf("remove unsynced refresh claim: %v", errRemove)
			return false, errors.Join(errSync, errRemove)
		}
		if errParentSync := syncRefreshDirectory(filepath.Dir(path)); errParentSync != nil {
			log.Warnf("sync parent after removing unsynced refresh claim: %v", errParentSync)
			return false, errors.Join(errSync, errParentSync)
		}
		return false, &RefreshPreSendError{Stage: "claim", Cause: errSync}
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

// refreshClaimDirectSyncs counts the claim, the journal directory, and the auth
// directory, which must always be synced directly.
const refreshClaimDirectSyncs = 3

// Sync every directory entry that can have been created by MkdirAll before
// permitting an exchange. Canonicalize symlinks so newly-created target
// ancestors, rather than just the spelling of the configured path, are durable.
// Above the auth directory, walking stops at filesystem mount boundaries and,
// where supported by the platform, an ancestor on the same filesystem that
// denies directory open permission is made durable via syncfs through the last
// opened directory.
func syncRefreshClaimDirectories(path string) error {
	return syncRefreshClaimDirectoriesWith(path, syncRefreshDirectory, refreshDirectoryDevice, syncRefreshFilesystem)
}

func syncRefreshClaimDirectoriesWith(
	path string,
	syncDir func(string) error,
	statDev func(string) (uint64, bool, error),
	syncFS func(opened, denied string) error,
) error {
	canonical, errCanonical := filepath.EvalSymlinks(path)
	if errCanonical != nil {
		return errCanonical
	}
	dir, errAbs := filepath.Abs(canonical)
	if errAbs != nil {
		return errAbs
	}
	opened := ""
	var baseDev uint64
	var hasBaseDev bool
	for synced := 0; ; synced++ {
		if synced >= refreshClaimDirectSyncs && hasBaseDev {
			dirDev, hasDirDev, errDev := statDev(dir)
			if errDev != nil {
				return errDev
			}
			if hasDirDev && dirDev != baseDev {
				return nil
			}
		}
		if errSync := syncDir(dir); errSync == nil {
			opened = dir
			if synced == refreshClaimDirectSyncs-1 {
				dev, ok, errDev := statDev(dir)
				if errDev != nil {
					return errDev
				}
				baseDev, hasBaseDev = dev, ok
			}
		} else {
			var errPath *fs.PathError
			if synced < refreshClaimDirectSyncs || opened == "" || !errors.As(errSync, &errPath) ||
				errPath.Op != "open" || !errors.Is(errSync, fs.ErrPermission) {
				return errSync
			}
			if errFilesystem := syncFS(opened, dir); errFilesystem != nil {
				return errors.Join(errSync, errFilesystem)
			}
			return nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func classifyClaimMkdirError(err error) error {
	if isDefiniteClaimMkdirPreSendError(err) {
		return &RefreshPreSendError{Stage: "claim", Cause: err}
	}
	return err
}

func isDefiniteClaimMkdirPreSendError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrInvalid) {
		return true
	}
	return isPlatformDefiniteClaimMkdirPreSendError(err)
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

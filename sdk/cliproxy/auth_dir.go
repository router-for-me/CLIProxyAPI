package cliproxy

import (
	"errors"
	"os"
	"runtime"
)

// createAuthDir creates a missing auth directory and syncs the parent of every
// directory that was missing. Codex refresh claims sync only up to the auth
// directory's parent, so entries startup adds above it must already be
// durable. On failure it removes the directories that were missing, so a later
// start cannot mistake them for durable ones. Parents keep the configured
// spelling, as in os.MkdirAll, so the kernel resolves symlinks and "..".
func createAuthDir(authDir string) error {
	var missing []string
	for dir := authDir; ; {
		_, errStat := os.Stat(dir)
		if errStat == nil {
			break
		}
		if !errors.Is(errStat, os.ErrNotExist) {
			return errStat
		}
		missing = append(missing, dir)
		parent := authDirParent(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	rollback := func(errCause error) error {
		for _, dir := range missing {
			// Never remove a symlink or file that only looked absent.
			if info, errLstat := os.Lstat(dir); errLstat != nil || !info.IsDir() {
				continue
			}
			if errRemove := os.Remove(dir); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
				errCause = errors.Join(errCause, errRemove)
			}
		}
		return errCause
	}
	if errMkdir := os.MkdirAll(authDir, 0o755); errMkdir != nil {
		return rollback(errMkdir)
	}
	// Windows does not support fsync on directory handles.
	if runtime.GOOS == "windows" {
		return nil
	}
	for _, dir := range missing {
		if errSync := syncDirectory(authDirParent(dir)); errSync != nil {
			return rollback(errSync)
		}
	}
	return nil
}

// authDirParent strips the last element without cleaning the path.
func authDirParent(path string) string {
	i := len(path)
	for i > 0 && os.IsPathSeparator(path[i-1]) {
		i--
	}
	for i > 0 && !os.IsPathSeparator(path[i-1]) {
		i--
	}
	for i > 1 && os.IsPathSeparator(path[i-1]) {
		i--
	}
	if i == 0 {
		if len(path) > 0 && os.IsPathSeparator(path[0]) {
			return path[:1]
		}
		return "."
	}
	return path[:i]
}

func syncDirectory(path string) error {
	dir, errOpen := os.Open(path)
	if errOpen != nil {
		return errOpen
	}
	errSync := dir.Sync()
	errClose := dir.Close()
	return errors.Join(errSync, errClose)
}

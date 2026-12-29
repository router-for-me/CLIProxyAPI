//go:build linux

package codex

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// syncRefreshFilesystem makes the entries of denied durable by syncing its
// whole filesystem through opened, a directory on the same filesystem.
func syncRefreshFilesystem(opened, denied string) error {
	var deniedStat unix.Stat_t
	if errStat := unix.Stat(denied, &deniedStat); errStat != nil {
		return errStat
	}
	fd, errOpen := unix.Open(opened, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errOpen != nil {
		return errOpen
	}
	errSync := syncRefreshFilesystemFD(fd, denied, &deniedStat)
	errClose := unix.Close(fd)
	return errors.Join(errSync, errClose)
}

func syncRefreshFilesystemFD(fd int, denied string, deniedStat *unix.Stat_t) error {
	// Check the descriptor that is synced, not the path it was opened from.
	var openedStat unix.Stat_t
	if errStat := unix.Fstat(fd, &openedStat); errStat != nil {
		return errStat
	}
	if openedStat.Dev != deniedStat.Dev {
		return fmt.Errorf("refresh journal: %s is on another filesystem", denied)
	}
	return unix.Syncfs(fd)
}

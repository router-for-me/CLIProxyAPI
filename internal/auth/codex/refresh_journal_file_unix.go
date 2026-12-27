//go:build unix

package codex

import (
	"errors"
	"syscall"
)

func isPlatformDefiniteClaimMkdirPreSendError(err error) bool {
	return errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.EROFS) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ENAMETOOLONG) ||
		errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, syscall.EDQUOT)
}

func refreshDirectoryDevice(path string) (uint64, bool, error) {
	var st syscall.Stat_t
	if errStat := syscall.Stat(path, &st); errStat != nil {
		return 0, false, errStat
	}
	return uint64(st.Dev), true, nil
}

//go:build unix

package codex

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestClassifyClaimMkdirErrorUnix(t *testing.T) {
	definite := []struct {
		name string
		err  error
	}{
		{name: "permission", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.EACCES}},
		{name: "eperm", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.EPERM}},
		{name: "enoent", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.ENOENT}},
		{name: "einval", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.EINVAL}},
		{name: "erofs", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.EROFS}},
		{name: "enotdir", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.ENOTDIR}},
		{name: "enametoolong", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.ENAMETOOLONG}},
		{name: "eloop", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.ELOOP}},
		{name: "enospc", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.ENOSPC}},
		{name: "edquot", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.EDQUOT}},
	}
	for _, tc := range definite {
		t.Run("definite/"+tc.name, func(t *testing.T) {
			classified := classifyClaimMkdirError(tc.err)
			if !IsRefreshPreSendError(classified) || IsRefreshOutcomeUnknown(classified) {
				t.Fatalf("classifyClaimMkdirError(%v) = %v, want RefreshPreSendError", tc.err, classified)
			}
			if !errors.Is(classified, tc.err) {
				t.Fatalf("classifyClaimMkdirError(%v) lost wrapped cause: %v", tc.err, classified)
			}
		})
	}

	ambiguous := []struct {
		name string
		err  error
	}{
		{name: "eio", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.EIO}},
		{name: "etimedout", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.ETIMEDOUT}},
		{name: "estale", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.ESTALE}},
		{name: "eintr", err: &os.PathError{Op: "mkdir", Path: "/claim", Err: syscall.EINTR}},
		{name: "generic", err: errors.New("nfs rpc timeout after mkdir")},
	}
	for _, tc := range ambiguous {
		t.Run("ambiguous/"+tc.name, func(t *testing.T) {
			classified := classifyClaimMkdirError(tc.err)
			if IsRefreshPreSendError(classified) {
				t.Fatalf("classifyClaimMkdirError(%v) must fail closed, got pre-send error: %v", tc.err, classified)
			}
			if !errors.Is(classified, tc.err) {
				t.Fatalf("classifyClaimMkdirError(%v) changed ambiguous error to %v", tc.err, classified)
			}
		})
	}
}

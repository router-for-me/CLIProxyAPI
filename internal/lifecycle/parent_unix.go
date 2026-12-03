//go:build !windows

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"
)

type preparedParentWatch struct {
	pid int
}

// prepareParentWatch verifies pid is currently alive and watchable.
func prepareParentWatch(pid int) (*preparedParentWatch, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid parent pid %d", pid)
	}
	if errSignal := syscall.Kill(pid, 0); errSignal != nil && !errors.Is(errSignal, syscall.EPERM) {
		return nil, fmt.Errorf("parent process %d unavailable: %w", pid, errSignal)
	}
	return &preparedParentWatch{pid: pid}, nil
}

func (p *preparedParentWatch) close() {}

// wait polls pid until it exits or ctx ends.
func (p *preparedParentWatch) wait(ctx context.Context) error {
	ticker := time.NewTicker(ParentPollInterval)
	defer ticker.Stop()
	for {
		if errSignal := syscall.Kill(p.pid, 0); errSignal != nil && !errors.Is(errSignal, syscall.EPERM) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

//go:build windows

package lifecycle

import (
	"context"
	"fmt"

	"golang.org/x/sys/windows"
)

type preparedParentWatch struct {
	pid    int
	handle windows.Handle
}

// prepareParentWatch opens a SYNCHRONIZE handle to pid so watchability is verified synchronously.
func prepareParentWatch(pid int) (*preparedParentWatch, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("invalid parent pid %d", pid)
	}
	handle, errOpen := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if errOpen != nil {
		return nil, fmt.Errorf("open parent process %d: %w", pid, errOpen)
	}
	return &preparedParentWatch{pid: pid, handle: handle}, nil
}

func (p *preparedParentWatch) close() {
	if p != nil && p.handle != 0 {
		_ = windows.CloseHandle(p.handle)
		p.handle = 0
	}
}

// wait blocks until the opened process handle signals exit or ctx ends.
func (p *preparedParentWatch) wait(ctx context.Context) error {
	defer p.close()
	waitMillis := uint32(ParentPollInterval.Milliseconds())
	for {
		event, errWait := windows.WaitForSingleObject(p.handle, waitMillis)
		if errWait != nil {
			return fmt.Errorf("wait for parent process: %w", errWait)
		}
		if event == windows.WAIT_OBJECT_0 {
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

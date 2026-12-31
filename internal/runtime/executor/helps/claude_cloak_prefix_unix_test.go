//go:build unix

package helps

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestResolveClaudeCloakSystemPromptPrefix_RejectsFIFO(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "pipe.fifo")
	if errFifo := syscall.Mkfifo(fifoPath, 0o600); errFifo != nil {
		t.Fatalf("mkfifo: %v", errFifo)
	}
	if _, errPipe := ResolveClaudeCloakSystemPromptPrefix("", fifoPath); errPipe == nil || !strings.Contains(errPipe.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file error for FIFO, got %v", errPipe)
	}
}

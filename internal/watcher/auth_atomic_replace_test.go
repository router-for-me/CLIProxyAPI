package watcher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

func waitForAuthUpdateNoDelete(t *testing.T, queue <-chan AuthUpdate, wantID, wantToken string, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case update := <-queue:
			if update.ID != wantID {
				continue
			}
			if update.Action == AuthUpdateActionDelete {
				t.Fatalf("unexpected delete event for %s during atomic replace", wantID)
			}
			if update.Auth == nil || update.Auth.Metadata == nil {
				continue
			}
			if gotToken, _ := update.Auth.Metadata["access_token"].(string); gotToken == wantToken {
				return
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for auth update id=%s access_token=%s", wantID, wantToken)
		}
	}
}

func TestAtomicAuthReplaceDoesNotDropCredential(t *testing.T) {
	tmpDir := t.TempDir()
	authDir := filepath.Join(tmpDir, "auth")
	if errMkdir := os.MkdirAll(authDir, 0o700); errMkdir != nil {
		t.Fatalf("failed to create auth dir: %v", errMkdir)
	}
	configPath := filepath.Join(tmpDir, "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte(testConfigYAML(8000, authDir)), 0o600); errWrite != nil {
		t.Fatalf("failed to write config: %v", errWrite)
	}

	authFileName := "codex-atomic.json"
	authPath := filepath.Join(authDir, authFileName)
	authPayload := func(token string) []byte {
		return []byte(fmt.Sprintf(`{"type":"codex","access_token":"%s","email":"atomic@example.com"}`, token))
	}
	if errWrite := misc.WriteFileAtomic(authPath, authPayload("tok-0"), 0o600); errWrite != nil {
		t.Fatalf("failed to write initial auth file atomically: %v", errWrite)
	}

	queue := make(chan AuthUpdate, 32)
	w, errNew := NewWatcher(configPath, authDir, nil)
	if errNew != nil {
		t.Fatalf("NewWatcher failed: %v", errNew)
	}
	defer func() {
		if errStop := w.Stop(); errStop != nil {
			t.Errorf("Stop failed: %v", errStop)
		}
	}()
	w.SetConfig(&config.Config{Port: 8000, AuthDir: authDir})
	w.SetAuthUpdateQueue(queue)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if errStart := w.Start(ctx); errStart != nil {
		t.Fatalf("Start failed: %v", errStart)
	}

	waitForAuthUpdateNoDelete(t, queue, authFileName, "tok-0", 3*time.Second)

	for i := 1; i <= 3; i++ {
		nextToken := fmt.Sprintf("tok-%d", i)
		if errWrite := misc.WriteFileAtomic(authPath, authPayload(nextToken), 0o600); errWrite != nil {
			t.Fatalf("atomic replace %d failed: %v", i, errWrite)
		}
		waitForAuthUpdateNoDelete(t, queue, authFileName, nextToken, 3*time.Second)
	}

	// Ensure no trailing delete event was queued for the replaced credential.
	for {
		select {
		case update := <-queue:
			if update.ID == authFileName && update.Action == AuthUpdateActionDelete {
				t.Fatalf("unexpected trailing delete event for %s after atomic replace", authFileName)
			}
		default:
			goto doneDrain
		}
	}
doneDrain:

	w.clientsMutex.RLock()
	current, exists := w.currentAuths[authFileName]
	w.clientsMutex.RUnlock()
	if !exists || current == nil {
		t.Fatalf("expected %s to remain present in currentAuths after atomic replaces", authFileName)
	}
	if gotToken, _ := current.Metadata["access_token"].(string); gotToken != "tok-3" {
		t.Fatalf("expected latest access_token tok-3, got %q", gotToken)
	}
}

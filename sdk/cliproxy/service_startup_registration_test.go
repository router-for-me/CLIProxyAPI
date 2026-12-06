package cliproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("failed to reserve free TCP port: %v", errListen)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if errClose := ln.Close(); errClose != nil {
		t.Fatalf("failed to release reserved TCP port: %v", errClose)
	}
	return port
}

func TestServiceRunRegistersModelsBeforeServing(t *testing.T) {
	claudeModels := registry.GetClaudeModels()
	if len(claudeModels) == 0 || claudeModels[0] == nil || claudeModels[0].ID == "" {
		t.Fatal("expected non-empty static Claude model catalog")
	}
	testModel := claudeModels[0].ID

	tempDir := t.TempDir()
	authDir := filepath.Join(tempDir, "auths")
	if errMkdir := os.MkdirAll(authDir, 0o700); errMkdir != nil {
		t.Fatalf("failed to create auth dir: %v", errMkdir)
	}

	const authFileName = "claude-startup-race-test.json"
	authPath := filepath.Join(authDir, authFileName)
	authPayload := map[string]any{
		"type":          "claude",
		"email":         "startup-race@example.com",
		"access_token":  "test-access-token",
		"refresh_token": "test-refresh-token",
		"expired":       "2099-01-01T00:00:00Z",
	}
	authBytes, errMarshal := json.Marshal(authPayload)
	if errMarshal != nil {
		t.Fatalf("failed to marshal auth fixture: %v", errMarshal)
	}
	if errWrite := os.WriteFile(authPath, authBytes, 0o600); errWrite != nil {
		t.Fatalf("failed to write auth fixture: %v", errWrite)
	}

	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authFileName)
	})

	port := reserveFreeTCPPort(t)
	closedProxyPort := reserveFreeTCPPort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	cfgPath := filepath.Join(tempDir, "config.yaml")
	cfgYAML := fmt.Sprintf("host: 127.0.0.1\nport: %d\nauth-dir: %s\nproxy-url: http://127.0.0.1:%d\napi-keys:\n  - test-api-key\n", port, authDir, closedProxyPort)
	if errWrite := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); errWrite != nil {
		t.Fatalf("failed to write config: %v", errWrite)
	}
	cfg, errLoad := config.LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatalf("failed to load config: %v", errLoad)
	}

	var watcherCreated atomic.Bool
	var serverListeningBeforeWatcher atomic.Bool
	afterStartDone := make(chan error, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(cfgPath).
		WithLocalManagementPassword("").
		WithWatcherFactory(func(configPath, dir string, reload func(*config.Config)) (*WatcherWrapper, error) {
			watcherCreated.Store(true)
			if conn, errDial := net.DialTimeout("tcp", addr, 100*time.Millisecond); errDial == nil {
				_ = conn.Close()
				serverListeningBeforeWatcher.Store(true)
			}
			return defaultWatcherFactory(configPath, dir, reload)
		}).
		WithHooks(Hooks{
			OnAfterStart: func(_ *Service) {
				defer cancel()
				client := &http.Client{Timeout: 2 * time.Second}

				if !watcherCreated.Load() {
					afterStartDone <- fmt.Errorf("OnAfterStart ran before watcher and initial model registration")
					return
				}

				req, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("http://%s/v1/models", addr), nil)
				if errReq != nil {
					afterStartDone <- errReq
					return
				}
				req.Header.Set("Authorization", "Bearer test-api-key")
				resp, errDo := client.Do(req)
				if errDo != nil {
					afterStartDone <- fmt.Errorf("GET /v1/models failed: %w", errDo)
					return
				}
				body, errRead := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if errRead != nil {
					afterStartDone <- errRead
					return
				}
				if resp.StatusCode != http.StatusOK {
					afterStartDone <- fmt.Errorf("GET /v1/models status = %d, body = %s", resp.StatusCode, string(body))
					return
				}
				if !strings.Contains(string(body), testModel) {
					afterStartDone <- fmt.Errorf("GET /v1/models missing %q immediately after server start: %s", testModel, string(body))
					return
				}

				// Verify routing does not return 400 "unknown provider for model" on the first request.
				msgPayload := fmt.Sprintf(`{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, testModel)
				msgReq, errMsgReq := http.NewRequestWithContext(
					context.Background(),
					http.MethodPost,
					fmt.Sprintf("http://%s/v1/messages", addr),
					bytes.NewBufferString(msgPayload),
				)
				if errMsgReq != nil {
					afterStartDone <- errMsgReq
					return
				}
				msgReq.Header.Set("x-api-key", "test-api-key")
				msgReq.Header.Set("Content-Type", "application/json")
				msgResp, errMsgDo := client.Do(msgReq)
				if errMsgDo == nil {
					msgBody, _ := io.ReadAll(msgResp.Body)
					_ = msgResp.Body.Close()
					if msgResp.StatusCode == http.StatusBadRequest && strings.Contains(string(msgBody), "unknown provider for model") {
						afterStartDone <- fmt.Errorf("first request returned 400 unknown provider for model: %s", string(msgBody))
						return
					}
				}
				afterStartDone <- nil
			},
		}).
		Build()
	if errBuild != nil {
		t.Fatalf("failed to build service: %v", errBuild)
	}

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- svc.Run(ctx)
	}()

	select {
	case errCheck := <-afterStartDone:
		if errCheck != nil {
			t.Fatal(errCheck)
		}
	case errRun := <-runErrCh:
		t.Fatalf("Service.Run exited before OnAfterStart: %v", errRun)
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("timed out waiting for Service.Run startup")
	}

	if serverListeningBeforeWatcher.Load() {
		t.Fatal("HTTP server accepted TCP connections before watcher and initial model registration started")
	}

	select {
	case <-runErrCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Service.Run shutdown")
	}
}

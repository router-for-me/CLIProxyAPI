package auth

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func cloudflareOriginError(status int) *Error {
	return &Error{HTTPStatus: status, Message: fmt.Sprintf(`{"type":"https://developers.cloudflare.com/support/troubleshooting/http-status-codes/cloudflare-5xx-errors/error-%d/","status":%d}`, status, status)}
}

func disableTransientCooldownForTest(t *testing.T) {
	t.Helper()
	previous := int(transientErrorCooldownSeconds.Load())
	SetTransientErrorCooldownSeconds(-1)
	t.Cleanup(func() { SetTransientErrorCooldownSeconds(previous) })
}

func registerCloudflareRetryAuth(t *testing.T, manager *Manager, provider string) (string, string) {
	t.Helper()
	model := "claude-cf-origin-" + uuid.NewString()
	authID := "cf-origin-" + uuid.NewString()
	registry.GetGlobalRegistry().RegisterClient(authID, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: provider}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	return authID, model
}

func TestManager_ShouldRetryAfterError_RetriesCloudflareOriginErrors(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetRetryConfig(1, 0, 0)
	_, model := registerCloudflareRetryAuth(t, m, "claude")

	for _, status := range []int{520, 521, 522, 523, 524, 525, 526} {
		wait, shouldRetry := m.shouldRetryAfterError(cloudflareOriginError(status), 0, []string{"claude"}, model, 0)
		if !shouldRetry || wait != 0 {
			t.Fatalf("status %d retry = (%v, %t), want (0, true)", status, wait, shouldRetry)
		}
		if _, shouldRetry = m.shouldRetryAfterError(cloudflareOriginError(status), 1, []string{"claude"}, model, 0); shouldRetry {
			t.Fatalf("status %d retried after the configured additional round", status)
		}
	}
}

func TestExecuteStreamRetriesCloudflare520OnSingleCredential(t *testing.T) {
	disableTransientCooldownForTest(t)

	manager := NewManager(nil, nil, nil)
	manager.SetRetryConfig(1, 0, 0)
	executor := &transportThenSuccessExecutor{identifier: "claude", fail: cloudflareOriginError(520)}
	manager.RegisterExecutor(executor)
	_, model := registerCloudflareRetryAuth(t, manager, "claude")

	result, errStream := manager.ExecuteStream(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v, want success after a 520 retry", errStream)
	}
	var payload []byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		payload = append(payload, chunk.Payload...)
	}
	if string(payload) != "ok" {
		t.Fatalf("stream payload = %q, want %q", payload, "ok")
	}
	if calls := executor.callCount(); calls != 2 {
		t.Fatalf("executor calls = %d, want 2", calls)
	}
}

func TestExecuteRetriesCloudflare520OnSingleCredential(t *testing.T) {
	disableTransientCooldownForTest(t)

	manager := NewManager(nil, nil, nil)
	manager.SetRetryConfig(1, 0, 0)
	executor := &transportThenSuccessExecutor{identifier: "claude", fail: cloudflareOriginError(520)}
	manager.RegisterExecutor(executor)
	_, model := registerCloudflareRetryAuth(t, manager, "claude")

	resp, errExecute := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v, want success after a 520 retry", errExecute)
	}
	if string(resp.Payload) != "ok" {
		t.Fatalf("Execute() payload = %q, want %q", resp.Payload, "ok")
	}
	if calls := executor.callCount(); calls != 2 {
		t.Fatalf("executor calls = %d, want 2", calls)
	}
}

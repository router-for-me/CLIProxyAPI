package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPluginSchedulerRecoversAfterBadGateway(t *testing.T) {
	withQuotaCooldownEnabled(t)
	const authID = "codex-plugin-scheduler-recovery"
	const model = "codex-plugin-scheduler-recovery-model"

	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	models := registry.GetGlobalRegistry()
	models.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { models.UnregisterClient(authID) })
	if _, err := manager.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) != 1 {
				t.Fatalf("got %d candidates, want one", len(req.Candidates))
			}
			if req.Candidates[0].Status == string(StatusError) {
				return pluginapi.SchedulerPickResponse{}, true, &Error{HTTPStatus: http.StatusServiceUnavailable}
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authID}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	retryAfter := time.Hour
	manager.MarkResult(ctx, Result{
		AuthID: authID, Provider: "codex", Model: model, RetryAfter: &retryAfter,
		Error: &Error{HTTPStatus: http.StatusBadGateway},
	})
	snapshot, ok := manager.GetByID(authID)
	if !ok {
		t.Fatal("auth missing")
	}
	state := existingModelState(snapshot, model)
	if snapshot.Status != StatusError || state == nil || state.NextRetryAfter.IsZero() {
		t.Fatalf("expected a recorded bad gateway and retry deadline, got status %q", snapshot.Status)
	}
	if _, _, _, err := manager.pickNextMixed(ctx, []string{"codex"}, model, cliproxyexecutor.Options{}, nil); err == nil || scheduler.calls != 0 {
		t.Fatalf("active cooldown should block before plugin: error=%v calls=%d", err, scheduler.calls)
	}

	expired := time.Now().Add(-time.Hour)
	snapshot.NextRetryAfter = expired
	state.NextRetryAfter = expired
	if _, err := manager.Update(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	selected, _, _, err := manager.pickNextMixed(ctx, []string{"codex"}, model, cliproxyexecutor.Options{}, nil)
	if err != nil || selected == nil || selected.ID != authID {
		t.Fatalf("eligible auth should be selectable after cooldown: auth=%v error=%v", selected, err)
	}
	if selected.Status != StatusError {
		t.Fatalf("stored failure status must stay available for diagnostics, got %q", selected.Status)
	}

	manager.MarkResult(ctx, Result{
		AuthID: authID, Provider: "codex", Model: model,
		Error: &Error{HTTPStatus: http.StatusTooManyRequests}, CredentialScope: true,
	})
	if _, _, _, err := manager.pickNextMixed(ctx, []string{"codex"}, model, cliproxyexecutor.Options{}, nil); err == nil || scheduler.calls != 1 {
		t.Fatalf("quota should block before plugin: error=%v calls=%d", err, scheduler.calls)
	}

	snapshot.Disabled = true
	snapshot.Status = StatusDisabled
	if _, _, err := manager.availableAuthsForSelector(ctx, manager.Selector(), []*Auth{snapshot}, "codex", model, state.NextRetryAfter.Add(time.Second), false); err == nil {
		t.Fatal("disabled auth should stay ineligible after cooldown")
	}
}

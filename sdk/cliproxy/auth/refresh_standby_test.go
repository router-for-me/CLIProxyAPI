package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestManager_AuthRefreshStandbyHoldsRefresh(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	executor := &countingRefreshExecutor{id: "antigravity"}
	manager.RegisterExecutor(executor)

	auth := &Auth{
		ID:       "standby-auth",
		Provider: "antigravity",
		Metadata: map[string]any{"access_token": "tok", "refresh_token": "ref"},
	}
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	manager.SetConfig(&internalconfig.Config{AuthRefreshStandby: true})
	if manager.shouldRefresh(auth, time.Now()) {
		t.Fatal("shouldRefresh must be false on standby")
	}
	if _, err := manager.refreshAuthForRequest(ctx, auth.ID, "tok"); !errors.Is(err, ErrAuthRefreshStandby) {
		t.Fatalf("request-time refresh error = %v, want ErrAuthRefreshStandby", err)
	}
	if _, err := manager.ForceRefreshAuth(ctx, auth.ID); err == nil {
		t.Fatal("force refresh must be held on standby")
	}
	if got := executor.refreshCalls.Load(); got != 0 {
		t.Fatalf("executor refresh calls on standby = %d, want 0", got)
	}

	manager.SetConfig(&internalconfig.Config{})
	if _, err := manager.refreshAuthForRequest(ctx, auth.ID, ""); err != nil {
		t.Fatalf("refresh after takeover: %v", err)
	}
	if got := executor.refreshCalls.Load(); got != 1 {
		t.Fatalf("executor refresh calls after takeover = %d, want 1", got)
	}
}

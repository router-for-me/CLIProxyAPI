package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const (
	antigravityGenericNotFoundBody = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
	antigravityNotFoundTestModel   = "gemini-3-pro-high"
)

func newAntigravityNotFoundManager(t *testing.T, authID string, cfg *internalconfig.Config) *Manager {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	if cfg != nil {
		manager.SetConfig(cfg)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: antigravityNotFoundTestModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: "antigravity"}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	return manager
}

func markAntigravityNotFound(manager *Manager, authID, model, body string) {
	manager.MarkResult(context.Background(), Result{
		AuthID:   authID,
		Provider: "antigravity",
		Model:    model,
		Success:  false,
		Error:    &Error{HTTPStatus: http.StatusNotFound, Message: body},
	})
}

func antigravityModelCooldown(t *testing.T, manager *Manager, authID, model string, before time.Time) time.Duration {
	t.Helper()
	auth, ok := manager.GetByID(authID)
	if !ok {
		t.Fatalf("auth %q not found", authID)
	}
	state := auth.ModelStates[model]
	if state == nil {
		t.Fatalf("model state %q missing", model)
	}
	if state.NextRetryAfter.IsZero() {
		return 0
	}
	return state.NextRetryAfter.Sub(before)
}

func assertCooldownNear(t *testing.T, got, want time.Duration) {
	t.Helper()
	if got < want-5*time.Second || got > want+5*time.Second {
		t.Fatalf("cooldown = %v, want about %v", got, want)
	}
}

func TestAntigravityTransientNotFoundGetsShortCooldown(t *testing.T) {
	const authID = "ag-transient-404-short"
	manager := newAntigravityNotFoundManager(t, authID, nil)

	before := time.Now()
	markAntigravityNotFound(manager, authID, antigravityNotFoundTestModel, antigravityGenericNotFoundBody)

	assertCooldownNear(t, antigravityModelCooldown(t, manager, authID, antigravityNotFoundTestModel, before), time.Minute)
}

func TestAntigravityTransientNotFoundEscalatesAndCaps(t *testing.T) {
	const authID = "ag-transient-404-escalate"
	manager := newAntigravityNotFoundManager(t, authID, nil)

	want := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, time.Hour}
	for i, wantCooldown := range want {
		before := time.Now()
		markAntigravityNotFound(manager, authID, antigravityNotFoundTestModel, antigravityGenericNotFoundBody)
		got := antigravityModelCooldown(t, manager, authID, antigravityNotFoundTestModel, before)
		if got < wantCooldown-5*time.Second || got > wantCooldown+5*time.Second {
			t.Fatalf("failure %d cooldown = %v, want about %v", i+1, got, wantCooldown)
		}
	}
}

func TestAntigravityTransientNotFoundResetsOnSuccess(t *testing.T) {
	const authID = "ag-transient-404-reset"
	manager := newAntigravityNotFoundManager(t, authID, nil)

	markAntigravityNotFound(manager, authID, antigravityNotFoundTestModel, antigravityGenericNotFoundBody)
	markAntigravityNotFound(manager, authID, antigravityNotFoundTestModel, antigravityGenericNotFoundBody)
	manager.MarkResult(context.Background(), Result{
		AuthID:   authID,
		Provider: "antigravity",
		Model:    antigravityNotFoundTestModel,
		Success:  true,
	})

	before := time.Now()
	markAntigravityNotFound(manager, authID, antigravityNotFoundTestModel, antigravityGenericNotFoundBody)
	assertCooldownNear(t, antigravityModelCooldown(t, manager, authID, antigravityNotFoundTestModel, before), time.Minute)
}

func TestAntigravityNotFoundKeepsLongCooldownWhenNotTransient(t *testing.T) {
	const authID = "ag-transient-404-long"
	manager := newAntigravityNotFoundManager(t, authID, nil)

	tests := []struct {
		name  string
		model string
		body  string
	}{
		{
			name:  "model not listed by credential",
			model: "gemini-unlisted-model",
			body:  antigravityGenericNotFoundBody,
		},
		{
			name:  "explicit model_not_found",
			model: antigravityNotFoundTestModel,
			body:  `{"error":{"code":404,"message":"model_not_found","status":"NOT_FOUND"}}`,
		},
		{
			name:  "other not found message",
			model: antigravityNotFoundTestModel,
			body:  `{"error":{"code":404,"message":"Project not found.","status":"NOT_FOUND"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := time.Now()
			markAntigravityNotFound(manager, authID, tt.model, tt.body)
			assertCooldownNear(t, antigravityModelCooldown(t, manager, authID, tt.model, before), 12*time.Hour)
		})
	}
}

func TestAntigravityTransientNotFoundIgnoresOtherProviders(t *testing.T) {
	const authID = "gemini-cli-404-long"
	manager := NewManager(nil, nil, nil)
	registry.GetGlobalRegistry().RegisterClient(authID, "gemini-cli", []*registry.ModelInfo{{ID: antigravityNotFoundTestModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: "gemini-cli"}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	before := time.Now()
	manager.MarkResult(context.Background(), Result{
		AuthID:   authID,
		Provider: "gemini-cli",
		Model:    antigravityNotFoundTestModel,
		Error:    &Error{HTTPStatus: http.StatusNotFound, Message: antigravityGenericNotFoundBody},
	})

	assertCooldownNear(t, antigravityModelCooldown(t, manager, authID, antigravityNotFoundTestModel, before), 12*time.Hour)
}

func TestAntigravityTransientNotFoundRespectsDisableCooling(t *testing.T) {
	const authID = "ag-transient-404-disabled"
	manager := newAntigravityNotFoundManager(t, authID, &internalconfig.Config{DisableCooling: true})

	markAntigravityNotFound(manager, authID, antigravityNotFoundTestModel, antigravityGenericNotFoundBody)

	auth, ok := manager.GetByID(authID)
	if !ok {
		t.Fatalf("auth %q not found", authID)
	}
	state := auth.ModelStates[antigravityNotFoundTestModel]
	if state == nil {
		t.Fatal("model state missing")
	}
	if !state.NextRetryAfter.IsZero() || state.Unavailable {
		t.Fatalf("disable-cooling state = unavailable %v retry_at %v, want no cooldown", state.Unavailable, state.NextRetryAfter)
	}
}

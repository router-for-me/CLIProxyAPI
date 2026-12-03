package auth

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestHasCodexUltrafastIsConservativeInHome(t *testing.T) {
	m := NewManager(nil, nil, nil)
	_, err := m.Register(WithSkipPersist(context.Background()), &Auth{ID: "promax-home-check", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "promax", "auth_kind": "oauth"}})
	if err != nil {
		t.Fatal(err)
	}
	if !m.HasCodexUltrafast() {
		t.Fatal("local ProMax not detected")
	}
	m.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	if m.HasCodexUltrafast() {
		t.Fatal("Home must not advertise without remote evidence")
	}
}

func TestUltrafastPrefersProMaxAndFallsBack(t *testing.T) {
	model := "ultrafast-" + uuid.NewString()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.RegisterExecutor(&schedulerTestExecutor{provider: "codex"})
	for _, a := range []*Auth{
		{ID: "tier-pro", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "pro", "priority": "10"}, Metadata: map[string]any{"access_token": "test"}},
		{ID: "tier-promax", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "promax"}, Metadata: map[string]any{"access_token": "test"}},
	} {
		if _, err := m.Register(WithSkipPersist(context.Background()), a); err != nil {
			t.Fatal(err)
		}
	}
	registerSchedulerModels(t, "codex", model, "tier-pro", "tier-promax")
	opts := core.Options{Metadata: map[string]any{core.ServiceTierMetadataKey: "ultrafast"}}
	got, _, _, err := m.pickNextMixed(context.Background(), []string{"codex"}, model, opts, nil)
	if err != nil || got == nil || got.ID != "tier-promax" {
		t.Fatalf("pick = %v, %v", got, err)
	}
	got, _, _, err = m.pickNextMixed(context.Background(), []string{"codex"}, model, opts, map[string]struct{}{"tier-promax": {}})
	if err != nil || got == nil || got.ID != "tier-pro" {
		t.Fatalf("fallback pick = %v, %v", got, err)
	}
}

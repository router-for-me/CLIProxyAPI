package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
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

func TestUltrafastMixedPrefersCodexWebsocket(t *testing.T) {
	for _, strategy := range []struct {
		name        string
		newSelector func() Selector
	}{
		{"round-robin", func() Selector { return &RoundRobinSelector{} }},
		{"fill-first", func() Selector { return &FillFirstSelector{} }},
	} {
		t.Run(strategy.name, func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				httpPriority string
				plugin       bool
			}{
				{"same priority", "0", false},
				{"higher HTTP priority", "10", false},
				{"plugin defers to selector", "0", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := core.WithDownstreamWebsocket(context.Background())
					m := NewManager(nil, strategy.newSelector(), nil)
					m.RegisterExecutor(&schedulerTestExecutor{provider: "codex"})
					if tc.plugin {
						m.SetPluginScheduler(&fakePluginScheduler{})
					}
					model := "ultrafast-" + uuid.NewString()
					registerSchedulerModels(t, "codex", model, "a-http", "b-ws")
					for _, a := range []*Auth{
						{ID: "a-http", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "promax", "auth_kind": "oauth", "priority": tc.httpPriority}},
						{ID: "b-ws", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "promax", "auth_kind": "oauth", "websockets": "true"}},
					} {
						if _, err := m.Register(WithSkipPersist(ctx), a); err != nil {
							t.Fatal(err)
						}
					}
					opts := core.Options{Stream: true, Metadata: map[string]any{core.ServiceTierMetadataKey: "ultrafast"}}
					got, _, _, err := m.pickNextMixed(ctx, []string{"codex"}, model, opts, nil)
					if err != nil || got == nil {
						t.Fatalf("no auth selected: %v", err)
					}
					if got.ID != "b-ws" {
						t.Fatalf("selected %q, want WebSocket auth b-ws", got.ID)
					}
				})
			}
		})
	}
}

func TestUltrafastPreservesSchedulerRejection(t *testing.T) {
	const wantBody = `{"error":{"code":"pool_paused","message":"Pool paused"}}`
	for _, path := range []string{"single", "mixed"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			m := NewManager(nil, &RoundRobinSelector{}, nil)
			m.RegisterExecutor(&schedulerTestExecutor{provider: "codex"})
			model := "ultrafast-" + uuid.NewString()
			registerSchedulerModels(t, "codex", model, "tier-promax", "tier-pro")
			for _, plan := range []string{"promax", "pro"} {
				if _, err := m.Register(WithSkipPersist(ctx), &Auth{ID: "tier-" + plan, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": plan, "auth_kind": "oauth"}}); err != nil {
					t.Fatal(err)
				}
			}
			scheduler := &fakePluginScheduler{}
			scheduler.pick = func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
				if len(req.Candidates) == 1 && req.Candidates[0].ID == "tier-promax" {
					return pluginapi.SchedulerPickResponse{
						Handled:                 true,
						Reject:                  true,
						RejectHTTPStatus:        http.StatusTooManyRequests,
						RejectRetryAfterSeconds: 45,
						RejectBody:              json.RawMessage(wantBody),
					}, true, nil
				}
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "tier-pro"}, true, nil
			}
			m.SetPluginScheduler(scheduler)
			opts := core.Options{Metadata: map[string]any{core.ServiceTierMetadataKey: "ultrafast"}}
			var err error
			if path == "single" {
				_, _, err = m.pickNext(ctx, "codex", model, opts, nil)
				err = unwrapSchedulerRejectError(err)
			} else {
				_, err = m.Execute(ctx, []string{"codex"}, core.Request{Model: model}, opts)
			}
			if err == nil || scheduler.calls != 1 {
				t.Fatalf("pick error = %v, scheduler calls = %d, want rejection after one call", err, scheduler.calls)
			}
			if status, retry := statusCodeFromError(err), SafeResponseHeaders(err).Get("Retry-After"); status != http.StatusTooManyRequests || retry != "45" || err.Error() != wantBody {
				t.Fatalf("rejection = status %d, Retry-After %q, body %q", status, retry, err)
			}
		})
	}
}

func TestUltrafastImageGenerationFallback(t *testing.T) {
	for _, allowPro := range []bool{true, false} {
		ctx := WithSkipPersist(context.Background())
		model := "ultrafast-" + uuid.NewString()
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.RegisterExecutor(&schedulerTestExecutor{provider: "codex"})
		pro := &Auth{ID: "image-pro", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "pro", "auth_kind": "oauth"}}
		if allowPro {
			pro.Attributes[AttributeCodexDisableImageGeneration] = "false"
		}
		proMax := &Auth{ID: "image-promax", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "promax", "auth_kind": "oauth"}}
		for _, a := range []*Auth{pro, proMax} {
			if _, err := m.Register(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		registerSchedulerModels(t, "codex", model, pro.ID, proMax.ID)
		opts := core.Options{Metadata: map[string]any{
			core.ServiceTierMetadataKey:                     "ultrafast",
			core.RequireImageGenerationMetadataKey:          true,
			core.GlobalDisableImageGenerationAllMetadataKey: true,
		}}
		got, _, _, err := m.pickNextMixed(ctx, []string{"codex"}, model, opts, nil)
		if allowPro {
			if err != nil || got == nil || got.ID != pro.ID {
				t.Fatalf("expected image-enabled Pro fallback, got %v, %v", got, err)
			}
		} else if !isRequestScopedError(err) || statusCodeFromError(err) != http.StatusNotFound {
			t.Fatalf("expected request-scoped 404 when all credentials disable images, got %v", err)
		}
	}
}

package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestHasCodexUltrafastIsConservativeInHome(t *testing.T) {
	m := NewManager(nil, nil, nil)
	_, err := m.Register(WithSkipPersist(context.Background()), &Auth{ID: "promax-home-check", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "promax", "auth_kind": "oauth"}})
	if err != nil {
		t.Fatal(err)
	}
	registerSchedulerModels(t, "codex", "home-model", "promax-home-check")
	if !m.HasCodexUltrafast("home-model") {
		t.Fatal("local ProMax not detected")
	}
	m.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	if m.HasCodexUltrafast("home-model") {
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
	for _, tc := range []struct {
		name string
		body string
	}{
		{"interactions snake case", `{"generation_config":{"service_tier":"ultrafast"}}`},
		{"interactions camel case", `{"generationConfig":{"serviceTier":"ultrafast"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := core.Options{SourceFormat: translator.FormatInteractions, OriginalRequest: []byte(tc.body)}
			got, _, _, err := m.pickNextMixed(context.Background(), []string{"codex"}, model, opts, nil)
			if err != nil || got == nil {
				t.Fatalf("no auth selected: %v", err)
			}
			if got.ID != "tier-promax" {
				t.Fatalf("selected %q, want tier-promax", got.ID)
			}
		})
	}
}

func TestUltrafastPreservesRetainedSessionBinding(t *testing.T) {
	for _, path := range []string{"single", "mixed"} {
		for _, tc := range []struct {
			name     string
			perModel bool
			proMax   bool
		}{
			{"never with ProMax", false, true},
			{"never without ProMax", false, false},
			{"per-model never with ProMax", true, true},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				ctx := WithSkipPersist(context.Background())
				model := "ultrafast-" + uuid.NewString()
				cfg := SessionAffinityConfig{RebindOn: SessionAffinityRebindOnNever}
				if tc.perModel {
					cfg = SessionAffinityConfig{RebindOn: SessionAffinityRebindOnAny, RebindOnModels: []string{model}}
				}
				selector := NewSessionAffinitySelectorWithConfig(cfg)
				t.Cleanup(selector.Stop)
				m := NewManager(nil, selector, nil)
				m.RegisterExecutor(&schedulerTestExecutor{provider: "codex"})
				pro := &Auth{ID: "retained-tier-pro", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "pro", "auth_kind": "oauth", "priority": "10"}}
				if _, err := m.Register(ctx, pro); err != nil {
					t.Fatal(err)
				}
				registerSchedulerModels(t, "codex", model, pro.ID)
				if tc.proMax {
					proMax := &Auth{ID: "retained-tier-promax", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": "promax", "auth_kind": "oauth"}}
					if _, err := m.Register(ctx, proMax); err != nil {
						t.Fatal(err)
					}
					registerSchedulerModels(t, "codex", model, proMax.ID)
				}
				pick := func(opts core.Options) (*Auth, error) {
					if path == "single" {
						got, _, err := m.pickNext(ctx, "codex", model, opts, nil)
						return got, err
					}
					got, _, _, err := m.pickNextMixed(ctx, []string{"codex"}, model, opts, nil)
					return got, err
				}
				opts := core.Options{Headers: http.Header{"Session-Id": {"bound-ultrafast-session"}}}
				if got, err := pick(opts); err != nil || got == nil || got.ID != pro.ID {
					t.Fatalf("initial pick = %v, %v, want %s", got, err, pro.ID)
				}
				opts.Metadata = map[string]any{core.ServiceTierMetadataKey: "ultrafast"}
				if got, err := pick(opts); err != nil || got == nil || got.ID != pro.ID {
					t.Fatalf("Ultrafast pick for retained session = %v, %v, want %s", got, err, pro.ID)
				}
				if tc.proMax {
					fresh := core.Options{Headers: http.Header{"Session-Id": {"fresh-ultrafast-session"}}, Metadata: map[string]any{core.ServiceTierMetadataKey: "ultrafast"}}
					if got, err := pick(fresh); err != nil || got == nil || got.ID != "retained-tier-promax" {
						t.Fatalf("Ultrafast pick for fresh session = %v, %v, want retained-tier-promax", got, err)
					}
				}
				pro = pro.Clone()
				pro.Disabled = true
				pro.Status = StatusDisabled
				if _, err := m.Update(ctx, pro); err != nil {
					t.Fatal(err)
				}
				var authErr *Error
				if _, err := pick(opts); !errors.As(err, &authErr) || authErr.Code != "session_auth_unavailable" || authErr.HTTPStatus != http.StatusTooManyRequests {
					t.Fatalf("Ultrafast pick for disabled binding error = %v, want 429 session_auth_unavailable", err)
				}
			})
		}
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

func TestUltrafastQuotaBindingAfterRecovery(t *testing.T) {
	for _, path := range []string{"single", "mixed"} {
		t.Run(path, func(t *testing.T) {
			ctx := WithSkipPersist(context.Background())
			model := "ultrafast-" + uuid.NewString()
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{RebindOn: SessionAffinityRebindOnQuota})
			t.Cleanup(selector.Stop)
			m := NewManager(nil, selector, nil)
			m.RegisterExecutor(&schedulerTestExecutor{provider: "codex"})
			for plan, priority := range map[string]string{"pro": "10", "promax": "0"} {
				a := &Auth{ID: model + plan, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"plan_type": plan, "auth_kind": "oauth", "priority": priority}}
				if _, err := m.Register(ctx, a); err != nil {
					t.Fatal(err)
				}
				registerSchedulerModels(t, "codex", model, a.ID)
			}
			pick := func(tier, want string) {
				t.Helper()
				opts := core.Options{Headers: http.Header{"Session-Id": {"quota-session"}}, Metadata: map[string]any{core.ServiceTierMetadataKey: tier}}
				var got *Auth
				var err error
				if path == "single" {
					got, _, err = m.pickNext(ctx, "codex", model, opts, nil)
				} else {
					got, _, _, err = m.pickNextMixed(ctx, []string{"codex"}, model, opts, nil)
				}
				if err != nil || got == nil {
					t.Fatalf("%s pick failed: %v", tier, err)
				}
				if got.ID != model+want {
					t.Fatalf("%s pick = %s, want %s", tier, got.ID, model+want)
				}
			}
			pick("priority", "pro")
			m.MarkResult(ctx, Result{AuthID: model + "pro", Provider: "codex", Model: model, Error: &Error{HTTPStatus: http.StatusBadGateway}})
			pick("ultrafast", "promax")
			m.MarkResult(ctx, Result{AuthID: model + "pro", Provider: "codex", Model: model, Success: true})
			pick("priority", "pro")
		})
	}
}

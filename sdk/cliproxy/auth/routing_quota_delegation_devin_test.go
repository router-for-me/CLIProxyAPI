package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRoutingQuotaPluginDelegationPreservesEligibility(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(fmt.Sprintf("affinity=%v", affinity), func(t *testing.T) { testQuotaPluginDelegation(t, affinity) })
	}
}

func testQuotaPluginDelegation(t *testing.T, affinity bool) {
	for _, delegate := range []string{pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		for _, mixed := range []bool{false, true} {
			for _, excludeHealthy := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/mixed=%v/exclude=%v", delegate, mixed, excludeHealthy), func(t *testing.T) {
					var selector Selector = &EarliestResetSelector{}
					if affinity {
						wrapped := NewSessionAffinitySelector(selector)
						t.Cleanup(wrapped.Stop)
						selector = wrapped
					}
					m := NewManager(nil, selector, nil)
					m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
					m.RegisterExecutor(schedulerTestExecutor{provider: "zcode"})
					now := time.Now()
					zero, healthy := 0.0, 0.5
					ids := []string{"bad/" + t.Name(), "a-later/" + t.Name(), "b-earlier/" + t.Name()}
					for i, id := range ids {
						provider := "codex"
						if mixed && i == 2 {
							provider = "zcode"
						}
						priority, remaining, reset := "0", &healthy, now.Add(time.Hour)
						if i == 0 {
							priority, remaining, reset = "100", &zero, now.Add(5*time.Second)
						} else if i == 1 {
							reset = now.Add(2 * time.Hour)
						}
						a := &Auth{ID: id, Provider: provider, Status: StatusActive, Attributes: map[string]string{"priority": priority}, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: reset, RemainingFraction: remaining}}}}}
						registry.GetGlobalRegistry().RegisterClient(id, provider, []*registry.ModelInfo{{ID: "model"}})
						t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
						if _, err := m.Register(context.Background(), a); err != nil {
							t.Fatal(err)
						}
					}
					excluded := []string(nil)
					if excludeHealthy {
						excluded = ids[1:]
					}
					m.SetPluginScheduler(&fakePluginScheduler{handled: true, resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: delegate, ExcludeCandidates: excluded}})
					for attempt := 0; attempt < 2; attempt++ {
						var got *Auth
						var err error
						if mixed {
							got, _, _, err = m.pickNextMixed(context.Background(), []string{"codex", "zcode"}, "model", cliproxyexecutor.Options{}, nil)
						} else {
							got, _, err = m.pickNext(context.Background(), "codex", "model", cliproxyexecutor.Options{}, nil)
						}
						if excludeHealthy {
							var cooldown *modelCooldownError
							if !errors.As(err, &cooldown) || cooldown.resetIn <= 0 || cooldown.resetIn > 5*time.Second {
								t.Fatalf("delegated quota error=%v", err)
							}
							break
						}
						if err != nil || got == nil {
							t.Fatalf("delegate failed: %v", err)
						}
						want := ids[1]
						if delegate == pluginapi.SchedulerBuiltinRoundRobin && attempt == 1 {
							want = ids[2]
						}
						if got.ID != want {
							t.Fatalf("delegate picked %s want %s", got.ID, want)
						}
					}
				})
			}
		}
	}
}

func TestRoutingQuotaDevinVerificationPreservesSiblingExpiry(t *testing.T) {
	now := time.Now()
	observed := now.Add(-40 * time.Minute)
	zero := 0.0
	a := &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: observed, Windows: []RoutingQuotaWindow{
		{PeriodSeconds: 18000, ResetAt: now.Add(time.Hour), RemainingFraction: &zero, Models: []string{"model-a"}},
		{PeriodSeconds: 604800, ResetAt: now.Add(24 * time.Hour), RemainingFraction: &zero, Models: []string{"model-b"}},
	}}}}
	if !supersedeVerifiedRoutingQuota(context.Background(), a, "model-a", now, now) {
		t.Fatal("verify did not retire model A")
	}
	ctx := context.WithValue(context.Background(), routingQuotaDevinModelCoolingKey{}, true)
	if routingQuotaExhaustedForRequest(ctx, a, now, "model-a") {
		t.Fatal("verified A is still blocked")
	}
	if !routingQuotaExhaustedForRequest(ctx, a, now, "model-b") {
		t.Fatal("verify retired independent B")
	}
	expires := observed.Add(routingQuotaMaxAge)
	if got := routingQuotaRetryAt(ctx, a, now, "model-b"); !got.Equal(expires) {
		t.Fatalf("retry=%v want original expiry %v", got, expires)
	}
	if routingQuotaExhaustedForRequest(ctx, a, expires, "model-b") {
		t.Fatal("verify prolonged sibling exhaustion")
	}
	if got := routingQuotaRetryAt(ctx, a, expires.Add(time.Minute), "model-b"); !got.IsZero() {
		t.Fatalf("expired B retained retry=%v", got)
	}
}

func TestRoutingQuotaPluginDelegationRemainsStrategyLocal(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	m := NewManager(nil, selector, nil)
	m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	zero := 0.0
	bad := &Auth{ID: "bad/" + t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"priority": "100"}, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: time.Now(), Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero}}}}}
	for _, a := range []*Auth{bad, {ID: "healthy/" + t.Name(), Provider: "codex", Status: StatusActive}} {
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	m.SetPluginScheduler(&fakePluginScheduler{handled: true, resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst}})
	got, _, err := m.pickNext(context.Background(), "codex", "", cliproxyexecutor.Options{}, nil)
	if err != nil || got == nil || got.ID != bad.ID {
		t.Fatalf("non-earliest strategy changed eligibility: %v %v", got, err)
	}
}

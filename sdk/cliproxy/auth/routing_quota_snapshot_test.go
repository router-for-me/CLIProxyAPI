package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func genericRoutingAuth(id, provider string, delay time.Duration) *Auth {
	remaining := 0.5
	return &Auth{ID: id, Provider: provider, Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{
		ObservedAt: time.Now(), Windows: []RoutingQuotaWindow{{Name: "Weekly", PeriodSeconds: 604800, ResetAt: time.Now().Add(delay), RemainingFraction: &remaining}},
	}}}
}

func TestEarliestResetAnyQuotaProvider(t *testing.T) {
	for _, provider := range []string{"zcode", "claude", "devin", "new-provider"} {
		for _, path := range []string{"selector", "scheduler"} {
			t.Run(provider+"/"+path, func(t *testing.T) {
				a, b := genericRoutingAuth("a", provider, 72*time.Hour), genericRoutingAuth("b", provider, 24*time.Hour)
				selector := &EarliestResetSelector{}
				scheduler := newSchedulerForTest(selector, a, b)
				var got *Auth
				var err error
				if path == "selector" {
					got, err = selector.Pick(context.Background(), provider, "", cliproxyexecutor.Options{}, []*Auth{a, b})
				} else {
					got, err = scheduler.pickSingle(context.Background(), provider, "", cliproxyexecutor.Options{}, nil)
				}
				if err != nil || got == nil || got.ID != "b" {
					t.Fatalf("got %v, %v", got, err)
				}
			})
		}
	}
}

func TestEarliestResetGenericWindowPolicyAndFallback(t *testing.T) {
	for _, scenario := range []string{"weekly-first", "daily-only", "exhausted-short-window", "stale", "unknown", "priority", "scoped"} {
		t.Run(scenario, func(t *testing.T) {
			a, b := genericRoutingAuth("a", "zcode", 72*time.Hour), genericRoutingAuth("b", "zcode", 24*time.Hour)
			want := []string{"b"}
			model := "requested"
			switch scenario {
			case "weekly-first":
				b.Quota.Routing.Windows[0].PeriodSeconds = 18000
				b.Quota.Routing.Windows[0].ResetAt = time.Now().Add(time.Hour)
				want = []string{"a"}
			case "daily-only":
				a.Quota.Routing.Windows[0].PeriodSeconds = 86400
				b.Quota.Routing.Windows[0].PeriodSeconds = 86400
			case "exhausted-short-window":
				zero := 0.0
				b.Quota.Routing.Windows = append(b.Quota.Routing.Windows, RoutingQuotaWindow{PeriodSeconds: 18000, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero})
				want = []string{"a"}
			case "stale":
				b.Quota.Routing.ObservedAt = time.Now().Add(-routingQuotaMaxAge)
				want = []string{"a"}
			case "unknown":
				a.Quota.Routing = nil
				b.Quota.Routing = nil
				want = []string{"a", "b", "a"}
			case "priority":
				a.Attributes = map[string]string{"priority": "10"}
				want = []string{"a"}
			case "scoped":
				b.Quota.Routing.Windows[0].Models = []string{"other-model"}
				want = []string{"a"}
			}
			scheduler := newSchedulerForTest(&EarliestResetSelector{}, a, b)
			// Empty-model shards do not require model registry fixtures here.
			for _, id := range want {
				got, err := scheduler.pickSingle(context.Background(), "zcode", "", cliproxyexecutor.Options{}, nil)
				if scenario == "scoped" {
					got, err = (&EarliestResetSelector{}).Pick(context.Background(), "zcode", model, cliproxyexecutor.Options{}, []*Auth{a, b})
				}
				if err != nil || got == nil || got.ID != id {
					t.Fatalf("got %v, %v; want %s", got, err, id)
				}
			}
		})
	}
}

func TestRoutingQuotaPluginNormalizationAndClone(t *testing.T) {
	now := time.Now()
	response := pluginapi.QuotaFetchResponse{Summary: []pluginapi.QuotaMetric{{Key: "subscription_period_end", Value: float64(now.Add(time.Hour).Unix()), Format: "date"}}, ServerTimeOffsetMs: 1000, Groups: []pluginapi.QuotaGroup{{Buckets: []pluginapi.QuotaBucket{
		{Window: "Weekly", RemainingFraction: 0.6, ResetTime: now.Add(24 * time.Hour).UTC().Format(time.RFC3339)},
		{Window: "5h", RemainingFraction: 0.8, ResetTime: now.Add(time.Hour).UTC().Format(time.RFC3339)},
		{Window: "MCP", RemainingFraction: 0, ResetTime: now.Add(time.Hour).UTC().Format(time.RFC3339)},
	}}}}
	snapshot := RoutingQuotaFromPlugin(response, now)
	a := &Auth{ID: "plugin", Provider: "zcode", Quota: QuotaState{Routing: snapshot}}
	if got := routingResetForAuth(a, now).at; !got.Equal(time.Unix(now.Add(24*time.Hour).Unix()-1, 0)) {
		t.Fatalf("reset=%v", got)
	}
	if routingQuotaExhausted(a, now) {
		t.Fatal("auxiliary bucket blocked model quota")
	}
	clone := a.Clone()
	*clone.Quota.Routing.Windows[0].RemainingFraction = 0
	if *a.Quota.Routing.Windows[0].RemainingFraction != 0.6 {
		t.Fatal("routing windows share mutable data")
	}
	merged := mergeQuotaObservation(QuotaState{}, a.Quota)
	if merged.Routing == nil {
		t.Fatal("routing observation lost when raw headers are absent")
	}
	a.Quota.ObserveResponseHeadersForProvider("zcode", http.Header{}, now)
	if a.Quota.Routing == nil {
		t.Fatal("unsupported raw headers erased plugin snapshot")
	}
}

func TestRoutingQuotaNativeObservations(t *testing.T) {
	now := time.Now()
	for _, provider := range []string{"claude", "devin"} {
		a := &Auth{Provider: provider, Quota: QuotaState{ObservedAt: now, Signals: map[string]string{}}}
		if provider == "claude" {
			a.Quota.Signals = map[string]string{"Anthropic-Ratelimit-Unified-7d-Reset": fmt.Sprint(now.Add(24 * time.Hour).Unix()), "Anthropic-Ratelimit-Unified-7d-Utilization": "0.5"}
		} else {
			a.Quota.Signals = map[string]string{"weekly_quota_reset_at": now.Add(24 * time.Hour).Format(time.RFC3339), "weekly_quota_remaining_percent": "50%"}
		}
		if routingResetForAuth(a, now).at.IsZero() || routingQuotaExhausted(a, now) {
			t.Fatalf("missing %s quota", provider)
		}
	}
}

type genericQuotaTestSource struct {
	fetch func(context.Context, *Auth) (*RoutingQuotaSnapshot, error)
}

func (*genericQuotaTestSource) QuotaProviderPluginIDs(context.Context) map[string]string {
	return map[string]string{"zcode": "quota-plugin"}
}
func (s *genericQuotaTestSource) FetchRoutingQuotaSnapshot(ctx context.Context, a *Auth) (*RoutingQuotaSnapshot, error) {
	return s.fetch(ctx, a)
}

func TestRoutingQuotaPollsInjectedPluginProvider(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	m.RegisterExecutor(schedulerTestExecutor{provider: "zcode"})
	a, err := m.Register(context.Background(), &Auth{ID: "plugin", Provider: "zcode", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	m.SetRoutingQuotaProvider(&genericQuotaTestSource{fetch: func(context.Context, *Auth) (*RoutingQuotaSnapshot, error) {
		return genericRoutingAuth("a", "zcode", 24*time.Hour).Quota.Routing, nil
	}})
	poller := newRoutingQuotaPoller()
	m.refreshRoutingQuotas(context.Background(), poller, time.Now())
	poller.workers.Wait()
	after, _ := m.GetByID(a.ID)
	if after.Quota.Routing == nil || routingResetForAuth(after, time.Now()).at.IsZero() {
		t.Fatal("plugin quota was not published")
	}
	if _, err := m.Update(context.Background(), &Auth{ID: a.ID, Provider: "zcode", Status: StatusActive, Attributes: map[string]string{"priority": "5"}}); err != nil {
		t.Fatal(err)
	}
	after, _ = m.GetByID(a.ID)
	if after.Quota.Routing == nil {
		t.Fatal("ordinary credential update erased routing quota")
	}
	stale := a.Clone()
	stale.CredentialVersion++
	m.applyRoutingQuotaSnapshot(stale, &RoutingQuotaSnapshot{Denied: true}, time.Now())
	after, _ = m.GetByID(a.ID)
	if after.Quota.Routing.Denied {
		t.Fatal("stale plugin probe changed current credential")
	}
}

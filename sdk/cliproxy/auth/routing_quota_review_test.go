package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func recordRoutingQuota(t *testing.T, m *Manager, id, model, route, pool string, used int, reset time.Time, failed bool) {
	t.Helper()
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, http.Header{
		"X-Codex-Active-Limit":           {pool},
		"X-Codex-Primary-Window-Minutes": {"10080"},
		"X-Codex-Primary-Used-Percent":   {fmt.Sprint(used)},
		"X-Codex-Primary-Reset-At":       {fmt.Sprint(reset.Unix())},
	})
	result := Result{AuthID: id, Provider: "codex", Model: model, RouteModel: route, Success: !failed}
	if failed {
		retry := time.Hour
		result.Error = &Error{HTTPStatus: 429, Message: "model quota exhausted"}
		result.RetryAfter = &retry
	}
	m.MarkResult(ctx, result)
}

func registerRoutingQuotaModels(t *testing.T, m *Manager, auths ...*Auth) {
	t.Helper()
	for _, a := range auths {
		registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "scope-a"}, {ID: "scope-b"}, {ID: "scope-alias"}, {ID: "scope-alias2"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
}

func TestEarliestResetModelScopedQuotaDoesNotBlockSibling(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, affinity := range []bool{false, true} {
		t.Run(fmt.Sprint(affinity), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinity {
				wrapped := NewSessionAffinitySelector(selector)
				t.Cleanup(wrapped.Stop)
				selector = wrapped
			}
			m := NewManager(nil, selector, nil)
			cfg := &internalconfig.Config{}
			cfg.Codex.ModelLevelCooling = true
			m.SetConfig(cfg)
			m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"codex": {{Name: "scope-a", Alias: "scope-alias", Fork: true}}})
			a, b := resetTestAuth("scoped-a-"+t.Name(), 72*time.Hour), resetTestAuth("scoped-b-"+t.Name(), 48*time.Hour)
			registerRoutingQuotaModels(t, m, a, b)
			// The sibling has a different active-limit pool and its own earlier reset.
			recordRoutingQuota(t, m, a.ID, "scope-b", "", "premium", 20, time.Now().Add(12*time.Hour), false)
			for _, model := range []string{"scope-a", "scope-b"} {
				if _, err := m.SelectAuth(context.Background(), "codex", model, cliproxyexecutor.Options{}); err != nil {
					t.Fatal(err)
				}
			}
			recordRoutingQuota(t, m, a.ID, "scope-a", "scope-alias", "spark", 100, time.Now().Add(24*time.Hour), true)
			for _, model := range []string{"scope-a", "scope-alias", "scope-b"} {
				got, err := m.SelectAuth(context.Background(), "codex", model, cliproxyexecutor.Options{})
				want := b.ID
				if model == "scope-b" {
					want = a.ID
				}
				if err != nil || got == nil || got.ID != want {
					t.Fatalf("%s got %v, %v; want %s", model, got, err, want)
				}
			}
			current, _ := m.GetByID(a.ID)
			if current.Quota.observationModel != "scope-a" {
				t.Fatal("lost quota observation scope")
			}
		})
	}
}

func TestEarliestResetPassiveQuotaUpdatesSiblingShards(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, b := resetTestAuth("shared-a-"+t.Name(), 72*time.Hour), resetTestAuth("shared-b-"+t.Name(), 96*time.Hour)
	registerRoutingQuotaModels(t, m, a, b)
	for _, model := range []string{"scope-a", "scope-b"} {
		if _, err := m.SelectAuth(context.Background(), "codex", model, cliproxyexecutor.Options{}); err != nil {
			t.Fatal(err)
		}
	}
	recordRoutingQuota(t, m, a.ID, "scope-a", "", "premium", 20, time.Now().Add(120*time.Hour), false)
	got, err := m.SelectAuth(context.Background(), "codex", "scope-b", cliproxyexecutor.Options{})
	if err != nil || got == nil || got.ID != b.ID {
		t.Fatalf("sibling retained stale reset: %v, %v", got, err)
	}
	recordRoutingQuota(t, m, b.ID, "scope-a", "", "premium", 100, time.Now().Add(96*time.Hour), false)
	got, err = m.SelectAuth(context.Background(), "codex", "scope-b", cliproxyexecutor.Options{})
	if err != nil || got == nil || got.ID != a.ID {
		t.Fatalf("sibling retained stale exhaustion: %v, %v", got, err)
	}
}

func TestRoutingQuotaStalledProbeDoesNotBlockLaterSweeps(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	ids := []string{"stalled-0", "stalled-1", "stalled-2", "stalled-3"}
	for i := 0; i < 8; i++ {
		ids = append(ids, fmt.Sprintf("healthy-%d", i))
	}
	for _, id := range ids {
		if _, err := m.Register(context.Background(), resetTestAuth(id, 24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	poller := newRoutingQuotaPoller()
	defer func() { cancel(); poller.workers.Wait() }()
	stalledStarted, healthyStarted := make(chan struct{}, 8), make(chan struct{}, 32)
	healthyRelease := make(chan struct{})
	var stalledCalls, healthyCalls atomic.Int32
	m.RegisterExecutor(&routingQuotaTestExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, fetch: func(ctx context.Context, a *Auth) (http.Header, error) {
		if strings.HasPrefix(a.ID, "stalled-") {
			stalledCalls.Add(1)
			stalledStarted <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		healthyCalls.Add(1)
		healthyStarted <- struct{}{}
		select {
		case <-healthyRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, errors.New("test probe unavailable")
	}})
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("quota sweep stalled")
		}
	}
	now := time.Now()
	sweepDone := make(chan struct{})
	go func() { m.refreshRoutingQuotas(ctx, poller, now); close(sweepDone) }()
	await(sweepDone)
	done := make([]<-chan struct{}, 0, 8)
	poller.mu.Lock()
	for _, id := range ids[4:] {
		done = append(done, poller.inFlight[id].done)
	}
	poller.mu.Unlock()
	close(healthyRelease)
	for range 4 {
		await(stalledStarted)
	}
	for _, ch := range done {
		await(ch)
		await(healthyStarted)
	}
	m.refreshRoutingQuotas(ctx, poller, now.Add(15*time.Minute))
	for range 8 {
		await(healthyStarted)
	}
	if stalledCalls.Load() != 4 || healthyCalls.Load() != 16 {
		t.Fatalf("probe calls stalled=%d healthy=%d", stalledCalls.Load(), healthyCalls.Load())
	}
}

func TestRoutingQuotaScopeSurvivesObservationMerge(t *testing.T) {
	q := resetTestAuth("scope", 24*time.Hour).Quota
	q.observationModel = "scope-a"
	q.observationRouteModel = "scope-alias"
	merged := mergeQuotaObservation(QuotaState{}, q)
	if merged.observationModel != q.observationModel || merged.observationRouteModel != q.observationRouteModel {
		t.Fatal("scope lost during merge")
	}
	merged.ObserveResponseHeadersForProvider("codex", http.Header{"X-Codex-Allowed": {"true"}}, time.Now())
	if merged.observationModel != "" || merged.observationRouteModel != "" {
		t.Fatal("account probe inherited a model scope")
	}
}

func TestEarliestResetBackgroundProbePreservesModelPool(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(fmt.Sprint(affinity), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinity {
				wrapped := NewSessionAffinitySelector(selector)
				t.Cleanup(wrapped.Stop)
				selector = wrapped
			}
			m := NewManager(nil, selector, nil)
			cfg := &internalconfig.Config{}
			cfg.Codex.ModelLevelCooling = true
			m.SetConfig(cfg)
			a, b := resetTestAuth("probe-a-"+t.Name(), 72*time.Hour), resetTestAuth("probe-b-"+t.Name(), 96*time.Hour)
			registerRoutingQuotaModels(t, m, a, b)
			recordRoutingQuota(t, m, a.ID, "scope-b", "", "spark", 20, time.Now().Add(12*time.Hour), false)
			recordRoutingQuota(t, m, b.ID, "scope-b", "", "spark", 40, time.Now().Add(24*time.Hour), false)
			for _, id := range []string{a.ID, b.ID} {
				base, _ := m.GetByID(id)
				m.applyRoutingQuota(base, http.Header{"X-Codex-Primary-Window-Minutes": {"10080"}, "X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Reset-At": {fmt.Sprint(time.Now().Add(96 * time.Hour).Unix())}}, time.Now())
			}
			got, err := m.SelectAuth(context.Background(), "codex", "scope-b", cliproxyexecutor.Options{})
			if err != nil || got == nil || got.ID != a.ID {
				t.Fatalf("root probe hid usable model pool: %v, %v", got, err)
			}
		})
	}
}

func TestEarliestResetResolvesAllAliasesForScopedQuota(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(fmt.Sprint(affinity), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinity {
				wrapped := NewSessionAffinitySelector(selector)
				t.Cleanup(wrapped.Stop)
				selector = wrapped
			}
			m := NewManager(nil, selector, nil)
			cfg := &internalconfig.Config{}
			cfg.Codex.ModelLevelCooling = true
			m.SetConfig(cfg)
			m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"codex": {{Name: "scope-a", Alias: "scope-alias", Fork: true}, {Name: "scope-a", Alias: "scope-alias2", Fork: true}}})
			a, b := resetTestAuth("aliases-a-"+t.Name(), 72*time.Hour), resetTestAuth("aliases-b-"+t.Name(), 96*time.Hour)
			registerRoutingQuotaModels(t, m, a, b)
			for _, used := range []int{20, 100} {
				recordRoutingQuota(t, m, a.ID, "scope-a", "scope-alias", "spark", used, time.Now().Add(12*time.Hour), false)
				got, err := m.SelectAuth(context.Background(), "codex", "scope-alias2", cliproxyexecutor.Options{})
				want := a.ID
				if used == 100 {
					want = b.ID
				}
				if err != nil || got == nil || got.ID != want {
					t.Fatalf("alias2 used=%d got %v, %v; want %s", used, got, err, want)
				}
			}
		})
	}
}

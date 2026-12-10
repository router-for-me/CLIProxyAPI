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

func TestEarliestResetDevinModelCoolingKeepsUnmeteredSibling(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, affinityEnabled := range []bool{false, true} {
		t.Run(fmt.Sprint(affinityEnabled), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinityEnabled {
				affinity := NewSessionAffinitySelector(selector)
				t.Cleanup(affinity.Stop)
				selector = affinity
			}
			m := NewManager(nil, selector, nil)
			cfg := &internalconfig.Config{}
			cfg.Devin.ModelLevelCooling = true
			m.SetConfig(cfg)
			now := time.Now()
			a := &Auth{ID: "devin-scoped-" + t.Name(), Provider: "devin", Status: StatusActive, Quota: QuotaState{
				ObservedAt: now, Signals: map[string]string{"daily_quota_remaining_percent": "0", "daily_quota_reset_at": now.Add(time.Hour).Format(time.RFC3339)},
			}, ModelStates: map[string]*ModelState{"metered": {
				Status: StatusError, Unavailable: true, NextRetryAfter: now.Add(time.Hour),
				Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)},
			}}}
			registry.GetGlobalRegistry().RegisterClient(a.ID, "devin", []*registry.ModelInfo{{ID: "metered"}, {ID: "unmetered"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			m.RegisterExecutor(schedulerTestExecutor{provider: "devin"})
			if _, err := m.Register(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			if _, err := m.SelectAuth(context.Background(), "devin", "unmetered", cliproxyexecutor.Options{}); err != nil {
				t.Fatalf("unmetered model was blocked by metered refresh quota: %v", err)
			}
			if _, err := m.SelectAuth(context.Background(), "devin", "metered", cliproxyexecutor.Options{}); err == nil {
				t.Fatal("metered model lost its own quota cooldown")
			}
			// Reloading the config must immediately restore account-wide filtering.
			m.SetConfig(&internalconfig.Config{})
			if _, err := m.SelectAuth(context.Background(), "devin", "unmetered", cliproxyexecutor.Options{}); err == nil {
				t.Fatal("account-wide exhaustion was ignored after config reload")
			}
		})
	}
}

func TestEarliestResetSnapshotExhaustionRebindsQuotaAffinity(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, native := range []bool{false, true} {
			t.Run(fmt.Sprintf("mixed=%v/native=%v", mixed, native), func(t *testing.T) {
				affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &EarliestResetSelector{}, RebindOn: SessionAffinityRebindOnQuota})
				t.Cleanup(affinity.Stop)
				m := NewManager(nil, affinity, nil)
				a, b, c := resetTestAuth("rebind-a-"+t.Name(), time.Hour), resetTestAuth("rebind-b-"+t.Name(), 2*time.Hour), resetTestAuth("rebind-c-"+t.Name(), 2*time.Hour)
				registerRoutingQuotaModels(t, m, a, b, c)
				opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "quota-snapshot-session"}}
				pick := func() *Auth {
					t.Helper()
					var a *Auth
					var err error
					if mixed {
						a, _, _, err = m.pickNextMixed(context.Background(), []string{"codex"}, "scope-a", opts, nil)
					} else {
						a, _, err = m.pickNext(context.Background(), "codex", "scope-a", opts, nil)
					}
					if err != nil || a == nil {
						t.Fatalf("pick failed: %v", err)
					}
					return a
				}
				if got := pick(); got.ID != a.ID {
					t.Fatalf("initial binding = %s, want %s", got.ID, a.ID)
				}
				if native {
					recordRoutingQuota(t, m, a.ID, "scope-a", "", "main", 100, time.Now().Add(time.Hour), false)
				} else {
					base, _ := m.GetByID(a.ID)
					zero := 0.0
					m.applyRoutingQuotaSnapshot(base, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero}}}, time.Now())
				}
				replacement := pick()
				if replacement.ID == a.ID {
					t.Fatal("exhausted account remained bound")
				}
				for range 4 {
					if got := pick(); got.ID != replacement.ID {
						t.Fatalf("quota failover did not become sticky: %s then %s", replacement.ID, got.ID)
					}
				}
			})
		}
	}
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

func TestEarliestResetClaudeObservationModelScope(t *testing.T) {
	for _, affinityEnabled := range []bool{false, true} {
		t.Run(fmt.Sprint(affinityEnabled), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinityEnabled {
				a := NewSessionAffinitySelector(selector)
				t.Cleanup(a.Stop)
				selector = a
			}
			m := NewManager(nil, selector, nil)
			cfg := &internalconfig.Config{}
			cfg.Claude.ModelLevelCooling = true
			m.SetConfig(cfg)
			a := &Auth{ID: "claude-scoped-" + t.Name(), Provider: "claude", Status: StatusActive}
			registry.GetGlobalRegistry().RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: "claude-a"}, {ID: "claude-b"}, {ID: "claude-alias"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"claude": {{Name: "claude-a", Alias: "claude-alias", Fork: true}}})
			m.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			if _, err := m.Register(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			ctx := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeaders(ctx, http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(time.Now().Add(time.Hour).Unix())}})
			m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "claude", Model: "claude-a", Success: true})
			for _, model := range []string{"claude-a", "claude-alias", "claude-b"} {
				_, err := m.SelectAuth(context.Background(), "claude", model, cliproxyexecutor.Options{})
				if (err == nil) != (model == "claude-b") {
					t.Fatalf("model=%s err=%v", model, err)
				}
			}
		})
	}
}

func TestEarliestResetCodexIndependentPoolNamespaces(t *testing.T) {
	for _, prefix := range []string{"X-Codex-Bengalfox-", "X-Codex-Additional-GPT-5.3-Codex-Spark-"} {
		for _, sparkExhausted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%v", prefix, sparkExhausted), func(t *testing.T) {
				now := time.Now()
				mainUsed, sparkUsed := "100", "20"
				mainAllowed := "false"
				if sparkExhausted {
					mainUsed, sparkUsed = "20", "100"
					mainAllowed = "true"
				}
				a := &Auth{ID: "pool-a-" + t.Name(), Provider: "codex", Status: StatusActive}
				b := &Auth{ID: "pool-b-" + t.Name(), Provider: "codex", Status: StatusActive}
				headers := http.Header{}
				for key, value := range map[string]string{"X-Codex-Active-Limit": "codex_bengalfox", "X-Codex-Allowed": mainAllowed, "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": mainUsed, "X-Codex-Primary-Reset-At": fmt.Sprint(now.Add(48 * time.Hour).Unix()), prefix + "Limit-Name": "GPT-5.3-Codex-Spark", prefix + "Primary-Window-Minutes": "10080", prefix + "Primary-Used-Percent": sparkUsed, prefix + "Primary-Reset-At": fmt.Sprint(now.Add(time.Hour).Unix())} {
					headers.Set(key, value)
				}
				a.Quota.ObserveResponseHeadersForProvider("codex", headers, now)
				headers.Set("X-Codex-Allowed", "true")
				headers.Set("X-Codex-Primary-Used-Percent", "40")
				headers.Set(prefix+"Primary-Used-Percent", "40")
				headers.Set(prefix+"Primary-Reset-At", fmt.Sprint(now.Add(24*time.Hour).Unix()))
				b.Quota.ObserveResponseHeadersForProvider("codex", headers, now)
				if got := routingResetForAuth(a, now, "gpt-5.3-codex-spark").at; got.Unix() != now.Add(time.Hour).Unix() {
					t.Fatalf("Spark uses wrong reset: %v", got)
				}
				if got := routingQuotaExhausted(a, now, "gpt-5.3-codex-spark"); got != sparkExhausted {
					t.Fatalf("Spark exhaustion=%v want %v", got, sparkExhausted)
				}
				if got := routingQuotaExhausted(a, now, "gpt-6.1-sol"); got == sparkExhausted {
					t.Fatalf("main pool exhaustion=%v; Spark exhaustion=%v", got, sparkExhausted)
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
				for _, a := range []*Auth{a, b} {
					registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-5.3-codex-spark"}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
					if _, err := m.Register(context.Background(), a); err != nil {
						t.Fatal(err)
					}
				}
				want := a.ID
				if sparkExhausted {
					want = b.ID
				}
				for _, selectDirect := range []bool{false, true} {
					var got *Auth
					var err error
					if selectDirect {
						got, err = (&EarliestResetSelector{}).Pick(context.Background(), "codex", "gpt-5.3-codex-spark", cliproxyexecutor.Options{}, []*Auth{a, b})
					} else {
						got, err = m.SelectAuth(context.Background(), "codex", "gpt-5.3-codex-spark", cliproxyexecutor.Options{})
					}
					if err != nil || got == nil || got.ID != want {
						t.Fatalf("direct=%v got=%v err=%v want=%s", selectDirect, got, err, want)
					}
				}
			})
		}
	}
}

func TestEarliestResetExhaustedSnapshotsKeepRetryDeadline(t *testing.T) {
	for _, affinityEnabled := range []bool{false, true} {
		t.Run(fmt.Sprint(affinityEnabled), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinityEnabled {
				a := NewSessionAffinitySelector(selector)
				t.Cleanup(a.Stop)
				selector = a
			}
			m := NewManager(nil, selector, nil)
			a := resetTestAuth("retry-deadline-"+t.Name(), time.Hour)
			registerRoutingQuotaModels(t, m, a)
			now := time.Now()
			zero := 0.0
			base, _ := m.GetByID(a.ID)
			m.applyRoutingQuotaSnapshot(base, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(4 * time.Second), RemainingFraction: &zero}, {PeriodSeconds: 604800, ResetAt: now.Add(8 * time.Second), RemainingFraction: &zero}}}, now)
			for _, mixed := range []bool{false, true} {
				var err error
				if mixed {
					_, _, _, err = m.pickNextMixed(context.Background(), []string{"codex"}, "scope-a", cliproxyexecutor.Options{}, nil)
				} else {
					_, _, err = m.pickNext(context.Background(), "codex", "scope-a", cliproxyexecutor.Options{}, nil)
				}
				var retry *modelCooldownError
				if !errors.As(err, &retry) || retry.resetIn <= 4*time.Second || retry.resetIn > 8*time.Second || !isRequestRetryRoundError(err) {
					t.Fatalf("mixed=%v missing pool retry deadline: %v", mixed, err)
				}
				m.requestRetry.Store(3)
				wait, ok := m.shouldRetryAfterError(err, 0, []string{"codex"}, "scope-a", 30*time.Second)
				if !ok || wait <= 4*time.Second || wait > 8*time.Second {
					t.Fatalf("retry wait=%v allowed=%v", wait, ok)
				}
				if _, ok := m.shouldRetryAfterError(err, 0, []string{"codex"}, "scope-a", time.Second); ok {
					t.Fatal("ignored retry wait ceiling")
				}

			}
			current, _ := m.GetByID(a.ID)
			if current.Quota.Exceeded {
				t.Fatal("snapshot deadline persisted as cooldown")
			}
		})
	}
}

func TestRoutingQuotaUnknownResetIncludesExpiryAndExistingCooldown(t *testing.T) {
	now := time.Now()
	zero := 0.0
	for _, duration := range []time.Duration{3 * time.Second, time.Hour} {
		deadline := now.Add(duration)
		expected := now.Add(routingQuotaMaxAge)
		if deadline.After(expected) {
			expected = deadline
		}
		a := &Auth{ID: "unknown-reset", Provider: "zcode", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero}}}}, ModelStates: map[string]*ModelState{"model": {Unavailable: true, NextRetryAfter: deadline, Quota: QuotaState{Exceeded: true, NextRecoverAt: deadline}}}}
		if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(expected) {
			t.Fatalf("deadline=%v want %v", got, expected)
		}
		candidates := routingQuotaAvailabilityAuths(context.Background(), []*Auth{a}, now, "model")
		if len(candidates) != 1 || !candidates[0].Quota.NextRecoverAt.Equal(expected) {
			t.Fatal("availability deadline ignored snapshot expiry or actual cooldown")
		}
		if !a.ModelStates["model"].NextRetryAfter.Equal(deadline) || a.Quota.Exceeded {
			t.Fatal("quota deadline mutated actual cooldown state")
		}
	}
}

func TestEarliestResetScopedProbeUsesFreshExplicitSidePool(t *testing.T) {
	for _, affinityEnabled := range []bool{false, true} {
		for _, priorObservation := range []bool{false, true} {
			t.Run(fmt.Sprintf("affinity=%v/prior=%v", affinityEnabled, priorObservation), func(t *testing.T) {
				const model = "gpt-5.3-codex-spark"
				const prefix = "X-Codex-Additional-GPT-5.3-Codex-Spark-"
				headers := func(used int, reset time.Time) http.Header {
					h := http.Header{}
					for k, v := range map[string]string{"X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": "100", "X-Codex-Primary-Reset-At": fmt.Sprint(reset.Add(24 * time.Hour).Unix()), prefix + "Limit-Name": "GPT-5.3-Codex-Spark", prefix + "Primary-Window-Minutes": "10080", prefix + "Primary-Used-Percent": fmt.Sprint(used), prefix + "Primary-Reset-At": fmt.Sprint(reset.Unix())} {
						h.Set(k, v)
					}
					return h
				}
				var selector Selector = &EarliestResetSelector{}
				if affinityEnabled {
					a := NewSessionAffinitySelector(selector)
					t.Cleanup(a.Stop)
					selector = a
				}
				m := NewManager(nil, selector, nil)
				cfg := &internalconfig.Config{}
				cfg.Codex.ModelLevelCooling = true
				m.SetConfig(cfg)
				m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"codex": {{Name: model, Alias: "spark-alias", Fork: true}}})
				m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
				now := time.Now()
				a, b := &Auth{ID: "explicit-a-" + t.Name(), Provider: "codex", Status: StatusActive}, &Auth{ID: "explicit-b-" + t.Name(), Provider: "codex", Status: StatusActive}
				for _, a := range []*Auth{a, b} {
					registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}, {ID: "spark-alias"}, {ID: "gpt-6.1-sol"}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
					if priorObservation {
						var quota QuotaState
						quota.ObserveResponseHeadersForProvider("codex", headers(20, now.Add(time.Hour)), now.Add(-time.Minute))
						quota.observationModel = model
						a.ModelStates = map[string]*ModelState{model: {Quota: quota}}
					}
					if _, err := m.Register(context.Background(), a); err != nil {
						t.Fatal(err)
					}
				}
				for _, phase := range []struct {
					used  int
					reset time.Duration
					want  string
				}{{20, 12 * time.Hour, b.ID}, {100, 2 * time.Hour, b.ID}, {20, 2 * time.Hour, a.ID}} {
					for _, candidate := range []*Auth{a, b} {
						base, _ := m.GetByID(candidate.ID)
						used, reset := phase.used, phase.reset
						if candidate.ID == b.ID {
							used, reset = 40, 6*time.Hour
						}
						m.applyRoutingQuota(base, headers(used, now.Add(reset)), time.Now())
					}
					for _, route := range []string{model, "spark-alias"} {
						got, err := m.SelectAuth(context.Background(), "codex", route, cliproxyexecutor.Options{})
						if err != nil || got == nil || got.ID != phase.want {
							t.Fatalf("used=%d route=%s got=%v err=%v want=%s", phase.used, route, got, err, phase.want)
						}
					}
				}
				current, _ := m.GetByID(a.ID)
				if !routingResetForAuth(current, time.Now(), "gpt-6.1-sol").at.IsZero() || routingQuotaExhausted(current, time.Now(), "gpt-6.1-sol") {
					t.Fatal("ambiguous main probe leaked into another model")
				}
				// Explicit side-pool data is also applicable when the main response
				// belongs to a different model, rather than a background probe.
				scoped := current.Clone()
				scoped.Quota.observationModel = "gpt-6.1-sol"
				if got := routingResetForAuth(scoped, time.Now(), model).at; got.Unix() != now.Add(2*time.Hour).Unix() {
					t.Fatalf("explicit side pool hidden by main model scope: %v", got)
				}
				// A later passive observation must still supersede the mapped probe.
				var newer QuotaState
				newer.ObserveResponseHeadersForProvider("codex", headers(100, now.Add(time.Hour)), current.Quota.ObservedAt.Add(time.Nanosecond))
				newer.observationModel = model
				current.ModelStates = map[string]*ModelState{model: {Quota: newer}}
				if !routingQuotaExhausted(current, time.Now(), model) {
					t.Fatal("newer model observation was ignored")
				}
			})
		}
	}
}

func TestEarliestResetPreservesUpstreamImageEligibilityAndQuotaErrors(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		for _, mode := range []string{"ready", "quota", "disabled"} {
			t.Run(fmt.Sprintf("affinity=%v/%s", affinity, mode), func(t *testing.T) {
				var selector Selector = &EarliestResetSelector{}
				if affinity {
					wrapped := NewSessionAffinitySelector(selector)
					t.Cleanup(wrapped.Stop)
					selector = wrapped
				}
				m := NewManager(nil, selector, nil)
				a, b := resetTestAuth("image-a-"+t.Name(), time.Hour), resetTestAuth("image-b-"+t.Name(), 2*time.Hour)
				a.Attributes = map[string]string{AttributeCodexDisableImageGeneration: "true"}
				if mode == "disabled" {
					b.Attributes = map[string]string{AttributeCodexDisableImageGeneration: "true"}
				}
				registerRoutingQuotaModels(t, m, a, b)
				if mode == "quota" {
					zero := 0.0
					base, _ := m.GetByID(b.ID)
					m.applyRoutingQuotaSnapshot(base, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: time.Now().Add(4 * time.Second), RemainingFraction: &zero}}}, time.Now())
				}
				opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequireImageGenerationMetadataKey: true}}
				for _, mixed := range []bool{false, true} {
					var got *Auth
					var err error
					if mixed {
						got, _, _, err = m.pickNextMixed(context.Background(), []string{"codex"}, "scope-a", opts, nil)
					} else {
						got, _, err = m.pickNext(context.Background(), "codex", "scope-a", opts, nil)
					}
					switch mode {
					case "ready":
						if err != nil || got == nil || got.ID != b.ID {
							t.Fatalf("picked image-disabled credential: %v %v", got, err)
						}
					case "quota":
						var cooldown *modelCooldownError
						if !errors.As(err, &cooldown) || cooldown.resetIn <= 0 || cooldown.resetIn > 4*time.Second {
							t.Fatalf("lost quota deadline: %v", err)
						}
					case "disabled":
						if !isRequestScopedError(err) || statusCodeFromError(err) != http.StatusNotFound {
							t.Fatalf("lost upstream image error: %v", err)
						}
					}
				}
			})
		}
	}
}

func TestRoutingQuotaDeniedUsesBlockingWindowsForRetry(t *testing.T) {
	now := time.Now()
	zero, remaining := 0.0, 0.5
	for _, test := range []struct {
		name            string
		primary, weekly *float64
		reset           time.Time
		want            time.Time
	}{
		{"short exhausted", &zero, &remaining, now.Add(5 * time.Second), now.Add(5 * time.Second)},
		{"both exhausted", &zero, &zero, now.Add(5 * time.Second), now.Add(routingQuotaMaxAge)},
		{"denial without usage", nil, nil, now.Add(5 * time.Second), now.Add(routingQuotaMaxAge)},
		{"only unknown usage blocks", &remaining, nil, now.Add(48 * time.Hour), now.Add(routingQuotaMaxAge)},
		{"unknown short reset", &zero, &remaining, time.Time{}, now.Add(routingQuotaMaxAge)},
		{"expired short reset", &zero, &remaining, now.Add(-time.Second), time.Time{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observed := now
			if test.name == "expired short reset" {
				// This denial preceded the reset; a new post-reset denial must block.
				observed = now.Add(-2 * time.Second)
			}
			a := &Auth{Provider: "zcode", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: observed, Denied: true, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: test.reset, RemainingFraction: test.primary}, {PeriodSeconds: 604800, ResetAt: now.Add(24 * time.Hour), RemainingFraction: test.weekly}}}}}
			if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(test.want) {
				t.Fatalf("deadline=%v want %v", got, test.want)
			}
			if test.name == "short exhausted" {
				a.ID = "denied-short-window"
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				m.RegisterExecutor(schedulerTestExecutor{provider: "zcode"})
				registry.GetGlobalRegistry().RegisterClient(a.ID, "zcode", []*registry.ModelInfo{{ID: "model"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
				if _, err := m.Register(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				_, _, err := m.pickNext(context.Background(), "zcode", "model", cliproxyexecutor.Options{}, nil)
				var cooldown *modelCooldownError
				if !errors.As(err, &cooldown) || cooldown.resetIn <= 0 || cooldown.resetIn > 5*time.Second {
					t.Fatalf("wrong reported deadline: %v", err)
				}
				m.SetRetryConfig(2, 30*time.Second, 0)
				if wait, ok := m.shouldRetryAfterError(err, 0, []string{"zcode"}, "model", 30*time.Second); !ok || wait <= 0 || wait > 5*time.Second {
					t.Fatalf("retry wait=%v allowed=%v", wait, ok)
				}
			}

		})
	}
}

func TestEarliestResetClearsObservationsAfterExplicitReset(t *testing.T) {
	for _, provider := range []string{"codex", "zcode"} {
		for _, affinity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/affinity=%v", provider, affinity), func(t *testing.T) {
				var selector Selector = &EarliestResetSelector{}
				if affinity {
					wrapped := NewSessionAffinitySelector(selector)
					t.Cleanup(wrapped.Stop)
					selector = wrapped
				}
				m := NewManager(nil, selector, nil)
				m.RegisterExecutor(schedulerTestExecutor{provider: provider})
				model := "reset-model"
				now := time.Now()
				zero := 0.0
				a := resetTestAuth("explicit-reset-"+t.Name(), time.Hour)
				a.Provider = provider
				a.Quota.ClearObservationSignals()
				if provider == "codex" {
					a.Quota.ObserveResponseHeadersForProvider(provider, http.Header{"X-Codex-Allowed": {"false"}}, now)
				}
				a.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now, Denied: true, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(time.Hour), RemainingFraction: &zero}}}
				a.ModelStates = map[string]*ModelState{model: {Quota: a.Quota}}
				registry.GetGlobalRegistry().RegisterClient(a.ID, provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
				if _, err := m.Register(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				before, _ := m.GetByID(a.ID)
				if _, err := m.SelectAuth(context.Background(), provider, model, cliproxyexecutor.Options{}); err == nil {
					t.Fatal("exhausted credential was usable before reset")
				}
				after, _, err := m.ResetQuota(context.Background(), a.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(after.Quota.Signals) != 0 || len(after.ModelStates[model].Quota.Signals) != 0 || routingQuotaExhausted(after, time.Now(), model) {
					t.Fatal("pre-reset observations survived")
				}
				// Delayed pre-reset probes must not restore stale exhaustion.
				m.applyRoutingQuotaSnapshot(before, before.Quota.Routing, now)
				m.applyRoutingQuota(before, http.Header{"X-Codex-Allowed": {"false"}}, now)
				for _, mixed := range []bool{false, true} {
					var err error
					if mixed {
						_, _, _, err = m.pickNextMixed(context.Background(), []string{provider}, model, cliproxyexecutor.Options{}, nil)
					} else {
						_, _, err = m.pickNext(context.Background(), provider, model, cliproxyexecutor.Options{}, nil)
					}
					if err != nil {
						t.Fatalf("post-reset selection mixed=%v: %v", mixed, err)
					}
				}
				fresh, _ := m.GetByID(a.ID)
				m.applyRoutingQuotaSnapshot(fresh, before.Quota.Routing, time.Now())
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, time.Now(), model) {
					t.Fatal("fresh post-reset observation was ignored")
				}
			})
		}
	}
}

func TestEarliestResetOverloadInspectionHonorsSnapshotExhaustion(t *testing.T) {
	for _, earliest := range []bool{false, true} {
		t.Run(fmt.Sprint(earliest), func(t *testing.T) {
			var selector Selector = &RoundRobinSelector{}
			if earliest {
				selector = &EarliestResetSelector{}
			}
			m := NewManager(nil, selector, nil)
			a, b := resetTestAuth("overload-a-"+t.Name(), time.Hour), resetTestAuth("overload-b-"+t.Name(), 2*time.Hour)
			registerRoutingQuotaModels(t, m, a, b)
			now := time.Now()
			zero := 0.0
			base, _ := m.GetByID(b.ID)
			m.applyRoutingQuotaSnapshot(base, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(5 * time.Second), RemainingFraction: &zero}}}, now)
			hint := 10 * time.Second
			err := customStatusError{code: http.StatusServiceUnavailable, msg: "overloaded", retryAfter: &hint}
			annotated := m.annotateMidStreamOverloadRetryAfterAt(context.Background(), []string{"codex"}, "scope-a", cliproxyexecutor.Options{}, a.ID, err, now)
			var wrapper *poolRetryAfterError
			if !errors.As(annotated, &wrapper) {
				t.Fatalf("missing overload annotation: %v", annotated)
			}
			retry := wrapper.RetryAfter()
			if earliest {
				if retry == nil || *retry <= 0 || *retry > 5*time.Second {
					t.Fatalf("snapshot pool recovery hint lost: %v retry=%v", annotated, retry)
				}
			} else if retry != nil {
				t.Fatalf("round-robin should see usable sibling, retry=%v", retry)
			}
		})
	}
}

func TestEarliestResetUnscopedMainResponseRetainsSparkObservation(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(fmt.Sprint(affinity), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinity {
				wrapped := NewSessionAffinitySelector(selector)
				t.Cleanup(wrapped.Stop)
				selector = wrapped
			}
			m := NewManager(nil, selector, nil)
			m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
			const spark = "gpt-5.3-codex-spark"
			const main = "gpt-6.1-sol"
			a, b := &Auth{ID: "retain-a-" + t.Name(), Provider: "codex", Status: StatusActive}, &Auth{ID: "retain-b-" + t.Name(), Provider: "codex", Status: StatusActive}
			for _, a := range []*Auth{a, b} {
				registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: spark}, {ID: main}, {ID: "main-other"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
				if _, err := m.Register(context.Background(), a); err != nil {
					t.Fatal(err)
				}
			}
			reset := time.Now().Add(time.Hour)
			record := func(id, model string, used int, quotaModels ...string) {
				quotaModel := model
				if len(quotaModels) > 0 {
					quotaModel = quotaModels[0]
				}
				prefix := "X-Codex-"
				if quotaModel == spark {
					prefix = "X-Codex-Bengalfox-"
				}
				h := http.Header{}
				for k, v := range map[string]string{prefix + "Primary-Window-Minutes": "10080", prefix + "Primary-Used-Percent": fmt.Sprint(used), prefix + "Primary-Reset-At": fmt.Sprint(reset.Unix())} {
					h.Set(k, v)
				}
				if quotaModel == spark {
					h.Set(prefix+"Limit-Name", spark)
				}
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeaders(ctx, h)
				m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: model, Success: true})
			}
			record(a.ID, spark, 100)
			record(a.ID, main, 20)
			record(b.ID, spark, 40)
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, time.Now(), spark) || routingResetForAuth(current, time.Now(), spark).at.Unix() != reset.Unix() {
				t.Fatal("main response erased Spark quota")
			}
			got, err := m.SelectAuth(context.Background(), "codex", spark, cliproxyexecutor.Options{})
			if err != nil || got.ID != b.ID {
				t.Fatalf("picked exhausted Spark account: %v %v", got, err)
			}
			record(a.ID, spark, 20)
			current, _ = m.GetByID(a.ID)
			if routingQuotaExhausted(current, time.Now(), spark) {
				t.Fatal("newer Spark response did not supersede old exhaustion")
			}
			record(a.ID, main, 100, spark)
			record(a.ID, "main-other", 20)
			current, _ = m.GetByID(a.ID)
			if !routingQuotaExhausted(current, time.Now(), spark) {
				t.Fatal("explicit Spark pool reported by another model was lost")
			}
			record(a.ID, main, 100)
			record(a.ID, spark, 20)
			current, _ = m.GetByID(a.ID)
			if !routingQuotaExhausted(current, time.Now(), main) {
				t.Fatal("Spark-only response erased main quota")
			}
			got, err = m.SelectAuth(context.Background(), "codex", main, cliproxyexecutor.Options{})
			if err != nil || got == nil || got.ID != b.ID {
				t.Fatalf("picked exhausted main pool: %v %v", got, err)
			}
			record(a.ID, main, 20)
			current, _ = m.GetByID(a.ID)
			if routingQuotaExhausted(current, time.Now(), main) {
				t.Fatal("newer main observation ignored")
			}

		})
	}
}

func TestRoutingBlanketDenialExpiresAtBlockingReset(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	remaining := 0.5
	for _, windows := range [][]RoutingQuotaWindow{
		{{PeriodSeconds: 18000, ResetAt: now.Add(5 * time.Second)}},
		{{PeriodSeconds: 18000, ResetAt: now.Add(5 * time.Second)}, {PeriodSeconds: 604800, ResetAt: now.Add(time.Hour), RemainingFraction: &remaining}},
		{{PeriodSeconds: 18000, ResetAt: now.Add(3 * time.Second)}, {PeriodSeconds: 604800, ResetAt: now.Add(5 * time.Second)}},
	} {
		a := &Auth{Provider: "zcode", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Denied: true, Windows: windows}}}
		if !routingQuotaExhausted(a, now) || !routingQuotaRetryAt(context.Background(), a, now, "model").Equal(now.Add(5*time.Second)) {
			t.Fatal("unexpected initial denial deadline")
		}
		if routingQuotaExhausted(a, now.Add(5*time.Second)) {
			t.Fatal("denial survived its advertised reset")
		}
	}
}

func TestRoutingRelativeResetUsesHeaderReceipt(t *testing.T) {
	received := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-", "X-Codex-Additional-GPT-5.3-Codex-Spark-"} {
		relative, absolute := prefix+"Primary-Reset-After-Seconds", prefix+"Primary-Reset-At"
		h := http.Header{}
		h.Set(relative, "5")
		times := map[string]time.Time{http.CanonicalHeaderKey(relative): received}
		normalized := routingAbsoluteResetHeaders(h, times)
		if normalized.Get(absolute) != fmt.Sprint(received.Add(5*time.Second).Unix()) || h.Get(absolute) != "" {
			t.Fatal("relative reset was not anchored without mutating headers")
		}
		// Stream completion is a minute later; the five-second reset has already passed.
		a := &Auth{Quota: QuotaState{ObservedAt: received.Add(time.Minute), Signals: map[string]string{http.CanonicalHeaderKey(absolute): normalized.Get(absolute), http.CanonicalHeaderKey(relative): "5"}}}
		if codexWindowReset(a, prefix+"Primary-").After(a.Quota.ObservedAt) {
			t.Fatal("completion time postponed the reset")
		}
		h.Set(absolute, fmt.Sprint(received.Add(time.Hour).Unix()))
		times[http.CanonicalHeaderKey(absolute)] = received
		if routingAbsoluteResetHeaders(h, times).Get(absolute) != h.Get(absolute) {
			t.Fatal("explicit absolute reset was overwritten")
		}
		times[http.CanonicalHeaderKey(relative)] = received.Add(time.Second)
		if routingAbsoluteResetHeaders(h, times).Get(absolute) != fmt.Sprint(received.Add(6*time.Second).Unix()) {
			t.Fatal("new relative event failed to replace older absolute reset")
		}
	}
}

func TestRoutingDevinScopedRetryUsesSameSnapshotAsSelection(t *testing.T) {
	now := time.Now()
	zero := 0.0
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	cfg := &internalconfig.Config{}
	cfg.Devin.ModelLevelCooling = true
	m.SetConfig(cfg)
	a := &Auth{Provider: "devin", Status: StatusActive}
	a.Quota.ObservedAt = now
	a.Quota.Signals = map[string]string{"daily_quota_remaining_percent": "100", "daily_quota_reset_at": now.Add(time.Hour).Format(time.RFC3339)}
	a.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now.Add(-time.Second), Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(5 * time.Second), RemainingFraction: &zero, Models: []string{"model"}}}}

	ctx := m.withRoutingQuotaResolver(context.Background())
	if !routingQuotaExhaustedForRequest(ctx, a, now, "model") || !routingQuotaRetryAt(ctx, a, now, "model").Equal(now.Add(5*time.Second)) {
		t.Fatal("selection and retry used different observations")
	}
	if routingQuotaExhaustedForRequest(ctx, a, now, "sibling") {
		t.Fatal("scoped snapshot blocked sibling")
	}
}

func TestEarliestResetOlderStreamCannotReplaceNewerQuota(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a := resetTestAuth("old-stream-quota", time.Hour)
	a.Quota.ClearObservationSignals()
	registerRoutingQuotaModels(t, m, a)
	old := internallogging.WithResponseHeadersHolder(context.Background())
	h := http.Header{"X-Codex-Primary-Window-Minutes": {"10080"}, "X-Codex-Primary-Used-Percent": {"20"}, "X-Codex-Primary-Reset-At": {fmt.Sprint(time.Now().Add(time.Hour).Unix())}}
	internallogging.SetResponseHeadersAt(old, h, time.Now().Add(-2*time.Minute))
	_, received := internallogging.GetResponseHeaderObservations(old)
	oldAt := received["X-Codex-Primary-Used-Percent"]
	newer := internallogging.WithResponseHeadersHolder(context.Background())
	h.Set("X-Codex-Primary-Used-Percent", "100")
	internallogging.SetResponseHeadersAt(newer, h, time.Now().Add(-time.Minute))
	m.MarkResult(newer, Result{AuthID: a.ID, Provider: "codex", Model: "scope-a", Success: true})
	current, _ := m.GetByID(a.ID)
	want := current.Quota.ObservedAt
	if !want.After(oldAt) {
		t.Fatal("fixture did not establish observation ordering")
	}
	m.MarkResult(old, Result{AuthID: a.ID, Provider: "codex", Model: "scope-a", Success: true})
	current, _ = m.GetByID(a.ID)
	if !current.Quota.ObservedAt.Equal(want) || !current.ModelStates["scope-a"].Quota.ObservedAt.Equal(want) || !routingQuotaExhausted(current, time.Now(), "scope-a") {
		t.Fatal("old completion replaced newer quota")
	}
	base, _ := m.GetByID(a.ID)
	m.applyRoutingQuota(base, h, time.Now())
	m.MarkResult(old, Result{AuthID: a.ID, Provider: "codex", Model: "scope-b", Success: true})
	current, _ = m.GetByID(a.ID)
	if !routingQuotaExhausted(current, time.Now(), "scope-b") {
		t.Fatal("old completion replaced probe")
	}
	if _, _, err := m.ResetQuota(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	m.MarkResult(old, Result{AuthID: a.ID, Provider: "codex", Model: "scope-a", Success: true})
	current, _ = m.GetByID(a.ID)
	if len(current.Quota.Signals) != 0 || len(current.ModelStates["scope-a"].Quota.Signals) != 0 {
		t.Fatal("pre-reset stream restored old observations")
	}
}

func TestEarliestResetAPIKeyAliasesUseUpstreamQuotaPool(t *testing.T) {
	for _, cooling := range []bool{false, true} {
		for _, affinity := range []bool{false, true} {
			t.Run(fmt.Sprintf("cooling=%v/affinity=%v", cooling, affinity), func(t *testing.T) {
				const upstream = "gpt-5.3-codex-spark"
				var selector Selector = &EarliestResetSelector{}
				if affinity {
					wrapped := NewSessionAffinitySelector(selector)
					t.Cleanup(wrapped.Stop)
					selector = wrapped
				}
				m := NewManager(nil, selector, nil)
				cfg := &internalconfig.Config{}
				cfg.Codex.ModelLevelCooling = cooling
				cfg.CodexKey = []internalconfig.CodexKey{{APIKey: "a-key", Models: []internalconfig.CodexModel{{Name: upstream, Alias: "fast"}}}, {APIKey: "b-key", Models: []internalconfig.CodexModel{{Name: upstream, Alias: "fast"}}}}
				m.SetConfig(cfg)
				m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
				a, b := &Auth{ID: "alias-a-" + t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key"}}, &Auth{ID: "alias-b-" + t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "b-key"}}
				for _, a := range []*Auth{a, b} {
					registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "fast"}, {ID: upstream}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
					if _, err := m.Register(context.Background(), a); err != nil {
						t.Fatal(err)
					}
				}
				if m.selectionModelForAuth(a, "fast") != "fast" || m.routingQuotaModelForAuth(a, "fast") != upstream {
					t.Fatal("quota and cooldown model keys were not kept separate")
				}
				record := func(id string, used int, reset time.Duration) {
					h := http.Header{"X-Codex-Primary-Window-Minutes": {"10080"}, "X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Reset-At": {fmt.Sprint(time.Now().Add(24 * time.Hour).Unix())}, "X-Codex-Bengalfox-Limit-Name": {upstream}, "X-Codex-Bengalfox-Primary-Window-Minutes": {"10080"}, "X-Codex-Bengalfox-Primary-Used-Percent": {fmt.Sprint(used)}, "X-Codex-Bengalfox-Primary-Reset-At": {fmt.Sprint(time.Now().Add(reset).Unix())}}
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeaders(ctx, h)
					m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: "fast", RouteModel: "fast", Success: true})
				}
				record(b.ID, 40, 8*time.Hour)
				for _, used := range []int{20, 100, 20} {
					record(a.ID, used, time.Hour)
					want := a.ID
					if used == 100 {
						want = b.ID
					}
					for _, mixed := range []bool{false, true} {
						var got *Auth
						var err error
						if mixed {
							got, _, _, err = m.pickNextMixed(context.Background(), []string{"codex"}, "fast(high)", cliproxyexecutor.Options{}, nil)
						} else {
							got, _, err = m.pickNext(context.Background(), "codex", "fast(high)", cliproxyexecutor.Options{}, nil)
						}
						if err != nil || got == nil || got.ID != want {
							t.Fatalf("used=%d mixed=%v got=%v err=%v want=%s", used, mixed, got, err, want)
						}
					}
				}
				retry := 30 * time.Second
				m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "codex", Model: "fast", RouteModel: "fast", Error: &Error{HTTPStatus: 503, Message: "overload"}, RetryAfter: &retry})
				current, _ := m.GetByID(a.ID)
				if m.IsAuthAvailableForModel(current, "fast", time.Now()) {
					t.Fatal("upstream quota lookup bypassed alias cooldown")
				}
			})
		}
	}
}

func TestEarliestResetModelObservationUpdatesSiblingAliasesWhenRootIsNewer(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	cfg := &internalconfig.Config{}
	cfg.Codex.ModelLevelCooling = true
	m.SetConfig(cfg)
	m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"codex": {{Name: "main-pool", Alias: "alias-one", Fork: true}, {Name: "main-pool", Alias: "alias-two", Fork: true}}})
	m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	a, b := &Auth{ID: "alias-propagate-a", Provider: "codex", Status: StatusActive}, &Auth{ID: "alias-propagate-b", Provider: "codex", Status: StatusActive}
	for _, a := range []*Auth{a, b} {
		registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "main-pool"}, {ID: "alias-one"}, {ID: "alias-two"}, {ID: "gpt-5.3-codex-spark"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	contextFor := func(used int, reset time.Duration, at time.Time, spark bool) context.Context {
		prefix := "X-Codex-"
		if spark {
			prefix = "X-Codex-Bengalfox-"
		}
		h := http.Header{}
		for k, v := range map[string]string{prefix + "Primary-Window-Minutes": "10080", prefix + "Primary-Used-Percent": fmt.Sprint(used), prefix + "Primary-Reset-At": fmt.Sprint(now.Add(reset).Unix())} {
			h.Set(k, v)
		}
		if spark {
			h.Set(prefix+"Limit-Name", "gpt-5.3-codex-spark")
		}
		ctx := internallogging.WithResponseHeadersHolder(context.Background())
		internallogging.SetResponseHeadersAt(ctx, h, at)
		return ctx
	}
	m.MarkResult(contextFor(20, time.Hour, now.Add(-3*time.Minute), false), Result{AuthID: a.ID, Provider: "codex", Model: "main-pool", RouteModel: "alias-one", Success: true})
	m.MarkResult(contextFor(40, 8*time.Hour, now.Add(-3*time.Minute), false), Result{AuthID: b.ID, Provider: "codex", Model: "main-pool", Success: true})
	if got, err := m.SelectAuth(context.Background(), "codex", "alias-two", cliproxyexecutor.Options{}); err != nil || got.ID != a.ID {
		t.Fatalf("initial selection: %v %v", got, err)
	}
	oldStream := contextFor(100, time.Hour, now.Add(-2*time.Minute), false)
	m.MarkResult(contextFor(20, time.Hour, now.Add(-time.Minute), true), Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex-spark", Success: true})
	m.MarkResult(oldStream, Result{AuthID: a.ID, Provider: "codex", Model: "main-pool", RouteModel: "alias-one", Success: true})
	if got, err := m.SelectAuth(context.Background(), "codex", "alias-two", cliproxyexecutor.Options{}); err != nil || got.ID != b.ID {
		t.Fatalf("sibling alias kept stale model observation: %v %v", got, err)
	}
	m.MarkResult(contextFor(20, time.Hour, now.Add(-2*time.Minute), false), Result{AuthID: a.ID, Provider: "codex", Model: "main-pool", RouteModel: "alias-one", Success: true})
	if got, err := m.SelectAuth(context.Background(), "codex", "alias-two", cliproxyexecutor.Options{}); err != nil || got.ID != a.ID {
		t.Fatalf("equal-time signal update did not reach sibling alias: %v %v", got, err)
	}

}

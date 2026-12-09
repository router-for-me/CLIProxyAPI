package auth

import (
	"context"
	"fmt"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestEarliestResetAuthoritativeResultQuotaScope(t *testing.T) {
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
			m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"codex": {{Name: "scope-a", Alias: "scope-alias", Fork: true}, {Name: "scope-b", Alias: "scope-a", Fork: true}, {Name: "scope-b", Alias: "scope-alias2", Fork: true}}})
			a := &Auth{ID: "authoritative-" + t.Name(), Provider: "codex", Status: StatusActive}
			registerRoutingQuotaModels(t, m, a)
			recordRoutingQuota(t, m, a.ID, "scope-a", "scope-alias", "main", 100, time.Now().Add(time.Hour), false)
			current, _ := m.GetByID(a.ID)
			if current.Quota.observationModel != "scope-a" {
				t.Fatalf("authoritative scope resolved twice: %q", current.Quota.observationModel)
			}
			if m.IsAuthAvailableForModel(current, "scope-alias", time.Now()) {
				t.Fatal("exhausted authoritative model available")
			}
			if !m.IsAuthAvailableForModel(current, "scope-alias2", time.Now()) {
				t.Fatal("unrelated chained target blocked")
			}
			if _, err := m.SelectAuth(context.Background(), "codex", "scope-alias", cliproxyexecutor.Options{}); err == nil {
				t.Fatal("selected exhausted alias")
			}
			if _, err := m.SelectAuth(context.Background(), "codex", "scope-alias2", cliproxyexecutor.Options{}); err != nil {
				t.Fatalf("blocked unrelated alias: %v", err)
			}
			// Route scope-a resolves to scope-b, while scope-alias resolves to
			// upstream scope-a. A public route must not match an upstream scope.
			recordRoutingQuota(t, m, a.ID, "scope-a", "scope-alias", "main", 20, time.Now().Add(time.Hour), false)
			recordRoutingQuota(t, m, a.ID, "scope-b", "scope-a", "main", 100, time.Now().Add(time.Hour), false)
			current, _ = m.GetByID(a.ID)
			if !m.IsAuthAvailableForModel(current, "scope-alias", time.Now()) {
				t.Fatal("route alias leaked another upstream model's exhaustion")
			}
			raw := current.Clone()
			raw.Quota.routingPools = nil
			if !m.IsAuthAvailableForModel(raw, "scope-alias", time.Now()) {
				t.Fatal("raw route alias matched resolved upstream scope")
			}

			if _, err := m.SelectAuth(context.Background(), "codex", "scope-alias", cliproxyexecutor.Options{}); err != nil {
				t.Fatalf("healthy chained source excluded: %v", err)
			}
			if m.IsAuthAvailableForModel(current, "scope-a", time.Now()) {
				t.Fatal("actual exhausted upstream scope available")
			}

		})
	}
}

func TestEarliestResetExactSuffixAliasRanking(t *testing.T) {
	for _, mode := range []struct{ affinity, apiKey bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		affinity := mode.affinity
		t.Run(fmt.Sprintf("affinity=%v/apikey=%v", affinity, mode.apiKey), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinity {
				wrapped := NewSessionAffinitySelector(selector)
				t.Cleanup(wrapped.Stop)
				selector = wrapped
			}
			m := NewManager(nil, selector, nil)
			m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
			if mode.apiKey {
				cfg := &internalconfig.Config{}
				for _, key := range []string{"a-key", "b-key"} {
					cfg.CodexKey = append(cfg.CodexKey, internalconfig.CodexKey{APIKey: key, Models: []internalconfig.CodexModel{{Name: "gpt-5.3-codex", Alias: "public"}, {Name: "gpt-5.3-codex-spark", Alias: "public(low)"}}})
				}
				m.SetConfig(cfg)
			} else {
				m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"codex": {{Name: "gpt-5.3-codex", Alias: "public", Fork: true}, {Name: "gpt-5.3-codex-spark", Alias: "public(low)", Fork: true}}})
			}
			now := time.Now()
			for i, id := range []string{"suffix-a-" + t.Name(), "suffix-b-" + t.Name()} {
				a := &Auth{ID: id, Provider: "codex", Status: StatusActive}
				if mode.apiKey {
					key := "a-key"
					if i == 1 {
						key = "b-key"
					}
					a.Attributes = map[string]string{"api_key": key}
				}
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "gpt-5.3-codex"}, {ID: "gpt-5.3-codex-spark"}, {ID: "public"}, {ID: "public(low)"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				base, err := m.Register(context.Background(), a)
				if err != nil {
					t.Fatal(err)
				}
				mainReset, sideReset := time.Hour, 8*time.Hour
				if i == 1 {
					mainReset, sideReset = sideReset, mainReset
				}
				headers := poolTestHeaders("X-Codex-", 20, now.Add(mainReset))
				for key, vals := range poolTestHeaders("X-Codex-Bengalfox-", 20, now.Add(sideReset)) {
					headers[key] = vals
				}
				m.applyRoutingQuota(base, headers, now)
			}
			for _, route := range []string{"public(low)", "public", "public(low)"} {
				want := "suffix-a-" + t.Name()
				if route != "public" {
					want = "suffix-b-" + t.Name()
				}
				got, err := m.SelectAuth(context.Background(), "codex", route, cliproxyexecutor.Options{})
				if err != nil || got == nil || got.ID != want {
					t.Fatalf("route=%s got=%v err=%v want=%s", route, got, err, want)
				}
				if mode.apiKey && !affinity {
					got, _, err = m.pickNext(context.Background(), "codex", route, cliproxyexecutor.Options{}, nil)
					if err != nil || got == nil || got.ID != want {
						t.Fatalf("execution scheduler route=%s got=%v err=%v want=%s", route, got, err, want)
					}
				}
				ctx := m.withRoutingQuotaResolver(context.Background())
				got, err = m.scheduler.pickSingleWithStrategy(ctx, "codex", route, cliproxyexecutor.Options{}, nil, schedulerStrategyEarliestReset)
				if err != nil || got == nil || got.ID != want {
					t.Fatalf("scheduler route=%s got=%v err=%v want=%s", route, got, err, want)
				}
				got, _, err = m.scheduler.pickMixedWithStrategy(ctx, []string{"codex", "claude"}, route, cliproxyexecutor.Options{}, nil, schedulerStrategyEarliestReset)
				if err != nil || got == nil || got.ID != want {
					t.Fatalf("mixed scheduler route=%s got=%v err=%v want=%s", route, got, err, want)
				}
			}
		})
	}
}

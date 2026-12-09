package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaRetiresDeniedStatusAfterConfirmedRecovery(t *testing.T) {
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-"} {
		t.Run(prefix, func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			model := "gpt-5.3-codex"
			if prefix != "X-Codex-" {
				model += "-spark"
			}
			denied := poolTestHeaders(prefix, 100, now.Add(-time.Minute))
			denied.Set(prefix+"Allowed", "false")
			denied.Set(prefix+"Limit-Reached", "true")
			for key, vals := range secondaryTestHeaders(prefix, 20, now.Add(24*time.Hour)) {
				denied[key] = vals
			}
			m.applyRoutingQuota(a, denied, now.Add(-2*time.Minute))
			ctx := internallogging.WithResponseHeadersHolder(context.Background())
			healthy := poolTestHeaders(prefix, 20, now.Add(5*time.Hour))
			internallogging.SetResponseHeadersAt(ctx, healthy, now.Add(-time.Minute))
			m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true})
			current, _ := m.GetByID(a.ID)
			if routingQuotaExhausted(current, now, model) {
				t.Fatal("retained status revived denial after successful healthy window")
			}
			restored := &Auth{Provider: "codex", Quota: mergeQuotaObservation(QuotaState{}, current.Quota)}
			if routingQuotaExhausted(restored, now, model) {
				t.Fatal("observation merge lost confirmed recovery")
			}

			// A later probe without boolean fields must not resurrect the retired flag.
			m.applyRoutingQuota(a, healthy, now)
			current, _ = m.GetByID(a.ID)
			if routingQuotaExhausted(current, now, model) {
				t.Fatal("probe resurrected retired denial")
			}
			// A genuinely newer denial still takes effect.
			freshDenied := healthy.Clone()
			freshDenied.Set(prefix+"Allowed", "false")
			m.applyRoutingQuota(a, freshDenied, now.Add(time.Second))
			current, _ = m.GetByID(a.ID)
			if !routingQuotaExhausted(current, now.Add(time.Second), model) {
				t.Fatal("newer denial was ignored")
			}
		})
	}
}

func TestRoutingQuotaSiblingCooldownDoesNotExtendRouteRetry(t *testing.T) {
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
			now := time.Now()
			zero := 0.0
			long := now.Add(time.Hour)
			a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero, ResetAt: now.Add(5 * time.Second), Models: []string{"scope-a"}}}}}, ModelStates: map[string]*ModelState{"scope-a": {Status: StatusActive}, "scope-b": {Status: StatusError, Unavailable: true, NextRetryAfter: long, Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: long}}}}
			updateAggregatedAvailability(a, now)
			if !a.Quota.NextRecoverAt.Equal(long) {
				t.Fatal("fixture did not create sibling aggregate cooldown")
			}
			registerRoutingQuotaModels(t, m, a)
			_, err := m.SelectAuth(context.Background(), "codex", "scope-a", cliproxyexecutor.Options{})
			var cooldown *modelCooldownError
			if !errors.As(err, &cooldown) || cooldown.resetIn <= 0 || cooldown.resetIn > 5*time.Second {
				t.Fatalf("route A inherited sibling cooldown: %v", err)
			}
			_, err = m.SelectAuth(context.Background(), "codex", "scope-b", cliproxyexecutor.Options{})
			if !errors.As(err, &cooldown) || cooldown.resetIn < 50*time.Minute {
				t.Fatalf("route B lost actual cooldown: %v", err)
			}
		})
	}
}

func TestRoutingQuotaDenialRecoveryKeepsUncertainOrExhaustedSiblings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		success      bool
		secondary    int
		unknown, old bool
	}{
		{name: "failed response", secondary: 20},
		{name: "unknown sibling", success: true, secondary: 20, unknown: true},
		{name: "exhausted sibling", success: true, secondary: 100},
		{name: "old successful headers", success: true, secondary: 20, old: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			denied := poolTestHeaders("X-Codex-", 100, now.Add(-time.Minute))
			denied.Set("X-Codex-Allowed", "false")
			for key, vals := range secondaryTestHeaders("X-Codex-", tc.secondary, now.Add(time.Hour)) {
				denied[key] = vals
			}
			if tc.unknown {
				denied.Del("X-Codex-Secondary-Used-Percent")
			}
			if tc.old {
				denied.Set("X-Codex-Primary-Reset-At", fmt.Sprint(now.Add(time.Hour).Unix()))
			}
			m.applyRoutingQuota(a, denied, now.Add(-2*time.Minute))
			ctx := internallogging.WithResponseHeadersHolder(context.Background())
			at := now.Add(-time.Minute)
			if tc.old {
				at = now.Add(-3 * time.Minute)
			}
			internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 20, now.Add(5*time.Hour)), at)
			result := Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex", Success: tc.success}
			if !tc.success {
				result.Error = &Error{HTTPStatus: 503, Message: "unavailable"}
			}
			m.MarkResult(ctx, result)
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, now, "gpt-5.3-codex") {
				t.Fatal("uncertain or exhausted quota was released")
			}
		})
	}
}

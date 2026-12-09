package auth

import (
	"context"
	"fmt"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaMixedModelStateUsesPoolReceipt(t *testing.T) {
	for _, relative := range []bool{false, true} {
		t.Run(fmt.Sprint(relative), func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			turn := internallogging.WithResponseHeadersHolder(context.Background())
			sparkHeaders := poolTestHeaders("X-Codex-Bengalfox-", 20, now.Add(time.Hour))
			if relative {
				sparkHeaders.Del("X-Codex-Bengalfox-Primary-Reset-At")
				sparkHeaders.Set("X-Codex-Bengalfox-Primary-Reset-After-Seconds", "3600")
			}
			internallogging.SetResponseHeadersAt(turn, sparkHeaders, now.Add(-3*time.Minute))
			m.MarkResult(turn, Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex-spark", Success: true})
			m.applyRoutingQuota(a, poolTestHeaders("X-Codex-Bengalfox-", 100, now.Add(time.Hour)), now.Add(-2*time.Minute))
			internallogging.MergeResponseHeaders(turn, poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)))
			m.MarkResult(turn, Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex-spark", Success: true})
			main := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeaders(main, poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)))
			m.MarkResult(main, Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex", Success: true})
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, now, "gpt-5.3-codex-spark") {
				t.Fatal("mixed model-state timestamp revived stale healthy Spark observation")
			}
			selected := routingQuotaAuthForModel(current, "gpt-5.3-codex-spark")
			if selected == nil || !selected.Quota.ObservedAt.Equal(now.Add(-2*time.Minute)) {
				t.Fatal("newest Spark receipt was not selected")
			}
		})
	}
}

func TestRoutingQuotaExactAPIKeyResultScope(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		for _, withRoute := range []bool{false, true} {
			t.Run(fmt.Sprintf("affinity=%v/route=%v", affinity, withRoute), func(t *testing.T) {
				var selector Selector = &EarliestResetSelector{}
				if affinity {
					wrapped := NewSessionAffinitySelector(selector)
					t.Cleanup(wrapped.Stop)
					selector = wrapped
				}
				m := NewManager(nil, selector, nil)
				cfg := &internalconfig.Config{}
				cfg.Codex.ModelLevelCooling = true
				cfg.CodexKey = []internalconfig.CodexKey{{APIKey: "a-key", Models: []internalconfig.CodexModel{{Name: "gpt-5.3-codex", Alias: "public"}, {Name: "gpt-5.4", Alias: "public(low)"}}}}
				m.SetConfig(cfg)
				m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
				a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key"}}
				registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "public"}, {ID: "public(low)"}, {ID: "gpt-5.3-codex"}, {ID: "gpt-5.4"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
				if _, err := m.Register(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeaders(ctx, poolTestHeaders("X-Codex-", 100, time.Now().Add(time.Hour)))
				result := Result{AuthID: a.ID, Provider: "codex", Model: "public(low)", Success: true}
				if withRoute {
					result.RouteModel = "public(low)"
				}
				m.MarkResult(ctx, result)
				current, _ := m.GetByID(a.ID)
				if current.Quota.observationModel != "gpt-5.4" {
					t.Fatalf("scope=%q want gpt-5.4", current.Quota.observationModel)
				}
				if m.IsAuthAvailableForModel(current, "public(low)", time.Now()) {
					t.Fatal("exhausted exact route available")
				}
				if !m.IsAuthAvailableForModel(current, "public", time.Now()) {
					t.Fatal("plain route blocked by exact route's quota")
				}
				if _, err := m.SelectAuth(context.Background(), "codex", "public", cliproxyexecutor.Options{}); err != nil {
					t.Fatalf("plain route not selectable: %v", err)
				}
			})
		}
	}
}

func TestRoutingQuotaPoolReceiptsCloneMergeAndExpiry(t *testing.T) {
	now := time.Now()
	headers := poolTestHeaders("X-Codex-Bengalfox-", 100, now.Add(time.Hour))
	q := QuotaState{}
	q.ObserveResponseHeadersForProvider("codex", headers, now)
	received := make(map[string]time.Time)
	for key := range headers {
		received[key] = now.Add(-routingQuotaMaxAge - time.Minute)
	}
	q.recordCodexPoolReceipts(received)
	cloned := q.Clone()
	cloned.poolObservedAt["X-Codex-Bengalfox-Primary-"] = now
	if q.poolObservedAt["X-Codex-Bengalfox-Primary-"].Equal(now) {
		t.Fatal("clone shared receipt map")
	}
	if samePassiveQuotaObservation(q, cloned) {
		t.Fatal("scheduler ignored changed pool receipts")
	}
	merged := mergeQuotaObservation(QuotaState{}, q)
	delete(merged.poolObservedAt, "X-Codex-Bengalfox-Primary-")
	if len(q.poolObservedAt) != 1 {
		t.Fatal("merge shared receipt map")
	}
	a := &Auth{Provider: "codex", ModelStates: map[string]*ModelState{"gpt-5.3-codex-spark": {Quota: q}}}
	if routingQuotaExhausted(a, now, "gpt-5.3-codex-spark") {
		t.Fatal("aggregate timestamp kept expired model-state pool alive")
	}
	q.ClearObservationSignals()
	if len(q.poolObservedAt) != 0 {
		t.Fatal("clear retained receipt map")
	}
}

func TestRoutingQuotaMixedTurnCannotRevivePreResetPool(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	turn := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(turn, poolTestHeaders("X-Codex-Bengalfox-", 100, now.Add(time.Hour)), now.Add(-3*time.Minute))
	result := Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex-spark", Success: true}
	m.MarkResult(turn, result)
	if _, _, err := m.ResetQuota(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	internallogging.MergeResponseHeaders(turn, poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)))
	m.MarkResult(turn, result)
	current, _ := m.GetByID(a.ID)
	if routingQuotaExhausted(current, time.Now(), "gpt-5.3-codex-spark") {
		t.Fatal("post-reset main event revived pre-reset Spark exhaustion")
	}
	internallogging.MergeResponseHeaders(turn, poolTestHeaders("X-Codex-Bengalfox-", 100, now.Add(time.Hour)))
	m.MarkResult(turn, result)
	current, _ = m.GetByID(a.ID)
	if !routingQuotaExhausted(current, time.Now(), "gpt-5.3-codex-spark") {
		t.Fatal("fresh post-reset Spark observation was ignored")
	}
}

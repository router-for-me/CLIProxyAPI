package auth

import (
	"context"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaSameCredentialUpdateRetainsNativePoolsAndReset(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	spark := poolTestHeaders("X-Codex-Bengalfox-", 100, now.Add(time.Hour))
	m.applyRoutingQuota(a, spark, now.Add(-time.Minute))
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)))
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex", Success: true})
	before, _ := m.GetByID(a.ID)
	updated, err := m.Update(context.Background(), &Auth{ID: a.ID, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key", "priority": "9"}})
	if err != nil {
		t.Fatal(err)
	}
	if !routingQuotaExhausted(updated, time.Now(), "gpt-5.3-codex-spark") {
		t.Fatal("same-credential update erased probed side-pool quota")
	}
	if !samePassiveQuotaObservation(before.Quota, updated.Quota) {
		t.Fatal("same-credential update changed native observations")
	}
	reset, _, err := m.ResetQuota(context.Background(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err = m.Update(context.Background(), &Auth{ID: a.ID, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key", "priority": "10"}})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Quota.routingResetAt.Equal(reset.Quota.routingResetAt) {
		t.Fatal("metadata update erased reset watermark")
	}
	m.applyRoutingQuota(a, spark, now)
	current, _ := m.GetByID(a.ID)
	if routingQuotaExhausted(current, time.Now(), "gpt-5.3-codex-spark") {
		t.Fatal("pre-reset probe revived quota after metadata update")
	}
}

func TestRoutingQuotaSameCredentialUpdatePrefersIncomingOnTie(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	now := time.Now()
	zero, healthy := 0.0, 0.8
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key"}}
	a.Quota.ObserveResponseHeadersForProvider("codex", poolTestHeaders("X-Codex-", 100, now.Add(time.Hour)), now)
	a.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero}}}
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	incoming := &Auth{ID: a.ID, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key", "priority": "9"}}
	incoming.Quota.ObserveResponseHeadersForProvider("codex", poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)), now)
	incoming.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &healthy}}}
	updated, err := m.Update(context.Background(), incoming)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Quota.Signals["X-Codex-Primary-Used-Percent"] != "20" {
		t.Fatal("retention replaced equal-time incoming native observation")
	}
	if updated.Quota.Routing == nil || *updated.Quota.Routing.Windows[0].RemainingFraction != healthy {
		t.Fatal("retention replaced equal-time incoming normalized observation")
	}
}

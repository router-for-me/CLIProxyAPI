package auth

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestRoutingQuotaNormalizedVerifyAcceptsIndependentInflightProbe(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "zcode", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	storedAt := now.Add(-3 * time.Minute)
	probeAt := now.Add(-2 * time.Minute)
	verifiedAt := now.Add(-time.Minute)
	zero, healthy := 0.0, 0.8
	frame := func(b *float64) *RoutingQuotaSnapshot {
		return &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{
			{Name: "A", PeriodSeconds: 18000, ResetAt: now.Add(time.Hour), RemainingFraction: &zero, Models: []string{"model-a"}},
			{Name: "B", PeriodSeconds: 18000, ResetAt: now.Add(2 * time.Hour), RemainingFraction: b, Models: []string{"model-b"}},
		}}
	}
	m.applyRoutingQuotaSnapshot(a, frame(&healthy), storedAt)
	m.mu.Lock()
	if !supersedeVerifiedRoutingQuota(context.Background(), m.auths[a.ID], "model-a", verifiedAt, verifiedAt) {
		m.mu.Unlock()
		t.Fatal("verify did not apply")
	}
	m.mu.Unlock()
	if _, err := m.Update(context.Background(), &Auth{ID: a.ID, Provider: "zcode", Status: StatusActive, Attributes: map[string]string{"priority": "5"}}); err != nil {
		t.Fatal(err)
	}
	m.applyRoutingQuotaSnapshot(a, frame(&zero), probeAt)
	current, _ := m.GetByID(a.ID)
	if routingQuotaExhausted(current, now, "model-a") {
		t.Fatal("pre-verify A observation resurrected exhaustion")
	}
	if !routingQuotaExhausted(current, now, "model-b") {
		t.Fatal("A verification discarded newer independent B exhaustion")
	}
	if current.Quota.Routing.ObservedAt != probeAt {
		t.Fatal("verification replaced vendor frame receipt time")
	}
	m.applyRoutingQuotaSnapshot(a, frame(&zero), now)
	current, _ = m.GetByID(a.ID)
	if !routingQuotaExhausted(current, now, "model-a") {
		t.Fatal("post-verify A observation ignored")
	}
}

func TestRoutingQuotaReconciledDenialExpiryBoundsRetry(t *testing.T) {
	for _, used := range []int{20, 100} {
		t.Run(fmt.Sprint(used), func(t *testing.T) {
			now := time.Now()
			statusAt := now.Add(-routingQuotaMaxAge + time.Second)
			headers := poolTestHeaders("X-Codex-", used, now.Add(time.Hour))
			headers.Set("X-Codex-Allowed", "false")
			receipts := make(map[string]time.Time)
			for key := range headers {
				receipts[key] = now
			}
			receipts["X-Codex-Allowed"] = statusAt
			q := QuotaState{}
			q.ObserveResponseHeadersForProvider("codex", headers, now)
			q.recordCodexPoolReceipts(receipts)
			healthy := 0.5
			q.Routing = &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, ResetAt: now.Add(24 * time.Hour), RemainingFraction: &healthy}}}
			a := &Auth{Provider: "codex", Status: StatusActive, Quota: q}
			if !routingQuotaExhausted(a, now, "gpt-5.3-codex") {
				t.Fatal("denial not active")
			}
			want := now.Add(time.Second)
			if used == 100 {
				want = now.Add(routingQuotaMaxAge)
			}
			if got := routingQuotaRetryAt(context.Background(), a, now, "gpt-5.3-codex"); !got.Equal(want) {
				t.Fatalf("retry=%v want %v", got, want)
			}
			if routingQuotaExhausted(a, want, "gpt-5.3-codex") {
				t.Fatal("still blocked at advertised retry")
			}
		})
	}
}

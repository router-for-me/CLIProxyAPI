package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestRoutingQuotaSameWindowUpdatePreservesDenialBasis(t *testing.T) {
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-", "X-Codex-Additional-Test-"} {
		for _, lateOriginal := range []bool{false, true} {
			for _, normalized := range []bool{false, true} {
				for _, newReset := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/late=%v/plugin=%v/new-reset=%v", prefix, lateOriginal, normalized, newReset), func(t *testing.T) {
						now := time.Now().Truncate(time.Second)
						reset := now.Add(30 * time.Second)
						m := NewManager(nil, &EarliestResetSelector{}, nil)
						a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
						if err != nil {
							t.Fatal(err)
						}
						original := poolTestHeaders(prefix, 20, reset)
						original.Set(prefix+"Limit-Name", "model")
						if !lateOriginal {
							m.applyRoutingQuota(a, original, now.Add(-2*time.Second))
						}
						m.applyRoutingQuota(a, http.Header{prefix + "Allowed": {"false"}, prefix + "Limit-Name": {"model"}}, now.Add(-time.Second))
						update := poolTestHeaders(prefix, 30, now.Add(10*time.Minute))
						update.Set(prefix+"Limit-Name", "model")
						if !newReset {
							update.Del(prefix + "Primary-Reset-At")
						}
						m.applyRoutingQuota(a, update, now)
						if lateOriginal {
							m.applyRoutingQuota(a, original, now.Add(-2*time.Second))
						}
						if normalized {
							healthy := 0.5
							m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{Name: "5h", PeriodSeconds: 18000, RemainingFraction: &healthy, ResetAt: now.Add(time.Hour)}}}, now.Add(-3*time.Second))
						}
						current, _ := m.GetByID(a.ID)
						if !routingQuotaExhausted(current, now, "model") {
							t.Fatal("retained denial lost")
						}
						if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
							t.Fatalf("retry=%v want original reset %v", got, reset)
						}
						if routingQuotaExhausted(current, reset, "model") {
							t.Fatal("same-window update extended denial past original reset")
						}
						verified := current.Clone()
						if !supersedeVerifiedRoutingQuota(context.Background(), verified, "model", now.Add(-500*time.Millisecond), now.Add(time.Second)) || routingQuotaExhausted(verified, now.Add(time.Second), "model") {
							t.Fatal("healthy update incorrectly vetoed verification of an older denial")
						}
					})
				}
			}
		}
	}
}

func TestRoutingQuotaWindowlessDenialKeepsIndependentExpiry(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	m.applyRoutingQuota(a, http.Header{"X-Codex-Allowed": {"false"}}, now.Add(-time.Second))
	m.applyRoutingQuota(a, poolTestHeaders("X-Codex-", 100, now.Add(30*time.Second)), now)
	current, _ := m.GetByID(a.ID)
	want := now.Add(-time.Second).Add(routingQuotaMaxAge)
	if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(want) {
		t.Fatalf("retry=%v want independent denial %v", got, want)
	}
	if !routingQuotaExhausted(current, now.Add(time.Minute), "model") {
		t.Fatal("later exhaustion released windowless denial")
	}
	if routingQuotaExhausted(current, want, "model") {
		t.Fatal("windowless denial outlived TTL")
	}
}

func TestRoutingQuotaDenialBasisCloneAndReset(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	var q QuotaState
	q.retainCodexRoutingPools(poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)), nil, now.Add(-2*time.Second), "", "")
	q.retainCodexRoutingPools(http.Header{"X-Codex-Allowed": {"false"}}, nil, now.Add(-time.Second), "", "")
	before := q.Clone()
	copy := q.Clone()
	pool := copy.routingPools["X-Codex-\x00"]
	if pool.codexDenialBasis == nil || len(pool.codexDenialBasis.Windows) != 1 {
		t.Fatal("denial basis missing")
	}
	pool.codexDenialBasis.Windows[0].ResetAt = now.Add(2 * time.Hour)
	*pool.codexDenialBasis.Windows[0].RemainingFraction = 0
	if !sameRoutingPools(q, before) || sameRoutingPools(q, copy) {
		t.Fatal("denial basis clone is shared or comparison ignores it")
	}
	invalidateResetQuotaObservation(&copy, now)
	copy.retainCodexRoutingPools(poolTestHeaders("X-Codex-", 30, now.Add(3*time.Hour)), nil, now.Add(time.Second), "", "")
	for _, pool := range copy.routingPools {
		if pool.codexDenialBasis != nil {
			t.Fatal("reset retained old denial basis")
		}
	}
}

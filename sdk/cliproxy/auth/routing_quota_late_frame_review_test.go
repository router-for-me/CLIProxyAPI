package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaUsageOnlyErrorPreservesCompleteReset(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-time.Second)
	reset := now.Add(30 * time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 100, reset), old)
	internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}})
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex", Success: true})
	now = time.Now()
	current, _ := m.GetByID(a.ID)
	if got := routingQuotaRetryAt(context.Background(), current, now, "gpt-5.3-codex"); !got.Equal(reset) {
		t.Fatalf("retry=%v want=%v", got, reset)
	}
	if routingQuotaExhausted(current, reset, "gpt-5.3-codex") {
		t.Fatal("complete reset lost to usage-only error")
	}
}
func TestRoutingQuotaHeaderlessVerifySeedsLateProbeBarrier(t *testing.T) {
	m, a, _, _ := quotaVerifyFixture(t, false, true)
	m.mu.Lock()
	m.auths[a.ID].Quota.Routing = nil
	m.mu.Unlock()
	old := time.Now().Add(-time.Minute)
	updated, err := m.VerifyInference(context.Background(), a.ID, "glm-a")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Quota.Routing == nil || len(updated.Quota.Routing.verifiedModels) == 0 {
		t.Fatal("headerless verification did not seed barrier")
	}
	zero := 0.0
	m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero, Models: []string{"glm-a"}}, {PeriodSeconds: 604800, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero, Models: []string{"glm-b"}}}}, old)
	current, _ := m.GetByID(a.ID)
	if !m.IsAuthAvailableForModel(current, "glm-a", time.Now()) {
		t.Fatal("late pre-verification probe resurrected exhaustion")
	}
	if m.IsAuthAvailableForModel(current, "glm-b", time.Now()) {
		t.Fatal("verification suppressed an unverified sibling")
	}
}
func TestRoutingQuotaKnownUsageOrderedSeparatelyFromDenial(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	zero := 0.0
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			reset := now.Add(time.Hour)
			plugin := &RoutingQuotaSnapshot{ObservedAt: now.Add(-20 * time.Minute), Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: reset, RemainingFraction: &zero}}}
			native := &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: reset, RemainingFraction: &zero, observedAt: now.Add(-40 * time.Minute), deniedAt: now.Add(-time.Minute)}}}
			a, b := plugin, native
			if reverse {
				a, b = b, a
			}
			auth := &Auth{Provider: "plugin", Status: StatusActive, Quota: QuotaState{Routing: reconcileRoutingSources(a, b, "model")}}
			want := now.Add(25 * time.Minute)
			if got := routingQuotaRetryAt(context.Background(), auth, now, "model"); !got.Equal(want) {
				t.Fatalf("retry=%v want=%v", got, want)
			}
			if !routingQuotaExhausted(auth, now.Add(6*time.Minute), "model") {
				t.Fatal("newer known usage replaced with older denial-associated usage")
			}
		})
	}
}

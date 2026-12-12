package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestRoutingQuotaSurvivesModelLessCredentialFailure(t *testing.T) {
	for _, provider := range []string{"zcode", "codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now()
			old := now.Add(-time.Minute)
			zero := 0.0
			q := QuotaState{ObservedAt: old, Routing: &RoutingQuotaSnapshot{ObservedAt: old, Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, ResetAt: now.Add(time.Hour), RemainingFraction: &zero}}}, routingResetAt: old.Add(-time.Minute), routingVerifiedAt: map[string]time.Time{"independent": old}}
			q.retainCodexRoutingPools(poolTestHeaders("X-Codex-", 100, now.Add(time.Hour)), nil, old, "", "")
			q.retainRoutingScope("claude", http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}}, old, "independent", "")
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive, Quota: q, ModelStates: map[string]*ModelState{"model": {Status: StatusActive}}})
			if err != nil {
				t.Fatal(err)
			}
			before, _ := m.GetByID(a.ID)
			retry := time.Second
			m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: provider, CredentialScope: true, Error: &Error{HTTPStatus: 503, Message: "unrelated transport failure"}, RetryAfter: &retry})
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, now.Add(5*time.Minute), "model") {
				t.Fatal("short auth failure erased ongoing weekly exclusion")
			}
			if current.Quota.Routing == nil || !sameRoutingPools(before.Quota, current.Quota) || !sameRoutingScopes(before.Quota, current.Quota) || !current.Quota.routingResetAt.Equal(before.Quota.routingResetAt) || len(current.Quota.routingVerifiedAt) != len(before.Quota.routingVerifiedAt) {
				t.Fatal("aggregate isolation erased observation provenance")
			}
		})
	}
}

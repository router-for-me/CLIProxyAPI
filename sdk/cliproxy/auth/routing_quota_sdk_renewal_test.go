package auth

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestRoutingQuotaSDKRenewalPreservesOwnerObservations(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, change := range []string{"token", "new-observation", "replacement"} {
			t.Run(fmt.Sprintf("native=%v/%s", native, change), func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"account_id": "same-account", "refresh_token": "same-grant", "access_token": "old"}})
				if err != nil {
					t.Fatal(err)
				}
				if native {
					m.applyRoutingQuota(a, poolTestHeaders("X-Codex-", 100, now.Add(time.Hour)), now.Add(-time.Minute))
				} else {
					zero := 0.0
					m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(time.Hour), RemainingFraction: &zero}}}, now.Add(-time.Minute))
				}
				incoming := &Auth{ID: a.ID, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"account_id": "same-account", "refresh_token": "same-grant", "access_token": "renewed"}}
				if change == "replacement" {
					incoming.Metadata["account_id"] = "other-account"
				}
				if change == "new-observation" {
					if native {
						incoming.Quota.ObserveResponseHeadersForProvider("codex", poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)), now)
					} else {
						healthy := 0.8
						incoming.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(time.Hour), RemainingFraction: &healthy}}}
					}
				}
				got, err := m.Update(context.Background(), incoming)
				if err != nil {
					t.Fatal(err)
				}
				if blocked := routingQuotaExhausted(got, now, "model"); blocked != (change == "token") {
					t.Fatalf("blocked=%v change=%s", blocked, change)
				}
				if got.CredentialVersion <= a.CredentialVersion {
					t.Fatal("renewal did not advance credential version")
				}
			})
		}
	}
}

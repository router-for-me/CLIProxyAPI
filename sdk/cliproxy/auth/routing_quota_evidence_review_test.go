package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestRoutingQuotaCodexResetOnlyDenial(t *testing.T) {
	for _, retained := range []bool{false, true} {
		t.Run(fmt.Sprint(retained), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			reset := now.Add(30 * time.Second)
			headers := http.Header{"X-Codex-Allowed": {"false"}, "X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
			a := &Auth{Provider: "codex", Status: StatusActive}
			a.Quota.ObserveResponseHeadersForProvider("codex", headers, now)
			if retained {
				a.Quota.retainCodexRoutingPools(headers, nil, now, "", "")
			}
			if !routingQuotaExhausted(a, now, "model") {
				t.Fatal("denial lost")
			}
			if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(reset) {
				t.Fatalf("retry=%v want=%v", got, reset)
			}
			if routingQuotaExhausted(a, reset, "model") {
				t.Fatal("reset-only window did not release denial")
			}
		})
	}
}

func TestRoutingQuotaClaudeHealthyStatusSupersedesPluginUsage(t *testing.T) {
	for _, status := range []string{"allowed", "allowed_warning", ""} {
		for _, newer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/newer=%v", status, newer), func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				zero := 0.0
				a := &Auth{Provider: "claude", Status: StatusActive}
				at := now.Add(-time.Minute)
				if !newer {
					at = now.Add(-3 * time.Minute)
				}
				headers := http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
				if status != "" {
					headers.Set("Anthropic-Ratelimit-Unified-5h-Status", status)
				}
				a.Quota.ObserveResponseHeadersForProvider("claude", headers, at)
				a.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now.Add(-2 * time.Minute), Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero, ResetAt: now.Add(time.Hour)}}}
				if got := routingQuotaExhausted(a, now, "model"); got != (status == "" || !newer) {
					t.Fatalf("exhausted=%v status=%s newer=%v", got, status, newer)
				}
				if status != "" && newer {
					s := routingSnapshotForAuth(a, now, "model")
					if s.Windows[0].RemainingFraction != nil {
						t.Fatal("status fabricated a remaining percentage")
					}
				}
			})
		}
	}
}

func TestRoutingQuotaRefreshIdentityEnrichmentPreservesFreshUsage(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		t.Run(fmt.Sprint(replacement), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			base, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive, Metadata: map[string]any{"api_key": "stable", "account_id": "same-account"}, Quota: QuotaState{ObservedAt: now.Add(-time.Minute), Signals: map[string]string{"daily_quota_remaining_percent": "80%"}}})
			if err != nil {
				t.Fatal(err)
			}
			updated := base.Clone()
			updated.Metadata["org_id"] = "enriched-org"
			if replacement {
				updated.Metadata["account_id"] = "replacement-account"
			}
			updated.Quota.ObservedAt = now
			updated.Quota.Signals["daily_quota_remaining_percent"] = "0%"
			updated.Quota.Signals["daily_quota_reset_at"] = now.Add(time.Hour).Format(time.RFC3339)
			got, err := m.UpdateRefreshedAuth(context.Background(), base, updated)
			if err != nil {
				t.Fatal(err)
			}
			if got.Quota.Signals["daily_quota_remaining_percent"] != "0%" || !routingQuotaExhausted(got, time.Now(), "model") {
				t.Fatal("identity enrichment erased freshly refreshed exhaustion")
			}
		})
	}
}

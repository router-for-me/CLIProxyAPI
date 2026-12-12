package management

import (
	"maps"
	"testing"
)

func TestSubscriptionUsageAvailable(t *testing.T) {
	const claude = "https://api.anthropic.com/api/oauth/usage"
	const codex = "https://chatgpt.com/backend-api/wham/usage"
	for _, tc := range []struct {
		name, provider, endpoint, body string
		want                           map[string]bool
	}{
		{"Codex refill", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":false}}`, map[string]bool{"plan": true}},
		{"Codex still out", "codex", codex, `{"rate_limit":{"allowed":true,"limit_reached":true}}`, nil},
		{"Codex missing limit flag", "codex", codex, `{"rate_limit":{"allowed":true}}`, nil},
		{"Claude scope", "claude", claude, `{"five_hour":{"utilization":100},"seven_day":{"utilization":40},"seven_day_opus":{"utilization":10},"seven_day_sonnet":null,"limits":[]}`, map[string]bool{"7d": true, "7d_opus": true}},
		{"Unrelated endpoint", "claude", codex, `{"seven_day":{"utilization":40}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := subscriptionUsageAvailable(tc.provider, tc.endpoint, []byte(tc.body)); !maps.Equal(got, tc.want) {
				t.Fatalf("available scopes = %v, want %v", got, tc.want)
			}
		})
	}
}

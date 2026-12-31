package antigravity

import "testing"

func TestLoginUpgradeTypeDoesNotUseCreditEnum(t *testing.T) {
	data := map[string]any{"currentTier": map[string]any{"upgradeSubscriptionType": float64(4)}, "paid_tier": map[string]any{"upgrade_subscription_type": "GOOGLE_ONE"}, "wrong": map[string]any{"upgradeSubscriptionType": "GOOGLE_ONE_AI"}}
	if got := loginUpgradeType(data, "currentTier"); got != "GOOGLE_ONE_HELIUM" {
		t.Fatalf("current upgrade = %q", got)
	}
	if got := loginUpgradeType(data, "paidTier", "paid_tier"); got != "GOOGLE_ONE" {
		t.Fatalf("paid upgrade = %q", got)
	}
	if got := loginUpgradeType(data, "wrong"); got != "" {
		t.Fatalf("credit enum parsed as upgrade: %q", got)
	}
}

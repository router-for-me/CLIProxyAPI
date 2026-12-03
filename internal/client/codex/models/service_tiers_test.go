package models

import "testing"

func TestUltrafastCatalogAvailability(t *testing.T) {
	for _, available := range []bool{false, true} {
		response := map[string]any{"models": []map[string]any{{"slug": "gpt-6.1-sol", "service_tiers": []any{map[string]any{"id": "priority"}}}}}
		ApplyUltrafastAvailability(response, available)
		tiers := response["models"].([]map[string]any)[0]["service_tiers"].([]any)
		if got := len(tiers) == 2; got != available {
			t.Fatalf("available=%v, tiers=%v", available, tiers)
		}
	}
}

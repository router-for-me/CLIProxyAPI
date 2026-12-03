package models

import (
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestUltrafastCatalogAvailability(t *testing.T) {
	raw, _ := registry.GetCodexClientModelsSnapshot()
	for _, available := range []bool{false, true} {
		var data codexClientModelsPayload
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		ApplyUltrafastAvailability(map[string]any{"models": data.Models}, available)
		seen := map[string]bool{}
		for _, model := range data.Models {
			slug, _ := model["slug"].(string)
			if slug != "gpt-6.2-sol" && slug != "gpt-5.5" {
				continue
			}
			seen[slug] = true
			found := false
			for _, item := range model["service_tiers"].([]any) {
				tier, _ := item.(map[string]any)
				found = found || tier["id"] == "ultrafast"
			}
			if found != available {
				t.Errorf("%s: service_tiers contains ultrafast = %v, want %v", slug, found, available)
			}
			found = false
			fast := false
			for _, tier := range model["additional_speed_tiers"].([]any) {
				found = found || tier == "ultrafast"
				fast = fast || tier == "fast"
			}
			if found != available || !fast {
				t.Errorf("%s: additional_speed_tiers = %v, want fast and ultrafast availability %v", slug, model["additional_speed_tiers"], available)
			}
		}
		if len(seen) != 2 {
			t.Fatalf("missing catalog models: %v", seen)
		}
	}
}

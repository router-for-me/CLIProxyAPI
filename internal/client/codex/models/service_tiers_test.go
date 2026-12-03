package models

import (
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"testing"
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
				t.Fatalf("%s: available=%v, found=%v", slug, available, found)
			}
		}
		if len(seen) != 2 {
			t.Fatalf("missing catalog models: %v", seen)
		}
	}
}

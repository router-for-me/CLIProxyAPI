package models

import (
	"slices"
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
		for _, model := range data.Models {
			slug, _ := model["slug"].(string)
			hasUltrafast := func() bool {
				tiers, _ := model["service_tiers"].([]any)
				return slices.ContainsFunc(tiers, func(item any) bool {
					tier, _ := item.(map[string]any)
					return tier["id"] == "ultrafast"
				})
			}
			speeds, _ := model["additional_speed_tiers"].([]any)
			wantService := available && hasUltrafast()
			wantSpeed := available && slices.Contains(speeds, "ultrafast")
			wantFast := slices.Contains(speeds, "fast")
			ApplyUltrafastAvailability(map[string]any{"models": []map[string]any{model}}, func(string) bool { return available })
			if got := hasUltrafast(); got != wantService {
				t.Errorf("%s: service_tiers contains ultrafast = %v, want %v", slug, got, wantService)
			}
			speeds, _ = model["additional_speed_tiers"].([]any)
			if slices.Contains(speeds, "ultrafast") != wantSpeed || slices.Contains(speeds, "fast") != wantFast {
				t.Errorf("%s: additional_speed_tiers = %v, want fast=%v ultrafast=%v", slug, speeds, wantFast, wantSpeed)
			}
		}
	}
}

func TestUltrafastCatalogPreservesMissingServiceTiers(t *testing.T) {
	model := map[string]any{"additional_speed_tiers": []any{"fast", "ultrafast"}}
	ApplyUltrafastAvailability(map[string]any{"models": []map[string]any{model}}, nil)
	if _, ok := model["service_tiers"]; ok {
		t.Error("filter added a missing service_tiers field")
	}
	if tiers, ok := model["additional_speed_tiers"].([]any); !ok || !slices.Equal(tiers, []any{"fast"}) {
		t.Errorf("additional_speed_tiers = %v, want [fast]", model["additional_speed_tiers"])
	}
}

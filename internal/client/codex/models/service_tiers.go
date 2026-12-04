package models

import "slices"

// ApplyUltrafastAvailability updates the catalog for eligible Codex models.
func ApplyUltrafastAvailability(response map[string]any, available bool) {
	if available {
		return
	}
	models, _ := response["models"].([]map[string]any)
	for _, model := range models {
		if tiers, ok := model["service_tiers"].([]any); ok {
			filtered := make([]any, 0, len(tiers))
			for _, raw := range tiers {
				tier, _ := raw.(map[string]any)
				if tier["id"] != "ultrafast" {
					filtered = append(filtered, raw)
				}
			}
			model["service_tiers"] = filtered
		}
		if speedTiers, ok := model["additional_speed_tiers"].([]any); ok {
			model["additional_speed_tiers"] = slices.DeleteFunc(slices.Clone(speedTiers), func(tier any) bool {
				return tier == "ultrafast"
			})
		}
	}
}

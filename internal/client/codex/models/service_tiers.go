package models

// ApplyUltrafastAvailability updates the catalog for eligible Codex models.
func ApplyUltrafastAvailability(response map[string]any, available bool) {
	if available {
		return
	}
	models, _ := response["models"].([]map[string]any)
	for _, model := range models {
		tiers, _ := model["service_tiers"].([]any)
		filtered := make([]any, 0, len(tiers)+1)
		for _, raw := range tiers {
			tier, _ := raw.(map[string]any)
			if tier["id"] != "ultrafast" {
				filtered = append(filtered, raw)
			}
		}
		model["service_tiers"] = filtered
	}
}

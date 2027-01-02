package management

import (
	"strings"

	"github.com/MoeForge/moego/json"
)

func subscriptionUsageAvailable(provider, endpoint string, body []byte) map[string]bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		if endpoint != "https://chatgpt.com/backend-api/wham/usage" {
			return nil
		}
		var response struct {
			RateLimit struct {
				Allowed      bool  `json:"allowed"`
				LimitReached *bool `json:"limit_reached"`
			} `json:"rate_limit"`
		}
		if json.Unmarshal(body, &response) == nil && response.RateLimit.Allowed &&
			response.RateLimit.LimitReached != nil && !*response.RateLimit.LimitReached {
			return map[string]bool{"plan": true}
		}
	case "claude":
		if endpoint != "https://api.anthropic.com/api/oauth/usage" {
			return nil
		}
		// Unrelated payload fields can be arrays or strings on this endpoint.
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil {
			return nil
		}
		available := make(map[string]bool)
		for field, raw := range fields {
			window := ""
			switch {
			case field == "five_hour":
				window = "5h"
			case field == "seven_day":
				window = "7d"
			case strings.HasPrefix(field, "seven_day_"):
				window = strings.Replace(field, "seven_day_", "7d_", 1)
			}
			if window == "" {
				continue
			}
			var reading struct {
				Utilization *float64 `json:"utilization"`
			}
			if json.Unmarshal(raw, &reading) == nil && reading.Utilization != nil &&
				*reading.Utilization >= 0 && *reading.Utilization < 100 {
				available[window] = true
			}
		}
		return available
	}
	return nil
}

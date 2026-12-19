package antigravity

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/regexp"
)

var (
	loginProjectIDPattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	loginMetadataIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
)

// ValidLoginProjectID accepts a bare GCP project ID rather than a placeholder.
func ValidLoginProjectID(id string) bool {
	switch id {
	case "default-cli-project", "outside-of-project", "agy-sobi-project":
		return false
	}
	return loginProjectIDPattern.MatchString(id)
}

// HasAICodeScope reports whether the login response explicitly grants auth/aicode.
func HasAICodeScope(scope string) bool {
	return ScopeGrants(scope, AICodeScope)
}

// ScopeGrants reports whether a space-separated OAuth scope string contains want.
func ScopeGrants(scope, want string) bool {
	for _, field := range strings.Fields(scope) {
		if field == want {
			return true
		}
	}
	return false
}

func extractLoginTier(data map[string]any, keys ...string) string {
	for _, key := range keys {
		if tier, ok := data[key].(map[string]any); ok {
			if id, okID := tier["id"].(string); okID && loginMetadataIDPattern.MatchString(id) {
				return id
			}
		}
	}
	return ""
}

func loginTierID(data map[string]any) string {
	if paid := extractLoginTier(data, "paidTier", "paid_tier"); paid != "" {
		return paid
	}
	if current := extractLoginTier(data, "currentTier", "current_tier"); current != "" {
		return current
	}
	for _, key := range []string{"allowedTiers", "allowed_tiers"} {
		tiers, _ := data[key].([]any)
		for _, raw := range tiers {
			tier, _ := raw.(map[string]any)
			isDefault, _ := tier["isDefault"].(bool)
			isDefaultSnake, _ := tier["is_default"].(bool)
			if id, ok := tier["id"].(string); (isDefault || isDefaultSnake) && ok && loginMetadataIDPattern.MatchString(id) {
				return id
			}
		}
	}
	return ""
}

func loginRegion(data map[string]any) string {
	for _, key := range []string{"region", "regionCode", "region_code"} {
		if value, ok := data[key].(string); ok && loginMetadataIDPattern.MatchString(value) {
			return value
		}
	}
	return ""
}

func validateLoginEligibility(data map[string]any, tierID string) error {
	for _, key := range []string{"projectValidationError", "project_validation_error"} {
		if raw := data[key]; raw != nil {
			return fmt.Errorf("antigravity: upstream rejected project validation")
		}
	}
	for _, key := range []string{"ineligibleTiers", "ineligible_tiers"} {
		rawTiers, present := data[key]
		if !present {
			continue
		}
		tiers, ok := rawTiers.([]any)
		if !ok {
			return fmt.Errorf("antigravity: malformed ineligible tier list")
		}
		for _, raw := range tiers {
			tier, _ := raw.(map[string]any)
			id := ""
			for _, field := range []string{"tierId", "tier_id"} {
				if value, hasID := tier[field]; hasID {
					text, okID := value.(string)
					if !okID || !loginMetadataIDPattern.MatchString(text) || (id != "" && text != id) {
						return fmt.Errorf("antigravity: malformed ineligible tier ID")
					}
					id = text
				}
			}
			if tierID == "" || id == "" || strings.EqualFold(id, tierID) {
				return fmt.Errorf("antigravity: upstream rejected account, tier or region eligibility")
			}
			// Only an understood rejection of another tier can be ignored.
			reason := ""
			for _, field := range []string{"reasonCode", "reason_code"} {
				if value, hasReason := tier[field]; hasReason {
					code, _ := value.(string)
					if !knownLoginTierDenialReason(code) || (reason != "" && code != reason) {
						return fmt.Errorf("antigravity: unrecognized ineligible tier reason code")
					}
					reason = code
				}
			}
			if reason == "" {
				return fmt.Errorf("antigravity: missing ineligible tier reason code")
			}
		}
	}
	return nil
}

func knownLoginTierDenialReason(code string) bool {
	switch code {
	case "DASHER_USER", "INELIGIBLE_ACCOUNT", "NON_USER_ACCOUNT", "RESTRICTED_AGE", "RESTRICTED_NETWORK",
		"UNKNOWN_LOCATION", "UNSUPPORTED_CLIENT", "UNSUPPORTED_LOCATION", "VALIDATION_REQUIRED":
		return true
	default:
		return false
	}
}

// loginUpgradeType is informational; it does not grant credit eligibility.
func loginUpgradeType(data map[string]any, tierKeys ...string) string {
	values := []string{"UPGRADE_TYPE_UNSPECIFIED", "GDP", "GOOGLE_ONE", "GDP_HELIUM", "GOOGLE_ONE_HELIUM"}
	for _, key := range tierKeys {
		tier, _ := data[key].(map[string]any)
		for _, field := range []string{"upgradeSubscriptionType", "upgrade_subscription_type"} {
			text := strings.TrimSpace(fmt.Sprint(tier[field]))
			if slices.Contains(values, text) {
				return text
			}
			if i, err := strconv.Atoi(text); err == nil && i >= 0 && i < len(values) {
				return values[i]
			}
		}
	}
	return ""
}

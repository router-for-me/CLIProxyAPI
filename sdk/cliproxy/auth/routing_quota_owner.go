package auth

import "strings"

// Quota observations belong to an upstream account, not a local file path.
// Stable account identity or the same renewal grant permits token rotation.
func routingQuotaOwnerChanged(existing, incoming *Auth, mode updateAuthMode) bool {
	if !strings.EqualFold(existing.Provider, incoming.Provider) {
		return true
	}
	field := func(a *Auth, key string) string {
		if value := strings.TrimSpace(a.Attributes[key]); value != "" {
			return value
		}
		return strings.TrimSpace(authMetadataString(a, key))
	}
	if strings.TrimRight(field(existing, "base_url"), "/") != strings.TrimRight(field(incoming, "base_url"), "/") ||
		field(existing, "api_key") != field(incoming, "api_key") {
		return true
	}
	oldEmail, oldID := extractAuthIdentity(existing)
	newEmail, newID := extractAuthIdentity(incoming)
	known := oldID != "" && newID != ""
	if known {
		if oldID != newID {
			return true
		}
	} else if oldEmail != "" && newEmail != "" {
		if !strings.EqualFold(oldEmail, newEmail) {
			return true
		}
		known = true
	}
	for _, key := range []string{"org_id", "organization_id", "organization_uuid", "project_id", "workspace_id"} {
		old, next := field(existing, key), field(incoming, key)
		if old != next {
			return true
		}
	}
	if known || mode == updateModeRefresh || mode == updateModePrepare {
		return false
	}
	if grant := authRefreshToken(existing); grant != "" && grant == authRefreshToken(incoming) {
		return false
	}
	return CredentialsChanged(existing, incoming)
}

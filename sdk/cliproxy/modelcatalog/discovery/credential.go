package discovery

import (
	"slices"
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Provider returns the provider whose model list can be read with the
// credential: an enabled Claude or Codex OAuth credential with an access token.
func Provider(auth *coreauth.Auth) (string, bool) {
	if auth == nil || auth.Disabled || strings.TrimSpace(auth.ID) == "" {
		return "", false
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if provider != "claude" && provider != "codex" {
		return "", false
	}
	if auth.AuthKind() != coreauth.AuthKindOAuth || strings.TrimSpace(auth.Attributes["api_key"]) != "" {
		return "", false
	}
	if accessToken(auth) == "" {
		return "", false
	}
	return provider, true
}

// CredentialKey identifies what a credential's models are read for: the
// credential, its provider, and the account, organization, and plan it signs in
// with. Codex logins name the account in account_id, and Claude logins in
// account_uuid and organization_uuid. The key also holds the credential's own
// address and header overrides, which Fetch applies and which can name another
// workspace. A token refresh keeps the key. A credential replaced in place by
// another account's or another provider's login, or pointed at another workspace
// or address, gets a new key, so nothing read for the previous one applies to it.
func CredentialKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	parts := []string{auth.ID, strings.ToLower(strings.TrimSpace(auth.Provider))}
	for _, field := range []string{"email", "account_id", "account_uuid", "organization_uuid"} {
		value, _ := auth.Metadata[field].(string)
		parts = append(parts, strings.ToLower(strings.TrimSpace(value)))
	}
	parts = append(parts, Plan(auth))
	var overrides []string
	for name, value := range auth.Attributes {
		if name == "base_url" || strings.HasPrefix(name, "header:") {
			overrides = append(overrides, name+"="+strings.TrimSpace(value))
		}
	}
	slices.Sort(overrides)
	return strings.Join(append(parts, overrides...), "\x00")
}

// Plan returns the credential's subscription plan, or "" when it names none.
func Plan(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(auth.Attributes["plan_type"]))
}

func accessToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	token, _ := auth.Metadata["access_token"].(string)
	return strings.TrimSpace(token)
}

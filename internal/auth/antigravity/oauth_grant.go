package antigravity

import (
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// TerminalOAuthGrantError identifies an explicit terminal rejection by Google's token endpoint.
// Its message contains only a fixed, trusted reason code.
type TerminalOAuthGrantError string

func (e TerminalOAuthGrantError) Error() string { return string(e) }

// ParseTerminalOAuthGrantError does not treat a generic invalid_grant, a quoted
// diagnostic, or a transport failure as proof that the credential is revoked.
func ParseTerminalOAuthGrantError(status int, body []byte) TerminalOAuthGrantError {
	if (status != http.StatusBadRequest && status != http.StatusUnauthorized && status != http.StatusForbidden) || !ojson.ValidBytes(body) {
		return ""
	}
	top := ojson.ParseBytes(body)
	code := top.Get("error")
	if !top.IsObject() || code.Type != ojson.String {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(code.Str)) {
	case "invalid_client", "unauthorized_client", "invalid_rapt", "token_revoked", "refresh_token_revoked", "refresh_token_expired":
		return TerminalOAuthGrantError(strings.ToLower(strings.TrimSpace(code.Str)))
	case "invalid_grant":
		subtype := top.Get("error_subtype")
		if subtype.Type == ojson.String && strings.EqualFold(strings.TrimSpace(subtype.Str), "invalid_rapt") {
			return "invalid_rapt"
		}
		if desc := top.Get("error_description"); desc.Type == ojson.String {
			switch strings.TrimSuffix(strings.ToLower(strings.TrimSpace(desc.Str)), ".") {
			case "token has been expired or revoked", "refresh token expired", "refresh token revoked", "refresh token has been revoked":
				return "invalid_grant"
			}
		}
	}
	return ""
}

// IsUnifiedOAuthScopeRefusal reports whether a Google OAuth /token response
// indicates a scope or policy refusal (matching agy CLI's isScopeRefusal check)
// where retrying with the narrower UnifiedBusinessScopes set may succeed.
func IsUnifiedOAuthScopeRefusal(status int, body []byte) bool {
	if (status != http.StatusBadRequest && status != http.StatusForbidden) || !ojson.ValidBytes(body) {
		return false
	}
	top := ojson.ParseBytes(body)
	code := top.Get("error")
	if !top.IsObject() || code.Type != ojson.String {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(code.Str)) {
	case "org_internal",
		"access_denied",
		"invalid_scope",
		"policy_enforced",
		"restricted_client",
		"access_not_configured",
		"admin_policy_enforced",
		"insufficient_scope_authorize":
		return true
	default:
		return false
	}
}

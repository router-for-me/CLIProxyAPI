package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

// AntigravityAuthMode returns the credential auth_mode / authMode from
// attributes first, then metadata (for example business_licensed_enterprise).
func AntigravityAuthMode(auth *Auth) string {
	if auth == nil {
		return ""
	}
	for _, key := range []string{"auth_mode", "authMode"} {
		if mode := strings.TrimSpace(auth.Attributes[key]); mode != "" {
			return mode
		}
	}
	for _, key := range []string{"auth_mode", "authMode"} {
		if mode, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(mode) != "" {
			return strings.TrimSpace(mode)
		}
	}
	return ""
}

// IsAntigravityEnterpriseAuth reports whether the credential is a Google
// enterprise subscription.
func IsAntigravityEnterpriseAuth(auth *Auth) bool {
	return strings.EqualFold(AntigravityAuthMode(auth), antigravity.AuthModeBusinessLicensedEnterprise)
}

// AntigravityUsesEnterpriseAICodeRoute reports whether an enterprise credential
// is routed to Business AICode by default. A login-created enterprise credential
// carries only auth_mode and a project, so without this it would follow the
// service-wide endpoint mode and reach the consumer endpoint. An administrator
// endpoint attribute keeps full control of routing; callers apply USE_AICODE
// and AICODE_ENDPOINT_URL before consulting this.
func AntigravityUsesEnterpriseAICodeRoute(auth *Auth) bool {
	return IsAntigravityEnterpriseAuth(auth) && len(antigravityAdminEndpointCandidates(auth, false)) == 0
}

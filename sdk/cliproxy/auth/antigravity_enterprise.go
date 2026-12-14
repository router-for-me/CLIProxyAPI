package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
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

// AntigravityAICodeRouteResource identifies the AICode resource a credential's
// catalog and inference requests address, for cache and snapshot route
// identity. Business AICode binds the licence location in the request path, so
// a location change is a route change there. Every other host is identified by
// the quota project alone, which leaves its existing identities unchanged.
func AntigravityAICodeRouteResource(auth *Auth) string {
	project := ResolveAntigravityAICodeQuotaProject(auth)
	base, _ := resolveAntigravityExplicitAICodeBaseURL(auth)
	if !antigravity.IsBusinessAICodeBaseURL(base) {
		return project
	}
	return project + "/locations/" + AntigravityLicenseLocation(auth)
}

// AntigravityLicenseLocation returns the location of the credential's enterprise
// licence from attributes first, then metadata, defaulting to the global
// location. Business AICode binds it in the request path.
func AntigravityLicenseLocation(auth *Auth) string {
	if auth == nil {
		return antigravity.DefaultBusinessLicenseLocation
	}
	for _, key := range []string{"license_location", "licenseLocation"} {
		if location := strings.TrimSpace(auth.Attributes[key]); location != "" {
			return antigravity.NormalizeBusinessLicenseLocation(location)
		}
	}
	for _, key := range []string{"license_location", "licenseLocation"} {
		if location, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(location) != "" {
			return antigravity.NormalizeBusinessLicenseLocation(location)
		}
	}
	return antigravity.DefaultBusinessLicenseLocation
}

// AntigravityUsesEnterpriseAICodeRoute reports whether an enterprise credential
// is routed to Business AICode by default. A login-created enterprise credential
// carries only auth_mode and a project, so without this it would follow the
// service-wide endpoint mode and reach the consumer endpoint. An administrator
// endpoint attribute keeps full control of routing; callers apply USE_AICODE
// and AICODE_ENDPOINT_URL before consulting this.
//
// The default does not apply under CLIProxyAPIHome. Home resolves the route of
// every credential from the service-wide mode and administrator endpoints only,
// so Home-dispatched credentials keep that shared contract until Home gains the
// same default; otherwise execution here and Home's catalog would disagree.
func AntigravityUsesEnterpriseAICodeRoute(auth *Auth) bool {
	if !IsAntigravityEnterpriseAuth(auth) || home.Current() != nil || auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "" {
		return false
	}
	return len(antigravityAdminEndpointCandidates(auth, false)) == 0
}

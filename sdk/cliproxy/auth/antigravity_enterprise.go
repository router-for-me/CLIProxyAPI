package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
)

// IsAntigravityEnterpriseAuth reports whether the credential is a Google
// enterprise subscription.
func IsAntigravityEnterpriseAuth(auth *Auth) bool {
	return strings.EqualFold(AntigravityAuthMode(auth), antigravity.AuthModeBusinessLicensedEnterprise)
}

// antigravityHomeDispatched reports whether CLIProxyAPIHome owns the
// credential's tokens, catalog and route identity.
func antigravityHomeDispatched(auth *Auth) bool {
	return home.Current() != nil || (auth != nil && auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "")
}

// AntigravityAICodeRouteResource identifies the AICode resource a credential's
// catalog and inference requests address, for cache and snapshot route
// identity. Business AICode binds the licence location in the request path, so
// a location change is a route change there. Every other host is identified by
// the quota project alone, which leaves its existing identities unchanged.
//
// Home computes route identity from the quota project alone and never serves a
// Business AICode route, so a Home-dispatched credential keeps that form.
func AntigravityAICodeRouteResource(auth *Auth) string {
	project := ResolveAntigravityAICodeQuotaProject(auth)
	base, _ := resolveAntigravityExplicitAICodeBaseURL(auth)
	if !antigravity.IsBusinessAICodeBaseURL(base) || antigravityHomeDispatched(auth) {
		return project
	}
	return project + "/locations/" + AntigravityLicenseLocation(auth)
}

// AntigravityAICodeTokenScope returns the scope of the downscoped token the
// credential's AICode route accepts.
func AntigravityAICodeTokenScope(auth *Auth) string {
	base, _ := resolveAntigravityExplicitAICodeBaseURL(auth)
	return antigravity.AICodeTokenScope(antigravity.IsBusinessAICodeBaseURL(base))
}

// AntigravityAICodeGrantDeniedForScope reports whether the persisted login
// record explicitly denies tokenScope, the scope the credential's AICode route
// needs. aicode_scope_granted records the auth/aicode scope only, so it says
// nothing about a Business AICode route. That route needs cloud-platform, and
// the persisted scope string is its record: a known scope string without
// cloud-platform is a denial, an unknown one is not. Either way the token
// exchange still validates the exact scope it was granted.
func AntigravityAICodeGrantDeniedForScope(auth *Auth, tokenScope string) bool {
	if auth == nil {
		return false
	}
	if tokenScope == antigravity.BusinessAICodeScope {
		scope, _ := auth.Metadata["scope"].(string)
		return strings.TrimSpace(scope) != "" && !antigravity.ScopeGrants(scope, tokenScope)
	}
	granted, explicit := auth.Metadata["aicode_scope_granted"].(bool)
	return explicit && !granted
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
	if !IsAntigravityEnterpriseAuth(auth) || antigravityHomeDispatched(auth) {
		return false
	}
	return len(antigravityAdminEndpointCandidates(auth, false)) == 0
}

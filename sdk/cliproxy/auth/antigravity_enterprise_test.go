package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAntigravityEnterpriseCredentialUsesBusinessAICodeRoute(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	enterprise := &Auth{Provider: "antigravity", Metadata: map[string]any{
		"auth_mode":  antigravity.AuthModeBusinessLicensedEnterprise,
		"project_id": "acme-gemini-prod",
	}}
	consumer := &Auth{Provider: "antigravity", Metadata: map[string]any{"project_id": "consumer-proj-1"}}
	pinned := &Auth{Provider: "antigravity",
		Attributes: map[string]string{"auth_mode": antigravity.AuthModeBusinessLicensedEnterprise, "base_url": "https://daily-cloudcode-pa.googleapis.com"},
		Metadata:   map[string]any{"project_id": "acme-gemini-prod"},
	}

	if !AntigravityUsesEnterpriseAICodeRoute(enterprise) {
		t.Fatal("enterprise credential without an endpoint should use the Business AICode route")
	}
	if AntigravityUsesEnterpriseAICodeRoute(consumer) || AntigravityUsesEnterpriseAICodeRoute(nil) {
		t.Fatal("consumer or nil credentials must not use the Business AICode route")
	}
	if AntigravityUsesEnterpriseAICodeRoute(pinned) {
		t.Fatal("an administrator endpoint must keep control of enterprise routing")
	}

	if base, ok := ResolveAntigravityCustomAICodeBaseURL(enterprise); !ok || base != antigravity.BusinessAICodeAPIEndpoint {
		t.Fatalf("enterprise AICode base URL = (%q, %v), want %q", base, ok, antigravity.BusinessAICodeAPIEndpoint)
	}
	if base, ok := ResolveAntigravityCustomAICodeBaseURL(consumer); ok {
		t.Fatalf("consumer AICode base URL = %q, want none", base)
	}
	if base, ok := ResolveAntigravityCustomAICodeBaseURL(pinned); ok {
		t.Fatalf("pinned v1internal endpoint resolved AICode base URL %q, want none", base)
	}

	// The catalog route of an enterprise credential is v1alpha even in the default mode.
	defaultCfg := &config.Config{}
	alphaCfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}}
	if got, want := AntigravitySnapshotRouteFingerprint(enterprise, defaultCfg), AntigravitySnapshotRouteFingerprint(enterprise, alphaCfg); got != want {
		t.Fatalf("enterprise route fingerprint in default mode = %q, want the v1alpha fingerprint %q", got, want)
	}
	if AntigravitySnapshotRouteFingerprint(consumer, defaultCfg) == AntigravitySnapshotRouteFingerprint(consumer, alphaCfg) {
		t.Fatal("consumer route fingerprint must still follow the service-wide mode")
	}

	t.Setenv("USE_AICODE", "false")
	if got, want := AntigravitySnapshotRouteFingerprint(enterprise, defaultCfg), AntigravitySnapshotRouteFingerprintForMode(enterprise, config.AntigravityAICodeEndpointModeV1Internal); got != want {
		t.Fatalf("USE_AICODE=false fingerprint = %q, want the v1internal fingerprint %q", got, want)
	}
}

// CLIProxyAPIHome resolves routes from the service-wide mode only. A credential
// dispatched by Home must keep that contract so execution matches Home's catalog.
func TestAntigravityEnterpriseRouteDefaultDoesNotApplyToHomeCredentials(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	homeScoped := &Auth{Provider: "antigravity",
		Attributes: map[string]string{AntigravityModelEnumHomeScopeAttribute: "home-registration-1"},
		Metadata: map[string]any{
			"auth_mode":  antigravity.AuthModeBusinessLicensedEnterprise,
			"project_id": "acme-gemini-prod",
		},
	}
	if !IsAntigravityEnterpriseAuth(homeScoped) {
		t.Fatal("the Home credential is still an enterprise credential")
	}
	if AntigravityUsesEnterpriseAICodeRoute(homeScoped) {
		t.Fatal("a Home-dispatched enterprise credential must not use the local Business AICode default")
	}
	if base, ok := ResolveAntigravityCustomAICodeBaseURL(homeScoped); ok {
		t.Fatalf("Home credential AICode base URL = %q, want none", base)
	}
	defaultCfg := &config.Config{}
	if got, want := AntigravitySnapshotRouteFingerprint(homeScoped, defaultCfg), AntigravitySnapshotRouteFingerprintForMode(homeScoped, config.AntigravityAICodeEndpointModeV1Internal); got != want {
		t.Fatalf("Home credential fingerprint = %q, want the service-wide v1internal fingerprint %q", got, want)
	}
}

func TestAntigravityAuthModeReadsAttributesBeforeMetadata(t *testing.T) {
	auth := &Auth{
		Attributes: map[string]string{"authMode": " business_agent_platform_paygo "},
		Metadata:   map[string]any{"auth_mode": antigravity.AuthModeBusinessLicensedEnterprise},
	}
	if got := AntigravityAuthMode(auth); got != "business_agent_platform_paygo" {
		t.Fatalf("AntigravityAuthMode = %q, want the attribute value", got)
	}
	auth.Attributes = nil
	if !IsAntigravityEnterpriseAuth(auth) {
		t.Fatal("metadata auth_mode should mark the credential as enterprise")
	}
}

func TestAntigravityLicenseLocationReadsAttributesBeforeMetadata(t *testing.T) {
	if got := AntigravityLicenseLocation(nil); got != antigravity.DefaultBusinessLicenseLocation {
		t.Fatalf("AntigravityLicenseLocation(nil) = %q, want %q", got, antigravity.DefaultBusinessLicenseLocation)
	}
	auth := &Auth{
		Attributes: map[string]string{"license_location": " us "},
		Metadata:   map[string]any{"license_location": "europe"},
	}
	if got := AntigravityLicenseLocation(auth); got != "us" {
		t.Fatalf("AntigravityLicenseLocation = %q, want the attribute value", got)
	}
	auth.Attributes = nil
	if got := AntigravityLicenseLocation(auth); got != "europe" {
		t.Fatalf("AntigravityLicenseLocation = %q, want the metadata value", got)
	}
	// The location is a path segment, so anything else falls back to the default.
	auth.Metadata["license_location"] = "europe/../../v1internal"
	if got := AntigravityLicenseLocation(auth); got != antigravity.DefaultBusinessLicenseLocation {
		t.Fatalf("AntigravityLicenseLocation = %q, want %q for an unsafe value", got, antigravity.DefaultBusinessLicenseLocation)
	}
}

// Business AICode binds the licence location in the request path. A persisted
// catalog of one location must not be accepted for another, while credentials
// on other hosts keep the identity they had before the location existed.
func TestAntigravityRouteIdentityIncludesBusinessLicenseLocation(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const mode = config.AntigravityAICodeEndpointModeV1Alpha
	enterprise := func(location string) *Auth {
		return &Auth{Provider: "antigravity", Metadata: map[string]any{
			"auth_mode":        antigravity.AuthModeBusinessLicensedEnterprise,
			"project_id":       "acme-gemini-prod",
			"license_location": location,
		}}
	}
	consumer := func(location string) *Auth {
		return &Auth{Provider: "antigravity", Metadata: map[string]any{"project_id": "consumer-proj-1", "license_location": location}}
	}

	if got, want := AntigravityAICodeRouteResource(enterprise("Europe")), "acme-gemini-prod/locations/europe"; got != want {
		t.Fatalf("enterprise route resource = %q, want %q", got, want)
	}
	if got, want := AntigravityAICodeRouteResource(enterprise("")), "acme-gemini-prod/locations/global"; got != want {
		t.Fatalf("enterprise route resource without a location = %q, want %q", got, want)
	}
	if got := AntigravityAICodeRouteResource(consumer("europe")); got != "consumer-proj-1" {
		t.Fatalf("consumer route resource = %q, want the bare quota project", got)
	}

	if AntigravitySnapshotRouteFingerprintForMode(enterprise("global"), mode) == AntigravitySnapshotRouteFingerprintForMode(enterprise("europe"), mode) {
		t.Fatal("snapshot route fingerprint is the same for two licence locations")
	}
	if AntigravitySnapshotRouteFingerprintForMode(enterprise(""), mode) != AntigravitySnapshotRouteFingerprintForMode(enterprise("global"), mode) {
		t.Fatal("an unset licence location must identify the global route")
	}
	if AntigravitySnapshotRouteFingerprintForMode(consumer(""), mode) != AntigravitySnapshotRouteFingerprintForMode(consumer("europe"), mode) {
		t.Fatal("a licence location must not change the route identity of a consumer credential")
	}
}

// A persisted grant record denies only the scope it describes.
func TestAntigravityAICodeGrantDeniedForScope(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	credential := func(enterprise bool, metadata map[string]any) *Auth {
		auth := &Auth{Provider: "antigravity", Metadata: map[string]any{"project_id": "acme-gemini-prod"}}
		if enterprise {
			auth.Metadata["auth_mode"] = antigravity.AuthModeBusinessLicensedEnterprise
		}
		for key, value := range metadata {
			auth.Metadata[key] = value
		}
		return auth
	}
	const consumerOnly = "openid " + antigravity.AICodeScope
	for _, tc := range []struct {
		name       string
		auth       *Auth
		wantScope  string
		wantDenied bool
	}{
		{"business route, consumer scope denied", credential(true, map[string]any{"aicode_scope_granted": false}), antigravity.BusinessAICodeScope, false},
		{"business route, scope record lacks cloud-platform", credential(true, map[string]any{"aicode_scope_granted": true, "scope": consumerOnly}), antigravity.BusinessAICodeScope, true},
		{"business route, scope record has cloud-platform", credential(true, map[string]any{"aicode_scope_granted": false, "scope": "openid " + antigravity.BusinessAICodeScope}), antigravity.BusinessAICodeScope, false},
		{"business route, scope unknown", credential(true, nil), antigravity.BusinessAICodeScope, false},
		{"consumer route, explicit denial", credential(false, map[string]any{"aicode_scope_granted": false, "scope": "openid " + antigravity.BusinessAICodeScope}), antigravity.AICodeScope, true},
		{"consumer route, granted", credential(false, map[string]any{"aicode_scope_granted": true, "scope": consumerOnly}), antigravity.AICodeScope, false},
		{"consumer route, nothing recorded", credential(false, nil), antigravity.AICodeScope, false},
	} {
		tokenScope := AntigravityAICodeTokenScope(tc.auth)
		if tokenScope != tc.wantScope {
			t.Errorf("%s: token scope = %q, want %q", tc.name, tokenScope, tc.wantScope)
		}
		if got := AntigravityAICodeGrantDeniedForScope(tc.auth, tokenScope); got != tc.wantDenied {
			t.Errorf("%s: denied = %v, want %v", tc.name, got, tc.wantDenied)
		}
	}
	if AntigravityAICodeGrantDeniedForScope(nil, antigravity.BusinessAICodeScope) {
		t.Error("a nil credential has no recorded denial")
	}

	// The persisted catalog keeps its AICode endpoint for a Business route whose
	// only recorded denial is the consumer scope.
	if !authMetadataHasAntigravityScope(credential(true, map[string]any{"aicode_scope_granted": false})) {
		t.Error("business route with a consumer-scope denial must keep its catalog endpoint")
	}
	if authMetadataHasAntigravityScope(credential(true, map[string]any{"aicode_scope_granted": true, "scope": consumerOnly})) {
		t.Error("business route without cloud-platform must drop its catalog endpoint")
	}
	if authMetadataHasAntigravityScope(credential(false, map[string]any{"aicode_scope_granted": false})) {
		t.Error("consumer route with an explicit denial must drop its catalog endpoint")
	}
}

// CLIProxyAPIHome identifies a route by the quota project alone and never
// serves Business AICode. A Home-dispatched credential pinned to that host must
// produce the identity Home produces, without the licence location.
func TestAntigravityAICodeRouteResourceMatchesHomeForDispatchedCredentials(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const mode = config.AntigravityAICodeEndpointModeV1Alpha
	pinned := func(location string, home bool) *Auth {
		auth := &Auth{Provider: "antigravity",
			Attributes: map[string]string{"base_url": antigravity.BusinessAICodeAPIEndpoint},
			Metadata: map[string]any{
				"auth_mode":        antigravity.AuthModeBusinessLicensedEnterprise,
				"project_id":       "acme-gemini-prod",
				"license_location": location,
			},
		}
		if home {
			auth.Attributes[AntigravityModelEnumHomeScopeAttribute] = "home-registration-1"
		}
		return auth
	}

	if got := AntigravityAICodeRouteResource(pinned("europe", true)); got != "acme-gemini-prod" {
		t.Fatalf("Home-dispatched route resource = %q, want the quota project alone", got)
	}
	if AntigravitySnapshotRouteFingerprintForMode(pinned("europe", true), mode) != AntigravitySnapshotRouteFingerprintForMode(pinned("global", true), mode) {
		t.Fatal("Home-dispatched fingerprint must not depend on a location Home does not produce")
	}
	// A locally owned credential still binds the licence location.
	if got := AntigravityAICodeRouteResource(pinned("europe", false)); got != "acme-gemini-prod/locations/europe" {
		t.Fatalf("local route resource = %q, want the project and licence location", got)
	}
	if AntigravitySnapshotRouteFingerprintForMode(pinned("europe", false), mode) == AntigravitySnapshotRouteFingerprintForMode(pinned("global", false), mode) {
		t.Fatal("local fingerprint must change with the licence location")
	}
}

// An administrator endpoint that fronts Business AICode under another domain is
// executed as Business: cloud-platform token and location-bound paths. The
// persisted scope check and the route identity must classify it the same way,
// or the catalog is suppressed for a credential that execution can serve.
func TestAntigravityProxiedBusinessHostUsesBusinessScopeAndRoute(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "https://businessaicode.proxy.example")
	auth := &Auth{Provider: "antigravity", Metadata: map[string]any{
		"auth_mode":            antigravity.AuthModeBusinessLicensedEnterprise,
		"project_id":           "acme-gemini-prod",
		"license_location":     "europe",
		"aicode_scope_granted": false,
		"scope":                "openid " + antigravity.BusinessAICodeScope,
	}}
	if got := AntigravityAICodeTokenScope(auth); got != antigravity.BusinessAICodeScope {
		t.Fatalf("token scope = %q, want the cloud-platform scope", got)
	}
	if AntigravityAICodeGrantDeniedForScope(auth, AntigravityAICodeTokenScope(auth)) {
		t.Fatal("a cloud-platform grant must not be denied on a proxied Business host")
	}
	if !authMetadataHasAntigravityScope(auth) {
		t.Fatal("a proxied Business host must keep its persisted catalog endpoint")
	}
	if got, want := AntigravityAICodeRouteResource(auth), "acme-gemini-prod/locations/europe"; got != want {
		t.Fatalf("route resource = %q, want %q", got, want)
	}

	// The same host without cloud-platform is denied, whatever aicode_scope_granted says.
	auth.Metadata["aicode_scope_granted"] = true
	auth.Metadata["scope"] = "openid " + antigravity.AICodeScope
	if authMetadataHasAntigravityScope(auth) {
		t.Fatal("a proxied Business host without cloud-platform must drop its catalog endpoint")
	}
}

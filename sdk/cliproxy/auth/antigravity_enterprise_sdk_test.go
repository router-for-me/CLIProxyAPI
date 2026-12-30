package auth_test

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// A scheduling index resolves routes and scope denials from SchedulingMetadata
// alone, so every field the Business AICode rules read must survive that view.
func TestSDKSchedulingMetadataKeepsEnterpriseRouteAndScope(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const cloudPlatform = "https://www.googleapis.com/auth/cloud-platform"
	const aicode = "https://www.googleapis.com/auth/aicode"
	cfg := &config.Config{}

	for _, tc := range []struct {
		name         string
		locationKey  string
		location     string
		scope        string
		wantResource string
		wantDenied   bool
	}{
		{"regional licence", "license_location", "europe", cloudPlatform, "acme-gemini-prod/locations/europe", false},
		{"camel case location", "licenseLocation", "us", cloudPlatform, "acme-gemini-prod/locations/us", false},
		{"global licence", "license_location", "global", cloudPlatform + " " + aicode, "acme-gemini-prod/locations/global", false},
		{"missing cloud-platform", "license_location", "global", aicode, "acme-gemini-prod/locations/global", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := &auth.Auth{Provider: "antigravity", Metadata: map[string]any{
				"access_token":         "fixture-access",
				"refresh_token":        "fixture-refresh",
				"auth_mode":            "business_licensed_enterprise",
				"project_id":           "acme-gemini-prod",
				"aicode_scope_granted": true,
				"scope":                tc.scope,
				tc.locationKey:         tc.location,
			}}
			index := &auth.Auth{Provider: full.Provider, Metadata: full.SchedulingMetadata()}
			for name, view := range map[string]*auth.Auth{"credential": full, "index": index} {
				if got := auth.AntigravityAICodeRouteResource(view); got != tc.wantResource {
					t.Errorf("%s route resource = %q, want %q", name, got, tc.wantResource)
				}
				if got := auth.AntigravityCatalogScopeDenied(view, "v1alpha"); got != tc.wantDenied {
					t.Errorf("%s scope denied = %v, want %v", name, got, tc.wantDenied)
				}
			}
			if got, want := auth.AntigravitySnapshotRouteFingerprint(index, cfg), auth.AntigravitySnapshotRouteFingerprint(full, cfg); got != want {
				t.Errorf("index route fingerprint differs from the credential's")
			}
			for _, secret := range []string{"access_token", "refresh_token"} {
				if _, exists := index.Metadata[secret]; exists {
					t.Errorf("index carries %s", secret)
				}
			}
		})
	}
}

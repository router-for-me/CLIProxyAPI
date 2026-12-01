package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

func TestAntigravityPersistedCatalogRouteFollowsFingerprintProfile(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.FingerprintProfile = "linux-x64"
	auth := &Auth{ID: "catalog-fp", Provider: "antigravity", Attributes: map[string]string{}}

	route, _ := antigravityPersistedCatalogRoute(auth, cfg)
	wantUA := misc.AntigravityRequestUserAgent(misc.AntigravityUserAgentForPlatform(AntigravityFingerprintPlatform(cfg, auth)))
	if want := AntigravityCatalogRouteFingerprint("", wantUA); route != want {
		t.Fatalf("persisted catalog route must use the fingerprint-profile UA: got %q, want %q", route, want)
	}
	defaultRoute, _ := antigravityPersistedCatalogRoute(auth, &config.Config{})
	if defaultRoute == route {
		t.Fatal("a fingerprint profile must change the persisted catalog route")
	}

	explicit := &Auth{ID: "catalog-fp", Provider: "antigravity", Attributes: map[string]string{"user_agent": "custom/1.0"}}
	explicitRoute, _ := antigravityPersistedCatalogRoute(explicit, cfg)
	if want := AntigravityCatalogRouteFingerprint("", misc.AntigravityRequestUserAgent("custom/1.0")); explicitRoute != want {
		t.Fatalf("an explicit user_agent must win over the profile: got %q, want %q", explicitRoute, want)
	}
}

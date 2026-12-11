package auth

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAntigravityPersistedCatalogRouteFollowsClientProfile(t *testing.T) {
	cli := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", UserAgentPlatform: "linux/amd64"}}
	cliRoute, _ := antigravityPersistedCatalogRoute(&Auth{}, cli)
	if cliRoute == "" {
		t.Fatal("CLI profile produced an empty persisted catalog route")
	}
	hub := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "hub", UserAgentPlatform: "linux/amd64"}}
	hubRoute, _ := antigravityPersistedCatalogRoute(&Auth{}, hub)
	if cliRoute == hubRoute {
		t.Fatal("CLI and Hub profiles must not share one persisted catalog route")
	}
	// The probe's route fingerprint and the persisted reader must agree.
	want := AntigravityCatalogRouteFingerprint("", configCLIUserAgentForTest(cli))
	if cliRoute != want {
		t.Fatalf("persisted route = %q, want the probe's CLI route %q", cliRoute, want)
	}
}

func configCLIUserAgentForTest(cfg *config.Config) string {
	_ = cfg
	return strings.TrimSpace("antigravity/cli/1.5.28 (aidev_client; os_type=linux; arch=amd64; cl=1040625269; auth_method=consumer)")
}

func TestAntigravityPersistedCatalogRouteExplicitCredentialWins(t *testing.T) {
	cli := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", UserAgentPlatform: "linux/amd64"}}
	explicit := &Auth{Attributes: map[string]string{"user_agent": "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"}}
	route, _ := antigravityPersistedCatalogRoute(explicit, cli)
	want := AntigravityCatalogRouteFingerprint("", explicit.Attributes["user_agent"])
	if route != want {
		t.Fatalf("explicit credential route = %q, want %q", route, want)
	}
}

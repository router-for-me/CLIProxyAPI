package cliproxy

import (
	"strings"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestResolveAntigravityModelUserAgentFollowsCLIProfile(t *testing.T) {
	cfg := &internalconfig.Config{
		Antigravity: internalconfig.AntigravityConfig{
			ClientProfile:     "cli",
			UserAgentPlatform: "linux/amd64",
		},
	}
	got := resolveAntigravityModelUserAgent(nil, cfg)
	want := "antigravity/cli/1.5.28 (aidev_client; os_type=linux; arch=amd64; cl=1040625269; auth_method=consumer)"
	if got != want {
		t.Fatalf("CLI profile model probe UA = %q, want %q", got, want)
	}
}

func TestResolveAntigravityModelUserAgentKeepsHubProfile(t *testing.T) {
	cfg := &internalconfig.Config{
		Antigravity: internalconfig.AntigravityConfig{
			ClientProfile:     "hub",
			UserAgentPlatform: "linux/amd64",
		},
	}
	got := resolveAntigravityModelUserAgent(nil, cfg)
	if !strings.HasPrefix(got, "antigravity/hub/") {
		t.Fatalf("Hub profile model probe UA = %q, want the Hub family", got)
	}
}

func TestResolveAntigravityTokenUserAgentKeepsHubIdentity(t *testing.T) {
	cfg := &internalconfig.Config{Antigravity: internalconfig.AntigravityConfig{ClientProfile: "cli", UserAgentPlatform: "linux/amd64"}}
	if got := resolveAntigravityTokenUserAgent(nil, cfg); !strings.HasPrefix(got, "antigravity/hub/") {
		t.Fatalf("token UA = %q, want the Hub family", got)
	}
	auth := &coreauth.Auth{Attributes: map[string]string{"user_agent": "custom-ag/9.9"}}
	if got := resolveAntigravityTokenUserAgent(auth, cfg); !strings.HasPrefix(got, "custom-ag/9.9") {
		t.Fatalf("token UA = %q, want the explicit credential UA", got)
	}
	noPlatform := &internalconfig.Config{Antigravity: internalconfig.AntigravityConfig{ClientProfile: "cli"}}
	if got := resolveAntigravityTokenUserAgent(auth, noPlatform); got != "" {
		t.Fatalf("token UA without platform = %q, want empty", got)
	}
}

func TestResolveAntigravityModelUserAgentExplicitCredentialWins(t *testing.T) {
	auth := &coreauth.Auth{Attributes: map[string]string{"user_agent": "custom-ag/9.9"}}
	cfg := &internalconfig.Config{
		Antigravity: internalconfig.AntigravityConfig{ClientProfile: "cli"},
	}
	if got := resolveAntigravityModelUserAgent(auth, cfg); !strings.HasPrefix(got, "custom-ag/9.9") {
		t.Fatalf("explicit credential UA = %q, want the configured identity", got)
	}
}

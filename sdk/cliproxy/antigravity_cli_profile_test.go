package cliproxy

import (
	"strings"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestResolveAntigravityModelUserAgentCLIProfile(t *testing.T) {
	cfg := &internalconfig.Config{Antigravity: internalconfig.AntigravityConfig{ClientProfile: "cli", UserAgentPlatform: "linux/amd64"}}
	if got := resolveAntigravityModelUserAgent(nil, cfg); !strings.HasPrefix(got, "antigravity/cli/1.5.28") {
		t.Fatalf("CLI model probe UA = %q, want the CLI family", got)
	}
	hub := &internalconfig.Config{Antigravity: internalconfig.AntigravityConfig{ClientProfile: "hub", UserAgentPlatform: "linux/amd64"}}
	if got := resolveAntigravityModelUserAgent(nil, hub); !strings.HasPrefix(got, "antigravity/hub/") {
		t.Fatalf("Hub model probe UA = %q, want the Hub family", got)
	}
}

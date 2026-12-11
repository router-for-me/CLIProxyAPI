package executor

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestResolveUserAgentCLIProfile(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", UserAgentPlatform: "linux/amd64"}}
	if got := resolveUserAgent(nil, cfg); !strings.HasPrefix(got, "antigravity/cli/1.5.28") {
		t.Fatalf("CLI profile UA = %q, want the CLI family", got)
	}
	if got := resolveLoadCodeAssistUserAgent(nil, cfg); !strings.HasPrefix(got, "antigravity/cli/1.5.28") {
		t.Fatalf("CLI loadCodeAssist UA = %q, want the CLI family", got)
	}
	explicit := &cliproxyauth.Auth{Attributes: map[string]string{"user_agent": "antigravity/hub/2.39.0"}}
	if got := resolveUserAgent(explicit, cfg); got != "antigravity/hub/2.39.0" {
		t.Fatalf("explicit UA = %q, want it to win", got)
	}
}

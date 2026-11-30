package helps

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityEffectiveUserAgent(t *testing.T) {
	cfgPerAccount := &config.Config{}
	cfgPerAccount.Antigravity.FingerprintProfile = config.AntigravityFingerprintProfilePerAccount

	t.Run("default is unchanged", func(t *testing.T) {
		if got := AntigravityEffectiveUserAgent(&config.Config{}, &cliproxyauth.Auth{ID: "a"}); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
		if got := AntigravityEffectiveUserAgent(nil, nil); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("explicit user_agent wins over profile", func(t *testing.T) {
		auth := &cliproxyauth.Auth{ID: "a", Attributes: map[string]string{"user_agent": "custom/1.0"}}
		if got := AntigravityEffectiveUserAgent(cfgPerAccount, auth); got != "custom/1.0" {
			t.Fatalf("got %q, want custom/1.0", got)
		}
	})

	t.Run("per-credential profile overrides global", func(t *testing.T) {
		auth := &cliproxyauth.Auth{ID: "a", Metadata: map[string]any{"fingerprint_profile": "windows-x64"}}
		got := AntigravityEffectiveUserAgent(cfgPerAccount, auth)
		if !strings.Contains(got, "os_type=win32; arch=x64") {
			t.Fatalf("got %q, want windows platform", got)
		}
	})

	t.Run("unrecognized override falls back to global", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Antigravity.FingerprintProfile = config.AntigravityFingerprintProfileLinuxX64
		auth := &cliproxyauth.Auth{ID: "a", Attributes: map[string]string{"fingerprint_profile": "bogus"}}
		got := AntigravityEffectiveUserAgent(cfg, auth)
		if !strings.Contains(got, "os_type=linux; arch=x64") {
			t.Fatalf("got %q, want linux platform", got)
		}
	})
}

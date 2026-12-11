package main

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

func TestApplyAntigravityStartupConfigSetsOneProfileForUserAgentAndALPN(t *testing.T) {
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	cfg := &config.Config{}
	cfg.Antigravity.UserAgentPlatform = "linux/amd64"
	applyAntigravityStartupConfig(cfg)

	if ua := misc.AntigravityUserAgent(); !strings.Contains(ua, "os_type=linux; arch=amd64") {
		t.Fatalf("user agent = %q, want linux/amd64", ua)
	}
	if got := misc.AntigravityALPNProtocols(); len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ALPN = %v, want [http/1.1]", got)
	}

	applyAntigravityStartupConfig(nil)
	if got := misc.AntigravityALPNProtocols(); len(got) != 1 {
		t.Fatalf("nil config changed the profile: ALPN = %v", got)
	}
}

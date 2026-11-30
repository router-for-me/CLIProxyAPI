package cliproxy

import (
	"strings"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestResolveAntigravityModelUserAgentMatchesFingerprintProfile(t *testing.T) {
	overrideAntigravityModelUserAgent(t)
	cfg := &internalconfig.Config{}
	cfg.Antigravity.FingerprintProfile = internalconfig.AntigravityFingerprintProfileWinX64
	auth := &coreauth.Auth{ID: "fp-probe"}

	got := resolveAntigravityModelUserAgent(cfg, auth)
	want := misc.AntigravityRequestUserAgent(helps.AntigravityEffectiveUserAgent(cfg, auth))
	if got != want || !strings.Contains(got, "os_type=win32; arch=x64") {
		t.Fatalf("model probe UA = %q, want %q (windows platform)", got, want)
	}

	explicit := &coreauth.Auth{ID: "fp-probe", Attributes: map[string]string{"user_agent": "custom/1.0"}}
	if got := resolveAntigravityModelUserAgent(cfg, explicit); got != "custom/1.0" {
		t.Fatalf("explicit user_agent = %q, want custom/1.0", got)
	}

	if got := resolveAntigravityModelUserAgent(&internalconfig.Config{}, auth); got != antigravityModelUserAgent() {
		t.Fatalf("default profile UA = %q, want global default", got)
	}
}

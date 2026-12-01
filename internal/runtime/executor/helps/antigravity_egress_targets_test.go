package helps

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func cfgWithMode(mode string) *config.Config {
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = mode
	return cfg
}

func TestAntigravityEgressTargetsFollowRouting(t *testing.T) {
	t.Run("custom CCPA base_url is preserved", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://custom-ccpa.example.com"}}
		targets := AntigravityEgressTargets(nil, auth)
		if len(targets) == 0 || !strings.HasPrefix(targets[0], "https://custom-ccpa.example.com") {
			t.Fatalf("custom v1internal endpoint must be the first target, got %v", targets)
		}
	})
	t.Run("forced v1internal omits AICode hosts", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		for _, cfg := range []*config.Config{nil, cfgWithMode(""), cfgWithMode("v1internal")} {
			targets := AntigravityEgressTargets(cfg, &cliproxyauth.Auth{})
			if len(targets) != 1 || !strings.Contains(targets[0], "cloudcode-pa") {
				t.Fatalf("v1internal mode must only target CCPA, got %v", targets)
			}
		}
		t.Setenv("USE_AICODE", "false")
		if targets := AntigravityEgressTargets(cfgWithMode("auto"), &cliproxyauth.Auth{}); len(targets) != 1 {
			t.Fatalf("USE_AICODE=false must force v1internal, got %v", targets)
		}
	})
	t.Run("auto and v1alpha cover CCPA, AICode and AICode preprod", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		for _, mode := range []string{"auto", "v1alpha"} {
			targets := AntigravityEgressTargets(cfgWithMode(mode), &cliproxyauth.Auth{})
			if len(targets) != 3 {
				t.Fatalf("mode %s: expected CCPA, production AICode and preprod AICode, got %v", mode, targets)
			}
			foundPreprod := false
			for _, target := range targets {
				if strings.Contains(target, "preprod") {
					foundPreprod = true
				}
			}
			if !foundPreprod {
				t.Fatalf("mode %s: preprod AICode endpoint missing: %v", mode, targets)
			}
		}
		t.Setenv("USE_AICODE", "true")
		if targets := AntigravityEgressTargets(nil, &cliproxyauth.Auth{}); len(targets) != 3 {
			t.Fatalf("USE_AICODE=true must enable the AICode route, got %v", targets)
		}
	})
	t.Run("AICODE_ENDPOINT_URL takes precedence for the AICode target", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "https://aicode-override.example.com")
		found := false
		for _, target := range AntigravityEgressTargets(cfgWithMode("auto"), &cliproxyauth.Auth{}) {
			if strings.HasPrefix(target, "https://aicode-override.example.com") {
				found = true
			}
		}
		if !found {
			t.Fatal("AICODE_ENDPOINT_URL must be an effective target")
		}
	})
}

func TestAntigravityEgressTargetsIncludeOAuthHostForRefreshableCredentials(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	refreshable := &cliproxyauth.Auth{Metadata: map[string]any{"refresh_token": "r"}}
	found := false
	for _, target := range AntigravityEgressTargets(nil, refreshable) {
		if strings.Contains(target, "oauth2.googleapis.com") {
			found = true
		}
	}
	if !found {
		t.Fatal("a refreshable credential must include the OAuth token endpoint")
	}
	for _, target := range AntigravityEgressTargets(nil, &cliproxyauth.Auth{}) {
		if strings.Contains(target, "oauth2.googleapis.com") {
			t.Fatalf("a credential without a refresh token never contacts the OAuth endpoint: %v", target)
		}
	}
}

func TestAntigravityEgressTargetsIncludeFirstModelProbeEndpoint(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", "")
	auth := &cliproxyauth.Auth{}
	probes := cliproxyauth.AntigravityModelProbeBaseURLs(auth)
	if len(probes) == 0 {
		t.Fatal("expected a default model probe endpoint")
	}
	found := false
	for _, target := range AntigravityEgressTargets(nil, auth) {
		if strings.TrimRight(target, "/") == strings.TrimRight(probes[0], "/") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the first model-probe endpoint %q must be an egress target", probes[0])
	}
}

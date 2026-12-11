package antigravity

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAntigravityAuthFollowsEffectiveClientProfile(t *testing.T) {
	for _, tt := range []struct {
		profile    string
		wantPrefix string
		wantMode   bool
	}{
		{profile: "cli", wantPrefix: "antigravity/cli/", wantMode: false},
		{profile: "hub", wantPrefix: "antigravity/hub/", wantMode: true},
		{profile: "", wantPrefix: "antigravity/hub/", wantMode: true},
	} {
		t.Run("profile="+tt.profile, func(t *testing.T) {
			helper := NewAntigravityAuth(&config.Config{Antigravity: config.AntigravityConfig{ClientProfile: tt.profile, UserAgentPlatform: "linux/amd64"}}, nil)
			if got := helper.shortUserAgent(); !strings.HasPrefix(got, tt.wantPrefix) {
				t.Fatalf("shortUserAgent = %q, want prefix %q", got, tt.wantPrefix)
			}
			body := helper.loadCodeAssistRequestDoc("").String()
			if strings.Contains(body, "FULL_ELIGIBILITY_CHECK") != tt.wantMode {
				t.Fatalf("loadCodeAssist body = %s, want FULL_ELIGIBILITY_CHECK present = %t", body, tt.wantMode)
			}
			if !strings.Contains(body, `"metadata":{"ideType":"ANTIGRAVITY"}`) && !strings.Contains(body, `"ideType":"ANTIGRAVITY"`) {
				t.Fatalf("loadCodeAssist body is missing the IDE metadata: %s", body)
			}
		})
	}
}

// A credential-level Hub user_agent must reset the helper even when the
// global profile is CLI, so the override works in both directions.
func TestAntigravityAuthSetClientProfileOverridesGlobal(t *testing.T) {
	globalCLI := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli", UserAgentPlatform: "linux/amd64"}}
	helper := NewAntigravityAuth(globalCLI, nil)
	if got := helper.shortUserAgent(); !strings.HasPrefix(got, "antigravity/cli/") {
		t.Fatalf("global CLI helper UA = %q, want the CLI family", got)
	}
	helper.SetClientProfile("hub")
	if got := helper.shortUserAgent(); !strings.HasPrefix(got, "antigravity/hub/") {
		t.Fatalf("reset Hub helper UA = %q, want the Hub family", got)
	}
	if body := helper.loadCodeAssistRequestDoc("").String(); !strings.Contains(body, "FULL_ELIGIBILITY_CHECK") {
		t.Fatalf("reset Hub helper body = %s, want FULL_ELIGIBILITY_CHECK", body)
	}
}

func TestAntigravityAuthLoadCodeAssistDocKeepsCompanionProject(t *testing.T) {
	helper := NewAntigravityAuth(&config.Config{}, nil)
	body := helper.loadCodeAssistRequestDoc("projects/fixture-project").String()
	if !strings.Contains(body, "fixture-project") {
		t.Fatalf("loadCodeAssist body dropped the companion project: %s", body)
	}
}

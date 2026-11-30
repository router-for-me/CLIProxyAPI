package executor

import (
	"strings"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityEgressTargetsFollowExecutorRouting(t *testing.T) {
	t.Run("custom CCPA base_url is preserved", func(t *testing.T) {
		auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://custom-ccpa.example.com"}}
		targets := AntigravityEgressTargets(auth)
		if len(targets) == 0 || !strings.HasPrefix(targets[0], "https://custom-ccpa.example.com") {
			t.Fatalf("custom v1internal endpoint must be the first target, got %v", targets)
		}
	})
	t.Run("AICODE_ENDPOINT_URL takes precedence for the AICode target", func(t *testing.T) {
		t.Setenv("AICODE_ENDPOINT_URL", "https://aicode-override.example.com")
		targets := AntigravityEgressTargets(&cliproxyauth.Auth{})
		found := false
		for _, target := range targets {
			if strings.HasPrefix(target, "https://aicode-override.example.com") {
				found = true
			}
		}
		if !found {
			t.Fatalf("AICODE_ENDPOINT_URL must be an effective target, got %v", targets)
		}
	})
	t.Run("defaults cover both routes", func(t *testing.T) {
		t.Setenv("AICODE_ENDPOINT_URL", "")
		if targets := AntigravityEgressTargets(&cliproxyauth.Auth{}); len(targets) != 2 {
			t.Fatalf("expected the default CCPA and AICode targets, got %v", targets)
		}
	})
}

package auth

import (
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestIsClaudeCodeLoginRequiresAnthropicOrigin(t *testing.T) {
	for baseURL, want := range map[string]bool{
		"":                               true,
		"https://api.anthropic.com":      true,
		"https://api.anthropic.com/":     true,
		"https://api.anthropic.com:443":  true,
		"https://api.anthropic.com:8443": false,
		"http://api.anthropic.com":       false,
		"https://gateway.example.com":    false,
		"://invalid":                     false,
	} {
		auth := &coreauth.Auth{
			Provider:   "claude",
			Attributes: map[string]string{"base_url": baseURL},
			Metadata:   map[string]any{"access_token": "sk-ant-oat01-test"},
		}
		if got := IsClaudeCodeLogin(auth); got != want {
			t.Errorf("IsClaudeCodeLogin() with base_url %q = %t, want %t", baseURL, got, want)
		}
	}
}

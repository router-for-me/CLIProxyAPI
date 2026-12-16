package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func assertCodexCloakingIdentity(t *testing.T, headers http.Header, wantUserAgent, wantOriginator string) {
	t.Helper()
	if got := headers.Get("User-Agent"); got != wantUserAgent {
		t.Errorf("User-Agent = %q, want %q", got, wantUserAgent)
	}
	if got := headers.Get("Originator"); got != wantOriginator {
		t.Errorf("Originator = %q, want %q", got, wantOriginator)
	}
}

func TestCodexCloakingIdentityUsesGlobalConfig(t *testing.T) {
	cfg := &config.Config{
		Codex: config.CodexConfig{
			CloakingUserAgent:  "codex_cli_rs/0.178.0 (Mac OS 27.2.1; arm64)",
			CloakingOriginator: "codex_cli_rs",
		},
	}
	auth := &cliproxyauth.Auth{
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": "oauth"},
	}

	req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	applyCodexHeadersFromSources(req, auth, "token", false, cfg, nil)
	assertCodexCloakingIdentity(t, req.Header, cfg.Codex.CloakingUserAgent, cfg.Codex.CloakingOriginator)

	headers := applyCodexWebsocketHeaders(context.Background(), nil, auth, "token", cfg, true)
	assertCodexCloakingIdentity(t, headers, cfg.Codex.CloakingUserAgent, cfg.Codex.CloakingOriginator)
}

func TestCodexCloakingIdentityPerCredentialOverridesGlobal(t *testing.T) {
	cfg := &config.Config{
		Codex: config.CodexConfig{
			CloakingUserAgent:  "global-agent/1.0",
			CloakingOriginator: "global-originator",
		},
		CodexKey: []config.CodexKey{
			{
				APIKey:             "key-1",
				BaseURL:            "https://example.com/v1",
				CloakingUserAgent:  "credential-agent/2.0",
				CloakingOriginator: "credential-originator",
			},
			{
				APIKey:            "key-2",
				BaseURL:           "https://example.com/v1",
				CloakingUserAgent: "partial-agent/3.0",
			},
		},
	}

	for _, tc := range []struct {
		name       string
		key        string
		wantAgent  string
		wantOrigin string
	}{
		{"full override", "key-1", "credential-agent/2.0", "credential-originator"},
		{"partial override", "key-2", "partial-agent/3.0", "global-originator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					"api_key":  tc.key,
					"base_url": "https://example.com/v1",
				},
			}

			req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", nil)
			if err != nil {
				t.Fatal(err)
			}
			applyCodexHeadersFromSources(req, auth, tc.key, false, cfg, nil)
			assertCodexCloakingIdentity(t, req.Header, tc.wantAgent, tc.wantOrigin)

			headers := applyCodexWebsocketHeaders(context.Background(), nil, auth, tc.key, cfg, true)
			assertCodexCloakingIdentity(t, headers, tc.wantAgent, tc.wantOrigin)
		})
	}
}

func TestCodexCloakingIdentityUsesCredentialAttributes(t *testing.T) {
	cfg := &config.Config{
		Codex: config.CodexConfig{
			CloakingUserAgent:  "global-agent/1.0",
			CloakingOriginator: "global-originator",
		},
	}
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"api_key": "key-1",
			cliproxyauth.AttributeCodexCloakUserAgent:  "attribute-agent/4.0",
			cliproxyauth.AttributeCodexCloakOriginator: "attribute-originator",
		},
	}

	req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	applyCodexHeadersFromSources(req, auth, "key-1", false, cfg, nil)
	assertCodexCloakingIdentity(t, req.Header, "attribute-agent/4.0", "attribute-originator")

	headers := applyCodexWebsocketHeaders(context.Background(), nil, auth, "key-1", cfg, true)
	assertCodexCloakingIdentity(t, headers, "attribute-agent/4.0", "attribute-originator")
}

func TestCodexCloakingIdentityIgnoredWhenCloakingDisabled(t *testing.T) {
	cfg := &config.Config{
		Codex: config.CodexConfig{
			DisableCodexCloaking: true,
			CloakingUserAgent:    "cloak-agent/1.0",
			CloakingOriginator:   "cloak-originator",
		},
	}
	auth := &cliproxyauth.Auth{
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": "oauth"},
	}

	req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	applyCodexHeadersFromSources(req, auth, "token", false, cfg, nil)
	assertCodexCloakingIdentity(t, req.Header, codexUserAgent, codexOriginator)

	headers := applyCodexWebsocketHeaders(context.Background(), nil, auth, "token", cfg, true)
	assertCodexCloakingIdentity(t, headers, codexUserAgent, codexOriginator)
}

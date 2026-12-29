package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexCloakingRespectsConfiguredOAuthUserAgent(t *testing.T) {
	modes := []struct {
		name  string
		apply func(t *testing.T, auth *cliproxyauth.Auth, token string, cfg *config.Config, ginHeaders http.Header) http.Header
	}{
		{
			name: "http",
			apply: func(t *testing.T, auth *cliproxyauth.Auth, token string, cfg *config.Config, ginHeaders http.Header) http.Header {
				t.Helper()
				req, errReq := http.NewRequest(http.MethodPost, "https://example.com/responses", nil)
				if errReq != nil {
					t.Fatalf("http.NewRequest() error = %v", errReq)
				}
				req.Header.Set("User-Agent", "existing-ua")
				req.Header.Set("Originator", "existing-origin")
				applyCodexHeadersFromSources(req, auth, token, false, cfg, ginHeaders)
				return req.Header
			},
		},
		{
			name: "sse",
			apply: func(t *testing.T, auth *cliproxyauth.Auth, token string, cfg *config.Config, ginHeaders http.Header) http.Header {
				t.Helper()
				req, errReq := http.NewRequest(http.MethodPost, "https://example.com/responses", nil)
				if errReq != nil {
					t.Fatalf("http.NewRequest() error = %v", errReq)
				}
				req.Header.Set("User-Agent", "existing-ua")
				req.Header.Set("Originator", "existing-origin")
				applyCodexHeadersFromSources(req, auth, token, true, cfg, ginHeaders)
				return req.Header
			},
		},
		{
			name: "websocket-non-native",
			apply: func(_ *testing.T, auth *cliproxyauth.Auth, token string, cfg *config.Config, ginHeaders http.Header) http.Header {
				headers := http.Header{}
				headers.Set("User-Agent", "existing-ua")
				headers.Set("Originator", "existing-origin")
				return applyCodexWebsocketHeaders(context.Background(), headers, auth, token, cfg, false, ginHeaders)
			},
		},
		{
			name: "websocket-native",
			apply: func(_ *testing.T, auth *cliproxyauth.Auth, token string, cfg *config.Config, ginHeaders http.Header) http.Header {
				headers := http.Header{}
				headers.Set("User-Agent", "existing-ua")
				headers.Set("Originator", "existing-origin")
				return applyCodexWebsocketHeaders(context.Background(), headers, auth, token, cfg, true, ginHeaders)
			},
		},
	}

	cases := []struct {
		name     string
		cfg      *config.Config
		auth     *cliproxyauth.Auth
		token    string
		wantUA   string
		wantOrig string
	}{
		{
			name: "configured_oauth_trimmed_overrides_builtin_and_downstream",
			cfg: &config.Config{
				CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "  codex_cli_rs/0.178.0  "},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					"header:User-Agent": "custom-ua",
					"header:Originator": "custom-origin",
				},
			},
			token:    "oauth-token",
			wantUA:   "codex_cli_rs/0.178.0",
			wantOrig: codexOriginator,
		},
		{
			name: "unset_oauth_uses_builtin",
			cfg:  &config.Config{},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
			},
			token:    "oauth-token",
			wantUA:   codexUserAgent,
			wantOrig: codexOriginator,
		},
		{
			name: "blank_oauth_uses_builtin",
			cfg: &config.Config{
				CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "   \t  "},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
			},
			token:    "oauth-token",
			wantUA:   codexUserAgent,
			wantOrig: codexOriginator,
		},
		{
			name: "api_key_ignores_oauth_default",
			cfg: &config.Config{
				CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "codex_cli_rs/0.178.0"},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					"api_key":           "sk-test",
					"header:User-Agent": "custom-ua",
					"header:Originator": "custom-origin",
				},
			},
			token:    "sk-test",
			wantUA:   codexUserAgent,
			wantOrig: codexOriginator,
		},
		{
			name: "nil_auth_ignores_oauth_default",
			cfg: &config.Config{
				CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "codex_cli_rs/0.178.0"},
			},
			auth:     nil,
			token:    "oauth-token",
			wantUA:   codexUserAgent,
			wantOrig: codexOriginator,
		},
		{
			name: "disabled_cloaking_keeps_existing_headers",
			cfg: &config.Config{
				Codex:               config.CodexConfig{DisableCodexCloaking: true},
				CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "codex_cli_rs/0.178.0"},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
			},
			token:    "oauth-token",
			wantUA:   "existing-ua",
			wantOrig: "client-origin",
		},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ginHeaders := http.Header{
						"User-Agent": []string{"client-ua"},
						"Originator": []string{"client-origin"},
					}
					got := mode.apply(t, tc.auth, tc.token, tc.cfg, ginHeaders)
					if ua := got.Get("User-Agent"); ua != tc.wantUA {
						t.Fatalf("User-Agent = %q, want %q", ua, tc.wantUA)
					}
					if orig := got.Get("Originator"); orig != tc.wantOrig {
						t.Fatalf("Originator = %q, want %q", orig, tc.wantOrig)
					}
				})
			}
		})
	}
}

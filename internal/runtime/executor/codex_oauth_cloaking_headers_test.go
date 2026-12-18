package executor

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexCloakingRespectsConfiguredOAuthUserAgent(t *testing.T) {
	const configured = "codex_cli_rs/0.178.0"
	for _, tc := range []struct {
		name       string
		auth       *cliproxyauth.Auth
		configured string
		want       string
	}{
		{"OAuth configured", &cliproxyauth.Auth{Provider: "codex"}, configured, configured},
		{"OAuth trimmed", &cliproxyauth.Auth{Provider: "codex"}, "  " + configured + "  ", configured},
		{"OAuth unset", &cliproxyauth.Auth{Provider: "codex"}, "", codexUserAgent},
		{"OAuth blank", &cliproxyauth.Auth{Provider: "codex"}, "  ", codexUserAgent},
		{"API key isolated", &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"api_key": "test-key"}}, configured, codexUserAgent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: tc.configured}}
			// Cloaking stays enabled. Neither the downstream identity nor existing
			// request headers should override the operator's configured identity.
			clientHeaders := http.Header{"User-Agent": {"old-client/0.1"}, "Originator": {"downstream-origin"}}
			for _, stream := range []bool{false, true} {
				name := "HTTP"
				if stream {
					name = "SSE"
				}
				t.Run(name, func(t *testing.T) {
					req, err := http.NewRequest(http.MethodPost, "https://example.com/responses", nil)
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("User-Agent", "existing-client/0.1")
					applyCodexHeadersFromSources(req, tc.auth, "test-token", stream, cfg, clientHeaders)
					if got := req.Header.Get("User-Agent"); got != tc.want {
						t.Fatalf("User-Agent = %q, want %q", got, tc.want)
					}
					if got := req.Header.Get("Originator"); got != codexOriginator {
						t.Fatalf("Originator = %q, want %q", got, codexOriginator)
					}
				})
			}
			for _, native := range []bool{false, true} {
				name := "WebSocket"
				if native {
					name = "native WebSocket"
				}
				t.Run(name, func(t *testing.T) {
					ctx := contextWithGinHeaders(map[string]string{"User-Agent": "old-client/0.1", "Originator": "downstream-origin"})
					headers := http.Header{"User-Agent": {"existing-client/0.1"}}
					headers = applyCodexWebsocketHeaders(ctx, headers, tc.auth, "test-token", cfg, native)
					if got := headers.Get("User-Agent"); got != tc.want {
						t.Fatalf("User-Agent = %q, want %q", got, tc.want)
					}
					if got := headers.Get("Originator"); got != codexOriginator {
						t.Fatalf("Originator = %q, want %q", got, codexOriginator)
					}
				})
			}
		})
	}
}

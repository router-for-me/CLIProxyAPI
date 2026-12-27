package helps

import (
	"testing"
	"time"

	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestActiveOpenCodeCatalogFallbackRestrictedToDefaultConsole(t *testing.T) {
	now := time.Now()
	newAuth := func(server string) *cliproxyauth.Auth {
		metadata := map[string]any{
			"type":         opencodeauth.ProviderID,
			"auth_kind":    "oauth",
			"access_token": "token",
			"expired":      now.Add(time.Hour).UTC().Format(time.RFC3339),
		}
		attributes := map[string]string{"auth_kind": "oauth"}
		if server != "" {
			metadata["server"] = server
			attributes["server"] = server
		}
		return &cliproxyauth.Auth{
			ID:         "opencode-catalog",
			Provider:   opencodeauth.ProviderID,
			Status:     cliproxyauth.StatusActive,
			Metadata:   metadata,
			Attributes: attributes,
		}
	}
	if got := ActiveOpenCodeCatalog(newAuth(opencodeauth.DefaultConsoleServer), now); got != opencodeauth.FallbackCatalog() {
		t.Fatal("default console did not receive the static fallback catalog before discovery")
	}
	if got := ActiveOpenCodeCatalog(newAuth(""), now); got != opencodeauth.FallbackCatalog() {
		t.Fatal("empty default console did not receive the static fallback catalog before discovery")
	}
	custom := newAuth("https://custom.example/console")
	if got := ActiveOpenCodeCatalog(custom, now); got != nil {
		t.Fatal("custom console fell back to the public opencode.ai catalog before discovery")
	}
	catalog, err := opencodeauth.ParseCatalog([]byte(`{"providers":{"opencode":{"settings":{"baseURL":"https://custom.example/zen/v1"},"models":{"chat":{}}}}}`), now)
	if err != nil {
		t.Fatal(err)
	}
	custom.OpenCodeCatalog = catalog
	if got := ActiveOpenCodeCatalog(custom, now); got != catalog {
		t.Fatal("custom console did not use its discovered catalog")
	}
}

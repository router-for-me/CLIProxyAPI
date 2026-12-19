package configaccess

import (
	"context"
	"net/http"
	"testing"

	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func authenticateWithKey(t *testing.T, keys []sdkconfig.ClientAPIKey, presented string) *sdkaccess.Result {
	t.Helper()
	p := newProvider(sdkaccess.DefaultAccessProviderName, normalizeKeys(keys))
	req, err := http.NewRequest(http.MethodPost, "http://proxy.local/v1/chat/completions", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+presented)
	result, authErr := p.Authenticate(context.Background(), req)
	if authErr != nil {
		t.Fatalf("Authenticate(%q) error: %v", presented, authErr)
	}
	return result
}

func TestAuthenticateReportsConfiguredKeyName(t *testing.T) {
	keys := []sdkconfig.ClientAPIKey{
		{Key: "plain-key"},
		{Key: "named-key", Name: "laptop-claude-code"},
	}

	named := authenticateWithKey(t, keys, "named-key")
	if got := named.Metadata[sdkaccess.MetadataKeyName]; got != "laptop-claude-code" {
		t.Fatalf("named key name = %q, want laptop-claude-code", got)
	}

	plain := authenticateWithKey(t, keys, "plain-key")
	if got, ok := plain.Metadata[sdkaccess.MetadataKeyName]; ok {
		t.Fatalf("plain key reported name %q, want none", got)
	}
}

func TestAuthenticateDuplicateKeyKeepsFirstName(t *testing.T) {
	keys := []sdkconfig.ClientAPIKey{
		{Key: "shared-key", Name: "first"},
		{Key: " shared-key ", Name: "second"},
	}

	result := authenticateWithKey(t, keys, "shared-key")
	if got := result.Metadata[sdkaccess.MetadataKeyName]; got != "first" {
		t.Fatalf("duplicate key name = %q, want first", got)
	}
}

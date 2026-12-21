package auth

import (
	"net/http"
	"testing"
	"time"

	sdk "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestBuiltInGrantCapabilities(t *testing.T) {
	for _, tt := range []struct {
		provider   string
		meta       map[string]any
		reason     string
		background bool
	}{
		{"codex", map[string]any{"siwc": map[string]any{"refresh_token": "inner", "client_id": "app"}}, "", true},
		{"codex", map[string]any{"siwc": map[string]any{"refresh_token": "inner"}}, "missing_refresh_token", true},
		{"claude", map[string]any{"refreshToken": "legacy"}, "", true},
		{"kimi", map[string]any{"refresh_token": "grant"}, "", true},
		{"kimi-ai", map[string]any{"refresh_token": "grant"}, "", true},
		{" Kimi.AI ", map[string]any{"refresh_token": "grant"}, "", true},
		{"kimi.com", map[string]any{"refresh_token": "grant"}, "", true},
		{"google-ultra", map[string]any{"refresh_token": "grant"}, "", true},
		{"xai", nil, "missing_refresh_token", true},
		{"antigravity", nil, "missing_refresh_token", true},
		{"copilot", nil, "missing_refresh_token", true},
		{"meta", map[string]any{"dca_token": "dca:grant"}, "", false},
		{"meta", nil, "missing_dca_token", false},
		{"devin", map[string]any{"session_token": "session"}, "no_refresh_handler", false},
		{"custom", map[string]any{"refresh_token": "grant"}, "no_refresh_handler", false},
	} {
		t.Run(tt.provider+"/"+tt.reason, func(t *testing.T) {
			a := &sdk.Auth{Provider: tt.provider, Metadata: tt.meta}
			if got := BuiltInRefreshReason(a); got != tt.reason {
				t.Fatalf("reason=%q want %q", got, tt.reason)
			}
			if lead := sdk.ProviderRefreshLead(a.Provider, nil); (lead != nil) != tt.background {
				t.Fatalf("unexpected refresh lead %v", lead)
			}
			if tt.reason != "" {
				result, err := RefreshCredential(t.Context(), nil, a, nil)
				if result.Acquired || result.Auth != nil || result.UnsupportedReason != tt.reason || err != nil {
					t.Fatalf("unexpected unsupported result: %v, err=%v", result.UnsupportedReason, err)
				}
			}
		})
	}
}

func TestRefreshCredentialSkipsMetaWithExistingKey(t *testing.T) {
	for _, field := range []string{"api_key", "access_token"} {
		t.Run(field, func(t *testing.T) {
			a := &sdk.Auth{Provider: "meta", Metadata: map[string]any{field: "existing"}}
			if BuiltInRefreshReason(a) != "missing_dca_token" {
				t.Fatal("a key without a device grant cannot be rotated")
			}
			result, err := RefreshCredential(t.Context(), nil, a, nil)
			if err != nil || result.Acquired || result.UnsupportedReason != "" || result.Auth != nil || a.Metadata[field] != "existing" {
				t.Fatalf("expected a skipped acquisition, got acquired=%t reason=%q err=%v", result.Acquired, result.UnsupportedReason, err)
			}
		})
	}
}

func TestRefreshCredentialHonorsCodexEarliestRefresh(t *testing.T) {
	a := &sdk.Auth{Provider: "codex", Metadata: map[string]any{"use_siwc": true, "siwc": map[string]any{
		"refresh_token": "not-due", "client_id": "app", "earliest_refresh_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}}}
	client := &http.Client{Transport: stubRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("attempted refresh before the server deadline")
		return nil, nil
	})}
	out, err := RefreshCredential(t.Context(), nil, a, client)
	if err != nil || out.Auth != nil || out.Acquired || out.UnsupportedReason != "" || a.CodexRefreshPatch != nil {
		t.Fatal("skipped acquisition reported a result")
	}
}

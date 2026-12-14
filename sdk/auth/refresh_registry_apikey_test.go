package auth

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type sdkRefreshCountingRT struct {
	calls *atomic.Int32
}

func (rt sdkRefreshCountingRT) RoundTrip(*http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return nil, errors.New("unexpected upstream OAuth exchange")
}

func TestRefreshRegistrySkipsAPIKeyCredentials(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: sdkRefreshCountingRT{calls: &calls}}

	for _, tc := range []struct {
		name string
		auth *cliproxyauth.Auth
	}{
		{
			name: "kimi explicit apikey",
			auth: &cliproxyauth.Auth{
				Provider:   "kimi",
				Attributes: map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindAPIKey},
				Metadata:   map[string]any{"type": "kimi", "auth_kind": "apikey", "refresh_token": "stray"},
			},
		},
		{
			name: "copilot explicit apikey",
			auth: &cliproxyauth.Auth{
				Provider:   "copilot",
				Attributes: map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindAPIKey},
				Metadata:   map[string]any{"type": "copilot", "auth_kind": "apikey", "refresh_token": "ghu_stray"},
			},
		},
		{
			name: "codex explicit apikey",
			auth: &cliproxyauth.Auth{
				Provider:   "codex",
				Attributes: map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindAPIKey},
				Metadata:   map[string]any{"type": "codex", "auth_kind": "apikey", "refresh_token": "stray"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if reason := BuiltInRefreshReason(tc.auth); reason == "" {
				t.Fatalf("BuiltInRefreshReason() = empty, want unsupported reason")
			}
			res, errRef := RefreshCredential(context.Background(), nil, tc.auth.Clone(), client)
			if errRef != nil || res.Acquired || res.UnsupportedReason == "" {
				t.Fatalf("RefreshCredential() = (%+v, %v), want unsupported result without error", res, errRef)
			}
			if got := calls.Load(); got != 0 {
				t.Fatalf("RefreshCredential() made %d upstream OAuth calls, want 0", got)
			}
		})
	}

	siwcCodex := &cliproxyauth.Auth{
		Provider:   "codex",
		Attributes: map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "codex",
			"auth_kind":     "apikey",
			"use_siwc":      true,
			"refresh_token": "siwc-outer-refresh",
		},
	}
	if reason := BuiltInRefreshReason(siwcCodex); reason != "" {
		t.Fatalf("BuiltInRefreshReason(codex SIWC) = %q, want empty", reason)
	}
}

func TestMetaPluginSetupTokenWithStaticAPIKeyDisallowsDCARefresh(t *testing.T) {
	pluginMeta := &cliproxyauth.Auth{
		ID:       "meta-plugin-setup.json",
		FileName: "meta-plugin-setup.json",
		Provider: "meta",
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:      "setup_token",
			cliproxyauth.AttributeAPIKey:        "sk-static-plugin-meta",
			cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":      "meta",
			"dca_token": "dca:legacy-must-not-mint",
		},
	}
	if got := MetaDCAToken(pluginMeta); got != "" {
		t.Fatalf("MetaDCAToken(plugin setup_token + static api_key) = %q, want empty", got)
	}
	if reason := BuiltInRefreshReason(pluginMeta); reason != "api_key_credential" {
		t.Fatalf("BuiltInRefreshReason(plugin setup_token + static api_key) = %q, want api_key_credential", reason)
	}
}

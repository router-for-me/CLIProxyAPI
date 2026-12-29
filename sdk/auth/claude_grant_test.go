package auth

import (
	"context"
	"errors"
	"testing"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestRefreshClaudeTrimsRefreshTokenWhitespace(t *testing.T) {
	t.Run("whitespace-only refresh_token falls back to legacy refreshToken", func(t *testing.T) {
		var seenRT string
		auth := &cliproxyauth.Auth{
			ID:       "claude-legacy-fallback",
			Provider: "claude",
			Metadata: map[string]any{
				"refresh_token": " \t\n ",
				"refreshToken":  " legacy-rt ",
			},
		}
		updated, err := RefreshClaude(context.Background(), nil, auth, nil, func(_ context.Context, _ *cliproxyauth.Auth, rt string) (*claudeauth.ClaudeTokenData, error) {
			seenRT = rt
			return &claudeauth.ClaudeTokenData{
				AccessToken:  "new-at",
				RefreshToken: "new-rt",
				Expire:       "2099-01-01T00:00:00Z",
			}, nil
		})
		if err != nil {
			t.Fatalf("RefreshClaude() error = %v", err)
		}
		if seenRT != "legacy-rt" {
			t.Fatalf("exchange refresh token = %q, want %q", seenRT, "legacy-rt")
		}
		if got := updated.Metadata["access_token"]; got != "new-at" {
			t.Fatalf("access_token = %#v, want new-at", got)
		}
	})

	t.Run("whitespace-only refresh tokens do not invoke exchange", func(t *testing.T) {
		called := false
		auth := &cliproxyauth.Auth{
			ID:       "claude-whitespace-only",
			Provider: "claude",
			Metadata: map[string]any{
				"refresh_token": "   ",
				"refreshToken":  "\t",
			},
		}
		_, err := RefreshClaude(context.Background(), nil, auth, nil, func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
			called = true
			return nil, errors.New("unexpected exchange call")
		})
		if err != nil {
			t.Fatalf("RefreshClaude() error = %v", err)
		}
		if called {
			t.Fatal("RefreshClaude() invoked exchange for whitespace-only refresh tokens")
		}
	})
}

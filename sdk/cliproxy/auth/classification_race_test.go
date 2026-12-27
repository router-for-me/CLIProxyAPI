package auth_test

import (
	"sync"
	"testing"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAuthKindConcurrentClaudeMetadataWrite(t *testing.T) {
	a := &auth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "token"}}
	var wg sync.WaitGroup
	wg.Go(func() {
		claudeauth.StoreMetadataString(&a.Metadata, "account_uuid", "account")
	})
	got := a.AuthKind()
	wg.Wait()
	if got != auth.AuthKindOAuth {
		t.Fatalf("AuthKind() = %q, want %q", got, auth.AuthKindOAuth)
	}
}

func TestAuthSourceKindConcurrentFileAuthInheritance(t *testing.T) {
	a := &auth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			auth.AttributeAuthKind: auth.AuthKindAPIKey,
			auth.AttributePath:     "codex.json",
		},
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		// Enabling SIWC saves the previous kind in the same attributes map.
		auth.InheritFileAuthKind(a, map[string]any{"use_siwc": true})
	})
	source := a.AuthSourceKind()
	wg.Wait()
	if source != auth.AuthSourceFile || a.AuthKind() != auth.AuthKindOAuth {
		t.Fatalf("source = %q, kind = %q, want file and oauth", source, a.AuthKind())
	}
}

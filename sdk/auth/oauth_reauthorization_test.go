package auth_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func ExamplePrepareOAuthReauthorization() {
	current := &coreauth.Auth{ID: "original", Provider: "codex", Metadata: map[string]any{
		"account_id": "account", "prefix": "team", "disabled": true,
	}}
	target, err := grants.PrepareOAuthReauthorization(current, grants.OAuthRequireSameAccount)
	if err != nil {
		fmt.Println(err)
		return
	}

	// Bind target to the pending session. Use only the result of that login.
	login := &coreauth.Auth{Provider: "codex", Metadata: map[string]any{
		"account_id": "account", "access_token": "new", "refresh_token": "rotated",
	}}
	if errApply := target.Apply(login, nil); errApply != nil {
		fmt.Println(errApply)
		return
	}

	// Recheck the current record and permissions before saving.
	coreauth.MergeExistingAuthMetadata(login, current.Metadata)
	fmt.Println(login.ID, login.Metadata["prefix"], login.Disabled)
	// Output: original team true
}

func TestOAuthReauthorizationTypedStorage(t *testing.T) {
	records := []*coreauth.Auth{
		{Provider: "codex", Storage: &codex.CodexTokenStorage{Email: "u@example.test", AccountID: "id", AccessToken: "a", RefreshToken: "r"}},
		{Provider: "claude", Storage: &claude.ClaudeTokenStorage{Email: "u@example.test", AccountUUID: "id", OrganizationUUID: "org", AccessToken: "a", RefreshToken: "r"}},
		{Provider: "xai", Storage: &xai.TokenStorage{Email: "u@example.test", Subject: "id", AccessToken: "a", RefreshToken: "r"}},
		{Provider: "google-ultra", Storage: &googleultra.GoogleUltraTokenStorage{Email: "u@example.test", AccountID: "id", AccessToken: "a", RefreshToken: "r"}},
		{Provider: "meta", Storage: &meta.MetaTokenStorage{Email: "u@example.test", AuthKind: "oauth", AccessToken: "a", DCAToken: "dca:fixture"}},
	}
	for _, login := range records {
		t.Run(login.Provider, func(t *testing.T) {
			subject := "id"
			if login.Provider == "meta" {
				subject = "u@example.test"
			}
			fields := grants.OAuthAccountIDFields(login.Provider)
			current := &coreauth.Auth{ID: "old", Provider: login.Provider, Metadata: map[string]any{fields[0]: subject, "email": "u@example.test"}}
			if login.Provider == "claude" {
				current.Metadata["organization_uuid"] = "org"
			}
			target, err := grants.PrepareOAuthReauthorization(current, grants.OAuthRequireSameAccount)
			if err != nil {
				t.Fatal(err)
			}
			if errApply := target.Apply(login, nil); errApply != nil || login.ID != "old" {
				t.Fatalf("storage identity: %v", errApply)
			}
		})
	}
}

func TestOAuthReauthorizationSessionRoundTrip(t *testing.T) {
	current := &coreauth.Auth{ID: "original", Provider: "codex", FileName: "old.json",
		Metadata:   map[string]any{"account_id": "id", "access_token": "sensitive-access", "refresh_token": "sensitive-grant"},
		Attributes: map[string]string{"session_token": "sensitive-key", coreauth.AttributePath: "root/old.json"},
		ProxyURL:   "sensitive-proxy", Storage: &codex.CodexTokenStorage{RefreshToken: "sensitive-storage"}}
	for _, policy := range []grants.OAuthReauthorizationPolicy{grants.OAuthRequireSameAccount, grants.OAuthFileCompatibility} {
		target, err := grants.PrepareOAuthReauthorization(current, policy)
		if err != nil {
			t.Fatal(err)
		}
		b, errEncode := json.Marshal(target)
		if errEncode != nil || bytes.Contains(b, []byte("sensitive-")) {
			t.Fatal("session retained credential data")
		}
		var restored grants.OAuthReauthorizationTarget
		if errDecode := json.Unmarshal(b, &restored); errDecode != nil || restored != target {
			t.Fatal("session did not round-trip")
		}
		login := &coreauth.Auth{Provider: "codex", Metadata: map[string]any{"account_id": "id", "access_token": "a", "refresh_token": "r"}}
		if errApply := restored.Apply(login, nil); errApply != nil || login.ID != current.ID {
			t.Fatalf("restored target: %v", errApply)
		}
		if (login.FileName == current.FileName) != (policy == grants.OAuthFileCompatibility) {
			t.Fatal("unexpected file policy after restore")
		}
		restored.Policy = 255
		if errApply := restored.Apply(login, nil); !errors.Is(errApply, grants.ErrOAuthInvalidTarget) {
			t.Fatal("unknown session policy accepted")
		}
	}
}

func TestOAuthReauthorizationXAIKeepsKnownFields(t *testing.T) {
	target := fileLoginTarget(t, &coreauth.Auth{ID: "custom.json", Provider: "xai", Metadata: map[string]any{"sub": "CaseSensitive", "email": "user@example.test"}})
	for _, storage := range []*xai.TokenStorage{{Email: "user@example.test"}, {Subject: "CaseSensitive"}} {
		record := &coreauth.Auth{Provider: "xai", Label: "xAI", Storage: storage}
		missingEmail := storage.Email == ""
		if errApply := target.Apply(record, nil); errApply != nil {
			t.Fatal(errApply)
		}
		if storage.Email != target.Email || storage.Subject != target.AccountID {
			t.Fatal("storage was not updated")
		}
		if missingEmail && (record.Metadata["email"] != target.Email || record.Label != target.Email) {
			t.Fatal("email or label not restored")
		}
		if !missingEmail && record.Metadata["sub"] != target.AccountID {
			t.Fatal("subject not restored")
		}
	}
}

func TestOAuthReauthorizationSameAccount(t *testing.T) {
	cases := []struct{ provider, key string }{
		{"codex", "account_id"},
		{"codex", "accountId"},
		{"codex", "chatgpt_account_id"},
		{"codex", "chatgptAccountId"},
		{"claude", "account_uuid"},
		{"antigravity", "antigravity_account_binding"},
		{"xai", "sub"},
		{"devin", "user_id"},
		{"google-ultra", "account_id"},
		{"copilot", "account_id"},
		{"meta", "email"},
	}
	for _, tc := range cases {
		t.Run(tc.provider+"/"+tc.key, func(t *testing.T) {
			fields := grants.OAuthAccountIDFields(tc.provider)
			if !slices.Contains(fields, tc.key) {
				t.Fatal("account field missing")
			}
			original := &coreauth.Auth{ID: "stable-id", Provider: tc.provider, FileName: "existing.json",
				Metadata: map[string]any{tc.key: " Example ", "access_token": "old", "disabled": true}}
			target, err := grants.PrepareOAuthReauthorization(original, grants.OAuthRequireSameAccount)
			if err != nil {
				t.Fatal(err)
			}
			subject := "Example"
			if tc.provider == "codex" || tc.provider == "meta" {
				subject = "example"
			}
			if target.AccountID != subject {
				t.Fatal("unexpected normalized subject")
			}
			// A session must not keep references to the stored credential.
			original.Metadata[tc.key] = "unrelated"
			login := &coreauth.Auth{ID: "temporary", Provider: tc.provider, Metadata: map[string]any{
				fields[0]: subject, "access_token": "fresh", "auth_kind": "oauth",
			}}
			switch tc.provider {
			case "devin":
				delete(login.Metadata, "access_token")
				login.Metadata["session_token"] = "fresh"
				login.Metadata["api_key"] = "fresh"
			case "meta":
				login.Metadata["dca_token"] = "dca:fixture"
			default:
				login.Metadata["refresh_token"] = "rotated"
			}
			if errApply := target.Apply(login, nil); errApply != nil {
				t.Fatal(errApply)
			}
			tokenKey := "access_token"
			if tc.provider == "devin" {
				tokenKey = "session_token"
			}
			if login.ID != original.ID || login.Metadata[tokenKey] != "fresh" ||
				original.Metadata["access_token"] != "old" || login.FileName != "" || len(login.Attributes) != 0 {
				t.Fatal("unexpected database login binding")
			}
		})
	}
}

func TestOAuthReauthorizationStrictRejectionIsAtomic(t *testing.T) {
	current := &coreauth.Auth{ID: "current", Provider: "claude", Metadata: map[string]any{
		"account_uuid": "account", "organization_uuid": "org", "email": "user@example.test",
	}}
	target, err := grants.PrepareOAuthReauthorization(current, grants.OAuthRequireSameAccount)
	if err != nil {
		t.Fatal(err)
	}
	base := &coreauth.Auth{ID: "new", FileName: "new.json", Provider: "claude",
		Attributes: map[string]string{coreauth.AttributePath: "new.json"},
		Metadata:   map[string]any{"account_uuid": "account", "organization_uuid": "org", "email": "USER@example.test", "access_token": "fresh", "refresh_token": "grant"},
	}
	if errApply := target.Apply(nil, nil); !errors.Is(errApply, grants.ErrOAuthInvalidTarget) {
		t.Fatal("nil login accepted")
	}
	if errPlugin := target.ApplyPlugin("claude", []*coreauth.Auth{base}); !errors.Is(errPlugin, grants.ErrOAuthInvalidTarget) || base.ID != "new" {
		t.Fatal("a strict target accepted a plugin login")
	}
	cases := []struct {
		name   string
		change func(*coreauth.Auth)
		want   error
	}{
		{"different provider", func(a *coreauth.Auth) { a.Provider = "codex" }, grants.ErrOAuthProviderMismatch},
		{"different account", func(a *coreauth.Auth) { a.Metadata["account_uuid"] = "another" }, grants.ErrOAuthAccountMismatch},
		{"different organization", func(a *coreauth.Auth) { a.Metadata["organization_uuid"] = "another" }, grants.ErrOAuthAccountMismatch},
		{"missing organization", func(a *coreauth.Auth) { delete(a.Metadata, "organization_uuid") }, grants.ErrOAuthAccountMismatch},
		{"missing email", func(a *coreauth.Auth) { delete(a.Metadata, "email") }, grants.ErrOAuthAccountMismatch},
		{"missing subject", func(a *coreauth.Auth) { delete(a.Metadata, "account_uuid") }, grants.ErrOAuthIdentityUnavailable},
		{"missing access", func(a *coreauth.Auth) { delete(a.Metadata, "access_token") }, grants.ErrOAuthIncompleteGrant},
		{"missing renewal", func(a *coreauth.Auth) { delete(a.Metadata, "refresh_token") }, grants.ErrOAuthIncompleteGrant},
		{"static key", func(a *coreauth.Auth) { a.Metadata["auth_kind"] = "apikey" }, grants.ErrOAuthIncompleteGrant},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := base.Clone()
			tc.change(record)
			before := record.Clone()
			errApply := target.Apply(record, func(string, string) bool { return true })
			if !errors.Is(errApply, tc.want) {
				t.Fatalf("error = %v, want %v", errApply, tc.want)
			}
			if record.ID != before.ID || record.FileName != before.FileName || !reflect.DeepEqual(record.Attributes, before.Attributes) ||
				!reflect.DeepEqual(record.Metadata, before.Metadata) {
				t.Fatal("rejected login was mutated")
			}
		})
	}
	if errApply := target.Apply(base, nil); errApply != nil {
		t.Fatal(errApply)
	}
}

func TestOAuthReauthorizationPolicies(t *testing.T) {
	strict := grants.OAuthRequireSameAccount
	compat := grants.OAuthFileCompatibility
	for _, tc := range []struct {
		name   string
		auth   *coreauth.Auth
		policy grants.OAuthReauthorizationPolicy
		want   error
	}{
		{"nil", nil, compat, grants.ErrOAuthInvalidTarget},
		{"empty ID", &coreauth.Auth{Provider: "codex"}, strict, grants.ErrOAuthInvalidTarget},
		{"unknown policy", &coreauth.Auth{ID: "test"}, 255, grants.ErrOAuthInvalidTarget},
		{"static", &coreauth.Auth{ID: "test", Provider: "codex", Metadata: map[string]any{"account_id": "foo", "auth_kind": "apikey"}}, strict, grants.ErrOAuthInvalidTarget},
		{"email alone", &coreauth.Auth{ID: "test", Provider: "codex", Metadata: map[string]any{"email": "a@example.test"}}, strict, grants.ErrOAuthIdentityUnavailable},
		{"unregistered", &coreauth.Auth{ID: "test", Provider: "custom", Metadata: map[string]any{"account_id": "account"}}, strict, grants.ErrOAuthIdentityUnavailable},
		{"unsupported identity", &coreauth.Auth{ID: "test", Provider: "kimi", Metadata: map[string]any{"account_id": "unverified"}}, strict, grants.ErrOAuthIdentityUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := grants.PrepareOAuthReauthorization(tc.auth, tc.policy); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	for _, provider := range []string{"kimi", "kimi-ai"} {
		t.Run(provider, func(t *testing.T) {
			old := &coreauth.Auth{ID: "original", Provider: provider, Metadata: map[string]any{"device_id": "per-login", "refresh_token": "first"}}
			if _, err := grants.PrepareOAuthReauthorization(old, strict); !errors.Is(err, grants.ErrOAuthIdentityUnavailable) {
				t.Fatal("Kimi device cannot establish account identity")
			}
			target, err := grants.PrepareOAuthReauthorization(old, compat)
			if err != nil {
				t.Fatal(err)
			}
			next := &coreauth.Auth{ID: "new", Provider: provider, Metadata: map[string]any{"device_id": "next", "refresh_token": "second"}}
			if errApply := target.Apply(next, nil); errApply != nil || next.ID != old.ID {
				t.Fatalf("file recovery: %v", errApply)
			}
		})
	}
}

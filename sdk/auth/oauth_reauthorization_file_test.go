package auth_test

import (
	"errors"
	"reflect"
	"testing"

	grants "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func fileLoginTarget(t *testing.T, current *coreauth.Auth) grants.OAuthReauthorizationTarget {
	t.Helper()
	target, err := grants.PrepareOAuthReauthorization(current, grants.OAuthFileCompatibility)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func TestOAuthReauthorizationDomain(t *testing.T) {
	for _, tc := range []struct {
		provider, domain, want string
	}{
		{"kimi", "kimi.ai", "kimi-ai"},
		{"KIMI", "kimi.com", "kimi"},
		{"kimi-ai", "kimi.com", ""},
		{"kimi-ai", "kimi.ai", "kimi-ai"},
		{"kimi", "unsupported", ""},
		{" kimi ", "", "kimi"},
		{"plugin", "custom", "plugin"},
	} {
		got, ok := grants.NormalizeOAuthProviderWithDomain(tc.provider, tc.domain)
		if got != tc.want || ok != (tc.want != "") {
			t.Fatalf("%s, %s: got (%q, %t)", tc.provider, tc.domain, got, ok)
		}
	}
}

func TestOAuthReauthorizationFileBinding(t *testing.T) {
	for _, tc := range []struct{ name, id, file, path, wantFile, wantSource string }{
		{"explicit path", "sub/account.json", "account.json", "root/sub/account.json", "account.json", "root/sub/account.json"},
		{"nested", "sub/account.json", "account.json", "", "sub/account.json", "sub/account.json"},
		{"windows", "sub\\account.json", "account.json", "", "sub\\account.json", "sub\\account.json"},
		{"file only", "stable", "account.json", "", "account.json", "account.json"},
		{"id only", "stable.json", "", "", "stable.json", "stable.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := fileLoginTarget(t, &coreauth.Auth{ID: tc.id, FileName: tc.file, Provider: "claude",
				Metadata:   map[string]any{"account_uuid": " account ", "organization_uuid": "team", "email": "user@example.test"},
				Attributes: map[string]string{coreauth.AttributePath: tc.path},
			})
			record := &coreauth.Auth{ID: "generated", FileName: "generated.json", Provider: "claude",
				Attributes: map[string]string{coreauth.AttributePath: "unrelated", coreauth.AttributeSource: "unrelated", "note": "keep"},
				Metadata:   map[string]any{"email": "USER@example.test", "account_uuid": "ACCOUNT", "organization_uuid": "TEAM", "access_token": "new"},
			}
			if errApply := target.Apply(record, nil); errApply != nil {
				t.Fatal(errApply)
			}
			if record.ID != tc.id || record.FileName != tc.wantFile || record.Attributes[coreauth.AttributeSource] != tc.wantSource ||
				record.Attributes[coreauth.AttributePath] != tc.path || record.Attributes["note"] != "keep" || record.Metadata["access_token"] != "new" {
				t.Fatal("did not bind the original credential destination")
			}
			if _, hasPath := record.Attributes[coreauth.AttributePath]; hasPath != (tc.path != "") {
				t.Fatal("stale path attribute")
			}
		})
	}
}

func TestOAuthReauthorizationFileMatch(t *testing.T) {
	for _, tc := range []struct {
		name, provider, incoming string
		prior, next              map[string]any
		filename                 string
		want                     error
	}{
		{"known organization", "claude", "claude", map[string]any{"email": "u", "organization_uuid": "org"}, map[string]any{"email": "u", "organization_uuid": "other"}, "account", grants.ErrOAuthAccountMismatch},
		{"missing organization", "claude", "claude", map[string]any{"email": "u", "organization_uuid": "org"}, map[string]any{"email": "u"}, "account", grants.ErrOAuthAccountMismatch},
		{"missing known account", "codex", "codex", map[string]any{"account_id": "a", "email": "u"}, map[string]any{"email": "u"}, "account", grants.ErrOAuthAccountMismatch},
		{"identity missing", "codex", "codex", nil, nil, "account", grants.ErrOAuthAccountMismatch},
		{"legacy matching filename", "codex", "codex", nil, map[string]any{"account_id": "a"}, "account", nil},
		{"legacy different filename", "codex", "codex", nil, map[string]any{"account_id": "a"}, "unrelated", grants.ErrOAuthAccountMismatch},
		{"mismatched provider", "codex", "claude", map[string]any{"email": "u"}, map[string]any{"email": "u"}, "account", grants.ErrOAuthProviderMismatch},
		{"different Kimi domains", "kimi", "kimi-ai", nil, nil, "account", grants.ErrOAuthProviderMismatch},
		{"Kimi domain inferred", "kimi", "kimi-ai", map[string]any{"domain": "kimi.ai"}, nil, "other", nil},
		{"xAI subject case", "xai", "xai", map[string]any{"sub": "A", "email": "u"}, map[string]any{"sub": "a", "email": "u"}, "account", grants.ErrOAuthAccountMismatch},
		{"xAI email conflict", "xai", "xai", map[string]any{"sub": "A", "email": "u"}, map[string]any{"sub": "A", "email": "v"}, "account", grants.ErrOAuthAccountMismatch},
		{"xAI disjoint", "xai", "xai", map[string]any{"sub": "A"}, map[string]any{"email": "u"}, "account", grants.ErrOAuthAccountMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := fileLoginTarget(t, &coreauth.Auth{ID: "account.json", Provider: tc.provider, Metadata: tc.prior})
			login := &coreauth.Auth{ID: "generated", FileName: tc.filename, Provider: tc.incoming, Metadata: tc.next}
			before := coreauth.CloneMetadata(login.Metadata)
			err := target.Apply(login, nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if tc.want != nil && (login.ID != "generated" || login.FileName != tc.filename || login.Attributes != nil || !reflect.DeepEqual(before, login.Metadata)) {
				t.Fatal("failed file match changed the login")
			}
		})
	}
}

type pluginLoginStorage struct {
	raw   string
	saved map[string]any
}

func (s *pluginLoginStorage) SaveTokenToFile(string) error {
	return errors.New("SDK must not save files")
}
func (s *pluginLoginStorage) RawJSON() []byte                 { return []byte(s.raw) }
func (s *pluginLoginStorage) SetMetadata(meta map[string]any) { s.saved = meta }

func TestOAuthReauthorizationPlugin(t *testing.T) {
	prior := &coreauth.Auth{ID: "trusted.json", Provider: "portal",
		Metadata: map[string]any{"account_id": "primary"}, Attributes: map[string]string{"account_id": "fallback", "account_email": "person@example.test"},
		Storage: &pluginLoginStorage{raw: `{"organization_uuid":"org","account_id":"ignored","email":"ignored"}`},
	}
	target := fileLoginTarget(t, prior)
	if target.AccountID != "primary" || target.Email != "person@example.test" || target.OrganizationID != "org" {
		t.Fatal("incorrect identity precedence")
	}
	storage := &pluginLoginStorage{raw: `{"email":"person@example.test","account_id":"primary","organization_uuid":"org"}`}
	login := &coreauth.Auth{ID: "temporary", Provider: "plugin", Storage: storage}
	for _, records := range [][]*coreauth.Auth{nil, {nil}, {login, login}} {
		if errApply := target.ApplyPlugin("portal", records); !errors.Is(errApply, grants.ErrOAuthInvalidTarget) {
			t.Fatalf("unexpected plugin result: %v", errApply)
		}
	}
	if login.ID != "temporary" || storage.saved != nil {
		t.Fatal("ambiguous plugin login was applied")
	}
	other := &coreauth.Auth{ID: "other", Provider: "plugin", Storage: storage, Metadata: map[string]any{"account_id": "another"}}
	if errMismatch := target.ApplyPlugin("portal", []*coreauth.Auth{other}); !errors.Is(errMismatch, grants.ErrOAuthAccountMismatch) ||
		other.ID != "other" || other.Attributes != nil || storage.saved != nil {
		t.Fatal("mismatched plugin login modified the credential or portal")
	}
	if errApply := target.ApplyPlugin(" Sibling ", []*coreauth.Auth{login}); errApply != nil {
		t.Fatal(errApply)
	}
	if login.ID != prior.ID || login.Provider != "plugin" || login.Attributes["oauth_provider"] != "sibling" ||
		login.Metadata["oauth_provider"] != "sibling" || storage.saved["oauth_provider"] != "sibling" {
		t.Fatal("plugin portal binding not preserved")
	}
	alias := &coreauth.Auth{ID: "alias", Provider: "sibling", Storage: storage}
	if errAlias := target.Apply(alias, func(a, b string) bool { return a == "portal" && b == "sibling" }); errAlias != nil {
		t.Fatal(errAlias)
	}
}

func TestOAuthReauthorizationLegacyIdentitySources(t *testing.T) {
	if got := grants.ResolveOAuthIdentity(nil, grants.OAuthRequireSameAccount); got != (grants.OAuthIdentity{}) {
		t.Fatal("nil credential returned an identity")
	}
	current := &coreauth.Auth{ID: "custom.json", Provider: "xai",
		Attributes: map[string]string{"sub": " CaseSensitive ", "account_email": "user@example.test"},
	}
	id := grants.ResolveOAuthIdentity(current, grants.OAuthRequireSameAccount)
	if id.AccountID != "CaseSensitive" || id.Email != "user@example.test" {
		t.Fatal("identity fields in attributes were ignored")
	}
	strict, err := grants.PrepareOAuthReauthorization(current, grants.OAuthRequireSameAccount)
	if err != nil {
		t.Fatal(err)
	}
	partial := &coreauth.Auth{Provider: "xai", Metadata: map[string]any{
		"email": id.Email, "access_token": "new", "refresh_token": "rotated",
	}}
	if errApply := strict.Apply(partial, nil); !errors.Is(errApply, grants.ErrOAuthIdentityUnavailable) {
		t.Fatal("strict identity matching accepted an xAI login without a subject")
	}
	if errFile := fileLoginTarget(t, current).Apply(partial, nil); errFile != nil || partial.Metadata["sub"] != id.AccountID {
		t.Fatal("legacy xAI login did not recover the known subject")
	}
}

func TestOAuthReauthorizationLegacyFilenameFallback(t *testing.T) {
	target := fileLoginTarget(t, &coreauth.Auth{ID: "custom.json", Provider: "codex"})
	login := &coreauth.Auth{ID: "custom", Provider: "codex", Metadata: map[string]any{"email": "person@example.test"}}
	if err := target.Apply(login, nil); err != nil || login.ID != "custom.json" || login.FileName != "custom.json" {
		t.Fatal("login ID without extension did not match the original filename")
	}
}

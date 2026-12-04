package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityLoginFileReusesProvenLegacyIdentity(t *testing.T) {
	const email, oldToken = "legacy@example.test", "old-access-token"
	for _, tc := range []struct {
		name, subject string
		identityErr   error
		wantRecovery  bool
	}{
		{name: "verified same account", subject: "10001"},
		{name: "other account", subject: "10002", wantRecovery: true},
		{name: "legacy identity unavailable", identityErr: errors.New("unavailable"), wantRecovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := NewFileTokenStore()
			store.SetBaseDir(dir)
			legacy := BuildAntigravityAuth(&AntigravityTokenResponse{AccessToken: oldToken, RefreshToken: "old-refresh", ExpiresIn: 3600}, email, "project-example")
			legacy.Disabled = true
			legacy.Metadata["excluded_models"] = "excluded-*"
			legacy.Metadata["proxy_url"] = "direct"
			legacy.Metadata["scope"] = antigravity.AICodeScope
			legacy.Metadata["aicode_scope_granted"] = true
			path, errSave := store.Save(coreauth.WithAuthCreationIntent(t.Context()), legacy)
			if errSave != nil {
				t.Fatal(errSave)
			}
			record := newAntigravityLoginFixture(email, "10001")
			ctx, errPrepare := prepareAntigravityLoginSave(t.Context(), store, record, func(_ context.Context, bearer string) (string, string, error) {
				if bearer != oldToken {
					t.Fatal("checked a bearer other than the candidate legacy credential")
				}
				return email, tc.subject, tc.identityErr
			})
			if tc.wantRecovery {
				if !errors.Is(errPrepare, errAntigravityLoginRecovery) {
					t.Fatalf("expected explicit recovery, got %v", errPrepare)
				}
				if _, errDirect := store.Save(coreauth.WithAuthCreationIntent(t.Context()), record); !errors.Is(errDirect, errAntigravityLoginRecovery) {
					t.Fatalf("direct store save created a second credential: %v", errDirect)
				}
			} else {
				if errPrepare != nil {
					t.Fatal(errPrepare)
				}
				if saved, errReplace := store.Save(coreauth.WithAuthCreationIntent(ctx), record); errReplace != nil || saved != path {
					t.Fatalf("legacy file not refreshed in place: %s, %v", saved, errReplace)
				}
			}
			entries, errList := store.List(t.Context())
			if errList != nil || len(entries) != 1 || entries[0].ID != legacy.ID || !entries[0].Disabled || entries[0].ProxyURL != "direct" || entries[0].Metadata["excluded_models"] != "excluded-*" {
				t.Fatalf("stored credential policy or identity changed: %v", errList)
			}
			got := entries[0].Metadata
			if tc.wantRecovery {
				if got["access_token"] != oldToken || got[antigravity.LoginAccountBindingKey] != nil {
					t.Fatal("unverified login changed credentials")
				}
			} else if got["access_token"] != "new-access-token" || got[antigravity.LoginAccountBindingKey] != antigravity.LoginAccountBinding("10001") || got["aicode_scope_granted"] != false || got["scope"] != "" {
				t.Fatal("replacement did not persist new binding and current grant")
			}
		})
	}
}

func newAntigravityLoginFixture(email, subject string) *coreauth.Auth {
	return BuildAntigravityLoginAuth(&antigravity.TokenResponse{AccessToken: "new-access-token", RefreshToken: "new-refresh", ExpiresIn: 3600}, email, subject, antigravity.LoginProject{ID: "project-example"})
}

func TestAntigravityLoginPrefersPersistedBackendPolicy(t *testing.T) {
	const subject = "10001"
	previous := newAntigravityLoginFixture("old@example.test", subject)
	previous.ID = "antigravity-old@example.test.json"
	previous.FileName = previous.ID
	previous.Metadata["disabled"] = true
	previous.Metadata["excluded-models"] = "private-*"
	previous.Metadata["proxy_url"] = "direct"
	store := &antigravityLoginTestStore{previous: previous}
	manager := NewManager(store)
	current := newAntigravityLoginFixture("new@example.test", subject)
	record, _, errSave := manager.saveAntigravityLogin(t.Context(), &config.Config{AuthDir: t.TempDir()}, current, "")
	if errSave != nil || store.saved == nil || record.ID != previous.ID || record.FileName != previous.FileName || !record.Disabled || record.Status != coreauth.StatusDisabled || record.ProxyURL != "direct" || record.Metadata["excluded-models"] != "private-*" {
		t.Fatalf("backend record was not refreshed in place with its policy: %v", errSave)
	}
}

type antigravityLoginTestStore struct {
	previous, saved *coreauth.Auth
}

func (s *antigravityLoginTestStore) List(context.Context) ([]*coreauth.Auth, error) {
	return []*coreauth.Auth{s.previous}, nil
}

func (s *antigravityLoginTestStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	s.saved = auth.Clone()
	return auth.ID, nil
}

func (s *antigravityLoginTestStore) Delete(context.Context, string) error {
	return errors.New("unexpected deletion")
}

func TestAntigravityLoginFileDoesNotOverwriteOtherCredential(t *testing.T) {
	token := &antigravity.TokenResponse{AccessToken: "mock-access-token", RefreshToken: "mock-refresh-token", ExpiresIn: 3600}
	project := antigravity.LoginProject{ID: "project-example"}
	a := BuildAntigravityLoginAuth(token, "first@example.test", "10001", project)
	b := BuildAntigravityLoginAuth(token, "first@example.test", "10002", project)
	if a == nil || b == nil || a.FileName == b.FileName || strings.Contains(a.FileName, "first@example.test") || a.Metadata["aicode_scope_granted"] != false {
		t.Fatal("new login filenames must be private and bound to distinct subjects without assuming aicode scope")
	}
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	ctx := coreauth.WithAuthCreationIntent(t.Context())
	if _, err := store.Save(ctx, a); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, a.FileName)
	before, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	b.FileName = a.FileName
	if _, err := store.Save(ctx, b); err == nil {
		t.Fatal("file store allowed a different account to overwrite the credential")
	}
	after, errRead := os.ReadFile(path)
	if errRead != nil || string(after) != string(before) {
		t.Fatal("existing credential changed on rejected login")
	}
}

func TestAntigravityReloginReplacesPaidTier(t *testing.T) {
	const subject = "10001"
	for _, tc := range []struct{ discovered, want string }{
		{"g1-ultra-tier", "g1-ultra-tier"}, {"", ""}, {"free-tier", ""},
	} {
		previous := newAntigravityLoginFixture("existing@example.test", subject)
		previous.Metadata["paid_tier"] = "g1-pro-tier"
		store := &antigravityLoginTestStore{previous: previous}
		current := BuildAntigravityLoginAuth(&antigravity.TokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 3600},
			"existing@example.test", subject, antigravity.LoginProject{ID: "project-example", PaidTier: tc.discovered})
		if _, _, err := NewManager(store).saveAntigravityLogin(t.Context(), &config.Config{AuthDir: t.TempDir()}, current, ""); err != nil || store.saved == nil {
			t.Fatalf("saving verified tier %q: %v", tc.discovered, err)
		}
		tier, exists := store.saved.Metadata["paid_tier"]
		if tc.want == "" && exists || tc.want != "" && tier != tc.want {
			t.Fatalf("saved tier = %v, present=%t; want tier %q (absent when empty)", tier, exists, tc.want)
		}
	}
}

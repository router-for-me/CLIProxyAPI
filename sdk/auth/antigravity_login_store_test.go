package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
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

func TestSaveAntigravityLoginClearsStalePathAndHonorsBeforeSaveHook(t *testing.T) {
	const (
		email   = "hook-user@example.test"
		subject = "10001"
	)
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)

	existing := newAntigravityLoginFixture(email, subject)
	existing.ID = "antigravity-" + email + ".json"
	existing.FileName = existing.ID
	existingPath, errSeed := store.Save(coreauth.WithAuthCreationIntent(t.Context()), existing)
	if errSeed != nil {
		t.Fatalf("seed existing credential: %v", errSeed)
	}

	// 1. beforeSave error aborts persistence without mutating disk.
	aborted := newAntigravityLoginFixture(email, subject)
	aborted.Metadata["access_token"] = "aborted-token"
	var ownerErr error
	if _, errAbort := SaveAntigravityLogin(t.Context(), store, &config.Config{AuthDir: dir}, aborted, "", nil, func(saveCtx context.Context, prepared *coreauth.Auth) error {
		ownerErr = VerifyAntigravityExistingRuntimeOwner(saveCtx, prepared, existing)
		if prepared.ID != existing.ID {
			t.Fatalf("prepared.ID = %q, want %q", prepared.ID, existing.ID)
		}
		return errors.New("hook rejected")
	}); errAbort == nil {
		t.Fatal("expected SaveAntigravityLogin to return beforeSave error")
	}
	if ownerErr != nil {
		t.Fatalf("VerifyAntigravityExistingRuntimeOwner returned unexpected error: %v", ownerErr)
	}

	// 2. Stale AttributePath pointing at canonical filename does not bypass adopted existing filename.
	replacement := newAntigravityLoginFixture(email, subject)
	replacement.Metadata["access_token"] = "updated-token"
	replacement.Attributes = map[string]string{
		coreauth.AttributePath:   filepath.Join(dir, replacement.FileName),
		coreauth.AttributeSource: filepath.Join(dir, replacement.FileName),
	}
	savedPath, errSave := SaveAntigravityLogin(t.Context(), store, &config.Config{AuthDir: dir}, replacement, "", nil, nil)
	if errSave != nil || savedPath != existingPath {
		t.Fatalf("savedPath = %q (err=%v), want %q", savedPath, errSave, existingPath)
	}
	if _, errStat := os.Stat(filepath.Join(dir, "antigravity-"+antigravity.LoginAccountBinding(subject)+".json")); !os.IsNotExist(errStat) {
		t.Fatalf("stale canonical AttributePath created duplicate file: %v", errStat)
	}
}

func TestSaveAntigravityLoginPreservesConcurrentPolicyEditDuringIdentityCheck(t *testing.T) {
	const (
		email    = "concurrent-edit@example.test"
		subject  = "10001"
		oldToken = "old-valid-token"
	)

	t.Run("file_store", func(t *testing.T) {
		dir := t.TempDir()
		store := NewFileTokenStore()
		store.SetBaseDir(dir)

		legacy := BuildAntigravityAuth(&AntigravityTokenResponse{AccessToken: oldToken, RefreshToken: "old-refresh", ExpiresIn: 3600}, email, "project-example")
		legacyPath, errSeed := store.Save(coreauth.WithAuthCreationIntent(t.Context()), legacy)
		if errSeed != nil {
			t.Fatalf("seed legacy file: %v", errSeed)
		}

		record := newAntigravityLoginFixture(email, subject)
		record.Metadata["access_token"] = "fresh-access-token"
		savedPath, errSave := SaveAntigravityLogin(t.Context(), store, &config.Config{AuthDir: dir}, record, "", func(_ context.Context, bearer string) (string, string, error) {
			if bearer != oldToken {
				t.Fatalf("checked unexpected bearer %q", bearer)
			}
			// Simulate an operator disabling the account and setting proxy_url while userInfo is in flight.
			raw, errRead := os.ReadFile(legacyPath)
			if errRead != nil {
				return "", "", errRead
			}
			var doc map[string]any
			if errUnmarshal := json.Unmarshal(raw, &doc); errUnmarshal != nil {
				return "", "", errUnmarshal
			}
			doc["disabled"] = true
			doc["proxy_url"] = "http://127.0.0.1:9000"
			updatedRaw, errMarshal := json.Marshal(doc)
			if errMarshal != nil {
				return "", "", errMarshal
			}
			if errWrite := os.WriteFile(legacyPath, updatedRaw, 0o600); errWrite != nil {
				return "", "", errWrite
			}
			return email, subject, nil
		}, nil)
		if errSave != nil || savedPath != legacyPath {
			t.Fatalf("SaveAntigravityLogin = (%q, %v), want (%q, nil)", savedPath, errSave, legacyPath)
		}

		savedRaw, errRead := os.ReadFile(legacyPath)
		if errRead != nil {
			t.Fatalf("read saved file: %v", errRead)
		}
		var saved map[string]any
		if errUnmarshal := json.Unmarshal(savedRaw, &saved); errUnmarshal != nil {
			t.Fatalf("unmarshal saved file: %v", errUnmarshal)
		}
		if saved["disabled"] != true || saved["proxy_url"] != "http://127.0.0.1:9000" || saved["access_token"] != "fresh-access-token" {
			t.Fatalf("concurrent policy edit was clobbered: %#v", saved)
		}
	})

	t.Run("non_file_store", func(t *testing.T) {
		legacy := BuildAntigravityAuth(&AntigravityTokenResponse{AccessToken: oldToken, RefreshToken: "old-refresh", ExpiresIn: 3600}, email, "project-example")
		store := &antigravityLoginTestStore{previous: legacy}

		record := newAntigravityLoginFixture(email, subject)
		record.Metadata["access_token"] = "fresh-access-token"
		if _, errSave := SaveAntigravityLogin(t.Context(), store, nil, record, "", func(_ context.Context, _ string) (string, string, error) {
			store.previous.Disabled = true
			store.previous.Status = coreauth.StatusDisabled
			store.previous.Metadata["disabled"] = true
			store.previous.Metadata["proxy_url"] = "direct"
			store.previous.ProxyURL = "direct"
			return email, subject, nil
		}, nil); errSave != nil {
			t.Fatalf("SaveAntigravityLogin on non-file store: %v", errSave)
		}
		if store.saved == nil || !store.saved.Disabled || store.saved.Metadata["disabled"] != true || store.saved.ProxyURL != "direct" {
			t.Fatalf("concurrent non-file policy edit was clobbered: %+v", store.saved)
		}
	})
}

func TestSaveAntigravityLoginRejectsConcurrentDiskEditAfterPrepare(t *testing.T) {
	const (
		email    = "post-prepare-drift@example.test"
		subject  = "10001"
		oldToken = "old-valid-token"
	)

	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)

	legacy := BuildAntigravityAuth(&AntigravityTokenResponse{AccessToken: oldToken, RefreshToken: "old-refresh", ExpiresIn: 3600}, email, "project-example")
	legacyPath, errSeed := store.Save(coreauth.WithAuthCreationIntent(t.Context()), legacy)
	if errSeed != nil {
		t.Fatalf("seed legacy file: %v", errSeed)
	}

	record := newAntigravityLoginFixture(email, subject)
	record.Metadata["access_token"] = "fresh-access-token"
	var mutatedDiskRaw []byte
	_, errSave := SaveAntigravityLogin(t.Context(), store, &config.Config{AuthDir: dir}, record, "", func(_ context.Context, _ string) (string, string, error) {
		return email, subject, nil
	}, func(_ context.Context, _ *coreauth.Auth) error {
		// Simulate an external edit arriving after prepareAntigravityLoginSave but before FileTokenStore.Save locks.
		raw, errRead := os.ReadFile(legacyPath)
		if errRead != nil {
			return errRead
		}
		var doc map[string]any
		if errUnmarshal := json.Unmarshal(raw, &doc); errUnmarshal != nil {
			return errUnmarshal
		}
		doc["disabled"] = true
		updatedRaw, errMarshal := json.Marshal(doc)
		if errMarshal != nil {
			return errMarshal
		}
		mutatedDiskRaw = updatedRaw
		return os.WriteFile(legacyPath, updatedRaw, 0o600)
	})
	if !errors.Is(errSave, ErrAntigravityLoginRecovery) {
		t.Fatalf("errSave = %v, want ErrAntigravityLoginRecovery when file changed after prepare", errSave)
	}
	afterRaw, errRead := os.ReadFile(legacyPath)
	if errRead != nil || string(afterRaw) != string(mutatedDiskRaw) {
		t.Fatalf("concurrent edit on disk was overwritten: got %q (err=%v), want %q", string(afterRaw), errRead, string(mutatedDiskRaw))
	}
}

type antigravityDirBackedTestStore struct {
	authDir string
	entries []*coreauth.Auth
	saveErr error
	saved   *coreauth.Auth
	path    string
}

func (s *antigravityDirBackedTestStore) AuthDir() string { return s.authDir }

func (s *antigravityDirBackedTestStore) List(context.Context) ([]*coreauth.Auth, error) {
	out := make([]*coreauth.Auth, 0, len(s.entries))
	for _, entry := range s.entries {
		if entry != nil {
			out = append(out, entry.Clone())
		}
	}
	return out, nil
}

func (s *antigravityDirBackedTestStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	s.saved = auth.Clone()
	if s.path != "" {
		return s.path, s.saveErr
	}
	return filepath.Join(s.authDir, auth.FileName), s.saveErr
}

func (s *antigravityDirBackedTestStore) Delete(context.Context, string) error { return nil }

func TestSaveAntigravityLoginNonFileStoreRejectsCorruptFilesSkippedByList(t *testing.T) {
	const (
		email   = "corrupt-target@example.test"
		subject = "10001"
	)
	binding := antigravity.LoginAccountBinding(subject)

	cases := []struct {
		name     string
		fileName string
	}{
		{name: "corrupt_canonical_file", fileName: "antigravity-" + binding + ".json"},
		{name: "corrupt_legacy_file", fileName: antigravity.CredentialFileName(email)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storeDir := t.TempDir()
			corruptPath := filepath.Join(storeDir, tc.fileName)
			const corruptBody = "{not-valid-json"
			if errWrite := os.WriteFile(corruptPath, []byte(corruptBody), 0o600); errWrite != nil {
				t.Fatalf("write corrupt file: %v", errWrite)
			}

			// Emulate GitTokenStore/PostgresStore/ObjectTokenStore List() skipping unparseable JSON files.
			store := &antigravityDirBackedTestStore{authDir: storeDir}
			record := newAntigravityLoginFixture(email, subject)
			if _, errSave := SaveAntigravityLogin(t.Context(), store, &config.Config{AuthDir: t.TempDir()}, record, "", nil, nil); errSave == nil {
				t.Fatalf("expected non-file store save to fail closed when %s is corrupt", tc.fileName)
			}
			if store.saved != nil {
				t.Fatal("store.Save must not be called when target or legacy file on disk is corrupt")
			}
			afterRaw, errRead := os.ReadFile(corruptPath)
			if errRead != nil || string(afterRaw) != corruptBody {
				t.Fatalf("corrupt file modified on rejected save: got %q (err=%v)", string(afterRaw), errRead)
			}
		})
	}
}

func TestVerifyAntigravityExistingRuntimeOwner(t *testing.T) {
	const (
		email     = "runtime-owner@example.test"
		subject   = "10001"
		provenTok = "proven-legacy-token"
		otherTok  = "different-runtime-token"
		legacyID  = "antigravity-runtime-owner@example.test.json"
	)
	candidate := newAntigravityLoginFixture(email, subject)
	candidate.ID = legacyID
	candidate.FileName = legacyID
	proofCtx := context.WithValue(t.Context(), antigravityLegacyProofKey{}, antigravityLegacyProof{
		id:          legacyID,
		accessToken: provenTok,
	})

	// 1. Same ID and email, but unbound runtime holds a DIFFERENT access token -> must reject.
	differentTokenRuntime := &coreauth.Auth{
		ID:       legacyID,
		FileName: legacyID,
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":         "antigravity",
			"email":        email,
			"access_token": otherTok,
		},
	}
	if errOwner := VerifyAntigravityExistingRuntimeOwner(proofCtx, candidate, differentTokenRuntime); !errors.Is(errOwner, ErrAntigravityLoginRecovery) {
		t.Fatalf("different-token unbound runtime err = %v, want ErrAntigravityLoginRecovery", errOwner)
	}

	// 2. Unbound runtime has NO email metadata, but holds the exact proven bearer -> must accept.
	noEmailProvenRuntime := &coreauth.Auth{
		ID:       legacyID,
		FileName: legacyID,
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":         "antigravity",
			"access_token": provenTok,
		},
	}
	if errOwner := VerifyAntigravityExistingRuntimeOwner(proofCtx, candidate, noEmailProvenRuntime); errOwner != nil {
		t.Fatalf("email-less proven runtime err = %v, want nil", errOwner)
	}

	// 3. Bound runtime with matching binding -> accepted even without legacy proof.
	boundSame := &coreauth.Auth{
		ID:       legacyID,
		FileName: legacyID,
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":                             "antigravity",
			antigravity.LoginAccountBindingKey: antigravity.LoginAccountBinding(subject),
		},
	}
	if errOwner := VerifyAntigravityExistingRuntimeOwner(t.Context(), candidate, boundSame); errOwner != nil {
		t.Fatalf("matching bound runtime err = %v, want nil", errOwner)
	}

	// 4. Bound runtime with different binding -> rejected even when legacy proof is present.
	boundOther := &coreauth.Auth{
		ID:       legacyID,
		FileName: legacyID,
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":                             "antigravity",
			antigravity.LoginAccountBindingKey: antigravity.LoginAccountBinding("20002"),
		},
	}
	if errOwner := VerifyAntigravityExistingRuntimeOwner(proofCtx, candidate, boundOther); !errors.Is(errOwner, ErrAntigravityLoginRecovery) {
		t.Fatalf("different bound runtime err = %v, want ErrAntigravityLoginRecovery", errOwner)
	}
}

func TestManagerSaveAntigravityLoginReturnsRecordOnStoreSaveError(t *testing.T) {
	wantErr := errors.New("disk full")
	store := &antigravityDirBackedTestStore{
		authDir: t.TempDir(),
		saveErr: wantErr,
		path:    "/partial/path.json",
	}
	record := newAntigravityLoginFixture("save-err@example.test", "10001")
	gotRecord, gotPath, errSave := NewManager(store).saveAntigravityLogin(t.Context(), &config.Config{AuthDir: store.authDir}, record, "")
	if !errors.Is(errSave, wantErr) {
		t.Fatalf("errSave = %v, want %v", errSave, wantErr)
	}
	if gotRecord != record || gotPath != "/partial/path.json" {
		t.Fatalf("got (record=%v, path=%q), want (%v, %q)", gotRecord, gotPath, record, "/partial/path.json")
	}
}

func TestSaveAntigravityLoginEmptyAuthDirClearsReusedFileStoreBaseDir(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore()

	first := newAntigravityLoginFixture("first-dir@example.test", "10001")
	if _, errSave := SaveAntigravityLogin(t.Context(), store, &config.Config{AuthDir: dir}, first, "", nil, nil); errSave != nil {
		t.Fatalf("first save failed: %v", errSave)
	}

	// Reusing the same FileTokenStore with a non-nil cfg whose AuthDir is empty
	// must clear baseDir rather than writing into the previous directory.
	second := newAntigravityLoginFixture("second-dir@example.test", "10002")
	if _, errSave := SaveAntigravityLogin(t.Context(), store, &config.Config{AuthDir: ""}, second, "", nil, nil); errSave == nil {
		t.Fatal("expected SaveAntigravityLogin to fail when cfg.AuthDir is empty on a reused FileTokenStore")
	}
	if _, errStat := os.Stat(filepath.Join(dir, second.FileName)); !os.IsNotExist(errStat) {
		t.Fatalf("second credential leaked into previous AuthDir: %v", errStat)
	}
}

func TestSaveAntigravityLoginNonFileStoreRejectsListDiskDrift(t *testing.T) {
	const (
		email    = "nonfile-drift@example.test"
		subject  = "10001"
		oldToken = "old-valid-token"
	)

	t.Run("unbound_legacy_list_disk_drift", func(t *testing.T) {
		storeDir := t.TempDir()
		legacy := BuildAntigravityAuth(&AntigravityTokenResponse{AccessToken: oldToken, RefreshToken: "old-refresh", ExpiresIn: 3600}, email, "project-example")
		diskDoc := map[string]any{
			"type":          "antigravity",
			"email":         email,
			"project_id":    "project-example",
			"access_token":  oldToken,
			"refresh_token": "old-refresh",
			"disabled":      true,
		}
		diskRaw, errMarshal := json.Marshal(diskDoc)
		if errMarshal != nil {
			t.Fatalf("marshal disk doc: %v", errMarshal)
		}
		diskPath := filepath.Join(storeDir, legacy.FileName)
		if errWrite := os.WriteFile(diskPath, diskRaw, 0o600); errWrite != nil {
			t.Fatalf("write disk doc: %v", errWrite)
		}

		// List returns stale disabled=false while disk already has disabled=true.
		store := &antigravityDirBackedTestStore{
			authDir: storeDir,
			entries: []*coreauth.Auth{legacy},
		}
		record := newAntigravityLoginFixture(email, subject)
		_, errSave := SaveAntigravityLogin(t.Context(), store, nil, record, "", func(_ context.Context, _ string) (string, string, error) {
			return email, subject, nil
		}, nil)
		if !errors.Is(errSave, ErrAntigravityLoginRecovery) {
			t.Fatalf("errSave = %v, want ErrAntigravityLoginRecovery on unbound List/disk drift", errSave)
		}
		if store.saved != nil {
			t.Fatal("store.Save must not be called when List and disk disagree")
		}
		afterRaw, errRead := os.ReadFile(diskPath)
		if errRead != nil || string(afterRaw) != string(diskRaw) {
			t.Fatalf("disk file modified on rejected drift: got %q (err=%v)", string(afterRaw), errRead)
		}
	})

	t.Run("bound_list_disk_drift", func(t *testing.T) {
		storeDir := t.TempDir()
		existing := newAntigravityLoginFixture(email, subject)
		existing.ID = "antigravity-" + email + ".json"
		existing.FileName = existing.ID

		diskDoc := make(map[string]any, len(existing.Metadata)+1)
		for k, v := range existing.Metadata {
			diskDoc[k] = v
		}
		diskDoc["disabled"] = true
		diskRaw, errMarshal := json.Marshal(diskDoc)
		if errMarshal != nil {
			t.Fatalf("marshal bound disk doc: %v", errMarshal)
		}
		diskPath := filepath.Join(storeDir, existing.FileName)
		if errWrite := os.WriteFile(diskPath, diskRaw, 0o600); errWrite != nil {
			t.Fatalf("write bound disk doc: %v", errWrite)
		}

		// List returns stale disabled=false while disk already has disabled=true.
		store := &antigravityDirBackedTestStore{
			authDir: storeDir,
			entries: []*coreauth.Auth{existing},
		}
		record := newAntigravityLoginFixture(email, subject)
		_, errSave := SaveAntigravityLogin(t.Context(), store, nil, record, "", nil, nil)
		if !errors.Is(errSave, ErrAntigravityLoginRecovery) {
			t.Fatalf("errSave = %v, want ErrAntigravityLoginRecovery on bound List/disk drift", errSave)
		}
		if store.saved != nil {
			t.Fatal("store.Save must not be called when bound List and disk disagree")
		}
		afterRaw, errRead := os.ReadFile(diskPath)
		if errRead != nil || string(afterRaw) != string(diskRaw) {
			t.Fatalf("bound disk file modified on rejected drift: got %q (err=%v)", string(afterRaw), errRead)
		}
	})
}

func TestAntigravityLoginDoesNotReuseOtherOwnersCredential(t *testing.T) {
	const subject = "10001"
	previous := newAntigravityLoginFixture("user@example.test", subject)
	previous.ID = "antigravity-user@example.test.json"
	previous.FileName = previous.ID
	previous.Metadata[coreauth.MetadataKeyOwner] = "alice"
	coreauth.ApplyAuthOwnerMetadata(previous)
	store := &antigravityLoginTestStore{previous: previous}
	current := newAntigravityLoginFixture("user@example.test", subject)
	current.ID = "bob-" + current.ID
	current.FileName = "bob-" + current.FileName
	current.Metadata[coreauth.MetadataKeyOwner] = "bob"
	coreauth.ApplyAuthOwnerMetadata(current)
	record, _, errSave := NewManager(store).saveAntigravityLogin(t.Context(), &config.Config{AuthDir: t.TempDir()}, current, "")
	if errSave != nil || record.ID == previous.ID || coreauth.AuthOwner(record) != "bob" {
		t.Fatalf("bob's login reused alice's credential: id=%q err=%v", record.ID, errSave)
	}
}

package auth

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestFileTokenStoreListHydratesLastRefreshedAt_Issue9385(t *testing.T) {
	dir := t.TempDir()
	wantRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)

	validPath := filepath.Join(dir, "codex-valid.json")
	validPayload := []byte(`{"type":"codex","email":"user@example.com","access_token":"tok","refresh_token":"rt","last_refresh":"` + wantRefresh.Format(time.RFC3339) + `"}`)
	if errWrite := os.WriteFile(validPath, validPayload, 0o600); errWrite != nil {
		t.Fatalf("WriteFile(valid) error = %v", errWrite)
	}

	zeroPath := filepath.Join(dir, "codex-zero.json")
	zeroPayload := []byte(`{"type":"codex","email":"zero@example.com","access_token":"tok2","last_refresh":0}`)
	if errWrite := os.WriteFile(zeroPath, zeroPayload, 0o600); errWrite != nil {
		t.Fatalf("WriteFile(zero) error = %v", errWrite)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(dir)

	auths, errList := store.List(context.Background())
	if errList != nil {
		t.Fatalf("List() error = %v", errList)
	}
	if len(auths) != 2 {
		t.Fatalf("len(List()) = %d, want 2", len(auths))
	}

	byID := make(map[string]*time.Time, len(auths))
	for _, a := range auths {
		ts := a.LastRefreshedAt
		byID[a.ID] = &ts
	}
	gotValid := byID["codex-valid.json"]
	if gotValid == nil || !gotValid.Equal(wantRefresh) {
		t.Fatalf("codex-valid.json LastRefreshedAt = %v, want %v", gotValid, wantRefresh)
	}
	gotZero := byID["codex-zero.json"]
	if gotZero == nil || !gotZero.IsZero() {
		t.Fatalf("codex-zero.json LastRefreshedAt = %v, want zero", gotZero)
	}
}

func TestCodexSaveAdoptingDiskRotatedCredentialReconcilesLastRefresh_Issue9385(t *testing.T) {
	ctx := context.Background()
	memRefresh := time.Date(2026, time.December, 28, 14, 0, 0, 0, time.UTC)
	diskEarlier := time.Date(2026, time.December, 28, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		diskJSON string
		wantTime time.Time
		wantZero bool
	}{
		{
			name:     "disk_rotated_with_earlier_last_refresh",
			diskJSON: `{"type":"codex","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B","last_refresh":"` + diskEarlier.Format(time.RFC3339) + `"}`,
			wantTime: diskEarlier,
		},
		{
			name:     "disk_rotated_without_last_refresh",
			diskJSON: `{"type":"codex","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B"}`,
			wantZero: true,
		},
		{
			name:     "disk_rotated_with_lastRefresh_alias",
			diskJSON: `{"type":"codex","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B","lastRefresh":"` + diskEarlier.Format(time.RFC3339) + `"}`,
			wantTime: diskEarlier,
		},
		{
			name:     "disk_rotated_same_second_timestamp_preserved",
			diskJSON: `{"type":"codex","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B","last_refresh":"` + memRefresh.Format(time.RFC3339) + `"}`,
			wantTime: memRefresh,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fileName := "codex-save-adopt.json"
			filePath := filepath.Join(dir, fileName)
			initialDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-A","refresh_token":"rt-A","last_refresh":"` + memRefresh.Format(time.RFC3339) + `"}`)
			if errWrite := os.WriteFile(filePath, initialDisk, 0o600); errWrite != nil {
				t.Fatalf("WriteFile(initial) error = %v", errWrite)
			}

			store := NewFileTokenStore()
			store.SetBaseDir(dir)
			manager := coreauth.NewManager(store, nil, nil)

			loaded, errList := store.List(ctx)
			if errList != nil || len(loaded) != 1 {
				t.Fatalf("store.List() = (%v, %v), want 1 auth", loaded, errList)
			}
			reg, errReg := manager.Register(coreauth.WithSkipPersist(ctx), loaded[0])
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			// Rotate disk file to credential B before an operator modifies note on credential A.
			if errWrite := os.WriteFile(filePath, []byte(tc.diskJSON), 0o600); errWrite != nil {
				t.Fatalf("WriteFile(rotated) error = %v", errWrite)
			}

			updated, committed, errMod := manager.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(current *coreauth.Auth) error {
				current.Metadata["note"] = "operator-note"
				return nil
			})
			if errMod != nil || !committed {
				t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
			}
			if gotTok, _ := updated.Metadata["access_token"].(string); gotTok != "token-B" {
				t.Fatalf("updated access_token = %q, want adopted disk token-B", gotTok)
			}
			if tc.wantZero {
				if !updated.LastRefreshedAt.IsZero() || !updated.EffectiveLastRefreshedAt().IsZero() {
					t.Fatalf("updated LastRefreshedAt=%v Effective=%v, want both zero", updated.LastRefreshedAt, updated.EffectiveLastRefreshedAt())
				}
			} else {
				if !updated.LastRefreshedAt.Equal(tc.wantTime) || !updated.EffectiveLastRefreshedAt().Equal(tc.wantTime) {
					t.Fatalf("updated LastRefreshedAt=%v Effective=%v, want %v", updated.LastRefreshedAt, updated.EffectiveLastRefreshedAt(), tc.wantTime)
				}
			}
			// Verify persisted file on disk reloads with the exact same LastRefreshedAt.
			reloaded, errReload := store.List(ctx)
			if errReload != nil || len(reloaded) != 1 {
				t.Fatalf("reload store.List() = (%v, %v), want 1 auth", reloaded, errReload)
			}
			if tc.wantZero {
				if !reloaded[0].LastRefreshedAt.IsZero() {
					t.Fatalf("reloaded LastRefreshedAt = %v, want zero", reloaded[0].LastRefreshedAt)
				}
			} else if !reloaded[0].LastRefreshedAt.Equal(tc.wantTime) {
				t.Fatalf("reloaded LastRefreshedAt = %v, want %v", reloaded[0].LastRefreshedAt, tc.wantTime)
			}
		})
	}

	t.Run("disk_adoption_during_note_save_clears_stale_next_refresh_after", func(t *testing.T) {
		dir := t.TempDir()
		fileName := "codex-backoff-clear.json"
		filePath := filepath.Join(dir, fileName)
		now := time.Now().UTC().Truncate(time.Second)
		initialDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-A","refresh_token":"rt-A","expired":"` + now.Add(10*24*time.Hour).Format(time.RFC3339) + `","last_refresh":"` + now.Add(-10*time.Minute).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, initialDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(initial) error = %v", errWrite)
		}

		store := NewFileTokenStore()
		store.SetBaseDir(dir)
		manager := coreauth.NewManager(store, nil, nil)

		loaded, errList := store.List(ctx)
		if errList != nil || len(loaded) != 1 {
			t.Fatalf("store.List() = (%v, %v), want 1 auth", loaded, errList)
		}
		loaded[0].NextRefreshAfter = now.Add(20 * time.Hour)
		loaded[0].RefreshFailures = 3
		reg, errReg := manager.Register(coreauth.WithSkipPersist(ctx), loaded[0])
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		// Rotate disk to credential B inside Codex's 96h window with no last_refresh.
		rotatedDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B","expired":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, rotatedDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(rotated) error = %v", errWrite)
		}

		updated, committed, errMod := manager.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(current *coreauth.Auth) error {
			current.Metadata["note"] = "operator-note"
			return nil
		})
		if errMod != nil || !committed {
			t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
		}
		if !updated.LastRefreshedAt.IsZero() {
			t.Fatalf("updated.LastRefreshedAt = %v, want zero", updated.LastRefreshedAt)
		}
		if !updated.NextRefreshAfter.IsZero() || updated.RefreshFailures != 0 {
			t.Fatalf("stale backoff survived disk adoption: NextRefreshAfter=%v RefreshFailures=%d", updated.NextRefreshAfter, updated.RefreshFailures)
		}
		_, _, needsRefresh := coreauth.CodexOuterNeedsRefresh(updated, now)
		if !needsRefresh {
			t.Fatal("expected disk-adopted credential without last_refresh inside 96h window to need immediate refresh")
		}
		check := coreauth.RefreshPolicy{}.CredentialCheck(updated, now, 0, false, coreauth.RefreshCapabilities{})
		if check.Next.IsZero() || check.Next.After(now) {
			t.Fatalf("CredentialCheck().Next = %v (now=%v), want due immediately after disk adoption", check.Next, now)
		}
	})

	t.Run("disk_adoption_during_note_save_clears_stale_401_rejection_and_bumps_version", func(t *testing.T) {
		dir := t.TempDir()
		fileName := "codex-adopt-401.json"
		filePath := filepath.Join(dir, fileName)
		now := time.Now().UTC().Truncate(time.Second)
		initialDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-A","refresh_token":"rt-A","expired":"` + now.Add(10*24*time.Hour).Format(time.RFC3339) + `","last_refresh":"` + now.Add(-10*time.Minute).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, initialDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(initial) error = %v", errWrite)
		}

		store := NewFileTokenStore()
		store.SetBaseDir(dir)
		manager := coreauth.NewManager(store, nil, nil)
		loaded, errList := store.List(ctx)
		if errList != nil || len(loaded) != 1 {
			t.Fatalf("store.List() = (%v, %v), want 1 auth", loaded, errList)
		}
		loaded[0].Unavailable = true
		loaded[0].Status = coreauth.StatusError
		loaded[0].StatusMessage = "unauthorized"
		loaded[0].LastError = &coreauth.Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized}
		loaded[0].RejectedAccessToken = "token-A"
		loaded[0].RejectedRefreshToken = "rt-A"
		loaded[0].RequiresSignIn = true
		loaded[0].NextRefreshAfter = now.Add(20 * time.Hour)
		reg, errReg := manager.Register(coreauth.WithSkipPersist(ctx), loaded[0])
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		prevVersion := reg.CredentialVersion

		rotatedDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B","expired":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, rotatedDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(rotated) error = %v", errWrite)
		}

		updated, committed, errMod := manager.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(current *coreauth.Auth) error {
			current.Metadata["note"] = "reconcile-me"
			return nil
		})
		if errMod != nil || !committed {
			t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
		}
		if updated.CredentialVersion <= prevVersion {
			t.Fatalf("CredentialVersion = %d, want > %d after disk adoption", updated.CredentialVersion, prevVersion)
		}
		if updated.RejectedAccessToken != "" || updated.RejectedRefreshToken != "" || updated.RequiresSignIn {
			t.Fatalf("stale auth failure flags survived disk adoption: rejectedAT=%q rejectedRT=%q requiresSignIn=%v", updated.RejectedAccessToken, updated.RejectedRefreshToken, updated.RequiresSignIn)
		}
		if updated.Unavailable || updated.Status != coreauth.StatusActive || updated.LastError != nil {
			t.Fatalf("stale 401 state survived disk adoption: unavailable=%v status=%v err=%v", updated.Unavailable, updated.Status, updated.LastError)
		}
		check := coreauth.RefreshPolicy{}.CredentialCheck(updated, now, 0, false, coreauth.RefreshCapabilities{})
		if check.Next.IsZero() || check.Next.After(now) {
			t.Fatalf("CredentialCheck().Next = %v (now=%v), want due immediately after clearing stale 401 and backoff", check.Next, now)
		}
	})

	t.Run("disk_adoption_during_mark_result_and_reset_quota_reconciles_last_refresh_and_backoff", func(t *testing.T) {
		for _, action := range []string{"mark_result", "reset_quota"} {
			t.Run(action, func(t *testing.T) {
				dir := t.TempDir()
				fileName := "codex-" + action + ".json"
				filePath := filepath.Join(dir, fileName)
				now := time.Now().UTC().Truncate(time.Second)
				initialDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-A","refresh_token":"rt-A","expired":"` + now.Add(10*24*time.Hour).Format(time.RFC3339) + `","last_refresh":"` + now.Add(-10*time.Minute).Format(time.RFC3339) + `"}`)
				if errWrite := os.WriteFile(filePath, initialDisk, 0o600); errWrite != nil {
					t.Fatalf("WriteFile(initial) error = %v", errWrite)
				}
				store := NewFileTokenStore()
				store.SetBaseDir(dir)
				manager := coreauth.NewManager(store, nil, nil)
				loaded, errList := store.List(ctx)
				if errList != nil || len(loaded) != 1 {
					t.Fatalf("store.List() = (%v, %v), want 1 auth", loaded, errList)
				}
				loaded[0].NextRefreshAfter = now.Add(20 * time.Hour)
				loaded[0].RefreshFailures = 2
				reg, errReg := manager.Register(coreauth.WithSkipPersist(ctx), loaded[0])
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				prevVersion := reg.CredentialVersion

				// Rotate disk credential to token-B without last_refresh inside the 96h window.
				rotatedDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B","expired":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `"}`)
				if errWrite := os.WriteFile(filePath, rotatedDisk, 0o600); errWrite != nil {
					t.Fatalf("WriteFile(rotated) error = %v", errWrite)
				}

				switch action {
				case "mark_result":
					manager.MarkResult(ctx, coreauth.Result{
						AuthID:            reg.ID,
						Provider:          reg.Provider,
						Model:             "gpt-5",
						Success:           true,
						RegistrationEpoch: reg.RegistrationEpoch,
						CredentialVersion: reg.CredentialVersion,
					})
				case "reset_quota":
					if _, _, errReset := manager.ResetQuota(ctx, reg.ID); errReset != nil {
						t.Fatalf("ResetQuota() error = %v", errReset)
					}
				}

				got, ok := manager.GetByID(reg.ID)
				if !ok || got == nil {
					t.Fatalf("GetByID(%q) not found", reg.ID)
				}
				if gotAT, _ := got.Metadata["access_token"].(string); gotAT != "token-B" {
					t.Fatalf("access_token = %q, want token-B", gotAT)
				}
				if !got.LastRefreshedAt.IsZero() {
					t.Fatalf("%s adopted disk credential without last_refresh: LastRefreshedAt = %v, want zero", action, got.LastRefreshedAt)
				}
				if !got.NextRefreshAfter.IsZero() || got.RefreshFailures != 0 {
					t.Fatalf("%s kept stale backoff after disk adoption: NextRefreshAfter=%v RefreshFailures=%d", action, got.NextRefreshAfter, got.RefreshFailures)
				}
				if got.CredentialVersion <= prevVersion {
					t.Fatalf("%s CredentialVersion = %d, want > %d", action, got.CredentialVersion, prevVersion)
				}
				check := coreauth.RefreshPolicy{}.CredentialCheck(got, now, 0, false, coreauth.RefreshCapabilities{})
				if check.Next.IsZero() || check.Next.After(now) {
					t.Fatalf("%s CredentialCheck().Next = %v (now=%v), want due immediately", action, check.Next, now)
				}
			})
		}
	})

	t.Run("bind_codex_siwc_reconciles_outer_last_refresh_when_disk_rotated", func(t *testing.T) {
		dir := t.TempDir()
		fileName := "codex-siwc-bind.json"
		filePath := filepath.Join(dir, fileName)
		now := time.Now().UTC().Truncate(time.Second)
		initialDisk := []byte(`{"type":"codex","account_id":"acc-1","email":"user@example.com","access_token":"token-A","refresh_token":"rt-A","expired":"` + now.Add(10*24*time.Hour).Format(time.RFC3339) + `","last_refresh":"` + now.Add(-10*time.Minute).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, initialDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(initial) error = %v", errWrite)
		}
		store := NewFileTokenStore()
		store.SetBaseDir(dir)
		manager := coreauth.NewManager(store, nil, nil)
		manager.SetConfigSnapshot(&config.Config{AuthDir: dir})
		loaded, errList := store.List(ctx)
		if errList != nil || len(loaded) != 1 {
			t.Fatalf("store.List() = (%v, %v), want 1 auth", loaded, errList)
		}
		reg, errReg := manager.Register(coreauth.WithSkipPersist(ctx), loaded[0])
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		// External disk rotation replaces outer tokens without last_refresh before BindCodexSIWC runs.
		rotatedDisk := []byte(`{"type":"codex","account_id":"acc-1","email":"user@example.com","access_token":"token-B","refresh_token":"rt-B","expired":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, rotatedDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(rotated) error = %v", errWrite)
		}

		bound, errBind := manager.BindCodexSIWC(ctx, reg.ID, reg.RegistrationEpoch, "acc-1", &codex.CodexSIWCTokenData{
			AccessToken:  "siwc-at",
			RefreshToken: "siwc-rt",
			ClientID:     "client-1",
			Expire:       now.Add(1 * time.Hour).Format(time.RFC3339),
			LastRefresh:  now.Format(time.RFC3339),
		})
		if errBind != nil {
			t.Fatalf("BindCodexSIWC() error = %v", errBind)
		}
		if !bound.LastRefreshedAt.IsZero() {
			t.Fatalf("BindCodexSIWC() LastRefreshedAt = %v, want zero after disk outer rotation without last_refresh", bound.LastRefreshedAt)
		}
	})

	t.Run("access_token_only_disk_rotation_is_adopted_and_survives_note_save_and_restart", func(t *testing.T) {
		dir := t.TempDir()
		fileName := "codex-at-only-disk.json"
		filePath := filepath.Join(dir, fileName)
		now := time.Now().UTC().Truncate(time.Second)
		initialDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-A","refresh_token":"rt-A","expired":"` + now.Add(10*24*time.Hour).Format(time.RFC3339) + `","last_refresh":"` + now.Add(-10*time.Minute).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, initialDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(initial) error = %v", errWrite)
		}

		store := NewFileTokenStore()
		store.SetBaseDir(dir)
		manager := coreauth.NewManager(store, nil, nil)
		loaded, errList := store.List(ctx)
		if errList != nil || len(loaded) != 1 {
			t.Fatalf("store.List() = (%v, %v), want 1 auth", loaded, errList)
		}
		reg, errReg := manager.Register(coreauth.WithSkipPersist(ctx), loaded[0])
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		// Disk rotates to an access-token-only OAuth snapshot (no refresh_token, no last_refresh).
		rotatedDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"token-B-only","expired":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, rotatedDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(rotated) error = %v", errWrite)
		}

		updated, committed, errMod := manager.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(cur *coreauth.Auth) error {
			cur.Metadata["note"] = "keep-rotated-at"
			return nil
		})
		if errMod != nil || !committed {
			t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
		}
		if gotAT, _ := updated.Metadata["access_token"].(string); gotAT != "token-B-only" {
			t.Fatalf("access_token = %q, want token-B-only", gotAT)
		}
		if _, hasRT := updated.Metadata["refresh_token"]; hasRT {
			t.Fatalf("old refresh_token survived access-token-only disk rotation: %#v", updated.Metadata)
		}
		if !updated.LastRefreshedAt.IsZero() {
			t.Fatalf("LastRefreshedAt = %v, want zero", updated.LastRefreshedAt)
		}

		// Verify restart reload matches disk with no leaked old tokens or last_refresh.
		reloaded, errReload := store.List(ctx)
		if errReload != nil || len(reloaded) != 1 {
			t.Fatalf("reload store.List() = (%v, %v), want 1 auth", reloaded, errReload)
		}
		if gotAT, _ := reloaded[0].Metadata["access_token"].(string); gotAT != "token-B-only" {
			t.Fatalf("reloaded access_token = %q, want token-B-only", gotAT)
		}
		if _, hasRT := reloaded[0].Metadata["refresh_token"]; hasRT {
			t.Fatalf("reloaded file leaked old refresh_token: %#v", reloaded[0].Metadata)
		}
		if !reloaded[0].LastRefreshedAt.IsZero() {
			t.Fatalf("reloaded LastRefreshedAt = %v, want zero", reloaded[0].LastRefreshedAt)
		}
	})

	t.Run("direct_sdk_filestore_list_then_save_reconciles_last_refresh_without_manager", func(t *testing.T) {
		dir := t.TempDir()
		fileName := "codex-direct-sdk.json"
		filePath := filepath.Join(dir, fileName)
		oldRefresh := time.Date(2026, time.December, 28, 10, 0, 0, 0, time.UTC)
		newRefresh := time.Date(2026, time.December, 28, 12, 0, 0, 0, time.UTC)

		initialDisk := []byte(`{"type":"codex","email":"user@example.com","access_token":"tok-A","refresh_token":"rt-A","last_refresh":"` + oldRefresh.Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, initialDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(initial) error = %v", errWrite)
		}
		store := NewFileTokenStore()
		store.SetBaseDir(dir)

		loaded, errList := store.List(ctx)
		if errList != nil || len(loaded) != 1 {
			t.Fatalf("List() = (%v, %v), want 1 auth", loaded, errList)
		}
		authObj := loaded[0]
		if !authObj.LastRefreshedAt.Equal(oldRefresh) {
			t.Fatalf("initial LastRefreshedAt = %v, want %v", authObj.LastRefreshedAt, oldRefresh)
		}

		// Disk rotates externally without last_refresh; direct Save must clear stale LastRefreshedAt on returned object.
		rotatedNoLR := []byte(`{"type":"codex","email":"user@example.com","access_token":"tok-B","refresh_token":"rt-B"}`)
		if errWrite := os.WriteFile(filePath, rotatedNoLR, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(rotatedNoLR) error = %v", errWrite)
		}
		authObj.Metadata["note"] = "direct-save-1"
		if _, errSave := store.Save(ctx, authObj); errSave != nil {
			t.Fatalf("Save(rotatedNoLR) error = %v", errSave)
		}
		if gotAT, _ := authObj.Metadata["access_token"].(string); gotAT != "tok-B" {
			t.Fatalf("access_token = %q, want tok-B", gotAT)
		}
		if !authObj.LastRefreshedAt.IsZero() {
			t.Fatalf("LastRefreshedAt after direct Save adopting token without last_refresh = %v, want zero", authObj.LastRefreshedAt)
		}

		// Disk rotates externally with newRefresh; direct Save must adopt newRefresh on returned object.
		rotatedWithLR := []byte(`{"type":"codex","email":"user@example.com","access_token":"tok-C","refresh_token":"rt-C","last_refresh":"` + newRefresh.Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, rotatedWithLR, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(rotatedWithLR) error = %v", errWrite)
		}
		authObj.Metadata["note"] = "direct-save-2"
		if _, errSave := store.Save(ctx, authObj); errSave != nil {
			t.Fatalf("Save(rotatedWithLR) error = %v", errSave)
		}
		if !authObj.LastRefreshedAt.Equal(newRefresh) {
			t.Fatalf("LastRefreshedAt after direct Save adopting token with last_refresh = %v, want %v", authObj.LastRefreshedAt, newRefresh)
		}
	})

	t.Run("stale_apikey_snapshot_save_refuses_to_overwrite_newly_logged_in_oauth_disk", func(t *testing.T) {
		dir := t.TempDir()
		fileName := "codex-kind-conflict.json"
		filePath := filepath.Join(dir, fileName)

		// Disk now holds newly logged-in OAuth credentials.
		oauthDisk := []byte(`{"type":"codex","email":"oauth@example.com","access_token":"oauth-fresh-at","refresh_token":"oauth-fresh-rt","last_refresh":"2026-12-28T12:00:00Z"}`)
		if errWrite := os.WriteFile(filePath, oauthDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(oauth) error = %v", errWrite)
		}
		store := NewFileTokenStore()
		store.SetBaseDir(dir)

		staleAPIKey := &coreauth.Auth{
			ID:       fileName,
			FileName: fileName,
			Provider: "codex",
			Metadata: map[string]any{
				"type":      "codex",
				"auth_kind": "apikey",
				"api_key":   "sk-stale",
			},
		}
		if _, errSave := store.Save(ctx, staleAPIKey); errSave == nil {
			t.Fatal("expected Save() of stale api_key snapshot onto OAuth disk file to fail")
		}
		reloaded, errList := store.List(ctx)
		if errList != nil || len(reloaded) != 1 {
			t.Fatalf("List() after rejected save = (%v, %v), want 1 auth", reloaded, errList)
		}
		if gotAT, _ := reloaded[0].Metadata["access_token"].(string); gotAT != "oauth-fresh-at" {
			t.Fatalf("disk OAuth access_token = %q, want oauth-fresh-at preserved", gotAT)
		}
		if gotRT, _ := reloaded[0].Metadata["refresh_token"].(string); gotRT != "oauth-fresh-rt" {
			t.Fatalf("disk OAuth refresh_token = %q, want oauth-fresh-rt preserved", gotRT)
		}
	})

	t.Run("stale_codex_storage_save_refuses_to_overwrite_apikey_disk", func(t *testing.T) {
		dir := t.TempDir()
		fileName := "codex-storage-kind-conflict.json"
		filePath := filepath.Join(dir, fileName)
		apiKeyDisk := []byte(`{"type":"codex","auth_kind":"apikey","api_key":"sk-live-disk"}`)
		if errWrite := os.WriteFile(filePath, apiKeyDisk, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(apikey) error = %v", errWrite)
		}
		store := NewFileTokenStore()
		store.SetBaseDir(dir)

		staleStorageAuth := &coreauth.Auth{
			ID:       fileName,
			FileName: fileName,
			Provider: "codex",
			Storage: &codex.CodexTokenStorage{
				AccessToken:  "stale-oauth-at",
				RefreshToken: "stale-oauth-rt",
			},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "stale-oauth-at",
				"refresh_token": "stale-oauth-rt",
			},
		}
		if _, errSave := store.Save(ctx, staleStorageAuth); errSave == nil {
			t.Fatal("expected Save() of stale OAuth CodexTokenStorage onto api_key disk file to fail")
		}
		reloaded, errList := store.List(ctx)
		if errList != nil || len(reloaded) != 1 {
			t.Fatalf("List() after rejected storage save = (%v, %v), want 1 auth", reloaded, errList)
		}
		if gotKey, _ := reloaded[0].Metadata["api_key"].(string); gotKey != "sk-live-disk" {
			t.Fatalf("disk api_key = %q, want sk-live-disk preserved", gotKey)
		}
		if _, hasAT := reloaded[0].Metadata["access_token"]; hasAT {
			t.Fatalf("stale OAuth access_token leaked onto api_key disk file: %#v", reloaded[0].Metadata)
		}
	})
}

func TestFileTokenStoreDirectListSaveProtectsBareAccessTokenDiskRotation_Issue9385(t *testing.T) {
	ctx := context.Background()
	baseDir := t.TempDir()
	fileName := "codex-direct-bare.json"
	filePath := filepath.Join(baseDir, fileName)

	initial := `{"type":"codex","access_token":"old-at","last_refresh":"2026-12-28T10:00:00Z"}`
	if errWrite := os.WriteFile(filePath, []byte(initial), 0o600); errWrite != nil {
		t.Fatalf("WriteFile(initial) error = %v", errWrite)
	}

	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	loaded, errList := store.List(ctx)
	if errList != nil || len(loaded) != 1 {
		t.Fatalf("List() = (%v, %v), want 1 auth", loaded, errList)
	}
	auth := loaded[0]

	// Disk rotates externally to a bare access_token with no refresh_token and no last_refresh.
	rotated := `{"type":"codex","access_token":"new-bare-at"}`
	if errWrite := os.WriteFile(filePath, []byte(rotated), 0o600); errWrite != nil {
		t.Fatalf("WriteFile(rotated) error = %v", errWrite)
	}

	// Direct SDK caller edits only a non-credential note field and saves.
	auth.Metadata["note"] = "edited-note"
	if _, errSave := store.Save(ctx, auth); errSave != nil {
		t.Fatalf("Save(note edit) error = %v", errSave)
	}
	if gotAT, _ := auth.Metadata["access_token"].(string); gotAT != "new-bare-at" {
		t.Fatalf("in-memory access_token = %q, want new-bare-at adopted from disk", gotAT)
	}
	if _, hasLR := auth.Metadata["last_refresh"]; hasLR {
		t.Fatalf("stale last_refresh should not be written back over bare disk rotation: %#v", auth.Metadata)
	}
	if !auth.LastRefreshedAt.IsZero() {
		t.Fatalf("LastRefreshedAt = %v, want zero after adopting bare access_token", auth.LastRefreshedAt)
	}
	rawDisk, errRead := os.ReadFile(filePath)
	if errRead != nil {
		t.Fatalf("ReadFile() error = %v", errRead)
	}
	var diskMap map[string]any
	if errUnmarshal := json.Unmarshal(rawDisk, &diskMap); errUnmarshal != nil {
		t.Fatalf("Unmarshal() error = %v", errUnmarshal)
	}
	if gotAT, _ := diskMap["access_token"].(string); gotAT != "new-bare-at" {
		t.Fatalf("disk access_token = %q, want new-bare-at preserved", gotAT)
	}
	if gotNote, _ := diskMap["note"].(string); gotNote != "edited-note" {
		t.Fatalf("disk note = %q, want edited-note saved", gotNote)
	}

	// Now disk did NOT rotate: an explicit direct access_token edit from the updated baseline must persist.
	auth.Metadata["access_token"] = "explicit-direct-at"
	if _, errSave := store.Save(ctx, auth); errSave != nil {
		t.Fatalf("Save(explicit access_token edit) error = %v", errSave)
	}
	rawDisk2, errRead2 := os.ReadFile(filePath)
	if errRead2 != nil {
		t.Fatalf("ReadFile(2) error = %v", errRead2)
	}
	var diskMap2 map[string]any
	if errUnmarshal := json.Unmarshal(rawDisk2, &diskMap2); errUnmarshal != nil {
		t.Fatalf("Unmarshal(2) error = %v", errUnmarshal)
	}
	if gotAT2, _ := diskMap2["access_token"].(string); gotAT2 != "explicit-direct-at" {
		t.Fatalf("disk access_token after explicit edit = %q, want explicit-direct-at", gotAT2)
	}
}

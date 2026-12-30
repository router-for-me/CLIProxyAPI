package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestFileSnapshotUpdatePreservesLastRefreshAcrossReauthAndMetadataEdits_Issue9385(t *testing.T) {
	ctx := context.Background()
	oldRefresh := time.Date(2026, time.December, 27, 10, 0, 0, 0, time.UTC)
	newRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)
	runtimeRefresh := time.Date(2026, time.December, 28, 1, 0, 0, 0, time.UTC)

	t.Run("reauth_replaces_zero_existing_last_refresh", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		dir := t.TempDir()
		path := filepath.Join(dir, "codex-user@example.com-plus.json")
		initial := &Auth{
			ID:            "codex-user@example.com-plus.json",
			FileName:      "codex-user@example.com-plus.json",
			Provider:      "codex",
			Status:        StatusError,
			Unavailable:   true,
			StatusMessage: "token_revoked",
			LastError:     &Error{Code: "token_revoked", Message: "token revoked", HTTPStatus: http.StatusUnauthorized},
			Attributes:    map[string]string{AttributePath: path},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
			},
		}
		if _, errRegister := m.Register(ctx, initial); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		newData := []byte(`{"type":"codex","access_token":"new-access","refresh_token":"new-refresh","last_refresh":"` + newRefresh.Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(path, newData, 0o600); errWrite != nil {
			t.Fatalf("WriteFile() error = %v", errWrite)
		}
		snapshot := &Auth{
			ID:              initial.ID,
			FileName:        initial.FileName,
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: newRefresh,
			Attributes:      map[string]string{AttributePath: path},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "new-access",
				"refresh_token": "new-refresh",
				"last_refresh":  newRefresh.Format(time.RFC3339),
			},
		}
		snapshot.BindFileSnapshot(path, newData)

		updated, errUpdate := m.Update(ctx, snapshot)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		if !updated.LastRefreshedAt.Equal(newRefresh) {
			t.Fatalf("updated.LastRefreshedAt = %v, want %v", updated.LastRefreshedAt, newRefresh)
		}
	})

	t.Run("reauth_replaces_older_existing_last_refresh", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		dir := t.TempDir()
		path := filepath.Join(dir, "codex-user@example.com-plus.json")
		initial := &Auth{
			ID:              "codex-user@example.com-plus.json",
			FileName:        "codex-user@example.com-plus.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: oldRefresh,
			Attributes:      map[string]string{AttributePath: path},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"last_refresh":  oldRefresh.Format(time.RFC3339),
			},
		}
		if _, errRegister := m.Register(ctx, initial); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		newData := []byte(`{"type":"codex","access_token":"new-access","refresh_token":"new-refresh","last_refresh":"` + newRefresh.Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(path, newData, 0o600); errWrite != nil {
			t.Fatalf("WriteFile() error = %v", errWrite)
		}
		snapshot := &Auth{
			ID:              initial.ID,
			FileName:        initial.FileName,
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: newRefresh,
			Attributes:      map[string]string{AttributePath: path},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "new-access",
				"refresh_token": "new-refresh",
				"last_refresh":  newRefresh.Format(time.RFC3339),
			},
		}
		snapshot.BindFileSnapshot(path, newData)

		updated, errUpdate := m.Update(ctx, snapshot)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		if !updated.LastRefreshedAt.Equal(newRefresh) {
			t.Fatalf("updated.LastRefreshedAt = %v, want %v", updated.LastRefreshedAt, newRefresh)
		}
	})

	t.Run("metadata_only_update_preserves_existing_last_refresh", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		dir := t.TempDir()
		path := filepath.Join(dir, "codex-meta.json")
		initial := &Auth{
			ID:              "codex-meta.json",
			FileName:        "codex-meta.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: runtimeRefresh,
			Attributes:      map[string]string{AttributePath: path},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "same-access",
				"refresh_token": "same-refresh",
				"last_refresh":  oldRefresh.Format(time.RFC3339),
			},
		}
		if _, errRegister := m.Register(ctx, initial); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		// Metadata-only edit carrying an older disk last_refresh must not regress runtime LastRefreshedAt.
		metaData := []byte(`{"type":"codex","access_token":"same-access","refresh_token":"same-refresh","last_refresh":"` + oldRefresh.Format(time.RFC3339) + `","note":"updated"}`)
		if errWrite := os.WriteFile(path, metaData, 0o600); errWrite != nil {
			t.Fatalf("WriteFile() error = %v", errWrite)
		}
		snapshot := &Auth{
			ID:              initial.ID,
			FileName:        initial.FileName,
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: oldRefresh,
			Attributes:      map[string]string{AttributePath: path},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "same-access",
				"refresh_token": "same-refresh",
				"last_refresh":  oldRefresh.Format(time.RFC3339),
				"note":          "updated",
			},
		}
		snapshot.BindFileSnapshot(path, metaData)

		updated, errUpdate := m.Update(ctx, snapshot)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		if !updated.LastRefreshedAt.Equal(runtimeRefresh) {
			t.Fatalf("updated.LastRefreshedAt = %v, want preserved %v", updated.LastRefreshedAt, runtimeRefresh)
		}
	})

	t.Run("register_hydrates_last_refresh_from_metadata", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		registered, errRegister := m.Register(ctx, &Auth{
			ID:       "codex-reg.json",
			FileName: "codex-reg.json",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":         "codex",
				"access_token": "tok",
				"last_refresh": newRefresh.Format(time.RFC3339),
			},
		})
		if errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}
		if !registered.LastRefreshedAt.Equal(newRefresh) {
			t.Fatalf("registered.LastRefreshedAt = %v, want %v", registered.LastRefreshedAt, newRefresh)
		}
	})
}

func TestRestoreCooldownSkipsStaleAuthFailureWhenMetadataLastRefreshNewer_Issue9385(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	olderRefresh := now.Add(-30 * time.Minute)
	failedAt := now.Add(-10 * time.Minute)
	reauthedAt := now.Add(-2 * time.Minute)

	m := NewManager(nil, &RoundRobinSelector{}, nil)
	_, errRegister := m.Register(ctx, &Auth{
		ID:              "codex-reauthed.json",
		FileName:        "codex-reauthed.json",
		Provider:        "codex",
		Status:          StatusActive,
		LastRefreshedAt: olderRefresh,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "fresh-access",
			"refresh_token": "fresh-refresh",
			"last_refresh":  reauthedAt.Format(time.RFC3339),
		},
	})
	if errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	// Force an older runtime LastRefreshedAt so RestoreCooldownStates must rely on metadata last_refresh fallback.
	m.mu.Lock()
	m.auths["codex-reauthed.json"].LastRefreshedAt = olderRefresh
	m.mu.Unlock()
	store := &recordingCooldownStateStore{
		load: []CooldownStateRecord{
			{
				AuthID:               "codex-reauthed.json",
				Provider:             "codex",
				Status:               string(StatusError),
				Reason:               "token_revoked",
				NextRetryAfter:       now.Add(30 * time.Minute),
				CredentialRetryAfter: now.Add(30 * time.Minute),
				LastError:            &Error{Code: "token_revoked", Message: "token revoked", HTTPStatus: http.StatusUnauthorized},
				UpdatedAt:            failedAt,
			},
		},
	}
	m.SetCooldownStateStore(store)
	if errRestore := m.RestoreCooldownStates(ctx); errRestore != nil {
		t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
	}
	got, ok := m.GetByID("codex-reauthed.json")
	if !ok || got == nil {
		t.Fatal("expected auth to be registered")
	}
	if got.Unavailable || got.Status == StatusError {
		t.Fatalf("expected stale 401 cooldown recorded at %v to be skipped after re-auth at %v, got status=%s unavailable=%v", failedAt, reauthedAt, got.Status, got.Unavailable)
	}
}

func TestLastRefreshTimestampHelpers_Issue9385(t *testing.T) {
	oldRefresh := time.Date(2026, time.December, 27, 10, 0, 0, 0, time.UTC)
	newRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)

	if ts, ok := LastRefreshTimestampFromMetadata(map[string]any{"last_refresh": newRefresh.Format(time.RFC3339)}); !ok || !ts.Equal(newRefresh) || ts.Location() != time.UTC {
		t.Fatalf("LastRefreshTimestampFromMetadata(RFC3339) = (%v, %v), want (%v UTC, true)", ts, ok, newRefresh)
	}
	if ts, ok := LastRefreshTimestampFromMetadata(map[string]any{"last_refresh": 0, "lastRefresh": newRefresh.Unix()}); !ok || !ts.Equal(newRefresh) || ts.Location() != time.UTC {
		t.Fatalf("LastRefreshTimestampFromMetadata(fallback after 0) = (%v, %v), want (%v UTC, true)", ts, ok, newRefresh)
	}
	if ts, ok := LastRefreshTimestampFromMetadata(map[string]any{"last_refresh": 0}); ok || !ts.IsZero() {
		t.Fatalf("LastRefreshTimestampFromMetadata(0) = (%v, %v), want (zero, false)", ts, ok)
	}

	var nilAuth *Auth
	if got := nilAuth.EffectiveLastRefreshedAt(); !got.IsZero() {
		t.Fatalf("nil.EffectiveLastRefreshedAt() = %v, want zero", got)
	}

	a := &Auth{
		LastRefreshedAt: oldRefresh,
		Metadata:        map[string]any{"last_refresh": newRefresh.Format(time.RFC3339)},
	}
	if got := a.EffectiveLastRefreshedAt(); !got.Equal(newRefresh) {
		t.Fatalf("EffectiveLastRefreshedAt() with newer metadata = %v, want %v", got, newRefresh)
	}

	b := &Auth{
		LastRefreshedAt: newRefresh,
		Metadata:        map[string]any{"last_refresh": oldRefresh.Format(time.RFC3339)},
	}
	if got := b.EffectiveLastRefreshedAt(); !got.Equal(newRefresh) {
		t.Fatalf("EffectiveLastRefreshedAt() with newer runtime field = %v, want %v", got, newRefresh)
	}

	// Out-of-range microsecond Unix timestamps must be rejected so JSON marshaling never fails.
	if ts, ok := LastRefreshTimestampFromMetadata(map[string]any{"last_refresh": int64(1700000000000000)}); ok || !ts.IsZero() {
		t.Fatalf("LastRefreshTimestampFromMetadata(microseconds) = (%v, %v), want (zero, false)", ts, ok)
	}
	if ts, ok := LastRefreshTimestampFromMetadata(map[string]any{"last_refresh": float64(1700000000000000), "lastRefresh": newRefresh.Format(time.RFC3339)}); !ok || !ts.Equal(newRefresh) {
		t.Fatalf("LastRefreshTimestampFromMetadata(microseconds + fallback) = (%v, %v), want (%v, true)", ts, ok, newRefresh)
	}
	// Zero RFC3339 string on the primary key must fall through to a valid alias key.
	if ts, ok := LastRefreshTimestampFromMetadata(map[string]any{"last_refresh": "0001-01-01T00:00:00Z", "lastRefresh": newRefresh.Format(time.RFC3339)}); !ok || !ts.Equal(newRefresh) {
		t.Fatalf("LastRefreshTimestampFromMetadata(zero RFC3339 + fallback) = (%v, %v), want (%v, true)", ts, ok, newRefresh)
	}
	// EffectiveLastRefreshedAt must remain JSON-serializable even if runtime LastRefreshedAt is out of range.
	outOfRange := &Auth{
		LastRefreshedAt: time.UnixMilli(1700000000000000),
		Metadata:        map[string]any{"last_refresh": int64(1700000000000000)},
	}
	gotOutOfRange := outOfRange.EffectiveLastRefreshedAt()
	if !gotOutOfRange.IsZero() {
		t.Fatalf("EffectiveLastRefreshedAt(out-of-range) = %v, want zero", gotOutOfRange)
	}
	if _, errMarshal := json.Marshal(gotOutOfRange); errMarshal != nil {
		t.Fatalf("json.Marshal(EffectiveLastRefreshedAt) error = %v", errMarshal)
	}
	// Year-10000 boundary in positive offset (+01:00 -> 9999-12-31 23:30 UTC) and invalid offset
	// zones must be normalized to UTC so json.Marshal never fails.
	boundary := &Auth{
		LastRefreshedAt: time.Date(10000, time.January, 1, 0, 30, 0, 0, time.FixedZone("UTC+1", 3600)),
	}
	gotBoundary := boundary.EffectiveLastRefreshedAt()
	wantBoundary := time.Date(9999, time.December, 31, 23, 30, 0, 0, time.UTC)
	if !gotBoundary.Equal(wantBoundary) || gotBoundary.Location() != time.UTC {
		t.Fatalf("EffectiveLastRefreshedAt(year-10000 +01:00) = %v (%v), want %v UTC", gotBoundary, gotBoundary.Location(), wantBoundary)
	}
	if _, errMarshal := json.Marshal(gotBoundary); errMarshal != nil {
		t.Fatalf("json.Marshal(year-10000 boundary) error = %v", errMarshal)
	}
	badOffset := &Auth{
		LastRefreshedAt: time.Date(2026, time.December, 28, 2, 0, 0, 0, time.FixedZone("BAD", 25*3600)),
	}
	gotBadOffset := badOffset.EffectiveLastRefreshedAt()
	if gotBadOffset.Location() != time.UTC {
		t.Fatalf("EffectiveLastRefreshedAt(bad offset) location = %v, want UTC", gotBadOffset.Location())
	}
	if _, errMarshal := json.Marshal(gotBadOffset); errMarshal != nil {
		t.Fatalf("json.Marshal(bad offset) error = %v", errMarshal)
	}
}

func TestManagerModifyAndUpdateReconcileLastRefresh_Issue9385(t *testing.T) {
	ctx := context.Background()
	oldRefresh := time.Date(2026, time.December, 27, 10, 0, 0, 0, time.UTC)
	midRefresh := time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC)
	latestRefresh := time.Date(2026, time.December, 27, 14, 0, 0, 0, time.UTC)

	t.Run("modify_credential_replacement_with_earlier_last_refresh_does_not_inherit_old", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-mod-earlier.json",
			FileName:        "codex-mod-earlier.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		updated, committed, errMod := m.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(current *Auth) error {
			current.Metadata["access_token"] = "new-access"
			current.Metadata["refresh_token"] = "new-refresh"
			current.Metadata["last_refresh"] = midRefresh.Format(time.RFC3339)
			return nil
		})
		if errMod != nil || !committed {
			t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
		}
		if !updated.LastRefreshedAt.Equal(midRefresh) {
			t.Fatalf("updated.LastRefreshedAt = %v, want %v", updated.LastRefreshedAt, midRefresh)
		}
	})

	t.Run("modify_credential_replacement_with_cleared_last_refresh_resets_to_zero", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-mod-clear.json",
			FileName:        "codex-mod-clear.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		updated, committed, errMod := m.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(current *Auth) error {
			current.Metadata["access_token"] = "new-access"
			current.Metadata["refresh_token"] = "new-refresh"
			delete(current.Metadata, "last_refresh")
			return nil
		})
		if errMod != nil || !committed {
			t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
		}
		if !updated.LastRefreshedAt.IsZero() {
			t.Fatalf("updated.LastRefreshedAt = %v, want zero", updated.LastRefreshedAt)
		}
	})

	t.Run("same_grant_metadata_update_preserves_newer_metadata_effective_timestamp", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			disabled       bool
			attachSnapshot bool
		}{
			{name: "active_non_snapshot", disabled: false, attachSnapshot: false},
			{name: "active_file_snapshot", disabled: false, attachSnapshot: true},
			{name: "disabled", disabled: true, attachSnapshot: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := NewManager(nil, &RoundRobinSelector{}, nil)
				status := StatusActive
				if tc.disabled {
					status = StatusDisabled
				}
				_, errReg := m.Register(ctx, &Auth{
					ID:              "codex-same-" + tc.name + ".json",
					FileName:        "codex-same-" + tc.name + ".json",
					Provider:        "codex",
					Status:          status,
					Disabled:        tc.disabled,
					LastRefreshedAt: oldRefresh,
					Metadata: map[string]any{
						"type":          "codex",
						"access_token":  "same-access",
						"refresh_token": "same-refresh",
						"last_refresh":  midRefresh.Format(time.RFC3339),
					},
				})
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				// Force an older runtime field while metadata still holds midRefresh.
				m.mu.Lock()
				m.auths["codex-same-"+tc.name+".json"].LastRefreshedAt = oldRefresh
				m.mu.Unlock()

				incoming := &Auth{
					ID:       "codex-same-" + tc.name + ".json",
					FileName: "codex-same-" + tc.name + ".json",
					Provider: "codex",
					Status:   status,
					Disabled: tc.disabled,
					Metadata: map[string]any{
						"type":          "codex",
						"access_token":  "same-access",
						"refresh_token": "same-refresh",
						"note":          "metadata-edit",
					},
				}
				if tc.attachSnapshot {
					snapPath := filepath.Join(t.TempDir(), incoming.ID)
					snapBytes := []byte(`{"type":"codex","access_token":"same-access","refresh_token":"same-refresh","note":"metadata-edit"}`)
					if errWrite := os.WriteFile(snapPath, snapBytes, 0o600); errWrite != nil {
						t.Fatalf("WriteFile() error = %v", errWrite)
					}
					incoming.BindFileSnapshot(snapPath, snapBytes)
				}
				updated, errUpd := m.Update(ctx, incoming)
				if errUpd != nil {
					t.Fatalf("Update() error = %v", errUpd)
				}
				if !updated.LastRefreshedAt.Equal(midRefresh) {
					t.Fatalf("updated.LastRefreshedAt = %v, want preserved %v", updated.LastRefreshedAt, midRefresh)
				}
			})
		}
	})

	t.Run("modify_token_only_without_touching_last_refresh_clears_inherited_timestamp", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-mod-token-only.json",
			FileName:        "codex-mod-token-only.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Attributes: map[string]string{
				"last_refresh": latestRefresh.Format(time.RFC3339),
			},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		updated, committed, errMod := m.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(current *Auth) error {
			current.Metadata["access_token"] = "new-access"
			current.Metadata["refresh_token"] = "new-refresh"
			return nil
		})
		if errMod != nil || !committed {
			t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
		}
		if !updated.LastRefreshedAt.IsZero() || !updated.EffectiveLastRefreshedAt().IsZero() {
			t.Fatalf("updated LastRefreshedAt=%v Effective=%v, want both zero", updated.LastRefreshedAt, updated.EffectiveLastRefreshedAt())
		}
		if _, exists := updated.Metadata["last_refresh"]; exists {
			t.Fatalf("stale inherited metadata last_refresh was not cleared: %#v", updated.Metadata)
		}
	})

	t.Run("update_cloned_auth_token_only_clears_inherited_timestamp", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-clone-token-only.json",
			FileName:        "codex-clone-token-only.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		cloned := reg.Clone()
		cloned.Metadata["access_token"] = "new-access"
		cloned.Metadata["refresh_token"] = "new-refresh"
		updated, errUpd := m.Update(ctx, cloned)
		if errUpd != nil {
			t.Fatalf("Update() error = %v", errUpd)
		}
		if !updated.LastRefreshedAt.IsZero() || !updated.EffectiveLastRefreshedAt().IsZero() {
			t.Fatalf("updated LastRefreshedAt=%v Effective=%v, want both zero", updated.LastRefreshedAt, updated.EffectiveLastRefreshedAt())
		}
	})

	t.Run("update_refreshed_auth_reconciles_zero_runtime_timestamp_and_partial_codex_partitions", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-public-refresh.json",
			FileName:        "codex-public-refresh.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		base := reg.Clone()
		incoming := base.Clone()
		incoming.LastRefreshedAt = time.Time{}
		incoming.Metadata["access_token"] = "new-access"
		incoming.Metadata["refresh_token"] = "new-refresh"
		incoming.Metadata["last_refresh"] = midRefresh.Format(time.RFC3339)

		updated, errUpd := m.UpdateRefreshedAuth(ctx, base, incoming)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth() error = %v", errUpd)
		}
		if !updated.LastRefreshedAt.Equal(midRefresh) {
			t.Fatalf("UpdateRefreshedAuth() LastRefreshedAt = %v, want %v", updated.LastRefreshedAt, midRefresh)
		}

		// Partial Codex partition race: current concurrently rotated outer to token B (latestRefresh),
		// while an in-flight Codex patch carries stale outer A2 + fresh SIWC S2.
		// Outer patch must not apply, so current's outer LastRefreshedAt (latestRefresh) must be preserved.
		baseDual := &Auth{
			ID:                "codex-dual-race.json",
			Provider:          "codex",
			RegistrationEpoch: 1,
			LastRefreshedAt:   oldRefresh,
			Metadata: map[string]any{
				"access_token":  "outer-A1",
				"refresh_token": "outer-rt-A1",
				"last_refresh":  oldRefresh.Format(time.RFC3339),
				"siwc": map[string]any{
					"access_token":  "siwc-S1",
					"refresh_token": "siwc-rt-S1",
				},
			},
		}
		currentDual := &Auth{
			ID:                "codex-dual-race.json",
			Provider:          "codex",
			RegistrationEpoch: 1,
			LastRefreshedAt:   latestRefresh,
			Metadata: map[string]any{
				"access_token":  "outer-B",
				"refresh_token": "outer-rt-B",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
				"siwc": map[string]any{
					"access_token":  "siwc-S1",
					"refresh_token": "siwc-rt-S1",
				},
			},
		}
		patchAfter := map[string]any{
			"access_token":  "outer-A2",
			"refresh_token": "outer-rt-A2",
			"siwc": map[string]any{
				"access_token":  "siwc-S2",
				"refresh_token": "siwc-rt-S2",
			},
		}
		for _, upstream := range []bool{false, true} {
			patch := codex.NewCredentialRefreshPatch(baseDual.Metadata, patchAfter, true, true)
			patch.SetUpstreamRefreshed(upstream)
			updDual := baseDual.Clone()
			updDual.Metadata = patchAfter
			updDual.CodexRefreshPatch = patch
			if upstream {
				updDual.LastRefreshedAt = midRefresh
			} else {
				updDual.LastRefreshedAt = time.Time{}
			}
			merged := MergeRefreshedAuth(baseDual, currentDual, updDual)
			if !merged.LastRefreshedAt.Equal(latestRefresh) {
				t.Fatalf("upstream=%v partial Codex merge LastRefreshedAt = %v, want preserved current %v", upstream, merged.LastRefreshedAt, latestRefresh)
			}
		}
	})

	t.Run("update_refreshed_auth_cloned_without_resetting_runtime_last_refresh", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-refresh-clone.json",
			FileName:        "codex-refresh-clone.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		// Clone retains LastRefreshedAt=latestRefresh while replacing tokens with earlier metadata last_refresh.
		base1 := reg.Clone()
		incoming1 := base1.Clone()
		incoming1.Metadata["access_token"] = "new-access-1"
		incoming1.Metadata["refresh_token"] = "new-refresh-1"
		incoming1.Metadata["last_refresh"] = midRefresh.Format(time.RFC3339)
		upd1, errUpd1 := m.UpdateRefreshedAuth(ctx, base1, incoming1)
		if errUpd1 != nil {
			t.Fatalf("UpdateRefreshedAuth(earlier) error = %v", errUpd1)
		}
		if !upd1.LastRefreshedAt.Equal(midRefresh) {
			t.Fatalf("UpdateRefreshedAuth(earlier) LastRefreshedAt = %v, want %v", upd1.LastRefreshedAt, midRefresh)
		}

		// Clone retains LastRefreshedAt=midRefresh while replacing tokens and removing last_refresh.
		base2 := upd1.Clone()
		incoming2 := base2.Clone()
		incoming2.Metadata["access_token"] = "new-access-2"
		incoming2.Metadata["refresh_token"] = "new-refresh-2"
		delete(incoming2.Metadata, "last_refresh")
		upd2, errUpd2 := m.UpdateRefreshedAuth(ctx, base2, incoming2)
		if errUpd2 != nil {
			t.Fatalf("UpdateRefreshedAuth(missing) error = %v", errUpd2)
		}
		if !upd2.LastRefreshedAt.IsZero() || !upd2.EffectiveLastRefreshedAt().IsZero() {
			t.Fatalf("UpdateRefreshedAuth(missing) LastRefreshedAt=%v Effective=%v, want zero", upd2.LastRefreshedAt, upd2.EffectiveLastRefreshedAt())
		}
	})

	t.Run("update_refreshed_auth_siwc_only_without_patch_preserves_outer_last_refresh", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		outerLast := now.Add(-10 * time.Minute)
		outerExp := now.Add(24 * time.Hour)

		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-siwc-only.json",
			FileName:        "codex-siwc-only.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: outerLast,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "outer-at",
				"refresh_token": "outer-rt",
				"expired":       outerExp.Format(time.RFC3339),
				"last_refresh":  outerLast.Format(time.RFC3339),
				"siwc": map[string]any{
					"access_token":  "siwc-at-1",
					"refresh_token": "siwc-rt-1",
				},
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		base := reg.Clone()
		incoming := base.Clone()
		incoming.LastRefreshedAt = time.Time{}
		incoming.Metadata["siwc"] = map[string]any{
			"access_token":  "siwc-at-2",
			"refresh_token": "siwc-rt-2",
		}
		updated, errUpd := m.UpdateRefreshedAuth(ctx, base, incoming)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth(SIWC-only) error = %v", errUpd)
		}
		if !updated.LastRefreshedAt.Equal(outerLast) {
			t.Fatalf("SIWC-only update LastRefreshedAt = %v, want preserved %v", updated.LastRefreshedAt, outerLast)
		}
		if gotMeta, _ := updated.Metadata["last_refresh"].(string); gotMeta != outerLast.Format(time.RFC3339) {
			t.Fatalf("SIWC-only update Metadata[last_refresh] = %q, want %q", gotMeta, outerLast.Format(time.RFC3339))
		}
		_, _, needsOuter := CodexOuterNeedsRefresh(updated, now)
		if needsOuter {
			t.Fatal("SIWC-only update must not strip outer last_refresh or invalidate #9322 proportional backoff")
		}
	})

	t.Run("modify_partial_refresh_key_update_clears_stale_inherited_keys", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg1, errReg1 := m.Register(ctx, &Auth{
			ID:              "codex-partial-attr.json",
			FileName:        "codex-partial-attr.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Attributes: map[string]string{
				"last_refresh": latestRefresh.Format(time.RFC3339),
			},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg1 != nil {
			t.Fatalf("Register(reg1) error = %v", errReg1)
		}
		// Delete metadata last_refresh while leaving inherited attribute last_refresh untouched.
		upd1, committed1, errMod1 := m.Modify(ctx, reg1.ID, reg1.RegistrationEpoch, func(current *Auth) error {
			current.Metadata["access_token"] = "new-at"
			current.Metadata["refresh_token"] = "new-rt"
			delete(current.Metadata, "last_refresh")
			return nil
		})
		if errMod1 != nil || !committed1 {
			t.Fatalf("Modify(reg1) = (committed=%v, err=%v)", committed1, errMod1)
		}
		if !upd1.LastRefreshedAt.IsZero() || !upd1.EffectiveLastRefreshedAt().IsZero() {
			t.Fatalf("upd1 LastRefreshedAt=%v Effective=%v, want both zero", upd1.LastRefreshedAt, upd1.EffectiveLastRefreshedAt())
		}
		if _, exists := upd1.Attributes["last_refresh"]; exists {
			t.Fatalf("stale inherited attribute last_refresh was not cleared: %#v", upd1.Attributes)
		}

		// Update alias key lastRefresh while leaving inherited canonical key last_refresh untouched.
		reg2, errReg2 := m.Register(ctx, &Auth{
			ID:              "codex-partial-alias.json",
			FileName:        "codex-partial-alias.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg2 != nil {
			t.Fatalf("Register(reg2) error = %v", errReg2)
		}
		upd2, committed2, errMod2 := m.Modify(ctx, reg2.ID, reg2.RegistrationEpoch, func(current *Auth) error {
			current.Metadata["access_token"] = "new-at"
			current.Metadata["refresh_token"] = "new-rt"
			current.Metadata["lastRefresh"] = midRefresh.Format(time.RFC3339)
			return nil
		})
		if errMod2 != nil || !committed2 {
			t.Fatalf("Modify(reg2) = (committed=%v, err=%v)", committed2, errMod2)
		}
		if !upd2.LastRefreshedAt.Equal(midRefresh) || !upd2.EffectiveLastRefreshedAt().Equal(midRefresh) {
			t.Fatalf("upd2 LastRefreshedAt=%v Effective=%v, want %v", upd2.LastRefreshedAt, upd2.EffectiveLastRefreshedAt(), midRefresh)
		}
		if _, exists := upd2.Metadata["last_refresh"]; exists {
			t.Fatalf("stale canonical metadata last_refresh was not cleared: %#v", upd2.Metadata)
		}
	})

	t.Run("sdk_implicit_oauth_followed_by_watcher_explicit_auth_kind_note_edit_preserves_last_refresh", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		dir := t.TempDir()
		fileName := "codex-implicit-oauth.json"
		filePath := filepath.Join(dir, fileName)
		// Registered directly via SDK without explicit AttributeAuthKind.
		if _, errReg := m.Register(ctx, &Auth{
			ID:              fileName,
			FileName:        fileName,
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "same-at",
				"refresh_token": "same-rt",
				"last_refresh":  oldRefresh.Format(time.RFC3339),
			},
		}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		snapBytes := []byte(`{"type":"codex","access_token":"same-at","refresh_token":"same-rt","last_refresh":"` + oldRefresh.Format(time.RFC3339) + `","note":"watcher-edit"}`)
		if errWrite := os.WriteFile(filePath, snapBytes, 0o600); errWrite != nil {
			t.Fatalf("WriteFile() error = %v", errWrite)
		}
		incoming := &Auth{
			ID:              fileName,
			FileName:        fileName,
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: oldRefresh,
			Attributes: map[string]string{
				AttributePath:     filePath,
				AttributeAuthKind: AuthKindOAuth,
			},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "same-at",
				"refresh_token": "same-rt",
				"last_refresh":  oldRefresh.Format(time.RFC3339),
				"note":          "watcher-edit",
			},
		}
		incoming.BindFileSnapshot(filePath, snapBytes)

		updated, errUpd := m.Update(ctx, incoming)
		if errUpd != nil {
			t.Fatalf("Update() error = %v", errUpd)
		}
		if !updated.LastRefreshedAt.Equal(latestRefresh) {
			t.Fatalf("updated.LastRefreshedAt = %v, want preserved %v", updated.LastRefreshedAt, latestRefresh)
		}
	})

	t.Run("partial_codex_patch_same_second_outer_rotation_does_not_delete_outer_last_refresh", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		sameSecondLast := now.Add(-10 * time.Minute)
		outerExp := now.Add(24 * time.Hour)

		baseDual := &Auth{
			ID:                "codex-same-sec-race.json",
			Provider:          "codex",
			RegistrationEpoch: 1,
			LastRefreshedAt:   sameSecondLast,
			Metadata: map[string]any{
				"access_token":  "outer-A1",
				"refresh_token": "outer-rt-A1",
				"expired":       outerExp.Format(time.RFC3339),
				"last_refresh":  sameSecondLast.Format(time.RFC3339),
				"siwc": map[string]any{
					"access_token":  "siwc-S1",
					"refresh_token": "siwc-rt-S1",
				},
			},
		}
		// Concurrent writer rotated outer to B with the exact same second last_refresh as A1.
		currentDual := &Auth{
			ID:                "codex-same-sec-race.json",
			Provider:          "codex",
			RegistrationEpoch: 1,
			LastRefreshedAt:   sameSecondLast,
			Metadata: map[string]any{
				"access_token":  "outer-B",
				"refresh_token": "outer-rt-B",
				"expired":       outerExp.Format(time.RFC3339),
				"last_refresh":  sameSecondLast.Format(time.RFC3339),
				"siwc": map[string]any{
					"access_token":  "siwc-S1",
					"refresh_token": "siwc-rt-S1",
				},
			},
		}
		// Stale in-flight patch has outer A2 without last_refresh plus fresh SIWC S2.
		patchAfter := map[string]any{
			"access_token":  "outer-A2",
			"refresh_token": "outer-rt-A2",
			"expired":       outerExp.Format(time.RFC3339),
			"siwc": map[string]any{
				"access_token":  "siwc-S2",
				"refresh_token": "siwc-rt-S2",
			},
		}
		patch := codex.NewCredentialRefreshPatch(baseDual.Metadata, patchAfter, true, true)
		patch.SetUpstreamRefreshed(false)
		updDual := baseDual.Clone()
		updDual.Metadata = patchAfter
		updDual.CodexRefreshPatch = patch
		updDual.LastRefreshedAt = time.Time{}

		merged := MergeRefreshedAuth(baseDual, currentDual, updDual)
		if gotAT, _ := merged.Metadata["access_token"].(string); gotAT != "outer-B" {
			t.Fatalf("merged outer access_token = %q, want outer-B preserved", gotAT)
		}
		if gotMeta, _ := merged.Metadata["last_refresh"].(string); gotMeta != sameSecondLast.Format(time.RFC3339) {
			t.Fatalf("merged outer Metadata[last_refresh] = %q, want preserved %q", gotMeta, sameSecondLast.Format(time.RFC3339))
		}
		if !merged.LastRefreshedAt.Equal(sameSecondLast) {
			t.Fatalf("merged LastRefreshedAt = %v, want %v", merged.LastRefreshedAt, sameSecondLast)
		}
		_, _, needsOuter := CodexOuterNeedsRefresh(merged, now)
		if needsOuter {
			t.Fatal("unapplied outer patch must not delete outer last_refresh or break #9322 backoff")
		}
	})

	t.Run("update_refreshed_auth_with_nil_base_clears_inherited_last_refresh_when_omitted", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		_, errReg := m.Register(ctx, &Auth{
			ID:              "codex-nil-base.json",
			FileName:        "codex-nil-base.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		incoming := &Auth{
			ID:       "codex-nil-base.json",
			FileName: "codex-nil-base.json",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "new-at",
				"refresh_token": "new-rt",
			},
		}
		updated, errUpd := m.UpdateRefreshedAuth(ctx, nil, incoming)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth(nil base) error = %v", errUpd)
		}
		if !updated.LastRefreshedAt.IsZero() || !updated.EffectiveLastRefreshedAt().IsZero() {
			t.Fatalf("UpdateRefreshedAuth(nil base) LastRefreshedAt=%v Effective=%v, want both zero", updated.LastRefreshedAt, updated.EffectiveLastRefreshedAt())
		}
		if _, exists := updated.Metadata["last_refresh"]; exists {
			t.Fatalf("stale inherited metadata last_refresh was not cleared on nil-base refresh: %#v", updated.Metadata)
		}
	})

	t.Run("update_refreshed_auth_with_nil_base_preserves_independent_same_second_last_refresh", func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		_, errReg := m.Register(ctx, &Auth{
			ID:              "codex-nil-base-same-sec.json",
			FileName:        "codex-nil-base-same-sec.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		// Independent struct (RegistrationEpoch == 0) carrying a new token refreshed in the same second.
		incoming := &Auth{
			ID:              "codex-nil-base-same-sec.json",
			FileName:        "codex-nil-base-same-sec.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "new-at",
				"refresh_token": "new-rt",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		}
		updated, errUpd := m.UpdateRefreshedAuth(ctx, nil, incoming)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth(nil base same-second) error = %v", errUpd)
		}
		if !updated.LastRefreshedAt.Equal(latestRefresh) {
			t.Fatalf("LastRefreshedAt = %v, want preserved %v", updated.LastRefreshedAt, latestRefresh)
		}
		if gotMeta, _ := updated.Metadata["last_refresh"].(string); gotMeta != latestRefresh.Format(time.RFC3339) {
			t.Fatalf("Metadata[last_refresh] = %q, want %q", gotMeta, latestRefresh.Format(time.RFC3339))
		}
	})

	t.Run("update_refreshed_auth_with_nil_base_clears_stale_backoff_and_due_in_credential_check", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		_, errReg := m.Register(ctx, &Auth{
			ID:               "codex-nil-base-backoff.json",
			FileName:         "codex-nil-base-backoff.json",
			Provider:         "codex",
			Status:           StatusActive,
			LastRefreshedAt:  now.Add(-10 * time.Minute),
			NextRefreshAfter: now.Add(20 * time.Hour),
			RefreshFailures:  3,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"expired":       now.Add(10 * 24 * time.Hour).Format(time.RFC3339),
				"last_refresh":  now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		incoming := &Auth{
			ID:       "codex-nil-base-backoff.json",
			FileName: "codex-nil-base-backoff.json",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "new-at",
				"refresh_token": "new-rt",
				"expired":       now.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}
		updated, errUpd := m.UpdateRefreshedAuth(ctx, nil, incoming)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth(nil base backoff) error = %v", errUpd)
		}
		if !updated.NextRefreshAfter.IsZero() || updated.RefreshFailures != 0 {
			t.Fatalf("stale backoff survived nil-base replacement: NextRefreshAfter=%v RefreshFailures=%d", updated.NextRefreshAfter, updated.RefreshFailures)
		}
		check := RefreshPolicy{}.CredentialCheck(updated, now, 0, false, RefreshCapabilities{})
		if check.Next.IsZero() || check.Next.After(now) {
			t.Fatalf("CredentialCheck().Next = %v (now=%v), want due immediately for new credential without last_refresh inside 96h window", check.Next, now)
		}
	})

	t.Run("disabled_clone_token_replacement_clears_stale_backoff_for_credential_check", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:               "codex-disabled-backoff.json",
			FileName:         "codex-disabled-backoff.json",
			Provider:         "codex",
			Disabled:         true,
			Status:           StatusDisabled,
			LastRefreshedAt:  now.Add(-10 * time.Minute),
			NextRefreshAfter: now.Add(20 * time.Hour),
			RefreshFailures:  4,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"expired":       now.Add(10 * 24 * time.Hour).Format(time.RFC3339),
				"last_refresh":  now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		updated, committed, errMod := m.Modify(ctx, reg.ID, reg.RegistrationEpoch, func(cur *Auth) error {
			cur.Disabled = false
			cur.Status = StatusActive
			cur.Metadata["access_token"] = "new-at"
			cur.Metadata["refresh_token"] = "new-rt"
			cur.Metadata["expired"] = now.Add(24 * time.Hour).Format(time.RFC3339)
			delete(cur.Metadata, "last_refresh")
			return nil
		})
		if errMod != nil || !committed {
			t.Fatalf("Modify() = (committed=%v, err=%v), want committed=true nil", committed, errMod)
		}
		if !updated.NextRefreshAfter.IsZero() || updated.RefreshFailures != 0 {
			t.Fatalf("stale backoff survived disabled clone replacement: NextRefreshAfter=%v RefreshFailures=%d", updated.NextRefreshAfter, updated.RefreshFailures)
		}
		check := RefreshPolicy{}.CredentialCheck(updated, now, 0, false, RefreshCapabilities{})
		if check.Next.IsZero() || check.Next.After(now) {
			t.Fatalf("CredentialCheck().Next = %v (now=%v), want due immediately after re-enable with rotated tokens", check.Next, now)
		}
	})

	t.Run("update_refreshed_auth_rejects_out_of_range_runtime_last_refresh_and_falls_back_to_metadata", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		metaLast := now.Add(-10 * time.Minute)
		outOfRange := time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:              "codex-oor-refresh.json",
			FileName:        "codex-oor-refresh.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"expired":       now.Add(24 * time.Hour).Format(time.RFC3339),
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		upd := reg.Clone()
		upd.LastRefreshedAt = outOfRange
		upd.Metadata["access_token"] = "new-at"
		upd.Metadata["refresh_token"] = "new-rt"
		upd.Metadata["last_refresh"] = metaLast.Format(time.RFC3339)

		updated, errUpd := m.UpdateRefreshedAuth(ctx, reg, upd)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth(out-of-range) error = %v", errUpd)
		}
		if !updated.LastRefreshedAt.Equal(metaLast) || updated.LastRefreshedAt.Location() != time.UTC {
			t.Fatalf("LastRefreshedAt = %v (%v), want UTC fallback %v", updated.LastRefreshedAt, updated.LastRefreshedAt.Location(), metaLast)
		}
		if gotOuter := codexOuterLastRefresh(updated); !gotOuter.Equal(metaLast) {
			t.Fatalf("codexOuterLastRefresh = %v, want %v", gotOuter, metaLast)
		}
		// Also ensure codexOuterLastRefresh ignores out-of-range runtime LastRefreshedAt directly.
		updated.LastRefreshedAt = outOfRange
		if gotOuter := codexOuterLastRefresh(updated); !gotOuter.Equal(metaLast) {
			t.Fatalf("codexOuterLastRefresh with corrupted runtime field = %v, want %v", gotOuter, metaLast)
		}
	})

	t.Run("numeric_zero_expired_keeps_token_invalid", func(t *testing.T) {
		now := time.Now().UTC()
		a := &Auth{
			ID:       "zero-exp.json",
			Provider: "codex",
			Metadata: map[string]any{
				"access_token": "opaque-token-without-jwt-exp",
				"expired":      float64(0),
			},
		}
		exp, ok := a.ExpirationTime()
		if !ok || !exp.IsZero() {
			t.Fatalf("ExpirationTime(expired=0) = (%v, %v), want (zero, true)", exp, ok)
		}
		if a.HasValidAccessToken(now) {
			t.Fatal("HasValidAccessToken(expired=0) = true, want false")
		}
	})

	t.Run("disabled_refresh_token_replacement_clears_inherited_refresh_failures", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(ctx, &Auth{
			ID:               "disabled-refresh-failures.json",
			FileName:         "disabled-refresh-failures.json",
			Provider:         "codex",
			Disabled:         true,
			Status:           StatusDisabled,
			LastRefreshedAt:  now.Add(-10 * time.Minute),
			NextRefreshAfter: now.Add(20 * time.Hour),
			RefreshFailures:  4,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"last_refresh":  now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		upd := reg.Clone()
		upd.Metadata["access_token"] = "new-at"
		upd.Metadata["refresh_token"] = "new-rt"
		explicitNext := now.Add(2 * time.Hour)
		upd.NextRefreshAfter = explicitNext
		delete(upd.Metadata, "last_refresh")

		updated, errUpd := m.UpdateRefreshedAuth(ctx, reg, upd)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth(disabled clone) error = %v", errUpd)
		}
		if updated.RefreshFailures != 0 {
			t.Fatalf("disabled refresh replacement with explicit NextRefreshAfter kept stale RefreshFailures=%d, want 0", updated.RefreshFailures)
		}
		if !updated.NextRefreshAfter.Equal(explicitNext) {
			t.Fatalf("explicit NextRefreshAfter = %v, want %v", updated.NextRefreshAfter, explicitNext)
		}
	})

	t.Run("unregistered_clone_with_nil_base_clears_inherited_last_refresh_and_same_second_real_refresh_preserves_metadata", func(t *testing.T) {
		baseSec := time.Date(2026, time.December, 28, 12, 0, 0, 0, time.UTC)
		// 1) Unregistered Auth.Clone() (RegistrationEpoch == 0) with base == nil.
		unregCurrent := &Auth{
			ID:              "unreg-clone.json",
			Provider:        "codex",
			LastRefreshedAt: baseSec,
			Metadata: map[string]any{
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"last_refresh":  baseSec.Format(time.RFC3339),
			},
		}
		unregCloned := unregCurrent.Clone()
		unregCloned.Metadata["access_token"] = "new-at"
		unregCloned.Metadata["refresh_token"] = "new-rt"
		mergedUnreg := MergeRefreshedAuth(nil, unregCurrent, unregCloned)
		if !mergedUnreg.LastRefreshedAt.IsZero() {
			t.Fatalf("unregistered clone LastRefreshedAt = %v, want zero", mergedUnreg.LastRefreshedAt)
		}
		if _, exists := mergedUnreg.Metadata["last_refresh"]; exists {
			t.Fatalf("unregistered clone leaked stale metadata last_refresh: %#v", mergedUnreg.Metadata)
		}

		// 1b) Two independent unregistered structs (RegistrationEpoch == 0) with identical same-second timestamp preserve explicit last_refresh.
		independentUnreg := &Auth{
			ID:              "unreg-clone.json",
			Provider:        "codex",
			LastRefreshedAt: baseSec,
			Metadata: map[string]any{
				"access_token":  "independent-new-at",
				"refresh_token": "independent-new-rt",
				"last_refresh":  baseSec.Format(time.RFC3339),
			},
		}
		mergedIndep := MergeRefreshedAuth(nil, unregCurrent, independentUnreg)
		if !mergedIndep.LastRefreshedAt.Equal(baseSec) {
			t.Fatalf("independent unregistered same-second LastRefreshedAt = %v, want preserved %v", mergedIndep.LastRefreshedAt, baseSec)
		}
		if gotMeta, _ := mergedIndep.Metadata["last_refresh"].(string); gotMeta != baseSec.Format(time.RFC3339) {
			t.Fatalf("independent unregistered same-second Metadata[last_refresh] = %q, want %q", gotMeta, baseSec.Format(time.RFC3339))
		}

		// 2) Real refresh occurring within the same RFC3339 second (distinct sub-second LastRefreshedAt) preserves metadata last_refresh.
		sameSecSub := baseSec.Add(250 * time.Millisecond)
		base := &Auth{
			ID:                "same-sec-real-refresh.json",
			Provider:          "claude",
			RegistrationEpoch: 1,
			LastRefreshedAt:   baseSec,
			Metadata: map[string]any{
				"access_token":  "old-at",
				"refresh_token": "old-rt",
				"last_refresh":  baseSec.Format(time.RFC3339),
				"lastRefresh":   baseSec.Add(-2 * time.Hour).Format(time.RFC3339),
			},
		}
		upd := base.Clone()
		upd.Metadata["access_token"] = "new-at"
		upd.Metadata["refresh_token"] = "new-rt"
		upd.Metadata["last_refresh"] = sameSecSub.Format(time.RFC3339)
		upd.LastRefreshedAt = sameSecSub

		mergedSameSec := MergeRefreshedAuth(base, base.Clone(), upd)
		if gotMeta, _ := mergedSameSec.Metadata["last_refresh"].(string); gotMeta != baseSec.Format(time.RFC3339) {
			t.Fatalf("same-second real refresh dropped Metadata[last_refresh]: got %q, want %q", gotMeta, baseSec.Format(time.RFC3339))
		}
		if _, staleAlias := mergedSameSec.Metadata["lastRefresh"]; staleAlias {
			t.Fatalf("older untouched alias lastRefresh should still be stripped: %#v", mergedSameSec.Metadata)
		}
		reloadedLast, okReload := LastRefreshTimestampFromMetadata(mergedSameSec.Metadata)
		if !okReload || !reloadedLast.Equal(baseSec) {
			t.Fatalf("reloaded LastRefreshTimestampFromMetadata = (%v, %v), want (%v, true)", reloadedLast, okReload, baseSec)
		}
	})

	t.Run("persist_adoption_marks_base_superseded_for_strict_refresh_callers", func(t *testing.T) {
		savingStore := &adoptingStoreIssue9385{
			adoptAT: "disk-B-at",
			adoptRT: "disk-B-rt",
		}
		m := NewManager(savingStore, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(WithSkipPersist(ctx), &Auth{
			ID:              "strict-adopt.json",
			FileName:        "strict-adopt.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "token-A",
				"refresh_token": "rt-A",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		upd := reg.Clone()
		upd.Metadata["access_token"] = "token-A-refreshed"
		upd.Metadata["refresh_token"] = "rt-A-refreshed"
		upd.LastRefreshedAt = latestRefresh.Add(time.Hour)

		saved, committed, baseSuperseded, errUpd := m.updateRefreshedAuthWithStatus(ctx, reg, upd)
		if errUpd != nil {
			t.Fatalf("updateRefreshedAuthWithStatus() error = %v", errUpd)
		}
		if !committed || !baseSuperseded {
			t.Fatalf("committed=%v baseSuperseded=%v, want committed=true baseSuperseded=true when store adopts different credential", committed, baseSuperseded)
		}
		if gotAT, _ := saved.Metadata["access_token"].(string); gotAT != "disk-B-at" {
			t.Fatalf("saved access_token = %q, want disk-B-at", gotAT)
		}
		if !saved.LastRefreshedAt.IsZero() {
			t.Fatalf("saved LastRefreshedAt = %v, want zero for adopted disk-B without last_refresh", saved.LastRefreshedAt)
		}
	})

	t.Run("persist_metadata_entry_releases_locks_before_reentrant_cooldown_store_callback", func(t *testing.T) {
		savingStore := &adoptingStoreIssue9385{
			adoptAT: "disk-B-at",
			adoptRT: "disk-B-rt",
		}
		m := NewManager(savingStore, &RoundRobinSelector{}, nil)
		reentered := false
		var authID string
		var regEpoch uint64
		m.SetCooldownStateStore(&reentrantCooldownStoreIssue9385{
			onSave: func() {
				reentered = true
				_, _, errReenter := m.Modify(ctx, authID, regEpoch, func(cur *Auth) error {
					cur.Metadata["reentrant_ok"] = true
					return nil
				})
				if errReenter != nil {
					t.Errorf("reentrant Modify() error = %v", errReenter)
				}
			},
		})
		reg, errReg := m.Register(WithSkipPersist(ctx), &Auth{
			ID:                  "reentrant-meta.json",
			FileName:            "reentrant-meta.json",
			Provider:            "codex",
			Status:              StatusError,
			Unavailable:         true,
			LastError:           &Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized},
			RejectedAccessToken: "token-A",
			LastRefreshedAt:     latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "token-A",
				"refresh_token": "rt-A",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		authID = reg.ID
		regEpoch = reg.RegistrationEpoch

		okPersist, _ := m.PersistMetadataEntry(ctx, reg.ID, reg.RegistrationEpoch, "hint", "val", nil)
		if !okPersist {
			t.Fatal("PersistMetadataEntry failed")
		}
		if !reentered {
			t.Fatal("expected cooldown store callback to run and reenter Modify without deadlock")
		}
	})

	t.Run("bind_codex_siwc_clears_credential_retry_after_and_disabled_rejection_state", func(t *testing.T) {
		dir := t.TempDir()
		now := time.Now().UTC().Truncate(time.Second)

		// 1) Enabled auth with stale credentialRetryAfter + 401.
		filePath := filepath.Join(dir, "codex-siwc-credretry.json")
		diskJSON := []byte(`{"type":"codex","account_id":"acc-1","email":"user@example.com","access_token":"token-A","refresh_token":"rt-A","expired":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, diskJSON, 0o600); errWrite != nil {
			t.Fatalf("WriteFile() error = %v", errWrite)
		}
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.SetConfigSnapshot(&internalconfig.Config{AuthDir: dir})
		reg, errReg := m.Register(WithSkipPersist(ctx), &Auth{
			ID:                   "codex-siwc-credretry.json",
			FileName:             "codex-siwc-credretry.json",
			Provider:             "codex",
			Status:               StatusError,
			Unavailable:          true,
			LastError:            &Error{Code: "unauthorized", Message: "401 unauthorized", HTTPStatus: http.StatusUnauthorized},
			RejectedAccessToken:  "token-A",
			credentialRetryAfter: now.Add(30 * time.Minute),
			Attributes:           map[string]string{AttributePath: filePath},
			Metadata: map[string]any{
				"type":          "codex",
				"account_id":    "acc-1",
				"access_token":  "token-A",
				"refresh_token": "rt-A",
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		bound, errBind := m.BindCodexSIWC(ctx, reg.ID, reg.RegistrationEpoch, "acc-1", &codex.CodexSIWCTokenData{
			AccessToken:  "siwc-fresh-at",
			RefreshToken: "siwc-fresh-rt",
			ClientID:     "client-1",
			Expire:       now.Add(1 * time.Hour).Format(time.RFC3339),
		})
		if errBind != nil {
			t.Fatalf("BindCodexSIWC() error = %v", errBind)
		}
		if !bound.credentialRetryAfter.IsZero() || bound.Unavailable || bound.Status != StatusActive {
			t.Fatalf("BindCodexSIWC left stale credentialRetryAfter/401 state: credentialRetryAfter=%v unavailable=%v status=%v", bound.credentialRetryAfter, bound.Unavailable, bound.Status)
		}

		// 2) Disabled auth with stale rejection/sign-in state must clear rejection flags while staying disabled.
		disPath := filepath.Join(dir, "codex-siwc-disabled.json")
		disJSON := []byte(`{"type":"codex","account_id":"acc-2","disabled":true,"access_token":"token-D-new","refresh_token":"rt-D-new","expired":"` + now.Add(24*time.Hour).Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(disPath, disJSON, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(disabled) error = %v", errWrite)
		}
		regDis, errRegDis := m.Register(WithSkipPersist(ctx), &Auth{
			ID:                   "codex-siwc-disabled.json",
			FileName:             "codex-siwc-disabled.json",
			Provider:             "codex",
			Disabled:             true,
			Status:               StatusDisabled,
			RejectedAccessToken:  "token-D-old",
			RejectedRefreshToken: "rt-D-old",
			RequiresSignIn:       true,
			RefreshFailures:      3,
			Attributes:           map[string]string{AttributePath: disPath},
			Metadata: map[string]any{
				"type":          "codex",
				"account_id":    "acc-2",
				"disabled":      true,
				"access_token":  "token-D-old",
				"refresh_token": "rt-D-old",
			},
		})
		if errRegDis != nil {
			t.Fatalf("Register(disabled) error = %v", errRegDis)
		}
		boundDis, errBindDis := m.BindCodexSIWC(ctx, regDis.ID, regDis.RegistrationEpoch, "acc-2", &codex.CodexSIWCTokenData{
			AccessToken:  "siwc-dis-at",
			RefreshToken: "siwc-dis-rt",
			ClientID:     "client-2",
			Expire:       now.Add(1 * time.Hour).Format(time.RFC3339),
		})
		if errBindDis != nil {
			t.Fatalf("BindCodexSIWC(disabled) error = %v", errBindDis)
		}
		if !boundDis.Disabled || boundDis.Status != StatusDisabled {
			t.Fatalf("disabled auth lost disabled state: disabled=%v status=%v", boundDis.Disabled, boundDis.Status)
		}
		if boundDis.RejectedAccessToken != "" || boundDis.RejectedRefreshToken != "" || boundDis.RequiresSignIn || boundDis.RefreshFailures != 0 {
			t.Fatalf("disabled BindCodexSIWC kept stale rejection/renewal state: rejAT=%q rejRT=%q reqSignIn=%v failures=%d", boundDis.RejectedAccessToken, boundDis.RejectedRefreshToken, boundDis.RequiresSignIn, boundDis.RefreshFailures)
		}
	})

	t.Run("disk_adoption_during_mark_result_and_persist_metadata_updates_all_scheduler_shards_and_watchers", func(t *testing.T) {
		savingStore := &adoptingStoreIssue9385{
			adoptAT: "disk-B-at",
			adoptRT: "disk-B-rt",
		}
		globalReg := registry.GetGlobalRegistry()
		authID := "sched-adopt-issue9385.json"
		globalReg.RegisterClient(authID, "codex", []*registry.ModelInfo{
			{ID: "gpt-5"},
			{ID: "gpt-5-mini"},
		})
		t.Cleanup(func() {
			globalReg.UnregisterClient(authID)
		})

		m := NewManager(savingStore, &RoundRobinSelector{}, nil)
		reg, errReg := m.Register(WithSkipPersist(ctx), &Auth{
			ID:              authID,
			FileName:        authID,
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "token-A",
				"refresh_token": "rt-A",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		// Warm two separate model shards in the request scheduler with token-A.
		for _, model := range []string{"gpt-5", "gpt-5-mini"} {
			picked, errPick := m.scheduler.pickSingle(ctx, "codex", model, cliproxyexecutor.Options{}, nil)
			if errPick != nil || picked == nil {
				t.Fatalf("initial pickSingle(%s) = (%v, %v), want auth", model, picked, errPick)
			}
			if gotAT, _ := picked.Metadata["access_token"].(string); gotAT != "token-A" {
				t.Fatalf("initial pickSingle(%s) access_token = %q, want token-A", model, gotAT)
			}
		}

		watchCh, stopWatch := m.WatchAuthChanges(reg.ID)
		defer stopWatch()

		// Successful MarkResult on gpt-5 triggers Store.Save which adopts disk-B-at.
		m.MarkResult(ctx, Result{
			AuthID:            reg.ID,
			Provider:          "codex",
			Model:             "gpt-5",
			Success:           true,
			RegistrationEpoch: reg.RegistrationEpoch,
			CredentialVersion: reg.CredentialVersion,
		})

		select {
		case <-watchCh:
		default:
			t.Fatal("expected WatchAuthChanges notification after MarkResult adopted disk credentials")
		}
		// Both warmed shards (including untouched gpt-5-mini) must immediately serve disk-B-at.
		for _, model := range []string{"gpt-5", "gpt-5-mini"} {
			picked, errPick := m.scheduler.pickSingle(ctx, "codex", model, cliproxyexecutor.Options{}, nil)
			if errPick != nil || picked == nil {
				t.Fatalf("post-adoption pickSingle(%s) = (%v, %v), want auth", model, picked, errPick)
			}
			if gotAT, _ := picked.Metadata["access_token"].(string); gotAT != "disk-B-at" {
				t.Fatalf("post-adoption pickSingle(%s) access_token = %q, want disk-B-at", model, gotAT)
			}
		}

		// Now rotate store to disk-C-at and adopt via PersistMetadataEntry.
		savingStore.adoptAT = "disk-C-at"
		savingStore.adoptRT = "disk-C-rt"
		okPersist, _ := m.PersistMetadataEntry(ctx, reg.ID, reg.RegistrationEpoch, "hint", "v2", nil)
		if !okPersist {
			t.Fatal("PersistMetadataEntry failed")
		}
		select {
		case <-watchCh:
		default:
			t.Fatal("expected WatchAuthChanges notification after PersistMetadataEntry adopted disk credentials")
		}
		for _, model := range []string{"gpt-5", "gpt-5-mini"} {
			picked, errPick := m.scheduler.pickSingle(ctx, "codex", model, cliproxyexecutor.Options{}, nil)
			if errPick != nil || picked == nil {
				t.Fatalf("post-meta pickSingle(%s) = (%v, %v), want auth", model, picked, errPick)
			}
			if gotAT, _ := picked.Metadata["access_token"].(string); gotAT != "disk-C-at" {
				t.Fatalf("post-meta pickSingle(%s) access_token = %q, want disk-C-at", model, gotAT)
			}
		}
	})

	t.Run("partial_refresh_failure_preserves_matching_partition_rejection_when_other_partition_adopts_disk", func(t *testing.T) {
		store := &outerOnlyAdoptingStoreIssue9385{
			adoptOuterAT: "outer-disk-at",
			adoptOuterRT: "outer-disk-rt",
		}
		m := NewManager(store, nil, nil)
		reg, errReg := m.Register(WithSkipPersist(ctx), &Auth{
			ID:              "partial-adopt.json",
			FileName:        "partial-adopt.json",
			Provider:        "codex",
			Status:          StatusActive,
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "outer-at-1",
				"refresh_token": "outer-rt-1",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
				"use_siwc":      true,
				"siwc": map[string]any{
					"access_token":  "siwc-at-1",
					"refresh_token": "siwc-rt-1",
				},
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		base := reg.Clone()
		refreshed := base.Clone()
		refreshed.Metadata["access_token"] = "outer-at-2"
		refreshed.Metadata["refresh_token"] = "outer-rt-2"
		refreshed.Metadata["last_refresh"] = latestRefresh.Add(time.Minute).Format(time.RFC3339)
		patch := codex.NewCredentialRefreshPatch(base.Metadata, refreshed.Metadata, true, false)
		patch.SetPartitionErrors(nil, &Error{HTTPStatus: http.StatusBadRequest, Code: "invalid_grant", Message: "refresh_token_reused"})
		refreshed.CodexRefreshPatch = patch

		updated, errUpd := m.UpdateRefreshedAuth(ctx, base, refreshed)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth() error = %v", errUpd)
		}
		if gotOuterAT, _ := updated.Metadata["access_token"].(string); gotOuterAT != "outer-disk-at" {
			t.Fatalf("outer access_token = %q, want outer-disk-at", gotOuterAT)
		}
		if updated.RejectedSIWCRefreshToken != "siwc-rt-1" {
			t.Fatalf("RejectedSIWCRefreshToken = %q, want siwc-rt-1 preserved across outer disk adoption", updated.RejectedSIWCRefreshToken)
		}
		if !updated.RequiresSignIn {
			t.Fatal("RequiresSignIn = false, want true preserved for unchanged failed SIWC partition")
		}
	})

	t.Run("multihop_unregistered_clone_lineage_survives_intermediate_gc_and_distinguishes_siblings", func(t *testing.T) {
		root := &Auth{
			ID:              "multihop.json",
			Provider:        "codex",
			LastRefreshedAt: latestRefresh,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "tok-1",
				"refresh_token": "rt-1",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		}
		current := root.Clone()
		sibling := root.Clone()

		// Build a 2-hop descendant from current and GC the intermediate clone.
		makeGrandchild := func(parent *Auth) *Auth {
			mid := parent.Clone()
			return mid.Clone()
		}
		updated := makeGrandchild(current)
		runtime.GC()
		runtime.GC()

		if !isUnregisteredCloneOf(updated, current) {
			t.Fatal("expected grandchild clone to remain linked to current after intermediate GC")
		}
		if isUnregisteredCloneOf(sibling, current) || isUnregisteredCloneOf(updated, sibling) {
			t.Fatal("expected sibling clones not to be treated as ancestor/descendant")
		}

		// Replace credentials on grandchild without changing LastRefreshedAt; MergeRefreshedAuth(nil, current, updated)
		// must recognize the inherited timestamp and clear it instead of treating it as a new refresh.
		updated.Metadata["access_token"] = "tok-2"
		updated.Metadata["refresh_token"] = "rt-2"
		delete(updated.Metadata, "last_refresh")
		merged := MergeRefreshedAuth(nil, current, updated)
		if !merged.LastRefreshedAt.IsZero() {
			t.Fatalf("merged.LastRefreshedAt = %v, want zero for multi-hop unregistered clone replacing tokens without last_refresh", merged.LastRefreshedAt)
		}

		// Same-second real refresh with base == nil on clone preserves RFC3339 last_refresh in metadata.
		sameSecCur := &Auth{
			ID:              "same-sec-nobase.json",
			Provider:        "codex",
			LastRefreshedAt: latestRefresh.Add(100 * time.Millisecond),
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "tok-1",
				"refresh_token": "rt-1",
				"last_refresh":  latestRefresh.Format(time.RFC3339),
			},
		}
		sameSecUpd := sameSecCur.Clone()
		sameSecUpd.LastRefreshedAt = latestRefresh.Add(900 * time.Millisecond)
		sameSecUpd.Metadata["access_token"] = "tok-2"
		sameSecUpd.Metadata["refresh_token"] = "rt-2"
		sameSecUpd.Metadata["last_refresh"] = latestRefresh.Format(time.RFC3339)
		mergedSameSec := MergeRefreshedAuth(nil, sameSecCur, sameSecUpd)
		if gotMetaLR, _ := mergedSameSec.Metadata["last_refresh"].(string); gotMetaLR != latestRefresh.Format(time.RFC3339) {
			t.Fatalf("same-second base==nil refresh dropped metadata last_refresh: got %q, want %q", gotMetaLR, latestRefresh.Format(time.RFC3339))
		}
		if !mergedSameSec.LastRefreshedAt.Equal(latestRefresh.Add(900 * time.Millisecond)) {
			t.Fatalf("same-second base==nil LastRefreshedAt = %v, want %v", mergedSameSec.LastRefreshedAt, latestRefresh.Add(900*time.Millisecond))
		}
	})

	t.Run("disk_rotated_outer_refresh_failure_is_preserved_when_siwc_succeeds", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		reg, errReg := m.Register(WithSkipPersist(ctx), &Auth{
			ID:       "disk-rot-outer-fail.json",
			FileName: "disk-rot-outer-fail.json",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "at-A",
				"refresh_token": "rt-A",
				"use_siwc":      true,
				"siwc": map[string]any{
					"access_token":  "siwc-at-1",
					"refresh_token": "siwc-rt-1",
				},
			},
		})
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		base := reg.Clone()
		// Disk rotated outer to refresh-token-only rt-B, rt-B refresh failed invalid_grant, SIWC refreshed to siwc-rt-2.
		diskBaseline := map[string]any{
			"type":          "codex",
			"refresh_token": "rt-B",
			"use_siwc":      true,
			"siwc": map[string]any{
				"access_token":  "siwc-at-1",
				"refresh_token": "siwc-rt-1",
			},
		}
		refreshed := base.Clone()
		delete(refreshed.Metadata, "access_token")
		refreshed.Metadata["refresh_token"] = "rt-B"
		refreshed.Metadata["siwc"] = map[string]any{
			"access_token":  "siwc-at-2",
			"refresh_token": "siwc-rt-2",
		}
		patch := codex.NewCredentialRefreshPatchWithDiskBaseline(base.Metadata, diskBaseline, refreshed.Metadata, true, true)
		patch.SetUpstreamRefreshed(true)
		patch.SetPartitionErrors(&Error{HTTPStatus: http.StatusBadRequest, Code: "invalid_grant", Message: "refresh_token_reused"}, nil)
		refreshed.CodexRefreshPatch = patch

		updated, errUpd := m.UpdateRefreshedAuth(WithSkipPersist(ctx), base, refreshed)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth() error = %v", errUpd)
		}
		if updated.RejectedRefreshToken != "rt-B" {
			t.Fatalf("RejectedRefreshToken = %q, want rt-B preserved", updated.RejectedRefreshToken)
		}
		if !updated.RequiresSignIn {
			t.Fatal("RequiresSignIn = false, want true for failed disk-rotated outer rt-B")
		}
		if updated.RenewalVerified {
			t.Fatal("RenewalVerified = true, want false when disk-rotated outer refresh failed")
		}
	})
}

type outerOnlyAdoptingStoreIssue9385 struct {
	adoptOuterAT string
	adoptOuterRT string
}

func (s *outerOnlyAdoptingStoreIssue9385) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *outerOnlyAdoptingStoreIssue9385) Delete(context.Context, string) error  { return nil }
func (s *outerOnlyAdoptingStoreIssue9385) Save(_ context.Context, auth *Auth) (string, error) {
	if auth != nil && auth.Metadata != nil {
		auth.Metadata["access_token"] = s.adoptOuterAT
		auth.Metadata["refresh_token"] = s.adoptOuterRT
		delete(auth.Metadata, "last_refresh")
	}
	return auth.ID, nil
}

type adoptingStoreIssue9385 struct {
	adoptAT string
	adoptRT string
}

func (s *adoptingStoreIssue9385) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *adoptingStoreIssue9385) Delete(context.Context, string) error  { return nil }
func (s *adoptingStoreIssue9385) Save(_ context.Context, auth *Auth) (string, error) {
	if auth != nil && auth.Metadata != nil {
		auth.Metadata["access_token"] = s.adoptAT
		auth.Metadata["refresh_token"] = s.adoptRT
		delete(auth.Metadata, "last_refresh")
	}
	return auth.ID, nil
}

type reentrantCooldownStoreIssue9385 struct {
	onSave func()
}

func (s *reentrantCooldownStoreIssue9385) Load(context.Context) ([]CooldownStateRecord, error) {
	return nil, nil
}

func (s *reentrantCooldownStoreIssue9385) Save(_ context.Context, _ []CooldownStateRecord) error {
	if s.onSave != nil {
		fn := s.onSave
		s.onSave = nil
		fn()
	}
	return nil
}

func TestMergeAdoptedGrantPriorRetainsActiveRejectionOverPriorRejectedToken_Issue9385(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	existing := &Auth{
		ID:                   "codex-double-reject.json",
		Provider:             "codex",
		RejectedRefreshToken: "rt-A",
		RequiresSignIn:       true,
		RefreshError:         &Error{Message: "invalid_grant for rt-A"},
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "at-A",
			"refresh_token": "rt-A",
			"siwc": map[string]any{
				"access_token":  "siwc-at-1",
				"refresh_token": "siwc-rt-1",
			},
		},
	}
	// Disk previously rotated outer to rt-B, which ALSO failed refresh with invalid_grant.
	adoptedFailedB := existing.Clone()
	adoptedFailedB.Metadata["access_token"] = "at-B"
	adoptedFailedB.Metadata["refresh_token"] = "rt-B"
	adoptedFailedB.RejectedRefreshToken = "rt-B"
	adoptedFailedB.RequiresSignIn = true
	adoptedFailedB.RefreshError = &Error{Message: "invalid_grant for rt-B"}

	// During Save, SIWC rotated on disk to siwc-rt-2 while outer stayed at rt-B.
	postSave := adoptedFailedB.Clone()
	postSave.Metadata["siwc"] = map[string]any{
		"access_token":  "siwc-at-2",
		"refresh_token": "siwc-rt-2",
	}

	prior := mergeAdoptedGrantPrior(existing, adoptedFailedB)
	m := NewManager(nil, nil, nil)
	m.reconcileAdoptedAuthGrantStateLocked(prior, postSave, now)

	if postSave.RejectedRefreshToken != "rt-B" {
		t.Fatalf("RejectedRefreshToken = %q, want rt-B retained across SIWC disk adoption", postSave.RejectedRefreshToken)
	}
	if !postSave.RequiresSignIn {
		t.Fatal("RequiresSignIn = false, want true retained for still-rejected outer rt-B")
	}
	if postSave.RefreshError == nil || postSave.RefreshError.Message != "invalid_grant for rt-B" {
		t.Fatalf("RefreshError = %v, want invalid_grant for rt-B", postSave.RefreshError)
	}
}

type authKindConflictStoreIssue9385 struct {
	failNext   bool
	savedNotes []string
}

func (s *authKindConflictStoreIssue9385) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *authKindConflictStoreIssue9385) Delete(context.Context, string) error  { return nil }
func (s *authKindConflictStoreIssue9385) Save(_ context.Context, auth *Auth) (string, error) {
	if s.failNext {
		s.failNext = false
		return "", ErrCodexAuthKindConflict
	}
	if auth != nil && auth.Metadata != nil {
		if note, ok := auth.Metadata["note"].(string); ok {
			s.savedNotes = append(s.savedNotes, note)
		}
	}
	return auth.ID, nil
}

func TestRegisterAbortsAndRollsBackEpochOnCodexAuthKindConflict_Issue9385(t *testing.T) {
	ctx := context.Background()
	store := &authKindConflictStoreIssue9385{}
	mgr := NewManager(store, nil, nil)

	original := &Auth{
		ID:       "codex-reg-conflict.json",
		FileName: "codex-reg-conflict.json",
		Provider: "codex",
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "oauth-live",
			"refresh_token": "oauth-rt",
		},
	}
	regOrig, errOrig := mgr.Register(ctx, original)
	if errOrig != nil {
		t.Fatalf("Register(original) error = %v", errOrig)
	}
	origEpoch := regOrig.RegistrationEpoch

	// Next Register encounters ErrCodexAuthKindConflict: must fail, preserve original auth,
	// and restore registration & persist epoch state so original auth can still be updated & saved.
	store.failNext = true
	conflicting := &Auth{
		ID:       "codex-reg-conflict.json",
		FileName: "codex-reg-conflict.json",
		Provider: "codex",
		Metadata: map[string]any{
			"type":      "codex",
			"auth_kind": "apikey",
			"api_key":   "sk-stale",
		},
	}
	if _, errConflict := mgr.Register(ctx, conflicting); !errors.Is(errConflict, ErrCodexAuthKindConflict) {
		t.Fatalf("Register(conflicting) err = %v, want ErrCodexAuthKindConflict", errConflict)
	}

	cur, ok := mgr.GetByID("codex-reg-conflict.json")
	if !ok {
		t.Fatal("original auth missing after aborted conflicting Register")
	}
	if cur.RegistrationEpoch != origEpoch {
		t.Fatalf("RegistrationEpoch = %d, want %d preserved", cur.RegistrationEpoch, origEpoch)
	}
	if gotAT, _ := cur.Metadata["access_token"].(string); gotAT != "oauth-live" {
		t.Fatalf("original Metadata[access_token] = %q, want oauth-live", gotAT)
	}

	// Subsequent Update on the original auth must succeed AND actually reach store.Save.
	cur.Metadata["note"] = "saved-after-rollback"
	if _, errUpd := mgr.Update(ctx, cur); errUpd != nil {
		t.Fatalf("Update(original after rollback) error = %v", errUpd)
	}
	if len(store.savedNotes) != 1 || store.savedNotes[0] != "saved-after-rollback" {
		t.Fatalf("store.savedNotes = %v, want [saved-after-rollback] (persist lock epoch must be rolled back)", store.savedNotes)
	}
}

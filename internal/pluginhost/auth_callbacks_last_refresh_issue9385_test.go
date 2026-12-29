package pluginhost

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestHostAuthEntryAndPreserveStateLastRefresh_Issue9385(t *testing.T) {
	oldRefresh := time.Date(2026, time.December, 27, 10, 0, 0, 0, time.UTC)
	newRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)

	h := &Host{}

	t.Run("buildHostAuthFileEntry_falls_back_to_newer_metadata_last_refresh", func(t *testing.T) {
		authZero := &coreauth.Auth{
			ID:       "codex-zero.json",
			FileName: "codex-zero.json",
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"runtime_only": "true",
			},
			Metadata: map[string]any{
				"type":         "codex",
				"last_refresh": newRefresh.Format(time.RFC3339),
			},
		}
		entryZero := h.buildHostAuthFileEntry(authZero)
		if entryZero == nil || !entryZero.LastRefresh.Equal(newRefresh) {
			t.Fatalf("entryZero.LastRefresh = %v, want %v", entryZero, newRefresh)
		}

		authStale := &coreauth.Auth{
			ID:              "codex-stale.json",
			FileName:        "codex-stale.json",
			Provider:        "codex",
			Status:          coreauth.StatusActive,
			LastRefreshedAt: oldRefresh,
			Attributes: map[string]string{
				"runtime_only": "true",
			},
			Metadata: map[string]any{
				"type":         "codex",
				"last_refresh": newRefresh.Format(time.RFC3339),
			},
		}
		entryStale := h.buildHostAuthFileEntry(authStale)
		if entryStale == nil || !entryStale.LastRefresh.Equal(newRefresh) {
			t.Fatalf("entryStale.LastRefresh = %v, want %v", entryStale, newRefresh)
		}
	})

	t.Run("preserveExistingAuthState_does_not_clobber_reauthed_last_refresh", func(t *testing.T) {
		existing := &coreauth.Auth{
			ID:              "codex-plugin.json",
			Provider:        "codex",
			LastRefreshedAt: oldRefresh,
			Metadata: map[string]any{
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
			},
		}

		reauthed := &coreauth.Auth{
			ID:              "codex-plugin.json",
			Provider:        "codex",
			LastRefreshedAt: newRefresh,
			Metadata: map[string]any{
				"access_token":  "new-access",
				"refresh_token": "new-refresh",
				"last_refresh":  newRefresh.Format(time.RFC3339),
			},
		}
		preserveExistingAuthState(reauthed, existing)
		if !reauthed.LastRefreshedAt.Equal(newRefresh) {
			t.Fatalf("reauthed.LastRefreshedAt = %v, want %v", reauthed.LastRefreshedAt, newRefresh)
		}

		metaOnly := &coreauth.Auth{
			ID:       "codex-plugin.json",
			Provider: "codex",
			Metadata: map[string]any{
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
				"note":          "edited",
			},
		}
		preserveExistingAuthState(metaOnly, existing)
		if !metaOnly.LastRefreshedAt.Equal(oldRefresh) {
			t.Fatalf("metaOnly.LastRefreshedAt = %v, want preserved %v", metaOnly.LastRefreshedAt, oldRefresh)
		}
	})

	t.Run("host_auth_save_note_only_edit_preserves_oauth_last_refresh_and_next_refresh", func(t *testing.T) {
		authDir := t.TempDir()
		fileName := "codex-note-edit.json"
		filePath := filepath.Join(authDir, fileName)
		runtimeRefresh := time.Date(2026, time.December, 28, 3, 0, 0, 0, time.UTC)
		nextRefresh := time.Date(2026, time.December, 28, 6, 0, 0, 0, time.UTC)

		manager := coreauth.NewManager(nil, nil, nil)
		if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
			ID:               fileName,
			FileName:         fileName,
			Provider:         "codex",
			Status:           coreauth.StatusActive,
			LastRefreshedAt:  runtimeRefresh,
			NextRefreshAfter: nextRefresh,
			Attributes: map[string]string{
				coreauth.AttributePath:          filePath,
				coreauth.AttributeSource:        filePath,
				coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
				coreauth.AttributeAuthKind:      coreauth.AuthKindOAuth,
			},
			Metadata: map[string]any{
				"type":          "codex",
				"email":         "note@example.com",
				"access_token":  "same-access",
				"refresh_token": "same-refresh",
				"last_refresh":  oldRefresh.Format(time.RFC3339),
			},
		}); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		host := New()
		host.runtimeConfig = &config.Config{AuthDir: authDir}
		host.SetAuthManager(manager)

		req, errMarshal := json.Marshal(pluginapi.HostAuthSaveRequest{
			Name: fileName,
			JSON: json.RawMessage(`{"type":"codex","email":"note@example.com","access_token":"same-access","refresh_token":"same-refresh","last_refresh":"` + oldRefresh.Format(time.RFC3339) + `","note":"updated-note"}`),
		})
		if errMarshal != nil {
			t.Fatalf("marshal request: %v", errMarshal)
		}
		if _, errCall := host.callFromPlugin(context.Background(), pluginabi.MethodHostAuthSave, req); errCall != nil {
			t.Fatalf("host.auth.save error = %v", errCall)
		}

		got, ok := manager.GetByID(fileName)
		if !ok || got == nil {
			t.Fatalf("expected auth %q in manager after save", fileName)
		}
		if !got.LastRefreshedAt.Equal(runtimeRefresh) {
			t.Fatalf("got.LastRefreshedAt = %v, want preserved %v", got.LastRefreshedAt, runtimeRefresh)
		}
		if !got.NextRefreshAfter.Equal(nextRefresh) {
			t.Fatalf("got.NextRefreshAfter = %v, want preserved %v", got.NextRefreshAfter, nextRefresh)
		}
	})
}

package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func listAuthFilesForRoute(t *testing.T, h *Handler, route string, v8 bool) []map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, route, nil)
	if v8 {
		c.Set(ConfigV8ContextKey, true)
	}
	h.ListAuthFiles(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200; body = %s", route, rec.Code, rec.Body.String())
	}
	var payload struct {
		Files []map[string]any `json:"files"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal GET %s response: %v", route, errUnmarshal)
	}
	return payload.Files
}

func assertLastRefreshOnBothRoutes(t *testing.T, h *Handler, want time.Time) {
	t.Helper()
	for _, tc := range []struct {
		route string
		v8    bool
	}{
		{route: "/v8/management/credentials", v8: true},
		{route: "/v0/management/auth-files", v8: false},
	} {
		files := listAuthFilesForRoute(t, h, tc.route, tc.v8)
		if len(files) != 1 {
			t.Fatalf("GET %s len(files) = %d, want 1", tc.route, len(files))
		}
		raw, ok := files[0]["last_refresh"].(string)
		if !ok || raw == "" {
			t.Fatalf("GET %s missing last_refresh in entry: %#v", tc.route, files[0])
		}
		got, errParse := time.Parse(time.RFC3339, raw)
		if errParse != nil {
			t.Fatalf("GET %s invalid last_refresh %q: %v", tc.route, raw, errParse)
		}
		if !got.Equal(want) {
			t.Fatalf("GET %s last_refresh = %v, want %v", tc.route, got, want)
		}
	}
}

func TestManagementAuthFilesLastRefreshAcrossReauthMetadataEditAndRestart_Issue9385(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")

	oldRefresh := time.Date(2026, time.December, 27, 10, 0, 0, 0, time.UTC)
	newRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)
	runtimeRefresh := time.Date(2026, time.December, 28, 1, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name               string
		existingLastRef    time.Time
		existingMetaLastRf string
	}{
		{name: "reauth_when_existing_last_refresh_zero", existingLastRef: time.Time{}, existingMetaLastRf: ""},
		{name: "reauth_when_existing_last_refresh_older", existingLastRef: oldRefresh, existingMetaLastRf: oldRefresh.Format(time.RFC3339)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authDir := t.TempDir()
			fileName := "codex-user@example.com-plus.json"
			filePath := filepath.Join(authDir, fileName)

			initialMeta := map[string]any{
				"type":          "codex",
				"email":         "user@example.com",
				"access_token":  "old-access",
				"refresh_token": "old-refresh",
			}
			if tc.existingMetaLastRf != "" {
				initialMeta["last_refresh"] = tc.existingMetaLastRf
			}
			initialBytes, errMarshal := json.Marshal(initialMeta)
			if errMarshal != nil {
				t.Fatalf("Marshal(initial) error = %v", errMarshal)
			}
			if errWrite := os.WriteFile(filePath, initialBytes, 0o600); errWrite != nil {
				t.Fatalf("WriteFile(initial) error = %v", errWrite)
			}

			manager := coreauth.NewManager(nil, nil, nil)
			_, errRegister := manager.Register(context.Background(), &coreauth.Auth{
				ID:              fileName,
				FileName:        fileName,
				Provider:        "codex",
				Status:          coreauth.StatusError,
				Unavailable:     true,
				StatusMessage:   "token_revoked",
				LastError:       &coreauth.Error{Code: "token_revoked", Message: "token revoked", HTTPStatus: http.StatusUnauthorized},
				LastRefreshedAt: tc.existingLastRef,
				Attributes: map[string]string{
					coreauth.AttributePath:          filePath,
					coreauth.AttributeSource:        filePath,
					coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
				},
				Metadata: initialMeta,
			})
			if errRegister != nil {
				t.Fatalf("Register() error = %v", errRegister)
			}

			cfg := &config.Config{AuthDir: authDir}
			h := NewHandler(cfg, "", manager)
			h.SetPostAuthPersistHook(func(ctx context.Context, persisted *coreauth.Auth) error {
				_, errUpd := manager.Update(coreauth.WithSkipPersist(ctx), persisted)
				return errUpd
			})

			reauthStorage := &codex.CodexTokenStorage{
				AccessToken:  "new-access",
				RefreshToken: "new-refresh",
				Email:        "user@example.com",
				LastRefresh:  newRefresh.Format(time.RFC3339),
				Expire:       newRefresh.Add(24 * time.Hour).Format(time.RFC3339),
			}
			reauthRecord := &coreauth.Auth{
				ID:       fileName,
				FileName: fileName,
				Provider: "codex",
				Storage:  reauthStorage,
				Metadata: map[string]any{"email": "user@example.com"},
			}
			if _, errSave := h.saveTokenRecord(context.Background(), reauthRecord); errSave != nil {
				t.Fatalf("saveTokenRecord() error = %v", errSave)
			}

			assertLastRefreshOnBothRoutes(t, h, newRefresh)

			// Simulate restart: reload via FileTokenStore into a fresh Manager and query again.
			store := sdkAuth.NewFileTokenStore()
			store.SetBaseDir(authDir)
			loaded, errList := store.List(context.Background())
			if errList != nil {
				t.Fatalf("FileTokenStore.List() error = %v", errList)
			}
			if len(loaded) != 1 {
				t.Fatalf("len(FileTokenStore.List()) = %d, want 1", len(loaded))
			}
			restartedManager := coreauth.NewManager(nil, nil, nil)
			if _, errReg := restartedManager.Register(context.Background(), loaded[0]); errReg != nil {
				t.Fatalf("restartedManager.Register() error = %v", errReg)
			}
			restartedHandler := NewHandler(cfg, "", restartedManager)
			assertLastRefreshOnBothRoutes(t, restartedHandler, newRefresh)
		})
	}

	t.Run("metadata_only_update_keeps_prior_last_refresh", func(t *testing.T) {
		authDir := t.TempDir()
		fileName := "codex-meta.json"
		filePath := filepath.Join(authDir, fileName)
		initialBytes := []byte(`{"type":"codex","email":"meta@example.com","access_token":"same-access","refresh_token":"same-refresh","last_refresh":"` + oldRefresh.Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, initialBytes, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(initial) error = %v", errWrite)
		}

		cfg := &config.Config{AuthDir: authDir}
		initialAuths, errInitSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
			Config:      cfg,
			AuthDir:     authDir,
			Now:         time.Now(),
			IDGenerator: synthesizer.NewStableIDGenerator(),
		}, filePath, initialBytes)
		if errInitSynth != nil || len(initialAuths) != 1 {
			t.Fatalf("initial SynthesizeAuthFile() = (%v, %v), want 1 auth", initialAuths, errInitSynth)
		}
		initialAuths[0].LastRefreshedAt = runtimeRefresh
		manager := coreauth.NewManager(nil, nil, nil)
		if _, errRegister := manager.Register(context.Background(), initialAuths[0]); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		editedBytes := []byte(`{"type":"codex","email":"meta@example.com","access_token":"same-access","refresh_token":"same-refresh","last_refresh":"` + oldRefresh.Format(time.RFC3339) + `","note":"operator note","priority":3}`)
		if errWrite := os.WriteFile(filePath, editedBytes, 0o600); errWrite != nil {
			t.Fatalf("WriteFile(edited) error = %v", errWrite)
		}
		synthAuths, errSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
			Config:      cfg,
			AuthDir:     authDir,
			Now:         time.Now(),
			IDGenerator: synthesizer.NewStableIDGenerator(),
		}, filePath, editedBytes)
		if errSynth != nil || len(synthAuths) != 1 {
			t.Fatalf("SynthesizeAuthFile() = (%v, %v), want 1 auth", synthAuths, errSynth)
		}
		if _, errUpd := manager.Update(coreauth.WithSkipPersist(context.Background()), synthAuths[0]); errUpd != nil {
			t.Fatalf("Update() error = %v", errUpd)
		}

		h := NewHandler(cfg, "", manager)
		assertLastRefreshOnBothRoutes(t, h, runtimeRefresh)
	})

	t.Run("read_surface_fallback_prefers_newer_metadata_last_refresh", func(t *testing.T) {
		authDir := t.TempDir()
		fileName := "codex-fallback.json"
		filePath := filepath.Join(authDir, fileName)
		raw := []byte(`{"type":"codex","email":"fb@example.com","access_token":"tok","last_refresh":"` + newRefresh.Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, raw, 0o600); errWrite != nil {
			t.Fatalf("WriteFile() error = %v", errWrite)
		}

		manager := coreauth.NewManager(nil, nil, nil)
		_, errRegister := manager.Register(context.Background(), &coreauth.Auth{
			ID:              fileName,
			FileName:        fileName,
			Provider:        "codex",
			Status:          coreauth.StatusActive,
			LastRefreshedAt: oldRefresh,
			Attributes: map[string]string{
				coreauth.AttributePath:          filePath,
				coreauth.AttributeSource:        filePath,
				coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
			},
			Metadata: map[string]any{
				"type":         "codex",
				"email":        "fb@example.com",
				"access_token": "tok",
				"last_refresh": newRefresh.Format(time.RFC3339),
			},
		})
		if errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}

		cfg := &config.Config{AuthDir: authDir}
		h := NewHandler(cfg, "", manager)
		assertLastRefreshOnBothRoutes(t, h, newRefresh)

		// Also verify disk fallback when authManager is nil.
		diskHandler := NewHandlerWithoutConfigFilePath(cfg, nil)
		assertLastRefreshOnBothRoutes(t, diskHandler, newRefresh)
	})

	t.Run("out_of_range_and_zero_timestamps_do_not_break_listing_serialization", func(t *testing.T) {
		authDir := t.TempDir()
		fileName := "codex-microsec.json"
		filePath := filepath.Join(authDir, fileName)
		raw := []byte(`{"type":"codex","email":"micro@example.com","access_token":"tok","last_refresh":1700000000000000,"lastRefresh":"` + newRefresh.Format(time.RFC3339) + `"}`)
		if errWrite := os.WriteFile(filePath, raw, 0o600); errWrite != nil {
			t.Fatalf("WriteFile() error = %v", errWrite)
		}

		cfg := &config.Config{AuthDir: authDir}
		auths, errSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
			Config:      cfg,
			AuthDir:     authDir,
			Now:         time.Now(),
			IDGenerator: synthesizer.NewStableIDGenerator(),
		}, filePath, raw)
		if errSynth != nil || len(auths) != 1 {
			t.Fatalf("SynthesizeAuthFile() = (%v, %v), want 1 auth", auths, errSynth)
		}
		manager := coreauth.NewManager(nil, nil, nil)
		if _, errReg := manager.Register(context.Background(), auths[0]); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		h := NewHandler(cfg, "", manager)
		assertLastRefreshOnBothRoutes(t, h, newRefresh)

		diskHandler := NewHandlerWithoutConfigFilePath(cfg, nil)
		assertLastRefreshOnBothRoutes(t, diskHandler, newRefresh)
	})

	t.Run("codex_field_patch_distinguishes_bare_disk_rotation_explicit_outer_edit_and_noop_auth_kind", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		ctx := context.Background()

		// 1) Bare access-token-only disk rotation without last_refresh must not be overwritten by a note PATCH.
		authDir1 := t.TempDir()
		fileName1 := "codex-bare-rot.json"
		filePath1 := filepath.Join(authDir1, fileName1)
		if errWrite := os.WriteFile(filePath1, []byte(`{"type":"codex","access_token":"mem-old"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(1) error = %v", errWrite)
		}
		store1 := sdkAuth.NewFileTokenStore()
		store1.SetBaseDir(authDir1)
		mgr1 := coreauth.NewManager(store1, nil, nil)
		loaded1, errList1 := store1.List(ctx)
		if errList1 != nil || len(loaded1) != 1 {
			t.Fatalf("List(1) = (%v, %v), want 1", loaded1, errList1)
		}
		if _, errReg := mgr1.Register(coreauth.WithSkipPersist(ctx), loaded1[0]); errReg != nil {
			t.Fatalf("Register(1) error = %v", errReg)
		}
		// External rotation to bare access_token (no refresh_token, no last_refresh).
		if errWrite := os.WriteFile(filePath1, []byte(`{"type":"codex","access_token":"disk-new"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(1 rotated) error = %v", errWrite)
		}
		h1 := NewHandler(&config.Config{AuthDir: authDir1}, "", mgr1)
		rec1 := httptest.NewRecorder()
		c1, _ := gin.CreateTestContext(rec1)
		c1.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-bare-rot.json","note":"op-note"}`))
		c1.Request.Header.Set("Content-Type", "application/json")
		h1.PatchAuthFileFields(c1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("note PATCH status = %d, body = %s", rec1.Code, rec1.Body.String())
		}
		raw1, errRead1 := os.ReadFile(filePath1)
		if errRead1 != nil {
			t.Fatalf("ReadFile(1) error = %v", errRead1)
		}
		var disk1 map[string]any
		if errUnmarshal := json.Unmarshal(raw1, &disk1); errUnmarshal != nil {
			t.Fatalf("Unmarshal(1) error = %v", errUnmarshal)
		}
		if gotAT, _ := disk1["access_token"].(string); gotAT != "disk-new" {
			t.Fatalf("note PATCH overwrote bare disk access_token: got %q, want disk-new", gotAT)
		}

		// 2) Explicit PATCH simultaneously updating access_token and adding refresh_token persists both.
		authDir2 := t.TempDir()
		fileName2 := "codex-explicit-edit.json"
		filePath2 := filepath.Join(authDir2, fileName2)
		if errWrite := os.WriteFile(filePath2, []byte(`{"type":"codex","access_token":"tok-old"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(2) error = %v", errWrite)
		}
		store2 := sdkAuth.NewFileTokenStore()
		store2.SetBaseDir(authDir2)
		mgr2 := coreauth.NewManager(store2, nil, nil)
		loaded2, errList2 := store2.List(ctx)
		if errList2 != nil || len(loaded2) != 1 {
			t.Fatalf("List(2) = (%v, %v), want 1", loaded2, errList2)
		}
		if _, errReg := mgr2.Register(coreauth.WithSkipPersist(ctx), loaded2[0]); errReg != nil {
			t.Fatalf("Register(2) error = %v", errReg)
		}
		h2 := NewHandler(&config.Config{AuthDir: authDir2}, "", mgr2)
		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		c2.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-explicit-edit.json","access_token":"tok-new","refresh_token":"rt-new"}`))
		c2.Request.Header.Set("Content-Type", "application/json")
		h2.PatchAuthFileFields(c2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("explicit token PATCH status = %d, body = %s", rec2.Code, rec2.Body.String())
		}
		raw2, errRead2 := os.ReadFile(filePath2)
		if errRead2 != nil {
			t.Fatalf("ReadFile(2) error = %v", errRead2)
		}
		var disk2 map[string]any
		if errUnmarshal := json.Unmarshal(raw2, &disk2); errUnmarshal != nil {
			t.Fatalf("Unmarshal(2) error = %v", errUnmarshal)
		}
		if gotAT, _ := disk2["access_token"].(string); gotAT != "tok-new" {
			t.Fatalf("explicit PATCH access_token = %q, want tok-new", gotAT)
		}
		if gotRT, _ := disk2["refresh_token"].(string); gotRT != "rt-new" {
			t.Fatalf("explicit PATCH refresh_token = %q, want rt-new", gotRT)
		}

		// 3) No-op use_siwc:false on stale api_key snapshot must NOT bypass auth_kind protection over newly logged-in OAuth disk.
		authDir3 := t.TempDir()
		fileName3 := "codex-noop-siwc.json"
		filePath3 := filepath.Join(authDir3, fileName3)
		if errWrite := os.WriteFile(filePath3, []byte(`{"type":"codex","auth_kind":"apikey","api_key":"sk-old","use_siwc":false}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(3) error = %v", errWrite)
		}
		store3 := sdkAuth.NewFileTokenStore()
		store3.SetBaseDir(authDir3)
		mgr3 := coreauth.NewManager(store3, nil, nil)
		loaded3, errList3 := store3.List(ctx)
		if errList3 != nil || len(loaded3) != 1 {
			t.Fatalf("List(3) = (%v, %v), want 1", loaded3, errList3)
		}
		if _, errReg := mgr3.Register(coreauth.WithSkipPersist(ctx), loaded3[0]); errReg != nil {
			t.Fatalf("Register(3) error = %v", errReg)
		}
		// Disk replaced by OAuth re-login before stale no-op PATCH arrives.
		if errWrite := os.WriteFile(filePath3, []byte(`{"type":"codex","access_token":"oauth-fresh","refresh_token":"oauth-rt"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(3 oauth) error = %v", errWrite)
		}
		h3 := NewHandler(&config.Config{AuthDir: authDir3}, "", mgr3)
		rec3 := httptest.NewRecorder()
		c3, _ := gin.CreateTestContext(rec3)
		c3.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-noop-siwc.json","use_siwc":false}`))
		c3.Request.Header.Set("Content-Type", "application/json")
		h3.PatchAuthFileFields(c3)
		raw3, errRead3 := os.ReadFile(filePath3)
		if errRead3 != nil {
			t.Fatalf("ReadFile(3) error = %v", errRead3)
		}
		var disk3 map[string]any
		if errUnmarshal := json.Unmarshal(raw3, &disk3); errUnmarshal != nil {
			t.Fatalf("Unmarshal(3) error = %v", errUnmarshal)
		}
		if gotAT, _ := disk3["access_token"].(string); gotAT != "oauth-fresh" {
			t.Fatalf("no-op use_siwc:false overwrote OAuth disk file: got %#v, want access_token=oauth-fresh", disk3)
		}
	})

	t.Run("rejects_auth_kind_transition_after_concurrent_oauth_relogin", func(t *testing.T) {
		ctx := context.Background()
		authDir4 := t.TempDir()
		filePath4 := filepath.Join(authDir4, "codex-relogin-race.json")
		if errWrite := os.WriteFile(filePath4, []byte(`{"type":"codex","access_token":"oauth-old","refresh_token":"rt-old"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(4) error = %v", errWrite)
		}
		store4 := sdkAuth.NewFileTokenStore()
		store4.SetBaseDir(authDir4)
		mgr4 := coreauth.NewManager(store4, nil, nil)
		loaded4, errList4 := store4.List(ctx)
		if errList4 != nil || len(loaded4) != 1 {
			t.Fatalf("List(4) = (%v, %v), want 1", loaded4, errList4)
		}
		if _, errReg := mgr4.Register(coreauth.WithSkipPersist(ctx), loaded4[0]); errReg != nil {
			t.Fatalf("Register(4) error = %v", errReg)
		}
		// Concurrent OAuth re-login replaced tokens on disk (same auth_kind=oauth, newer credentials).
		if errWrite := os.WriteFile(filePath4, []byte(`{"type":"codex","access_token":"oauth-relogin","refresh_token":"rt-relogin"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(4 relogin) error = %v", errWrite)
		}
		h4 := NewHandler(&config.Config{AuthDir: authDir4}, "", mgr4)
		rec4 := httptest.NewRecorder()
		c4, _ := gin.CreateTestContext(rec4)
		c4.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-relogin-race.json","auth_kind":"apikey","api_key":"sk-stale-switch"}`))
		c4.Request.Header.Set("Content-Type", "application/json")
		h4.PatchAuthFileFields(c4)
		if rec4.Code == http.StatusOK {
			t.Fatalf("expected auth_kind transition over concurrently re-logged-in OAuth file to fail, got 200: %s", rec4.Body.String())
		}
		raw4, errRead4 := os.ReadFile(filePath4)
		if errRead4 != nil {
			t.Fatalf("ReadFile(4) error = %v", errRead4)
		}
		var disk4 map[string]any
		if errUnmarshal := json.Unmarshal(raw4, &disk4); errUnmarshal != nil {
			t.Fatalf("Unmarshal(4) error = %v", errUnmarshal)
		}
		if gotAT, _ := disk4["access_token"].(string); gotAT != "oauth-relogin" {
			t.Fatalf("stale auth_kind transition overwrote re-logged-in OAuth file: %#v", disk4)
		}
	})

	t.Run("preserves_explicit_same_second_last_refresh_when_replacing_token", func(t *testing.T) {
		ctx := context.Background()
		authDir5 := t.TempDir()
		filePath5 := filepath.Join(authDir5, "codex-same-sec-patch.json")
		sameSec := "2026-12-28T10:00:00Z"
		if errWrite := os.WriteFile(filePath5, []byte(`{"type":"codex","access_token":"tok-old","refresh_token":"rt-old","last_refresh":"`+sameSec+`"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(5) error = %v", errWrite)
		}
		store5 := sdkAuth.NewFileTokenStore()
		store5.SetBaseDir(authDir5)
		mgr5 := coreauth.NewManager(store5, nil, nil)
		loaded5, errList5 := store5.List(ctx)
		if errList5 != nil || len(loaded5) != 1 {
			t.Fatalf("List(5) = (%v, %v), want 1", loaded5, errList5)
		}
		if _, errReg := mgr5.Register(coreauth.WithSkipPersist(ctx), loaded5[0]); errReg != nil {
			t.Fatalf("Register(5) error = %v", errReg)
		}
		h5 := NewHandler(&config.Config{AuthDir: authDir5}, "", mgr5)
		rec5 := httptest.NewRecorder()
		c5, _ := gin.CreateTestContext(rec5)
		c5.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-same-sec-patch.json","access_token":"tok-new","refresh_token":"rt-new","last_refresh":"`+sameSec+`"}`))
		c5.Request.Header.Set("Content-Type", "application/json")
		h5.PatchAuthFileFields(c5)
		if rec5.Code != http.StatusOK {
			t.Fatalf("PATCH same-second last_refresh status = %d body=%s, want 200", rec5.Code, rec5.Body.String())
		}
		gotAuth5, ok5 := mgr5.GetByID("codex-same-sec-patch.json")
		if !ok5 {
			t.Fatal("missing auth after PATCH(5)")
		}
		wantTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		if !gotAuth5.LastRefreshedAt.Equal(wantTS) {
			t.Fatalf("LastRefreshedAt = %v, want explicit same-second %v preserved", gotAuth5.LastRefreshedAt, wantTS)
		}
		if gotLR, _ := gotAuth5.Metadata["last_refresh"].(string); gotLR != sameSec {
			t.Fatalf("Metadata[last_refresh] = %q, want %q", gotLR, sameSec)
		}
	})

	t.Run("storage_backed_codex_auth_applies_token_patch_and_auth_kind_transition", func(t *testing.T) {
		ctx := context.Background()
		authDir6 := t.TempDir()
		filePath6 := filepath.Join(authDir6, "codex-storage-backed.json")
		if errWrite := os.WriteFile(filePath6, []byte(`{"type":"codex","access_token":"tok-old","refresh_token":"rt-old"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(6) error = %v", errWrite)
		}
		store6 := sdkAuth.NewFileTokenStore()
		store6.SetBaseDir(authDir6)
		mgr6 := coreauth.NewManager(store6, nil, nil)
		storageAuth := &coreauth.Auth{
			ID:       "codex-storage-backed.json",
			FileName: "codex-storage-backed.json",
			Provider: "codex",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				coreauth.AttributePath: filePath6,
			},
			Storage: &codex.CodexTokenStorage{
				AccessToken:  "tok-old",
				RefreshToken: "rt-old",
			},
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "tok-old",
				"refresh_token": "rt-old",
			},
		}
		if _, errReg := mgr6.Register(coreauth.WithSkipPersist(ctx), storageAuth); errReg != nil {
			t.Fatalf("Register(6) error = %v", errReg)
		}
		h6 := NewHandler(&config.Config{AuthDir: authDir6}, "", mgr6)

		// 1. Explicit outer token PATCH on Storage != nil auth must persist new tokens.
		rec6a := httptest.NewRecorder()
		c6a, _ := gin.CreateTestContext(rec6a)
		c6a.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-storage-backed.json","access_token":"tok-patched","refresh_token":"rt-patched"}`))
		c6a.Request.Header.Set("Content-Type", "application/json")
		h6.PatchAuthFileFields(c6a)
		if rec6a.Code != http.StatusOK {
			t.Fatalf("PATCH(6a token edit on Storage!=nil) status = %d body=%s, want 200", rec6a.Code, rec6a.Body.String())
		}
		raw6a, errRead6a := os.ReadFile(filePath6)
		if errRead6a != nil {
			t.Fatalf("ReadFile(6a) error = %v", errRead6a)
		}
		var disk6a map[string]any
		if errUnmarshal := json.Unmarshal(raw6a, &disk6a); errUnmarshal != nil {
			t.Fatalf("Unmarshal(6a) error = %v", errUnmarshal)
		}
		if gotAT, _ := disk6a["access_token"].(string); gotAT != "tok-patched" {
			t.Fatalf("disk access_token = %q, want tok-patched", gotAT)
		}

		// 2. Re-attach Storage and verify explicit auth_kind transition succeeds against matching baseline.
		if cur6, okCur := mgr6.GetByID("codex-storage-backed.json"); okCur {
			cur6.Storage = &codex.CodexTokenStorage{AccessToken: "tok-patched", RefreshToken: "rt-patched"}
			if _, errUpd := mgr6.Update(coreauth.WithSkipPersist(ctx), cur6); errUpd != nil {
				t.Fatalf("Update(re-attach storage) error = %v", errUpd)
			}
		}
		rec6b := httptest.NewRecorder()
		c6b, _ := gin.CreateTestContext(rec6b)
		c6b.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-storage-backed.json","auth_kind":"apikey","api_key":"sk-transitioned"}`))
		c6b.Request.Header.Set("Content-Type", "application/json")
		h6.PatchAuthFileFields(c6b)
		if rec6b.Code != http.StatusOK {
			t.Fatalf("PATCH(6b auth_kind transition on Storage!=nil) status = %d body=%s, want 200", rec6b.Code, rec6b.Body.String())
		}
		raw6b, errRead6b := os.ReadFile(filePath6)
		if errRead6b != nil {
			t.Fatalf("ReadFile(6b) error = %v", errRead6b)
		}
		var disk6b map[string]any
		if errUnmarshal := json.Unmarshal(raw6b, &disk6b); errUnmarshal != nil {
			t.Fatalf("Unmarshal(6b) error = %v", errUnmarshal)
		}
		if gotKey, _ := disk6b["api_key"].(string); gotKey != "sk-transitioned" {
			t.Fatalf("disk api_key = %q, want sk-transitioned (%#v)", gotKey, disk6b)
		}
	})

	t.Run("email_only_patch_preserves_newer_disk_last_refresh", func(t *testing.T) {
		ctx := context.Background()
		authDir7 := t.TempDir()
		filePath7 := filepath.Join(authDir7, "codex-email-patch.json")
		oldLR := "2026-12-27T08:00:00Z"
		newerLR := "2026-12-28T11:30:00Z"
		if errWrite := os.WriteFile(filePath7, []byte(`{"type":"codex","email":"old@example.com","access_token":"tok-1","refresh_token":"rt-1","last_refresh":"`+oldLR+`"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(7) error = %v", errWrite)
		}
		store7 := sdkAuth.NewFileTokenStore()
		store7.SetBaseDir(authDir7)
		mgr7 := coreauth.NewManager(store7, nil, nil)
		loaded7, errList7 := store7.List(ctx)
		if errList7 != nil || len(loaded7) != 1 {
			t.Fatalf("List(7) = (%v, %v), want 1", loaded7, errList7)
		}
		if _, errReg := mgr7.Register(coreauth.WithSkipPersist(ctx), loaded7[0]); errReg != nil {
			t.Fatalf("Register(7) error = %v", errReg)
		}
		// Disk has same tokens but a newer last_refresh timestamp.
		if errWrite := os.WriteFile(filePath7, []byte(`{"type":"codex","email":"old@example.com","access_token":"tok-1","refresh_token":"rt-1","last_refresh":"`+newerLR+`"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(7 newer) error = %v", errWrite)
		}
		h7 := NewHandler(&config.Config{AuthDir: authDir7}, "", mgr7)
		rec7 := httptest.NewRecorder()
		c7, _ := gin.CreateTestContext(rec7)
		c7.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-email-patch.json","email":"new@example.com"}`))
		c7.Request.Header.Set("Content-Type", "application/json")
		h7.PatchAuthFileFields(c7)
		if rec7.Code != http.StatusOK {
			t.Fatalf("PATCH(7 email) status = %d body=%s, want 200", rec7.Code, rec7.Body.String())
		}
		raw7, errRead7 := os.ReadFile(filePath7)
		if errRead7 != nil {
			t.Fatalf("ReadFile(7) error = %v", errRead7)
		}
		var disk7 map[string]any
		if errUnmarshal := json.Unmarshal(raw7, &disk7); errUnmarshal != nil {
			t.Fatalf("Unmarshal(7) error = %v", errUnmarshal)
		}
		if gotEmail, _ := disk7["email"].(string); gotEmail != "new@example.com" {
			t.Fatalf("disk email = %q, want new@example.com", gotEmail)
		}
		if gotLR, _ := disk7["last_refresh"].(string); gotLR != newerLR {
			t.Fatalf("email-only PATCH overwrote newer disk last_refresh: got %q, want %q", gotLR, newerLR)
		}

		// Also verify PATCH sending the unchanged access_token value alongside a new email still preserves newer disk last_refresh.
		evenNewerLR := "2026-12-28T12:45:00Z"
		if errWrite := os.WriteFile(filePath7, []byte(`{"type":"codex","email":"new@example.com","access_token":"tok-1","refresh_token":"rt-1","last_refresh":"`+evenNewerLR+`"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(7 evenNewer) error = %v", errWrite)
		}
		rec7b := httptest.NewRecorder()
		c7b, _ := gin.CreateTestContext(rec7b)
		c7b.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-email-patch.json","access_token":"tok-1","email":"same-tok@example.com"}`))
		c7b.Request.Header.Set("Content-Type", "application/json")
		h7.PatchAuthFileFields(c7b)
		if rec7b.Code != http.StatusOK {
			t.Fatalf("PATCH(7b unchanged access_token + email) status = %d body=%s, want 200", rec7b.Code, rec7b.Body.String())
		}
		raw7b, errRead7b := os.ReadFile(filePath7)
		if errRead7b != nil {
			t.Fatalf("ReadFile(7b) error = %v", errRead7b)
		}
		var disk7b map[string]any
		if errUnmarshal := json.Unmarshal(raw7b, &disk7b); errUnmarshal != nil {
			t.Fatalf("Unmarshal(7b) error = %v", errUnmarshal)
		}
		if gotLR7b, _ := disk7b["last_refresh"].(string); gotLR7b != evenNewerLR {
			t.Fatalf("no-op access_token PATCH overwrote newer disk last_refresh: got %q, want %q", gotLR7b, evenNewerLR)
		}
	})

	t.Run("legacy_api_key_alias_allows_legitimate_auth_kind_transition", func(t *testing.T) {
		ctx := context.Background()
		authDir8 := t.TempDir()
		filePath8 := filepath.Join(authDir8, "codex-legacy-apikey.json")
		if errWrite := os.WriteFile(filePath8, []byte(`{"type":"codex","auth_kind":"apikey","api-key":"sk-legacy-disk"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(8) error = %v", errWrite)
		}
		store8 := sdkAuth.NewFileTokenStore()
		store8.SetBaseDir(authDir8)
		mgr8 := coreauth.NewManager(store8, nil, nil)
		loaded8, errList8 := store8.List(ctx)
		if errList8 != nil || len(loaded8) != 1 {
			t.Fatalf("List(8) = (%v, %v), want 1", loaded8, errList8)
		}
		if _, errReg := mgr8.Register(coreauth.WithSkipPersist(ctx), loaded8[0]); errReg != nil {
			t.Fatalf("Register(8) error = %v", errReg)
		}
		h8 := NewHandler(&config.Config{AuthDir: authDir8}, "", mgr8)
		rec8 := httptest.NewRecorder()
		c8, _ := gin.CreateTestContext(rec8)
		c8.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-legacy-apikey.json","auth_kind":null,"api_key":null,"access_token":"oauth-at-new","refresh_token":"oauth-rt-new"}`))
		c8.Request.Header.Set("Content-Type", "application/json")
		h8.PatchAuthFileFields(c8)
		if rec8.Code != http.StatusOK {
			t.Fatalf("PATCH(8 legacy api-key transition) status = %d body=%s, want 200", rec8.Code, rec8.Body.String())
		}
		raw8, errRead8 := os.ReadFile(filePath8)
		if errRead8 != nil {
			t.Fatalf("ReadFile(8) error = %v", errRead8)
		}
		var disk8 map[string]any
		if errUnmarshal := json.Unmarshal(raw8, &disk8); errUnmarshal != nil {
			t.Fatalf("Unmarshal(8) error = %v", errUnmarshal)
		}
		if gotAT, _ := disk8["access_token"].(string); gotAT != "oauth-at-new" {
			t.Fatalf("disk access_token = %q, want oauth-at-new (%#v)", gotAT, disk8)
		}
	})

	t.Run("explicit_null_last_refresh_with_token_replacement_clears_stale_attribute", func(t *testing.T) {
		ctx := context.Background()
		authDir9 := t.TempDir()
		filePath9 := filepath.Join(authDir9, "codex-null-lr.json")
		oldLR := "2026-12-27T08:00:00Z"
		if errWrite := os.WriteFile(filePath9, []byte(`{"type":"codex","access_token":"tok-old","refresh_token":"rt-old","last_refresh":"`+oldLR+`"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(9) error = %v", errWrite)
		}
		store9 := sdkAuth.NewFileTokenStore()
		store9.SetBaseDir(authDir9)
		mgr9 := coreauth.NewManager(store9, nil, nil)
		loaded9, errList9 := store9.List(ctx)
		if errList9 != nil || len(loaded9) != 1 {
			t.Fatalf("List(9) = (%v, %v), want 1", loaded9, errList9)
		}
		loaded9[0].Attributes["last_refresh"] = oldLR
		if _, errReg := mgr9.Register(coreauth.WithSkipPersist(ctx), loaded9[0]); errReg != nil {
			t.Fatalf("Register(9) error = %v", errReg)
		}
		h9 := NewHandler(&config.Config{AuthDir: authDir9}, "", mgr9)
		rec9 := httptest.NewRecorder()
		c9, _ := gin.CreateTestContext(rec9)
		c9.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-null-lr.json","access_token":"tok-new","refresh_token":"rt-new","last_refresh":null}`))
		c9.Request.Header.Set("Content-Type", "application/json")
		h9.PatchAuthFileFields(c9)
		if rec9.Code != http.StatusOK {
			t.Fatalf("PATCH(9 null last_refresh) status = %d body=%s, want 200", rec9.Code, rec9.Body.String())
		}
		gotAuth9, ok9 := mgr9.GetByID("codex-null-lr.json")
		if !ok9 {
			t.Fatal("missing auth after PATCH(9)")
		}
		if _, hasAttr := gotAuth9.Attributes["last_refresh"]; hasAttr {
			t.Fatalf("stale Attributes[last_refresh] survived explicit last_refresh:null PATCH: %#v", gotAuth9.Attributes)
		}
		if !gotAuth9.LastRefreshedAt.IsZero() {
			t.Fatalf("LastRefreshedAt = %v, want zero after explicit last_refresh:null token replacement", gotAuth9.LastRefreshedAt)
		}
	})

	t.Run("lingering_refresh_patch_does_not_bypass_field_patch_or_transition_validation", func(t *testing.T) {
		ctx := context.Background()
		authDir10 := t.TempDir()
		filePath10 := filepath.Join(authDir10, "codex-pending-patch.json")
		if errWrite := os.WriteFile(filePath10, []byte(`{"type":"codex","access_token":"at-1","refresh_token":"rt-1"}`), 0o600); errWrite != nil {
			t.Fatalf("WriteFile(10) error = %v", errWrite)
		}
		store10 := sdkAuth.NewFileTokenStore()
		store10.SetBaseDir(authDir10)
		mgr10 := coreauth.NewManager(store10, nil, nil)
		loaded10, errList10 := store10.List(ctx)
		if errList10 != nil || len(loaded10) != 1 {
			t.Fatalf("List(10) = (%v, %v), want 1", loaded10, errList10)
		}
		if _, errReg := mgr10.Register(coreauth.WithSkipPersist(ctx), loaded10[0]); errReg != nil {
			t.Fatalf("Register(10) error = %v", errReg)
		}
		// Attach a lingering CodexRefreshPatch (simulating an unpersisted/skipped refresh to at-2/rt-2).
		cur10, _ := mgr10.GetByID("codex-pending-patch.json")
		beforeMeta := coreauth.CloneMetadata(cur10.Metadata)
		cur10.Metadata["access_token"] = "at-2"
		cur10.Metadata["refresh_token"] = "rt-2"
		sharedPatch := codex.NewCredentialRefreshPatch(beforeMeta, cur10.Metadata, true, false)
		cur10.CodexRefreshPatch = sharedPatch
		cur10.Storage = &codex.CodexTokenStorage{
			AccessToken:  "at-2",
			RefreshToken: "rt-2",
			RefreshPatch: sharedPatch,
		}
		if _, errUpd := mgr10.Update(coreauth.WithSkipPersist(ctx), cur10); errUpd != nil {
			t.Fatalf("Update(attach lingering patch) error = %v", errUpd)
		}
		h10 := NewHandler(&config.Config{AuthDir: authDir10}, "", mgr10)

		// 1. Auth_kind transition when disk still holds at-1/rt-1 (diverged from at-2/rt-2 baseline) must return 409.
		rec10a := httptest.NewRecorder()
		c10a, _ := gin.CreateTestContext(rec10a)
		c10a.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-pending-patch.json","auth_kind":"apikey","api_key":"sk-conflict"}`))
		c10a.Request.Header.Set("Content-Type", "application/json")
		h10.PatchAuthFileFields(c10a)
		if rec10a.Code != http.StatusConflict {
			t.Fatalf("PATCH(10a transition with unpersisted refresh patch) status = %d body=%s, want 409", rec10a.Code, rec10a.Body.String())
		}

		// 2. Non-credential PATCH (note edit) must apply both pending refresh patch AND explicit note edit.
		rec10b := httptest.NewRecorder()
		c10b, _ := gin.CreateTestContext(rec10b)
		c10b.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"codex-pending-patch.json","note":"kept-with-patch"}`))
		c10b.Request.Header.Set("Content-Type", "application/json")
		h10.PatchAuthFileFields(c10b)
		if rec10b.Code != http.StatusOK {
			t.Fatalf("PATCH(10b note edit with pending refresh patch) status = %d body=%s, want 200", rec10b.Code, rec10b.Body.String())
		}
		raw10b, errRead10b := os.ReadFile(filePath10)
		if errRead10b != nil {
			t.Fatalf("ReadFile(10b) error = %v", errRead10b)
		}
		var disk10b map[string]any
		if errUnmarshal := json.Unmarshal(raw10b, &disk10b); errUnmarshal != nil {
			t.Fatalf("Unmarshal(10b) error = %v", errUnmarshal)
		}
		if gotNote, _ := disk10b["note"].(string); gotNote != "kept-with-patch" {
			t.Fatalf("disk note = %q, want kept-with-patch (%#v)", gotNote, disk10b)
		}
		if gotAT, _ := disk10b["access_token"].(string); gotAT != "at-2" {
			t.Fatalf("disk access_token = %q, want at-2 (%#v)", gotAT, disk10b)
		}
		if sharedPatch.Pending() {
			t.Fatal("sharedPatch.Pending() = true, want false acknowledged via CommitCodexRefresh()")
		}
		if after10, ok10 := mgr10.GetByID("codex-pending-patch.json"); !ok10 || after10.CodexRefreshPatch != nil || after10.Storage != nil {
			t.Fatalf("after PATCH(10b) expected CodexRefreshPatch and Storage cleared, got patch=%v storage=%v", after10.CodexRefreshPatch, after10.Storage)
		}
	})
}

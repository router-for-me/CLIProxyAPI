package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAuthFilesList_ReportsClaudePlanMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	auths := []*coreauth.Auth{
		{
			ID:       "claude-pro",
			FileName: "claude-pro.json",
			Provider: "claude",
			Metadata: map[string]any{
				"email":                    "pro@example.com",
				"refresh_token_expires_at": "2099-01-01T01:00:00+01:00",
				"organization_type":        " claude_pro ",
				"rate_limit_tier":          " default_claude_pro ",
			},
		},
		{
			ID:       "claude-max",
			FileName: "claude-max.json",
			Provider: "claude",
			Metadata: map[string]any{
				"email":             "max@example.com",
				"organization_type": "claude_max",
				"rate_limit_tier":   "default_claude_max_20x",
			},
		},
		{
			ID:       "claude-missing",
			FileName: "claude-missing.json",
			Provider: "claude",
			Metadata: map[string]any{
				"email": "plain@example.com",
			},
		},
		{
			ID:       "claude-blank-and-nonstring",
			FileName: "claude-blank.json",
			Provider: "claude",
			Metadata: map[string]any{
				"email":             "blank@example.com",
				"organization_type": "   ",
				"rate_limit_tier":   123,
			},
		},
		{
			ID:         "claude-attr-fallback",
			FileName:   "claude-attr.json",
			Provider:   "claude",
			Attributes: map[string]string{"organization_type": "claude_enterprise", "rate_limit_tier": "enterprise_tier"},
		},
		{
			ID:       "claude-storage-fallback",
			FileName: "claude-storage.json",
			Provider: "Claude",
			Storage: &claude.ClaudeTokenStorage{
				OrganizationType: "claude_max",
				RateLimitTier:    "default_claude_max_5x",
			},
		},
		{
			ID:       "codex-ignored",
			FileName: "codex-ignored.json",
			Provider: "codex",
			Metadata: map[string]any{
				"organization_type": "claude_max",
				"rate_limit_tier":   "default_claude_max_20x",
			},
		},
	}
	for _, auth := range auths {
		if auth.Attributes == nil {
			auth.Attributes = map[string]string{}
		}
		auth.Attributes["runtime_only"] = "true"
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("failed to register auth %s: %v", auth.ID, errRegister)
		}
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	listFiles := func(v8 bool) map[string]map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		target := "/v0/management/auth-files"
		if v8 {
			target = "/v8/management/credentials"
			ctx.Set(ConfigV8ContextKey, true)
		}
		ctx.Request = httptest.NewRequest(http.MethodGet, target, nil)
		h.ListAuthFiles(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Files []map[string]any `json:"files"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
			t.Fatalf("failed to unmarshal files: %v", errUnmarshal)
		}
		out := make(map[string]map[string]any, len(resp.Files))
		for _, f := range resp.Files {
			id, _ := f["id"].(string)
			out[id] = f
		}
		return out
	}

	v8Files := listFiles(true)
	if got := v8Files["claude-pro"]["refresh_token_expires_at"]; got != "2099-01-01T00:00:00Z" {
		t.Fatalf("v8 login deadline = %v", got)
	}
	cases := []struct {
		id       string
		wantOrg  string
		wantTier string
	}{
		{id: "claude-pro", wantOrg: "claude_pro", wantTier: "default_claude_pro"},
		{id: "claude-max", wantOrg: "claude_max", wantTier: "default_claude_max_20x"},
		{id: "claude-missing"},
		{id: "claude-blank-and-nonstring"},
		{id: "claude-attr-fallback", wantOrg: "claude_enterprise", wantTier: "enterprise_tier"},
		{id: "claude-storage-fallback", wantOrg: "claude_max", wantTier: "default_claude_max_5x"},
		{id: "codex-ignored"},
	}
	for _, tc := range cases {
		file, ok := v8Files[tc.id]
		if !ok {
			t.Fatalf("expected auth entry %s in v8 list", tc.id)
		}
		gotOrg, hasOrg := file["organization_type"]
		if tc.wantOrg == "" {
			if hasOrg {
				t.Errorf("%s: expected no organization_type, got %#v", tc.id, gotOrg)
			}
		} else if gotOrg != tc.wantOrg {
			t.Errorf("%s: expected organization_type %q, got %#v", tc.id, tc.wantOrg, gotOrg)
		}
		gotTier, hasTier := file["rate_limit_tier"]
		if tc.wantTier == "" {
			if hasTier {
				t.Errorf("%s: expected no rate_limit_tier, got %#v", tc.id, gotTier)
			}
		} else if gotTier != tc.wantTier {
			t.Errorf("%s: expected rate_limit_tier %q, got %#v", tc.id, tc.wantTier, gotTier)
		}
	}

	// The deprecated v0 route keeps its frozen response shape.
	for id, file := range listFiles(false) {
		if _, ok := file["refresh_token_expires_at"]; ok {
			t.Fatalf("v0 exposed refresh deadline for %s", id)
		}
		if got, ok := file["organization_type"]; ok {
			t.Errorf("%s: v0 auth files must not expose organization_type, got %#v", id, got)
		}
		if got, ok := file["rate_limit_tier"]; ok {
			t.Errorf("%s: v0 auth files must not expose rate_limit_tier, got %#v", id, got)
		}
	}
}

func TestAuthFilesListFromDisk_ReportsClaudePlanMetadataV8Only(t *testing.T) {
	gin.SetMode(gin.TestMode)
	authDir := t.TempDir()
	claudeFile := filepath.Join(authDir, "claude-max.json")
	if errWrite := os.WriteFile(claudeFile, []byte(`{"type":"claude","email":"max@example.com","refresh_token_expires_at":"2099-01-01T00:00:00Z","organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}`), 0o600); errWrite != nil {
		t.Fatalf("write claude file: %v", errWrite)
	}
	plainFile := filepath.Join(authDir, "claude-plain.json")
	if errWrite := os.WriteFile(plainFile, []byte(`{"type":"claude","email":"plain@example.com"}`), 0o600); errWrite != nil {
		t.Fatalf("write plain file: %v", errWrite)
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)

	listDisk := func(v8 bool) map[string]map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		target := "/v0/management/auth-files"
		if v8 {
			target = "/v8/management/credentials"
			ctx.Set(ConfigV8ContextKey, true)
		}
		ctx.Request = httptest.NewRequest(http.MethodGet, target, nil)
		h.ListAuthFiles(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Files []map[string]any `json:"files"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
			t.Fatalf("failed to unmarshal files: %v", errUnmarshal)
		}
		out := make(map[string]map[string]any, len(resp.Files))
		for _, f := range resp.Files {
			name, _ := f["name"].(string)
			out[name] = f
		}
		return out
	}

	v8Files := listDisk(true)
	maxEntry := v8Files["claude-max.json"]
	if got := maxEntry["refresh_token_expires_at"]; got != "2099-01-01T00:00:00Z" {
		t.Fatalf("disk login deadline = %v", got)
	}
	if maxEntry["organization_type"] != "claude_max" || maxEntry["rate_limit_tier"] != "default_claude_max_20x" {
		t.Fatalf("v8 disk claude-max = %#v, want organization_type/rate_limit_tier", maxEntry)
	}
	plainEntry := v8Files["claude-plain.json"]
	if _, ok := plainEntry["organization_type"]; ok {
		t.Fatalf("v8 disk claude-plain unexpectedly exposed organization_type: %#v", plainEntry)
	}
	if _, ok := plainEntry["rate_limit_tier"]; ok {
		t.Fatalf("v8 disk claude-plain unexpectedly exposed rate_limit_tier: %#v", plainEntry)
	}

	v0Files := listDisk(false)
	if _, ok := v0Files["claude-max.json"]["organization_type"]; ok {
		t.Fatalf("v0 disk must not expose organization_type: %#v", v0Files["claude-max.json"])
	}
	if _, ok := v0Files["claude-max.json"]["rate_limit_tier"]; ok {
		t.Fatalf("v0 disk must not expose rate_limit_tier: %#v", v0Files["claude-max.json"])
	}
}

func TestAuthFilesList_ClaudeDowngradeDoesNotMixStaleStorageTier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)

	// Start with a Max 20x credential whose Storage and Metadata both carry Max 20x.
	base := &coreauth.Auth{
		ID:         "claude-plan-change",
		FileName:   "claude-plan-change.json",
		Provider:   "claude",
		Attributes: map[string]string{"runtime_only": "true"},
		Storage: &claude.ClaudeTokenStorage{
			OrganizationType: "claude_max",
			RateLimitTier:    "default_claude_max_20x",
		},
		Metadata: map[string]any{
			"email":             "plan@example.com",
			"organization_type": "claude_max",
			"rate_limit_tier":   "default_claude_max_20x",
		},
	}
	registered, errRegister := manager.Register(context.Background(), base)
	if errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	// Simulate an authoritative refresh where profile returns claude_pro and omits rate_limit_tier.
	refreshed := registered.Clone()
	claude.SyncMetadataString(&refreshed.Metadata, "organization_type", "claude_pro")
	claude.SyncMetadataString(&refreshed.Metadata, "rate_limit_tier", "")
	merged := coreauth.MergeRefreshedAuth(registered, registered, refreshed)
	if _, errUpdate := manager.Update(context.Background(), merged); errUpdate != nil {
		t.Fatalf("Update() error = %v", errUpdate)
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Set(ConfigV8ContextKey, true)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil)
	h.ListAuthFiles(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Files []map[string]any `json:"files"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
		t.Fatalf("failed to unmarshal response: %v", errUnmarshal)
	}
	if len(resp.Files) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(resp.Files))
	}
	entry := resp.Files[0]
	if entry["organization_type"] != "claude_pro" {
		t.Fatalf("organization_type = %#v, want claude_pro", entry["organization_type"])
	}
	if staleTier, exists := entry["rate_limit_tier"]; exists {
		t.Fatalf("rate_limit_tier = %#v, want omitted (must not mix stale Max 20x tier with Pro)", staleTier)
	}
}

func TestSaveTokenRecord_ClaudeReloginDoesNotRestoreStalePlanMetadata(t *testing.T) {
	authDir := t.TempDir()
	fileName := claude.CredentialFileName("relogin@example.com", "org-a", "acc-a")
	filePath := filepath.Join(authDir, fileName)

	existing := map[string]any{
		"type":              "claude",
		"email":             "relogin@example.com",
		"organization_uuid": "org-a",
		"account_uuid":      "acc-a",
		"access_token":      "old-token",
		"refresh_token":     "old-refresh",
		"organization_type": "claude_max",
		"rate_limit_tier":   "default_claude_max_20x",
		"prefix":            "team",
		"note":              "keep-me",
	}
	rawExisting, errMarshal := json.Marshal(existing)
	if errMarshal != nil {
		t.Fatalf("marshal existing credential: %v", errMarshal)
	}
	if errWrite := os.WriteFile(filePath, rawExisting, 0o600); errWrite != nil {
		t.Fatalf("write existing credential: %v", errWrite)
	}

	// Second login succeeds without upstream plan fields.
	tokenStorage := &claude.ClaudeTokenStorage{
		AccessToken:      "new-token",
		RefreshToken:     "new-refresh",
		Email:            "relogin@example.com",
		OrganizationUUID: "org-a",
		AccountUUID:      "acc-a",
		Expire:           "2099-01-01T00:00:00Z",
	}
	record := &coreauth.Auth{
		ID:       fileName,
		Provider: "claude",
		FileName: fileName,
		Storage:  tokenStorage,
		Metadata: map[string]any{
			"email":             tokenStorage.Email,
			"organization_uuid": tokenStorage.OrganizationUUID,
			"account_uuid":      tokenStorage.AccountUUID,
		},
	}

	h := NewHandler(&config.Config{AuthDir: authDir}, "", nil)
	savedPath, errSave := h.saveTokenRecord(context.Background(), record)
	if errSave != nil {
		t.Fatalf("saveTokenRecord() error = %v", errSave)
	}
	if savedPath != filePath {
		t.Fatalf("savedPath = %s, want %s", savedPath, filePath)
	}

	savedRaw, errRead := os.ReadFile(filePath)
	if errRead != nil {
		t.Fatalf("ReadFile() error = %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(savedRaw, &saved); errUnmarshal != nil {
		t.Fatalf("Unmarshal() error = %v", errUnmarshal)
	}
	if saved["prefix"] != "team" || saved["note"] != "keep-me" {
		t.Fatalf("operator metadata was not preserved: %#v", saved)
	}
	if _, exists := saved["organization_type"]; exists {
		t.Fatalf("relogin resurrected stale organization_type: %#v", saved["organization_type"])
	}
	if _, exists := saved["rate_limit_tier"]; exists {
		t.Fatalf("relogin resurrected stale rate_limit_tier: %#v", saved["rate_limit_tier"])
	}
}

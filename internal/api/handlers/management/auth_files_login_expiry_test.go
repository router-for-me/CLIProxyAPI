package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestListAuthFilesV8ExposesLoginExpiry(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{AuthDir: t.TempDir()}
	manager.SetConfig(cfg)

	for name, expiry := range map[string]string{
		"claude-a.json": "2099-01-02T03:04:05+09:00",
		"claude-b.json": "not a time",
	} {
		path := filepath.Join(cfg.AuthDir, name)
		if errWrite := os.WriteFile(path, []byte(`{"type":"claude"}`), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		registerAuthForLookupTest(t, manager, &coreauth.Auth{
			ID:         name,
			FileName:   name,
			Provider:   "claude",
			Status:     coreauth.StatusActive,
			Metadata:   map[string]any{"type": "claude", "email": name, "refresh_token_expires_at": expiry},
			Attributes: map[string]string{"path": path, "source": path},
		})
	}

	h := NewHandlerWithoutConfigFilePath(cfg, manager)
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	ginCtx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil)
	ginCtx.Set(ConfigV8ContextKey, true)
	h.ListAuthFiles(ginCtx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Files []map[string]any `json:"files"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
		t.Fatalf("unmarshal response: %v", errUnmarshal)
	}
	got := map[string]any{}
	for _, entry := range resp.Files {
		got[entry["id"].(string)] = entry["refresh_token_expires_at"]
	}
	if got["claude-a.json"] != "2099-01-01T18:04:05Z" {
		t.Fatalf("claude-a refresh_token_expires_at = %v, want UTC RFC3339", got["claude-a.json"])
	}
	if got["claude-b.json"] != nil {
		t.Fatalf("claude-b refresh_token_expires_at = %v, want omitted for an unparseable value", got["claude-b.json"])
	}
}

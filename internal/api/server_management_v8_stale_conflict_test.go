package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type staleClaudeManagementStore struct {
	mu     sync.Mutex
	reject bool
}

func (s *staleClaudeManagementStore) List(context.Context) ([]*coreauth.Auth, error) {
	return nil, nil
}

func (s *staleClaudeManagementStore) Delete(context.Context, string) error {
	return nil
}

func (s *staleClaudeManagementStore) Save(ctx context.Context, _ *coreauth.Auth) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reject {
		if _, hasExpected := coreauth.PersistExpectedTokens(ctx); hasExpected {
			return "", coreauth.ErrStaleCredentialWrite
		}
	}
	return "", nil
}

func TestManagementV8StaleClaudeCredentialConflictScopedToV8(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if errWrite := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: test-password}\n"), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	cfg.AuthDir = t.TempDir()
	cfg.Plugins.Dir = filepath.Dir(path)

	store := &staleClaudeManagementStore{}
	manager := coreauth.NewManager(store, nil, nil)
	auth := &coreauth.Auth{
		ID:       "claude-stale.json",
		FileName: "claude-stale.json",
		Provider: "claude",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "access-0",
			"refresh_token": "refresh-0",
		},
	}
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatal(errRegister)
	}

	h := management.NewHandler(cfg, path, manager)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	store.mu.Lock()
	store.reject = true
	store.mu.Unlock()

	doPatch := func(route, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, route, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer test-password")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}

	recV8Status := doPatch("/v8/management/credentials/status", `{"name":"claude-stale.json","disabled":true}`)
	if recV8Status.Code != http.StatusConflict {
		t.Fatalf("v8 status PATCH = %d, want 409; body=%s", recV8Status.Code, recV8Status.Body.String())
	}
	current, _ := manager.GetByID("claude-stale.json")
	if current == nil || current.Disabled {
		t.Fatalf("v8 status conflict mutated credential: %+v", current)
	}

	recV8Fields := doPatch("/v8/management/credentials/fields", `{"name":"claude-stale.json","note":"stale-edit"}`)
	if recV8Fields.Code != http.StatusConflict {
		t.Fatalf("v8 fields PATCH = %d, want 409; body=%s", recV8Fields.Code, recV8Fields.Body.String())
	}
	current, _ = manager.GetByID("claude-stale.json")
	if current == nil {
		t.Fatal("credential missing after v8 fields conflict")
	}
	if _, hasNote := current.Metadata["note"]; hasNote {
		t.Fatalf("v8 fields conflict mutated metadata: %+v", current.Metadata)
	}

	recV0Status := doPatch("/v0/management/auth-files/status", `{"name":"claude-stale.json","disabled":true}`)
	if recV0Status.Code != http.StatusInternalServerError {
		t.Fatalf("v0 status PATCH = %d, want 500; body=%s", recV0Status.Code, recV0Status.Body.String())
	}

	recV0Fields := doPatch("/v0/management/auth-files/fields", `{"name":"claude-stale.json","note":"stale-edit"}`)
	if recV0Fields.Code != http.StatusInternalServerError {
		t.Fatalf("v0 fields PATCH = %d, want 500; body=%s", recV0Fields.Code, recV0Fields.Body.String())
	}
}

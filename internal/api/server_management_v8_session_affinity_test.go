package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/managementv8"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestManagementV8SessionAffinityRelease(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	raw := "port: 8317\nremote-management: {secret-key: test-password}\n"
	if errWrite := os.WriteFile(cfgPath, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatal(errLoad)
	}

	selector := coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
		Fallback: &coreauth.FillFirstSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	manager := coreauth.NewManager(nil, selector, nil)
	authA := &coreauth.Auth{
		ID:         "claude-a.json",
		FileName:   "claude-a.json",
		Provider:   "claude",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"priority": "1"},
	}
	authB := &coreauth.Auth{
		ID:         "claude-b.json",
		FileName:   "claude-b.json",
		Provider:   "claude",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"priority": "0"},
	}
	if _, errReg := manager.Register(context.Background(), authA); errReg != nil {
		t.Fatal(errReg)
	}
	if _, errReg := manager.Register(context.Background(), authB); errReg != nil {
		t.Fatal(errReg)
	}
	authA.EnsureIndex()
	authB.EnsureIndex()

	h := management.NewHandler(cfg, cfgPath, manager)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h, mgmtV8: managementv8.NewHandler(manager)}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	sessionUUID := "11111111-2222-3333-4444-555555555555"
	makeOpts := func(sid string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"metadata":{"user_id":"user_hash_session_` + sid + `"}}`),
		}
	}

	// Step 1: Initial pick binds the session to authA (higher priority).
	picked, errPick := selector.Pick(context.Background(), "claude", "claude-opus-5-5", makeOpts(sessionUUID), []*coreauth.Auth{authA, authB})
	if errPick != nil {
		t.Fatalf("initial Pick failed: %v", errPick)
	}
	if picked.ID != authA.ID {
		t.Fatalf("initial Pick = %s, want %s", picked.ID, authA.ID)
	}

	// Step 2: Raise authB priority above authA; bound session still sticks to authA.
	authB.Attributes["priority"] = "10"
	picked, errPick = selector.Pick(context.Background(), "claude", "claude-opus-5-5", makeOpts(sessionUUID), []*coreauth.Auth{authA, authB})
	if errPick != nil {
		t.Fatalf("bound Pick failed: %v", errPick)
	}
	if picked.ID != authA.ID {
		t.Fatalf("bound Pick = %s, want %s before release", picked.ID, authA.ID)
	}

	// Step 3: Release single session binding via v8 management endpoint.
	req := httptest.NewRequest(http.MethodDelete, "/v8/management/routing/session-affinity?session_id="+sessionUUID, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-password")
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE by session_id status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var sessionResp struct {
		Status       string `json:"status"`
		SessionID    string `json:"session_id"`
		Removed      int    `json:"removed"`
		CacheRemoved int    `json:"cache_removed"`
		LCPRemoved   int    `json:"lcp_removed"`
		Active       bool   `json:"active"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &sessionResp); errDecode != nil {
		t.Fatalf("decode response failed: %v", errDecode)
	}
	if sessionResp.Status != "ok" || !sessionResp.Active || sessionResp.Removed < 1 || sessionResp.CacheRemoved < 1 {
		t.Fatalf("unexpected session release response: %+v", sessionResp)
	}

	// Step 4: Next request in the same session re-selects authB under updated priority.
	picked, errPick = selector.Pick(context.Background(), "claude", "claude-opus-5-5", makeOpts(sessionUUID), []*coreauth.Auth{authA, authB})
	if errPick != nil {
		t.Fatalf("post-release Pick failed: %v", errPick)
	}
	if picked.ID != authB.ID {
		t.Fatalf("post-release Pick = %s, want %s", picked.ID, authB.ID)
	}

	// Step 5: Raise authA priority above authB, then release every binding held by authB.
	authA.Attributes["priority"] = "20"
	req = httptest.NewRequest(http.MethodDelete, "/v8/management/routing/session-affinity?auth_index="+authB.Index, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-password")
	rec = httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE by auth_index status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var authResp struct {
		Status       string `json:"status"`
		AuthIndex    string `json:"auth_index"`
		Removed      int    `json:"removed"`
		CacheRemoved int    `json:"cache_removed"`
		Active       bool   `json:"active"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &authResp); errDecode != nil {
		t.Fatalf("decode auth release response failed: %v", errDecode)
	}
	if authResp.Status != "ok" || !authResp.Active || authResp.AuthIndex != authB.Index || authResp.Removed < 1 {
		t.Fatalf("unexpected auth release response: %+v", authResp)
	}

	// Step 6: Next request re-selects authA under updated priority.
	picked, errPick = selector.Pick(context.Background(), "claude", "claude-opus-5-5", makeOpts(sessionUUID), []*coreauth.Auth{authA, authB})
	if errPick != nil {
		t.Fatalf("post-auth-release Pick failed: %v", errPick)
	}
	if picked.ID != authA.ID {
		t.Fatalf("post-auth-release Pick = %s, want %s", picked.ID, authA.ID)
	}
}

func TestManagementV8SessionAffinityAccessControlAndNoV0Route(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name       string
		home       bool
		authorized bool
		path       string
		want       int
	}{
		{name: "unauthorized v8", home: false, authorized: false, path: "/v8/management/routing/session-affinity?session_id=abc", want: http.StatusUnauthorized},
		{name: "home enabled returns 404", home: true, authorized: true, path: "/v8/management/routing/session-affinity?session_id=abc", want: http.StatusNotFound},
		{name: "v0 route not registered", home: false, authorized: true, path: "/v0/management/routing/session-affinity?session_id=abc", want: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			raw := "port: 8317\nremote-management: {secret-key: test-password}\n"
			if errWrite := os.WriteFile(cfgPath, []byte(raw), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			cfg, errLoad := config.LoadConfig(cfgPath)
			if errLoad != nil {
				t.Fatal(errLoad)
			}
			cfg.Home.Enabled = tc.home
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			h := management.NewHandler(cfg, cfgPath, manager)
			h.SetLocalPassword("test-password")
			s := &Server{cfg: cfg, engine: gin.New(), mgmt: h, mgmtV8: managementv8.NewHandler(manager)}
			s.managementRoutesEnabled.Store(true)
			s.registerManagementRoutes()

			req := httptest.NewRequest(http.MethodDelete, tc.path, nil)
			req.RemoteAddr = "127.0.0.1:1234"
			if tc.authorized {
				req.Header.Set("Authorization", "Bearer test-password")
			}
			rec := httptest.NewRecorder()
			s.engine.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("DELETE %s: status=%d want=%d body=%s", tc.path, rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

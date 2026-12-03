package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/lifecycle"
)

func TestDesktopRoutesRequireManagementKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: test-password}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := management.NewHandler(cfg, path, nil)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	routes := map[string]bool{}
	for _, route := range s.engine.Routes() {
		routes[route.Method+" "+route.Path] = true
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v8/management/usage/windows"},
		{http.MethodPost, "/v8/management/usage/refresh"},
		{http.MethodPost, "/v8/management/usage/reset-credit"},
		{http.MethodPost, "/v8/management/usage/start-window"},
		{http.MethodPost, "/v8/management/server/shutdown"},
		{http.MethodPost, "/v8/management/server/handoff"},
		{http.MethodGet, "/v8/management/usage/events"},
	} {
		if !routes[route.method+" "+route.path] {
			t.Fatalf("missing route %s %s", route.method, route.path)
		}
		// Five keyless probes lock the address out; clear them so every route answers 401.
		clearedProbe, _ := gin.CreateTestContext(httptest.NewRecorder())
		h.DeleteLockouts(clearedProbe)
		req := httptest.NewRequest(route.method, route.path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		recorder := httptest.NewRecorder()
		s.engine.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without key: status=%d", route.method, route.path, recorder.Code)
		}
	}

	// Each keyless probe is a failed attempt; five lock the address out, so clear them first.
	cleared, _ := gin.CreateTestContext(httptest.NewRecorder())
	h.DeleteLockouts(cleared)

	req := httptest.NewRequest(http.MethodGet, "/v8/management/usage/windows", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-password")
	recorder := httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, req)
	// No auth manager is attached in this fixture.
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("authorized status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestDesktopHandoffAndClaimEndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: stable-outside-key}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	watcher := lifecycle.NewParentWatcher(func() {})
	t.Cleanup(watcher.Cancel)

	oldPass := "0123456789abcdef0123456789abcdef"
	newPass := "fedcba9876543210fedcba9876543210"
	h := management.NewHandler(cfg, path, nil)
	h.SetParentWatcher(watcher)
	h.SetSupervisorPassword(oldPass)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	// Non-supervisor management key (e.g. external usage hub) must be forbidden from initiating handoff.
	req := httptest.NewRequest(http.MethodPost, "/v8/management/server/handoff", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer stable-outside-key")
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("handoff with non-supervisor key status=%d, want 403", rec.Code)
	}

	// Initiate handoff using the old supervisor password.
	req = httptest.NewRequest(http.MethodPost, "/v8/management/server/handoff", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+oldPass)
	rec = httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handoff status=%d body=%s", rec.Code, rec.Body.String())
	}
	var handoff struct {
		HandoffToken string `json:"handoff_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &handoff); err != nil || len(handoff.HandoffToken) < 32 {
		t.Fatalf("handoff body=%s err=%v", rec.Body.String(), err)
	}

	// Claim WITHOUT Authorization header using the single-use handoff token.
	claimBody := `{"handoff_token":"` + handoff.HandoffToken + `","supervisor_password":"` + newPass + `","parent_pid":` + strconv.Itoa(os.Getpid()) + `}`
	req = httptest.NewRequest(http.MethodPost, "/v8/management/server/claim", strings.NewReader(claimBody))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Old password is now rejected; new password is accepted.
	req = httptest.NewRequest(http.MethodGet, "/v8/management/server/lockouts", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+oldPass)
	rec = httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password after claim status=%d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v8/management/server/lockouts", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+newPass)
	rec = httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("new password after claim status=%d, want 200", rec.Code)
	}
}

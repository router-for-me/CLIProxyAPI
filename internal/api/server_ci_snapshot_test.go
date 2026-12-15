package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const ciRoute = "/v8/management/observability/ci"
const ciFixture = `{"generated_at":"2026-12-15T00:00:00Z","errors":[],"windows":[{}],"runs":[{"id":42}],"local":[],"notes":["ok"],"runners":[],"locations":[]}`

func ciServer(t *testing.T) (*Server, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MANAGEMENT_PASSWORD", "test-password")
	cfg := &config.Config{RemoteManagement: config.RemoteManagement{AllowRemote: true}}
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: management.NewHandler(cfg, "", nil)}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	dir := filepath.Join(home, "60x", "gt", ".ciwatch", "board")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return s, filepath.Join(dir, "data.json")
}

func ciRequest(s *Server, path, addr, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = addr
	req.Header.Set("X-Management-Key", key)
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, req)
	return w
}

func TestCISnapshot(t *testing.T) {
	s, path := ciServer(t)
	data := strings.TrimSuffix(ciFixture, "}") + `,"private":"omit","review":{"generated_at":"2026-12-15T01:00:00+00:00","summary":"fine","findings":["one"]}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	w := ciRequest(s, ciRoute+"?path=missing", "[::1]:1234", "test-password")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || !ojson.ValidBytes(w.Body.Bytes()) {
		t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body)
	}
	got := ojson.Parse(w.Body.String())
	if got.Get("private").Exists() || got.Get("review.findings.0").String() != "one" {
		t.Fatal(w.Body)
	}
	ojson.Parse(ciFixture).ForEach(func(k, v ojson.Result) bool {
		if got.Get(k.String()).Raw != v.Raw {
			t.Errorf("unexpected %s in %s", k, w.Body)
		}
		return true
	})
}

func TestCISnapshotAccess(t *testing.T) {
	s, path := ciServer(t)
	if err := os.WriteFile(path, []byte(ciFixture), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, addr, key string
		want                  int
	}{
		{"local", ciRoute, "127.0.0.1:1234", "test-password", 200},
		{"unauthorized", ciRoute, "127.0.0.1:1234", "", 401},
		{"remote with forwarded loopback", ciRoute, "192.0.2.1:1234", "test-password", 403},
		{"legacy", "/v0/management/observability/ci", "127.0.0.1:1234", "test-password", 404},
	} {
		w := ciRequest(s, tc.path, tc.addr, tc.key)
		if w.Code != tc.want || (tc.path == ciRoute && w.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s: status=%d body=%s", tc.name, w.Code, w.Body)
		}
	}
	s.managementRoutesEnabled.Store(false)
	if w := ciRequest(s, ciRoute, "127.0.0.1:1234", "test-password"); w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("disabled: status=%d", w.Code)
	}
}

func requireCIUnavailable(t *testing.T, s *Server) {
	t.Helper()
	w := ciRequest(s, ciRoute, "127.0.0.1:1234", "test-password")
	if w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Body.String() != `{"error":"CI snapshot unavailable"}` {
		t.Fatalf("status=%d body=%.120s", w.Code, w.Body.String())
	}
}

func TestCISnapshotFiles(t *testing.T) {
	s, path := ciServer(t)
	requireCIUnavailable(t, s)
	if err := os.WriteFile(path, []byte(ciFixture+strings.Repeat(" ", 8<<20)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("oversize", func(t *testing.T) { requireCIUnavailable(t, s) })
	target := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(target, []byte(ciFixture), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skip(err)
	}
	t.Run("file symlink", func(t *testing.T) { requireCIUnavailable(t, s) })
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(target), dir); err != nil {
		t.Fatal(err)
	}
	t.Run("directory symlink", func(t *testing.T) { requireCIUnavailable(t, s) })
}

func TestCISnapshotInvalid(t *testing.T) {
	s, path := ciServer(t)
	for name, data := range map[string]string{
		"empty":        "",
		"malformed":    `{"secret":"canary"`,
		"trailing":     ciFixture + "{}",
		"missing":      strings.Replace(ciFixture, `,"locations":[]`, "", 1),
		"timestamp":    strings.Replace(ciFixture, "2026-12-15T00:00:00Z", "yesterday", 1),
		"null":         strings.Replace(ciFixture, `"local":[]`, `"local":null`, 1),
		"wrong item":   strings.Replace(ciFixture, "[{}]", "[false]", 1),
		"wrong note":   strings.Replace(ciFixture, `["ok"]`, `[null]`, 1),
		"review":       strings.TrimSuffix(ciFixture, "}") + `,"review":{"summary":"fine","findings":[]}}`,
		"invalid utf8": strings.Replace(ciFixture, "ok", "\xff", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			requireCIUnavailable(t, s)
		})
	}
}

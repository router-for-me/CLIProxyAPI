package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Rule: a refused change must leave memory, or every later save retries it and fails.
func TestRefusedSaveLeavesNoTraceInMemory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	// The server does not load the placeholder, so the list cannot be edited safely.
	raw := "debug: false\ngemini-api-key:\n  - api-key: k1\n  - x-note: placeholder\n  - api-key: k2\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = "/resolved/by/startup"
	h := NewHandler(cfg, path, nil)
	request := func(handle gin.HandlerFunc, body string) int {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		handle(c)
		return recorder.Code
	}
	// The plaintext secret and the overridden port are startup rewrites. Reverting must not write them.
	edited := "remote-management:\n  secret-key: typed-by-hand\nport: 1\n" + readFile(t, path)
	if err = os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := request(h.PatchGeminiKey, `{"index":0,"value":{"prefix":"team"}}`); code != http.StatusInternalServerError {
		t.Fatalf("editing an ambiguous list returned %d", code)
	}
	if got := readFile(t, path); got != edited {
		t.Fatalf("the refused save or the revert wrote the file:\n%s", got)
	}
	if h.cfg.GeminiKey[0].Prefix != "" || h.cfg.AuthDir != "/resolved/by/startup" || h.cfg.ServerID != cfg.ServerID {
		t.Fatalf("memory was not restored: %+v", h.cfg.GeminiKey[0])
	}
	reloaded, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h.SetConfig(reloaded)
	if code := request(h.PutDebug, `{"value":true}`); code != http.StatusOK {
		t.Fatalf("a valid save after a refused one returned %d", code)
	}
	if got := readFile(t, path); !strings.Contains(got, "debug: true") || strings.Contains(got, "team") {
		t.Fatalf("unexpected file:\n%s", got)
	}
}

// Rule: a refused save restores memory from the last loaded or saved config, so it still works when the file is broken.
func TestFailedSaveRestoresMemoryWhenFileIsBroken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	valid := "debug: false\n"
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(cfg, path, nil)
	request := func(handle gin.HandlerFunc, body string) int {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		handle(c)
		return recorder.Code
	}

	if err = os.WriteFile(path, []byte("debug: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := request(h.PutDebug, `{"value":true}`); code != http.StatusInternalServerError {
		t.Fatalf("saving over a broken file returned %d", code)
	}
	if h.cfg.Debug {
		t.Fatal("memory kept the refused debug change")
	}

	if err = os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := request(h.PutProxyURL, `{"value":"http://proxy.local:8080"}`); code != http.StatusOK {
		t.Fatalf("a valid save after the file was restored returned %d", code)
	}
	if got := readFile(t, path); !strings.Contains(got, "debug: false") {
		t.Fatalf("the refused change reached the file:\n%s", got)
	}
}

// Rule: an uploaded config is the last saved state, so a refused save reverts to it rather than to the config before the upload.
func TestUploadedConfigSurvivesALaterRefusedSave(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("debug: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(cfg, path, nil)
	request := func(handle gin.HandlerFunc, body string) int {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
		handle(c)
		return recorder.Code
	}
	// The placeholder makes the gemini list ambiguous, so editing it is refused and leaves the file as uploaded.
	uploaded := "debug: false\nproxy-url: http://uploaded.example\ngemini-api-key:\n  - api-key: k1\n  - x-note: placeholder\n  - api-key: k2\n"
	if code := request(h.PutConfigYAML, uploaded); code != http.StatusOK {
		t.Fatalf("upload returned %d", code)
	}
	if code := request(h.PatchGeminiKey, `{"index":0,"value":{"prefix":"team"}}`); code != http.StatusInternalServerError {
		t.Fatalf("editing the ambiguous list returned %d", code)
	}
	if code := request(h.PutDebug, `{"value":true}`); code != http.StatusOK {
		t.Fatalf("a normal save after the refused one returned %d", code)
	}
	got := readFile(t, path)
	if !strings.Contains(got, "debug: true") || !strings.Contains(got, "proxy-url: http://uploaded.example") {
		t.Fatalf("uploaded values lost after a refused save:\n%s", got)
	}
}

// Rule: a v8 PATCH that rewrites a commented value keeps its trailing comment exactly once.
func TestV8PatchRewritesCommentedValueOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := []byte("config-version: 8\nserver: {server-id: " + previousServerID + "}\nmanagement:\n  panel-github-repository: abc/def # repo\n")
	if err := config.CreateConfigFile(path, raw); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(&config.Config{}, path, nil)
	router := gin.New()
	router.PATCH("/v8/management/config", h.ConfigV8)
	res := httptest.NewRecorder()
	router.ServeHTTP(res, httptest.NewRequest(http.MethodPatch, "/v8/management/config", strings.NewReader(`{"management":{"panel-github-repository":"line1\nline2"}}`)))
	if res.Code != http.StatusOK {
		t.Fatalf("PATCH: %d %s", res.Code, res.Body)
	}
	updated, err := config.ReadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(updated), "# repo"); count != 1 {
		t.Fatalf("comment written %d times:\n%s", count, updated)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

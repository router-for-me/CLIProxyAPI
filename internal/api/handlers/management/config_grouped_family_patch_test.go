package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestPatchClaudeKeyBaseURLOnOneKeyOfASharedGroupKeepsTheFilesOtherData(t *testing.T) {
	configFile := writeTestConfigFile(t)
	initialYAML := "config-version: 8\napi-keys:\n  claude:\n    - name: main # group comment\n      base-url: https://api.anthropic.com\n      keys:\n        - api-key: k1 # c1\n          x-note: n1\n        - api-key: k2 # c2\n          x-note: n2\n        - api-key: k3 # c3\n          x-note: n3\n"
	if errWrite := os.WriteFile(configFile, []byte(initialYAML), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}
	cfg, errLoad := config.LoadConfigOptional(configFile, false)
	if errLoad != nil {
		t.Fatalf("LoadConfigOptional() error = %v", errLoad)
	}
	h := &Handler{cfg: cfg, configFilePath: configFile}

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPatch, "/v0/management/claude-api-key",
		strings.NewReader(`{"index":1,"value":{"base-url":"https://new.example"}}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.PatchClaudeKey(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	data, errRead := os.ReadFile(configFile)
	if errRead != nil {
		t.Fatal(errRead)
	}
	out := string(data)
	for _, want := range []string{"# group comment", "# c1", "# c2", "# c3", "x-note: n1", "x-note: n2", "x-note: n3"} {
		if strings.Count(out, want) != 1 {
			t.Fatalf("%q should appear exactly once:\n%s", want, out)
		}
	}
	saved, errParse := config.ParseConfigBytes(data)
	if errParse != nil {
		t.Fatalf("saved file does not load: %v\n%s", errParse, out)
	}
	wantURLs := []string{"https://api.anthropic.com", "https://new.example", "https://api.anthropic.com"}
	for i, want := range wantURLs {
		if saved.ClaudeKey[i].BaseURL != want {
			t.Fatalf("key %d base-url = %q, want %q\n%s", i, saved.ClaudeKey[i].BaseURL, want, out)
		}
	}
}

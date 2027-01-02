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
	"gopkg.in/yaml.v3"
)

func TestConfigV8DedupesRepeatedAPIKeyConnections(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\nserver:\n  port: 8317\naccess:\n  api-keys:\n    - client-key\napi-keys:\n  claude:\n    - name: apikey_claude\n      base-url: https://api.apikey.fan\n      keys:\n        - api-key: key-one\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.PUT("/v8/management/config/*path", h.ConfigV8)

	body := `[
		{"name":"apikey_claude","base-url":"https://api.apikey.fan","keys":[{"api-key":"key-one"}]},
		{"name":"apikey_claude","base-url":"https://api.apikey.fan","keys":[{"api-key":"key-two"}]}
	]`
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut,
		"/v8/management/config/api-keys/claude", strings.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(saved, &doc); err != nil {
		t.Fatal(err)
	}
	root := doc.Content[0]
	groups := namedNode(root, "api-keys")
	if groups == nil {
		t.Fatal("api-keys missing after save")
	}
	claude := namedNode(groups, "claude")
	if claude == nil || claude.Kind != yaml.SequenceNode || len(claude.Content) != 1 {
		t.Fatalf("claude group not deduplicated: %#v", claude)
	}
	keys := namedNode(claude.Content[0], "keys")
	if keys == nil || keys.Kind != yaml.SequenceNode || len(keys.Content) != 2 {
		t.Fatalf("duplicate keys not merged: %#v", keys)
	}
}

func namedNode(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

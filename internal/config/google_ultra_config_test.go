package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestGoogleUltraV8ConfigParseAndSave(t *testing.T) {
	raw := []byte(`config-version: 8
oauth:
  providers:
    google-ultra:
      client-id: "  my-client-id  "
      client-secret: "  my-client-secret  "
      client-version: "  my-app/2.0.0  "
`)

	cfg, errParse := ParseConfigBytes(raw)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes failed: %v", errParse)
	}
	if cfg.GoogleUltra.ClientID != "my-client-id" {
		t.Fatalf("ClientID = %q, want my-client-id", cfg.GoogleUltra.ClientID)
	}
	if cfg.GoogleUltra.ClientSecret != "my-client-secret" {
		t.Fatalf("ClientSecret = %q, want my-client-secret", cfg.GoogleUltra.ClientSecret)
	}
	if cfg.GoogleUltra.ClientVersion != "my-app/2.0.0" {
		t.Fatalf("ClientVersion = %q, want my-app/2.0.0", cfg.GoogleUltra.ClientVersion)
	}

	tmpPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(tmpPath, raw, 0o600); errWrite != nil {
		t.Fatalf("write temp config: %v", errWrite)
	}
	cfg.GoogleUltra.ClientVersion = "my-app/2.1.0"
	if errSave := SaveConfigPreserveComments(tmpPath, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments failed: %v", errSave)
	}
	savedBytes, errRead := os.ReadFile(tmpPath)
	if errRead != nil {
		t.Fatalf("read saved config: %v", errRead)
	}
	var doc yaml.Node
	if errUnmarshal := yaml.Unmarshal(savedBytes, &doc); errUnmarshal != nil {
		t.Fatalf("unmarshal saved yaml: %v", errUnmarshal)
	}
	if got := yamlPath(doc.Content[0], "oauth.providers.google-ultra.client-id"); got == nil || got.Value != "  my-client-id  " {
		t.Fatalf("saved client-id = %#v, want my-client-id\n%s", got, string(savedBytes))
	}
	if got := yamlPath(doc.Content[0], "oauth.providers.google-ultra.client-secret"); got == nil || got.Value != "  my-client-secret  " {
		t.Fatalf("saved client-secret = %#v, want my-client-secret\n%s", got, string(savedBytes))
	}
	if got := yamlPath(doc.Content[0], "oauth.providers.google-ultra.client-version"); got == nil || got.Value != "my-app/2.1.0" {
		t.Fatalf("saved client-version = %#v, want my-app/2.1.0\n%s", got, string(savedBytes))
	}
	if strings.Contains(string(savedBytes), "\ngoogle-ultra:") {
		t.Fatalf("unexpected legacy top-level google-ultra key in v8 saved yaml:\n%s", string(savedBytes))
	}

	// Clearing one field and saving must remove it from disk so reloading keeps google-ultra disabled.
	cfg.GoogleUltra.ClientSecret = ""
	if errSaveCleared := SaveConfigPreserveComments(tmpPath, cfg); errSaveCleared != nil {
		t.Fatalf("SaveConfigPreserveComments (cleared) failed: %v", errSaveCleared)
	}
	reloadedBytes, errReadCleared := os.ReadFile(tmpPath)
	if errReadCleared != nil {
		t.Fatalf("read cleared config: %v", errReadCleared)
	}
	reloaded, errReload := ParseConfigBytes(reloadedBytes)
	if errReload != nil {
		t.Fatalf("ParseConfigBytes (cleared) failed: %v", errReload)
	}
	if reloaded.GoogleUltra.ClientSecret != "" {
		t.Fatalf("reloaded ClientSecret = %q, want empty after clearing\n%s", reloaded.GoogleUltra.ClientSecret, string(reloadedBytes))
	}
}

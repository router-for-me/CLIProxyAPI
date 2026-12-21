package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLiveModelsDefaultOff(t *testing.T) {
	cfg, errParse := ParseConfigBytes([]byte("config-version: 8\nserver:\n  port: 8317\n"))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if cfg.Claude.LiveModels || cfg.Codex.LiveModels {
		t.Fatalf("live models default to claude=%t codex=%t, want both off", cfg.Claude.LiveModels, cfg.Codex.LiveModels)
	}
}

func TestLiveModelsV8Paths(t *testing.T) {
	for _, tc := range []struct {
		name       string
		yaml       string
		wantClaude bool
		wantCodex  bool
	}{
		{"claude only", "config-version: 8\noauth:\n  providers:\n    claude:\n      live-models: true\n", true, false},
		{"codex only", "config-version: 8\noauth:\n  providers:\n    codex:\n      live-models: true\n", false, true},
		{"both", "config-version: 8\noauth:\n  providers:\n    claude:\n      live-models: true\n    codex:\n      live-models: true\n", true, true},
		{"claude beside its login setting", "config-version: 8\noauth:\n  providers:\n    claude:\n      oauth-include-create-api-key: false\n      live-models: true\n", true, false},
		{"explicitly off", "config-version: 8\noauth:\n  providers:\n    claude:\n      live-models: false\n    codex:\n      live-models: false\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if errValidate := ValidateV8Config([]byte(tc.yaml)); errValidate != nil {
				t.Fatalf("ValidateV8Config() error = %v", errValidate)
			}
			cfg, errParse := ParseConfigBytes([]byte(tc.yaml))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			if cfg.Claude.LiveModels != tc.wantClaude || cfg.Codex.LiveModels != tc.wantCodex {
				t.Fatalf("live models claude=%t codex=%t, want claude=%t codex=%t", cfg.Claude.LiveModels, cfg.Codex.LiveModels, tc.wantClaude, tc.wantCodex)
			}
		})
	}
}

func TestLiveModelsRejectedOutsideOAuthProviders(t *testing.T) {
	for _, path := range []string{"upstream.claude", "upstream.codex"} {
		parts := strings.Split(path, ".")
		raw := "config-version: 8\n" + parts[0] + ":\n  " + parts[1] + ":\n    live-models: true\n"
		if errValidate := ValidateV8Config([]byte(raw)); errValidate == nil {
			t.Fatalf("ValidateV8Config accepted %s.live-models", path)
		}
	}
}

func TestLiveModelsLegacyKeysMigrateToOAuthProviders(t *testing.T) {
	legacy := []byte("port: 8317\nclaude:\n  live-models: true\ncodex:\n  live-models: true\n")
	if errValidate := ValidateV8Config(legacy); errValidate == nil {
		t.Fatal("ValidateV8Config accepted the legacy live-models keys")
	}
	cfg, errParse := ParseConfigBytes(legacy)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes(legacy) error = %v", errParse)
	}
	if !cfg.Claude.LiveModels || !cfg.Codex.LiveModels {
		t.Fatalf("legacy keys parsed to claude=%t codex=%t, want both on", cfg.Claude.LiveModels, cfg.Codex.LiveModels)
	}

	migrated, _, errMigrate := NormalizeConfigLayout(legacy, true)
	if errMigrate != nil {
		t.Fatalf("NormalizeConfigLayout() error = %v", errMigrate)
	}
	if errValidate := ValidateV8Config(migrated); errValidate != nil {
		t.Fatalf("ValidateV8Config(migrated) error = %v\n%s", errValidate, migrated)
	}
	var doc yaml.Node
	if errUnmarshal := yaml.Unmarshal(migrated, &doc); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", errUnmarshal)
	}
	for _, path := range []string{"oauth.providers.claude.live-models", "oauth.providers.codex.live-models"} {
		if node := yamlPath(doc.Content[0], path); node == nil || node.Value != "true" {
			t.Fatalf("migrated YAML is missing %s: true:\n%s", path, migrated)
		}
	}
	if yamlPath(doc.Content[0], "upstream.claude.live-models") != nil {
		t.Fatalf("live-models leaked into upstream.claude:\n%s", migrated)
	}
}

func TestLiveModelsSaveKeepsOAuthProviderPaths(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("config-version: 8\nserver:\n  port: 8317\n"), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}
	cfg := &Config{Port: 8317, Claude: ClaudeConfig{LiveModels: true}, Codex: CodexConfig{LiveModels: true}}
	if errSave := SaveConfigPreserveComments(configPath, cfg, true); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}
	saved, errRead := os.ReadFile(configPath)
	if errRead != nil {
		t.Fatalf("os.ReadFile() error = %v", errRead)
	}
	if errValidate := ValidateV8Config(saved); errValidate != nil {
		t.Fatalf("saved config is not valid v8: %v\n%s", errValidate, saved)
	}
	var doc yaml.Node
	if errUnmarshal := yaml.Unmarshal(saved, &doc); errUnmarshal != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", errUnmarshal)
	}
	for _, path := range []string{"oauth.providers.claude.live-models", "oauth.providers.codex.live-models"} {
		if node := yamlPath(doc.Content[0], path); node == nil || node.Value != "true" {
			t.Fatalf("saved YAML is missing %s: true:\n%s", path, saved)
		}
	}
	reloaded, errLoad := LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	if !reloaded.Claude.LiveModels || !reloaded.Codex.LiveModels {
		t.Fatalf("reloaded live models claude=%t codex=%t, want both on\n%s", reloaded.Claude.LiveModels, reloaded.Codex.LiveModels, saved)
	}
}

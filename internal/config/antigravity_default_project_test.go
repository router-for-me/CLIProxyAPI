package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestAntigravityDefaultProjectIDDecoding(t *testing.T) {
	const yamlConfig = `antigravity:
  default-project-id: "fallback-project"
`
	var cfg Config
	if errDecode := yaml.Unmarshal([]byte(yamlConfig), &cfg); errDecode != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", errDecode)
	}
	if got := cfg.Antigravity.DefaultProjectID; got != "fallback-project" {
		t.Fatalf("Antigravity.DefaultProjectID = %q, want %q", got, "fallback-project")
	}
}

func TestAntigravityDefaultProjectIDDefaultsToEmpty(t *testing.T) {
	var cfg Config
	if errDecode := yaml.Unmarshal([]byte("antigravity:\n  tos-pause-window: \"6h\"\n"), &cfg); errDecode != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", errDecode)
	}
	if got := cfg.Antigravity.DefaultProjectID; got != "" {
		t.Fatalf("Antigravity.DefaultProjectID = %q, want empty", got)
	}
}

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeClaudeCloakEntrypoint(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"", "", true},
		{"   ", "", true},
		{"cli", ClaudeCloakEntrypointCLI, true},
		{" CLI ", ClaudeCloakEntrypointCLI, true},
		{"sdk-cli", ClaudeCloakEntrypointSDKCLI, true},
		{" SDK-CLI ", ClaudeCloakEntrypointSDKCLI, true},
		{"remote", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeClaudeCloakEntrypoint(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizeClaudeCloakEntrypoint(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
		err := ValidateClaudeCloakEntrypoint(tc.in)
		if tc.wantOK && err != nil {
			t.Errorf("ValidateClaudeCloakEntrypoint(%q) unexpected error: %v", tc.in, err)
		}
		if !tc.wantOK && err == nil {
			t.Errorf("ValidateClaudeCloakEntrypoint(%q) expected error, got nil", tc.in)
		}
	}
}

func TestNormalizeClaudeCloakCacheTTL(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"", "", true},
		{"   ", "", true},
		{"5m", ClaudeCloakCacheTTL5m, true},
		{" 5M ", ClaudeCloakCacheTTL5m, true},
		{"1h", ClaudeCloakCacheTTL1h, true},
		{" 1H ", ClaudeCloakCacheTTL1h, true},
		{"30m", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeClaudeCloakCacheTTL(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizeClaudeCloakCacheTTL(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
		err := ValidateClaudeCloakCacheTTL(tc.in)
		if tc.wantOK && err != nil {
			t.Errorf("ValidateClaudeCloakCacheTTL(%q) unexpected error: %v", tc.in, err)
		}
		if !tc.wantOK && err == nil {
			t.Errorf("ValidateClaudeCloakCacheTTL(%q) expected error, got nil", tc.in)
		}
	}
}

func TestLoadConfig_V8ClaudeCloakDefaultsAndKeyOptions(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlBody := "upstream:\n" +
		"  claude:\n" +
		"    cloak:\n" +
		"      entrypoint: \" SDK-CLI \"\n" +
		"      system-prompt-prefix: \"Global prefix text\"\n" +
		"      system-prompt-prefix-file: \"  /tmp/global-prefix.txt  \"\n" +
		"      cache-ttl: \" 5M \"\n" +
		"api-keys:\n" +
		"  claude:\n" +
		"    - base-url: \"https://api.anthropic.com\"\n" +
		"      keys:\n" +
		"        - api-key: \"sk-ant-api03-test\"\n" +
		"          cloak:\n" +
		"            mode: \"always\"\n" +
		"            entrypoint: \"CLI\"\n" +
		"            system-prompt-prefix: \"Key prefix text\"\n" +
		"            system-prompt-prefix-file: \" /tmp/key-prefix.txt \"\n" +
		"            cache-ttl: \" 1H \"\n"
	if errWrite := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	cfg, errLoad := LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	if cfg.Claude.Cloak.Entrypoint != ClaudeCloakEntrypointSDKCLI {
		t.Errorf("cfg.Claude.Cloak.Entrypoint = %q, want %q", cfg.Claude.Cloak.Entrypoint, ClaudeCloakEntrypointSDKCLI)
	}
	if cfg.Claude.Cloak.SystemPromptPrefix != "Global prefix text" {
		t.Errorf("cfg.Claude.Cloak.SystemPromptPrefix = %q", cfg.Claude.Cloak.SystemPromptPrefix)
	}
	if cfg.Claude.Cloak.SystemPromptPrefixFile != "/tmp/global-prefix.txt" {
		t.Errorf("cfg.Claude.Cloak.SystemPromptPrefixFile = %q", cfg.Claude.Cloak.SystemPromptPrefixFile)
	}
	if cfg.Claude.Cloak.CacheTTL != ClaudeCloakCacheTTL5m {
		t.Errorf("cfg.Claude.Cloak.CacheTTL = %q, want %q", cfg.Claude.Cloak.CacheTTL, ClaudeCloakCacheTTL5m)
	}
	if len(cfg.ClaudeKey) != 1 || cfg.ClaudeKey[0].Cloak == nil {
		t.Fatalf("expected 1 ClaudeKey with Cloak config, got %+v", cfg.ClaudeKey)
	}
	kc := cfg.ClaudeKey[0].Cloak
	if kc.Entrypoint != ClaudeCloakEntrypointCLI {
		t.Errorf("key cloak.Entrypoint = %q, want %q", kc.Entrypoint, ClaudeCloakEntrypointCLI)
	}
	if kc.SystemPromptPrefix != "Key prefix text" {
		t.Errorf("key cloak.SystemPromptPrefix = %q", kc.SystemPromptPrefix)
	}
	if kc.SystemPromptPrefixFile != "/tmp/key-prefix.txt" {
		t.Errorf("key cloak.SystemPromptPrefixFile = %q", kc.SystemPromptPrefixFile)
	}
	if kc.CacheTTL != ClaudeCloakCacheTTL1h {
		t.Errorf("key cloak.CacheTTL = %q, want %q", kc.CacheTTL, ClaudeCloakCacheTTL1h)
	}
}

func TestSaveConfigPreserveComments_OmitsEmptyClaudeCloakDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if errWrite := os.WriteFile(cfgPath, []byte("port: 8317\n"), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	cfg, errLoad := LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	if errSave := SaveConfigPreserveComments(cfgPath, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}
	raw, errRead := os.ReadFile(cfgPath)
	if errRead != nil {
		t.Fatalf("read config: %v", errRead)
	}
	if strings.Contains(string(raw), "system-prompt-prefix") || strings.Contains(string(raw), "entrypoint") || strings.Contains(string(raw), "cache-ttl") {
		t.Fatalf("unset claude cloak defaults must not pollute saved config:\n%s", string(raw))
	}
}

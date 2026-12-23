package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV8OpenAICompatInsecureRoundTrip(t *testing.T) {
	raw := []byte(`config-version: 8
server:
  port: 8317
api-keys:
  openai-compatibility:
    - name: compat
      base-url: https://compat.example/v1
      insecure: true
      keys:
        - api-key: key
`)
	if err := ValidateV8Config(raw); err != nil {
		t.Fatalf("ValidateV8Config() error = %v", err)
	}
	cfg, errParse := ParseConfigBytes(raw)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if len(cfg.OpenAICompatibility) != 1 || !cfg.OpenAICompatibility[0].Insecure {
		t.Fatalf("Insecure = %+v, want true", cfg.OpenAICompatibility)
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", err)
	}
	saved, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if !strings.Contains(string(saved), "insecure: true") {
		t.Fatalf("saved config lost insecure: true:\n%s", saved)
	}
	reloaded, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	if len(reloaded.OpenAICompatibility) != 1 || !reloaded.OpenAICompatibility[0].Insecure {
		t.Fatalf("reloaded Insecure = %+v, want true", reloaded.OpenAICompatibility)
	}
}

func TestV8OpenAICompatInsecureDefaultsAndMigration(t *testing.T) {
	defaultRaw := []byte(`config-version: 8
api-keys:
  openai-compatibility:
    - name: compat
      base-url: https://compat.example/v1
      keys:
        - api-key: key
`)
	cfg, errParse := ParseConfigBytes(defaultRaw)
	if errParse != nil {
		t.Fatal(errParse)
	}
	if len(cfg.OpenAICompatibility) != 1 || cfg.OpenAICompatibility[0].Insecure {
		t.Fatalf("default Insecure = %+v, want false", cfg.OpenAICompatibility)
	}

	legacy := []byte(`openai-compatibility:
  - name: compat
    base-url: https://compat.example/v1
    insecure: true
    api-key-entries:
      - api-key: key
`)
	migrated, changed, errNorm := NormalizeConfigLayout(legacy, true)
	if errNorm != nil || !changed {
		t.Fatalf("NormalizeConfigLayout() changed=%v err=%v", changed, errNorm)
	}
	if err := ValidateV8Config(migrated); err != nil {
		t.Fatalf("ValidateV8Config(migrated) error = %v", err)
	}
	migratedCfg, errParse := ParseConfigBytes(migrated)
	if errParse != nil {
		t.Fatal(errParse)
	}
	if len(migratedCfg.OpenAICompatibility) != 1 || !migratedCfg.OpenAICompatibility[0].Insecure {
		t.Fatalf("migrated Insecure = %+v, want true", migratedCfg.OpenAICompatibility)
	}
	if !strings.Contains(string(migrated), "insecure: true") {
		t.Fatalf("migrated config lost insecure:\n%s", migrated)
	}
}

func TestSaveConfigPreserveCommentsOpenAICompatInsecureTrueToFalse(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "legacy",
			raw: `openai-compatibility:
  - name: compat
    base-url: https://compat.example/v1
    insecure: true
    api-key-entries:
      - api-key: key
`,
		},
		{
			name: "v8",
			raw: `config-version: 8
api-keys:
  openai-compatibility:
    - name: compat
      base-url: https://compat.example/v1
      insecure: true
      keys:
        - api-key: key
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, errLoad := LoadConfig(path)
			if errLoad != nil {
				t.Fatal(errLoad)
			}
			if len(cfg.OpenAICompatibility) != 1 || !cfg.OpenAICompatibility[0].Insecure {
				t.Fatalf("loaded Insecure = %+v, want true", cfg.OpenAICompatibility)
			}
			cfg.OpenAICompatibility[0].Insecure = false
			if errSave := SaveConfigPreserveComments(path, cfg); errSave != nil {
				t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
			}
			saved, errRead := os.ReadFile(path)
			if errRead != nil {
				t.Fatal(errRead)
			}
			if strings.Contains(string(saved), "insecure: true") {
				t.Fatalf("saved config still contains insecure: true:\n%s", saved)
			}
			reloaded, errReload := LoadConfig(path)
			if errReload != nil {
				t.Fatal(errReload)
			}
			if len(reloaded.OpenAICompatibility) != 1 || reloaded.OpenAICompatibility[0].Insecure {
				t.Fatalf("reloaded Insecure = %+v, want false", reloaded.OpenAICompatibility)
			}
		})
	}
}

func TestOpenAICompatInsecureHotReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(insecure bool) {
		t.Helper()
		value := "false"
		if insecure {
			value = "true"
		}
		raw := `config-version: 8
api-keys:
  openai-compatibility:
    - name: compat
      base-url: https://compat.example/v1
      insecure: ` + value + `
      keys:
        - api-key: key
`
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(false)
	cfg, err := LoadConfig(path)
	if err != nil || cfg.OpenAICompatibility[0].Insecure {
		t.Fatalf("initial load insecure=%v err=%v", cfg.OpenAICompatibility[0].Insecure, err)
	}
	write(true)
	cfg, err = LoadConfig(path)
	if err != nil || !cfg.OpenAICompatibility[0].Insecure {
		t.Fatalf("reloaded insecure=%v err=%v", cfg.OpenAICompatibility[0].Insecure, err)
	}
}

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
	"go.yaml.in/yaml/v4"
)

func disableImageGenModePtr(m DisableImageGenerationMode) *DisableImageGenerationMode {
	return &m
}

func TestParseDisableImageGenerationMode(t *testing.T) {
	tests := []struct {
		input   string
		want    DisableImageGenerationMode
		wantErr bool
	}{
		{input: "false", want: DisableImageGenerationOff},
		{input: "true", want: DisableImageGenerationAll},
		{input: "chat", want: DisableImageGenerationChat},
		{input: "passthrough", want: DisableImageGenerationPassthrough},
		{input: " CHAT ", want: DisableImageGenerationChat},
		{input: "", wantErr: true},
		{input: "   ", wantErr: true},
		{input: "invalid-mode", wantErr: true},
	}

	for _, tc := range tests {
		got, errParse := ParseDisableImageGenerationMode(tc.input)
		if tc.wantErr {
			if errParse == nil {
				t.Fatalf("ParseDisableImageGenerationMode(%q) error = nil, want error", tc.input)
			}
			continue
		}
		if errParse != nil {
			t.Fatalf("ParseDisableImageGenerationMode(%q) error = %v", tc.input, errParse)
		}
		if got != tc.want {
			t.Fatalf("ParseDisableImageGenerationMode(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestCodexDisableImageGenerationLegacyAndJSONDecoding(t *testing.T) {
	const rawYAML = `codex-api-key:
  - api-key: key-inherit
    base-url: https://codex.example.invalid/v1
  - api-key: key-false
    base-url: https://codex.example.invalid/v1
    disable-image-generation: false
  - api-key: key-true
    base-url: https://codex.example.invalid/v1
    disable-image-generation: true
  - api-key: key-chat
    base-url: https://azure.example.invalid/openai/v1
    disable-image-generation: chat
  - api-key: key-passthrough
    base-url: https://azure.example.invalid/openai/v1
    disable-image-generation: passthrough
  - api-key: key-null
    base-url: https://codex.example.invalid/v1
    disable-image-generation: null
`
	cfg, errParse := ParseConfigBytes([]byte(rawYAML))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if len(cfg.CodexKey) != 6 {
		t.Fatalf("len(cfg.CodexKey) = %d, want 6", len(cfg.CodexKey))
	}
	want := []*DisableImageGenerationMode{
		nil,
		disableImageGenModePtr(DisableImageGenerationOff),
		disableImageGenModePtr(DisableImageGenerationAll),
		disableImageGenModePtr(DisableImageGenerationChat),
		disableImageGenModePtr(DisableImageGenerationPassthrough),
		nil,
	}
	for i, exp := range want {
		got := cfg.CodexKey[i].DisableImageGeneration
		if exp == nil {
			if got != nil {
				t.Fatalf("CodexKey[%d].DisableImageGeneration = %v, want nil", i, *got)
			}
			continue
		}
		if got == nil || *got != *exp {
			t.Fatalf("CodexKey[%d].DisableImageGeneration = %v, want %v", i, got, *exp)
		}
	}

	// Verify moego/json round-trip across all four modes plus null/omitted.
	encoded, errMarshal := json.Marshal(cfg.CodexKey)
	if errMarshal != nil {
		t.Fatalf("json.Marshal() error = %v", errMarshal)
	}
	var decoded []CodexKey
	if errUnmarshal := json.Unmarshal(encoded, &decoded); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
	}
	if len(decoded) != len(want) {
		t.Fatalf("len(decoded) = %d, want %d", len(decoded), len(want))
	}
	for i, exp := range want {
		got := decoded[i].DisableImageGeneration
		if exp == nil {
			if got != nil {
				t.Fatalf("json decoded[%d].DisableImageGeneration = %v, want nil", i, *got)
			}
			continue
		}
		if got == nil || *got != *exp {
			t.Fatalf("json decoded[%d].DisableImageGeneration = %v, want %v", i, got, *exp)
		}
	}

	var explicitNull CodexKey
	if errNull := json.Unmarshal([]byte(`{"api-key":"k","base-url":"https://x","disable-image-generation":null}`), &explicitNull); errNull != nil {
		t.Fatalf("json.Unmarshal(null) error = %v", errNull)
	}
	if explicitNull.DisableImageGeneration != nil {
		t.Fatalf("explicitNull.DisableImageGeneration = %v, want nil", *explicitNull.DisableImageGeneration)
	}
}

func TestCodexDisableImageGenerationV8GroupAndKeyOverrides(t *testing.T) {
	const raw = `config-version: 8
multimedia:
  disable-image-generation: false
api-keys:
  codex:
    - name: azure-group
      base-url: https://azure.example.invalid/openai/v1
      disable-image-generation: chat
      keys:
        - api-key: inherit-group
        - api-key: override-false
          disable-image-generation: false
        - api-key: override-passthrough
          disable-image-generation: passthrough
        - api-key: override-true
          disable-image-generation: true
        - api-key: explicit-null
          disable-image-generation: null
    - name: default-group
      base-url: https://api.openai.com/v1
      keys:
        - api-key: inherit-global
        - api-key: per-key-chat
          disable-image-generation: chat
`
	if errValidate := ValidateV8Config([]byte(raw)); errValidate != nil {
		t.Fatalf("ValidateV8Config() error = %v", errValidate)
	}
	cfg, errParse := ParseConfigBytes([]byte(raw))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if len(cfg.CodexKey) != 7 {
		t.Fatalf("len(cfg.CodexKey) = %d, want 7", len(cfg.CodexKey))
	}
	want := []*DisableImageGenerationMode{
		disableImageGenModePtr(DisableImageGenerationChat),
		disableImageGenModePtr(DisableImageGenerationOff),
		disableImageGenModePtr(DisableImageGenerationPassthrough),
		disableImageGenModePtr(DisableImageGenerationAll),
		disableImageGenModePtr(DisableImageGenerationChat),
		nil,
		disableImageGenModePtr(DisableImageGenerationChat),
	}
	for i, exp := range want {
		got := cfg.CodexKey[i].DisableImageGeneration
		if exp == nil {
			if got != nil {
				t.Fatalf("CodexKey[%d] (%s) = %v, want nil", i, cfg.CodexKey[i].APIKey, *got)
			}
			continue
		}
		if got == nil || *got != *exp {
			t.Fatalf("CodexKey[%d] (%s) = %v, want %v", i, cfg.CodexKey[i].APIKey, got, *exp)
		}
	}
}

func TestCodexDisableImageGenerationRejectedOnOtherV8ProvidersAndInvalidValue(t *testing.T) {
	for _, provider := range []string{"claude", "gemini", "xai", "meta"} {
		t.Run("unsupported_group/"+provider, func(t *testing.T) {
			raw := `config-version: 8
api-keys:
  ` + provider + `:
    - name: grp-1
      base-url: https://example.invalid
      disable-image-generation: chat
      keys:
        - api-key: k1
`
			if errValidate := ValidateV8Config([]byte(raw)); errValidate == nil {
				t.Fatalf("ValidateV8Config() succeeded for disable-image-generation on %s group, want error", provider)
			}
		})
	}

	t.Run("invalid_value", func(t *testing.T) {
		const raw = `config-version: 8
api-keys:
  codex:
    - name: azure
      base-url: https://azure.example.invalid/openai/v1
      disable-image-generation: invalid
      keys:
        - api-key: k1
`
		if errValidate := ValidateV8Config([]byte(raw)); errValidate == nil {
			t.Fatal("ValidateV8Config() succeeded for invalid disable-image-generation value, want error")
		}
	})
}

func TestSaveConfigPreserveComments_CodexDisableImageGenerationRoundTrip(t *testing.T) {
	offVal := DisableImageGenerationOff
	chatVal := DisableImageGenerationChat

	t.Run("legacy_preserves_explicit_false_and_clears_on_nil", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, "config.yaml")
		initial := "port: 8317\ncodex-api-key:\n  - api-key: codex-1\n    base-url: https://azure.example.invalid/openai/v1\n"
		if errWrite := os.WriteFile(configPath, []byte(initial), 0o600); errWrite != nil {
			t.Fatalf("os.WriteFile() error = %v", errWrite)
		}

		cfg := &Config{
			Port: 8317,
			CodexKey: []CodexKey{
				{
					APIKey:                 "codex-1",
					BaseURL:                "https://azure.example.invalid/openai/v1",
					DisableImageGeneration: &offVal,
				},
			},
		}
		if errSave := SaveConfigPreserveComments(configPath, cfg); errSave != nil {
			t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
		}
		savedBytes, errRead := os.ReadFile(configPath)
		if errRead != nil {
			t.Fatalf("os.ReadFile() error = %v", errRead)
		}
		var doc yaml.Node
		if errUnmarshal := yaml.Unmarshal(savedBytes, &doc); errUnmarshal != nil {
			t.Fatalf("yaml.Unmarshal() error = %v", errUnmarshal)
		}
		if yamlPath(doc.Content[0], "disable-image-generation") != nil {
			t.Fatalf("saved YAML unexpectedly contains global default disable-image-generation:\n%s", savedBytes)
		}
		loaded, errLoad := LoadConfigOptional(configPath, false)
		if errLoad != nil {
			t.Fatalf("LoadConfigOptional() error = %v", errLoad)
		}
		if len(loaded.CodexKey) != 1 || loaded.CodexKey[0].DisableImageGeneration == nil || *loaded.CodexKey[0].DisableImageGeneration != DisableImageGenerationOff {
			t.Fatalf("loaded DisableImageGeneration = %+v, want explicit false\nsaved YAML:\n%s", loaded.CodexKey, savedBytes)
		}

		cfg.CodexKey[0].DisableImageGeneration = nil
		if errSave2 := SaveConfigPreserveComments(configPath, cfg); errSave2 != nil {
			t.Fatalf("second SaveConfigPreserveComments() error = %v", errSave2)
		}
		reloaded, errLoad2 := LoadConfigOptional(configPath, false)
		if errLoad2 != nil {
			t.Fatalf("second LoadConfigOptional() error = %v", errLoad2)
		}
		if reloaded.CodexKey[0].DisableImageGeneration != nil {
			t.Fatalf("reloaded DisableImageGeneration = %v, want nil", *reloaded.CodexKey[0].DisableImageGeneration)
		}
	})

	t.Run("v8_preserves_explicit_false_and_chat", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, "config.yaml")
		initial := "config-version: 8\nserver:\n  port: 8317\napi-keys:\n  codex: []\n"
		if errWrite := os.WriteFile(configPath, []byte(initial), 0o600); errWrite != nil {
			t.Fatalf("os.WriteFile() error = %v", errWrite)
		}
		cfg := &Config{
			Port: 8317,
			CodexKey: []CodexKey{
				{
					APIKey:                 "codex-false",
					BaseURL:                "https://codex.example.invalid/v1",
					DisableImageGeneration: &offVal,
				},
				{
					APIKey:                 "codex-chat",
					BaseURL:                "https://azure.example.invalid/openai/v1",
					DisableImageGeneration: &chatVal,
				},
			},
		}
		if errSave := SaveConfigPreserveComments(configPath, cfg); errSave != nil {
			t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
		}
		savedBytes, errRead := os.ReadFile(configPath)
		if errRead != nil {
			t.Fatalf("os.ReadFile() error = %v", errRead)
		}
		if errValidate := ValidateV8Config(savedBytes); errValidate != nil {
			t.Fatalf("ValidateV8Config() error = %v\nsaved YAML:\n%s", errValidate, savedBytes)
		}
		var doc yaml.Node
		if errUnmarshal := yaml.Unmarshal(savedBytes, &doc); errUnmarshal != nil {
			t.Fatalf("yaml.Unmarshal() error = %v", errUnmarshal)
		}
		if yamlPath(doc.Content[0], "multimedia.disable-image-generation") != nil {
			t.Fatalf("v8 saved YAML unexpectedly contains default multimedia.disable-image-generation:\n%s", savedBytes)
		}
		loaded, errLoad := LoadConfigOptional(configPath, false)
		if errLoad != nil {
			t.Fatalf("LoadConfigOptional() error = %v", errLoad)
		}
		if len(loaded.CodexKey) != 2 {
			t.Fatalf("len(loaded.CodexKey) = %d, want 2", len(loaded.CodexKey))
		}
		if loaded.CodexKey[0].DisableImageGeneration == nil || *loaded.CodexKey[0].DisableImageGeneration != DisableImageGenerationOff {
			t.Fatalf("loaded.CodexKey[0].DisableImageGeneration = %v, want explicit false\nsaved YAML:\n%s", loaded.CodexKey[0].DisableImageGeneration, savedBytes)
		}
		if loaded.CodexKey[1].DisableImageGeneration == nil || *loaded.CodexKey[1].DisableImageGeneration != DisableImageGenerationChat {
			t.Fatalf("loaded.CodexKey[1].DisableImageGeneration = %v, want chat\nsaved YAML:\n%s", loaded.CodexKey[1].DisableImageGeneration, savedBytes)
		}
	})

	t.Run("isKnownDefaultValue_scoping", func(t *testing.T) {
		falseNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
		if isKnownDefaultValue([]string{"codex-api-key", "disable-image-generation"}, falseNode) {
			t.Fatal("codex-api-key[].disable-image-generation: false should not be pruned")
		}
		if !isKnownDefaultValue([]string{"disable-image-generation"}, falseNode) {
			t.Fatal("global disable-image-generation: false should be treated as known default")
		}
	})

	t.Run("clone_for_runtime_deep_copies_pointer", func(t *testing.T) {
		mode := DisableImageGenerationChat
		cfg := &Config{
			CodexKey: []CodexKey{
				{
					APIKey:                 "codex-1",
					BaseURL:                "https://azure.example.invalid/openai/v1",
					DisableImageGeneration: &mode,
				},
			},
		}
		cloned := cfg.CloneForRuntime()
		if cloned.CodexKey[0].DisableImageGeneration == nil || *cloned.CodexKey[0].DisableImageGeneration != DisableImageGenerationChat {
			t.Fatalf("cloned DisableImageGeneration = %v, want chat", cloned.CodexKey[0].DisableImageGeneration)
		}
		if cloned.CodexKey[0].DisableImageGeneration == cfg.CodexKey[0].DisableImageGeneration {
			t.Fatal("cloned DisableImageGeneration shares pointer with original config")
		}
		*cloned.CodexKey[0].DisableImageGeneration = DisableImageGenerationOff
		if *cfg.CodexKey[0].DisableImageGeneration != DisableImageGenerationChat {
			t.Fatalf("mutating clone changed original DisableImageGeneration to %v", *cfg.CodexKey[0].DisableImageGeneration)
		}
	})

	t.Run("reject_non_codex_v8_per_key_disable_image_generation", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			provider string
			value    string
		}{
			{name: "xai_chat", provider: "xai", value: "chat"},
			{name: "xai_null", provider: "xai", value: "null"},
			{name: "meta_true", provider: "meta", value: "true"},
			{name: "meta_false", provider: "meta", value: "false"},
			{name: "claude_chat", provider: "claude", value: "chat"},
			{name: "openai_compat_chat", provider: "openai-compatibility", value: "chat"},
			{name: "openai_compat_null", provider: "openai-compatibility", value: "null"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := "config-version: 8\napi-keys:\n  " + tc.provider + ":\n    - name: grp\n      base-url: https://example.invalid/v1\n      keys:\n        - api-key: sk-test\n          disable-image-generation: " + tc.value + "\n"
				if errValidate := ValidateV8Config([]byte(raw)); errValidate == nil {
					t.Fatalf("ValidateV8Config() = nil, want error for api-keys.%s[].keys[].disable-image-generation=%s", tc.provider, tc.value)
				}
				if _, errParse := ParseConfigBytes([]byte(raw)); errParse == nil {
					t.Fatalf("ParseConfigBytes() = nil, want error for api-keys.%s[].keys[].disable-image-generation=%s", tc.provider, tc.value)
				}
			})
		}
	})
}

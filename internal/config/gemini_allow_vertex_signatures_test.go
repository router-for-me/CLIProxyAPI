package config_test

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestGeminiAllowVertexSignaturesLegacyDecoding(t *testing.T) {
	const raw = `gemini-api-key:
  - api-key: key-default
    base-url: https://generativelanguage.googleapis.com
  - api-key: key-vertex-relay
    base-url: https://relay.example.com
    allow-vertex-signatures: true
interactions-api-key:
  - api-key: inter-default
  - api-key: inter-vertex-relay
    base-url: https://relay.example.com
    allow-vertex-signatures: true
`
	cfg, errParse := config.ParseConfigBytes([]byte(raw))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if len(cfg.GeminiKey) != 2 {
		t.Fatalf("len(GeminiKey) = %d, want 2", len(cfg.GeminiKey))
	}
	if cfg.GeminiKey[0].AllowVertexSignatures {
		t.Fatal("GeminiKey[0].AllowVertexSignatures = true, want default false")
	}
	if !cfg.GeminiKey[1].AllowVertexSignatures {
		t.Fatal("GeminiKey[1].AllowVertexSignatures = false, want true")
	}
	if len(cfg.InteractionsKey) != 2 {
		t.Fatalf("len(InteractionsKey) = %d, want 2", len(cfg.InteractionsKey))
	}
	if cfg.InteractionsKey[0].AllowVertexSignatures {
		t.Fatal("InteractionsKey[0].AllowVertexSignatures = true, want default false")
	}
	if !cfg.InteractionsKey[1].AllowVertexSignatures {
		t.Fatal("InteractionsKey[1].AllowVertexSignatures = false, want true")
	}
}

func TestGeminiAllowVertexSignaturesV8GroupAndKeyOverrides(t *testing.T) {
	for _, provider := range []string{"gemini", "interactions"} {
		t.Run(provider, func(t *testing.T) {
			raw := `config-version: 8
api-keys:
  ` + provider + `:
    - name: vertex-relay
      base-url: https://relay.example.com
      allow-vertex-signatures: true
      keys:
        - api-key: inherit-key
        - api-key: override-false
          allow-vertex-signatures: false
        - api-key: explicit-null
          allow-vertex-signatures: null
    - name: default-group
      base-url: https://generativelanguage.googleapis.com
      keys:
        - api-key: default-key
        - api-key: per-key-true
          allow-vertex-signatures: true
`
			if errValidate := config.ValidateV8Config([]byte(raw)); errValidate != nil {
				t.Fatalf("ValidateV8Config() error = %v", errValidate)
			}
			cfg, errParse := config.ParseConfigBytes([]byte(raw))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			entries := cfg.GeminiKey
			if provider == "interactions" {
				entries = cfg.InteractionsKey
			}
			if len(entries) != 5 {
				t.Fatalf("len(%s) = %d, want 5", provider, len(entries))
			}
			want := []bool{true, false, true, false, true}
			for i, expected := range want {
				if entries[i].AllowVertexSignatures != expected {
					t.Fatalf("%s[%d] (%s) AllowVertexSignatures = %v, want %v",
						provider, i, entries[i].APIKey, entries[i].AllowVertexSignatures, expected)
				}
			}
		})
	}
}

func TestGeminiAllowVertexSignaturesRejectedOnOtherV8Providers(t *testing.T) {
	const raw = `config-version: 8
api-keys:
  claude:
    - name: claude-1
      allow-vertex-signatures: true
      keys:
        - api-key: claude-key
`
	if errValidate := config.ValidateV8Config([]byte(raw)); errValidate == nil {
		t.Fatal("ValidateV8Config() succeeded for allow-vertex-signatures on claude group, want error")
	}
}

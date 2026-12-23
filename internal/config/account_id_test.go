package config

import (
	"strings"
	"testing"
)

func TestAPIKeyAccountIDParsingAndSanitization(t *testing.T) {
	raw := []byte(`claude-api-key:
  - api-key: sk-ant-1
    base-url: https://api.anthropic.com
    account-id: "  acct-claude  "
codex-api-key:
  - api-key: sk-codex-1
    base-url: https://api.openai.com
    account-id: "  acct-codex  "
xai-api-key:
  - api-key: sk-xai-1
    base-url: https://api.x.ai/v1
    account-id: "  acct-xai  "
meta-api-key:
  - api-key: sk-meta-1
    account-id: "  acct-meta  "
gemini-api-key:
  - api-key: sk-gem-1
    account-id: "  acct-gemini  "
interactions-api-key:
  - api-key: sk-int-1
    account-id: "  acct-interactions  "
vertex-api-key:
  - api-key: sk-vtx-1
    base-url: https://vertex.example.com
    account-id: "  acct-vertex  "
openai-compatibility:
  - name: openrouter
    base-url: https://openrouter.ai/api/v1
    account-id: "  acct-compat-group  "
    api-key-entries:
      - api-key: sk-or-1
      - api-key: sk-or-2
        account-id: "  acct-compat-key  "
`)

	cfg, errParse := ParseConfigBytes(raw)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}

	if got := cfg.ClaudeKey[0].AccountID; got != "acct-claude" {
		t.Errorf("ClaudeKey[0].AccountID = %q, want %q", got, "acct-claude")
	}
	if got := cfg.CodexKey[0].AccountID; got != "acct-codex" {
		t.Errorf("CodexKey[0].AccountID = %q, want %q", got, "acct-codex")
	}
	if got := cfg.XAIKey[0].AccountID; got != "acct-xai" {
		t.Errorf("XAIKey[0].AccountID = %q, want %q", got, "acct-xai")
	}
	if got := cfg.MetaKey[0].AccountID; got != "acct-meta" {
		t.Errorf("MetaKey[0].AccountID = %q, want %q", got, "acct-meta")
	}
	if got := cfg.GeminiKey[0].AccountID; got != "acct-gemini" {
		t.Errorf("GeminiKey[0].AccountID = %q, want %q", got, "acct-gemini")
	}
	if got := cfg.InteractionsKey[0].AccountID; got != "acct-interactions" {
		t.Errorf("InteractionsKey[0].AccountID = %q, want %q", got, "acct-interactions")
	}
	if got := cfg.VertexCompatAPIKey[0].AccountID; got != "acct-vertex" {
		t.Errorf("VertexCompatAPIKey[0].AccountID = %q, want %q", got, "acct-vertex")
	}
	if got := cfg.OpenAICompatibility[0].AccountID; got != "acct-compat-group" {
		t.Errorf("OpenAICompatibility[0].AccountID = %q, want %q", got, "acct-compat-group")
	}
	if got := cfg.OpenAICompatibility[0].APIKeyEntries[0].AccountID; got != "" {
		t.Errorf("OpenAICompatibility[0].APIKeyEntries[0].AccountID = %q, want empty", got)
	}
	if got := cfg.OpenAICompatibility[0].APIKeyEntries[1].AccountID; got != "acct-compat-key" {
		t.Errorf("OpenAICompatibility[0].APIKeyEntries[1].AccountID = %q, want %q", got, "acct-compat-key")
	}
}

func TestAPIKeyAccountIDV8GroupInheritanceAndOverride(t *testing.T) {
	raw := []byte(`api-keys:
  claude:
    - name: claude-group
      base-url: https://api.anthropic.com
      account-id: acct-shared
      keys:
        - api-key: sk-ant-1
        - api-key: sk-ant-2
          account-id: acct-override
  openai-compatibility:
    - name: openrouter
      base-url: https://openrouter.ai/api/v1
      account-id: acct-or-group
      keys:
        - api-key: sk-or-1
        - api-key: sk-or-2
          account-id: acct-or-override
`)

	cfg, errParse := ParseConfigBytes(raw)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if len(cfg.ClaudeKey) != 2 {
		t.Fatalf("len(ClaudeKey) = %d, want 2", len(cfg.ClaudeKey))
	}
	if cfg.ClaudeKey[0].AccountID != "acct-shared" {
		t.Errorf("ClaudeKey[0].AccountID = %q, want %q", cfg.ClaudeKey[0].AccountID, "acct-shared")
	}
	if cfg.ClaudeKey[1].AccountID != "acct-override" {
		t.Errorf("ClaudeKey[1].AccountID = %q, want %q", cfg.ClaudeKey[1].AccountID, "acct-override")
	}
	if len(cfg.OpenAICompatibility) != 1 || len(cfg.OpenAICompatibility[0].APIKeyEntries) != 2 {
		t.Fatalf("unexpected OpenAICompatibility layout: %#v", cfg.OpenAICompatibility)
	}
	if cfg.OpenAICompatibility[0].AccountID != "acct-or-group" {
		t.Errorf("OpenAICompatibility[0].AccountID = %q, want %q", cfg.OpenAICompatibility[0].AccountID, "acct-or-group")
	}
	if cfg.OpenAICompatibility[0].APIKeyEntries[1].AccountID != "acct-or-override" {
		t.Errorf("OpenAICompatibility[0].APIKeyEntries[1].AccountID = %q, want %q", cfg.OpenAICompatibility[0].APIKeyEntries[1].AccountID, "acct-or-override")
	}

	projected, _, errProject := NormalizeConfigLayout([]byte(`claude-api-key:
  - api-key: sk-ant-1
    base-url: https://api.anthropic.com
    account-id: acct-legacy
`), true)
	if errProject != nil {
		t.Fatalf("NormalizeConfigLayout() error = %v", errProject)
	}
	if !strings.Contains(string(projected), "account-id: acct-legacy") {
		t.Fatalf("projected v8 config missing account-id:\n%s", projected)
	}
}

func TestAPIKeyAccountIDDoesNotAffectDeduplication(t *testing.T) {
	cfg := &Config{
		GeminiKey: []GeminiKey{
			{APIKey: "sk-gem-dup", AccountID: "acct-1"},
			{APIKey: "sk-gem-dup", AccountID: "acct-2"},
		},
		VertexCompatAPIKey: []VertexCompatKey{
			{APIKey: "sk-vtx-dup", BaseURL: "https://vertex.example.com", AccountID: "acct-1"},
			{APIKey: "sk-vtx-dup", BaseURL: "https://vertex.example.com", AccountID: "acct-2"},
		},
	}
	cfg.SanitizeGeminiKeys()
	cfg.SanitizeVertexCompatKeys()

	if len(cfg.GeminiKey) != 1 {
		t.Errorf("len(GeminiKey) = %d, want 1 (account-id must not alter deduplication)", len(cfg.GeminiKey))
	}
	if len(cfg.VertexCompatAPIKey) != 1 {
		t.Errorf("len(VertexCompatAPIKey) = %d, want 1 (account-id must not alter deduplication)", len(cfg.VertexCompatAPIKey))
	}
}

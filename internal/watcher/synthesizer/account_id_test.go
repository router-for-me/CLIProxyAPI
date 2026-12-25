package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestConfigSynthesizer_AccountIDPreservesIdentityAcrossAllProviders(t *testing.T) {
	now := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	baseCfg := &config.Config{
		ClaudeKey: []config.ClaudeKey{
			{APIKey: "sk-ant-1", BaseURL: "https://api.anthropic.com"},
		},
		CodexKey: []config.CodexKey{
			{APIKey: "sk-codex-1", BaseURL: "https://api.openai.com"},
		},
		XAIKey: []config.CodexKey{
			{APIKey: "sk-xai-1", BaseURL: "https://api.x.ai/v1"},
		},
		MetaKey: []config.CodexKey{
			{APIKey: "sk-meta-1", BaseURL: "https://api.meta.ai/v1"},
		},
		GeminiKey: []config.GeminiKey{
			{APIKey: "sk-gem-1", BaseURL: "https://generativelanguage.googleapis.com"},
		},
		InteractionsKey: []config.GeminiKey{
			{APIKey: "sk-int-1", BaseURL: "https://generativelanguage.googleapis.com"},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{APIKey: "sk-vtx-1", BaseURL: "https://vertex.example.com"},
		},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:    "openrouter",
				BaseURL: "https://openrouter.ai/api/v1",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "sk-or-1"},
					{APIKey: "sk-or-2"},
				},
			},
			{
				Name:    "local-ollama",
				BaseURL: "http://127.0.0.1:11434/v1",
			},
		},
	}

	withAccountCfg := &config.Config{
		ClaudeKey: []config.ClaudeKey{
			{APIKey: "sk-ant-1", BaseURL: "https://api.anthropic.com", AccountID: "  acct-claude  "},
		},
		CodexKey: []config.CodexKey{
			{APIKey: "sk-codex-1", BaseURL: "https://api.openai.com", AccountID: "acct-codex"},
		},
		XAIKey: []config.CodexKey{
			{APIKey: "sk-xai-1", BaseURL: "https://api.x.ai/v1", AccountID: "acct-xai"},
		},
		MetaKey: []config.CodexKey{
			{APIKey: "sk-meta-1", BaseURL: "https://api.meta.ai/v1", AccountID: "acct-meta"},
		},
		GeminiKey: []config.GeminiKey{
			{APIKey: "sk-gem-1", BaseURL: "https://generativelanguage.googleapis.com", AccountID: "acct-gemini"},
		},
		InteractionsKey: []config.GeminiKey{
			{APIKey: "sk-int-1", BaseURL: "https://generativelanguage.googleapis.com", AccountID: "acct-interactions"},
		},
		VertexCompatAPIKey: []config.VertexCompatKey{
			{APIKey: "sk-vtx-1", BaseURL: "https://vertex.example.com", AccountID: "acct-vertex"},
		},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:      "openrouter",
				BaseURL:   "https://openrouter.ai/api/v1",
				AccountID: "acct-or-group",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "sk-or-1"},
					{APIKey: "sk-or-2", AccountID: "acct-or-key-2"},
				},
			},
			{
				Name:      "local-ollama",
				BaseURL:   "http://127.0.0.1:11434/v1",
				AccountID: "acct-ollama",
			},
		},
	}

	synth := NewConfigSynthesizer()
	baseAuths, errBase := synth.Synthesize(&SynthesisContext{
		Config:      baseCfg,
		Now:         now,
		IDGenerator: NewStableIDGenerator(),
	})
	if errBase != nil {
		t.Fatalf("Synthesize(base) error = %v", errBase)
	}
	withAccountAuths, errWith := synth.Synthesize(&SynthesisContext{
		Config:      withAccountCfg,
		Now:         now,
		IDGenerator: NewStableIDGenerator(),
	})
	if errWith != nil {
		t.Fatalf("Synthesize(withAccount) error = %v", errWith)
	}
	if len(baseAuths) != len(withAccountAuths) {
		t.Fatalf("len(withAccountAuths) = %d, want %d", len(withAccountAuths), len(baseAuths))
	}

	wantAccounts := []string{
		"acct-gemini",
		"acct-interactions",
		"acct-claude",
		"acct-codex",
		"acct-xai",
		"acct-meta",
		"acct-or-group",
		"acct-or-key-2",
		"acct-ollama",
		"acct-vertex",
	}
	if len(withAccountAuths) != len(wantAccounts) {
		t.Fatalf("synthesized count = %d, want %d", len(withAccountAuths), len(wantAccounts))
	}

	for i := range baseAuths {
		baseAuth := baseAuths[i]
		acctAuth := withAccountAuths[i]
		if acctAuth.ID != baseAuth.ID {
			t.Errorf("[%d] ID changed with account-id: got %q, want %q", i, acctAuth.ID, baseAuth.ID)
		}
		if acctAuth.EnsureIndex() != baseAuth.EnsureIndex() {
			t.Errorf("[%d] Index changed with account-id: got %q, want %q", i, acctAuth.EnsureIndex(), baseAuth.EnsureIndex())
		}
		if coreauth.AuthGrantFingerprint(acctAuth) != coreauth.AuthGrantFingerprint(baseAuth) {
			t.Errorf("[%d] AuthGrantFingerprint changed with account-id", i)
		}
		if acctAuth.Attributes["source"] != baseAuth.Attributes["source"] {
			t.Errorf("[%d] source attr changed with account-id: got %q, want %q", i, acctAuth.Attributes["source"], baseAuth.Attributes["source"])
		}
		if got := acctAuth.ConfiguredAccountID(); got != wantAccounts[i] {
			t.Errorf("[%d] ConfiguredAccountID() = %q, want %q", i, got, wantAccounts[i])
		}
		if _, collision := acctAuth.Attributes["account_id"]; collision {
			t.Errorf("[%d] Attributes[account_id] must not be set for configured API key", i)
		}
		if acctAuth.Metadata != nil {
			if _, collision := acctAuth.Metadata["account_id"]; collision {
				t.Errorf("[%d] Metadata[account_id] must not be set for configured API key", i)
			}
		}
	}
}

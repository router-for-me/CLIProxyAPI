package diff

import (
	"slices"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBuildConfigChangeDetailsReportsRedactedAccountIDChanges(t *testing.T) {
	oldCfg := &config.Config{
		ClaudeKey:          []config.ClaudeKey{{APIKey: "sk-ant-1", AccountID: "acct-claude-old"}},
		CodexKey:           []config.CodexKey{{APIKey: "sk-codex-1", BaseURL: "https://api.openai.com"}},
		XAIKey:             []config.CodexKey{{APIKey: "sk-xai-1", AccountID: "acct-xai-old"}},
		MetaKey:            []config.CodexKey{{APIKey: "sk-meta-1", AccountID: "acct-meta-old"}},
		GeminiKey:          []config.GeminiKey{{APIKey: "sk-gem-1", AccountID: "acct-gem-old"}},
		InteractionsKey:    []config.GeminiKey{{APIKey: "sk-int-1", AccountID: "acct-int-old"}},
		VertexCompatAPIKey: []config.VertexCompatKey{{APIKey: "sk-vtx-1", BaseURL: "https://vertex.example.com", AccountID: "acct-vtx-old"}},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:      "openrouter",
				BaseURL:   "https://openrouter.ai/api/v1",
				AccountID: "acct-or-group",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "sk-or-1", AccountID: "acct-or-old"},
				},
			},
		},
	}
	newCfg := &config.Config{
		ClaudeKey:          []config.ClaudeKey{{APIKey: "sk-ant-1", AccountID: "acct-claude-new"}},
		CodexKey:           []config.CodexKey{{APIKey: "sk-codex-1", BaseURL: "https://api.openai.com", AccountID: "acct-codex-new"}},
		XAIKey:             []config.CodexKey{{APIKey: "sk-xai-1", AccountID: "acct-xai-new"}},
		MetaKey:            []config.CodexKey{{APIKey: "sk-meta-1", AccountID: ""}},
		GeminiKey:          []config.GeminiKey{{APIKey: "sk-gem-1", AccountID: ""}},
		InteractionsKey:    []config.GeminiKey{{APIKey: "sk-int-1", AccountID: "acct-int-new"}},
		VertexCompatAPIKey: []config.VertexCompatKey{{APIKey: "sk-vtx-1", BaseURL: "https://vertex.example.com", AccountID: "acct-vtx-new"}},
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:      "openrouter",
				BaseURL:   "https://openrouter.ai/api/v1",
				AccountID: "acct-or-group",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{
					{APIKey: "sk-or-1", AccountID: "acct-or-new"},
				},
			},
		},
	}

	changes := BuildConfigChangeDetails(oldCfg, newCfg)
	for _, want := range []string{
		"claude[0].account-id: updated",
		"codex[0].account-id: updated",
		"xai[0].account-id: updated",
		"meta[0].account-id: updated",
		"gemini[0].account-id: updated",
		"interactions[0].account-id: updated",
		"vertex[0].account-id: updated",
	} {
		if !slices.Contains(changes, want) {
			t.Errorf("changes missing %q; got %v", want, changes)
		}
	}

	forbiddenSubstrings := []string{
		"sk-ant-1",
		"sk-codex-1",
		"sk-xai-1",
		"sk-meta-1",
		"sk-gem-1",
		"sk-int-1",
		"sk-vtx-1",
		"sk-or-1",
		"acct-claude-old",
		"acct-claude-new",
		"acct-codex-new",
		"acct-xai-old",
		"acct-xai-new",
		"acct-meta-old",
		"acct-gem-old",
		"acct-int-old",
		"acct-int-new",
		"acct-vtx-old",
		"acct-vtx-new",
		"acct-or-group",
		"acct-or-old",
		"acct-or-new",
	}

	foundCompat := false
	for _, line := range changes {
		if strings.Contains(line, "openrouter") && strings.Contains(line, "account-id updated") {
			foundCompat = true
		}
		for _, secret := range forbiddenSubstrings {
			if strings.Contains(line, secret) {
				t.Fatalf("config diff leaked raw value %q in line %q", secret, line)
			}
		}
	}
	if !foundCompat {
		t.Errorf("changes missing openai-compatibility account-id update; got %v", changes)
	}
}

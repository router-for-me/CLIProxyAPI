package synthesis

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestConfigCredentialsPreserveOrigins(t *testing.T) {
	cfg := &config.Config{
		GeminiKey: []config.GeminiKey{{}, {APIKey: "key1"}},
		OpenAICompatibility: []config.OpenAICompatibility{
			{Name: "ignored", Disabled: true, BaseURL: "https://disabled.invalid"},
			{Name: "claude", BaseURL: "https://gateway.invalid",
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "key2"}, {APIKey: "key3"}}},
			{Name: "anonymous", BaseURL: "https://anonymous.invalid"},
		},
	}
	rows, err := ConfigCredentials(cfg, time.Unix(1, 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		family          string
		index, keyIndex int
		key             string
	}{
		{"gemini", 1, -1, "key1"},
		{"openai-compatibility", 1, 0, "key2"},
		{"openai-compatibility", 1, 1, "key3"},
		{"openai-compatibility", 2, -1, ""},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d credentials, want %d", len(rows), len(want))
	}
	ids := make(map[string]bool)
	for i, expected := range want {
		row := rows[i]
		if row.Family != expected.family || row.Index != expected.index || row.KeyIndex != expected.keyIndex || row.Auth.Attributes["api_key"] != expected.key {
			t.Errorf("unexpected source for row %d: %s %d/%d", i, row.Family, row.Index, row.KeyIndex)
		}
		if row.Auth.ID == "" || ids[row.Auth.ID] {
			t.Errorf("missing or duplicate id at %d", i)
		}
		ids[row.Auth.ID] = true
	}
}

func TestConfigCredentialsValidateBeforeGeneration(t *testing.T) {
	weight := config.MaxCredentialWeight + 1
	cfg := &config.Config{GeminiKey: []config.GeminiKey{{APIKey: "key", Weight: &weight}}}
	if rows, err := ConfigCredentials(cfg, time.Now(), nil); err == nil || len(rows) != 0 {
		t.Fatal("invalid weight escaped credential validation")
	}
}

package diff

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestDiffConfigs_ClaudeCloakOptions(t *testing.T) {
	oldReminder := false
	newReminder := true
	oldCfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint:             "cli",
				SystemPromptPrefix:     "old",
				SystemPromptPrefixFile: "/tmp/old.txt",
				CacheTTL:               "1h",
				CallerSystemAsReminder: false,
			},
		},
		ClaudeKey: []config.ClaudeKey{
			{
				APIKey: "sk-ant-api03-1",
				Cloak: &config.CloakConfig{
					Entrypoint:             "cli",
					SystemPromptPrefix:     "k-old",
					SystemPromptPrefixFile: "/tmp/k-old.txt",
					CacheTTL:               "1h",
					CallerSystemAsReminder: &oldReminder,
				},
			},
		},
	}
	newCfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint:             "sdk-cli",
				SystemPromptPrefix:     "new prompt",
				SystemPromptPrefixFile: "/tmp/new.txt",
				CacheTTL:               "5m",
				CallerSystemAsReminder: true,
			},
		},
		ClaudeKey: []config.ClaudeKey{
			{
				APIKey: "sk-ant-api03-1",
				Cloak: &config.CloakConfig{
					Entrypoint:             "sdk-cli",
					SystemPromptPrefix:     "k-new prompt",
					SystemPromptPrefixFile: "/tmp/k-new.txt",
					CacheTTL:               "5m",
					CallerSystemAsReminder: &newReminder,
				},
			},
		},
	}

	joined := strings.Join(BuildConfigChangeDetails(oldCfg, newCfg), "\n")
	for _, want := range []string{
		"claude.cloak.entrypoint: cli -> sdk-cli",
		"claude.cloak.system-prompt-prefix: 3 bytes -> 10 bytes",
		"claude.cloak.system-prompt-prefix-file: /tmp/old.txt -> /tmp/new.txt",
		"claude[0].cloak.entrypoint: cli -> sdk-cli",
		"claude[0].cloak.system-prompt-prefix: 5 bytes -> 12 bytes",
		"claude.cloak.cache-ttl: 1h -> 5m",
		"claude.cloak.caller-system-as-reminder: false -> true",
		"claude[0].cloak.system-prompt-prefix-file: /tmp/k-old.txt -> /tmp/k-new.txt",
		"claude[0].cloak.cache-ttl: 1h -> 5m",
		"claude[0].cloak.caller-system-as-reminder: false -> true",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("BuildConfigChangeDetails() missing %q in:\n%s", want, joined)
		}
	}
}

func TestDiffConfigs_ClaudeUpstreamRequestCompression(t *testing.T) {
	oldCfg := &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: false}}
	newCfg := &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: true}}
	joined := strings.Join(BuildConfigChangeDetails(oldCfg, newCfg), "\n")
	if !strings.Contains(joined, "claude.upstream-request-compression: false -> true") {
		t.Fatalf("BuildConfigChangeDetails() missing compression diff in:\n%s", joined)
	}
}

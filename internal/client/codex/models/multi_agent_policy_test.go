package models

import (
	"fmt"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestCodexMultiAgentPolicyDiscardsUnverifiedTemplateProtocols(t *testing.T) {
	for _, inherited := range []any{nil, "v1", "v2", "v3", "future-version"} {
		t.Run(fmt.Sprint(inherited), func(t *testing.T) {
			entry := map[string]any{
				"multi_agent_version": inherited,
				"input_modalities":    []string{"text"},
			}
			applyCodexClientMultiAgentPolicy(entry, "never-before-seen-tool-model")
			if got := entry["multi_agent_version"]; got != "v1" {
				t.Fatalf("inherited %v became %v, want v1", inherited, got)
			}
		})
	}
}

func TestCodexMultiAgentPolicyOmitsNonConversationModels(t *testing.T) {
	for _, id := range []string{"gpt-image-1", "vendor/gpt-image-1", "image-only-model"} {
		t.Run(id, func(t *testing.T) {
			entry := map[string]any{
				"multi_agent_version": "v3",
				"input_modalities":    []string{"image"},
				"visibility":          "hide",
			}
			applyCodexClientMultiAgentPolicy(entry, id)
			if _, present := entry["multi_agent_version"]; present {
				t.Fatal("non-conversation model advertises a subagent protocol")
			}
		})
	}
}

func TestCodexCatalogMultiAgentPolicyCoversAllRoutesAndNewAliases(t *testing.T) {
	modelRegistry := registry.GetGlobalRegistry()
	const alias = "friendly-agent-alias"
	const clientID = "multi-agent-policy-alias-test"
	modelRegistry.RegisterClient(clientID, "custom-provider", []*registry.ModelInfo{{
		ID: alias, Object: "model", Type: "openai-compatibility",
		MetadataModelID: "gpt-5.5", SupportedInputModalities: []string{"text"},
	}})
	t.Cleanup(func() { modelRegistry.UnregisterClient(clientID) })

	for _, providers := range [][]string{
		nil, {"codex"}, {"claude"}, {"gemini"}, {"antigravity"},
		{"openai-compatibility"}, {"new-provider"}, {"codex", "new-provider"},
	} {
		for _, optimize := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/optimize=%t", providers, optimize), func(t *testing.T) {
				available := []map[string]any{
					{"id": "gpt-5.5"},
					{"id": "tenant/gpt-5.5"},
					{"id": "newly-discovered-model", "multi_agent_version": "v3"},
					{"id": alias},
				}
				response := BuildResponseForClient(available, func(string) []string { return providers }, optimize, "0.179.0")
				entries := response["models"].([]map[string]any)
				if len(entries) != len(available) {
					t.Fatalf("models = %d, want %d", len(entries), len(available))
				}
				for _, entry := range entries {
					if got := entry["multi_agent_version"]; got != "v1" {
						t.Errorf("%s with routes %v advertises %v, want v1", entry["slug"], providers, got)
					}
				}
			})
		}
	}
}

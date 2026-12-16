package registry

import (
	"slices"
	"testing"
)

func TestNanoBanana3ModelDefinitions(t *testing.T) {
	sections := []struct {
		name   string
		models []*ModelInfo
	}{
		{name: "gemini", models: GetGeminiModels()},
		{name: "vertex", models: GetGeminiVertexModels()},
		{name: "aistudio", models: GetAIStudioModels()},
	}

	wantLevels := []string{"minimal", "medium", "high"}
	for _, sec := range sections {
		t.Run(sec.name, func(t *testing.T) {
			var found *ModelInfo
			for _, m := range sec.models {
				if m != nil && m.ID == "gemini-nano-banana-3" {
					found = m
					break
				}
			}
			if found == nil {
				t.Fatalf("gemini-nano-banana-3 not found in %s catalog", sec.name)
			}
			if found.Name != "models/gemini-nano-banana-3" {
				t.Fatalf("Name = %q, want models/gemini-nano-banana-3", found.Name)
			}
			if found.InputTokenLimit != 131072 {
				t.Fatalf("InputTokenLimit = %d, want 131072", found.InputTokenLimit)
			}
			if found.OutputTokenLimit != 65536 {
				t.Fatalf("OutputTokenLimit = %d, want 65536", found.OutputTokenLimit)
			}
			if found.Thinking == nil || !slices.Equal(found.Thinking.Levels, wantLevels) {
				t.Fatalf("Thinking = %#v, want levels %v", found.Thinking, wantLevels)
			}
			if !slices.Contains(found.SupportedOutputModalities, "image") {
				t.Fatalf("SupportedOutputModalities = %v, want image included", found.SupportedOutputModalities)
			}
			if !slices.Contains(found.SupportedInputModalities, "video") {
				t.Fatalf("SupportedInputModalities = %v, want video included", found.SupportedInputModalities)
			}
			if found.NativeCapabilities == nil || found.NativeCapabilities.WebSearch == nil || !*found.NativeCapabilities.WebSearch {
				t.Fatalf("NativeCapabilities.WebSearch = %#v, want true", found.NativeCapabilities)
			}
		})
	}
}

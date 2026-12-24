package registry

import (
	"slices"
	"testing"
)

func TestNanoBanana3ModelDefinitions(t *testing.T) {
	sections := []struct {
		name                string
		models              []*ModelInfo
		wantName            string
		wantContextLength   int
		wantMaxCompletion   int
		wantInputLimit      int
		wantOutputLimit     int
		wantSupportsSearch  bool
		wantNativeWebSearch bool
	}{
		{name: "gemini", models: GetGeminiModels(), wantName: "models/gemini-nano-banana-3", wantInputLimit: 131072, wantOutputLimit: 65536, wantNativeWebSearch: true},
		{name: "vertex", models: GetGeminiVertexModels(), wantName: "models/gemini-nano-banana-3", wantInputLimit: 131072, wantOutputLimit: 65536, wantNativeWebSearch: true},
		{name: "aistudio", models: GetAIStudioModels(), wantName: "models/gemini-nano-banana-3", wantInputLimit: 131072, wantOutputLimit: 65536, wantNativeWebSearch: true},
		{name: "antigravity", models: GetAntigravityModels(), wantName: "gemini-nano-banana-3", wantContextLength: 131072, wantMaxCompletion: 65536},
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
			if found.Name != sec.wantName {
				t.Fatalf("Name = %q, want %q", found.Name, sec.wantName)
			}
			if sec.wantInputLimit > 0 && found.InputTokenLimit != sec.wantInputLimit {
				t.Fatalf("InputTokenLimit = %d, want %d", found.InputTokenLimit, sec.wantInputLimit)
			}
			if sec.wantOutputLimit > 0 && found.OutputTokenLimit != sec.wantOutputLimit {
				t.Fatalf("OutputTokenLimit = %d, want %d", found.OutputTokenLimit, sec.wantOutputLimit)
			}
			if sec.wantContextLength > 0 && found.ContextLength != sec.wantContextLength {
				t.Fatalf("ContextLength = %d, want %d", found.ContextLength, sec.wantContextLength)
			}
			if sec.wantMaxCompletion > 0 && found.MaxCompletionTokens != sec.wantMaxCompletion {
				t.Fatalf("MaxCompletionTokens = %d, want %d", found.MaxCompletionTokens, sec.wantMaxCompletion)
			}
			if found.SupportsWebSearch != sec.wantSupportsSearch {
				t.Fatalf("SupportsWebSearch = %v, want %v", found.SupportsWebSearch, sec.wantSupportsSearch)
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
			if sec.wantNativeWebSearch {
				if found.NativeCapabilities == nil || found.NativeCapabilities.WebSearch == nil || !*found.NativeCapabilities.WebSearch {
					t.Fatalf("NativeCapabilities.WebSearch = %#v, want true", found.NativeCapabilities)
				}
			} else if found.NativeCapabilities != nil && found.NativeCapabilities.WebSearch != nil {
				t.Fatalf("NativeCapabilities.WebSearch = %v, want unknown (nil)", *found.NativeCapabilities.WebSearch)
			}
		})
	}
}

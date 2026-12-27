package cliproxy

import (
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBuildGeminiConfigModelsInheritsStaticImageModalities_Issue9145(t *testing.T) {
	models := buildGeminiConfigModels(&config.GeminiKey{
		Models: []config.GeminiModel{
			{Name: "gemini-nano-banana-3", Alias: "gemini-nano-banana-3"},
			{Name: "gemini-nano-banana-3", Alias: "custom-nb3"},
		},
	})
	if len(models) != 2 {
		t.Fatalf("len(models) = %d, want 2", len(models))
	}
	for _, m := range models {
		if !slices.Contains(m.SupportedOutputModalities, "image") {
			t.Fatalf("model %q SupportedOutputModalities = %v, want image included", m.ID, m.SupportedOutputModalities)
		}
		if !slices.Contains(m.SupportedInputModalities, "image") {
			t.Fatalf("model %q SupportedInputModalities = %v, want image included", m.ID, m.SupportedInputModalities)
		}
	}
}

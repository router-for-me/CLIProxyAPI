package cliproxy

import (
	"reflect"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// TestBuildGeminiConfigModelsKeepsNativeGenerationMethods guards the native capability
// metadata when an API-key config supplies an explicit models list: configured entries
// otherwise lose SupportedGenerationMethods and the catalog advertises them as
// generateContent only.
func TestBuildGeminiConfigModelsKeepsNativeGenerationMethods(t *testing.T) {
	models := buildGeminiConfigModels(&config.GeminiKey{Models: []config.GeminiModel{
		{Name: "gemini-embedding-001"},
		{Name: "gemini-embedding-2"},
		{Name: "gemini-decision-1"},
	}})
	if len(models) != 3 {
		t.Fatalf("got %d configured models, want 3", len(models))
	}
	want := map[string][]string{
		"gemini-embedding-001": {"embedContent", "batchEmbedContents"},
		"gemini-embedding-2":   {"embedContent", "batchEmbedContents"},
		"gemini-decision-1":    {"decisions"},
	}
	for _, info := range models {
		expected, ok := want[info.ID]
		if !ok {
			continue
		}
		if !reflect.DeepEqual(info.SupportedGenerationMethods, expected) {
			t.Errorf("%s supportedGenerationMethods = %v, want %v", info.ID, info.SupportedGenerationMethods, expected)
		}
	}
}

// TestBuildGeminiConfigModelsKeepsChatMethods guards single-model Gemini responses:
// GeminiGetHandler serves the registry map without the list endpoint's generateContent
// fallback, so configured chat models must retain the static catalog methods.
func TestBuildGeminiConfigModelsKeepsChatMethods(t *testing.T) {
	models := buildGeminiConfigModels(&config.GeminiKey{Models: []config.GeminiModel{
		{Name: "gemini-2.5-pro"},
		{Name: "gemini-2.5-pro", Alias: "gemini-custom-alias"},
	}})
	want := []string{"generateContent", "countTokens", "createCachedContent", "batchGenerateContent"}
	for _, info := range models {
		if !reflect.DeepEqual(info.SupportedGenerationMethods, want) {
			t.Errorf("%s supportedGenerationMethods = %v, want %v", info.ID, info.SupportedGenerationMethods, want)
		}
	}
}

func TestNativeModelGenerationMethods(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   []string
		want []string
	}{
		{name: "embedding", in: []string{"embedContent", "batchEmbedContents"}, want: []string{"embedContent", "batchEmbedContents"}},
		{name: "decisions", in: []string{"decisions"}, want: []string{"decisions"}},
		{name: "chat only", in: []string{"generateContent", "countTokens"}},
		{name: "mixed", in: []string{"generateContent", "embedContent"}, want: []string{"embedContent"}},
		{name: "empty"},
		{name: "padded", in: []string{"  decisions  "}, want: []string{"decisions"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registry.NativeModelGenerationMethods(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("registry.NativeModelGenerationMethods(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// TestBuildGeminiConfigModelsNormalizesResourceFormNames guards alias entries whose
// configured upstream name uses the Google resource form: the static catalog is keyed
// by bare IDs, so the metadata copy must normalize the name first.
func TestBuildGeminiConfigModelsNormalizesResourceFormNames(t *testing.T) {
	models := buildGeminiConfigModels(&config.GeminiKey{Models: []config.GeminiModel{
		{Name: "models/gemini-embedding-001", Alias: "embed"},
		{Name: "models/gemini-decision-1", Alias: "decide"},
	}})
	want := map[string][]string{
		"embed":  {"embedContent", "batchEmbedContents"},
		"decide": {"decisions"},
	}
	for _, info := range models {
		expected, ok := want[info.ID]
		if !ok {
			t.Fatalf("unexpected configured model %q", info.ID)
		}
		if !reflect.DeepEqual(info.SupportedGenerationMethods, expected) {
			t.Errorf("%s supportedGenerationMethods = %v, want %v", info.ID, info.SupportedGenerationMethods, expected)
		}
	}
}

func TestNormalizeConfiguredModelResourceName(t *testing.T) {
	for _, tt := range []struct {
		name    string
		model   string
		channel string
		want    string
	}{
		{name: "gemini resource form", model: "models/gemini-embedding-001", channel: "gemini", want: "gemini-embedding-001"},
		{name: "aistudio resource form", model: "models/gemini-embedding-2", channel: "aistudio", want: "gemini-embedding-2"},
		{name: "vertex resource form", model: "models/gemini-decision-1", channel: "vertex", want: "gemini-decision-1"},
		{name: "bare gemini id", model: "gemini-2.5-pro", channel: "gemini", want: "gemini-2.5-pro"},
		{name: "claude name left untouched", model: "models/claude-sonnet-4-5", channel: "claude", want: "models/claude-sonnet-4-5"},
		{name: "padded name", model: "  models/gemini-embedding-001  ", channel: "gemini", want: "gemini-embedding-001"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeConfiguredModelResourceName(tt.model, tt.channel); got != tt.want {
				t.Fatalf("normalizeConfiguredModelResourceName(%q, %q) = %q, want %q", tt.model, tt.channel, got, tt.want)
			}
		})
	}
}

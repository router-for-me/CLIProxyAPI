package cliproxy

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestBuildOpenAICompatibilityConfigModels_InputModalities(t *testing.T) {
	compat := &config.OpenAICompatibility{
		Name: "mimo",
		Models: []config.OpenAICompatibilityModel{
			{
				Name:            "upstream-vision",
				Alias:           "mimo-v2.5-pro",
				DisplayName:     "Mimo Vision",
				InputModalities: []string{"TEXT", "image", "image"},
			},
			{
				Name:  "upstream-image",
				Alias: "compat-image",
				Image: true,
			},
		},
	}

	models := buildOpenAICompatibilityConfigModels(compat)
	if len(models) != 2 {
		t.Fatalf("model count = %d, want 2", len(models))
	}

	var vision *ModelInfo
	var imageModel *ModelInfo
	for _, model := range models {
		if model == nil {
			continue
		}
		switch model.ID {
		case "mimo-v2.5-pro":
			vision = model
		case "compat-image":
			imageModel = model
		}
	}
	if vision == nil {
		t.Fatal("expected vision model")
	}
	if vision.DisplayName != "Mimo Vision" {
		t.Fatalf("DisplayName = %q, want Mimo Vision", vision.DisplayName)
	}
	if got := joinModalities(vision.SupportedInputModalities); got != "text,image" {
		t.Fatalf("SupportedInputModalities = %q, want text,image", got)
	}
	if imageModel == nil {
		t.Fatal("expected image model")
	}
	if imageModel.DisplayName != "compat-image" {
		t.Fatalf("image DisplayName = %q, want compat-image", imageModel.DisplayName)
	}
	if imageModel.Type != registry.OpenAIImageModelType {
		t.Fatalf("image model type = %q, want %q", imageModel.Type, registry.OpenAIImageModelType)
	}
	if len(imageModel.SupportedInputModalities) != 0 {
		t.Fatalf("image model input modalities = %+v, want none", imageModel.SupportedInputModalities)
	}
}

func joinModalities(modalities []string) string {
	if len(modalities) == 0 {
		return ""
	}
	out := modalities[0]
	for i := 1; i < len(modalities); i++ {
		out += "," + modalities[i]
	}
	return out
}

func TestBuildOpenAICompatibilityConfigModelsInheritsCatalogContextLength(t *testing.T) {
	compat := &config.OpenAICompatibility{
		Name: "openrouter",
		Models: []config.OpenAICompatibilityModel{
			{Name: "meta/muse-ember-1.1:free"},
			{Name: "meta/muse-ember-1.1:free", Alias: "ember-clamped", MaxContextLength: 131072},
			{Name: "meta/unknown-model-9:free", Alias: "unknown-compat"},
		},
	}

	models := buildOpenAICompatibilityConfigModels(compat)
	if len(models) != 3 {
		t.Fatalf("model count = %d, want 3", len(models))
	}
	byID := make(map[string]*ModelInfo, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}

	ember := byID["meta/muse-ember-1.1:free"]
	if ember == nil {
		t.Fatal("expected inherited Ember model")
	}
	if ember.ContextLength != 1048576 {
		t.Fatalf("Ember ContextLength = %d, want catalog 1048576", ember.ContextLength)
	}
	if ember.MaxContextLength != 0 {
		t.Fatalf("Ember MaxContextLength = %d, want 0 (no explicit override)", ember.MaxContextLength)
	}
	if ember.Thinking == nil || len(ember.Thinking.Levels) != 6 {
		t.Fatalf("Ember Thinking = %+v, want catalog levels", ember.Thinking)
	}

	clamped := byID["ember-clamped"]
	if clamped == nil || clamped.ContextLength != 131072 || clamped.MaxContextLength != 131072 {
		t.Fatalf("explicit override = %+v, want ContextLength/MaxContextLength 131072", clamped)
	}

	unknown := byID["unknown-compat"]
	if unknown == nil || unknown.ContextLength != 0 {
		t.Fatalf("unknown model = %+v, want ContextLength 0", unknown)
	}
	if unknown.Thinking == nil || len(unknown.Thinking.Levels) != 3 {
		t.Fatalf("unknown model Thinking = %+v, want low/medium/high default", unknown.Thinking)
	}
}

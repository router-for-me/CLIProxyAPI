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

func TestBuildOpenAICompatibilityConfigModels_Unlisted(t *testing.T) {
	compat := &config.OpenAICompatibility{
		Name: "siliconflow",
		Models: []config.OpenAICompatibilityModel{
			{Name: "BAAI/bge-m3", Alias: "bge-m3-free", Unlisted: true},
			{Name: "upstream-chat", Alias: "chat"},
			{Name: "upstream-image", Alias: "img-hidden", Image: true, Unlisted: true},
			{Name: "upstream-image-2", Alias: "img-shown", Image: true},
		},
	}
	byID := map[string]*ModelInfo{}
	for _, model := range buildOpenAICompatibilityConfigModels(compat) {
		byID[model.ID] = model
	}
	want := map[string]bool{"bge-m3-free": true, "chat": false, "img-hidden": true, "img-shown": false}
	for id, unlisted := range want {
		model := byID[id]
		if model == nil {
			t.Fatalf("model %q missing", id)
		}
		if model.Unlisted != unlisted {
			t.Fatalf("%s Unlisted = %t, want %t", id, model.Unlisted, unlisted)
		}
	}
	if byID["img-hidden"].Type != registry.OpenAIImageModelType || byID["bge-m3-free"].Type != "openai-compatibility" {
		t.Fatalf("unlisted must not alter model type: %q / %q", byID["img-hidden"].Type, byID["bge-m3-free"].Type)
	}
}

func TestApplyModelPrefixesPreservesUnlisted(t *testing.T) {
	models := []*ModelInfo{
		{ID: "bge-m3-free", Unlisted: true},
		{ID: "chat"},
	}
	for _, force := range []bool{false, true} {
		out := applyModelPrefixes(models, "team", force)
		seen := 0
		for _, model := range out {
			want := model.ID == "bge-m3-free" || model.ID == "team/bge-m3-free"
			if model.Unlisted != want {
				t.Fatalf("force=%t model %q Unlisted = %t, want %t", force, model.ID, model.Unlisted, want)
			}
			if want {
				seen++
			}
		}
		if (!force && seen != 2) || (force && seen != 1) {
			t.Fatalf("force=%t unlisted routes seen = %d", force, seen)
		}
	}
}

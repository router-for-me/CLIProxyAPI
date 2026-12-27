package cliproxy

import (
	"slices"
	"testing"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestFilterAntigravityModelsNilCatalogPreservesModels(t *testing.T) {
	models := []*ModelInfo{
		{ID: "gemini-3-flash"},
		{ID: "gemini-3.1-flash-lite"},
	}

	filtered := filterAntigravityModels(models, antigravityModelCapabilityHints{})
	if len(filtered) != len(models) {
		t.Fatalf("nil catalog filtered %d of %d models", len(models)-len(filtered), len(models))
	}

	for i := range models {
		if filtered[i] != models[i] {
			t.Fatalf("model %d changed when catalog was unknown", i)
		}
	}
}

func TestFilterAntigravityModelsEmptyCatalogFiltersModels(t *testing.T) {
	models := []*ModelInfo{{ID: "gemini-3-flash"}}

	filtered := filterAntigravityModels(models, antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{},
	})
	if len(filtered) != 0 {
		t.Fatalf("empty known catalog preserved %d models", len(filtered))
	}
}

func TestAntigravityNanoBanana3StaticMetadataPreservedWhenLiveDescriptorSparse(t *testing.T) {
	svc := &Service{cfg: &config.Config{}}
	auth := &coreauth.Auth{ID: "ag-nb3-sparse", Provider: "antigravity"}

	models := svc.antigravityModelsForHintsWithConfig(auth, antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-nano-banana-3": {},
		},
		catalogModels: map[string]sdkauth.AntigravityCatalogModel{
			"gemini-nano-banana-3": {},
		},
	}, &config.Config{})

	var found *ModelInfo
	for _, m := range models {
		if m != nil && m.ID == "gemini-nano-banana-3" {
			found = m
			break
		}
	}
	if found == nil {
		t.Fatal("gemini-nano-banana-3 not registered when authorized in live catalog")
	}
	wantLevels := []string{"minimal", "medium", "high"}
	if found.Thinking == nil || !slices.Equal(found.Thinking.Levels, wantLevels) {
		t.Fatalf("Thinking = %#v, want levels %v", found.Thinking, wantLevels)
	}
	if !slices.Contains(found.SupportedOutputModalities, "image") {
		t.Fatalf("SupportedOutputModalities = %v, want image included", found.SupportedOutputModalities)
	}
	if found.SupportsWebSearch {
		t.Fatal("SupportsWebSearch = true when absent from live WebSearchModelIDs, want false")
	}
	if found.NativeCapabilities != nil && found.NativeCapabilities.WebSearch != nil {
		t.Fatalf("NativeCapabilities.WebSearch = %v, want unknown (nil)", *found.NativeCapabilities.WebSearch)
	}

	withWebSearch := svc.antigravityModelsForHintsWithConfig(auth, antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-nano-banana-3": {},
		},
		WebSearchModelIDs: map[string]struct{}{
			"gemini-nano-banana-3": {},
		},
	}, &config.Config{})
	var foundWS *ModelInfo
	for _, m := range withWebSearch {
		if m != nil && m.ID == "gemini-nano-banana-3" {
			foundWS = m
			break
		}
	}
	if foundWS == nil || !foundWS.SupportsWebSearch {
		t.Fatalf("gemini-nano-banana-3 with live WebSearchModelIDs = %+v, want SupportsWebSearch=true", foundWS)
	}

	unlisted := svc.antigravityModelsForHintsWithConfig(auth, antigravityModelCapabilityHints{
		ModelIDs: map[string]struct{}{
			"gemini-3-flash": {},
		},
	}, &config.Config{})
	for _, m := range unlisted {
		if m != nil && m.ID == "gemini-nano-banana-3" {
			t.Fatal("gemini-nano-banana-3 must not be exposed when absent from live ModelIDs")
		}
	}
}

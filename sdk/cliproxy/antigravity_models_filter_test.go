package cliproxy

import (
	"reflect"
	"testing"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
)

func TestFilterAntigravityModelsNilCatalogPreservesModels(t *testing.T) {
	models := []*ModelInfo{
		{ID: "gemini-3-flash"},
		{ID: "gemini-3.1-flash-lite"},
	}

	filtered, _ := publication.BuildAntigravityCatalog(models, sdkauth.AntigravityModelCapabilityHints{}, publication.AntigravityOptions{})
	if len(filtered) != len(models) {
		t.Fatalf("nil catalog filtered %d of %d models", len(models)-len(filtered), len(models))
	}

	for i := range models {
		if !reflect.DeepEqual(filtered[i], models[i]) || filtered[i] == models[i] {
			t.Fatalf("model %d changed when catalog was unknown", i)
		}
	}
}

func TestFilterAntigravityModelsEmptyCatalogFiltersModels(t *testing.T) {
	models := []*ModelInfo{{ID: "gemini-3-flash"}}

	filtered, _ := publication.BuildAntigravityCatalog(models, sdkauth.AntigravityModelCapabilityHints{ModelIDs: map[string]struct{}{}}, publication.AntigravityOptions{})
	if len(filtered) != 0 {
		t.Fatalf("empty known catalog preserved %d models", len(filtered))
	}
}

package cliproxy

import (
	"slices"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAntigravityHydrogenBaseAlias(t *testing.T) {
	cfg := &config.Config{}
	svc := &Service{cfg: cfg}
	auth := antigravityTestAuth("hydrogen-base-alias", "http://127.0.0.1:1")
	hints := antigravityModelCapabilityHints{ModelIDs: map[string]struct{}{antigravityHydrogenCatalogID: {}}}
	models := svc.antigravityModelsForHints(auth, hints)
	getModel := func(models []*ModelInfo, id string) *ModelInfo {
		for _, model := range models {
			if model.ID == id {
				return model
			}
		}
		return nil
	}
	base := getModel(models, antigravityHydrogenBaseID)
	if base == nil || base.Thinking == nil || !slices.Contains(base.Thinking.Levels, "low") ||
		!slices.Contains(base.Thinking.Levels, "xhigh") || !base.SupportsWebSearch {
		t.Fatalf("base model lost Hydrogen capabilities: %+v", base)
	}
	if getModel(models, antigravityHydrogenCatalogID) == nil {
		t.Fatal("legacy Hydrogen ID was removed")
	}
	if models := svc.antigravityModelsForHints(auth, antigravityModelCapabilityHints{ModelIDs: map[string]struct{}{}}); len(models) != 0 {
		t.Fatal("Hydrogen was published for a credential without access")
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetOAuthModelAlias(runtimeOAuthModelAliases(cfg))
	for _, effort := range []string{"(low)", "(xhigh)", ""} {
		request := antigravityHydrogenBaseID + effort
		if got := manager.ResolveExecutionModel(auth, request); got != antigravityHydrogenCatalogID+effort {
			t.Errorf("ResolveExecutionModel(%q) = %q", request, got)
		}
	}
}

func TestAntigravityHydrogenBaseAliasPreservesConfig(t *testing.T) {
	for _, entry := range []config.OAuthModelAlias{
		{Name: antigravityHydrogenCatalogID, Alias: "my-hydrogen"},
		{Name: "my-model", Alias: antigravityHydrogenBaseID},
	} {
		cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"antigravity": {entry}}}
		if got := runtimeOAuthModelAliases(cfg)["antigravity"]; len(got) != 1 || got[0] != entry {
			t.Fatalf("configured alias was overridden: %+v", got)
		}
	}
}

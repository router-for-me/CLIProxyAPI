package publication_test

import (
	"slices"
	"testing"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestClaudeNativeToolSearch(t *testing.T) {
	for _, tc := range []struct {
		model, base, optIn string
		configured, want   bool
	}{
		{"claude-sonnet-4-6", "", "", false, true},
		{"custom", "https://API.ANTHROPIC.COM:443/v1", "", false, true},
		{"custom", "https://user@api.anthropic.com", "", false, false},
		{"custom", "https://api.anthropic.com:444", "", false, false},
		{"custom", "https://proxy.invalid", " TRUE ", false, true},
		{"custom", "https://proxy.invalid", "", true, true},
		{"acct/claude-opus-4-1[1m](high)", "https://proxy.invalid", "true", true, false},
	} {
		attrs := map[string]string{"base_url": tc.base, "native_tool_search": tc.optIn}
		if got := publication.ClaudeNativeToolSearchSupported(attrs, tc.model, tc.configured); got != tc.want {
			t.Errorf("%s %s: got %v", tc.model, tc.base, got)
		}
	}
}

func TestRouteCopiesAndSourceSettings(t *testing.T) {
	raw := pluginapi.ModelInfo{ID: "native", Name: "models/native", SupportsDecisions: true, Thinking: &pluginapi.ThinkingSupport{Levels: []string{"high"}}}
	model := metadata.FromPluginModel(raw)
	model.SourceModelID = "provider/source"
	enabled := true
	model.NativeCapabilities = &metadata.NativeCapabilities{ToolSearch: &enabled}
	model.Thinking.Modes = []string{"auto"}
	routes := publication.ApplyOAuthAliases([]config.OAuthModelAlias{{Name: "native", Alias: "alias"}}, []*metadata.ModelInfo{model})
	if len(routes) != 1 || routes[0].OAuthAliasSource != "native" || routes[0].Name != "models/alias" {
		t.Fatalf("alias: %+v", routes)
	}
	prefixed := publication.ApplyModelPrefixes(routes, "team", true)
	if len(prefixed) != 1 || prefixed[0].Name != "models/team/alias" {
		t.Fatal("missing prefixed route")
	}
	*prefixed[0].NativeCapabilities.ToolSearch = false
	prefixed[0].Thinking.Modes[0] = "off"
	routes[0].Thinking.Levels[0] = "low"
	if !*routes[0].NativeCapabilities.ToolSearch || routes[0].Thinking.Modes[0] != "auto" || model.Thinking.Levels[0] != "high" || raw.Thinking.Levels[0] != "high" {
		t.Fatal("mutable capabilities shared between routes")
	}
	if len(publication.ApplyExcludedModels(prefixed, []string{" PROVIDER/* "})) != 0 {
		t.Fatal("source exclusion ignored")
	}
	settings := []config.OAuthModelSetting{{Name: "provider/source", MaxContextLength: 8192}}
	adjusted := publication.ApplyOAuthSettings(settings, prefixed)
	if adjusted[0].MaxContextLength != 8192 || adjusted[0].ContextLength != 8192 || prefixed[0].ContextLength != 0 {
		t.Fatal("source setting did not produce an independent override")
	}
	if !metadata.ToPluginModel(adjusted[0]).SupportsDecisions {
		t.Fatal("plugin decisions declaration lost")
	}
}

func TestVertexPublication(t *testing.T) {
	yes, no := true, false
	credential := &config.VertexCompatKey{OpenAPI: &no, Models: []config.VertexCompatModel{{Name: "partner/foo", Alias: "public", OpenAPI: &yes}}}
	models := []*metadata.ModelInfo{{ID: "public"}}
	publication.ApplyVertexCapabilities(models, credential)
	if models[0].OwnedBy != "partner" || models[0].Thinking == nil || !slices.Equal(models[0].Thinking.Levels, []string{"low", "medium", "high"}) {
		t.Fatal("model opt-in did not override credential")
	}
	preset := &metadata.ThinkingSupport{Levels: []string{"max"}}
	expanded := publication.AppendVertexServiceAccountModels(models, map[string]string{"openapi_models": "PUBLIC, a/x"}, map[string]any{
		"models": []any{map[string]any{"name": "A/X"}, "b/y"},
	}, []config.OAuthModelAlias{{Name: "c/z"}}, 123, func(name string) *metadata.ThinkingSupport {
		if name == "a/x" {
			return preset
		}
		return nil
	})
	if len(expanded) != 4 || expanded[1].ID != "a/x" || expanded[2].ID != "b/y" || expanded[3].OwnedBy != "c" || expanded[3].Created != 123 {
		t.Fatalf("expanded: %+v", expanded)
	}
	expanded[1].Thinking.Levels[0] = "high"
	if preset.Levels[0] != "max" {
		t.Fatal("modified host preset")
	}
}

func TestAntigravityDeprecatedOrchestratorUsesTargetGrant(t *testing.T) {
	const oldID = sdkauth.AntigravityOrchestratorProModelID
	const target = "gemini-4-hydrogen-high"
	hints, ok := sdkauth.ParseAntigravityModelCapabilityHints([]byte(`{
		"models": {"gemini-4-hydrogen-high": {"description": "Supported replacement"}},
		"deprecatedModelIds": {"gemini-pro-orchestrator": {"newModelId": "gemini-4-hydrogen-high"}}
	}`))
	if !ok {
		t.Fatal("invalid catalog")
	}
	for _, tc := range []struct {
		name          string
		business      bool
		missingGrant  bool
		blocked       string
		excluded      []string
		wantPublic    bool
		wantCandidate bool
	}{
		{name: "consumer", wantPublic: true, wantCandidate: true},
		{name: "business", business: true, wantPublic: true, wantCandidate: true},
		{name: "ungranted static target", business: true, missingGrant: true},
		{name: "disabled alias", blocked: oldID},
		{name: "disabled target", blocked: target},
		{name: "excluded alias", excluded: []string{oldID}, wantCandidate: true},
		{name: "excluded target", excluded: []string{target}, wantCandidate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := hints.Clone()
			var static []*metadata.ModelInfo
			if tc.missingGrant {
				delete(catalog.ModelIDs, target)
				static = []*metadata.ModelInfo{{ID: target}}
			}
			if tc.blocked != "" {
				catalog.UnavailableModelIDs = map[string]struct{}{tc.blocked: {}}
			}
			public, candidates := publication.BuildAntigravityCatalog(static, catalog, publication.AntigravityOptions{
				Business: tc.business, Excluded: tc.excluded,
			})
			isAlias := func(m *metadata.ModelInfo) bool {
				if m.ID == oldID && m.SourceModelID != target {
					t.Errorf("alias target = %q, want %q", m.SourceModelID, target)
				}
				return m.ID == oldID
			}
			if got := slices.ContainsFunc(public, isAlias); got != tc.wantPublic {
				t.Errorf("public alias = %v, want %v", got, tc.wantPublic)
			}
			if got := slices.ContainsFunc(candidates, isAlias); got != tc.wantCandidate {
				t.Errorf("candidate alias = %v, want %v", got, tc.wantCandidate)
			}
		})
	}
}

func TestAntigravityStaticAndDeprecatedRoutesWithoutLiveDescriptors(t *testing.T) {
	const id = sdkauth.AntigravityOrchestratorProModelID
	static := []*metadata.ModelInfo{{ID: id}}
	const endpoint = sdkauth.AntigravityModelBaseURLDaily
	persisted := sdkauth.BuildPersistedAntigravityCapabilityHints("project", endpoint, sdkauth.AntigravityModelCapabilityHints{
		ModelIDs:                map[string]struct{}{id: {}},
		CatalogModels:           map[string]sdkauth.AntigravityCatalogModel{id: {}},
		DeprecatedModelReroutes: map[string]string{"old-model": id},
	})
	hints, ok := sdkauth.ParsePersistedAntigravityCapabilityHints(map[string]any{sdkauth.AntigravityPersistedHintsMetaKey: persisted}, "project", endpoint)
	if !ok || len(hints.CatalogModels) != 0 {
		t.Fatal("expected persisted model IDs without live descriptors")
	}
	public, candidates := publication.BuildAntigravityCatalog(static, hints, publication.AntigravityOptions{Business: true})
	for _, models := range [][]*metadata.ModelInfo{public, candidates} {
		if len(models) != 2 || models[0].ID != id || models[1].ID != "old-model" || models[1].SourceModelID != id {
			t.Fatalf("lost static or deprecated model on cold start: %+v", models)
		}
	}
	public, candidates = publication.BuildAntigravityCatalog(static, hints, publication.AntigravityOptions{})
	if len(public)+len(candidates) != 0 {
		t.Fatal("consumer published a business-only model")
	}
	unknown, _ := publication.BuildAntigravityCatalog(static, sdkauth.AntigravityModelCapabilityHints{}, publication.AntigravityOptions{Business: true})
	if len(unknown) != 0 {
		t.Fatal("business-only model published without an upstream grant")
	}
	hints.UnavailableModelIDs = map[string]struct{}{id: {}}
	public, candidates = publication.BuildAntigravityCatalog(static, hints, publication.AntigravityOptions{Business: true})
	if len(public)+len(candidates) != 0 {
		t.Fatal("unavailable target published directly or through a deprecated route")
	}
}

func TestAntigravityCatalogIsolation(t *testing.T) {
	const family = "gemini-4-neon"
	const low = family + "-low"
	const high = family + "-high"
	const blocked = family + "-max"
	hints := sdkauth.AntigravityModelCapabilityHints{
		ModelIDs:            map[string]struct{}{low: {}, high: {}, blocked: {}},
		CatalogModels:       map[string]sdkauth.AntigravityCatalogModel{low: {}, high: {}, blocked: {}},
		UnavailableModelIDs: map[string]struct{}{blocked: {}},
		ThinkingGroups:      map[string]map[string]int{family: {"low": 1, "high": 1, "max": 1}},
		ThinkingWebSearch:   map[string]bool{high: false},
		WebSearchModelIDs:   map[string]struct{}{high: {}},
	}
	static := []*metadata.ModelInfo{{ID: family, SupportsWebSearch: true}}
	public, candidates := publication.BuildAntigravityCatalog(static, hints, publication.AntigravityOptions{Excluded: []string{high}})
	find := func(ms []*metadata.ModelInfo, id string) *metadata.ModelInfo {
		for _, m := range ms {
			if m.ID == id {
				return m
			}
		}
		return nil
	}
	if len(public) != 2 || len(candidates) != 3 || find(public, high) != nil || find(candidates, blocked) != nil {
		t.Fatal("exclusions leaked across catalogs")
	}
	p, c := find(public, family), find(candidates, family)
	if p == nil || c == nil || p.Thinking == nil || c.Thinking == nil || !slices.Equal(p.Thinking.Levels, []string{"low"}) || !slices.Equal(c.Thinking.Levels, []string{"low", "high"}) {
		t.Fatal("family not derived from eligible variants")
	}
	if !find(public, low).SupportsWebSearch || find(candidates, high).SupportsWebSearch {
		t.Fatal("group inheritance overrode explicit false")
	}
	p.Thinking.Levels[0] = "changed"
	if c.Thinking.Levels[0] != "low" || static[0].Thinking != nil {
		t.Fatal("model snapshots share mutable data")
	}
	aliased, _ := publication.BuildAntigravityCatalog(nil, hints, publication.AntigravityOptions{Aliases: []config.OAuthModelAlias{{Name: high, Alias: family}}})
	if a := find(aliased, family); a == nil || a.OAuthAliasSource != high || find(aliased, low).SupportsWebSearch {
		t.Fatal("alias shadowed or host static model leaked")
	}
}

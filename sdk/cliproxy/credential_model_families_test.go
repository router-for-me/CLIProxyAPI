package cliproxy

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	management "github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// Exercise the actual registration transforms, publication fences, and HTTP projection. No transport.
func TestCredentialModelFamilies(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	cfg := &config.Config{}
	cfg.ForceModelPrefix = true
	manager := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: cfg, coreManager: manager}
	reg := registry.GetGlobalRegistry()
	handler := management.NewHandlerWithoutConfigFilePath(cfg, manager)
	handler.SetCredentialModelMetadataReader(s.credentialModelMetadata)
	listing := func(id string) ojson.Result {
		t.Helper()
		r := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(r)
		c.Request = httptest.NewRequest("GET", "/v8/management/credentials/models?name="+id, nil)
		handler.GetCredentialModelsV8(c)
		if r.Code != 200 {
			t.Fatal(r.Code)
		}
		return ojson.Parse(r.Body.String())
	}
	register := func(id, provider string) *coreauth.Auth {
		t.Helper()
		a := antigravityTestAuth(id, "http://example.invalid")
		a.Provider = provider
		a.Prefix = "local"
		a.Attributes["excluded_models"] = "gemini-demo-medium"
		coreauth.SetOAuthModelAliasesAttribute(a, []config.OAuthModelAlias{{Name: "gemini-demo-high", Alias: "gemini-other-low", Fork: true}, {Name: "gemini-demo", Alias: "renamed-base"}})
		a, err := manager.Register(t.Context(), a)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reg.UnregisterClient(id) })
		return a
	}
	a := register("families-primary", "antigravity")
	other := register("families-secondary", "antigravity")
	third := register("families-independent", "codex")
	const data = `{"models":{"gemini-demo-high":{"model":"H","maxOutputTokens":3000},"gemini-demo-low":{"model":"L","maxOutputTokens":1000},"gemini-demo-medium":{"model":"M","maxOutputTokens":2000},"gemini-demo-disabled":{"disabled":true},"gemini-demo-xhigh":{"model":"X"},"gemini-demo-tiered":{"thinkingLevel":"HIGH"}},"tieredModelIds":{"pro":["gemini-demo-tiered"]},"groupedModels":{"gemini-demo":{"supportedThinkingLevels":[{"thinkingSuffix":"low"},{"thinkingSuffix":"high"},{"thinkingSuffix":"medium"},{"thinkingSuffix":"disabled"}]}}}`
	publishHints := func(a *coreauth.Auth, h antigravityModelCapabilityHints, revision uint64) {
		t.Helper()
		h.revision = revision
		key := s.antigravityCapabilityKey(a)
		e := antigravityCapabilityCacheEntry{hints: h, snapshotEnums: h.modelEnums, snapshotGroups: h.thinkingGroups, snapshotEnumGrant: antigravityModelEnumGrant(a), snapshotRouteFingerprint: s.antigravitySnapshotRouteFingerprint(a), expiresAt: time.Now().Add(time.Hour)}
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[key] = e
		antigravityCapabilityMu.Unlock()
		s.applyAntigravityModelHints(t.Context(), a, a.Provider, h, key, a.RegistrationEpoch, reg.ClientRegistrationEpoch(a.ID))
		s.publishAntigravityModelEnums(t.Context(), a, key, revision)
	}
	publish := func(payload string, revision uint64) {
		t.Helper()
		h, ok := parseAntigravityModelCapabilityHints([]byte(payload))
		if !ok {
			t.Fatal("invalid fixture")
		}
		publishHints(a, h, revision)
	}
	publish(data, 1)
	got := listing(a.ID)
	if got.Get("model_family_status").Str != "complete" {
		t.Fatal(got.Raw)
	}
	if f := got.Get("model_families").Array(); len(f) != 1 || f[0].Get("id").Str != "local/gemini-demo" || f[0].Get("default_member_id").Exists() || f[0].Get("members").Raw != `[{"id":"local/gemini-demo-high","level":"high"},{"id":"local/gemini-demo-low","level":"low"}]` {
		t.Fatal(got.Raw)
	}
	rows := got.Get("models").Array()
	var ids []string
	for _, row := range rows {
		id := row.Get("id").Str
		if row.Get("selectable").Str != "unknown" {
			t.Fatal("missing picker must be unknown", row.Raw)
		}
		ids = append(ids, id)
		switch id {
		case "local/gemini-demo-high", "local/gemini-demo-low":
			if row.Get("family_id").Str != "local/gemini-demo" || row.Get("thinking_level").Str == "" {
				t.Fatal(row.Raw)
			}
		case "local/gemini-demo-tiered":
			if row.Get("family_id").Exists() || row.Get("thinking_level").Str != "high" || row.Get("tier_roles.0").Str != "pro" {
				t.Fatal(row.Raw)
			}
		default:
			if row.Get("family_id").Exists() || row.Get("thinking_level").Exists() {
				t.Fatal(row.Raw)
			}
		}
	}
	var registered []string
	for _, m := range reg.GetModelsForClient(a.ID) {
		registered = append(registered, m.ID)
	}
	if !slices.Equal(ids, registered) || !slices.Contains(ids, "local/gemini-other-low") || slices.Contains(ids, "local/gemini-demo-medium") || slices.Contains(ids, "local/gemini-demo-disabled") || reg.ClientSupportsModel(a.ID, "local/gemini-demo") || reg.ClientSupportsModel(a.ID, "gemini-demo") {
		t.Fatal(ids)
	}
	unavailable := func(id string) {
		t.Helper()
		res := listing(id)
		if res.Get("model_family_status").Str != "unavailable" || res.Get("model_families").Exists() {
			t.Fatal(res.Raw)
		}
		for _, row := range res.Get("models").Array() {
			if row.Get("selectable").Str != "unknown" {
				t.Fatal(row.Raw)
			}
			if row.Get("thinking_level").Exists() || row.Get("tier_roles").Exists() || row.Get("family_id").Exists() {
				t.Fatal(row.Raw)
			}
		}
	}
	reg.RegisterClient(other.ID, other.Provider, reg.GetModelsForClient(a.ID))
	unavailable(other.ID)
	if listing(third.ID).Get("model_family_status").Exists() {
		t.Fatal("other provider claimed grouping")
	}
	key := s.antigravityCapabilityKey(a)
	change := func(f func(*antigravityCapabilityCacheEntry)) {
		antigravityCapabilityMu.Lock()
		defer antigravityCapabilityMu.Unlock()
		e := antigravityCapabilityCache[key]
		f(&e)
		antigravityCapabilityCache[key] = e
	}
	for _, mutate := range []func(*antigravityCapabilityCacheEntry){func(e *antigravityCapabilityCacheEntry) { e.appliedEpoch++ }, func(e *antigravityCapabilityCacheEntry) { e.hints.revision++ }, func(e *antigravityCapabilityCacheEntry) { e.expiresAt = time.Time{} }, func(e *antigravityCapabilityCacheEntry) { e.hints.suppressAICodeMetadata = true }, func(e *antigravityCapabilityCacheEntry) { e.snapshotPublished = false }, func(e *antigravityCapabilityCacheEntry) { e.familyListingSettings.force = false }} {
		var saved antigravityCapabilityCacheEntry
		change(func(e *antigravityCapabilityCacheEntry) { saved = *e; mutate(e) })
		unavailable(a.ID)
		change(func(e *antigravityCapabilityCacheEntry) { *e = saved })
	}
	cfg.ForceModelPrefix = false
	unavailable(a.ID)
	cfg.ForceModelPrefix = true
	moved := a.Clone()
	moved.Metadata["project_id"] = "changed-scope"
	if _, err := manager.Update(t.Context(), moved); err != nil {
		t.Fatal(err)
	}
	unavailable(a.ID)
	if _, err := manager.Update(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	publish(`{"models":{},"groupedModels":{}}`, 2)
	empty := listing(a.ID)
	if empty.Get("model_family_status").Str != "complete" || empty.Get("model_families").Raw != "[]" || empty.Get("models").Raw != "[]" {
		t.Fatal(empty.Raw)
	}
	publish(`{"models":{}}`, 3)
	unavailable(a.ID)

	// Hiding the concrete base via a real no-fork alias must not turn contradictory
	// descriptors into a partial family. All concrete registrations remain available.
	alpha, ok := sdkauth.ParseAICodeConfig([]byte(`{"availableModels":[{"modelId":"gemini-demo","supportedThinkingLevels":["HIGH"]},{"modelId":"gemini-demo-low","clientModelEnumName":"L","outputTokenLimit":1000},{"modelId":"gemini-demo-high","clientModelEnumName":"H","outputTokenLimit":2000}],"availableExperiences":[{"model":{"modelId":"gemini-demo","supportedThinkingLevels":["LOW"]}}]}`))
	if !ok {
		t.Fatal("invalid alpha fixture")
	}
	publishHints(a, convertSDKCapabilityHints(sdkauth.MergeAICodeConfigIntoCapabilityHints(sdkauth.AntigravityModelCapabilityHints{}, alpha, nil, true)), 4)
	unavailable(a.ID)
	for _, id := range []string{"local/renamed-base", "local/gemini-demo-low", "local/gemini-demo-high"} {
		if !reg.ClientSupportsModel(a.ID, id) {
			t.Fatalf("missing ordinary route %s", id)
		}
	}
	if reg.ClientSupportsModel(a.ID, "local/gemini-demo") {
		t.Fatal("admitted hidden base")
	}
	// A picker without groupedModels is still authoritative for mapped rows,
	// but only for the credential and generation that published it.
	const pickerOnly = `{"models":{"gemini-demo-sonar":{},"gemini-demo-high":{}},"agentModelSorts":[{"groups":[{"modelIds":["gemini-demo-sonar"]}]}]}`
	publish(pickerOnly, 5)
	h, ok := parseAntigravityModelCapabilityHints([]byte(strings.Replace(pickerOnly, `["gemini-demo-sonar"]`, `["gemini-demo-high"]`, 1)))
	if !ok {
		t.Fatal("invalid picker fixture")
	}
	publishHints(other, h, 1)
	for _, tc := range []struct{ id, sonar, high string }{{a.ID, "yes", "no"}, {other.ID, "no", "yes"}} {
		res := listing(tc.id)
		if res.Get("model_family_status").Str != "unavailable" {
			t.Fatal(res.Raw)
		}
		want := map[string]string{"local/gemini-demo-sonar": tc.sonar, "local/gemini-demo-high": tc.high, "local/gemini-other-low": "unknown"}
		for _, row := range res.Get("models").Array() {
			id := row.Get("id").Str
			if row.Get("selectable").Str != want[id] {
				t.Fatal(row.Raw)
			}
			delete(want, id)
		}
		if len(want) != 0 {
			t.Fatal(want)
		}
	}
	change(func(e *antigravityCapabilityCacheEntry) { e.appliedEpoch++ })
	unavailable(a.ID)
	publish(strings.Replace(pickerOnly, `["gemini-demo-sonar"]`, `[]`, 1), 6)
	for _, row := range listing(a.ID).Get("models").Array() {
		want := "no"
		if row.Get("id").Str == "local/gemini-other-low" {
			want = "unknown"
		}
		if row.Get("selectable").Str != want {
			t.Fatal(row.Raw)
		}
	}
}

func TestCredentialModelFamilyProjectionFailsClosed(t *testing.T) {
	a := &coreauth.Auth{Provider: "antigravity", Prefix: "slot"}
	cfg := &config.Config{}
	e := antigravityCapabilityCacheEntry{hints: antigravityModelCapabilityHints{familyCatalogObserved: true, ModelIDs: map[string]struct{}{"gemini-test-low": {}, "gemini-test-high": {}}}, snapshotEnums: map[string]string{"gemini-test-low": "L", "gemini-test-high": "H"}, snapshotGroups: map[string]map[string]int{"gemini-test": {"low": 100, "high": 200}}}
	models := applyModelPrefixes([]*ModelInfo{{ID: "gemini-test-low"}, {ID: "gemini-test-high"}}, a.Prefix, false)
	rows, ok := projectGeminiCatalog(a, cfg, models, e)
	if !ok || len(rows) != 4 || rows["gemini-test-high"].FamilyID != "gemini-test" || rows["slot/gemini-test-low"].FamilyID != "slot/gemini-test" {
		t.Fatal(rows, ok)
	}
	// A real base route (including an alias) must keep its identity in both spellings.
	for _, m := range []*ModelInfo{{ID: "gemini-test"}, {ID: "slot/gemini-test", OAuthAlias: "gemini-test", OAuthAliasSource: "genuine"}} {
		rows, ok := projectGeminiCatalog(a, cfg, append(slices.Clone(models), m), e)
		if !ok || len(rows) != 0 {
			t.Fatal(rows, ok)
		}
	}
	delete(e.snapshotEnums, "gemini-test-low")
	if _, ok := projectGeminiCatalog(a, cfg, models, e); ok {
		t.Fatal("partial enum")
	}
	e.snapshotEnums["gemini-test-low"] = "L"
	e.snapshotGroups["gemini-test"]["low"] = 0
	if _, ok := projectGeminiCatalog(a, cfg, models, e); ok {
		t.Fatal("no limit")
	}
	e.snapshotGroups["gemini-test"]["low"] = 100
	e.snapshotGroups["gemini-test-low"] = map[string]int{"high": 250}
	e.snapshotGroups["gemini-test"]["low-high"] = 250
	if _, ok := projectGeminiCatalog(a, cfg, models, e); ok {
		t.Fatal("overlapping declarations")
	}
}

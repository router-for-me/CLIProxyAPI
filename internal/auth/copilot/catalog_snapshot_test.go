package copilot

import (
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestHomeCopilotCatalogRoundTrip(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	raw := []byte(`{"data":[
		{"id":"unlisted-z","supported_endpoints":["/responses"],"billing":{"restricted_to":["pro"]},"default_reasoning_effort":"high","capabilities":{"supports":{"reasoning_effort":["low","high"],"vision":true},"limits":{"max_context_window_tokens":8000}}},
		{"id":"unlisted-a","supported_endpoints":["/chat/completions"]},
		{"id":"hidden","supported_endpoints":["/v1/messages"],"model_picker_enabled":false},
		{"id":"blocked","supported_endpoints":["/responses"],"policy":{"state":"disabled"}},
		{"id":"plan-limited","supported_endpoints":["/responses"],"billing":{"restricted_to":["max"]}}
	]}`)
	catalog, err := ParseCatalog(raw, now)
	if err != nil {
		t.Fatal(err)
	}
	meta := AutoMetadata{accountPlan: "pro"}
	if errMeta := json.Unmarshal([]byte(`{"tiers":[{"id":"hydrafusion","enabled":true},{"id":"balance","enabled":true},{"id":"unknown","enabled":true}]}`), &meta); errMeta != nil {
		t.Fatal(errMeta)
	}
	catalog = catalog.WithAuto(meta)
	newer, err := ParseCatalog(raw, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	newer = newer.WithPreviousAuto(catalog)
	const base = "https://api.individual.githubcopilot.com"
	at := now.Add(time.Hour + time.Second)
	snapshot := newer.SnapshotForDispatch("account", base, FusionHighModel, at)
	if snapshot == nil || snapshot.Fusion.ExpiresAt != now.Add(CatalogMaxAge) ||
		!slices.Equal(snapshot.Fusion.Tiers, []string{Balance, HydraFusion}) {
		t.Fatalf("entitlements = %+v", snapshot)
	}
	snapshot.Fusion.Aliases = map[string][]string{HydraFusion: {"friendly-high"}, Balance: {"friendly-standard"}}
	wire, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded CatalogSnapshot
	if errDecode := json.Unmarshal(wire, &decoded); errDecode != nil {
		t.Fatal(errDecode)
	}
	for _, tc := range []struct {
		name, authID, base, model string
		now                       time.Time
		valid                     bool
	}{
		{"matching", "account", base, FusionHighModel, at, true},
		{"other credential", "other", base, FusionHighModel, at, false},
		{"other trusted origin", "account", "https://api.business.githubcopilot.com", FusionHighModel, at, false},
		{"unentitled tier", "account", base, FusionMaxModel, at, false},
		{"expired entitlement with current directory", "account", base, FusionHighModel, now.Add(CatalogMaxAge), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := decoded.Restore(tc.authID, tc.base, tc.model, tc.now)
			if (got != nil) != tc.valid {
				t.Fatalf("snapshot restoration = %+v, want valid=%t", got, tc.valid)
			}
		})
	}
	restored := decoded.Restore("account", base, FusionHighModel, at)
	decoded.Fusion.Aliases[HydraFusion][0] = "changed"
	if !slices.Equal(restored.FusionAliases(HydraFusion), []string{"friendly-high"}) || len(restored.FusionAliases(Balance)) != 0 {
		t.Fatal("restored aliases must belong to the dispatched tier and survive mutation of the wire snapshot")
	}
	if !slices.Equal(restored.order, []string{"unlisted-z", "unlisted-a", "hidden", "blocked", "plan-limited"}) {
		t.Fatalf("catalog order = %v", restored.order)
	}
	for _, id := range []string{"hidden", "blocked", "plan-limited"} {
		if _, ok := restored.fusionRoute(id); ok {
			t.Errorf("accepted ineligible High phase %s", id)
		}
	}
	fallback, err := restored.fusionFallback(HydraFusion)
	if err != nil {
		t.Fatal(err)
	}
	route := fallback.Route
	if route.Info.ID != "unlisted-z" || route.Endpoint != Responses || route.DefaultEffort != "high" ||
		route.Info.ContextLength != 8000 || !slices.Contains(route.Info.SupportedInputModalities, "IMAGE") {
		t.Fatalf("wrong fallback or lost capabilities: %+v", route)
	}
	// The selected Standard model can use the account endpoint for a hidden entry.
	standard, ok := (Model{ID: "hidden", Endpoints: []string{Chat}}).AutoRoute(restored)
	if !ok || standard.Endpoint != Messages {
		t.Fatalf("hidden Standard route = %+v", standard)
	}
}

func TestHomeDecisionsRouteWithCatalog(t *testing.T) {
	const id = "gpt-6-luna-decisions"
	now := time.Now()
	model := Model{ID: id, Endpoints: []string{Decisions}, Picker: new(false)}
	model.Capabilities.Type = "decisions"
	confirmed := &registry.ModelInfo{ID: ModelPrefix + id, CopilotEndpoint: Decisions}
	for _, tc := range []struct {
		name    string
		catalog *Catalog
		info    *registry.ModelInfo
		want    bool
	}{
		{"confirmed without snapshot", nil, confirmed, true},
		{"unconfirmed without snapshot", nil, nil, false},
		{"mismatched model confirmation", nil, &registry.ModelInfo{ID: ModelPrefix + "other", CopilotEndpoint: Decisions}, false},
		{"confirmed with account snapshot", NewCatalog([]Model{model}, now), confirmed, true},
		{"snapshot omits endpoints", NewCatalog([]Model{{ID: id, DefaultEffort: "high"}}, now), confirmed, true},
		{"snapshot explicitly has no endpoints", NewCatalog([]Model{{ID: id, Endpoints: []string{}}}, now), confirmed, false},
		{"account advertises another endpoint", NewCatalog([]Model{{ID: id, Endpoints: []string{Responses}}}, now), confirmed, false},
		{"model missing from snapshot", NewCatalog(nil, now), confirmed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route, ok := tc.catalog.HomeRoute(id, tc.info)
			if ok != tc.want || (ok && (route.Endpoint != Decisions || route.Info.ID != id)) {
				t.Fatalf("Home route = %+v, %v; want Decisions = %v", route, ok, tc.want)
			}
		})
	}
}

func TestHomeCopilotCatalogConcreteEndpoint(t *testing.T) {
	const base = "https://api.individual.githubcopilot.com"
	now := time.Now()
	for _, tc := range []struct {
		name, id                         string
		endpoints                        []string
		effort, wantEndpoint, wantEffort string
	}{
		{"account endpoint and effort", "claude-opus-5", []string{Messages}, "high", Messages, "high"},
		{"no account overrides", "gpt-5.3-codex", nil, "", Responses, "medium"},
		{"account effort only", "gpt-5.3-codex", nil, "high", Responses, "high"},
		{"unsupported account effort", "gpt-5.3-codex", nil, "xhigh", Responses, "medium"},
		{"account endpoint only", "claude-opus-5", []string{Messages}, "", Messages, ""},
		{"explicit empty endpoints", "gpt-5.3-codex", []string{}, "", "", ""},
		{"effort without a known endpoint", "claude-opus-5", nil, "high", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := Model{ID: tc.id, Endpoints: tc.endpoints, Name: "upstream name", DefaultEffort: tc.effort}
			model.Policy.State = "enabled"
			model.Billing.RestrictedTo = []string{"pro"}
			model.Capabilities.Limits.Context = 8000
			catalog := NewCatalog([]Model{model}, now)
			routeID := ModelPrefix + tc.id
			snapshot := catalog.SnapshotForDispatch("account", base, routeID, now)
			if (snapshot != nil) != (tc.endpoints != nil || tc.effort != "") {
				t.Fatalf("unexpected ordinary snapshot: %+v", snapshot)
			}
			var restored *Catalog
			if snapshot != nil {
				wire, err := json.Marshal(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				entry := ojson.GetBytesNoCopy(wire, "models.0")
				endpoints := entry.Get("supported_endpoints")
				if endpoints.Exists() != (tc.endpoints != nil) || (endpoints.Exists() && !endpoints.IsArray()) ||
					entry.Get("default_reasoning_effort").String() != tc.effort {
					t.Fatalf("unexpected routing settings: %s", wire)
				}
				if len(snapshot.Models) != 1 || snapshot.Fusion != nil || entry.Get("capabilities").Exists() ||
					entry.Get("name").Exists() || entry.Get("policy").Exists() || entry.Get("billing").Exists() {
					t.Fatalf("unexpected ordinary wire snapshot: %s", wire)
				}
				var decoded CatalogSnapshot
				if errDecode := json.Unmarshal(wire, &decoded); errDecode != nil {
					t.Fatal(errDecode)
				}
				restored = decoded.Restore("account", base, routeID, now)
				if restored == nil {
					t.Fatal("account routing settings did not restore")
				}
			}
			info := &registry.ModelInfo{ID: routeID, ContextLength: 4096, Thinking: &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}}
			route, ok := restored.HomeRoute(tc.id, info)
			if ok != (tc.wantEndpoint != "") || route.Endpoint != tc.wantEndpoint {
				t.Fatalf("route = %q, want %q", route.Endpoint, tc.wantEndpoint)
			}
			if ok && (route.Info.ContextLength != 4096 || route.DefaultEffort != tc.wantEffort) {
				t.Fatalf("context length = %d, effort = %q, want 4096 and %q", route.Info.ContextLength, route.DefaultEffort, tc.wantEffort)
			}
		})
	}
}

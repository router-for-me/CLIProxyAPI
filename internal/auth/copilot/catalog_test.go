package copilot

import (
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func TestCopilotAutoEndpointFromAccountCatalog(t *testing.T) {
	for _, tc := range []struct {
		name, model, plan     string
		directory, restricted []string
		advertised, want      string
	}{
		{"Sonnet 4.6 on Pro", "claude-sonnet-4.6", "pro", []string{Messages}, []string{"pro_plus"}, Messages, Chat},
		{"same Sonnet on Pro Plus", "claude-sonnet-4.6", "pro_plus", []string{Messages}, []string{"pro_plus"}, Messages, Messages},
		{"same Sonnet without restriction", "claude-sonnet-4.6", "pro", []string{Messages}, nil, Messages, Messages},
		{"eligible Sonnet 5", "claude-sonnet-5", "pro", []string{Chat, Messages}, []string{"pro"}, Chat, Messages},
		{"directory chooses Responses", "gpt-5.1-codex", "pro", []string{Chat, Responses}, nil, Chat, Responses},
		{"directory chooses Chat", "gpt-5.1-codex", "pro", []string{Chat}, nil, Responses, Chat},
		{"all protocols", "new-model", "pro", []string{Chat, Responses, Messages}, nil, Chat, Messages},
		{"missing model", "new-model", "pro", nil, nil, Responses, Chat},
		{"missing o3", "o3", "pro", nil, nil, Chat, Responses},
		{"missing Sonnet 5", "claude-sonnet-5", "pro", nil, nil, Chat, Messages},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := Model{ID: tc.model, Endpoints: []string{tc.advertised}, Picker: new(false)}
			var models []Model
			if tc.directory != nil {
				entry := Model{ID: tc.model, Endpoints: tc.directory, Picker: new(false)}
				entry.Billing.RestrictedTo = tc.restricted
				models = append(models, entry)
			}
			catalog := NewCatalog(models, time.Now()).WithAuto(AutoMetadata{accountPlan: tc.plan})
			route, ok := selected.AutoRoute(catalog)
			if !ok || route.Info.ID != tc.model || route.Endpoint != tc.want {
				t.Fatalf("Auto route for %s: %s, want %s", tc.model, route.Endpoint, tc.want)
			}
		})
	}
}

func TestResolveAccountEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, entry, want string
	}{
		{"known model account overrides preference", `{"id":"claude-fable-5.1","supported_endpoints":["/responses"]}`, Responses},
		{"local preference allowed", `{"id":"claude-fable-5.1","supported_endpoints":["/responses","/v1/messages"]}`, Messages},
		{"known model field absent", `{"id":"claude-fable-5.1"}`, Messages},
		{"hidden Decisions", `{"id":"gpt-6-luna-decisions","model_picker_enabled":false,"capabilities":{"type":"decisions"},"supported_endpoints":["/v1/decisions"]}`, Decisions},
		{"Decisions missing endpoint", `{"id":"gpt-6-luna-decisions"}`, ""},
		{"disabled Decisions", `{"id":"gpt-6-luna-decisions","policy":{"state":"disabled"},"supported_endpoints":["/v1/decisions"]}`, ""},
		{"ordinary Luna", `{"id":"gpt-6-luna","supported_endpoints":["/responses","ws:/responses"]}`, Responses},
		{"explicit empty", `{"id":"claude-fable-5.1","supported_endpoints":[]}`, ""},
		{"upstream-only model", `{"id":"new","supported_endpoints":["/chat/completions","/v1/messages","/responses"]}`, ""},
		{"unknown model without endpoints", `{"id":"new"}`, ""},
		{"unsupported protocol", `{"id":"claude-fable-5.1","supported_endpoints":["ws:/responses","/interactions"]}`, ""},
		{"not authorized", `{"id":"claude-fable-5.1","policy":{"state":"disabled"}}`, ""},
		{"hidden despite enabled policy", `{"id":"claude-opus-5","model_picker_enabled":false,"policy":{"state":"enabled"}}`, ""},
		{"automatic selection is not a concrete model", `{"id":"auto","supported_endpoints":["/responses"]}`, ""},
		{"unconfigured", `{"id":"claude-fable-5.1","policy":{"state":"unconfigured"}}`, ""},
		{"MAI Code 2 prefers Responses", `{"id":"mai-code-2","supported_endpoints":["/chat/completions","/responses"],"policy":{"state":"enabled"}}`, Responses},
		{"MAI Code 2 Flash falls back to local profile", `{"id":"mai-code-2-flash","policy":{"state":"enabled"}}`, Responses},
		{"MAI Code 2 Flash obeys advertised Chat endpoint", `{"id":"mai-code-2-flash","supported_endpoints":["/chat/completions"]}`, Chat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var model Model
			if err := json.Unmarshal([]byte(tc.entry), &model); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			catalog := NewCatalog([]Model{model}, now)
			route, ok := catalog.Active(now).Route(model.ID)
			if got := route.Endpoint; got != tc.want || ok != (tc.want != "") {
				t.Fatalf("route = %q, %v, want %q", got, ok, tc.want)
			}
			if _, okFuture := catalog.Active(now.Add(-time.Second)).Route(model.ID); okFuture {
				t.Fatal("future catalog produced a route")
			}
			if _, okExpired := catalog.Active(now.Add(CatalogMaxAge)).Route(model.ID); okExpired {
				t.Fatal("expired catalog produced a route")
			}
		})
	}
}

func TestDecisionsKeepFusionRoutesSeparate(t *testing.T) {
	for _, id := range []string{"", "auto", "fusion-standard", "copilot/fusion-high", "fusion-max"} {
		model := Model{ID: id, Endpoints: []string{Decisions}}
		if model.allowsDecisions() || NewCatalog([]Model{model}, time.Now()).AdvertisesDecisions(id) {
			t.Fatalf("reserved model %q advertised Decisions", id)
		}
	}

	hidden := Model{ID: "gpt-6-luna-decisions", Endpoints: []string{Decisions}, Picker: new(false)}
	hidden.Capabilities.Type = "decisions"
	decisionOnly := Model{ID: "unlisted-decisions", Endpoints: []string{Decisions}}
	for _, model := range []Model{hidden, decisionOnly} {
		if route, ok := NewCatalog([]Model{model}, time.Now()).fusionRoute(model.ID); ok {
			t.Errorf("Decisions-only model selected for Fusion: %+v", route)
		}
	}

	mixed := Model{ID: "gpt-6-luna", Endpoints: []string{Decisions, Responses}}
	mixedCatalog := NewCatalog([]Model{mixed}, time.Now())
	if route, ok := mixedCatalog.fusionRoute(mixed.ID); !ok || route.Endpoint != Responses {
		t.Errorf("Fusion route = %+v, %v; want Responses", route, ok)
	}
	if route, ok := mixed.AutoRoute(nil); !ok || route.Endpoint != Responses {
		t.Errorf("Auto route = %+v, %v; want Responses", route, ok)
	}
	if route, ok := mixedCatalog.Route(mixed.ID); !ok || route.Endpoint != Decisions {
		t.Errorf("Fixed model route = %+v, %v; want Decisions", route, ok)
	}

	fallback := Model{ID: "fallback-chat", Endpoints: []string{Chat}}
	catalog := NewCatalog([]Model{hidden, fallback}, time.Now())
	selection, err := catalog.fusionFallback(HydraFusion)
	if err != nil || selection.Route.Info == nil || selection.Route.Info.ID != fallback.ID {
		t.Fatalf("Fusion fallback = %+v, %v; want %s", selection.Route, err, fallback.ID)
	}
}

func TestOfficialCLIEffortFallbacks(t *testing.T) {
	for _, tc := range []struct {
		id, reasoning string
		want          []string
	}{
		{"gemini-4-argon", "", []string{"low", "medium", "high"}},
		{"kimi-k3", "", []string{"low", "high", "max"}},
		{"gpt-5.6-luna", "", []string{"none", "low", "medium", "high", "xhigh", "max"}},
		{"gpt-5.6-sol", "", []string{"none", "low", "medium", "high", "xhigh", "max"}},
		{"mai-code-2-flash", `["medium"]`, []string{"medium"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			model := Model{ID: tc.id}
			model.Capabilities.Supports.Reasoning = json.RawMessage(tc.reasoning)
			route, ok := NewCatalog([]Model{model}, time.Now()).Route(model.ID)
			if !ok || route.Info.Thinking == nil || !slices.Equal(route.Info.Thinking.Levels, tc.want) {
				t.Fatalf("unexpected route capabilities: %+v", route.Info)
			}
		})
	}
}

func TestCopilotCLIDefaultsRespectAccountCapabilities(t *testing.T) {
	m := Model{ID: "grok-4.7", DefaultEffort: "low"}
	m.Capabilities.Supports.Reasoning = json.RawMessage(`["low","high"]`)
	if r, _ := NewCatalog([]Model{m}, time.Now()).Route(m.ID); r.DefaultEffort != "low" {
		t.Errorf("account default lost: %q", r.DefaultEffort)
	}
	m.DefaultEffort = ""
	m.Capabilities.Supports.Reasoning = json.RawMessage(`["low"]`)
	if r, _ := NewCatalog([]Model{m}, time.Now()).Route(m.ID); r.DefaultEffort != "" {
		t.Errorf("unsupported CLI effort seeded: %q", r.DefaultEffort)
	}
}

func TestTokenTrustedEndpoint(t *testing.T) {
	var token Token
	token.Value = "proxy-ep=proxy.individual.githubcopilot.com"
	if base, err := token.API(); err != nil || base != defaultAPI {
		t.Fatalf("API = %q, %v", base, err)
	}
	token.Endpoints.API = "https://api.business.githubcopilot.com/"
	if base, err := token.API(); err != nil || base != "https://api.business.githubcopilot.com" {
		t.Fatalf("API = %q, %v", base, err)
	}
	for _, bad := range []string{"http://api.githubcopilot.com", "https://api.githubcopilot.com.evil.test", "https://api.githubcopilot.com@evil.test", "https://api.githubcopilot.com:443", "https://api.githubcopilot.com/path"} {
		token.Endpoints.API = bad
		if _, err := token.API(); err == nil {
			t.Fatalf("accepted endpoint %q", bad)
		}
	}
}

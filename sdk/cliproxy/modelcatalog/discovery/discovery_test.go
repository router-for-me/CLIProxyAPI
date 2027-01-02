package discovery_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/discovery"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
)

func login(provider, baseURL string, metadata map[string]any) *coreauth.Auth {
	auth := &coreauth.Auth{
		ID:         "login",
		Provider:   provider,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth, "base_url": baseURL},
		Metadata:   map[string]any{"access_token": "token"},
	}
	for key, value := range metadata {
		auth.Metadata[key] = value
	}
	return auth
}

func ids(models []*discovery.ModelInfo) []string {
	var out []string
	for _, model := range models {
		out = append(out, model.ID)
	}
	return out
}

func TestParseClaude(t *testing.T) {
	models, next, errParse := discovery.ParseClaude([]byte(`{"data":[
		{"type":"model","id":"claude-opus-9-9","display_name":"Claude Opus 9.9","created_at":"2027-01-02T03:04:05Z","max_input_tokens":500000,"max_tokens":64000},
		{"type":"model","id":"claude-plain-9","created_at":"not a time"},
		{"type":"model","id":"not-a-claude-model"},
		{"type":"model","id":""}
	],"has_more":true,"last_id":"claude-plain-9"}`))
	if errParse != nil {
		t.Fatalf("ParseClaude() error = %v", errParse)
	}
	if next != "claude-plain-9" {
		t.Fatalf("next page after = %q, want claude-plain-9", next)
	}
	want := []discovery.Model{
		{ID: "claude-opus-9-9", DisplayName: "Claude Opus 9.9", Created: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC).Unix(), ContextLength: 500000, MaxCompletionTokens: 64000},
		{ID: "claude-plain-9"},
	}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %+v, want %+v", models, want)
	}

	if models, next, errParse = discovery.ParseClaude([]byte(`{"data":[],"has_more":false,"last_id":"ignored"}`)); errParse != nil || next != "" || len(models) != 0 {
		t.Fatalf("last empty page = %+v, %q, %v; want no models and no next page", models, next, errParse)
	}
	for name, body := range map[string]string{
		"more pages without a cursor": `{"data":[],"has_more":true}`,
		"no data list":                `{"error":{"type":"forbidden"}}`,
		"data is not a list":          `{"data":{}}`,
		"not JSON":                    `<html>`,
		"truncated":                   `{"data":[{"id":"claude-zz-1"},{"id":"claude-zz-2"`,
	} {
		if _, _, errParse = discovery.ParseClaude([]byte(body)); errParse == nil {
			t.Fatalf("%s: ParseClaude accepted %s", name, body)
		}
	}
}

func TestParseCodex(t *testing.T) {
	models, errParse := discovery.ParseCodex([]byte(`{"models":[
		{"slug":"gpt-9-live","display_name":"GPT-9 Live","description":"Live model","context_window":400000,
		 "supported_reasoning_levels":[{"effort":"low"},{"effort":""},{"effort":"high"}],"input_modalities":["text","","image"],"available_in_plans":["Pro"," plus ",""]},
		{"slug":"gpt-9-bare"},
		{"display_name":"no slug"}
	]}`))
	if errParse != nil {
		t.Fatalf("ParseCodex() error = %v", errParse)
	}
	want := []discovery.Model{
		{ID: "gpt-9-live", DisplayName: "GPT-9 Live", Description: "Live model", ContextLength: 400000,
			ThinkingLevels: []string{"low", "high"}, InputModalities: []string{"text", "image"}, Plans: []string{"pro", "plus"}},
		{ID: "gpt-9-bare"},
	}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %+v, want %+v", models, want)
	}
	for _, body := range []string{`{"detail":"Unauthorized"}`, `{"models":"none"}`, `not json`} {
		if _, errParse = discovery.ParseCodex([]byte(body)); errParse == nil {
			t.Fatalf("ParseCodex accepted %s", body)
		}
	}
}

func TestProvider(t *testing.T) {
	oauth := map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}
	token := map[string]any{"access_token": "token"}
	for _, tc := range []struct {
		name string
		auth *coreauth.Auth
		want string
	}{
		{"claude oauth", &coreauth.Auth{ID: "a", Provider: "claude", Attributes: oauth, Metadata: token}, "claude"},
		{"codex oauth", &coreauth.Auth{ID: "a", Provider: " Codex ", Attributes: oauth, Metadata: token}, "codex"},
		{"nil", nil, ""},
		{"no id", &coreauth.Auth{Provider: "claude", Attributes: oauth, Metadata: token}, ""},
		{"disabled", &coreauth.Auth{ID: "a", Provider: "claude", Disabled: true, Attributes: oauth, Metadata: token}, ""},
		{"other provider", &coreauth.Auth{ID: "a", Provider: "gemini", Attributes: oauth, Metadata: token}, ""},
		{"api key kind", &coreauth.Auth{ID: "a", Provider: "claude", Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey}, Metadata: token}, ""},
		{"api key attribute", &coreauth.Auth{ID: "a", Provider: "claude", Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth, "api_key": "sk-ant"}, Metadata: token}, ""},
		{"no token", &coreauth.Auth{ID: "a", Provider: "codex", Attributes: oauth, Metadata: map[string]any{"access_token": "  "}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := discovery.Provider(tc.auth)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("Provider = %q, %v; want %q", got, ok, tc.want)
			}
			if tc.want != "" {
				return
			}
			if _, errFetch := discovery.Fetch(context.Background(), nil, tc.auth); errFetch == nil {
				t.Fatal("Fetch read a credential without a model list")
			}
		})
	}
}

func TestCredentialKeyFollowsTheLogin(t *testing.T) {
	base := login("codex", "", map[string]any{"email": "a@example.com", "account_id": "acct-1"})
	base.Attributes["plan_type"] = " Pro "
	base.Attributes["header:Chatgpt-Account-Id"] = "workspace-1"
	base.Attributes["header:X-First"] = "1"
	base.Attributes["header:X-Second"] = "2"
	if got := discovery.Plan(base); got != "pro" {
		t.Fatalf("Plan = %q, want pro", got)
	}
	key := discovery.CredentialKey(base)

	refreshed := base.Clone()
	refreshed.Metadata["access_token"] = "token-2"
	refreshed.Attributes["note"] = "an attribute the read does not use"
	for range 20 { // Map order must not reach the key.
		if discovery.CredentialKey(refreshed) != key {
			t.Fatal("a token refresh changed the credential key")
		}
	}
	for name, change := range map[string]func(*coreauth.Auth){
		"id":                  func(a *coreauth.Auth) { a.ID = "login-2" },
		"provider":            func(a *coreauth.Auth) { a.Provider = "claude" },
		"email":               func(a *coreauth.Auth) { a.Metadata["email"] = "other@example.com" },
		"account":             func(a *coreauth.Auth) { a.Metadata["account_id"] = "acct-2" },
		"Claude account":      func(a *coreauth.Auth) { a.Metadata["account_uuid"] = "uuid-2" },
		"Claude organization": func(a *coreauth.Auth) { a.Metadata["organization_uuid"] = "org-2" },
		"plan":                func(a *coreauth.Auth) { a.Attributes["plan_type"] = "team" },
		"workspace override":  func(a *coreauth.Auth) { a.Attributes["header:Chatgpt-Account-Id"] = "workspace-2" },
		"override's presence": func(a *coreauth.Auth) { delete(a.Attributes, "header:Chatgpt-Account-Id") },
		"address":             func(a *coreauth.Auth) { a.Attributes["base_url"] = "https://other.example.com" },
	} {
		changed := base.Clone()
		change(changed)
		if discovery.CredentialKey(changed) == key {
			t.Fatalf("changing the %s kept the credential key", name)
		}
	}
	if discovery.CredentialKey(nil) != "" || discovery.Plan(nil) != "" {
		t.Fatal("a nil credential has a key or a plan")
	}
}

func TestAdditionsInheritFromTheClosestModel(t *testing.T) {
	model := func(id string, created int64) *discovery.ModelInfo {
		return &discovery.ModelInfo{ID: id, Created: created, OwnedBy: id}
	}
	catalog := discovery.Catalog{Listed: []*discovery.ModelInfo{
		nil, model("claude-opus-5", 300), model("claude-opus-5-5", 100), model("claude-opus-5-4", 200), model("claude-sonnet-5-5", 400),
	}}
	for id, want := range map[string]string{
		"claude-opus-5-6":         "claude-opus-5-4", // The newest of the longest shared prefix.
		"claude-opus-5-5-preview": "claude-opus-5-5",
		"zz-unknown":              "anthropic", // No shared prefix: the provider's bare defaults.
	} {
		additions := discovery.Additions("claude", "", []discovery.Model{{ID: id}}, catalog)
		if len(additions) != 1 || additions[0].OwnedBy != want {
			t.Fatalf("%s inherited from %+v, want %s", id, additions, want)
		}
	}
}

func TestAdditionsInheritWithoutSharing(t *testing.T) {
	template := &discovery.ModelInfo{
		ID: "gpt-9", Object: "model", OwnedBy: "openai", Type: "openai", Created: 100,
		DisplayName: "GPT 9", Name: "models/gpt-9", Version: "gpt-9", Description: "Template.", MetadataModelID: "gpt-9", SourceModelID: "gpt-9",
		ContextLength: 100, MaxCompletionTokens: 200, SupportedParameters: []string{"tools"},
		SupportedInputModalities: []string{"text"},
		Thinking:                 &metadata.ThinkingSupport{Levels: []string{"low"}},
	}
	catalog := discovery.Catalog{Listed: []*discovery.ModelInfo{template}}
	additions := discovery.Additions("codex", "", []discovery.Model{
		{ID: "gpt-9-live", DisplayName: "GPT 9 Live", Description: "Live.", Created: 500, ContextLength: 300, MaxCompletionTokens: 400,
			ThinkingLevels: []string{"low", "high"}, InputModalities: []string{"text", "image"}},
		{ID: "gpt-9-other"},
	}, catalog)
	if len(additions) != 2 {
		t.Fatalf("additions = %+v, want two", additions)
	}

	first, second := additions[0], additions[1]
	if first.ID != "gpt-9-live" || first.DisplayName != "GPT 9 Live" || first.Description != "Live." || first.Created != 500 || first.ContextLength != 300 || first.MaxCompletionTokens != 400 {
		t.Fatalf("provider values were not taken: %+v", first)
	}
	if first.Name != "" || first.Version != "" || first.MetadataModelID != "" || first.SourceModelID != "" {
		t.Fatalf("the template's identity leaked into the addition: %+v", first)
	}
	if first.OwnedBy != "openai" || first.Type != "openai" || !slices.Equal(first.SupportedParameters, []string{"tools"}) {
		t.Fatalf("capability metadata was not inherited: %+v", first)
	}
	if !slices.Equal(first.Thinking.Levels, []string{"low", "high"}) || !slices.Equal(first.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("thinking = %+v, input modalities = %v, want the provider's", first.Thinking, first.SupportedInputModalities)
	}

	if second.DisplayName != "gpt-9-other" || second.Description != "" || second.Created != 100 || second.ContextLength != 100 || second.MaxCompletionTokens != 200 || !slices.Equal(second.Thinking.Levels, []string{"low"}) {
		t.Fatalf("an addition without provider metadata = %+v, want the template's limits and its ID as its name", second)
	}
	second.Thinking.Levels[0] = "changed"
	second.SupportedParameters[0] = "changed"
	if template.Thinking.Levels[0] != "low" || template.SupportedParameters[0] != "tools" || first.Thinking == second.Thinking {
		t.Fatal("an addition shares its definition with the catalog model or another addition")
	}

	for provider, want := range map[string][2]string{"claude": {"anthropic", "claude"}, "codex": {"openai", "openai"}} {
		bare := discovery.Additions(provider, "", []discovery.Model{{ID: "zz-unknown", ThinkingLevels: []string{"high"}}}, catalog)[0]
		if bare.OwnedBy != want[0] || bare.Type != want[1] || bare.Object != "model" || bare.DisplayName != "zz-unknown" || !slices.Equal(bare.Thinking.Levels, []string{"high"}) {
			t.Fatalf("%s addition without a template = %+v", provider, bare)
		}
	}
}

func TestAdditionsTakeTheReportedEffortUpdateSupport(t *testing.T) {
	models, errParse := discovery.ParseCodex([]byte(`{"models":[
		{"slug":"gpt-9-accepts","supports_reasoning_effort_updates":true},
		{"slug":"gpt-9-refuses","supports_reasoning_effort_updates":false},
		{"slug":"gpt-9-unreported"}
	]}`))
	if errParse != nil {
		t.Fatalf("ParseCodex() error = %v", errParse)
	}
	for _, inherited := range []bool{true, false} {
		catalog := discovery.Catalog{Listed: []*discovery.ModelInfo{{ID: "gpt-9", SupportConfigurationUpdate: inherited}}}
		for _, addition := range discovery.Additions("codex", "", models, catalog) {
			if want := addition.ID == "gpt-9-accepts"; addition.SupportConfigurationUpdate != want {
				t.Fatalf("%s beside a model with support %t: support = %t, want %t", addition.ID, inherited, addition.SupportConfigurationUpdate, want)
			}
		}
	}
}

func TestAdditionsTakeTheReportedModes(t *testing.T) {
	models, errParse := discovery.ParseCodex([]byte(`{"models":[
		{"slug":"gpt-9-a-modes","supported_reasoning_levels":[{"effort":"low"},{"effort":"max"},{"effort":"ultra"},{"effort":"persistent"}]},
		{"slug":"gpt-9-b-levels","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]},
		{"slug":"gpt-9-c-only-modes","supported_reasoning_levels":[{"effort":"persistent"}]},
		{"slug":"gpt-9-d-unreported"}
	]}`))
	if errParse != nil {
		t.Fatalf("ParseCodex() error = %v", errParse)
	}
	catalog := discovery.Catalog{Listed: []*discovery.ModelInfo{{ID: "gpt-9", Thinking: &metadata.ThinkingSupport{Levels: []string{"medium"}, Modes: []string{"ultra"}}}}}
	additions := discovery.Additions("codex", "", models, catalog)
	if len(additions) != 4 {
		t.Fatalf("additions = %+v, want four", additions)
	}
	for i, want := range []metadata.ThinkingSupport{
		{Levels: []string{"low", "max"}, Modes: []string{"ultra", "persistent"}},
		{Levels: []string{"low", "high"}},
		{Levels: []string{"medium"}, Modes: []string{"persistent"}},
		{Levels: []string{"medium"}, Modes: []string{"ultra"}},
	} {
		if got := additions[i].Thinking; !slices.Equal(got.Levels, want.Levels) || !slices.Equal(got.Modes, want.Modes) {
			t.Fatalf("%s thinking = %+v, want %+v", additions[i].ID, *got, want)
		}
	}
}

func TestAdditionsSelectModels(t *testing.T) {
	listed := &discovery.ModelInfo{ID: "gpt-listed", DisplayName: "Listed"}
	shared := &discovery.ModelInfo{ID: "gpt-shared", DisplayName: "Shared", SupportedParameters: []string{"tools"}}
	catalog := discovery.Catalog{
		Listed: []*discovery.ModelInfo{listed},
		Shared: discovery.SharedDefinitions([]*discovery.ModelInfo{shared, nil}, []*discovery.ModelInfo{{ID: "gpt-shared", DisplayName: "Later section"}, listed}),
	}
	discovered := []discovery.Model{
		{ID: "gpt-zz-pro", Plans: []string{"pro"}},
		{ID: "gpt-zz-plus", Plans: []string{"plus", "pro"}},
		{ID: "gpt-zz-everyone"},
		{ID: "gpt-zz-everyone", DisplayName: "duplicate"},
		{ID: "gpt-listed", DisplayName: "renamed"},
		{ID: "gpt-shared", DisplayName: "renamed", ContextLength: 1},
	}
	for plan, want := range map[string][]string{
		"plus": {"gpt-shared", "gpt-zz-everyone", "gpt-zz-plus"},
		"":     {"gpt-shared", "gpt-zz-everyone", "gpt-zz-plus", "gpt-zz-pro"},
	} {
		additions := discovery.Additions("codex", plan, discovered, catalog)
		if got := ids(additions); !slices.Equal(got, want) {
			t.Fatalf("additions on plan %q = %v, want %v", plan, got, want)
		}
		if !reflect.DeepEqual(additions[0], shared) {
			t.Fatalf("addition = %+v, want the shared definition %+v unchanged", additions[0], shared)
		}
		if additions[1].DisplayName != "gpt-zz-everyone" {
			t.Fatalf("a duplicate replaced the first entry: %+v", additions[1])
		}
		additions[0].SupportedParameters[0] = "changed"
		if shared.SupportedParameters[0] != "tools" {
			t.Fatal("an addition shares its definition with the catalog")
		}
	}
	if listed.DisplayName != "Listed" {
		t.Fatal("a catalog model was changed")
	}
	if got := discovery.Additions("codex", "", nil, catalog); got != nil {
		t.Fatalf("no discovered models produced %+v", got)
	}
}

func TestMergeKeepsTheCatalog(t *testing.T) {
	listed := &discovery.ModelInfo{ID: "gpt-listed", DisplayName: "Listed"}
	backing := []*discovery.ModelInfo{listed, nil}
	additions := []*discovery.ModelInfo{
		nil,
		{ID: "gpt-listed", DisplayName: "Found"},
		{ID: "gpt-shared", DisplayName: "Found"},
		{ID: "gpt-found", DisplayName: "Found"},
	}
	merged := discovery.Merge(additions, discovery.Catalog{
		Listed: backing[:1],
		Shared: discovery.SharedDefinitions([]*discovery.ModelInfo{{ID: "gpt-shared", DisplayName: "Current"}}),
	})
	if got := ids(merged); !slices.Equal(got, []string{"gpt-listed", "gpt-shared", "gpt-found"}) {
		t.Fatalf("merged = %v", got)
	}
	if merged[0] != listed || merged[1].DisplayName != "Current" || merged[2].DisplayName != "Found" {
		t.Fatalf("merged = %+v, %+v, %+v; want the catalog's definitions wherever it has one", merged[0], merged[1], merged[2])
	}
	if merged[2] == additions[3] {
		t.Fatal("the merged model shares the addition")
	}
	if backing[1] != nil {
		t.Fatal("Merge wrote into the caller's catalog")
	}
}

func TestFetchClaudeFollowsPages(t *testing.T) {
	var requests []*http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r)
		if r.URL.Query().Get("after_id") == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-first"}],"has_more":true,"last_id":"claude-first"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-second"}],"has_more":false}`))
	}))
	defer server.Close()

	models, errFetch := discovery.Fetch(context.Background(), nil, login("claude", " "+server.URL+"/ ", nil))
	if errFetch != nil {
		t.Fatalf("Fetch() error = %v", errFetch)
	}
	if len(models) != 2 || models[0].ID != "claude-first" || models[1].ID != "claude-second" {
		t.Fatalf("models = %+v, want both pages", models)
	}
	if len(requests) != 2 || requests[0].URL.Path != "/v1/models" || requests[0].URL.Query().Get("limit") != "1000" || requests[1].URL.Query().Get("after_id") != "claude-first" {
		t.Fatalf("requests = %+v, want two pages", requests)
	}
	if got := requests[0].Header; got.Get("Authorization") != "Bearer token" || got.Get("Anthropic-Beta") != "oauth-2025-04-20" {
		t.Fatalf("request headers = %v", got)
	}
}

func TestFetchClaudePaginationErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond http.HandlerFunc
		want    string
	}{
		{"cursor does not advance", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-zz"}],"has_more":true,"last_id":"claude-zz"}`))
		}, "did not advance"},
		{"endless pages", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"data":[],"has_more":true,"last_id":"page-%s"}`, r.URL.Query().Get("after_id"))
		}, "more than"},
		{"failed page", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("after_id") != "" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`{"data":[],"has_more":true,"last_id":"x"}`))
		}, "502"},
		{"no list", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }, "no data list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.respond)
			defer server.Close()
			_, errFetch := discovery.Fetch(context.Background(), nil, login("claude", server.URL, nil))
			if errFetch == nil || !strings.Contains(errFetch.Error(), tc.want) {
				t.Fatalf("Fetch error = %v, want it to mention %q", errFetch, tc.want)
			}
		})
	}
}

func TestFetchCodex(t *testing.T) {
	status := http.StatusOK
	var request *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request = r
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-live"}]}`))
	}))
	defer server.Close()

	auth := login("codex", server.URL, map[string]any{"account_id": "acct-7"})
	auth.Attributes["header:X-Gateway-Key"] = "gateway-key"
	models, errFetch := discovery.Fetch(context.Background(), nil, auth)
	if errFetch != nil || len(models) != 1 || models[0].ID != "gpt-live" {
		t.Fatalf("Fetch() = %+v, %v", models, errFetch)
	}
	if request.URL.Path != "/models" || request.URL.Query().Get("client_version") == "" {
		t.Fatalf("request = %s", request.URL)
	}
	if got := request.Header; got.Get("Authorization") != "Bearer token" || got.Get("Chatgpt-Account-Id") != "acct-7" || got.Get("X-Gateway-Key") != "gateway-key" {
		t.Fatalf("request headers = %v", got)
	}

	status = http.StatusForbidden
	if _, errFetch = discovery.Fetch(context.Background(), nil, auth); errFetch == nil || !strings.Contains(errFetch.Error(), "403") {
		t.Fatalf("Fetch error = %v, want the status", errFetch)
	}
}

// roundTripper answers requests without a network, as a host's own transport.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestFetchUsesTheProviderAddressByDefault(t *testing.T) {
	for provider, want := range map[string]string{
		"claude": "https://api.anthropic.com/v1/models",
		"codex":  "https://chatgpt.com/backend-api/codex/models",
	} {
		var got string
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(roundTripper(func(req *http.Request) (*http.Response, error) {
			got = req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
			return nil, fmt.Errorf("no network in tests")
		})))
		if _, errFetch := discovery.Fetch(ctx, nil, login(provider, "", nil)); errFetch == nil {
			t.Fatalf("%s: Fetch succeeded without an answer", provider)
		}
		if got != want {
			t.Fatalf("%s address = %q, want %q", provider, got, want)
		}
	}
}

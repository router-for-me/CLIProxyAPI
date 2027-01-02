package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/discovery"
)

// liveModelRequest is what a fake provider saw of one model list request.
type liveModelRequest struct {
	path   string
	query  map[string][]string
	header http.Header
}

func (r liveModelRequest) token() string {
	return strings.TrimPrefix(r.header.Get("Authorization"), "Bearer ")
}

// fakeModelList is a provider model list endpoint whose answer a test chooses
// per request.
type fakeModelList struct {
	server  *httptest.Server
	mu      sync.Mutex
	seen    []liveModelRequest
	respond func(w http.ResponseWriter, r *http.Request)
}

func newFakeModelList(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *fakeModelList {
	t.Helper()
	fake := &fakeModelList{respond: respond}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.seen = append(fake.seen, liveModelRequest{path: r.URL.Path, query: r.URL.Query(), header: r.Header.Clone()})
		respond := fake.respond
		fake.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeModelList) setRespond(respond func(w http.ResponseWriter, r *http.Request)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = respond
}

func (f *fakeModelList) requests(token string) []liveModelRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []liveModelRequest
	for _, request := range f.seen {
		if request.token() == token {
			out = append(out, request)
		}
	}
	return out
}

func writeBody(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

// byToken answers each request with the body chosen for its access token.
func byToken(bodies map[string]string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(body))
	}
}

func claudeOAuthAuth(id, baseURL, token, email string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:         id,
		Provider:   "claude",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth, "base_url": baseURL},
		Metadata:   map[string]any{"type": "claude", "access_token": token, "email": email},
	}
}

// claudeOrganizationAuth returns the login of one account, always the same, in
// the given organization.
func claudeOrganizationAuth(id, baseURL, token, organization string) *coreauth.Auth {
	auth := claudeOAuthAuth(id, baseURL, token, "a@example.com")
	auth.Metadata["account_uuid"] = "account-a"
	auth.Metadata["organization_uuid"] = organization
	return auth
}

func codexOAuthAuth(id, baseURL, token, accountID, plan string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:         id,
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth, "base_url": baseURL, "plan_type": plan},
		Metadata:   map[string]any{"type": "codex", "access_token": token, "account_id": accountID, "email": accountID + "@example.com"},
	}
}

func newLiveModelsTestService(cfg *internalconfig.Config) *Service {
	return &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
}

// putAuth adds or updates a credential through the path the auth watcher uses.
func putAuth(t *testing.T, s *Service, auth *coreauth.Auth) {
	t.Helper()
	s.applyCoreAuthAddOrUpdate(coreauth.WithSkipPersist(context.Background()), auth)
	if _, ok := s.coreManager.GetByID(auth.ID); !ok {
		t.Fatalf("credential %s was not registered", auth.ID)
	}
	id := auth.ID
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
}

// waitLiveModelReads waits for every read that is running now to end.
func waitLiveModelReads(t *testing.T, s *Service) {
	t.Helper()
	s.liveModels.mu.Lock()
	var running []chan struct{}
	for _, done := range s.liveModels.running {
		running = append(running, done)
	}
	s.liveModels.mu.Unlock()
	for _, done := range running {
		waitClosed(t, done)
	}
}

// waitClosed waits for done. The limit only stops a hung test.
func waitClosed(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a live model read did not end")
	}
}

func syncLiveModelsAndWait(t *testing.T, s *Service, now time.Time) {
	t.Helper()
	s.syncLiveModels(context.Background(), now)
	waitLiveModelReads(t, s)
}

func registeredLiveModel(authID, modelID string) *ModelInfo {
	for _, model := range registry.GetGlobalRegistry().GetModelsForClient(authID) {
		if model != nil && model.ID == modelID {
			return model
		}
	}
	return nil
}

func liveModelsConfig(claude, codex bool) *internalconfig.Config {
	cfg := &internalconfig.Config{}
	cfg.Claude.LiveModels = claude
	cfg.Codex.LiveModels = codex
	return cfg
}

func TestLiveModelsEnabled(t *testing.T) {
	home := liveModelsConfig(true, true)
	home.Home.Enabled = true
	for _, tc := range []struct {
		name     string
		cfg      *internalconfig.Config
		provider string
		want     bool
	}{
		{"nil config", nil, "claude", false},
		{"claude on", liveModelsConfig(true, false), "claude", true},
		{"claude off", liveModelsConfig(false, true), "claude", false},
		{"codex on", liveModelsConfig(false, true), "codex", true},
		{"codex off", liveModelsConfig(true, false), "codex", false},
		{"other provider", liveModelsConfig(true, true), "gemini", false},
		{"home mode", home, "claude", false},
	} {
		if got := liveModelsEnabled(tc.cfg, tc.provider); got != tc.want {
			t.Fatalf("%s: liveModelsEnabled = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLiveModelAdditions(t *testing.T) {
	knownClaude := registry.GetClaudeModels()[0].ID
	claude := liveModelAdditions("claude", claudeOAuthAuth("additions", "", "t", "a@example.com"), []discovery.Model{
		{ID: "claude-zz-live-2"},
		{ID: knownClaude, DisplayName: "renamed"},
		{ID: "claude-zz-live-1"},
		{ID: "claude-zz-live-1", DisplayName: "duplicate"},
	})
	if len(claude) != 2 || claude[0].ID != "claude-zz-live-1" || claude[1].ID != "claude-zz-live-2" || claude[0].DisplayName != "claude-zz-live-1" {
		t.Fatalf("claude additions = %+v, want the two unknown models once each, in order", claude)
	}
	for _, model := range registry.GetClaudeModels() {
		if model.ID == knownClaude && model.DisplayName == "renamed" {
			t.Fatal("a catalog model was changed")
		}
	}
	if liveModelAdditions("claude", nil, nil) != nil {
		t.Fatal("no discovered models produced additions")
	}

	discovered := []discovery.Model{
		{ID: "gpt-zz-pro", Plans: []string{"pro"}},
		{ID: "gpt-zz-plus", Plans: []string{"plus", "pro"}},
		{ID: "gpt-zz-everyone"},
		{ID: registry.GetCodexFreeModels()[0].ID},
	}
	ids := func(models []*ModelInfo) []string {
		var out []string
		for _, model := range models {
			out = append(out, model.ID)
		}
		return out
	}
	if got := ids(liveModelAdditions("codex", codexOAuthAuth("p", "", "t", "a", "plus"), discovered)); !slices.Equal(got, []string{"gpt-zz-everyone", "gpt-zz-plus"}) {
		t.Fatalf("plus plan additions = %v", got)
	}
	if got := ids(liveModelAdditions("codex", codexOAuthAuth("p", "", "t", "a", ""), discovered)); !slices.Equal(got, []string{"gpt-zz-everyone", "gpt-zz-plus", "gpt-zz-pro"}) {
		t.Fatalf("additions without a plan = %v", got)
	}
}

// paidOnlyCodexModel returns a model the Pro catalog lists and the Free one
// does not.
func paidOnlyCodexModel(t *testing.T) *ModelInfo {
	t.Helper()
	free := make(map[string]struct{})
	for _, model := range registry.GetCodexFreeModels() {
		free[model.ID] = struct{}{}
	}
	for _, model := range registry.GetCodexProModels() {
		if _, listed := free[model.ID]; !listed {
			return model
		}
	}
	t.Skip("every Pro catalog model is also in the Free catalog")
	return nil
}

func TestLiveModelAdditionsCodexUseAnotherPlansCatalogDefinition(t *testing.T) {
	paid := paidOnlyCodexModel(t)
	additions := liveModelAdditions("codex", codexOAuthAuth("free", "", "t", "a", "free"), []discovery.Model{
		{ID: paid.ID, DisplayName: "Provider Name", Description: "Provider description.", ContextLength: 1, ThinkingLevels: []string{"low"}, InputModalities: []string{"text"}},
	})
	if len(additions) != 1 || !reflect.DeepEqual(additions[0], paid) {
		t.Fatalf("addition = %+v, want the catalog definition %+v unchanged", additions, paid)
	}
}

func TestSyncLiveModelsKeepsTheCatalogDefinitionOfAnotherPlansModel(t *testing.T) {
	paid := paidOnlyCodexModel(t)
	codex := newFakeModelList(t, byToken(map[string]string{
		"pro-token": `{"models":[{"slug":"` + paid.ID + `"}]}`,
		"free-token": `{"models":[{"slug":"` + paid.ID + `","display_name":"Approximate","description":"Approximate.","context_window":1000,
			"supported_reasoning_levels":[{"effort":"low"}],"input_modalities":["text"]}]}`,
	}))
	s := newLiveModelsTestService(liveModelsConfig(false, true))
	pro := codexOAuthAuth(t.Name()+"-pro", codex.server.URL, "pro-token", "acct-pro", "pro")
	free := codexOAuthAuth(t.Name()+"-free", codex.server.URL, "free-token", "acct-free", "free")
	putAuth(t, s, pro)
	putAuth(t, s, free)
	before := registry.LookupModelInfo(paid.ID, "codex")
	if before == nil {
		t.Fatalf("precondition: %s is not registered for codex", paid.ID)
	}

	syncLiveModelsAndWait(t, s, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	if registeredLiveModel(free.ID, paid.ID) == nil {
		t.Fatalf("the Free login did not register %s", paid.ID)
	}
	if after := registry.LookupModelInfo(paid.ID, "codex"); !reflect.DeepEqual(after, before) {
		t.Fatalf("the Free login's addition replaced the catalog definition of %s:\nbefore %+v\nafter  %+v", paid.ID, before, after)
	}
	putAuth(t, s, pro)
	if after := registry.LookupModelInfo(paid.ID, "codex"); !reflect.DeepEqual(after, before) {
		t.Fatalf("re-registering the Pro login changed the definition of %s: %+v", paid.ID, after)
	}
}

func TestRegistrationTakesTheCurrentCatalogDefinitionOfAnotherPlansModel(t *testing.T) {
	paid := paidOnlyCodexModel(t)
	s := newLiveModelsTestService(liveModelsConfig(false, true))
	pro := codexOAuthAuth(t.Name()+"-pro", "", "pro-token", "acct-pro", "pro")
	free := codexOAuthAuth(t.Name()+"-free", "", "free-token", "acct-free", "free")

	// The Free login's read predates the Pro catalog's entry for the model.
	s.liveModels.set(discovery.CredentialKey(free), []*ModelInfo{
		{ID: paid.ID, DisplayName: "Approximate", ContextLength: 1},
		{ID: "gpt-zz-unlisted", DisplayName: "Unlisted"},
	})
	putAuth(t, s, pro)
	putAuth(t, s, free)

	if got := registeredLiveModel(free.ID, paid.ID); got == nil || got.DisplayName != paid.DisplayName || got.ContextLength != paid.ContextLength {
		t.Fatalf("the Free login registered %+v, want the catalog definition %+v", got, paid)
	}
	if got := registry.LookupModelInfo(paid.ID, "codex"); got == nil || got.DisplayName != paid.DisplayName || got.ContextLength != paid.ContextLength {
		t.Fatalf("the shared definition is %+v, want the catalog definition %+v", got, paid)
	}
	if got := registeredLiveModel(free.ID, "gpt-zz-unlisted"); got == nil || got.DisplayName != "Unlisted" {
		t.Fatalf("the model no catalog lists is registered as %+v, want it as it was found", got)
	}
}

func TestWithLiveModelsKeepsCatalogEntries(t *testing.T) {
	s := newLiveModelsTestService(liveModelsConfig(true, false))
	auth := claudeOAuthAuth("with-live-models", "", "t", "a@example.com")
	catalogModel := &ModelInfo{ID: "claude-catalog", DisplayName: "Catalog"}
	s.liveModels.set(discovery.CredentialKey(auth), []*ModelInfo{{ID: "claude-catalog", DisplayName: "Live"}, {ID: "claude-live"}})

	models := s.withLiveModels(s.cfg, auth, []*ModelInfo{catalogModel})
	if len(models) != 2 || models[0] != catalogModel || models[0].DisplayName != "Catalog" || models[1].ID != "claude-live" {
		t.Fatalf("models = %+v, want the catalog entry kept and the new model appended", models)
	}
	if models[1] == s.liveModels.get(discovery.CredentialKey(auth))[1] {
		t.Fatal("the registered model shares the stored definition")
	}
	for name, cfg := range map[string]*internalconfig.Config{"setting off": liveModelsConfig(false, true), "nil config": nil} {
		if got := s.withLiveModels(cfg, auth, []*ModelInfo{catalogModel}); len(got) != 1 {
			t.Fatalf("%s: models = %+v, want the catalog alone", name, got)
		}
	}
	disabled := auth.Clone()
	disabled.Disabled = true
	if got := s.withLiveModels(s.cfg, disabled, []*ModelInfo{catalogModel}); len(got) != 1 {
		t.Fatalf("disabled credential models = %+v", got)
	}
	other := claudeOAuthAuth("with-live-models", "", "t", "b@example.com")
	if got := s.withLiveModels(s.cfg, other, []*ModelInfo{catalogModel}); len(got) != 1 {
		t.Fatalf("another account's models = %+v, want none of the first account's", got)
	}
	var nilService *Service
	if got := nilService.withLiveModels(s.cfg, auth, []*ModelInfo{catalogModel}); len(got) != 1 {
		t.Fatalf("nil service models = %+v", got)
	}
}

func TestSyncLiveModelsRegistersAndRoutesDiscoveredModels(t *testing.T) {
	knownClaude := registry.GetClaudeModels()[0].ID
	knownCodex := registry.GetCodexProModels()[0].ID
	claude := newFakeModelList(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") == "Bearer claude-b":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + knownClaude + `"}],"has_more":false}`))
		case r.URL.Query().Get("after_id") == "":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + knownClaude + `"},{"id":"claude-zz-live","display_name":"Claude Live","max_input_tokens":123456}],"has_more":true,"last_id":"claude-zz-live"}`))
		default:
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-zz-second-page"},{"id":"claude-zz-excluded"}],"has_more":false}`))
		}
	})
	codex := newFakeModelList(t, writeBody(`{"models":[{"slug":"`+knownCodex+`"},
		{"slug":"gpt-zz-live","display_name":"GPT Live","context_window":654321,"available_in_plans":["pro"]},
		{"slug":"gpt-zz-team","available_in_plans":["team"]}]}`))

	cfg := liveModelsConfig(true, true)
	cfg.OAuthExcludedModels = map[string][]string{"claude": {"claude-zz-excluded"}}
	s := newLiveModelsTestService(cfg)
	prefix := t.Name()
	claudeA := claudeOAuthAuth(prefix+"-claude-a", claude.server.URL, "claude-a", "a@example.com")
	claudeB := claudeOAuthAuth(prefix+"-claude-b", claude.server.URL, "claude-b", "b@example.com")
	codexA := codexOAuthAuth(prefix+"-codex", codex.server.URL, "codex-a", "acct-7", "pro")
	apiKey := &coreauth.Auth{ID: prefix + "-claude-key", Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey, "api_key": "claude-key", "base_url": claude.server.URL}}
	disabled := claudeOAuthAuth(prefix+"-claude-off", claude.server.URL, "claude-off", "off@example.com")
	disabled.Disabled, disabled.Status = true, coreauth.StatusDisabled
	for _, auth := range []*coreauth.Auth{claudeA, claudeB, codexA, apiKey, disabled} {
		putAuth(t, s, auth)
	}
	if providers := util.GetProviderName("claude-zz-live"); len(providers) != 0 {
		t.Fatalf("providers before the read = %v, want none", providers)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	syncLiveModelsAndWait(t, s, now)

	live := registeredLiveModel(claudeA.ID, "claude-zz-live")
	if live == nil || live.DisplayName != "Claude Live" || live.ContextLength != 123456 {
		t.Fatalf("discovered Claude model = %+v", live)
	}
	if registeredLiveModel(claudeA.ID, "claude-zz-second-page") == nil {
		t.Fatal("the model on the second page was not registered")
	}
	if registeredLiveModel(claudeA.ID, "claude-zz-excluded") != nil {
		t.Fatal("an excluded model was registered")
	}
	if registeredLiveModel(claudeA.ID, knownClaude) == nil || registeredLiveModel(claudeB.ID, knownClaude) == nil {
		t.Fatalf("catalog model %s was dropped", knownClaude)
	}
	if registeredLiveModel(claudeB.ID, "claude-zz-live") != nil {
		t.Fatal("a model one account reported was registered on another account")
	}
	if registeredLiveModel(codexA.ID, "gpt-zz-live") == nil || registeredLiveModel(codexA.ID, "gpt-zz-live").ContextLength != 654321 {
		t.Fatalf("discovered Codex model = %+v", registeredLiveModel(codexA.ID, "gpt-zz-live"))
	}
	if registeredLiveModel(codexA.ID, "gpt-zz-team") != nil {
		t.Fatal("a model of another plan was registered")
	}
	if !slices.Contains(util.GetProviderName("claude-zz-live"), "claude") {
		t.Fatalf("providers after the read = %v, want claude", util.GetProviderName("claude-zz-live"))
	}

	pages := claude.requests("claude-a")
	if len(pages) != 2 || pages[0].path != "/v1/models" || pages[0].query["limit"][0] != "1000" || pages[1].query["after_id"][0] != "claude-zz-live" {
		t.Fatalf("claude requests = %+v, want two pages", pages)
	}
	if got := pages[0].header; got.Get("Anthropic-Beta") != "oauth-2025-04-20" || got.Get("Anthropic-Version") != "2023-06-01" || !strings.HasPrefix(got.Get("User-Agent"), "claude-cli/") {
		t.Fatalf("claude request headers = %v", got)
	}
	codexRequests := codex.requests("codex-a")
	if len(codexRequests) != 1 || codexRequests[0].path != "/models" || codexRequests[0].query["client_version"][0] != helps.CodexClientVersion {
		t.Fatalf("codex requests = %+v", codexRequests)
	}
	if got := codexRequests[0].header; got.Get("Chatgpt-Account-Id") != "acct-7" || got.Get("Originator") != helps.CodexOriginator || got.Get("User-Agent") != helps.CodexUserAgent {
		t.Fatalf("codex request headers = %v", got)
	}
	if len(claude.requests("claude-key")) != 0 || len(claude.requests("claude-off")) != 0 {
		t.Fatal("an API-key or disabled credential was read")
	}

	// The new model routes to the account that reported it, and only there.
	var mu sync.Mutex
	var picked []string
	s.coreManager.RegisterExecutor(&funcIssue7431Executor{provider: "claude", onExec: func(auth *coreauth.Auth) {
		mu.Lock()
		picked = append(picked, auth.ID)
		mu.Unlock()
	}})
	for i := 0; i < 4; i++ {
		if _, errExecute := s.coreManager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: "claude-zz-live"}, cliproxyexecutor.Options{}); errExecute != nil {
			t.Fatalf("Execute(claude-zz-live) error = %v", errExecute)
		}
	}
	mu.Lock()
	routed := slices.Clone(picked)
	mu.Unlock()
	if len(routed) != 4 || slices.ContainsFunc(routed, func(id string) bool { return id != claudeA.ID }) {
		t.Fatalf("claude-zz-live routed to %v, want only %s", routed, claudeA.ID)
	}

	// Nothing is read again before the interval; everything is after it.
	syncLiveModelsAndWait(t, s, now.Add(liveModelSyncInterval-time.Second))
	if len(claude.requests("claude-a")) != 2 || len(codex.requests("codex-a")) != 1 {
		t.Fatal("a credential was read again before its interval")
	}
	syncLiveModelsAndWait(t, s, now.Add(liveModelSyncInterval))
	if len(claude.requests("claude-a")) != 4 || len(codex.requests("codex-a")) != 2 {
		t.Fatal("a credential was not read again after its interval")
	}
}

func TestSyncLiveModelsUsesTheCredentialsTransport(t *testing.T) {
	claude := newFakeModelList(t, writeBody(`{"data":[{"id":"claude-zz-live"}]}`))
	codex := newFakeModelList(t, writeBody(`{"models":[{"slug":"gpt-zz-live"}]}`))
	s := newLiveModelsTestService(liveModelsConfig(true, true))
	var mu sync.Mutex
	carried := make(map[string]string)
	s.coreManager.SetRoundTripperProvider(copilotAccountTransport(func(auth *coreauth.Auth) http.RoundTripper {
		return copilotCatalogTransport(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			carried[auth.ID] = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			mu.Unlock()
			return http.DefaultTransport.RoundTrip(r)
		})
	}))
	claudeAuth := claudeOAuthAuth(t.Name()+"-claude", claude.server.URL, "claude-a", "a@example.com")
	codexAuth := codexOAuthAuth(t.Name()+"-codex", codex.server.URL, "codex-a", "acct-1", "pro")
	putAuth(t, s, claudeAuth)
	putAuth(t, s, codexAuth)
	syncLiveModelsAndWait(t, s, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))

	mu.Lock()
	defer mu.Unlock()
	if want := map[string]string{claudeAuth.ID: "claude-a", codexAuth.ID: "codex-a"}; !reflect.DeepEqual(carried, want) {
		t.Fatalf("the credentials' transports carried %v, want %v", carried, want)
	}
}

func TestSyncLiveModelsReregistersChangedDefinitions(t *testing.T) {
	claude := newFakeModelList(t, writeBody(`{"data":[{"id":"claude-zz-live","display_name":"Before","max_input_tokens":1000}]}`))
	s := newLiveModelsTestService(liveModelsConfig(true, false))
	auth := claudeOAuthAuth(t.Name(), claude.server.URL, "claude-a", "a@example.com")
	putAuth(t, s, auth)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	syncLiveModelsAndWait(t, s, now)
	if model := registeredLiveModel(auth.ID, "claude-zz-live"); model == nil || model.DisplayName != "Before" {
		t.Fatalf("model = %+v", model)
	}
	claude.setRespond(writeBody(`{"data":[{"id":"claude-zz-live","display_name":"After","max_input_tokens":2000}]}`))
	syncLiveModelsAndWait(t, s, now.Add(liveModelSyncInterval))
	if model := registeredLiveModel(auth.ID, "claude-zz-live"); model == nil || model.DisplayName != "After" || model.ContextLength != 2000 {
		t.Fatalf("model after its definition changed = %+v", model)
	}
}

func TestSyncLiveModelsFailureKeepsModelsAndBacksOff(t *testing.T) {
	codex := newFakeModelList(t, writeBody(`{"models":[{"slug":"gpt-zz-live"}]}`))
	s := newLiveModelsTestService(liveModelsConfig(false, true))
	auth := codexOAuthAuth(t.Name(), codex.server.URL, "codex-a", "acct-1", "pro")
	putAuth(t, s, auth)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	syncLiveModelsAndWait(t, s, now)
	if registeredLiveModel(auth.ID, "gpt-zz-live") == nil {
		t.Fatal("the discovered model was not registered")
	}

	for i, respond := range []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		writeBody(`{"detail":"temporarily unavailable"}`),
	} {
		codex.setRespond(respond)
		failedAt := now.Add(time.Duration(i+1) * liveModelSyncInterval)
		syncLiveModelsAndWait(t, s, failedAt)
		reads := len(codex.requests("codex-a"))
		if registeredLiveModel(auth.ID, "gpt-zz-live") == nil {
			t.Fatalf("failure %d dropped the models found before", i)
		}
		syncLiveModelsAndWait(t, s, failedAt.Add(liveModelSyncRetryBackoff-time.Second))
		if len(codex.requests("codex-a")) != reads {
			t.Fatalf("failure %d was retried before the backoff", i)
		}
		syncLiveModelsAndWait(t, s, failedAt.Add(liveModelSyncRetryBackoff))
		if len(codex.requests("codex-a")) != reads+1 {
			t.Fatalf("failure %d was not retried after the backoff", i)
		}
	}
}

func TestSyncLiveModelsStalledReadHoldsUpOnlyItsCredential(t *testing.T) {
	release := make(chan struct{})
	stalled := newFakeModelList(t, func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-zz-slow"}]}`))
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	fast := newFakeModelList(t, writeBody(`{"data":[{"id":"claude-zz-fast"}]}`))
	s := newLiveModelsTestService(liveModelsConfig(true, false))
	slowAuth := claudeOAuthAuth(t.Name()+"-slow", stalled.server.URL, "claude-slow", "slow@example.com")
	fastAuth := claudeOAuthAuth(t.Name()+"-fast", fast.server.URL, "claude-fast", "fast@example.com")
	putAuth(t, s, slowAuth)
	putAuth(t, s, fastAuth)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	s.syncLiveModels(context.Background(), now)
	waitClosed(t, s.liveModels.readDone(discovery.CredentialKey(fastAuth)))
	if registeredLiveModel(fastAuth.ID, "claude-zz-fast") == nil {
		t.Fatal("the fast credential waited for the stalled one")
	}

	// Due again while the stalled read still runs: only the fast one is read.
	s.syncLiveModels(context.Background(), now.Add(liveModelSyncInterval))
	waitClosed(t, s.liveModels.readDone(discovery.CredentialKey(fastAuth)))
	if got := len(fast.requests("claude-fast")); got != 2 {
		t.Fatalf("fast credential reads = %d, want 2", got)
	}
	if got := len(stalled.requests("claude-slow")); got != 1 {
		t.Fatalf("stalled credential reads = %d, want 1 while the first is running", got)
	}

	close(release)
	waitClosed(t, s.liveModels.readDone(discovery.CredentialKey(slowAuth)))
	if registeredLiveModel(slowAuth.ID, "claude-zz-slow") == nil {
		t.Fatal("the stalled read's models were not registered once it answered")
	}
}

// capabilityExecutor records what each request it executes was bound to.
type capabilityExecutor struct {
	funcIssue7431Executor
	models []string
	bound  []*ModelInfo
	bodies []string
}

func (e *capabilityExecutor) Execute(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	info, _ := coreauth.ResolvedModelInfo(req)
	body, errApply := helps.ApplyRequestThinking(req.Payload, req, opts, "openai-response", "codex", e.provider)
	e.models, e.bound, e.bodies = append(e.models, req.Model), append(e.bound, info), append(e.bodies, string(body))
	return cliproxyexecutor.Response{Payload: []byte(`{}`)}, errApply
}

func TestLiveModelsKeepTheirCapabilitiesUnderAnotherName(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, alias, route string
	}{
		{"the provider's name", "", "", "%s"},
		{"a forced prefix", "team", "", "team/%s"},
		{"an alias", "", "renamed", "renamed"},
		{"an alias behind a forced prefix", "team", "renamed", "team/renamed"},
	} {
		for provider, live := range map[string]struct{ id, body string }{
			"claude": {"claude-zz-live", `{"data":[{"id":"claude-zz-live","max_input_tokens":654321}]}`},
			"codex": {"gpt-zz-live", `{"models":[{"slug":"gpt-zz-live","visibility":"list","context_window":654321,"supports_reasoning_effort_updates":true,
				"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]}]}`},
		} {
			t.Run(tc.name+"/"+provider, func(t *testing.T) {
				server := newFakeModelList(t, writeBody(live.body)).server
				cfg := liveModelsConfig(true, true)
				cfg.ForceModelPrefix = true
				if tc.alias != "" {
					cfg.OAuthModelAlias = map[string][]internalconfig.OAuthModelAlias{provider: {{Name: live.id, Alias: tc.alias}}}
				}
				s := newLiveModelsTestService(cfg)
				s.coreManager.SetConfig(cfg)
				s.coreManager.SetOAuthModelAlias(cfg.OAuthModelAlias)
				auth := claudeOAuthAuth(t.Name(), server.URL, "token", "a@example.com")
				if provider == "codex" {
					auth = codexOAuthAuth(t.Name(), server.URL, "token", "acct-1", "pro")
				}
				auth.Prefix = tc.prefix
				putAuth(t, s, auth)
				syncLiveModelsAndWait(t, s, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))

				executor := &capabilityExecutor{funcIssue7431Executor: funcIssue7431Executor{provider: provider}}
				s.coreManager.RegisterExecutor(executor)
				route := strings.ReplaceAll(tc.route, "%s", live.id)
				payload := []byte(`{"input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]}`)
				if _, errExecute := s.coreManager.Execute(context.Background(), []string{provider}, cliproxyexecutor.Request{Model: route, Payload: payload}, cliproxyexecutor.Options{}); errExecute != nil {
					t.Fatalf("Execute(%s) error = %v", route, errExecute)
				}
				if len(executor.models) != 1 || executor.models[0] != live.id {
					t.Fatalf("executed models = %v, want %s", executor.models, live.id)
				}
				if provider == "codex" && !strings.Contains(executor.bodies[0], "configuration_update") {
					t.Fatalf("the request lost its configuration_update item: %s", executor.bodies[0])
				}
				if info := executor.bound[0]; info == nil || info.ID != live.id || info.ContextLength != 654321 {
					t.Fatalf("bound definition = %+v, want what the provider reported", info)
				}
			})
		}
	}
}

func TestSyncLiveModelsSettingOffRemovesAdditions(t *testing.T) {
	knownClaude := registry.GetClaudeModels()[0].ID
	claude := newFakeModelList(t, writeBody(`{"data":[{"id":"claude-zz-live"}]}`))
	codex := newFakeModelList(t, writeBody(`{"models":[{"slug":"gpt-zz-live"}]}`))
	cfg := liveModelsConfig(true, true)
	s := newLiveModelsTestService(cfg)
	claudeAuth := claudeOAuthAuth(t.Name()+"-claude", claude.server.URL, "claude-a", "a@example.com")
	codexAuth := codexOAuthAuth(t.Name()+"-codex", codex.server.URL, "codex-a", "acct-1", "pro")
	putAuth(t, s, claudeAuth)
	putAuth(t, s, codexAuth)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	syncLiveModelsAndWait(t, s, now)
	if registeredLiveModel(claudeAuth.ID, "claude-zz-live") == nil || registeredLiveModel(codexAuth.ID, "gpt-zz-live") == nil {
		t.Fatal("the discovered models were not registered")
	}

	s.cfgMu.Lock()
	s.cfg = liveModelsConfig(false, true)
	s.cfgMu.Unlock()
	syncLiveModelsAndWait(t, s, now.Add(liveModelSyncTick))
	if registeredLiveModel(claudeAuth.ID, "claude-zz-live") != nil {
		t.Fatal("the Claude addition stayed after the setting was turned off")
	}
	if registeredLiveModel(claudeAuth.ID, knownClaude) == nil {
		t.Fatal("turning the setting off dropped a catalog model")
	}
	if registeredLiveModel(codexAuth.ID, "gpt-zz-live") == nil {
		t.Fatal("turning the Claude setting off removed a Codex addition")
	}

	// Turned on again, the credential is read at the next check.
	s.cfgMu.Lock()
	s.cfg = liveModelsConfig(true, true)
	s.cfgMu.Unlock()
	syncLiveModelsAndWait(t, s, now.Add(2*liveModelSyncTick))
	if len(claude.requests("claude-a")) != 2 || registeredLiveModel(claudeAuth.ID, "claude-zz-live") == nil {
		t.Fatal("the credential was not read again when the setting was turned back on")
	}
}

func TestSyncLiveModelsBindsAdditionsToTheLogin(t *testing.T) {
	claude := newFakeModelList(t, byToken(map[string]string{
		"token-a":         `{"data":[{"id":"claude-zz-account-a"}]}`,
		"token-a-renewed": `{"data":[{"id":"claude-zz-account-a"}]}`,
		"token-b":         `{"data":[{"id":"claude-zz-account-b"}]}`,
	}))
	s := newLiveModelsTestService(liveModelsConfig(true, false))
	id := t.Name()
	putAuth(t, s, claudeOAuthAuth(id, claude.server.URL, "token-a", "a@example.com"))
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	syncLiveModelsAndWait(t, s, now)
	if registeredLiveModel(id, "claude-zz-account-a") == nil {
		t.Fatal("account A's model was not registered")
	}

	// A token refresh keeps the additions and the schedule.
	putAuth(t, s, claudeOAuthAuth(id, claude.server.URL, "token-a-renewed", "a@example.com"))
	if registeredLiveModel(id, "claude-zz-account-a") == nil {
		t.Fatal("a token refresh dropped the additions")
	}
	syncLiveModelsAndWait(t, s, now.Add(liveModelSyncTick))
	if len(claude.requests("token-a-renewed")) != 0 {
		t.Fatal("a token refresh started a read before the interval")
	}

	// Another account's login in the same file starts with nothing and is read
	// at the next check.
	putAuth(t, s, claudeOAuthAuth(id, claude.server.URL, "token-b", "b@example.com"))
	if registeredLiveModel(id, "claude-zz-account-a") != nil {
		t.Fatal("account A's model stayed on account B's login")
	}
	syncLiveModelsAndWait(t, s, now.Add(2*liveModelSyncTick))
	if registeredLiveModel(id, "claude-zz-account-b") == nil || registeredLiveModel(id, "claude-zz-account-a") != nil {
		t.Fatal("account B's login does not carry exactly its own model")
	}

	// A disabled credential loses its additions and is read afresh when it is
	// enabled again.
	disabled := claudeOAuthAuth(id, claude.server.URL, "token-b", "b@example.com")
	disabled.Disabled, disabled.Status = true, coreauth.StatusDisabled
	putAuth(t, s, disabled)
	syncLiveModelsAndWait(t, s, now.Add(3*liveModelSyncTick))
	if got := s.liveModels.get(discovery.CredentialKey(disabled)); len(got) != 0 {
		t.Fatalf("a disabled credential kept its additions: %+v", got)
	}
	putAuth(t, s, claudeOAuthAuth(id, claude.server.URL, "token-b", "b@example.com"))
	if registeredLiveModel(id, "claude-zz-account-b") != nil {
		t.Fatal("a re-enabled credential got its additions back without a read")
	}
	syncLiveModelsAndWait(t, s, now.Add(4*liveModelSyncTick))
	if len(claude.requests("token-b")) != 2 || registeredLiveModel(id, "claude-zz-account-b") == nil {
		t.Fatal("a re-enabled credential was not read at the next check")
	}

	// A removed credential loses its additions and schedule.
	key := discovery.CredentialKey(claudeOAuthAuth(id, claude.server.URL, "token-b", "b@example.com"))
	s.applyCoreAuthRemoval(context.Background(), id)
	syncLiveModelsAndWait(t, s, now.Add(5*liveModelSyncTick))
	s.liveModels.mu.Lock()
	_, hasAdditions := s.liveModels.additions[key]
	_, hasSchedule := s.liveModels.next[key]
	s.liveModels.mu.Unlock()
	if hasAdditions || hasSchedule {
		t.Fatal("a removed credential kept its additions or schedule")
	}
}

func TestSyncLiveModelsBindsAdditionsToTheClaudeOrganization(t *testing.T) {
	claude := newFakeModelList(t, byToken(map[string]string{
		"token-a": `{"data":[{"id":"claude-zz-organization-a"}]}`,
		"token-b": `{"data":[{"id":"claude-zz-organization-b"}]}`,
	}))
	s := newLiveModelsTestService(liveModelsConfig(true, false))
	id := t.Name()
	putAuth(t, s, claudeOrganizationAuth(id, claude.server.URL, "token-a", "org-a"))
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	syncLiveModelsAndWait(t, s, now)
	if registeredLiveModel(id, "claude-zz-organization-a") == nil {
		t.Fatal("organization A's model was not registered")
	}

	putAuth(t, s, claudeOrganizationAuth(id, claude.server.URL, "token-b", "org-b"))
	if registeredLiveModel(id, "claude-zz-organization-a") != nil {
		t.Fatal("organization A's model stayed on organization B's login")
	}
	syncLiveModelsAndWait(t, s, now.Add(liveModelSyncTick))
	if registeredLiveModel(id, "claude-zz-organization-b") == nil || registeredLiveModel(id, "claude-zz-organization-a") != nil {
		t.Fatal("organization B's login does not carry exactly its own model")
	}
}

func TestSyncLiveModelsBindsAdditionsToTheCodexWorkspaceOverride(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	codex := newFakeModelList(t, func(w http.ResponseWriter, r *http.Request) {
		workspace := r.Header.Get("Chatgpt-Account-Id")
		if workspace == "workspace-b" {
			close(started)
			<-release
		}
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-zz-` + workspace + `","visibility":"list"}]}`))
	})
	s := newLiveModelsTestService(liveModelsConfig(false, true))
	id := t.Name()
	login := func(workspace string) *coreauth.Auth {
		auth := codexOAuthAuth(id, codex.server.URL, "token", "acct-1", "pro")
		auth.Attributes["header:Chatgpt-Account-Id"] = workspace
		return auth
	}
	putAuth(t, s, login("workspace-a"))
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	syncLiveModelsAndWait(t, s, now)
	if registeredLiveModel(id, "gpt-zz-workspace-a") == nil {
		t.Fatal("workspace A's model was not registered")
	}

	// The same login pointed at another workspace drops the first one's models
	// at once, and is read at the next check.
	putAuth(t, s, login("workspace-b"))
	if registeredLiveModel(id, "gpt-zz-workspace-a") != nil {
		t.Fatal("workspace A's model stayed after the login was pointed at workspace B")
	}
	s.syncLiveModels(context.Background(), now.Add(liveModelSyncTick))
	waitClosed(t, started)

	// Workspace B's answer arrives after the login moved on to workspace C.
	putAuth(t, s, login("workspace-c"))
	close(release)
	waitLiveModelReads(t, s)
	if registeredLiveModel(id, "gpt-zz-workspace-b") != nil {
		t.Fatal("workspace B's late answer was registered for workspace C")
	}
	syncLiveModelsAndWait(t, s, now.Add(2*liveModelSyncTick))
	if registeredLiveModel(id, "gpt-zz-workspace-c") == nil || registeredLiveModel(id, "gpt-zz-workspace-b") != nil {
		t.Fatal("the login does not carry exactly workspace C's model")
	}
}

func TestSyncLiveModelsDiscardsReadsThatFinishLate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, s *Service, id, baseURL string)
	}{
		{"credential replaced by another account", func(t *testing.T, s *Service, id, baseURL string) {
			putAuth(t, s, claudeOAuthAuth(id, baseURL, "token-b", "b@example.com"))
		}},
		{"credential replaced by another organization's login of the same account", func(t *testing.T, s *Service, id, baseURL string) {
			putAuth(t, s, claudeOrganizationAuth(id, baseURL, "token-b", "org-b"))
		}},
		{"credential removed", func(_ *testing.T, s *Service, id, _ string) {
			s.applyCoreAuthRemoval(context.Background(), id)
		}},
		{"setting turned off", func(_ *testing.T, s *Service, _, _ string) {
			s.cfgMu.Lock()
			s.cfg = liveModelsConfig(false, false)
			s.cfgMu.Unlock()
		}},
	} {
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			t.Run(tc.name+"/"+http.StatusText(status), func(t *testing.T) {
				release := make(chan struct{})
				claude := newFakeModelList(t, func(w http.ResponseWriter, _ *http.Request) {
					<-release
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"data":[{"id":"claude-zz-late"}]}`))
				})
				s := newLiveModelsTestService(liveModelsConfig(true, false))
				id := t.Name()
				first := claudeOrganizationAuth(id, claude.server.URL, "token-a", "org-a")
				putAuth(t, s, first)

				now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
				s.syncLiveModels(context.Background(), now)
				tc.change(t, s, id, claude.server.URL)
				close(release)
				waitClosed(t, s.liveModels.readDone(discovery.CredentialKey(first)))

				if registeredLiveModel(id, "claude-zz-late") != nil {
					t.Fatal("a read that finished after its credential changed was registered")
				}
				if got := s.liveModels.get(discovery.CredentialKey(first)); len(got) != 0 {
					t.Fatalf("a late read was stored: %+v", got)
				}

				// The discarded read must not delay the login if it comes back.
				s.cfgMu.Lock()
				s.cfg = liveModelsConfig(true, false)
				s.cfgMu.Unlock()
				putAuth(t, s, first)
				syncLiveModelsAndWait(t, s, now.Add(liveModelSyncTick))
				if got := len(claude.requests("token-a")); got != 2 {
					t.Fatalf("reads of the restored login = %d, want 2", got)
				}
			})
		}
	}
}

func TestStartLiveModelSyncWithoutManager(t *testing.T) {
	var nilService *Service
	nilService.startLiveModelSync(context.Background())
	nilService.syncLiveModels(context.Background(), time.Now())
	(&Service{}).startLiveModelSync(context.Background())
}

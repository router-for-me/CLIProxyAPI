package cliproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	unseenClaudeModel     = "claude-opus-99"
	unseenClaudeModelJSON = `{"type":"model","id":"claude-opus-99","display_name":"Claude Opus 99","created_at":"2030-01-02T00:00:00Z",
		"lifecycle":"active","max_input_tokens":2000000,"max_tokens":256000,"capabilities":{
		"effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":null,"max":{"supported":true}},
		"image_input":{"supported":true},"server_tools":{"supported":true,"web_search":{"supported":true}},
		"thinking":{"supported":true,"types":{"adaptive":{"supported":true},"between_tools":{"supported":false},"disabled":{"supported":false},"enabled":{"supported":false}}}}}`
)

func claudeModelsBody(models ...string) string {
	return `{"data":[` + strings.Join(models, ",") + `],"has_more":false}`
}

// claudeModelsUpstream stands in for api.anthropic.com below the real Claude executor.
type claudeModelsUpstream struct {
	mu       sync.Mutex
	respond  func(*http.Request) (int, string, error)
	requests []*http.Request
}

func (u *claudeModelsUpstream) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return u }

func (u *claudeModelsUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	u.mu.Lock()
	u.requests = append(u.requests, req)
	respond := u.respond
	u.mu.Unlock()
	status, body, err := respond(req)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func (u *claudeModelsUpstream) set(respond func(*http.Request) (int, string, error)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.respond = respond
}

func (u *claudeModelsUpstream) reply(status int, body string) {
	u.set(func(*http.Request) (int, string, error) { return status, body, nil })
}

func (u *claudeModelsUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

func newClaudeModelsTestService(t *testing.T, cfg *config.Config) (*Service, *claudeModelsUpstream) {
	t.Helper()
	upstream := &claudeModelsUpstream{}
	upstream.reply(http.StatusOK, claudeModelsBody(unseenClaudeModelJSON))
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetRoundTripperProvider(upstream)
	manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
	return &Service{cfg: cfg, coreManager: manager}, upstream
}

func addClaudeModelsTestAuth(t *testing.T, s *Service, id string, mutate func(*coreauth.Auth)) *coreauth.Auth {
	t.Helper()
	auth := &coreauth.Auth{
		ID: id, Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth},
		Metadata: map[string]any{
			"type": "claude", "email": id + "@example.com", "access_token": "sk-ant-oat-" + id, "refresh_token": "refresh-" + id,
		},
	}
	if mutate != nil {
		mutate(auth)
	}
	registered, err := s.coreManager.Register(coreauth.WithSkipPersist(t.Context()), auth)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	s.registerModelsForAuth(t.Context(), registered)
	return registered
}

// scanClaudeModels runs one discovery pass and waits for its reads to be applied.
func scanClaudeModels(t *testing.T, s *Service, now time.Time) {
	t.Helper()
	for _, id := range s.coreManager.IDsByProvider("claude") {
		auth, ok := s.coreManager.GetByID(id)
		if !ok || !claudeModelDiscoveryEligible(s.currentConfig(), auth) {
			continue
		}
		if ctx, entry := s.claudeModels.begin(t.Context(), auth, now); entry != nil {
			s.refreshDiscoveredClaudeModels(ctx, auth, entry, now)
		}
	}
	s.discoverClaudeModels(t.Context(), now)
}

func claudeTestModel(id, model string) *ModelInfo {
	for _, info := range registry.GetGlobalRegistry().GetModelsForClient(id) {
		if info.ID == model {
			return info
		}
	}
	return nil
}

func TestClaudeDiscoveryRoutesUnseenModelOnlyToLoginsThatListIt(t *testing.T) {
	s, upstream := newClaudeModelsTestService(t, &config.Config{})
	catalogID := registry.GetClaudeModels()[0].ID
	upstream.set(func(req *http.Request) (int, string, error) {
		if req.Header.Get("Authorization") != "Bearer sk-ant-oat-claude-listed" {
			return http.StatusOK, claudeModelsBody(), nil
		}
		return http.StatusOK, claudeModelsBody(unseenClaudeModelJSON,
			`{"id":"`+catalogID+`","display_name":"Provider name","lifecycle":"active"}`,
			`{"id":"claude-retiring-99","lifecycle":"deprecated"}`,
			`{"id":"gpt-99","lifecycle":"active"}`), nil
	})
	addClaudeModelsTestAuth(t, s, "claude-listed", nil)
	addClaudeModelsTestAuth(t, s, "claude-unlisted", nil)
	addClaudeModelsTestAuth(t, s, "claude-key", func(auth *coreauth.Auth) {
		auth.Attributes = map[string]string{coreauth.AttributeAPIKey: "sk-ant-api"}
		auth.Metadata = nil
	})
	catalogModel := claudeTestModel("claude-listed", catalogID)
	if providers := util.GetProviderName(unseenClaudeModel); len(providers) != 0 {
		t.Fatalf("unseen model already routes to %v", providers)
	}

	scanClaudeModels(t, s, time.Now())

	if providers := util.GetProviderName(unseenClaudeModel); !slices.Equal(providers, []string{"claude"}) {
		t.Fatalf("unseen model providers = %v, want claude", providers)
	}
	got := claudeTestModel("claude-listed", unseenClaudeModel)
	if got == nil {
		t.Fatal("listed model was not registered")
	}
	if got.DisplayName != "Claude Opus 99" || got.Created != 1893542400 || got.ContextLength != 2000000 || got.MaxCompletionTokens != 256000 ||
		!slices.Equal(got.SupportedInputModalities, []string{"text", "image"}) ||
		got.NativeCapabilities == nil || got.NativeCapabilities.WebSearch == nil || !*got.NativeCapabilities.WebSearch ||
		!reflect.DeepEqual(got.Thinking, &registry.ThinkingSupport{DynamicAllowed: true, Levels: []string{"low", "medium", "high", "max"}}) {
		t.Fatalf("unexpected metadata: %+v thinking=%+v", got, got.Thinking)
	}
	for _, id := range []string{"claude-unlisted", "claude-key"} {
		if claudeTestModel(id, unseenClaudeModel) != nil {
			t.Errorf("%s received another account's model", id)
		}
	}
	for _, model := range []string{"claude-retiring-99", "gpt-99"} {
		if claudeTestModel("claude-listed", model) != nil {
			t.Errorf("%s must not be registered", model)
		}
	}
	if after := claudeTestModel("claude-listed", catalogID); !reflect.DeepEqual(after, catalogModel) {
		t.Errorf("catalog metadata changed: %+v, want %+v", after, catalogModel)
	}
	if upstream.count() != 2 {
		t.Fatalf("requests = %d, want one per OAuth login", upstream.count())
	}
	req := upstream.requests[0]
	if req.URL.Host != "api.anthropic.com" || req.URL.Path != "/v1/models" || req.Header.Get("Anthropic-Version") == "" ||
		req.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" || !strings.HasPrefix(req.Header.Get("User-Agent"), "claude-cli/") {
		t.Fatalf("unexpected request: %s %v", req.URL, req.Header.Get("User-Agent"))
	}
	if _, bounded := req.Context().Deadline(); bounded {
		t.Fatal("model listing must not set a deadline")
	}

	// A model that the account no longer lists is withdrawn by the next read.
	upstream.reply(http.StatusOK, claudeModelsBody())
	scanClaudeModels(t, s, time.Now().Add(claudeModelDiscoveryInterval/2))
	if claudeTestModel("claude-listed", unseenClaudeModel) == nil || upstream.count() != 2 {
		t.Fatal("list was read again before it was due")
	}
	scanClaudeModels(t, s, time.Now().Add(claudeModelDiscoveryInterval+time.Minute))
	if claudeTestModel("claude-listed", unseenClaudeModel) != nil {
		t.Fatal("withdrawn model is still registered")
	}
}

func TestClaudeDiscoveryAppliesExclusionsAliasesAndPrefix(t *testing.T) {
	s, _ := newClaudeModelsTestService(t, &config.Config{
		OAuthModelAlias: map[string][]config.OAuthModelAlias{"claude": {{Name: unseenClaudeModel, Alias: "newest-opus", Fork: true}}},
	})
	addClaudeModelsTestAuth(t, s, "claude-allowed", func(auth *coreauth.Auth) { auth.Prefix = "team" })
	addClaudeModelsTestAuth(t, s, "claude-excluded", func(auth *coreauth.Auth) {
		auth.Attributes["excluded_models"] = "claude-opus-9*"
	})
	scanClaudeModels(t, s, time.Now())
	for _, model := range []string{unseenClaudeModel, "team/" + unseenClaudeModel, "newest-opus"} {
		if claudeTestModel("claude-allowed", model) == nil {
			t.Errorf("%s is not registered", model)
		}
		if claudeTestModel("claude-excluded", model) != nil {
			t.Errorf("%s ignores the exclusion", model)
		}
	}
}

func TestClaudeDiscoveryFailuresKeepKnownModels(t *testing.T) {
	for name, failure := range map[string]struct {
		status int
		body   string
		err    error
		retry  time.Duration
	}{
		"network":         {err: errors.New("connection refused"), retry: claudeModelDiscoveryRetryDelay},
		"server error":    {status: 500, body: `{}`, retry: claudeModelDiscoveryRetryDelay},
		"expired token":   {status: 401, body: `{}`, retry: claudeModelDiscoveryRetryDelay},
		"missing scope":   {status: 403, body: `{}`, retry: claudeModelDiscoveryInterval},
		"no list":         {status: 200, body: `{"type":"error"}`, retry: claudeModelDiscoveryRetryDelay},
		"malformed":       {status: 200, body: `{"data":[`, retry: claudeModelDiscoveryRetryDelay},
		"incomplete list": {status: 200, body: `{"data":[],"has_more":true}`, retry: claudeModelDiscoveryRetryDelay},
	} {
		t.Run(name, func(t *testing.T) {
			s, upstream := newClaudeModelsTestService(t, &config.Config{})
			fail := func(*http.Request) (int, string, error) { return failure.status, failure.body, failure.err }
			upstream.set(fail)
			addClaudeModelsTestAuth(t, s, "claude-failing", nil)
			now := time.Now()
			scanClaudeModels(t, s, now)
			if got, want := len(registry.GetGlobalRegistry().GetModelsForClient("claude-failing")), len(registry.GetClaudeModels()); got != want {
				t.Fatalf("models after failed first read = %d, want the %d catalog models", got, want)
			}
			scanClaudeModels(t, s, now.Add(failure.retry-time.Minute))
			if upstream.count() != 1 {
				t.Fatal("failed read was retried too early")
			}

			upstream.reply(http.StatusOK, claudeModelsBody(unseenClaudeModelJSON))
			now = now.Add(failure.retry + time.Minute)
			scanClaudeModels(t, s, now)
			if claudeTestModel("claude-failing", unseenClaudeModel) == nil {
				t.Fatal("retry did not register the model")
			}
			upstream.set(fail)
			now = now.Add(claudeModelDiscoveryInterval + time.Minute)
			scanClaudeModels(t, s, now)
			if upstream.count() != 3 || claudeTestModel("claude-failing", unseenClaudeModel) == nil {
				t.Fatal("failed read dropped the last good list")
			}
		})
	}
}

func TestClaudeDiscoveryReadsAllPages(t *testing.T) {
	s, upstream := newClaudeModelsTestService(t, &config.Config{})
	upstream.set(func(req *http.Request) (int, string, error) {
		if req.URL.Query().Get("after_id") == "" {
			return http.StatusOK, `{"data":[{"id":"claude-page-1"}],"has_more":true,"last_id":"claude-page-1"}`, nil
		}
		return http.StatusOK, claudeModelsBody(unseenClaudeModelJSON), nil
	})
	addClaudeModelsTestAuth(t, s, "claude-pages", nil)
	scanClaudeModels(t, s, time.Now())
	first := claudeTestModel("claude-pages", "claude-page-1")
	if first == nil || claudeTestModel("claude-pages", unseenClaudeModel) == nil {
		t.Fatal("paginated models are missing")
	}
	if !first.UserDefined || first.Thinking != nil {
		t.Fatal("a model without capability data must pass thinking through")
	}
}

func TestClaudeDiscoveryYieldsToOfficialCatalog(t *testing.T) {
	s, _ := newClaudeModelsTestService(t, &config.Config{})
	s.registerModelRefreshCallback()
	t.Cleanup(func() { registry.SetModelRefreshCallback(nil) })
	addClaudeModelsTestAuth(t, s, "claude-official", nil)
	scanClaudeModels(t, s, time.Now())
	if got := claudeTestModel("claude-official", unseenClaudeModel); got == nil || got.DisplayName != "Claude Opus 99" {
		t.Fatalf("model was not discovered: %+v", got)
	}

	publish := claudeTestCatalogPublisher(t)
	publish(append(registry.GetClaudeModels(), &registry.ModelInfo{ID: unseenClaudeModel, Object: "model", Type: "claude", OwnedBy: "anthropic",
		DisplayName: "Official Opus 99", ContextLength: 1500000}))
	got := claudeTestModel("claude-official", unseenClaudeModel)
	if got == nil || got.DisplayName != "Official Opus 99" || got.ContextLength != 1500000 || got.Thinking != nil {
		t.Fatalf("official metadata did not replace discovered metadata: %+v", got)
	}
}

func claudeTestCatalogPublisher(t *testing.T) func([]*registry.ModelInfo) {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "internal", "registry", "models"))
	if err != nil {
		t.Fatal(err)
	}
	original := registry.CatalogSources{Catalog: filepath.Join(dir, "models.json"), CodexCatalog: filepath.Join(dir, "codex_client_models.json"), DevinCatalog: filepath.Join(dir, "devin_models.json")}
	raw, err := os.ReadFile(original.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, errRestore := registry.RefreshModelCatalogsWithPolicy(context.Background(), original, false); errRestore != nil {
			t.Error(errRestore)
		}
	})
	sources := original
	sources.Catalog = filepath.Join(t.TempDir(), "models.json")
	return func(models []*registry.ModelInfo) {
		t.Helper()
		doc := ojson.NewDoc(raw)
		if errSet := doc.Set("claude", models); errSet != nil {
			t.Fatal(errSet)
		}
		if errWrite := os.WriteFile(sources.Catalog, doc.Bytes(), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		if _, errRefresh := registry.RefreshModelCatalogsWithPolicy(t.Context(), sources, false); errRefresh != nil {
			t.Fatal(errRefresh)
		}
	}
}

func TestClaudeDiscoveryRespectsCustomCatalog(t *testing.T) {
	s, upstream := newClaudeModelsTestService(t, &config.Config{})
	addClaudeModelsTestAuth(t, s, "claude-custom", nil)
	scanClaudeModels(t, s, time.Now())
	if claudeTestModel("claude-custom", unseenClaudeModel) == nil {
		t.Fatal("model was not discovered")
	}
	custom := &config.Config{}
	custom.Models.Catalog = "/etc/cliproxy/models.json"
	s.cfgMu.Lock()
	s.cfg = custom
	s.cfgMu.Unlock()
	scanClaudeModels(t, s, time.Now().Add(2*claudeModelDiscoveryInterval))
	if claudeTestModel("claude-custom", unseenClaudeModel) != nil || upstream.count() != 1 {
		t.Fatal("discovery extended a custom catalog")
	}
}

func TestClaudeDiscoveryEligibility(t *testing.T) {
	registry.SetLocalModelCatalogs(true)
	t.Cleanup(func() { registry.SetLocalModelCatalogs(false) })
	auth := &coreauth.Auth{ID: "a", Provider: "claude", Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
	if claudeModelDiscoveryEligible(&config.Config{}, auth) {
		t.Error("--local-model must disable discovery")
	}
	registry.SetLocalModelCatalogs(false)
	if !claudeModelDiscoveryEligible(&config.Config{}, auth) {
		t.Error("OAuth login with the official catalog must be eligible")
	}
	home := &config.Config{}
	home.Home.Enabled = true
	if claudeModelDiscoveryEligible(home, auth) {
		t.Error("Home mode must disable discovery")
	}
	auth.Attributes["base_url"] = "https://gateway.example.com"
	if claudeModelDiscoveryEligible(&config.Config{}, auth) {
		t.Error("custom base URLs must not be queried")
	}
}

func TestClaudeDiscoveryIsBoundToTheAccount(t *testing.T) {
	s, _ := newClaudeModelsTestService(t, &config.Config{})
	auth := addClaudeModelsTestAuth(t, s, "claude-replaced", nil)
	now := time.Now()
	scanClaudeModels(t, s, now)

	update := func(key, value string) *coreauth.Auth {
		t.Helper()
		_, _, err := s.coreManager.Modify(coreauth.WithSkipPersist(t.Context()), auth.ID, auth.RegistrationEpoch, func(current *coreauth.Auth) error {
			current.Metadata[key] = value
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		latest, _ := s.coreManager.GetByID(auth.ID)
		s.registerModelsForAuth(t.Context(), latest)
		return latest
	}

	refreshed := update("access_token", "sk-ant-oat-rotated")
	if claudeTestModel(auth.ID, unseenClaudeModel) == nil {
		t.Fatal("token refresh dropped the discovered model")
	}
	staleCtx, staleEntry := s.claudeModels.begin(t.Context(), refreshed, now.Add(2*claudeModelDiscoveryInterval))
	if staleEntry == nil {
		t.Fatal("read is not due")
	}

	replacement := update("email", "other@example.com")
	if claudeTestModel(auth.ID, unseenClaudeModel) != nil {
		t.Fatal("another account inherited the discovered model")
	}
	if _, entry := s.claudeModels.begin(t.Context(), replacement, now); entry == nil {
		t.Fatal("replacement login must be read at once")
	}
	if staleCtx.Err() == nil {
		t.Fatal("replacement did not cancel the old read")
	}
	stale := []*ModelInfo{{ID: unseenClaudeModel}}
	if _, changed := s.claudeModels.finish(auth.ID, staleEntry, stale, nil, now); changed {
		t.Fatal("late read for the old account was accepted")
	}
	s.registerModelsForAuth(t.Context(), replacement)
	if claudeTestModel(auth.ID, unseenClaudeModel) != nil {
		t.Fatal("late read leaked into the replacement login")
	}
}

func TestClaudeDiscoveryStalledReadDelaysOnlyItsLogin(t *testing.T) {
	s, upstream := newClaudeModelsTestService(t, &config.Config{})
	stalled := make(chan struct{})
	upstream.set(func(req *http.Request) (int, string, error) {
		if req.Header.Get("Authorization") == "Bearer sk-ant-oat-claude-stalled" {
			close(stalled)
			<-req.Context().Done()
			return 0, "", req.Context().Err()
		}
		return http.StatusOK, claudeModelsBody(unseenClaudeModelJSON), nil
	})
	published := make(chan struct{})
	addClaudeModelsTestAuth(t, s, "claude-stalled", nil)
	addClaudeModelsTestAuth(t, s, "claude-healthy", nil)
	ctx, cancel := context.WithCancel(t.Context())
	now := time.Now()
	s.discoverClaudeModels(ctx, now)
	<-stalled
	s.discoverClaudeModels(ctx, now.Add(2*claudeModelDiscoveryInterval)) // A second close would panic.
	go func() {
		defer close(published)
		for claudeTestModel("claude-healthy", unseenClaudeModel) == nil && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	}()
	select {
	case <-published:
	case <-time.After(10 * time.Second):
		t.Error("a stalled read blocked another login")
	}
	cancel()
	<-published
	for reading := true; reading; time.Sleep(time.Millisecond) {
		reading = false
		s.claudeModels.mu.Lock()
		for _, entry := range s.claudeModels.entries {
			reading = reading || entry.reading
		}
		s.claudeModels.mu.Unlock()
	}
}

func TestClaudeModelThinkingSupport(t *testing.T) {
	supported := claudeModelSupport{Supported: true}
	var budgetOnly, betweenTools, none claudeModelCapabilities
	budgetOnly.Thinking.Supported = true
	budgetOnly.Thinking.Types.Enabled = supported
	budgetOnly.Thinking.Types.Disabled = supported
	betweenTools.Thinking.Supported = true
	betweenTools.Thinking.Types.Adaptive = supported
	betweenTools.Thinking.Types.BetweenTools = supported
	betweenTools.Effort.High = supported
	for name, test := range map[string]struct {
		capabilities claudeModelCapabilities
		want         *registry.ThinkingSupport
	}{
		"none":          {none, nil},
		"budget only":   {budgetOnly, &registry.ThinkingSupport{Min: 1024, Max: 64000, ZeroAllowed: true}},
		"between tools": {betweenTools, &registry.ThinkingSupport{ZeroAllowed: true, DynamicAllowed: true, DisableType: "between_tools", Levels: []string{"high"}}},
	} {
		if got := test.capabilities.thinkingSupport(64000); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, test.want)
		}
	}
}

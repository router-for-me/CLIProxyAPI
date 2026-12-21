package cliproxy

import (
	"context"
	"errors"
	"io"
	"maps"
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
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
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
	manager.SetConfig(cfg)
	manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
	s := &Service{cfg: cfg, coreManager: manager}
	manager.SetUnknownModelResolver(s.discoverUnknownClaudeModel)
	return s, upstream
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

// scanClaudeModels runs one discovery pass and waits until its reads are registered.
func scanClaudeModels(t *testing.T, s *Service, now time.Time) {
	t.Helper()
	for _, read := range s.discoverClaudeModels(t.Context(), now) {
		<-read.done
	}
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

	update := func(changes map[string]any) *coreauth.Auth {
		t.Helper()
		_, _, err := s.coreManager.Modify(coreauth.WithSkipPersist(t.Context()), auth.ID, auth.RegistrationEpoch, func(current *coreauth.Auth) error {
			maps.Copy(current.Metadata, changes)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		latest, _ := s.coreManager.GetByID(auth.ID)
		s.registerModelsForAuth(t.Context(), latest)
		return latest
	}

	update(map[string]any{"account_uuid": "filled-in-by-the-first-request"})
	if claudeTestModel(auth.ID, unseenClaudeModel) == nil {
		t.Fatal("completing the account details dropped the discovered model")
	}
	refreshed := update(map[string]any{"access_token": "sk-ant-oat-rotated"})
	if claudeTestModel(auth.ID, unseenClaudeModel) == nil {
		t.Fatal("token refresh dropped the discovered model")
	}
	staleEntry, staleRead, started := s.claudeModels.begin(t.Context(), refreshed, now.Add(2*claudeModelDiscoveryInterval), false)
	if !started {
		t.Fatal("read is not due")
	}

	replacement := update(map[string]any{"access_token": "sk-ant-oat-other", "email": "other@example.com", "account_uuid": "other"})
	if claudeTestModel(auth.ID, unseenClaudeModel) != nil {
		t.Fatal("another account inherited the discovered model")
	}
	if _, _, startedNew := s.claudeModels.begin(t.Context(), replacement, now, false); !startedNew {
		t.Fatal("replacement login must be read at once")
	}
	if staleRead.ctx.Err() == nil {
		t.Fatal("replacement did not cancel the old read")
	}
	stale := []*ModelInfo{{ID: unseenClaudeModel}}
	if _, changed := s.claudeModels.store(auth.ID, staleEntry, stale, nil, now); changed {
		t.Fatal("late read for the old account was accepted")
	}
	s.registerModelsForAuth(t.Context(), replacement)
	if claudeTestModel(auth.ID, unseenClaudeModel) != nil {
		t.Fatal("late read leaked into the replacement login")
	}
}

// newReleaseAfterStartup returns a service whose startup read predates a release:
// the login now lists the unseen model, but the scheduled read is hours away.
func newReleaseAfterStartup(t *testing.T, id string) (*Service, *claudeModelsUpstream, *handlers.BaseAPIHandler) {
	t.Helper()
	s, upstream := newClaudeModelsTestService(t, &config.Config{})
	upstream.reply(http.StatusOK, claudeModelsBody())
	addClaudeModelsTestAuth(t, s, id, func(auth *coreauth.Auth) {
		// Complete account details keep the executor from looking up a profile.
		auth.Metadata["account_uuid"] = "00000000-0000-4000-8000-000000000099"
		if _, _, err := claudeauth.EnsureDeviceIDPool(auth.Metadata); err != nil {
			t.Fatal(err)
		}
	})
	scanClaudeModels(t, s, time.Now().Add(-claudeModelDiscoveryInterval/2))
	upstream.set(func(req *http.Request) (int, string, error) {
		if req.URL.Path == "/v1/models" {
			return http.StatusOK, claudeModelsBody(unseenClaudeModelJSON), nil
		}
		return http.StatusOK, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-99","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, nil
	})
	return s, upstream, handlers.NewBaseAPIHandlers(&s.cfg.SDKConfig, s.coreManager)
}

func (u *claudeModelsUpstream) countPath(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	count := 0
	for _, req := range u.requests {
		if req.URL.Path == path {
			count++
		}
	}
	return count
}

func TestClaudeUnknownModelIsServedByTheRequestThatNamesIt(t *testing.T) {
	_, upstream, handler := newReleaseAfterStartup(t, "claude-on-demand")
	var requests sync.WaitGroup
	for range 10 {
		requests.Go(func() {
			body := []byte(`{"model":"claude-opus-99","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			response, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), "claude", unseenClaudeModel, body, "")
			if errMsg != nil {
				t.Errorf("request for a newly released model failed: %d %v", errMsg.StatusCode, errMsg.Error)
			} else if !strings.Contains(string(response), "hello") {
				t.Errorf("unexpected response: %s", response)
			}
		})
	}
	requests.Wait()
	if got := upstream.countPath("/v1/models"); got != 2 {
		t.Errorf("model list reads = %d, want the startup read and one shared read", got)
	}
	if got := upstream.countPath("/v1/messages"); got != 10 {
		t.Errorf("messages requests = %d, want 10", got)
	}
}

func TestClaudeUnknownModelReadsAreLimited(t *testing.T) {
	_, upstream, handler := newReleaseAfterStartup(t, "claude-limited")
	request := func(model string) {
		t.Helper()
		_, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), "claude", model, []byte(`{"model":"`+model+`","max_tokens":16,"messages":[]}`), "")
		if errMsg == nil || errMsg.StatusCode != http.StatusBadRequest || !strings.Contains(errMsg.Error.Error(), "unknown provider for model "+model) {
			t.Fatalf("%s must still be refused, got %+v", model, errMsg)
		}
	}
	request("gpt-unknown-99")
	if got := upstream.countPath("/v1/models"); got != 1 {
		t.Fatalf("another provider's model read the Claude list: %d reads", got)
	}
	for range 5 {
		request("claude-typo-99")
	}
	if got := upstream.countPath("/v1/models"); got != 2 {
		t.Fatalf("model list reads = %d, want one for all unknown names", got)
	}
	if got := upstream.countPath("/v1/messages"); got != 0 {
		t.Fatalf("unknown models reached Anthropic %d times", got)
	}
}

func TestClaudeOnDemandReadLimitAndDeniedLogins(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		wait   time.Duration
	}{
		"listed":       {http.StatusOK, claudeModelOnDemandInterval},
		"failed":       {http.StatusBadGateway, claudeModelOnDemandInterval},
		"denied scope": {http.StatusForbidden, claudeModelDiscoveryInterval},
	} {
		t.Run(name, func(t *testing.T) {
			s, upstream := newClaudeModelsTestService(t, &config.Config{})
			upstream.reply(test.status, claudeModelsBody())
			addClaudeModelsTestAuth(t, s, "claude-demand-limit", nil)
			now := time.Now()
			scanClaudeModels(t, s, now)
			for _, step := range []struct {
				after time.Duration
				want  int
			}{{test.wait - time.Second, 1}, {test.wait, 2}} {
				reads, _ := s.startClaudeModelReads(now.Add(step.after), true)
				for _, read := range reads {
					<-read.done
				}
				if upstream.count() != step.want {
					t.Fatalf("reads after %v = %d, want %d", step.after, upstream.count(), step.want)
				}
			}
		})
	}
}

func TestClaudeStalledReadDelaysOnlyItsLogin(t *testing.T) {
	s, upstream := newClaudeModelsTestService(t, &config.Config{})
	upstream.set(func(req *http.Request) (int, string, error) {
		if req.Header.Get("Authorization") == "Bearer sk-ant-oat-claude-stalled" {
			<-req.Context().Done()
			return 0, "", req.Context().Err()
		}
		return http.StatusOK, claudeModelsBody(unseenClaudeModelJSON), nil
	})
	lifetime, shutdown := context.WithCancel(t.Context())
	s.antigravityContext = lifetime
	addClaudeModelsTestAuth(t, s, "claude-stalled", nil)
	addClaudeModelsTestAuth(t, s, "claude-healthy", nil)

	now := time.Now()
	reads, _ := s.startClaudeModelReads(now, true)
	if len(reads) != 2 {
		t.Fatalf("running reads = %d, want 2", len(reads))
	}
	// The healthy login lists the model, so the request resumes without the stalled one.
	awaitClaudeModel(t.Context(), unseenClaudeModel, reads)
	if claudeTestModel("claude-healthy", unseenClaudeModel) == nil {
		t.Fatal("stalled read blocked another login")
	}

	// A client that gives up must not cancel a read that others share.
	stalled := s.claudeModels.entries["claude-stalled"].read
	gone, leave := context.WithCancel(t.Context())
	leave()
	awaitClaudeModel(gone, "claude-typo-99", []*claudeModelRead{stalled})
	if stalled.ctx.Err() != nil {
		t.Fatal("a departing client cancelled the shared read")
	}
	// Later requests start no second read and do not queue behind the stalled one.
	if later, _ := s.startClaudeModelReads(now.Add(claudeModelOnDemandWait), true); len(later) != 0 {
		t.Fatalf("requests wait for %d stalled reads", len(later))
	}
	if upstream.count() != 2 {
		t.Fatalf("requests = %d, want 2", upstream.count())
	}
	shutdown()
	<-stalled.done
}

func TestClaudeModelThinkingSupport(t *testing.T) {
	supported := claudeModelSupport{Supported: true}
	var budgetOnly, betweenTools, none claudeModelCapabilities
	budgetOnly.Thinking.Supported = true
	budgetOnly.Thinking.Types.Enabled = supported
	budgetOnly.Thinking.Types.Disabled = supported
	budgetOnly.Effort.High = supported // Effort without adaptive thinking adds no levels.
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

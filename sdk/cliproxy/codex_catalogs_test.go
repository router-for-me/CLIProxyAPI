package cliproxy

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/store"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const codexDirectory = `{"models":[
 {"slug":"gpt-6-sol","available_access_programs":{"cyber":["standard","daybreak_blue"]}},
 {"slug":"gpt-6.2-cyber","visibility":"list","context_window":100000,"available_access_programs":{"cyber":["daybreak_red"]}},
 {"slug":"gpt-5.6-cyber","visibility":"list"}
]}`

type codexCatalogPlugin struct {
	provider string
	fail     bool
}

func (p codexCatalogPlugin) ParseAuth(_ context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if req.Provider != "codex" || ojson.GetBytes(req.RawJSON, "portal").String() != "fixture" {
		return nil, false, nil
	}
	if p.fail {
		return nil, false, errors.New("plugin unavailable")
	}
	return &coreauth.Auth{ID: req.FileName, Provider: p.provider, Metadata: map[string]any{"type": p.provider, "access_token": "fixture"}}, true, nil
}

func TestCodexCatalogStartupRouting(t *testing.T) {
	t.Cleanup(func() { sdkauth.RegisterPluginAuthParser(nil) })
	proxy := func(calls *atomic.Int32) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	var account, global atomic.Int32
	cfg := &config.Config{}
	cfg.ProxyURL = proxy(&global)
	mirror, err := store.NewObjectTokenStore(store.ObjectStoreConfig{
		LocalRoot: t.TempDir(), Endpoint: "localhost:9000", Bucket: "fixture", AccessKey: "test", SecretKey: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"active.json":   `{"type":"codex","access_token":"fixture","proxy_url":"` + proxy(&account) + `","excluded_models":["gpt-6-cyber"]}`,
		"disabled.json": `{"type":"codex","access_token":"fixture","disabled":"true"}`,
		"plugin.json":   `{"type":"codex","access_token":"fixture","portal":"fixture"}`,
	} {
		if err := os.WriteFile(filepath.Join(mirror.AuthDir(), name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := coreauth.NewManager(mirror, nil, nil)
	files := sdkauth.NewFileTokenStore()
	files.SetBaseDir(mirror.AuthDir())
	for _, pluginReady := range []bool{false, true} {
		parser := codexCatalogPlugin{provider: "codex", fail: !pluginReady}
		sdkauth.RegisterPluginAuthParser(parser)
		if err := m.Load(t.Context()); err != nil {
			t.Fatal(err)
		}
		local, errList := files.List(t.Context())
		if errList != nil {
			t.Fatal(errList)
		}
		watched, errSynthesize := synthesizer.NewFileSynthesizer().Synthesize(&synthesizer.SynthesisContext{
			AuthDir: mirror.AuthDir(), PluginAuthParser: parser, Config: cfg, Now: time.Now(),
		})
		if errSynthesize != nil {
			t.Fatal(errSynthesize)
		}
		for source, records := range map[string][]*coreauth.Auth{"mirror": m.List(), "file": local, "watcher": watched} {
			byID := make(map[string]*coreauth.Auth)
			for _, a := range records {
				byID[a.ID] = a
			}
			if !byID["active.json"].CanDiscoverCodexModels(time.Now()) {
				t.Errorf("%s: plugin decline blocked native discovery", source)
			}
			plugin, loaded := byID["plugin.json"]
			if loaded != pluginReady {
				t.Errorf("%s: plugin ready=%t, credential loaded=%t", source, pluginReady, loaded)
			}
			if loaded && (plugin.CanDiscoverCodexModels(time.Now()) || plugin.UsesCodexCatalog("gpt-6-cyber", false)) {
				t.Errorf("%s: plugin credential used native catalog", source)
			}
		}
	}
	r := catalogRefresher{provider: "codex", service: &Service{cfg: cfg, coreManager: m}, states: make(map[string]*catalogState), inFlight: make(map[string]*catalogJob)}
	r.reconcile(t.Context(), time.Now())
	for _, job := range r.waiting {
		_ = r.fetch(job) // Both test proxies reject CONNECT.
		job.cancel()
	}
	a, _ := m.GetByID("active.json")
	if account.Load() != 1 || global.Load() != 0 || a == nil || a.Attributes["excluded_models"] != "gpt-6-cyber" {
		t.Fatalf("startup discovery ignored credential settings, account=%d global=%d", account.Load(), global.Load())
	}
}

func newFailingCodexWatcher(t *testing.T, cfg *config.Config) *WatcherWrapper {
	t.Helper()
	w, err := defaultWatcherFactory(filepath.Join(cfg.AuthDir, "config.yaml"), cfg.AuthDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if errStop := w.Stop(); errStop != nil {
			t.Error(errStop)
		}
	})
	w.SetConfig(cfg)
	w.SetPluginAuthParser(codexCatalogPlugin{fail: true})
	return w
}

func TestCodexCatalogWatcherStartupFailure(t *testing.T) {
	for _, provider := range []string{"codex", "vendor"} {
		t.Run(provider, func(t *testing.T) {
			testCodexCatalogWatcherStartupFailure(t, provider)
		})
	}
}

func testCodexCatalogWatcherStartupFailure(t *testing.T, provider string) {
	cfg := &config.Config{AuthDir: t.TempDir()}
	path := filepath.Join(cfg.AuthDir, "plugin.json")
	const data = `{"type":"codex","portal":"fixture","access_token":"test"}`
	if err := os.Mkdir(filepath.Join(cfg.AuthDir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"plugin.json":        data,
		"nested/plugin.json": data,
		"active.json":        `{"type":"codex","access_token":"test"}`,
		"config.yaml":        "{}",
	} {
		if err := os.WriteFile(filepath.Join(cfg.AuthDir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(cfg.AuthDir)
	m := coreauth.NewManager(store, nil, nil)
	parser := codexCatalogPlugin{provider: provider}
	sdkauth.RegisterPluginAuthParser(parser)
	t.Cleanup(func() { sdkauth.RegisterPluginAuthParser(nil) })
	if err := m.Load(t.Context()); err != nil || len(m.List()) != 3 {
		t.Fatalf("initial store load failed: %v", err)
	}
	if a, ok := m.GetByID("plugin.json"); !ok || a.Provider != provider || a.Metadata["type"] != provider {
		t.Fatal("store did not preserve the plugin's provider")
	}
	w := newFailingCodexWatcher(t, cfg)
	s := &Service{cfg: cfg, coreManager: m, watcher: w}
	queue := make(chan watcher.AuthUpdate, 8)
	w.seedCodexAuths(m.List())
	w.SetAuthUpdateQueue(queue)
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Drain all updates from the initial scan before inspecting the manager.
	w.DispatchRuntimeAuthUpdate(watcher.AuthUpdate{Action: watcher.AuthUpdateActionDelete, ID: "end-of-scan"})
	ctx, cancel := context.WithTimeout(coreauth.WithSkipPersist(t.Context()), 5*time.Second)
	defer cancel()
	reloading := false
	for {
		select {
		case update := <-queue:
			if update.ID == "end-of-scan" {
				neighbor, _ := m.GetByID("active.json")
				if _, ok := m.GetByID("plugin.json"); ok || len(m.List()) != 2 || !neighbor.CanDiscoverCodexModels(time.Now()) {
					t.Fatal("startup did not remove only the failed login")
				}
				if nested, ok := m.GetByID(filepath.Join("nested", "plugin.json")); !ok || nested.Provider != provider {
					t.Fatal("startup changed a nested login")
				}
				if contents, errRead := os.ReadFile(path); errRead != nil || string(contents) != data {
					t.Fatal("failed plugin read changed the original file")
				}
				reloading = true
				w.SetPluginAuthParser(parser)
				if err := os.WriteFile(path, []byte(data+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				continue
			}
			s.handleAuthUpdate(ctx, update)
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(update.ID) })
			if reloading && update.Action == watcher.AuthUpdateActionAdd && update.ID == "plugin.json" {
				a, ok := m.GetByID(update.ID)
				if !ok || a.Provider != provider || a.Attributes[coreauth.AttributePluginOwned] != "true" || len(m.List()) != 3 {
					t.Fatal("successful reload did not restore plugin ownership")
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for watcher updates")
		}
	}
}

func TestCodexCatalogDelayedFileRemoval(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir()}
	w := newFailingCodexWatcher(t, cfg)
	m := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: cfg, coreManager: m, watcher: w}
	ctx := coreauth.WithSkipPersist(t.Context())
	path := filepath.Join(cfg.AuthDir, "replacement.json")
	old := &coreauth.Auth{ID: "previous.json", Provider: "codex", Attributes: map[string]string{coreauth.AttributePath: path}}
	s.handleAuthUpdate(ctx, watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd, ID: old.ID, Auth: old})
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(old.ID) })
	if len(GlobalModelRegistry().GetModelsForClient(old.ID)) == 0 {
		t.Fatal("missing original models")
	}
	// The file comes back before the service consumes its queued deletion.
	deletion := watcher.AuthUpdate{Action: watcher.AuthUpdateActionDelete, ID: old.ID}
	deletion.SetFileRemoval(true)
	if err := os.WriteFile(path, []byte(`{"type":"codex","portal":"fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	s.handleAuthUpdate(ctx, deletion)
	if _, present := m.GetByID(old.ID); present || len(GlobalModelRegistry().GetModelsForClient(old.ID)) != 0 {
		t.Fatal("failed plugin read retained the previous login or its models")
	}
	w.SetPluginAuthParser(codexCatalogPlugin{provider: "codex"})
	auths, err := w.SnapshotAuthFile(path)
	if err != nil || len(auths) != 1 {
		t.Fatalf("reload failed: %v", err)
	}
	a := auths[0]
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
	s.handleAuthUpdate(ctx, watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd, ID: a.ID, Auth: a})
	if current, ok := m.GetByID("replacement.json"); !ok || current.Attributes[coreauth.AttributePluginOwned] != "true" || len(m.List()) != 1 {
		t.Fatal("reload did not restore only the new plugin login")
	}
}

func TestCodexCatalogDiscoveryLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		manager.SetConfig(cfg)
		s := &Service{cfg: cfg, coreManager: manager}
		var requests atomic.Int32
		var fail atomic.Bool
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", copilotCatalogTransport(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			account := req.Header.Get("Chatgpt-Account-Id")
			if req.URL.Host != "chatgpt.com" || req.URL.Path != "/backend-api/codex/models" || req.URL.Query().Get("client_version") == "" || req.Header.Get("Authorization") != "Bearer synthetic-"+account {
				t.Error("discovery did not use the account's own OAuth grant and authenticated model route")
			}
			body, status := `{"models":[]}`, http.StatusOK
			if account == "one" {
				body = codexDirectory
			}
			if fail.Load() {
				status = http.StatusServiceUnavailable
			}
			return &http.Response{Request: req, StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
		reg := GlobalModelRegistry()
		register := func(account string, attrs map[string]string, meta map[string]any) string {
			id := t.Name() + account
			metadata := map[string]any{"account_id": account, "access_token": "synthetic-" + account, "daybreak_blue": true}
			maps.Copy(metadata, meta)
			if _, err := manager.Register(ctx, &coreauth.Auth{ID: id, Provider: "codex", Attributes: attrs, Metadata: metadata}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { reg.UnregisterClient(id) })
			return id
		}
		for _, tc := range []struct {
			name  string
			attrs map[string]string
			meta  map[string]any
		}{
			{"plugin", map[string]string{coreauth.AttributePluginOwned: "true"}, nil},
			{"plugin_override", map[string]string{"plugin_oauth_override": "true"}, nil},
			{"siwc_raw", map[string]string{"auth_kind": "oauth"}, map[string]any{"use_siwc": true, "auth_kind": "api-key"}},
			{"siwc_attr", map[string]string{"auth_kind": " API_KEY "}, map[string]any{"use_siwc": true}},
			{"siwc_previous", map[string]string{"siwc_prev_auth_kind": "apikey", "auth_kind": "oauth"}, map[string]any{"use_siwc": true}},
			{"static", nil, map[string]any{"api_key": "fixture"}},
			{"custom", nil, map[string]any{"base_url": "https://provider.example"}},
		} {
			register(tc.name, tc.attrs, tc.meta)
		}
		stop := s.startCodexCatalogRefresh(ctx)
		defer stop()
		synctest.Wait()
		if requests.Load() != 0 {
			t.Fatal("submitted non-native credentials for discovery")
		}
		one := register("one", map[string]string{"excluded_models": "gpt-5.6-cyber"}, nil)
		two := register("two", nil, nil)
		register("customEndpoint", map[string]string{"base_url": "https://provider.example"}, nil)
		register("key", map[string]string{"api_key": "test-only"}, nil)
		synctest.Wait()
		a, _ := manager.GetByID(one)
		b, _ := manager.GetByID(two)
		if requests.Load() != 2 || !a.DaybreakBlueForModel("gpt-6-sol", time.Now()) || b.DaybreakBlueForModel("gpt-6-sol", time.Now()) ||
			!reg.ClientSupportsModel(one, "gpt-6.2-cyber") || reg.ClientSupportsModel(two, "gpt-6.2-cyber") || reg.ClientSupportsModel(one, "gpt-5.6-cyber") {
			t.Fatalf("catalog isolation or exclusions failed, requests=%d", requests.Load())
		}
		// The client sees the registered specialist model without a shared
		// claim about which account can use Blue.
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("GET", "/v1/models?client_version=0.178.0", nil)
		openai.NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).OpenAIModels(c)
		for _, slug := range []string{"gpt-6-sol", "gpt-6.2-cyber"} {
			entry := ojson.Get(rec.Body.String(), `models.#(slug=="`+slug+`")`)
			if rec.Code != 200 || !entry.Exists() || entry.Get("available_access_programs").Exists() {
				t.Errorf("expected %s without account-specific claims in the shared catalog", slug)
			}
		}
		// Re-enabling an account must not wait for a retry from the old state.
		for _, disabled := range []bool{true, false} {
			if _, _, err := manager.Modify(ctx, one, 0, func(auth *coreauth.Auth) error {
				auth.Disabled = disabled
				auth.Status = coreauth.StatusActive
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			a, _ = manager.GetByID(one)
			if a.DaybreakBlueForModel("gpt-6-sol", time.Now()) == disabled {
				t.Fatal("enable or disable left the old eligibility in place")
			}
		}
		fail.Store(true)
		old := a.Clone()
		a.Metadata["access_token"] = "synthetic-two"
		a.Metadata["account_id"] = "two"
		if _, err := manager.Update(ctx, a); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		current, _ := manager.GetByID(one)
		if current.CodexCatalog != nil || reg.ClientSupportsModel(one, "gpt-6.2-cyber") || !reg.ClientSupportsModel(one, "gpt-6-sol") {
			t.Fatal("failed rediscovery retained specialist permission or removed plan fallback")
		}
		if s.registerModelsForAuth(ctx, old) || reg.ClientSupportsModel(one, "gpt-6.2-cyber") {
			t.Fatal("obsolete publication restored old catalog")
		}
	})
}

func TestCodexCatalogRejectsLateResponseAndDenial(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: &config.Config{}, coreManager: manager}
	a, err := manager.Register(t.Context(), &coreauth.Auth{ID: t.Name(), Provider: "codex", Metadata: map[string]any{"access_token": "synthetic"}})
	if err != nil {
		t.Fatal(err)
	}
	defer GlobalModelRegistry().UnregisterClient(a.ID)
	status := http.StatusOK
	rotate := true
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", copilotCatalogTransport(func(req *http.Request) (*http.Response, error) {
		if rotate {
			rotate = false
			next := a.Clone()
			next.Metadata["access_token"] = "replacement"
			if _, errUpdate := manager.Update(t.Context(), next); errUpdate != nil {
				t.Fatal(errUpdate)
			}
		}
		return &http.Response{Request: req, StatusCode: status, Body: io.NopCloser(strings.NewReader(codexDirectory))}, nil
	}))
	if s.fetchCodexCatalog(ctx, a) == nil {
		t.Fatal("a response from a replaced grant was accepted")
	}
	a, _ = manager.GetByID(a.ID)
	if a.CodexCatalog != nil {
		t.Fatal("late response leaked access")
	}
	fetch := func(code int) *coreauth.CodexCatalog {
		t.Helper()
		status = code
		if err := s.fetchCodexCatalog(ctx, a); err != nil {
			t.Fatal(err)
		}
		a, _ = manager.GetByID(a.ID)
		return a.ActiveCodexCatalog(time.Now())
	}
	fresh := fetch(http.StatusOK)
	if len(fresh.BlueModels()) != 1 {
		t.Fatal("fresh grant discovery missing")
	}
	revision := fresh.BlueRevision()
	if revision == "" || fetch(http.StatusOK).BlueRevision() != revision {
		t.Fatal("routine refresh invalidated an unchanged eligibility revision")
	}
	if fetch(http.StatusForbidden) != nil {
		t.Fatal("denial kept a previously valid catalog")
	}
	if got := fetch(http.StatusOK).BlueRevision(); got == "" || got == revision {
		t.Fatal("rediscovery after a denial reused stale eligibility")
	}
}

func TestCodexCatalogSpecialistCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{AuthDir: t.TempDir()}
		cfg.Codex.ModelLevelCooling = true
		m.SetConfig(cfg)
		s := &Service{cfg: cfg, coreManager: m}
		const model = "gpt-6.2-cyber"
		id := strings.ToLower(t.Name()) + ".json"
		reg := GlobalModelRegistry()
		defer reg.UnregisterClient(id)
		resume := make(chan struct{})
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", copilotCatalogTransport(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Authorization") == "Bearer rotated" {
				select {
				case <-resume:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			return &http.Response{Request: req, StatusCode: 200, Body: io.NopCloser(strings.NewReader(codexDirectory))}, nil
		}))
		stop := s.startCodexCatalogRefresh(ctx)
		defer stop()
		if _, err := m.Register(ctx, &coreauth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"account_id": "first", "access_token": "fixture", "email": "member@example.test"}}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		cool := func() *coreauth.Auth {
			t.Helper()
			a, _ := m.GetByID(id)
			delay := time.Hour
			m.MarkResult(ctx, coreauth.Result{AuthID: id, Provider: "codex", CredentialVersion: a.CredentialVersion, Model: model, RetryAfter: &delay, Error: &coreauth.Error{HTTPStatus: 429, Message: "usage_limit_reached"}})
			a, _ = m.GetByID(id)
			if a.ModelStates[model] == nil || !a.ModelStates[model].NextRetryAfter.After(time.Now()) || a.Quota.Reason != "quota" {
				t.Fatal("missing per-model cooldown")
			}
			return a
		}
		a := cool()
		until := a.ModelStates[model].NextRetryAfter
		a.Metadata["access_token"] = "rotated"
		if _, err := m.Update(ctx, a); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if reg.ClientSupportsModel(id, model) {
			t.Fatal("specialist model offered before rediscovery")
		}
		close(resume)
		synctest.Wait()
		a, _ = m.GetByID(id)
		if !reg.ClientSupportsModel(id, model) || a.ModelStates[model] == nil || !a.ModelStates[model].NextRetryAfter.Equal(until) {
			t.Error("same account lost its specialist cooldown on rediscovery")
		}
		checkReplacement := func(_ *coreauth.Auth, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			current, _ := m.GetByID(id)
			picked, errPick := (&coreauth.RoundRobinSelector{}).Pick(ctx, "codex", model, cliproxyexecutor.Options{}, []*coreauth.Auth{current})
			if !reg.ClientSupportsModel(id, model) || current.ModelStates[model] != nil || errPick != nil || picked == nil || picked.ID != id {
				t.Errorf("specialist unavailable to the replacement after rediscovery: %v", errPick)
			}
		}
		a.Metadata["email"] = "replacement@example.test"
		a.Metadata["access_token"] = "new-member"
		checkReplacement(m.Update(ctx, a))
		path := filepath.Join(cfg.AuthDir, id)
		write := func(grant string) []byte {
			t.Helper()
			data := []byte(`{"type":"codex","account_id":"first","access_token":"` + grant + `"}`)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			return data
		}
		cool()
		files, err := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{AuthDir: cfg.AuthDir, Now: time.Now()}, path, write("watcher"))
		if err != nil || len(files) != 1 || !files[0].HasFileSnapshot() {
			t.Fatalf("load snapshot: %v", err)
		}
		checkReplacement(m.Update(coreauth.WithSkipPersist(ctx), files[0]))

		// A genuine renewal keeps an unidentified member's deadline. A grant
		// adopted from a replacement file during refresh must not inherit it.
		base := cool()
		a = base.Clone()
		a.Metadata["access_token"] = "renewed"
		if _, err = m.UpdateRefreshedAuth(ctx, base, a); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		a, _ = m.GetByID(id)
		if a.ModelStates[model] == nil || !a.ModelStates[model].NextRetryAfter.Equal(base.ModelStates[model].NextRetryAfter) {
			t.Fatal("renewal lost the specialist cooldown")
		}
		write("disk")
		fresh, err := executor.NewCodexExecutor(cfg).Refresh(ctx, a.Clone())
		if err != nil || fresh.CodexRefreshPatch.UpstreamRefreshed() {
			t.Fatalf("adopt disk grant: %v", err)
		}
		checkReplacement(m.UpdateRefreshedAuth(ctx, a, fresh))
		a = cool()
		a.Metadata["account_id"] = "other"
		checkReplacement(m.Update(ctx, a))
	})
}

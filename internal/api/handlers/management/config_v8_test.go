package management

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"gopkg.in/yaml.v3"
)

func TestStoredConfigV8(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	h := &Handler{cfg: &config.Config{}, configFilePath: path}
	router := gin.New()
	router.GET("/config.stored.yaml", h.GetStoredConfigV8)
	router.GET("/config.yaml", h.ConfigV8)
	read := func(url, match string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		if match != "" {
			req.Header.Set("If-Match", match)
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != status {
			t.Fatalf("%s returned %d, want %d", url, rr.Code, status)
		}
		return rr
	}

	const legacy = "# backup\r\nport:    8317\r\n"
	const stored = "/config.stored.yaml"
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	first := read(stored, "", http.StatusOK)
	tag := first.Header().Get("ETag")
	if first.Body.String() != legacy || first.Header().Get("X-CPA-Config-Layout") != "legacy" ||
		first.Header().Get("Cache-Control") != "no-store" || tag != configV8ETag(config.ComputeSourceHash([]byte(legacy))) {
		t.Fatal("stored response must preserve the legacy snapshot and its validator")
	}
	read(stored, tag, http.StatusOK)
	if read("/config.yaml", "", http.StatusOK).Header().Get("ETag") != tag {
		t.Fatal("projected and stored views must share the disk validator")
	}

	const current = "config-version: 8\nserver: {port: 8317}\n---\n# preserve this document\nextra: 'text'\n"
	if err := os.WriteFile(path, []byte(current), 0600); err != nil {
		t.Fatal(err)
	}
	read(stored, tag, http.StatusPreconditionFailed)
	h.SetConfig(&config.Config{SourceHash: config.ComputeSourceHash([]byte(legacy))})
	before := read(stored, "", http.StatusOK)
	if before.Body.String() != current || before.Header().Get("X-CPA-Config-Layout") != "v8" ||
		before.Header().Get("X-CPA-Config-Revision") != "0" {
		t.Fatal("a disk write and stale reload must not advance the runtime revision")
	}
	h.SetConfig(&config.Config{SourceHash: config.ComputeSourceHash([]byte(current))})
	after := read(stored, before.Header().Get("ETag"), http.StatusOK)
	if after.Header().Get("X-CPA-Config-Revision") != "1" {
		t.Fatal("accepted reload must advance the revision without changing the ETag")
	}
}

func TestConfigV8MigrationAndLegacyAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "# Keep this configuration\nport: 8317\nrequest-retry: 3\napi-keys: [client]\nws-auth: true\ntls: {}\npayload: null\ncodex: {live-media-relay: {}}\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	reloads := make(chan *config.Config, 8)
	h.SetConfigReloadHook(func(_ context.Context, cfg *config.Config) { reloads <- cfg })
	router := gin.New()
	router.GET("/v8/management/config", h.ConfigV8)
	router.PATCH("/v8/management/config", h.ConfigV8)
	router.PUT("/v8/management/config.yaml", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)
	router.PUT("/v0/management/request-retry", h.PutRequestRetry)
	request := func(method, url, body string, status int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, url, strings.NewReader(body)))
		if recorder.Code != status {
			t.Fatalf("%s %s: status=%d body=%s", method, url, recorder.Code, recorder.Body.String())
		}
	}
	request(http.MethodGet, "/v8/management/config", "", 200)
	saved, _ := os.ReadFile(path)
	if config.ComputeSourceHash(saved) != cfg.SourceHash {
		t.Fatal("GET migrated the config")
	}
	request(http.MethodPatch, "/v8/management/config", `{"server":{"port":"invalid"}}`, 422)
	saved, _ = os.ReadFile(path)
	if config.ComputeSourceHash(saved) != cfg.SourceHash {
		t.Fatal("failed write migrated the config")
	}
	request(http.MethodPut, "/v0/management/request-retry", `{"value":2}`, 200)
	saved, _ = os.ReadFile(path)
	if strings.Contains(string(saved), "config-version") || strings.Contains(string(saved), "routing:") {
		t.Fatal("v0 migrated a legacy file")
	}
	originalFile, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPatch, "/v8/management/config", `{"routing":{"retry":{"request-retry":0}},"oauth":{"providers":{"aistudio":{"ws-auth":false}}}}`, 200)
	updatedFile, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(originalFile, updatedFile) {
		t.Fatal("v8 update replaced the mounted configuration inode")
	}
	saved, _ = os.ReadFile(path)
	if !strings.Contains(string(saved), "config-version: 8") || !strings.Contains(string(saved), "# Keep this configuration") {
		t.Fatal("migration or comment preservation failed")
	}
	if err = config.ValidateV8Config(saved); err != nil {
		t.Fatalf("saved migration retained an invalid legacy block: %v", err)
	}
	loaded, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.RequestRetry != 0 || loaded.WebsocketAuth || len(loaded.APIKeys) != 1 {
		t.Fatal("v8 patch lost effective values")
	}
	request(http.MethodPut, "/v0/management/request-retry", `{"value":5}`, 200)
	loaded, err = config.LoadConfig(path)
	if err != nil || loaded.RequestRetry != 5 {
		t.Fatalf("v0 update to v8 config failed: %v", err)
	}
	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = config.ValidateV8Config(saved); err != nil || !strings.Contains(string(saved), "config-version: 8") {
		t.Fatalf("v0 did not preserve the existing v8 layout: %v", err)
	}
	request(http.MethodPut, "/v8/management/config/requests/proxy-url", `"direct"`, 200)
	loaded, err = config.LoadConfig(path)
	if err != nil || loaded.ProxyURL != "direct" {
		t.Fatalf("path update failed: %v", err)
	}
	request(http.MethodPut, "/v8/management/config/server/unknown-option", `true`, 400)
	request(http.MethodPut, "/v8/management/config/credentials/concurrency/lifecycle-config-revision", `999`, 400)
	select {
	case <-reloads:
	case <-time.After(5 * time.Second):
		t.Fatal("config reload hook was not called")
	}
}

func TestConfigV8CommentsUnknownLegacySectionsOnWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "home: {enabled: true, host: ignored.example}\nenable-gemini-cli-endpoint: false\nformer-feature: {mode: old}\nserver: {port: 8317}\nproxy-url: \"\"\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Home = config.HomeConfig{Enabled: true, Host: "runtime.example"}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.GET("/v8/management/config", h.ConfigV8)
	router.PATCH("/v8/management/config", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)
	request := func(method, url, body string, status int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, url, strings.NewReader(body)))
		if recorder.Code != status {
			t.Fatalf("%s %s: status=%d body=%s", method, url, recorder.Code, recorder.Body.String())
		}
	}
	request(http.MethodGet, "/v8/management/config", "", http.StatusOK)
	request(http.MethodPatch, "/v8/management/config", `{"server":{"port":"invalid"}}`, http.StatusUnprocessableEntity)
	request(http.MethodPatch, "/v8/management/config", `{"home":{"enabled":true}}`, http.StatusBadRequest)
	request(http.MethodPatch, "/v8/management/config", `{"unknown-setting":true}`, http.StatusBadRequest)
	saved, err := os.ReadFile(path)
	if err != nil || config.ComputeSourceHash(saved) != cfg.SourceHash {
		t.Fatalf("read or failed write changed the config: %v", err)
	}
	request(http.MethodPut, "/v8/management/config/requests/proxy-url", `"direct"`, http.StatusOK)
	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = config.ValidateV8Config(saved); err != nil {
		t.Fatalf("saved file contains invalid legacy fields: %v", err)
	}
	var doc yaml.Node
	if err = yaml.Unmarshal(saved, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"home", "enable-gemini-cli-endpoint", "former-feature"} {
		if configV8Node(doc.Content[0], []string{key}) != nil || !strings.Contains(string(saved), "# "+key+":") {
			t.Fatalf("unknown legacy section %s was not commented on disk", key)
		}
	}
	if url := configV8Node(doc.Content[0], []string{"requests", "proxy-url"}); url == nil || url.Value != "direct" {
		t.Fatal("path update did not persist the proxy URL")
	}
	if h.cfg.Home.Host != "runtime.example" || !h.cfg.Home.Enabled || h.cfg.ProxyURL != "direct" {
		t.Fatal("path update changed runtime Home settings or missed the proxy URL")
	}
	request(http.MethodPut, "/v8/management/config/requests/proxy-url", `"none"`, http.StatusOK)
	request(http.MethodDelete, "/v8/management/config/server", "", http.StatusOK)
	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"home", "enable-gemini-cli-endpoint", "former-feature"} {
		if strings.Count(string(saved), "# "+key+":") != 1 {
			t.Fatalf("subsequent write or deletion lost or duplicated %s comments", key)
		}
	}
}

func TestConfigV8CommentsUnknownNestedFieldsOnWrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "server: {port: 8317}\noauth: {providers: {codex: {disable-codex-cloaking: true, retired-setting: false}}}\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.GET("/v8/management/config", h.ConfigV8)
	router.PATCH("/v8/management/config", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)
	request := func(method, url, body string, status int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, url, strings.NewReader(body)))
		if recorder.Code != status {
			t.Fatalf("%s %s: status=%d body=%s", method, url, recorder.Code, recorder.Body.String())
		}
	}
	request(http.MethodGet, "/v8/management/config", "", http.StatusOK)
	if saved, errRead := config.ReadConfigFile(path); errRead != nil || config.ComputeSourceHash(saved) != cfg.SourceHash {
		t.Fatalf("GET changed existing config: %v", errRead)
	}
	request(http.MethodPatch, "/v8/management/config", `{"server":{"port":8318}}`, http.StatusOK)
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = config.ValidateV8Config(saved); err != nil {
		t.Fatalf("saved config is invalid: %v\n%s", err, saved)
	}
	if strings.Count(string(saved), "# oauth.providers.codex.retired-setting: false") != 1 {
		t.Fatalf("existing unknown field was not preserved as a comment: %s", saved)
	}
	loaded, err := config.LoadConfig(path)
	if err != nil || loaded.Port != 8318 || !loaded.Codex.DisableCodexCloaking {
		t.Fatalf("unrelated write changed known settings: cfg=%+v error=%v", loaded, err)
	}
	request(http.MethodPut, "/v8/management/config/oauth/providers/codex/new-setting", `true`, http.StatusBadRequest)
	unchanged, err := os.ReadFile(path)
	if err != nil || string(unchanged) != string(saved) {
		t.Fatalf("invalid new setting changed the config: %v", err)
	}
	request(http.MethodDelete, "/v8/management/config/upstream/codex/disable-codex-cloaking", "", http.StatusOK)
	saved, err = os.ReadFile(path)
	if err != nil || strings.Count(string(saved), "# oauth.providers.codex.retired-setting: false") != 1 {
		t.Fatalf("deleting the neighboring setting lost the archived comment: %v\n%s", err, saved)
	}
}

func TestV8NestedWriteMigratesOnlyOnSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		migrated   bool
	}{
		{"valid", `0`, 200, true},
		{"invalid", `"bad"`, 422, false},
		{"legacy envelope", `{"value":0}`, 422, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("request-retry: 3\n"), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{cfg: cfg, configFilePath: path}
			router := gin.New()
			router.PUT("/v8/management/config/*path", h.ConfigV8)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/v8/management/config/routing/retry/request-retry", strings.NewReader(tc.body)))
			if recorder.Code != tc.status {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			data, _ := os.ReadFile(path)
			if strings.Contains(string(data), "config-version: 8") != tc.migrated {
				t.Fatal("unexpected migration")
			}
		})
	}
}

func TestV8MigrationReloadSnapshotMatchesDisk(t *testing.T) {
	for _, tc := range []struct {
		name, route, path, body string
		handler                 func(*Handler) gin.HandlerFunc
		migrated                bool
	}{
		{"legacy", "/v0/management/debug", "/v0/management/debug", `{"value":true}`, func(h *Handler) gin.HandlerFunc { return h.PutDebug }, false},
		{"v8 logs", "/v8/management/config/*path", "/v8/management/config/observability/logs/debug", `true`, func(h *Handler) gin.HandlerFunc { return h.ConfigV8 }, true},
		{"v8 plugin", "/v8/management/config/*path", "/v8/management/config/plugins/configs/test-plugin/enabled", `false`, func(h *Handler) gin.HandlerFunc { return h.ConfigV8 }, true},
		{"v8 config", "/v8/management/config", "/v8/management/config", `{"observability":{"logs":{"debug":true}}}`, func(h *Handler) gin.HandlerFunc { return h.ConfigV8 }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("codex: {disable-codex-cloaking: true}\nxai: {inject-x-search: true}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{cfg: cfg, configFilePath: path}
			reloads := make(chan *config.Config, 1)
			h.SetConfigReloadHook(func(_ context.Context, next *config.Config) { reloads <- next })
			router := gin.New()
			router.PATCH(tc.route, tc.handler(h))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, tc.path, strings.NewReader(tc.body)))
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			disk, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case snapshot := <-reloads:
				if !reflect.DeepEqual(snapshot.OAuthOnlyFields, disk.OAuthOnlyFields) {
					t.Fatal("reload snapshot has different OAuth scope from the saved file")
				}
				api := snapshot.ForAPIKey()
				if !api.Codex.DisableCodexCloaking || !api.XAI.InjectXSearch {
					t.Fatal("reload snapshot applied the wrong API-key configuration")
				}
				if tc.migrated {
					data, errRead := os.ReadFile(path)
					if errRead != nil {
						t.Fatal(errRead)
					}
					if errValidate := config.ValidateV8Config(data); errValidate != nil {
						t.Fatal(errValidate)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("missing config reload")
			}
		})
	}
}

func TestV8GroupedCredentialsSurviveLegacyWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := `api-keys:
  codex:
    - name: production
      base-url: https://example.invalid
      headers: {X-Shared: value}
      request-retry: 2
      keys:
        - api-key: first
          request-retry: null
        - api-key: second
          request-retry: 0
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.PUT("/v0/management/debug", h.PutDebug)
	router.PUT("/v0/management/codex-api-key", h.PutCodexKeys)
	for _, tc := range []struct{ url, body string }{
		{"/v0/management/debug", `{"value":true}`},
		{"/v0/management/codex-api-key", `[{"api-key":"first","base-url":"https://example.invalid","request-retry":0}]`},
	} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, tc.url, strings.NewReader(tc.body)))
		if recorder.Code != 200 {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		data, _ := os.ReadFile(path)
		if tc.url == "/v0/management/debug" && !strings.Contains(string(data), "production") {
			t.Fatal("unrelated legacy write lost group identity")
		}
	}
	loaded, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.CodexKey) != 1 || loaded.CodexKey[0].RequestRetry == nil || *loaded.CodexKey[0].RequestRetry != 0 {
		t.Fatal("legacy credential replacement was not applied")
	}
}

func TestConfigV8DeleteLastField(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		path  string
		check func(*config.Config) bool
	}{
		{"retry", "request-retry: 3\n", "routing/retry/request-retry", func(cfg *config.Config) bool { return cfg.RequestRetry == 0 }},
		{"websocket", "ws-auth: false\n", "oauth/providers/aistudio/ws-auth", func(cfg *config.Config) bool { return cfg.WebsocketAuth }},
		{"debug", "debug: true\n", "observability/logs/debug", func(cfg *config.Config) bool { return !cfg.Debug }},
		{"sibling", "routing: {strategy: fill-first, retry: {request-retry: 3}}\n", "routing/retry/request-retry", func(cfg *config.Config) bool { return cfg.RequestRetry == 0 && cfg.Routing.Strategy == "fill-first" }},
		{"provider", "oauth: {providers: {codex: {disable-codex-cloaking: true}}}\n", "upstream/codex/disable-codex-cloaking", func(cfg *config.Config) bool { return !cfg.Codex.DisableCodexCloaking }},
		{"excluded models", "oauth: {excluded-models: {codex: [blocked-model]}}\n", "oauth/excluded-models", func(cfg *config.Config) bool { return len(cfg.OAuthExcludedModels) == 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			raw := tc.raw + "port: 8317\napi-keys: [client]\nplugins: {configs: {sample: {enabled: false, options: {}}}}\n"
			if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{cfg: cfg, configFilePath: file}
			router := gin.New()
			router.DELETE("/v8/management/config/*path", h.ConfigV8)
			router.GET("/v8/management/config/*path", h.ConfigV8)
			url := "/v8/management/config/" + tc.path
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, url, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("delete last field: status=%d body=%s", w.Code, w.Body.String())
			}
			cfg, err = config.LoadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.check(cfg) || cfg.Port != 8317 || len(cfg.APIKeys) != 1 || cfg.APIKeys[0] != "client" {
				t.Fatal("delete did not restore defaults or changed unrelated settings")
			}
			if !reflect.DeepEqual(h.cfg.OAuthOnlyFields, cfg.OAuthOnlyFields) {
				t.Fatal("delete left the runtime OAuth scope out of sync with disk")
			}
			saved, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var doc yaml.Node
			if err = yaml.Unmarshal(saved, &doc); err != nil {
				t.Fatal(err)
			}
			if configV8Node(doc.Content[0], strings.Split(tc.path, "/")) != nil {
				t.Fatal("save reintroduced the deleted field")
			}
			if options := configV8Node(doc.Content[0], []string{"plugins", "configs", "sample", "options"}); options == nil || options.Kind != yaml.MappingNode || len(options.Content) != 0 {
				t.Fatal("delete removed an unrelated explicit empty mapping")
			}
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				w = httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(method, url, nil))
				if w.Code != http.StatusNotFound {
					t.Fatalf("%s deleted field: status=%d body=%s", method, w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestConfigV8ReplaceEmptyGroup(t *testing.T) {
	for _, tc := range []struct{ path, raw string }{
		{"routing/retry", "routing: {retry: {request-retry: 3}}\n"},
		{"oauth/providers/aistudio", "oauth: {providers: {aistudio: {ws-auth: false}}}\n"},
		{"observability/logs", "observability: {logs: {debug: true}}\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{cfg: cfg, configFilePath: path}
			r := gin.New()
			r.PUT("/v8/management/config/*path", h.ConfigV8)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/v8/management/config/"+tc.path, strings.NewReader(`{}`)))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			loaded, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.RequestRetry != 0 || !loaded.WebsocketAuth || loaded.Debug {
				t.Fatal("empty replacement did not restore defaults")
			}
		})
	}
}

func TestConfigV8EmptyExcludedModelsSurvivesSave(t *testing.T) {
	for _, tc := range []struct {
		name, rules, path, body string
	}{
		{"unrelated v0 write", "{}", "/v0/management/debug", `{"value":true}`},
		{"unrelated v8 write", "{}", "/v8/management/config/observability/logs/debug", `true`},
		{"explicit v8 empty write", "{codex: [blocked-model]}", "/v8/management/config/oauth/excluded-models", `{}`},
		{"v0 clears migrated rules", "{codex: [blocked-model]}", "/v0/management/oauth-excluded-models", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			raw := "port: 8317\noauth:\n  excluded-models: " + tc.rules + "\n"
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{cfg: cfg, configFilePath: path}
			router := gin.New()
			router.PUT("/v0/management/debug", h.PutDebug)
			router.PUT("/v0/management/oauth-excluded-models", h.PutOAuthExcludedModels)
			router.PUT("/v8/management/config/*path", h.ConfigV8)
			router.GET("/v8/management/config/*path", h.ConfigV8)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, tc.path, strings.NewReader(tc.body)))
			if response.Code != http.StatusOK {
				t.Fatalf("save: status=%d body=%s", response.Code, response.Body.String())
			}
			response = httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v8/management/config/oauth/excluded-models", nil))
			if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != "{}" {
				t.Errorf("explicit empty setting not preserved: status=%d body=%s", response.Code, response.Body.String())
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Later manual legacy edits must remain shadowed by the explicit v8 empty map.
			saved = append(saved, []byte("\noauth-excluded-models: {codex: [legacy-blocked-model]}\n")...)
			if err = os.WriteFile(path, saved, 0600); err != nil {
				t.Fatal(err)
			}
			after, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(after.OAuthExcludedModels) != 0 {
				t.Errorf("legacy rules became effective after saving: %v", after.OAuthExcludedModels)
			}
			saved, err = os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc yaml.Node
			if err = yaml.Unmarshal(saved, &doc); err != nil {
				t.Fatal(err)
			}
			if configV8Node(doc.Content[0], []string{"oauth-excluded-models"}) != nil {
				t.Error("load retained conflicting legacy rules")
			}
		})
	}
}

func TestConfigV8JSONTURNSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := []byte(`oauth:
  providers:
    codex:
      live-media-relay:
        ice-servers:
          - {urls: ['turn:example.invalid:3478'], username: test-relay-user, credential: test-relay-password}
          - {urls: ['turn:example.invalid:3478'], username: test-relay-user-2, credential: test-relay-password-2}
`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	r := gin.New()
	r.GET("/v8/management/config", h.ConfigV8)
	r.PUT("/v8/management/config", h.ConfigV8)
	r.GET("/v8/management/config.yaml", h.ConfigV8)
	r.GET("/v8/management/config/*path", h.ConfigV8)
	r.PUT("/v8/management/config/*path", h.ConfigV8)
	for _, url := range []string{"/v8/management/config", "/v8/management/config/oauth/providers/codex/live-media-relay/ice-servers"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET status=%d body=%s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "test-relay-user") || strings.Contains(w.Body.String(), "test-relay-password") {
			t.Fatal("JSON exposed TURN credentials")
		}
		body := w.Body.String()
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, url, strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("PUT status=%d body=%s", w.Code, w.Body.String())
		}
		loaded, err := config.LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		servers := loaded.Codex.LiveMediaRelay.ICEServers
		if len(servers) != 2 || servers[0].Username != "test-relay-user" || servers[0].Credential != "test-relay-password" || servers[1].Username != "test-relay-user-2" || servers[1].Credential != "test-relay-password-2" {
			t.Fatal("JSON round trip changed redacted credentials")
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "test-relay-password") {
		t.Fatal("YAML export lost TURN credentials")
	}
	for _, body := range []string{
		`[{"urls":["turn:replacement.invalid:3478"]}]`,
		`[{"urls":["turn:example.invalid:3478"],"username":"","credential":null}]`,
	} {
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/v8/management/config/oauth/providers/codex/live-media-relay/ice-servers", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("PUT status=%d body=%s", w.Code, w.Body.String())
		}
		loaded, err := config.LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if server := loaded.Codex.LiveMediaRelay.ICEServers[0]; server.Username != "" || server.Credential != "" {
			t.Fatal("unexpected inherited TURN credentials")
		}
	}
}

func TestConfigV8DeletePreservesDocumentPresence(t *testing.T) {
	gin.SetMode(gin.TestMode)
	file := filepath.Join(t.TempDir(), "config.yaml")
	raw := `# Keep document comment
config-version: 8
server: {port: 8317}
routing:
  retry:
    request-retry: 3
    max-retry-interval: 30
plugins:
  configs:
    sample:
      enabled: false
      options: {} # Keep empty mapping
      custom-null: null # Keep explicit null
      custom-tree: {unknown: [one, {two: 2}]}
`
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Home = config.HomeConfig{Enabled: true, Host: "runtime.example"}
	h := &Handler{cfg: cfg, configFilePath: file}
	reloads := make(chan *config.Config, 8)
	h.SetConfigReloadHook(func(_ context.Context, cfg *config.Config) { reloads <- cfg })
	router := gin.New()
	router.DELETE("/v8/management/config/*path", h.ConfigV8)
	router.GET("/v8/management/config/*path", h.ConfigV8)
	request := func(method, path string, status int, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/v8/management/config/"+path, nil))
		if w.Code != status || (body != "" && strings.TrimSpace(w.Body.String()) != body) {
			t.Fatalf("%s %s: status=%d body=%s", method, path, w.Code, w.Body.String())
		}
	}
	read := func() ([]byte, *yaml.Node) {
		t.Helper()
		data, errRead := os.ReadFile(file)
		if errRead != nil {
			t.Fatal(errRead)
		}
		var doc yaml.Node
		if errDecode := yaml.Unmarshal(data, &doc); errDecode != nil {
			t.Fatal(errDecode)
		}
		return data, doc.Content[0]
	}
	checkReload := func() {
		t.Helper()
		loaded, errLoad := config.LoadConfig(file)
		if errLoad != nil {
			t.Fatal(errLoad)
		}
		loaded.Home = cfg.Home
		select {
		case snapshot := <-reloads:
			if !reflect.DeepEqual(snapshot, loaded) || !reflect.DeepEqual(h.cfg, loaded) {
				t.Fatal("runtime config or reload snapshot differs from persisted config")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing reload")
		}
	}
	_, original := read()
	request(http.MethodDelete, "routing/retry/request-retry", http.StatusOK, "")
	checkReload()
	// Simulate a new sibling written on the server after the first deletion.
	// The next request must use the latest file, not a stale runtime projection.
	data, _ := read()
	data = []byte(strings.Replace(string(data), "    max-retry-interval: 30\n", "    max-retry-interval: 30\n    max-retry-credentials: 7 # Keep new sibling\n", 1))
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	request(http.MethodDelete, "routing/retry/max-retry-interval", http.StatusOK, "")
	checkReload()
	data, root := read()
	for _, path := range []string{"routing/retry/request-retry", "routing/retry/max-retry-interval", "observability", "server/host"} {
		if configV8Node(root, strings.Split(path, "/")) != nil {
			t.Fatalf("absent field was materialized: %s", path)
		}
		request(http.MethodGet, path, http.StatusNotFound, "")
	}
	request(http.MethodGet, "routing/retry/max-retry-credentials", http.StatusOK, "7")
	// Apart from the requested removals and the server-side sibling, the whole
	// document must retain the same presence and values (including null/maps).
	expected := cloneConfigV8Node(original)
	deleteConfigV8Path(expected, []string{"routing", "retry", "request-retry"})
	retry := configV8Node(expected, []string{"routing", "retry"})
	retry.Content = append(retry.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "max-retry-credentials"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "7"})
	deleteConfigV8Path(expected, []string{"routing", "retry", "max-retry-interval"})
	var expectedValue, actualValue any
	if err = expected.Decode(&expectedValue); err != nil {
		t.Fatal(err)
	}
	if err = root.Decode(&actualValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(expectedValue, actualValue) {
		t.Fatal("DELETE changed unrelated document fields or their presence")
	}
	pluginPath := []string{"plugins", "configs", "sample"}
	var beforePlugin, afterPlugin any
	if err = configV8Node(original, pluginPath).Decode(&beforePlugin); err != nil {
		t.Fatal(err)
	}
	if err = configV8Node(root, pluginPath).Decode(&afterPlugin); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforePlugin, afterPlugin) {
		t.Fatal("opaque plugin settings changed")
	}
	for _, comment := range []string{"# Keep document comment", "# Keep empty mapping", "# Keep explicit null", "# Keep new sibling"} {
		if !strings.Contains(string(data), comment) {
			t.Fatalf("lost comment %s", comment)
		}
	}
	for _, tc := range []struct{ name, body string }{{"options", "{}"}, {"custom-null", "null"}} {
		path := "plugins/configs/sample/" + tc.name
		request(http.MethodGet, path, http.StatusOK, tc.body)
		request(http.MethodDelete, path, http.StatusOK, "")
		checkReload()
		request(http.MethodGet, path, http.StatusNotFound, "")
		request(http.MethodDelete, path, http.StatusNotFound, "")
	}
}

func TestConfigV8SaveNormalizesCollectionStylesToBlockYAML(t *testing.T) {
	gin.SetMode(gin.TestMode)
	file := filepath.Join(t.TempDir(), "config.yaml")
	raw := `config-version: 8
server:
  port: 8317
api-keys:
  openai-compatibility:
    - name: compat-provider
      base-url: "https://api.example.com"
      headers:
        User-Agent: "$User-Agent"
      models:
        - alias: "coding"
          name: "gpt-4o"
      keys:
        - api-key: "sk-compat-1"
`
	if errWrite := os.WriteFile(file, []byte(raw), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(file)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := &Handler{cfg: cfg, configFilePath: file}
	router := gin.New()
	router.PUT("/v8/management/config", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.PATCH("/v8/management/config", h.ConfigV8)

	// Send JSON update simulating v8 management panel saving complex items
	jsonUpdate := `[{"name":"compat-provider","base-url":"https://api.example.com","headers":{"User-Agent":"$User-Agent"},"models":[{"alias":"coding","name":"gpt-4o"}],"keys":[{"api-key":"sk-compat-1"}]}]`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/v8/management/config/api-keys/openai-compatibility", strings.NewReader(jsonUpdate))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT failed: status=%d body=%s", w.Code, w.Body.String())
	}

	saved, errRead := os.ReadFile(file)
	if errRead != nil {
		t.Fatal(errRead)
	}
	savedStr := string(saved)

	// Ensure the saved config does NOT contain inline JSON / flow style for complex collections
	if strings.Contains(savedStr, "[{") || strings.Contains(savedStr, `headers: {`) || strings.Contains(savedStr, `models: [{`) {
		t.Fatalf("config contains flow style / inline JSON collections:\n%s", savedStr)
	}
	if !strings.Contains(savedStr, "openai-compatibility:") || !strings.Contains(savedStr, "- name:") || !strings.Contains(savedStr, "base-url:") {
		t.Fatalf("expected block style sequence with unquoted keys for openai-compatibility, got:\n%s", savedStr)
	}
	if strings.Contains(savedStr, `"name":`) || strings.Contains(savedStr, `"base-url":`) {
		t.Fatalf("expected keys to be unquoted in block YAML, got:\n%s", savedStr)
	}

	// Also test PATCH at root /v8/management/config with JSON
	patchJSON := `{"api-keys":{"openai-compatibility":[{"name":"compat-provider-2","base-url":"https://api.example2.com","headers":{"User-Agent":"$User-Agent-2"},"models":[{"alias":"coding-2","name":"gpt-4o-mini"}],"keys":[{"api-key":"sk-compat-2"}]}]}}`
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v8/management/config", strings.NewReader(patchJSON))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH failed: status=%d body=%s", w.Code, w.Body.String())
	}
	saved, errRead = os.ReadFile(file)
	if errRead != nil {
		t.Fatal(errRead)
	}
	savedStr = string(saved)
	if strings.Contains(savedStr, "[{") || strings.Contains(savedStr, `headers: {`) || strings.Contains(savedStr, `models: [{`) {
		t.Fatalf("PATCH saved config contains flow style / inline JSON collections:\n%s", savedStr)
	}
	if !strings.Contains(savedStr, "openai-compatibility:") || !strings.Contains(savedStr, "- name:") {
		t.Fatalf("expected block style sequence after PATCH for openai-compatibility, got:\n%s", savedStr)
	}

	// Verify that empty sequence retains flow style []
	emptyJSON := `{"server":{"trusted-proxies":[]}}`
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v8/management/config", strings.NewReader(emptyJSON))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH with empty sequence failed: status=%d body=%s", w.Code, w.Body.String())
	}
	saved, errRead = os.ReadFile(file)
	if errRead != nil {
		t.Fatal(errRead)
	}
	savedStr = string(saved)
	if !strings.Contains(savedStr, "trusted-proxies: []") {
		t.Fatalf("expected empty sequence to retain flow style [], got:\n%s", savedStr)
	}

	// Also test root PUT with entire JSON document
	rootPutJSON := `{"config-version":8,"server":{"port":8317},"api-keys":{"openai-compatibility":[{"name":"compat-provider-root","base-url":"https://api.example3.com","headers":{"User-Agent":"$User-Agent-3"},"models":[{"alias":"coding-3","name":"gpt-4o"}],"keys":[{"api-key":"sk-compat-3"}]}]}}`
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/v8/management/config", strings.NewReader(rootPutJSON))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("root PUT failed: status=%d body=%s", w.Code, w.Body.String())
	}
	saved, errRead = os.ReadFile(file)
	if errRead != nil {
		t.Fatal(errRead)
	}
	savedStr = string(saved)
	if strings.Contains(savedStr, "[{") || strings.Contains(savedStr, `headers: {`) || strings.Contains(savedStr, `models: [{`) {
		t.Fatalf("root PUT saved config contains flow style / inline JSON collections:\n%s", savedStr)
	}
	if strings.Contains(savedStr, `"config-version":`) || strings.Contains(savedStr, `"server":`) || strings.Contains(savedStr, `"api-keys":`) {
		t.Fatalf("root PUT saved config contains quoted keys:\n%s", savedStr)
	}
	if !strings.Contains(savedStr, "compat-provider-root") {
		t.Fatalf("expected compat-provider-root in saved config, got:\n%s", savedStr)
	}

	// Verify the final saved file loads correctly into Config
	loaded, errLoaded := config.LoadConfig(file)
	if errLoaded != nil {
		t.Fatalf("LoadConfig failed on normalized saved YAML: %v", errLoaded)
	}
	if len(loaded.OpenAICompatibility) != 1 || loaded.OpenAICompatibility[0].Name != "compat-provider-root" {
		t.Fatalf("unexpected loaded config content: %+v", loaded.OpenAICompatibility)
	}
	if loaded.OpenAICompatibility[0].Headers["User-Agent"] != "$User-Agent-3" {
		t.Fatalf("unexpected loaded headers: %+v", loaded.OpenAICompatibility[0].Headers)
	}
}

func TestConfigV8InjectsDistinctAuthIndexesForDistinctConnectionPools(t *testing.T) {
	gin.SetMode(gin.TestMode)
	file := filepath.Join(t.TempDir(), "config.yaml")
	raw := `config-version: 8
api-keys:
  gemini:
    - name: gemini-group
      base-url: "https://example.invalid"
      connection-pool:
        enabled: true
        idle-conn-timeout: "120s"
        max-idle-conns-per-host: 2
      keys:
        - api-key: "shared-gemini-key"
        - api-key: "shared-gemini-key"
          connection-pool:
            idle-conn-timeout: ""
            max-idle-conns-per-host: 5
  vertex:
    - name: vertex-group
      base-url: "https://vertex.example.invalid"
      connection-pool:
        enabled: true
        max-idle-conns-per-host: 2
      keys:
        - api-key: "shared-vertex-key"
        - api-key: "shared-vertex-key"
          connection-pool:
            max-idle-conns-per-host: 6
`
	if errWrite := os.WriteFile(file, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(file)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	synth := synthesizer.NewConfigSynthesizer()
	auths, errSynth := synth.Synthesize(&synthesizer.SynthesisContext{
		Config:      cfg,
		Now:         time.Now(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if errSynth != nil {
		t.Fatal(errSynth)
	}
	for _, a := range auths {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatal(errReg)
		}
	}
	h := &Handler{cfg: cfg, configFilePath: file, authManager: manager}
	router := gin.New()
	router.GET("/v8/management/config/*path", h.ConfigV8)

	for _, provider := range []string{"gemini", "vertex"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v8/management/config/api-keys/"+provider, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", provider, w.Code, w.Body.String())
		}
		var groups []struct {
			Keys []struct {
				AuthIndex string `yaml:"auth_index" json:"auth_index"`
			} `yaml:"keys" json:"keys"`
		}
		if err := yaml.Unmarshal(w.Body.Bytes(), &groups); err != nil {
			t.Fatalf("unmarshal %s response: %v", provider, err)
		}
		if len(groups) != 1 || len(groups[0].Keys) != 2 {
			t.Fatalf("%s groups = %+v, want 1 group with 2 keys", provider, groups)
		}
		first := groups[0].Keys[0].AuthIndex
		second := groups[0].Keys[1].AuthIndex
		if first == "" || second == "" || first == second {
			t.Fatalf("%s auth_index values = (%q, %q), want two distinct non-empty indexes", provider, first, second)
		}
	}
}

func TestConfigV8_SensitiveWordsReplace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("server: {port: 8317}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.GET("/v8/management/config/*path", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.PATCH("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)

	for _, endpoint := range []string{
		"/v8/management/config/oauth/providers/antigravity/sensitive-words-replace",
		"/v8/management/config/oauth/providers/devin/sensitive-words-replace",
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, endpoint, strings.NewReader(`{"You are Codex, an agent based on GPT-5.":"You are a helpful coding assistant."}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("PUT %s: status=%d body=%s", endpoint, w.Code, w.Body.String())
		}
		getRec := httptest.NewRecorder()
		router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, endpoint, nil))
		if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), "You are a helpful coding assistant.") {
			t.Fatalf("GET %s: status=%d body=%s", endpoint, getRec.Code, getRec.Body.String())
		}
		delRec := httptest.NewRecorder()
		router.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, endpoint, nil))
		if delRec.Code != http.StatusOK {
			t.Fatalf("DELETE %s: status=%d body=%s", endpoint, delRec.Code, delRec.Body.String())
		}
	}

	claudePut := httptest.NewRecorder()
	router.ServeHTTP(claudePut, httptest.NewRequest(
		http.MethodPut,
		"/v8/management/config/api-keys/claude",
		strings.NewReader(`[{"name":"claude-1","keys":[{"api-key":"sk-ant-1","cloak":{"sensitive-words-replace":{"Claude Code":"Claude"}}}] }]`),
	))
	if claudePut.Code != http.StatusOK {
		t.Fatalf("PUT api-keys/claude: status=%d body=%s", claudePut.Code, claudePut.Body.String())
	}
}

func TestConfigV8_SensitivePatternsReplace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("server: {port: 8317}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.GET("/v8/management/config/*path", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.PATCH("/v8/management/config/*path", h.ConfigV8)
	router.DELETE("/v8/management/config/*path", h.ConfigV8)

	for _, endpoint := range []string{
		"/v8/management/config/oauth/providers/antigravity/sensitive-patterns-replace",
		"/v8/management/config/oauth/providers/devin/sensitive-patterns-replace",
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, endpoint, strings.NewReader(`[{"pattern":"(?m)^RFC 2119[^\\n]*\\n?","replacement":""}]`)))
		if w.Code != http.StatusOK {
			t.Fatalf("PUT %s: status=%d body=%s", endpoint, w.Code, w.Body.String())
		}
		getRec := httptest.NewRecorder()
		router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, endpoint, nil))
		if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), "RFC 2119") {
			t.Fatalf("GET %s: status=%d body=%s", endpoint, getRec.Code, getRec.Body.String())
		}
		delRec := httptest.NewRecorder()
		router.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, endpoint, nil))
		if delRec.Code != http.StatusOK {
			t.Fatalf("DELETE %s: status=%d body=%s", endpoint, delRec.Code, delRec.Body.String())
		}
	}

	claudePut := httptest.NewRecorder()
	router.ServeHTTP(claudePut, httptest.NewRequest(
		http.MethodPut,
		"/v8/management/config/api-keys/claude",
		strings.NewReader(`[{"name":"claude-1","keys":[{"api-key":"sk-ant-1","cloak":{"sensitive-patterns-replace":[{"pattern":"Claude\\s+Code","replacement":"Claude"}]}}] }]`),
	))
	if claudePut.Code != http.StatusOK {
		t.Fatalf("PUT api-keys/claude: status=%d body=%s", claudePut.Code, claudePut.Body.String())
	}
}

func TestConfigV8ReadOnlyGetDoesNotWarnOnMigration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := log.StandardLogger()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	previousLevel := logger.GetLevel()
	previousOut := logger.Out
	hook := logtest.NewLocal(logger)
	logger.SetLevel(log.WarnLevel)
	t.Cleanup(func() {
		logger.ReplaceHooks(previousHooks)
		logger.SetLevel(previousLevel)
		logger.SetOutput(previousOut)
	})

	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := `host: 127.0.0.1
port: 18317
auth-dir: ./repro-auth
remote-management:
  secret-key: local-repro-only
  disable-control-panel: true
codex:
  identity-confuse: false
`
	if errWrite := os.WriteFile(path, []byte(raw), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := config.LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	// Startup LoadConfig hashes plaintext secret-key on disk; snapshot after startup.
	diskBefore, errBefore := os.ReadFile(path)
	if errBefore != nil {
		t.Fatal(errBefore)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.GET("/v8/management/config", h.ConfigV8)
	router.GET("/v8/management/config.yaml", h.ConfigV8)
	router.PATCH("/v8/management/config", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)

	doReq := func(method, target, body, ifMatch string, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s: status=%d want %d body=%s", method, target, rec.Code, wantStatus, rec.Body.String())
		}
		return rec
	}

	migrationWarnings := func() []string {
		var out []string
		for _, entry := range hook.AllEntries() {
			if entry.Level <= log.WarnLevel && strings.Contains(entry.Message, "commented out during v8 migration") {
				out = append(out, entry.Message)
			}
		}
		return out
	}

	firstYAML := doReq(http.MethodGet, "/v8/management/config.yaml", "", "", http.StatusOK)
	secondYAML := doReq(http.MethodGet, "/v8/management/config.yaml", "", "", http.StatusOK)
	firstJSON := doReq(http.MethodGet, "/v8/management/config", "", "", http.StatusOK)

	if firstYAML.Header().Get("ETag") == "" || firstYAML.Header().Get("ETag") != secondYAML.Header().Get("ETag") {
		t.Fatalf("unexpected ETags: %q vs %q", firstYAML.Header().Get("ETag"), secondYAML.Header().Get("ETag"))
	}
	if !strings.Contains(firstYAML.Body.String(), "config-version: 8") || !strings.Contains(firstJSON.Body.String(), `"config-version":8`) {
		t.Fatalf("expected projected v8 config in GET responses, got yaml=%s json=%s", firstYAML.Body.String(), firstJSON.Body.String())
	}
	if diskBytes, errRead := os.ReadFile(path); errRead != nil || string(diskBytes) != string(diskBefore) {
		t.Fatalf("GET modified config on disk: err=%v", errRead)
	}
	if warnings := migrationWarnings(); len(warnings) != 0 {
		t.Fatalf("expected no migration warnings during read-only GETs, got %d: %v", len(warnings), warnings)
	}

	// Failed writes must not log migration warnings because nothing is persisted.
	doReq(http.MethodPatch, "/v8/management/config", `{"server":{"port":"invalid"}}`, "", http.StatusUnprocessableEntity)
	doReq(http.MethodPatch, "/v8/management/config", `{"server":{"port":18318}}`, `"stale-etag"`, http.StatusPreconditionFailed)
	if warnings := migrationWarnings(); len(warnings) != 0 {
		t.Fatalf("expected no migration warnings during failed writes, got %d: %v", len(warnings), warnings)
	}

	// A persisted migration logs the warning once.
	doReq(http.MethodPatch, "/v8/management/config", `{"server":{"port":18318}}`, firstYAML.Header().Get("ETag"), http.StatusOK)
	warnings := migrationWarnings()
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"codex"`) {
		t.Fatalf("expected exactly one migration warning for \"codex\" on persisted write, got %d: %v", len(warnings), warnings)
	}

	hook.Reset()
	doReq(http.MethodGet, "/v8/management/config.yaml", "", "", http.StatusOK)
	if after := migrationWarnings(); len(after) != 0 {
		t.Fatalf("expected no migration warnings on GET after migration, got %v", after)
	}

	// Replacing the entire document with PUT discards legacy unknown sections
	// instead of commenting them out, so no comment-out warning should be logged.
	replacePath := filepath.Join(t.TempDir(), "replace-config.yaml")
	if errWriteReplace := os.WriteFile(replacePath, []byte(raw), 0o600); errWriteReplace != nil {
		t.Fatal(errWriteReplace)
	}
	replaceCfg, errLoadReplace := config.LoadConfig(replacePath)
	if errLoadReplace != nil {
		t.Fatal(errLoadReplace)
	}
	replaceHandler := &Handler{cfg: replaceCfg, configFilePath: replacePath}
	replaceRouter := gin.New()
	replaceRouter.GET("/v8/management/config.yaml", replaceHandler.ConfigV8)
	replaceRouter.PUT("/v8/management/config.yaml", replaceHandler.ConfigV8)
	hook.Reset()
	replaceRec := httptest.NewRecorder()
	replaceRouter.ServeHTTP(replaceRec, httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml", strings.NewReader("server:\n  port: 18319\n")))
	if replaceRec.Code != http.StatusOK {
		t.Fatalf("PUT /v8/management/config.yaml: status=%d body=%s", replaceRec.Code, replaceRec.Body.String())
	}
	if replaceDisk, errReplaceDisk := os.ReadFile(replacePath); errReplaceDisk != nil || strings.Contains(string(replaceDisk), "# codex:") {
		t.Fatalf("expected whole-document PUT to discard # codex: comment on disk, err=%v content=%s", errReplaceDisk, string(replaceDisk))
	}
	if warningsAfterPut := migrationWarnings(); len(warningsAfterPut) != 0 {
		t.Fatalf("expected no migration warnings when whole-document PUT discards legacy sections, got %v", warningsAfterPut)
	}

	// Whole-document PUT that sends back the projected GET YAML (retaining the
	// archived # codex: comment) persists the commented-out migration and must warn once.
	roundTripPath := filepath.Join(t.TempDir(), "roundtrip-config.yaml")
	if errWriteRT := os.WriteFile(roundTripPath, []byte(raw), 0o600); errWriteRT != nil {
		t.Fatal(errWriteRT)
	}
	roundTripCfg, errLoadRT := config.LoadConfig(roundTripPath)
	if errLoadRT != nil {
		t.Fatal(errLoadRT)
	}
	roundTripHandler := &Handler{cfg: roundTripCfg, configFilePath: roundTripPath}
	roundTripRouter := gin.New()
	roundTripRouter.GET("/v8/management/config.yaml", roundTripHandler.ConfigV8)
	roundTripRouter.PUT("/v8/management/config.yaml", roundTripHandler.ConfigV8)
	hook.Reset()
	rtGet := httptest.NewRecorder()
	roundTripRouter.ServeHTTP(rtGet, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml", nil))
	if rtGet.Code != http.StatusOK {
		t.Fatalf("GET /v8/management/config.yaml: status=%d body=%s", rtGet.Code, rtGet.Body.String())
	}
	if warningsAfterRTGet := migrationWarnings(); len(warningsAfterRTGet) != 0 {
		t.Fatalf("expected no warnings on GET before round-trip PUT, got %v", warningsAfterRTGet)
	}
	editedYAML := strings.Replace(rtGet.Body.String(), "18317", "18320", 1)
	rtPut := httptest.NewRecorder()
	roundTripRouter.ServeHTTP(rtPut, httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml", strings.NewReader(editedYAML)))
	if rtPut.Code != http.StatusOK {
		t.Fatalf("round-trip PUT /v8/management/config.yaml: status=%d body=%s", rtPut.Code, rtPut.Body.String())
	}
	rtDisk, errRTDisk := os.ReadFile(roundTripPath)
	if errRTDisk != nil || !strings.Contains(string(rtDisk), "# codex:") {
		t.Fatalf("expected archived # codex: comment on disk after round-trip PUT, err=%v content=%s", errRTDisk, string(rtDisk))
	}
	if warningsAfterRTPut := migrationWarnings(); len(warningsAfterRTPut) != 1 || !strings.Contains(warningsAfterRTPut[0], `"codex"`) {
		t.Fatalf("expected one migration warning for \"codex\" on round-trip PUT, got %d: %v", len(warningsAfterRTPut), warningsAfterRTPut)
	}

	// WriteConfig failing on disk I/O must not log migration warnings.
	hook.Reset()
	errDirWrite := WriteConfig(t.TempDir(), []byte("server:\n  port: 8317\nlegacy-extra:\n  enabled: true\n"))
	if errDirWrite == nil {
		t.Fatal("expected WriteConfig to fail when target path is a directory")
	}
	if warningsAfterWriteErr := migrationWarnings(); len(warningsAfterWriteErr) != 0 {
		t.Fatalf("expected no migration warnings when WriteConfig fails on I/O, got %v", warningsAfterWriteErr)
	}

	// Quoted YAML section key ("codex":) must still emit a warning on persisted PATCH.
	quotedPath := filepath.Join(t.TempDir(), "quoted-config.yaml")
	quotedRaw := "port: 18317\n\"codex\":\n  identity-confuse: false\n"
	if errWriteQuoted := os.WriteFile(quotedPath, []byte(quotedRaw), 0o600); errWriteQuoted != nil {
		t.Fatal(errWriteQuoted)
	}
	quotedCfg, errLoadQuoted := config.LoadConfig(quotedPath)
	if errLoadQuoted != nil {
		t.Fatal(errLoadQuoted)
	}
	quotedHandler := &Handler{cfg: quotedCfg, configFilePath: quotedPath}
	quotedRouter := gin.New()
	quotedRouter.PATCH("/v8/management/config", quotedHandler.ConfigV8)
	hook.Reset()
	quotedRec := httptest.NewRecorder()
	quotedRouter.ServeHTTP(quotedRec, httptest.NewRequest(http.MethodPatch, "/v8/management/config", strings.NewReader(`{"server":{"port":18321}}`)))
	if quotedRec.Code != http.StatusOK {
		t.Fatalf("PATCH quoted key config: status=%d body=%s", quotedRec.Code, quotedRec.Body.String())
	}
	if warningsQuoted := migrationWarnings(); len(warningsQuoted) != 1 || !strings.Contains(warningsQuoted[0], `"codex"`) {
		t.Fatalf("expected one migration warning for quoted \"codex\" key on PATCH, got %d: %v", len(warningsQuoted), warningsQuoted)
	}

	// Whole-document PUT discarding codex while adding an unrelated "# codex: ..."
	// comment must not falsely trigger a migration warning.
	notePath := filepath.Join(t.TempDir(), "note-config.yaml")
	if errWriteNote := os.WriteFile(notePath, []byte(raw), 0o600); errWriteNote != nil {
		t.Fatal(errWriteNote)
	}
	noteCfg, errLoadNote := config.LoadConfig(notePath)
	if errLoadNote != nil {
		t.Fatal(errLoadNote)
	}
	noteHandler := &Handler{cfg: noteCfg, configFilePath: notePath}
	noteRouter := gin.New()
	noteRouter.PUT("/v8/management/config.yaml", noteHandler.ConfigV8)
	hook.Reset()
	noteRec := httptest.NewRecorder()
	noteRouter.ServeHTTP(noteRec, httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml", strings.NewReader("server:\n  port: 18322\n# codex: see provider documentation\n")))
	if noteRec.Code != http.StatusOK {
		t.Fatalf("PUT note config.yaml: status=%d body=%s", noteRec.Code, noteRec.Body.String())
	}
	if warningsNote := migrationWarnings(); len(warningsNote) != 0 {
		t.Fatalf("expected no migration warnings when whole-document PUT only has unrelated # codex: comment, got %v", warningsNote)
	}

	// Trailing whitespace (including Unicode spaces such as U+00A0) on an inline
	// comment inside an unknown section is trimmed when archiving FootComment;
	// PATCH must still emit one migration warning.
	trailingPath := filepath.Join(t.TempDir(), "trailing-ws-config.yaml")
	trailingRaw := "port: 18317\ncodex:\n  identity-confuse: false # note  \u00a0\n"
	if errWriteTrailing := os.WriteFile(trailingPath, []byte(trailingRaw), 0o600); errWriteTrailing != nil {
		t.Fatal(errWriteTrailing)
	}
	trailingCfg, errLoadTrailing := config.LoadConfig(trailingPath)
	if errLoadTrailing != nil {
		t.Fatal(errLoadTrailing)
	}
	trailingHandler := &Handler{cfg: trailingCfg, configFilePath: trailingPath}
	trailingRouter := gin.New()
	trailingRouter.PATCH("/v8/management/config", trailingHandler.ConfigV8)
	hook.Reset()
	trailingRec := httptest.NewRecorder()
	trailingRouter.ServeHTTP(trailingRec, httptest.NewRequest(http.MethodPatch, "/v8/management/config", strings.NewReader(`{"server":{"port":18323}}`)))
	if trailingRec.Code != http.StatusOK {
		t.Fatalf("PATCH trailing whitespace config: status=%d body=%s", trailingRec.Code, trailingRec.Body.String())
	}
	if warningsTrailing := migrationWarnings(); len(warningsTrailing) != 1 || !strings.Contains(warningsTrailing[0], `"codex"`) {
		t.Fatalf("expected one migration warning for \"codex\" with trailing whitespace on PATCH, got %d: %v", len(warningsTrailing), warningsTrailing)
	}

	// Whole-document PUT discarding a null-valued unknown key ("retired-option:")
	// while including documentation comment blocks starting with "# retired-option:"
	// must not falsely match the single-line archive marker.
	for _, docComment := range []struct {
		name, body string
	}{
		{"indented", "server:\n  port: 18324\n# retired-option:\n#     example: documentation only\n"},
		{"sequence", "server:\n  port: 18325\n# retired-option:\n# - documentation example\n"},
		{"blank-then-indented", "server:\n  port: 18326\n# retired-option:\n#\n#     example: documentation only\n"},
		{"nested-comment", "server:\n  # Documentation for older versions:\n  # retired-option:\n  port: 18324\n"},
	} {
		nullKeyPath := filepath.Join(t.TempDir(), "null-key-"+docComment.name+".yaml")
		if errWriteNull := os.WriteFile(nullKeyPath, []byte("port: 18317\nretired-option:\n"), 0o600); errWriteNull != nil {
			t.Fatal(errWriteNull)
		}
		nullKeyCfg, errLoadNull := config.LoadConfig(nullKeyPath)
		if errLoadNull != nil {
			t.Fatal(errLoadNull)
		}
		nullKeyHandler := &Handler{cfg: nullKeyCfg, configFilePath: nullKeyPath}
		nullKeyRouter := gin.New()
		nullKeyRouter.PUT("/v8/management/config.yaml", nullKeyHandler.ConfigV8)
		hook.Reset()
		nullKeyRec := httptest.NewRecorder()
		nullKeyRouter.ServeHTTP(nullKeyRec, httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml", strings.NewReader(docComment.body)))
		if nullKeyRec.Code != http.StatusOK {
			t.Fatalf("PUT null-key (%s) config.yaml: status=%d body=%s", docComment.name, nullKeyRec.Code, nullKeyRec.Body.String())
		}
		if warningsNull := migrationWarnings(); len(warningsNull) != 0 {
			t.Fatalf("expected no migration warnings for %s doc comment, got %v", docComment.name, warningsNull)
		}
	}

	// Whole-document PUT that genuinely round-trips a single-line null-key
	// archive ("# retired-option:") from GET must emit one migration warning.
	nullRTPath := filepath.Join(t.TempDir(), "null-key-roundtrip.yaml")
	if errWriteNullRT := os.WriteFile(nullRTPath, []byte("port: 18317\nretired-option:\n"), 0o600); errWriteNullRT != nil {
		t.Fatal(errWriteNullRT)
	}
	nullRTCfg, errLoadNullRT := config.LoadConfig(nullRTPath)
	if errLoadNullRT != nil {
		t.Fatal(errLoadNullRT)
	}
	nullRTHandler := &Handler{cfg: nullRTCfg, configFilePath: nullRTPath}
	nullRTRouter := gin.New()
	nullRTRouter.GET("/v8/management/config.yaml", nullRTHandler.ConfigV8)
	nullRTRouter.PUT("/v8/management/config.yaml", nullRTHandler.ConfigV8)
	hook.Reset()
	nullRTGet := httptest.NewRecorder()
	nullRTRouter.ServeHTTP(nullRTGet, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml", nil))
	if nullRTGet.Code != http.StatusOK {
		t.Fatalf("GET null-key config.yaml: status=%d body=%s", nullRTGet.Code, nullRTGet.Body.String())
	}
	if warningsNullGet := migrationWarnings(); len(warningsNullGet) != 0 {
		t.Fatalf("expected no warnings on GET for null-key config, got %v", warningsNullGet)
	}
	nullRTPut := httptest.NewRecorder()
	nullRTRouter.ServeHTTP(nullRTPut, httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml", strings.NewReader(strings.Replace(nullRTGet.Body.String(), "18317", "18327", 1))))
	if nullRTPut.Code != http.StatusOK {
		t.Fatalf("PUT round-trip null-key config.yaml: status=%d body=%s", nullRTPut.Code, nullRTPut.Body.String())
	}
	if warningsNullRT := migrationWarnings(); len(warningsNullRT) != 1 || !strings.Contains(warningsNullRT[0], `"retired-option"`) {
		t.Fatalf("expected one migration warning for round-tripped \"retired-option\", got %d: %v", len(warningsNullRT), warningsNullRT)
	}
}

func TestConfigV8GetRawYAML(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("legacy layout with comments unknown sections and trailing document", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		raw := []byte("# Operator header comment\r\nport: 8317 # inline port comment\r\nrequest-retry: 3\r\nformer-feature:\r\n    mode: 'old'\r\n--- # trailing doc\r\nextra: 'untouched'\r\n")
		if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		cfg, errLoad := config.LoadConfig(path)
		if errLoad != nil {
			t.Fatal(errLoad)
		}
		diskBytes, errRead := os.ReadFile(path)
		if errRead != nil {
			t.Fatal(errRead)
		}
		wantETag := configV8ETag(config.ComputeSourceHash(diskBytes))

		h := &Handler{cfg: cfg, configFilePath: path}
		router := gin.New()
		router.GET("/v8/management/config", h.ConfigV8)
		router.GET("/v8/management/config.yaml", h.ConfigV8)
		router.PUT("/v8/management/config.yaml", h.ConfigV8)

		for _, query := range []string{"?raw=true", "?raw=TRUE", "?raw=1"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml"+query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET config.yaml%s status = %d, want 200 body=%s", query, rec.Code, rec.Body.String())
			}
			if !bytes.Equal(rec.Body.Bytes(), diskBytes) {
				t.Fatalf("GET config.yaml%s body mismatch:\ngot:  %q\nwant: %q", query, rec.Body.Bytes(), diskBytes)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/yaml; charset=utf-8" {
				t.Fatalf("GET config.yaml%s Content-Type = %q, want application/yaml; charset=utf-8", query, got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("GET config.yaml%s Cache-Control = %q, want no-store", query, got)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("GET config.yaml%s X-Content-Type-Options = %q, want nosniff", query, got)
			}
			if got := rec.Header().Get("ETag"); got != wantETag {
				t.Fatalf("GET config.yaml%s ETag = %q, want %q", query, got, wantETag)
			}
		}

		// Projected GET and raw=false keep returning the projected v8 view.
		for _, query := range []string{"", "?raw=false", "?raw=0"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml"+query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET config.yaml%s status = %d, want 200 body=%s", query, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "config-version: 8") {
				t.Fatalf("GET config.yaml%s did not return v8 projection: %s", query, rec.Body.String())
			}
			if bytes.Equal(rec.Body.Bytes(), diskBytes) {
				t.Fatalf("GET config.yaml%s unexpectedly matched unprojected legacy bytes", query)
			}
			if got := rec.Header().Get("ETag"); got != wantETag {
				t.Fatalf("GET config.yaml%s ETag = %q, want %q", query, got, wantETag)
			}
		}

		// JSON /config ignores raw=true and keeps returning JSON.
		jsonRec := httptest.NewRecorder()
		router.ServeHTTP(jsonRec, httptest.NewRequest(http.MethodGet, "/v8/management/config?raw=true", nil))
		if jsonRec.Code != http.StatusOK || !strings.HasPrefix(jsonRec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("GET /config?raw=true = %d ct=%q body=%s", jsonRec.Code, jsonRec.Header().Get("Content-Type"), jsonRec.Body.String())
		}

		// Raw read must not modify the stored file on disk.
		afterRead, errAfterRead := os.ReadFile(path)
		if errAfterRead != nil || !bytes.Equal(afterRead, diskBytes) {
			t.Fatalf("raw GET modified stored file: err=%v", errAfterRead)
		}

		// ETag from raw=true chains directly into conditional PUT If-Match.
		staleReq := httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml", strings.NewReader("config-version: 8\nserver: {port: 8318}\n"))
		staleReq.Header.Set("If-Match", `"stale"`)
		staleRec := httptest.NewRecorder()
		router.ServeHTTP(staleRec, staleReq)
		if staleRec.Code != http.StatusPreconditionFailed {
			t.Fatalf("stale conditional PUT status = %d, want 412", staleRec.Code)
		}

		putReq := httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml", strings.NewReader("config-version: 8\nserver: {port: 8318}\n"))
		putReq.Header.Set("If-Match", wantETag)
		putRec := httptest.NewRecorder()
		router.ServeHTTP(putRec, putReq)
		if putRec.Code != http.StatusOK {
			t.Fatalf("conditional PUT with raw ETag status = %d, want 200 body=%s", putRec.Code, putRec.Body.String())
		}

		// raw=true must not bypass v8 validation on PUT.
		invalidPutReq := httptest.NewRequest(http.MethodPut, "/v8/management/config.yaml?raw=true", strings.NewReader("unknown-setting: true\n"))
		invalidPutRec := httptest.NewRecorder()
		router.ServeHTTP(invalidPutRec, invalidPutReq)
		if invalidPutRec.Code != http.StatusBadRequest {
			t.Fatalf("PUT config.yaml?raw=true with invalid key status = %d, want 400 body=%s", invalidPutRec.Code, invalidPutRec.Body.String())
		}
	})

	t.Run("already v8 preserves custom indentation quoting and key order", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		raw := []byte("server:\n    port: 8317\n    host: '127.0.0.1' # custom single quotes\nconfig-version: 8\n")
		if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		h := &Handler{cfg: &config.Config{}, configFilePath: path}
		router := gin.New()
		router.GET("/v8/management/config.yaml", h.ConfigV8)

		rawRec := httptest.NewRecorder()
		router.ServeHTTP(rawRec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml?raw=true", nil))
		if rawRec.Code != http.StatusOK || !bytes.Equal(rawRec.Body.Bytes(), raw) {
			t.Fatalf("raw GET mismatch: status=%d got=%q want=%q", rawRec.Code, rawRec.Body.Bytes(), raw)
		}

		projRec := httptest.NewRecorder()
		router.ServeHTTP(projRec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml", nil))
		if projRec.Code != http.StatusOK || bytes.Equal(projRec.Body.Bytes(), raw) {
			t.Fatalf("expected projected GET to re-encode 4-space YAML: status=%d body=%q", projRec.Code, projRec.Body.Bytes())
		}
	})

	t.Run("utf-16 encoded file preserves raw bytes and charset", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		ascii := "port: 8317\n"
		utf16LE := make([]byte, 2+len(ascii)*2)
		utf16LE[0], utf16LE[1] = 0xff, 0xfe
		for i := 0; i < len(ascii); i++ {
			utf16LE[2+i*2] = ascii[i]
		}
		if errWrite := os.WriteFile(path, utf16LE, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		h := &Handler{cfg: &config.Config{}, configFilePath: path}
		router := gin.New()
		router.GET("/v8/management/config.yaml", h.ConfigV8)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml?raw=true", nil))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), utf16LE) {
			t.Fatalf("utf-16 raw GET mismatch: status=%d got=%x want=%x", rec.Code, rec.Body.Bytes(), utf16LE)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/yaml; charset=utf-16" {
			t.Fatalf("utf-16 Content-Type = %q, want application/yaml; charset=utf-16", got)
		}
		if got := rec.Header().Get("ETag"); got != configV8ETag(config.ComputeSourceHash(utf16LE)) {
			t.Fatalf("utf-16 ETag = %q, want %q", got, configV8ETag(config.ComputeSourceHash(utf16LE)))
		}
	})

	t.Run("invalid yaml on disk still returns exact raw bytes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		raw := []byte("server: [unclosed\n")
		if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		h := &Handler{cfg: &config.Config{}, configFilePath: path}
		router := gin.New()
		router.GET("/v8/management/config.yaml", h.ConfigV8)

		rawRec := httptest.NewRecorder()
		router.ServeHTTP(rawRec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml?raw=true", nil))
		if rawRec.Code != http.StatusOK || !bytes.Equal(rawRec.Body.Bytes(), raw) {
			t.Fatalf("raw GET on invalid YAML: status=%d got=%q want=%q", rawRec.Code, rawRec.Body.Bytes(), raw)
		}
		if got := rawRec.Header().Get("ETag"); got != configV8ETag(config.ComputeSourceHash(raw)) {
			t.Fatalf("raw GET ETag = %q, want %q", got, configV8ETag(config.ComputeSourceHash(raw)))
		}

		projRec := httptest.NewRecorder()
		router.ServeHTTP(projRec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml", nil))
		if projRec.Code != http.StatusInternalServerError {
			t.Fatalf("projected GET on invalid YAML status = %d, want 500", projRec.Code)
		}
	})

	t.Run("empty file returns empty raw bytes with valid headers", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if errWrite := os.WriteFile(path, nil, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		h := &Handler{cfg: &config.Config{}, configFilePath: path}
		router := gin.New()
		router.GET("/v8/management/config.yaml", h.ConfigV8)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/config.yaml?raw=true", nil))
		if rec.Code != http.StatusOK || len(rec.Body.Bytes()) != 0 {
			t.Fatalf("empty raw GET: status=%d len=%d body=%q", rec.Code, len(rec.Body.Bytes()), rec.Body.Bytes())
		}
		if got := rec.Header().Get("ETag"); got != configV8ETag(config.ComputeSourceHash(nil)) {
			t.Fatalf("empty raw GET ETag = %q, want %q", got, configV8ETag(config.ComputeSourceHash(nil)))
		}
	})
}

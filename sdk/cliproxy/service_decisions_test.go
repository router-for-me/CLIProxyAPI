package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestOpenAICompatibleModelCannotEnableDecisions(t *testing.T) {
	const alias = "compat-decisions-alias"
	const model = "gpt-6-luna-decisions"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		wire := ojson.ParseBytes(body)
		if r.URL.Path != "/v1/chat/completions" || wire.Get("model").String() != model || !wire.Get("messages").Exists() {
			t.Errorf("unexpected upstream request: %s %s", r.URL.Path, body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat","choices":[]}`)
	}))
	defer upstream.Close()
	cfg, err := config.ParseConfigBytes(fmt.Appendf(nil, `config-version: 8
api-keys:
  openai-compatibility:
    - name: partner
      base-url: %s/v1
      keys: []
      models:
        - {name: %s, alias: %s, decisions: true}
        - {name: %s}
`, upstream.URL, model, alias, model))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthDir = t.TempDir()
	cfg.APIKeys = []config.ClientAPIKey{{Key: "test-client"}}
	m := coreauth.NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	s := &Service{cfg: cfg, coreManager: m}
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
		Config: cfg, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if err != nil || len(auths) != 1 {
		t.Fatalf("synthesize provider: %d credentials, %v", len(auths), err)
	}
	auth, err := m.Register(t.Context(), auths[0])
	if err != nil || !s.refreshModelRegistrationForAuth(auth) {
		t.Fatalf("register provider: %v", err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	server := api.NewServer(cfg, m, access.NewManager(), filepath.Join(cfg.AuthDir, "config.yaml"))
	request := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-client")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		return w
	}
	catalog := request(http.MethodGet, "/v1/models?client_version=pi", "")
	for _, id := range []string{alias, model} {
		entry := ojson.GetBytes(catalog.Body.Bytes(), fmt.Sprintf("models.#(slug==%q)", id))
		if catalog.Code != http.StatusOK || !entry.Exists() || entry.Get("supports_decisions").Exists() {
			t.Errorf("catalog for %s: HTTP %d, entry %s", id, catalog.Code, entry.Raw)
		}
		body := fmt.Sprintf(`{"model":%q,"input":"urgent?","questions":[{"type":"predicate","name":"urgent"}]}`, id)
		if w := request(http.MethodPost, "/v1/decisions", body); w.Code != http.StatusNotFound {
			t.Errorf("Decisions for %s: HTTP %d, %s", id, w.Code, w.Body.String())
		}
	}
	w := request(http.MethodPost, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, alias))
	if w.Code != http.StatusOK || ojson.GetBytes(w.Body.Bytes(), "id").String() != "chat" {
		t.Errorf("chat on the compatible alias: HTTP %d, %s", w.Code, w.Body.String())
	}

	// A second provider can publish the same alias with its own endpoint declaration.
	native := serviceTestPluginExecutor{}
	m.RegisterExecutor(native)
	nativeAuth, err := m.Register(t.Context(), &coreauth.Auth{ID: t.Name(), Provider: native.Identifier(), Status: coreauth.StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	reg := GlobalModelRegistry()
	reg.RegisterClient(nativeAuth.ID, nativeAuth.Provider, []*ModelInfo{{ID: alias, SupportsDecisions: true}})
	t.Cleanup(func() { reg.UnregisterClient(nativeAuth.ID) })
	if providers := m.DecisionsProvidersForModel(alias); len(providers) != 1 || providers[0] != nativeAuth.Provider {
		t.Fatalf("Decisions providers for %s = %v, want only %s", alias, providers, nativeAuth.Provider)
	}
}

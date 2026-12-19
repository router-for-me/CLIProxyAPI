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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestCopilotDecisionsHTTP(t *testing.T) {
	const native = "gpt-6-luna-decisions"
	const chat = "gpt-6-luna"
	const alias = "ticket-router"
	const speechAlias = "decisions-test/grok-tts"
	const questions = `[{"type":"choice","name":"route","instructions":"Choose a team x","choices":[{"value":"support"},{"value":"sales"}]},{"type":"predicate","name":"urgent","instructions":"Is it urgent?"},{"type":"score","name":"priority","instructions":"Rate priority","levels":[{"label":"low"},{"label":"high"}]},{"type":"predicate","name":"unknown","instructions":"Is there enough information?"}]`
	const upstreamQuestions = `[{"type":"choice","name":"route","instructions":"Choose a team xx","choices":[{"value":"support"},{"value":"sales"}]},{"type":"predicate","name":"urgent","instructions":"Is this urgent?"},{"type":"score","name":"priority","instructions":"Rate priority","levels":[{"label":"low"},{"label":"high"}]},{"type":"predicate","name":"unknown","instructions":"Is there enough information?"}]`
	const response = `{"model":"gpt-6-luna","answers":[{"type":"choice","name":"route","choice":"support","probabilities":[{"value":"support","probability":1.0},{"value":"sales","probability":0.0}],"confidence":1.0},{"type":"predicate","name":"urgent","probability":0.96},{"type":"score","name":"priority","score":0.99,"probabilities":[{"value":0,"label":"low","probability":0.01},{"value":1,"label":"high","probability":0.99}],"confidence":0.98},{"type":"refusal","name":"unknown"}],"usage":{"input_tokens":366,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":366}}`
	cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"copilot": {
		{Name: "copilot/" + native, Alias: alias, Fork: true},
		{Name: "copilot/" + chat, Alias: alias, Fork: true},
		{Name: "copilot/" + native, Alias: speechAlias, Fork: true},
	}}}
	cfg.APIKeys = []config.ClientAPIKey{{Key: "cpa-test-key"}}
	cfg.AuthDir = t.TempDir()
	rules := []config.PayloadModelRule{{Name: "copilot/" + native, Protocol: "openai-decisions", Match: []map[string]any{{"model": native}}}}
	cfg.Payload.Override = []config.PayloadRule{{Models: rules, Params: map[string]any{"questions.1.instructions": "Is this urgent?"}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: rules, Params: []string{"private"}}}
	cfg.Payload.Replace = []config.PayloadReplaceRule{{Models: rules, Target: config.PayloadReplaceTarget{Paths: []string{"questions.0.instructions"}}, Replacements: []config.PayloadReplacement{{"x": "xx"}}}}
	m := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	m.SetConfig(cfg)
	m.SetOAuthModelAlias(cfg.OAuthModelAlias)
	s := &Service{cfg: cfg, coreManager: m}
	hosts := map[string]string{"A": "api.individual.githubcopilot.com", "B": "api.business.githubcopilot.com", "C": "api.enterprise.githubcopilot.com"}
	for id, host := range hosts {
		model := copilot.Model{ID: native, Endpoints: []string{copilot.Decisions}, Picker: new(false)}
		model.Capabilities.Type = "decisions"
		if id == "C" {
			model = copilot.Model{ID: chat, Endpoints: []string{copilot.Responses, "ws:/responses"}}
		}
		auth, err := m.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "copilot", Status: coreauth.StatusActive,
			Metadata:       map[string]any{"base_url": "https://" + host, "access_token": "fixture-" + id},
			CopilotCatalog: copilot.NewCatalog([]copilot.Model{model}, time.Now())})
		if err != nil || !s.refreshModelRegistrationForAuth(auth) {
			t.Fatalf("register %s: %v", id, err)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(id) })
	}
	calls := make(map[string]int)
	chatCalls := 0
	limited := false
	failNext := false
	m.SetRoundTripperProvider(copilotAccountTransport(func(a *coreauth.Auth) http.RoundTripper {
		return copilotCatalogTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != hosts[a.ID] || req.Header.Get("Authorization") != "Bearer fixture-"+a.ID || req.Header.Get("Copilot-Integration-Id") == "" || req.Method != http.MethodPost {
				t.Fatalf("incorrect credential, headers or destination for %s", a.ID)
			}
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			wire := ojson.ParseBytes(raw)
			if req.URL.Path == copilot.Responses {
				if a.ID != "C" || wire.Get("model").String() != chat {
					t.Fatalf("chat sent to %s with model %s", a.ID, wire.Get("model"))
				}
				chatCalls++
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"resp_fixture","object":"response","model":"gpt-6-luna","output":[]}`)), Request: req}, nil
			}
			calls[a.ID]++
			if req.URL.Path != copilot.Decisions || a.ID == "C" || wire.Get("model").String() != native || wire.Get("questions").Raw != upstreamQuestions ||
				wire.Get("private").Exists() || wire.Get("instructions").Exists() {
				t.Fatalf("unexpected request for %s at %s: %s", a.ID, req.URL.Path, raw)
			}
			if in := wire.Get("input"); in.String() != "urgent ticket" && in.Get("0.content").String() != "urgent ticket" {
				t.Fatalf("lost input: %s", raw)
			}
			status, body := http.StatusOK, response
			if failNext {
				failNext = false
				status, body = http.StatusBadGateway, `{"error":{"message":"temporarily unavailable"}}`
			} else if limited {
				status, body = http.StatusTooManyRequests, `{"error":{"message":"rate limit"}}`
			}
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})
	}))
	server := api.NewServer(cfg, m, access.NewManager(), filepath.Join(cfg.AuthDir, "config.yaml"))
	const piCatalog = "/v1/models?client_version=pi"
	const aliasEntry = `models.#(slug=="` + alias + `")`
	checkCatalog := func(path, entryPath string, wantDecisions bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer cpa-test-key")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: HTTP %d", path, w.Code)
		}
		model := ojson.ParseBytes(w.Body.Bytes())
		if entryPath != "" {
			model = model.Get(entryPath)
		}
		if !model.Get("slug").Exists() && !model.Get("id").Exists() {
			t.Fatalf("GET %s: missing model at %q", path, entryPath)
		}
		if model.Get("cpa_capabilities.decisions").Exists() {
			t.Fatalf("GET %s: %s contains the legacy cpa_capabilities.decisions field", path, entryPath)
		}
		flag := model.Get("supports_decisions")
		if wantDecisions && flag.Type != ojson.True || !wantDecisions && flag.Exists() {
			t.Fatalf("GET %s: %s supports_decisions = %q, want advertised = %t", path, entryPath, flag.Raw, wantDecisions)
		}
	}
	for _, tc := range []struct {
		path, entry string
		decisions   bool
	}{
		{piCatalog, aliasEntry, true},
		{piCatalog, `models.#(slug=="copilot/` + native + `")`, true},
		{piCatalog, `models.#(slug=="copilot/` + chat + `")`, false},
		{"/v1/models?client_version=cpa", aliasEntry, false},
		{"/v1/models?client_version=PI", aliasEntry, false},
		{"/v1/models?client_version=", aliasEntry, false},
		{"/v1/models?client_version=0.171.0", aliasEntry, false},
		{"/v1/models", `data.#(id=="` + alias + `")`, false},
		{"/v1/models/" + alias + "?client_version=pi", "", false},
	} {
		checkCatalog(tc.path, tc.entry, tc.decisions)
	}
	post := func(path, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w
	}
	request := func(model, input string) *httptest.ResponseRecorder {
		return post(copilot.Decisions, fmt.Sprintf(`{"model":%q,"questions":%s,"input":%s,"private":true}`, model, questions, input), "cpa-test-key")
	}
	if w := post(copilot.Decisions, "{}", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("missing key: %d %s", w.Code, w.Body.String())
	}
	for _, invalid := range []string{`{`, `{}`, `{"model":17,"input":"x","questions":[{}]}`, `{"model":"m","questions":[{}]}`, `{"model":"m","input":"x","questions":[]}`, `{"model":"m","input":"x","questions":[1]}`, `{"model":"m","input":1,"questions":[{}]}`, `{"model":"m","input":"x","questions":[{}],"stream":true}`} {
		if w := post(copilot.Decisions, invalid, "cpa-test-key"); w.Code != 400 {
			t.Fatalf("invalid request %s: %d", invalid, w.Code)
		}
	}
	for _, input := range []string{`"urgent ticket"`, `[{"role":"user","content":"urgent ticket"}]`} {
		w := request(alias, input)
		if w.Code != 200 || w.Body.String() != response {
			t.Fatalf("alias response: %d %s", w.Code, w.Body.String())
		}
	}
	if calls["A"] != 1 || calls["B"] != 1 || calls["C"] != 0 {
		t.Fatalf("round robin: %v", calls)
	}
	if got := request("copilot/"+native, `"urgent ticket"`); got.Code != 200 {
		t.Fatalf("qualified model: %d %s", got.Code, got.Body.String())
	}
	if w := post("/v1/responses", `{"model":"ticket-router","input":"hello"}`, "cpa-test-key"); w.Code != http.StatusOK || chatCalls != 1 {
		t.Fatalf("chat alias: %d %s (calls %d)", w.Code, w.Body.String(), chatCalls)
	}
	// The Decisions endpoint resolves the shared alias per account, including case and thinking suffixes.
	other, errRegister := m.Register(t.Context(), &coreauth.Auth{ID: "D", Provider: "codex", Status: coreauth.StatusActive})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	s.ensureExecutorsForAuth(other)
	suffixed, upper := alias+"(high)", strings.ToUpper(alias)
	const chatOnly = "decisions-test-chat-only"
	GlobalModelRegistry().RegisterClient(other.ID, other.Provider, []*ModelInfo{{ID: alias}, {ID: suffixed}, {ID: upper}, {ID: chatOnly}})
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(other.ID) })
	for _, tc := range []struct {
		model  string
		status int
	}{
		{alias, http.StatusOK},
		{suffixed, http.StatusOK},
		{upper, http.StatusOK},
		{chatOnly, http.StatusNotFound},
		{speechAlias, http.StatusBadRequest},
	} {
		if got := request(tc.model, `"urgent ticket"`); got.Code != tc.status {
			t.Fatalf("Decisions for %s: HTTP %d, want %d: %s", tc.model, got.Code, tc.status, got.Body.String())
		}
		checkCatalog(piCatalog, fmt.Sprintf(`models.#(slug==%q)`, tc.model), tc.status == http.StatusOK)
	}
	beforeA, beforeB := calls["A"], calls["B"]
	failNext = true
	if got := request(alias, `"urgent ticket"`); got.Code != http.StatusOK || calls["A"] != beforeA+1 || calls["B"] != beforeB+1 || calls["C"] != 0 {
		t.Fatalf("failover: HTTP %d %s counts %v", got.Code, got.Body.String(), calls)
	}
	for _, id := range []string{"A", "B"} {
		m.MarkResult(t.Context(), coreauth.Result{AuthID: id, Provider: "copilot", Model: "copilot/" + native, RouteModel: alias, Success: true})
	}
	// Revoke each endpoint while preserving its credential and model ID.
	for _, id := range []string{"A", "B"} {
		a, _ := m.GetByID(id)
		a.CopilotCatalog = copilot.NewCatalog([]copilot.Model{{ID: native}}, time.Now())
		updated, err := m.Update(t.Context(), a)
		if err != nil || !s.refreshModelRegistrationForAuth(updated) {
			t.Fatalf("revoke %s: %v", id, err)
		}
		checkCatalog(piCatalog, aliasEntry, id == "A")
		before := calls[id]
		if id == "A" {
			if got := request(alias, `"urgent ticket"`); got.Code != 200 || calls[id] != before {
				t.Fatalf("after A revocation: %d %v", got.Code, calls)
			}
			limited = true
			for range 2 {
				if got := request(alias, `"urgent ticket"`); got.Code != 429 {
					t.Fatalf("eligible pool rate limited: %d %s", got.Code, got.Body.String())
				}
			}
			checkCatalog(piCatalog, aliasEntry, true)
		} else if got := request(alias, `"urgent ticket"`); got.Code != http.StatusNotFound || !strings.Contains(got.Body.String(), copilot.Decisions) || calls[id] != before {
			t.Fatalf("no eligible account: %d %v", got.Code, calls)
		}
	}
	if calls["C"] != 0 {
		t.Fatalf("chat-only account received %d requests", calls["C"])
	}
}

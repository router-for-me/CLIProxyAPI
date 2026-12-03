package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestCodexDecisionsHTTP(t *testing.T) {
	const model = "gpt-6-luna"
	const alias = "codex-decisions-test"
	const questions = `[{"type":"predicate","name":"urgent"},{"type":"choice","name":"team"},{"type":"score","name":"severity"}]`
	const result = `{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"urgent","probability":0.9},{"type":"choice","name":"team","choice":"support"},{"type":"score","name":"severity","score":1}],"usage":{"input_tokens":42,"output_tokens":0,"total_tokens":42}}`
	const updatedQuestions = `[{"type":"predicate","name":"urgent","instructions":"Check severity"},{"type":"choice","name":"team"},{"type":"score","name":"severity"}]`
	for _, tc := range []struct {
		name, model, kind    string
		optIn                any
		upstreamStatus, want int
	}{
		{"native", model, coreauth.AuthKindOAuth, true, 200, 200},
		{"alias", alias, coreauth.AuthKindOAuth, true, 200, 200},
		{"upstream denial", alias, coreauth.AuthKindOAuth, true, 403, 403},
		{"redirect", alias, coreauth.AuthKindOAuth, true, 307, 307},
		{"no opt-in", alias, coreauth.AuthKindOAuth, nil, 0, 404},
		{"disabled", alias, coreauth.AuthKindOAuth, false, 0, 404},
		{"non-boolean opt-in", alias, coreauth.AuthKindOAuth, "true", 0, 404},
		{"api key", alias, coreauth.AuthKindAPIKey, true, 0, 404},
		{"other upstream", "gpt-6-astra", coreauth.AuthKindOAuth, true, 0, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{OAuthModelAlias: map[string][]config.OAuthModelAlias{"codex": {{Name: model, Alias: alias, Fork: true}}}}
			cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: model, Protocol: "openai-decisions"}}, Params: map[string]any{"questions.0.instructions": "Check severity"}}}
			cfg.AuthDir = t.TempDir()
			cfg.APIKeys = []string{"test-client"}
			m := coreauth.NewManager(nil, nil, nil)
			m.SetConfig(cfg)
			m.SetOAuthModelAlias(cfg.OAuthModelAlias)
			s := &Service{cfg: cfg, coreManager: m}
			auth, err := m.Register(t.Context(), &coreauth.Auth{ID: t.Name(), Provider: "codex", Status: coreauth.StatusActive,
				Attributes: map[string]string{coreauth.AttributeAuthKind: tc.kind}, Metadata: map[string]any{"access_token": "test-oauth", "decisions_enabled": tc.optIn}})
			if err != nil || !s.refreshModelRegistrationForAuth(auth) {
				t.Fatalf("register: %v", err)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
			calls := 0
			responseCalls := 0
			m.SetRoundTripperProvider(copilotAccountTransport(func(_ *coreauth.Auth) http.RoundTripper {
				return copilotCatalogTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://chatgpt.com/backend-api/codex/responses" {
						responseCalls++
						body := "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[]}}\n\n"
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
					}
					calls++
					if req.Method != http.MethodPost || req.URL.String() != "https://api.openai.com/v1/decisions" || req.Header.Get("Authorization") != "Bearer test-oauth" {
						t.Errorf("unexpected upstream: %s %s (token match: %t)", req.Method, req.URL, req.Header.Get("Authorization") == "Bearer test-oauth")
					}
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					wire := ojson.ParseBytes(body)
					if wire.Get("model").String() != model || wire.Get("questions").Raw != updatedQuestions || wire.Get("input").String() != "test" {
						t.Errorf("unexpected body: %s", body)
					}
					headers := make(http.Header)
					response := result
					if tc.upstreamStatus == 403 {
						response = `{"error":{"message":"Decisions access denied"}}`
					}
					if tc.upstreamStatus == 307 {
						headers.Set("Location", "https://api.openai.com/v1/responses")
					}
					return &http.Response{StatusCode: tc.upstreamStatus, Header: headers, Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
				})
			}))
			server := api.NewServer(cfg, m, access.NewManager(), filepath.Join(cfg.AuthDir, "config.yaml"))
			req := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"test","questions":%s}`, tc.model, questions)))
			req.Header.Set("Authorization", "Bearer test-client")
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if tc.upstreamStatus == 0 && calls != 0 || tc.upstreamStatus != 0 && calls != 1 {
				t.Errorf("upstream calls: %d", calls)
			}
			if tc.want == 200 && w.Body.String() != result {
				t.Errorf("native body changed: %s", w.Body.String())
			}
			if tc.want == 403 && !strings.Contains(w.Body.String(), "Decisions access denied") {
				t.Errorf("missing upstream error: %s", w.Body.String())
			}
			if responseCalls != 0 {
				t.Fatal("Decisions used the Codex Responses endpoint")
			}
			if tc.name == "native" {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6-luna","input":"test"}`))
				req.Header.Set("Authorization", "Bearer test-client")
				w := httptest.NewRecorder()
				server.Handler().ServeHTTP(w, req)
				if w.Code != http.StatusOK || responseCalls != 1 || calls != 1 {
					t.Errorf("Responses did not use the ordinary Codex endpoint: HTTP %d, calls=%d, body=%s", w.Code, responseCalls, w.Body.String())
				}
			}
		})
	}
}

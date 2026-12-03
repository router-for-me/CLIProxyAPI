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
		{"upstream missing", alias, coreauth.AuthKindOAuth, true, 404, 404},
		{"retry hint", alias, coreauth.AuthKindOAuth, true, 429, 429},
		{"unavailable retry hint", alias, coreauth.AuthKindOAuth, true, 503, 503},
		{"internal server error", alias, coreauth.AuthKindOAuth, true, 500, 500},
		{"bad gateway", alias, coreauth.AuthKindOAuth, true, 502, 502},
		{"gateway timeout", alias, coreauth.AuthKindOAuth, true, 504, 504},
		{"failover", alias, coreauth.AuthKindOAuth, true, 403, 200},
		{"siwc", alias, coreauth.AuthKindOAuth, true, 200, 200},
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
			if tc.name == "failover" {
				backup := auth.Clone()
				backup.ID += "-backup"
				registered, err := m.Register(t.Context(), backup)
				if err != nil || !s.refreshModelRegistrationForAuth(registered) {
					t.Fatalf("register backup: %v", err)
				}
				t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(backup.ID) })
			}
			wantToken := "Bearer test-oauth"
			if tc.name == "siwc" {
				auth.Metadata["use_siwc"] = true
				auth.Metadata["siwc"] = map[string]any{"access_token": "test-siwc"}
				if _, err := m.Update(t.Context(), auth); err != nil {
					t.Fatal(err)
				}
				wantToken = "Bearer test-siwc"
			}
			calls := 0
			responseCalls := 0
			attempted := make(map[string]bool)
			m.SetRoundTripperProvider(copilotAccountTransport(func(selected *coreauth.Auth) http.RoundTripper {
				return copilotCatalogTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://chatgpt.com/backend-api/codex/responses" {
						responseCalls++
						body := "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[]}}\n\n"
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
					}
					calls++
					attempted[selected.ID] = true
					if req.Method != http.MethodPost || req.URL.String() != "https://api.openai.com/v1/decisions" || req.Header.Get("Authorization") != wantToken {
						t.Errorf("unexpected upstream: %s %s (token match: %t)", req.Method, req.URL, req.Header.Get("Authorization") == wantToken)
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
					if tc.name == "failover" && calls == 2 {
						return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
					}
					if tc.upstreamStatus == 403 {
						response = `{"error":{"message":"Decisions access denied"}}`
					}
					if tc.upstreamStatus == 307 {
						headers.Set("Location", "https://api.openai.com/v1/responses")
					}
					if tc.upstreamStatus == 429 || tc.upstreamStatus == 503 {
						headers.Set("Retry-After", "37")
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
			wantCalls := 1
			if tc.upstreamStatus == 0 {
				wantCalls = 0
			} else if tc.name == "failover" {
				wantCalls = 2
			}
			if calls != wantCalls {
				t.Errorf("upstream calls: %d", calls)
			}
			if tc.name == "failover" && len(attempted) != 2 {
				t.Errorf("failover tried %d distinct credentials, want 2", len(attempted))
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
			if (tc.upstreamStatus == 429 || tc.upstreamStatus == 503) && w.Header().Get("Retry-After") != "37" {
				t.Errorf("Retry-After = %q, want 37", w.Header().Get("Retry-After"))
			}
			if w.Header().Get("Location") != "" {
				t.Error("upstream redirect destination was exposed")
			}
			if tc.name == "native" || (tc.upstreamStatus != 0 && tc.want >= 400) {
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

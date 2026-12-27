package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/devin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type v8UntargetedClaudeService struct {
	mu       sync.Mutex
	accounts map[string]claude.ClaudeTokenData
}

func (s *v8UntargetedClaudeService) GenerateAuthURL(state string, _ *claude.PKCECodes) (string, string, error) {
	return "https://claude.ai/oauth/authorize?state=" + state, state, nil
}

func (s *v8UntargetedClaudeService) ExchangeCodeForTokens(_ context.Context, code, _ string, _ *claude.PKCECodes) (*claude.ClaudeAuthBundle, error) {
	s.mu.Lock()
	data, ok := s.accounts[code]
	s.mu.Unlock()
	if !ok {
		return nil, errors.New("unexpected claude code: " + code)
	}
	if data.Expire == "" {
		data.Expire = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	}
	return &claude.ClaudeAuthBundle{
		TokenData:   data,
		LastRefresh: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (s *v8UntargetedClaudeService) CreateTokenStorage(bundle *claude.ClaudeAuthBundle) *claude.ClaudeTokenStorage {
	return &claude.ClaudeTokenStorage{
		AccessToken:      bundle.TokenData.AccessToken,
		RefreshToken:     bundle.TokenData.RefreshToken,
		Email:            bundle.TokenData.Email,
		AccountUUID:      bundle.TokenData.AccountUUID,
		OrganizationUUID: bundle.TokenData.OrganizationUUID,
		Expire:           bundle.TokenData.Expire,
		LastRefresh:      bundle.LastRefresh,
		Type:             "claude",
	}
}

type v8UntargetedAntigravityAccount struct {
	email     string
	subject   string
	projectID string
	access    string
	refresh   string
}

type v8UntargetedAntigravityService struct {
	mu            sync.Mutex
	byCode        map[string]v8UntargetedAntigravityAccount
	byAccessToken map[string]v8UntargetedAntigravityAccount
}

func (s *v8UntargetedAntigravityService) BuildAuthURL(state, _ string) string {
	return "https://accounts.google.com/o/oauth2/v2/auth?state=" + state
}

func (s *v8UntargetedAntigravityService) ExchangeCodeForTokens(_ context.Context, code, _ string) (*antigravity.TokenResponse, error) {
	s.mu.Lock()
	acct, ok := s.byCode[code]
	s.mu.Unlock()
	if !ok {
		return nil, errors.New("unexpected antigravity code: " + code)
	}
	return &antigravity.TokenResponse{
		AccessToken:  acct.access,
		RefreshToken: acct.refresh,
		ExpiresIn:    3600,
		TokenType:    "Bearer",
	}, nil
}

func (s *v8UntargetedAntigravityService) FetchUserInfo(_ context.Context, accessToken string) (string, error) {
	s.mu.Lock()
	acct, ok := s.byAccessToken[accessToken]
	s.mu.Unlock()
	if !ok {
		return "", errors.New("unexpected antigravity bearer")
	}
	return acct.email, nil
}

func (s *v8UntargetedAntigravityService) FetchProjectID(_ context.Context, accessToken string) (string, error) {
	s.mu.Lock()
	acct, ok := s.byAccessToken[accessToken]
	s.mu.Unlock()
	if !ok {
		return "", errors.New("unexpected antigravity bearer")
	}
	return acct.projectID, nil
}

func (s *v8UntargetedAntigravityService) FetchLoginIdentity(_ context.Context, accessToken string) (string, string, error) {
	s.mu.Lock()
	acct, ok := s.byAccessToken[accessToken]
	s.mu.Unlock()
	if !ok {
		return "", "", errors.New("unexpected antigravity bearer")
	}
	return acct.email, acct.subject, nil
}

func (s *v8UntargetedAntigravityService) FetchLoginProject(_ context.Context, accessToken string) (antigravity.LoginProject, error) {
	s.mu.Lock()
	acct, ok := s.byAccessToken[accessToken]
	s.mu.Unlock()
	if !ok {
		return antigravity.LoginProject{}, errors.New("unexpected antigravity bearer")
	}
	return antigravity.LoginProject{ID: acct.projectID}, nil
}

func newV8UntargetedOAuthRouter(h *Handler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(ConfigV8ContextKey, true)
	})
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.POST("/v8/management/oauth/callback", h.PostOAuthCallbackV8)
	router.GET("/v8/management/oauth/status", h.GetAuthStatus)
	router.GET("/v8/management/credentials", h.ListAuthFiles)
	return router
}

func startUntargetedOAuthV8(t *testing.T, router http.Handler, provider string) string {
	t.Helper()
	body, errMarshal := json.Marshal(map[string]string{"provider": provider})
	if errMarshal != nil {
		t.Fatalf("marshal auth-url body: %v", errMarshal)
	}
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url?is_webui=false", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("StartOAuthV8(%s) HTTP %d: %s", provider, rec.Code, rec.Body.String())
	}
	var startResp struct {
		Status string `json:"status"`
		State  string `json:"state"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &startResp); errUnmarshal != nil {
		t.Fatalf("unmarshal StartOAuthV8(%s): %v", provider, errUnmarshal)
	}
	if startResp.Status != "ok" || strings.TrimSpace(startResp.State) == "" {
		t.Fatalf("StartOAuthV8(%s) invalid response: %s", provider, rec.Body.String())
	}
	t.Cleanup(func() { CancelOAuthSession(startResp.State) })
	return startResp.State
}

func submitOAuthCallbackV8(t *testing.T, router http.Handler, provider, state, code string) {
	t.Helper()
	body, errMarshal := json.Marshal(map[string]string{
		"provider": provider,
		"state":    state,
		"code":     code,
	})
	if errMarshal != nil {
		t.Fatalf("marshal callback body: %v", errMarshal)
	}
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/callback", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PostOAuthCallbackV8(%s, %s) HTTP %d: %s", provider, state, rec.Code, rec.Body.String())
	}
}

func listCredentialIDsV8(t *testing.T, router http.Handler) map[string]bool {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ListAuthFiles HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
		t.Fatalf("unmarshal ListAuthFiles: %v", errUnmarshal)
	}
	ids := make(map[string]bool, len(payload.Files))
	for _, f := range payload.Files {
		ids[f.ID] = true
	}
	return ids
}

func assertNoSensitiveOAuthStatusFields(t *testing.T, status map[string]any, secretTokens ...string) {
	t.Helper()
	for _, forbiddenKey := range []string{"access_token", "refresh_token", "api_key", "session_token", "email", "user_name"} {
		if _, exists := status[forbiddenKey]; exists {
			t.Fatalf("oauth status response unexpectedly exposed field %q: %#v", forbiddenKey, status)
		}
	}
	raw, errMarshal := json.Marshal(status)
	if errMarshal != nil {
		t.Fatalf("marshal status: %v", errMarshal)
	}
	rawStr := string(raw)
	for _, secret := range secretTokens {
		if secret != "" && strings.Contains(rawStr, secret) {
			t.Fatalf("oauth status response leaked secret %q: %s", secret, rawStr)
		}
	}
}

func TestStartOAuthV8UntargetedLoginReportsAuthIDAndAdoption(t *testing.T) {
	claudeExpectedID := claude.CredentialFileName("first-claude@example.com", "org-claude-1", "acct-claude-1")
	agBinding := antigravity.LoginAccountBinding("10001")
	agExpectedID := "antigravity-" + agBinding + ".json"
	devinExpectedID := "devin-alice.json"

	cases := []struct {
		provider     string
		code         string
		wantAuthID   string
		secretTokens []string
		installStub  func(t *testing.T)
	}{
		{
			provider:     "claude",
			code:         "claude-first-code",
			wantAuthID:   claudeExpectedID,
			secretTokens: []string{"claude-access-first", "claude-refresh-first"},
			installStub: func(t *testing.T) {
				orig := newClaudeOAuthService
				newClaudeOAuthService = func(*config.Config, string) claudeOAuthService {
					return &v8UntargetedClaudeService{
						accounts: map[string]claude.ClaudeTokenData{
							"claude-first-code": {
								AccessToken:      "claude-access-first",
								RefreshToken:     "claude-refresh-first",
								Email:            "first-claude@example.com",
								AccountUUID:      "acct-claude-1",
								OrganizationUUID: "org-claude-1",
							},
						},
					}
				}
				t.Cleanup(func() { newClaudeOAuthService = orig })
			},
		},
		{
			provider:     "antigravity",
			code:         "ag-first-code",
			wantAuthID:   agExpectedID,
			secretTokens: []string{"ag-access-first", "ag-refresh-first", "first-ag@example.com"},
			installStub: func(t *testing.T) {
				acct := v8UntargetedAntigravityAccount{
					email:     "first-ag@example.com",
					subject:   "10001",
					projectID: "ag-proj-first",
					access:    "ag-access-first",
					refresh:   "ag-refresh-first",
				}
				orig := newAntigravityOAuthService
				newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
					return &v8UntargetedAntigravityService{
						byCode:        map[string]v8UntargetedAntigravityAccount{"ag-first-code": acct},
						byAccessToken: map[string]v8UntargetedAntigravityAccount{acct.access: acct},
					}
				}
				t.Cleanup(func() { newAntigravityOAuthService = orig })
			},
		},
		{
			provider:     "devin",
			code:         "devin-first-code",
			wantAuthID:   devinExpectedID,
			secretTokens: []string{"devin-tok-first", "alice@example.com"},
			installStub: func(t *testing.T) {
				orig := newDevinOAuthService
				newDevinOAuthService = func(*config.Config) devinOAuthService {
					return &fakeDevinOAuthService{
						exchange: func(_ context.Context, code, _ string) (string, error) {
							if code != "devin-first-code" {
								return "", errors.New("unexpected devin code")
							}
							return "devin-tok-first", nil
						},
						create: func(_ context.Context, token string) (*coreauth.Auth, error) {
							sessionToken := devin.FormatSessionToken(token)
							return &coreauth.Auth{
								ID:       devinExpectedID,
								FileName: devinExpectedID,
								Provider: "devin",
								Label:    "Devin (alice - alice@example.com)",
								Status:   coreauth.StatusActive,
								Attributes: map[string]string{
									"api_key":       sessionToken,
									"session_token": sessionToken,
									"email":         "alice@example.com",
									"auth_kind":     "oauth",
								},
								Metadata: map[string]any{
									"type":          "devin",
									"api_key":       sessionToken,
									"session_token": sessionToken,
									"email":         "alice@example.com",
									"auth_kind":     "oauth",
								},
							}, nil
						},
					}
				}
				t.Cleanup(func() { newDevinOAuthService = orig })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			tc.installStub(t)
			authDir := t.TempDir()
			manager := coreauth.NewManager(nil, nil, nil)
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir, Port: 8317}, manager)
			router := newV8UntargetedOAuthRouter(h)

			state := startUntargetedOAuthV8(t, router, tc.provider)
			submitOAuthCallbackV8(t, router, tc.provider, state, tc.code)

			status := pollOAuthStatusUntilDone(t, router, state)
			if status["status"] != "ok" {
				t.Fatalf("status = %#v, want ok", status)
			}
			if status["auth_id"] != tc.wantAuthID {
				t.Fatalf("auth_id = %v, want %q (full status: %#v)", status["auth_id"], tc.wantAuthID, status)
			}
			if status["saved"] != true || status["adopted"] != true {
				t.Fatalf("expected saved=true and adopted=true, got %#v", status)
			}
			if status["recovery_stage"] != coreauth.RecoveryStageLoaded {
				t.Fatalf("recovery_stage = %v, want %q", status["recovery_stage"], coreauth.RecoveryStageLoaded)
			}
			if status["renewal_state"] != coreauth.RenewalStateAwaitingFirstRenewal {
				t.Fatalf("renewal_state = %v, want %q", status["renewal_state"], coreauth.RenewalStateAwaitingFirstRenewal)
			}
			if status["requires_sign_in"] != false || status["inference_verified"] != false || status["renewal_verified"] != false || status["quota_blocked"] != false {
				t.Fatalf("unexpected recovery boolean flags: %#v", status)
			}
			assertNoSensitiveOAuthStatusFields(t, status, tc.secretTokens...)

			credIDs := listCredentialIDsV8(t, router)
			if !credIDs[tc.wantAuthID] {
				t.Fatalf("credentials list %v missing auth_id %q", credIDs, tc.wantAuthID)
			}
		})
	}
}

func TestStartOAuthV8UntargetedOverlappingLoginsReuseExistingCredential(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		authDir := t.TempDir()
		manager := coreauth.NewManager(nil, nil, nil)

		idA := claude.CredentialFileName("acct-a@example.com", "org-a", "uuid-a")
		idB := claude.CredentialFileName("acct-b@example.com", "org-b", "uuid-b")
		pathB := filepath.Join(authDir, idB)
		rawB, errMarshal := json.Marshal(map[string]any{
			"type":              "claude",
			"email":             "acct-b@example.com",
			"account_uuid":      "uuid-b",
			"organization_uuid": "org-b",
			"access_token":      "claude-access-b-old",
			"refresh_token":     "claude-refresh-b-old",
			"expired":           time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
		if errMarshal != nil {
			t.Fatalf("marshal existing claude B: %v", errMarshal)
		}
		if errWrite := os.WriteFile(pathB, rawB, 0o600); errWrite != nil {
			t.Fatalf("write existing claude B: %v", errWrite)
		}
		h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir, Port: 8317}, manager)
		if errReg := h.registerAuthFromFileWithID(context.Background(), pathB, rawB, idB); errReg != nil {
			t.Fatalf("register existing claude B: %v", errReg)
		}

		orig := newClaudeOAuthService
		newClaudeOAuthService = func(*config.Config, string) claudeOAuthService {
			return &v8UntargetedClaudeService{
				accounts: map[string]claude.ClaudeTokenData{
					"code-a": {
						AccessToken:      "claude-access-a-new",
						RefreshToken:     "claude-refresh-a-new",
						Email:            "acct-a@example.com",
						AccountUUID:      "uuid-a",
						OrganizationUUID: "org-a",
					},
					"code-b": {
						AccessToken:      "claude-access-b-new",
						RefreshToken:     "claude-refresh-b-new",
						Email:            "acct-b@example.com",
						AccountUUID:      "uuid-b",
						OrganizationUUID: "org-b",
					},
				},
			}
		}
		t.Cleanup(func() { newClaudeOAuthService = orig })

		router := newV8UntargetedOAuthRouter(h)
		// Start existing account B first, then new account A, and complete in reverse order (A first, B last).
		stateB := startUntargetedOAuthV8(t, router, "claude")
		stateA := startUntargetedOAuthV8(t, router, "claude")

		submitOAuthCallbackV8(t, router, "claude", stateA, "code-a")
		statusA := pollOAuthStatusUntilDone(t, router, stateA)
		submitOAuthCallbackV8(t, router, "claude", stateB, "code-b")
		statusB := pollOAuthStatusUntilDone(t, router, stateB)

		if statusA["status"] != "ok" || statusA["auth_id"] != idA || statusA["saved"] != true || statusA["adopted"] != true {
			t.Fatalf("statusA = %#v, want ok/saved/adopted for %q", statusA, idA)
		}
		if statusB["status"] != "ok" || statusB["auth_id"] != idB || statusB["saved"] != true || statusB["adopted"] != true {
			t.Fatalf("statusB = %#v, want ok/saved/adopted for reused %q", statusB, idB)
		}
		credIDs := listCredentialIDsV8(t, router)
		if !credIDs[idA] || !credIDs[idB] || len(credIDs) != 2 {
			t.Fatalf("credentials list = %v, want exactly {%q, %q}", credIDs, idA, idB)
		}
	})

	t.Run("antigravity_reuses_legacy_credential", func(t *testing.T) {
		authDir := t.TempDir()
		manager := coreauth.NewManager(nil, nil, nil)

		legacyIDB := "antigravity-acct-b@example.com.json"
		legacyPathB := filepath.Join(authDir, legacyIDB)
		const oldAccessB = "ag-access-b-old"
		rawLegacyB, errMarshal := json.Marshal(map[string]any{
			"type":          "antigravity",
			"email":         "acct-b@example.com",
			"access_token":  oldAccessB,
			"refresh_token": "ag-refresh-b-old",
			"project_id":    "ag-proj-b",
			"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
		if errMarshal != nil {
			t.Fatalf("marshal legacy antigravity B: %v", errMarshal)
		}
		if errWrite := os.WriteFile(legacyPathB, rawLegacyB, 0o600); errWrite != nil {
			t.Fatalf("write legacy antigravity B: %v", errWrite)
		}
		h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir, Port: 8317}, manager)
		if errReg := h.registerAuthFromFileWithID(context.Background(), legacyPathB, rawLegacyB, legacyIDB); errReg != nil {
			t.Fatalf("register legacy antigravity B: %v", errReg)
		}

		acctA := v8UntargetedAntigravityAccount{
			email:     "acct-a@example.com",
			subject:   "10002",
			projectID: "ag-proj-a",
			access:    "ag-access-a-new",
			refresh:   "ag-refresh-a-new",
		}
		acctB := v8UntargetedAntigravityAccount{
			email:     "acct-b@example.com",
			subject:   "10003",
			projectID: "ag-proj-b",
			access:    "ag-access-b-new",
			refresh:   "ag-refresh-b-new",
		}
		idA := "antigravity-" + antigravity.LoginAccountBinding(acctA.subject) + ".json"

		orig := newAntigravityOAuthService
		newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
			return &v8UntargetedAntigravityService{
				byCode: map[string]v8UntargetedAntigravityAccount{
					"ag-code-a": acctA,
					"ag-code-b": acctB,
				},
				byAccessToken: map[string]v8UntargetedAntigravityAccount{
					acctA.access: acctA,
					acctB.access: acctB,
					oldAccessB:   acctB,
				},
			}
		}
		t.Cleanup(func() { newAntigravityOAuthService = orig })

		router := newV8UntargetedOAuthRouter(h)
		// Start existing legacy account B first, then new account A, and complete in reverse order (A first, B last).
		stateB := startUntargetedOAuthV8(t, router, "antigravity")
		stateA := startUntargetedOAuthV8(t, router, "antigravity")

		submitOAuthCallbackV8(t, router, "antigravity", stateA, "ag-code-a")
		statusA := pollOAuthStatusUntilDone(t, router, stateA)
		submitOAuthCallbackV8(t, router, "antigravity", stateB, "ag-code-b")
		statusB := pollOAuthStatusUntilDone(t, router, stateB)

		if statusA["status"] != "ok" || statusA["auth_id"] != idA || statusA["saved"] != true || statusA["adopted"] != true {
			t.Fatalf("statusA = %#v, want ok/saved/adopted for %q", statusA, idA)
		}
		if statusB["status"] != "ok" || statusB["auth_id"] != legacyIDB || statusB["saved"] != true || statusB["adopted"] != true {
			t.Fatalf("statusB = %#v, want ok/saved/adopted for reused legacy %q", statusB, legacyIDB)
		}
		credIDs := listCredentialIDsV8(t, router)
		if !credIDs[idA] || !credIDs[legacyIDB] || len(credIDs) != 2 {
			t.Fatalf("credentials list = %v, want exactly {%q, %q}", credIDs, idA, legacyIDB)
		}
	})

	t.Run("devin", func(t *testing.T) {
		authDir := t.TempDir()
		manager := coreauth.NewManager(nil, nil, nil)

		const idA = "devin-user-a.json"
		const idB = "devin-user-b.json"
		pathB := filepath.Join(authDir, idB)
		oldTokB := devin.FormatSessionToken("tok-b-old")
		rawB, errMarshal := json.Marshal(map[string]any{
			"type":          "devin",
			"api_key":       oldTokB,
			"session_token": oldTokB,
			"email":         "b@example.com",
			"auth_kind":     "oauth",
		})
		if errMarshal != nil {
			t.Fatalf("marshal existing devin B: %v", errMarshal)
		}
		if errWrite := os.WriteFile(pathB, rawB, 0o600); errWrite != nil {
			t.Fatalf("write existing devin B: %v", errWrite)
		}
		h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir, Port: 8317}, manager)
		if errReg := h.registerAuthFromFileWithID(context.Background(), pathB, rawB, idB); errReg != nil {
			t.Fatalf("register existing devin B: %v", errReg)
		}

		orig := newDevinOAuthService
		newDevinOAuthService = func(*config.Config) devinOAuthService {
			return &fakeDevinOAuthService{
				exchange: func(_ context.Context, code, _ string) (string, error) {
					return "tok-" + code, nil
				},
				create: func(_ context.Context, token string) (*coreauth.Auth, error) {
					sessionToken := devin.FormatSessionToken(token)
					id := idA
					email := "a@example.com"
					if strings.Contains(token, "code-b") {
						id = idB
						email = "b@example.com"
					}
					return &coreauth.Auth{
						ID:       id,
						FileName: id,
						Provider: "devin",
						Status:   coreauth.StatusActive,
						Attributes: map[string]string{
							"api_key":       sessionToken,
							"session_token": sessionToken,
							"email":         email,
							"auth_kind":     "oauth",
						},
						Metadata: map[string]any{
							"type":          "devin",
							"api_key":       sessionToken,
							"session_token": sessionToken,
							"email":         email,
							"auth_kind":     "oauth",
						},
					}, nil
				},
			}
		}
		t.Cleanup(func() { newDevinOAuthService = orig })

		router := newV8UntargetedOAuthRouter(h)
		// Start existing account B first, then new account A, and complete in reverse order (A first, B last).
		stateB := startUntargetedOAuthV8(t, router, "devin")
		stateA := startUntargetedOAuthV8(t, router, "devin")

		submitOAuthCallbackV8(t, router, "devin", stateA, "code-a")
		statusA := pollOAuthStatusUntilDone(t, router, stateA)
		submitOAuthCallbackV8(t, router, "devin", stateB, "code-b")
		statusB := pollOAuthStatusUntilDone(t, router, stateB)

		if statusA["status"] != "ok" || statusA["auth_id"] != idA || statusA["saved"] != true || statusA["adopted"] != true {
			t.Fatalf("statusA = %#v, want ok/saved/adopted for %q", statusA, idA)
		}
		if statusB["status"] != "ok" || statusB["auth_id"] != idB || statusB["saved"] != true || statusB["adopted"] != true {
			t.Fatalf("statusB = %#v, want ok/saved/adopted for reused %q", statusB, idB)
		}
		credIDs := listCredentialIDsV8(t, router)
		if !credIDs[idA] || !credIDs[idB] || len(credIDs) != 2 {
			t.Fatalf("credentials list = %v, want exactly {%q, %q}", credIDs, idA, idB)
		}
	})
}

func TestStartOAuthV8UntargetedLoginReportsSavedSeparatelyFromAdoption(t *testing.T) {
	claudeID := claude.CredentialFileName("unadopted-claude@example.com", "org-u", "acct-u")
	agBinding := antigravity.LoginAccountBinding("10004")
	agID := "antigravity-" + agBinding + ".json"
	devinID := "devin-unadopted.json"

	cases := []struct {
		provider    string
		code        string
		wantAuthID  string
		installStub func(t *testing.T)
	}{
		{
			provider:   "claude",
			code:       "claude-unadopted-code",
			wantAuthID: claudeID,
			installStub: func(t *testing.T) {
				orig := newClaudeOAuthService
				newClaudeOAuthService = func(*config.Config, string) claudeOAuthService {
					return &v8UntargetedClaudeService{
						accounts: map[string]claude.ClaudeTokenData{
							"claude-unadopted-code": {
								AccessToken:      "claude-access-unadopted",
								RefreshToken:     "claude-refresh-unadopted",
								Email:            "unadopted-claude@example.com",
								AccountUUID:      "acct-u",
								OrganizationUUID: "org-u",
							},
						},
					}
				}
				t.Cleanup(func() { newClaudeOAuthService = orig })
			},
		},
		{
			provider:   "antigravity",
			code:       "ag-unadopted-code",
			wantAuthID: agID,
			installStub: func(t *testing.T) {
				acct := v8UntargetedAntigravityAccount{
					email:     "unadopted-ag@example.com",
					subject:   "10004",
					projectID: "ag-proj-unadopted",
					access:    "ag-access-unadopted",
					refresh:   "ag-refresh-unadopted",
				}
				orig := newAntigravityOAuthService
				newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
					return &v8UntargetedAntigravityService{
						byCode:        map[string]v8UntargetedAntigravityAccount{"ag-unadopted-code": acct},
						byAccessToken: map[string]v8UntargetedAntigravityAccount{acct.access: acct},
					}
				}
				t.Cleanup(func() { newAntigravityOAuthService = orig })
			},
		},
		{
			provider:   "devin",
			code:       "devin-unadopted-code",
			wantAuthID: devinID,
			installStub: func(t *testing.T) {
				orig := newDevinOAuthService
				newDevinOAuthService = func(*config.Config) devinOAuthService {
					return &fakeDevinOAuthService{
						exchange: func(_ context.Context, _, _ string) (string, error) {
							return "devin-tok-unadopted", nil
						},
						create: func(_ context.Context, token string) (*coreauth.Auth, error) {
							sessionToken := devin.FormatSessionToken(token)
							return &coreauth.Auth{
								ID:       devinID,
								FileName: devinID,
								Provider: "devin",
								Status:   coreauth.StatusActive,
								Attributes: map[string]string{
									"api_key":       sessionToken,
									"session_token": sessionToken,
									"auth_kind":     "oauth",
								},
								Metadata: map[string]any{
									"type":          "devin",
									"api_key":       sessionToken,
									"session_token": sessionToken,
									"auth_kind":     "oauth",
								},
							}, nil
						},
					}
				}
				t.Cleanup(func() { newDevinOAuthService = orig })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			tc.installStub(t)
			authDir := t.TempDir()
			manager := coreauth.NewManager(nil, nil, nil)
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir, Port: 8317}, manager)
			h.SetPostAuthPersistHook(func(context.Context, *coreauth.Auth) error {
				return errors.New("simulated runtime adoption failure")
			})
			router := newV8UntargetedOAuthRouter(h)

			state := startUntargetedOAuthV8(t, router, tc.provider)
			submitOAuthCallbackV8(t, router, tc.provider, state, tc.code)

			status := pollOAuthStatusUntilDone(t, router, state)
			if status["status"] != "ok" {
				t.Fatalf("status = %#v, want ok when saved to storage", status)
			}
			if status["auth_id"] != tc.wantAuthID {
				t.Fatalf("auth_id = %v, want %q (full status: %#v)", status["auth_id"], tc.wantAuthID, status)
			}
			if status["saved"] != true || status["adopted"] != false {
				t.Fatalf("expected saved=true and adopted=false, got %#v", status)
			}
			if status["recovery_stage"] != coreauth.RecoveryStageCredentialSaved {
				t.Fatalf("recovery_stage = %v, want %q", status["recovery_stage"], coreauth.RecoveryStageCredentialSaved)
			}
			adoptErr, _ := status["adoption_error"].(string)
			if strings.TrimSpace(adoptErr) == "" {
				t.Fatalf("expected non-empty adoption_error, got %#v", status)
			}

			// Delayed runtime adoption without a forced ID transitions subsequent polls to adopted=true.
			h.SetPostAuthPersistHook(nil)
			savedPath := filepath.Join(authDir, tc.wantAuthID)
			if errReg := h.registerAuthFromFile(context.Background(), savedPath, nil); errReg != nil {
				t.Fatalf("delayed registerAuthFromFile: %v", errReg)
			}
			adoptedStatus := pollOAuthStatusUntilDone(t, router, state)
			if adoptedStatus["status"] != "ok" || adoptedStatus["auth_id"] != tc.wantAuthID ||
				adoptedStatus["saved"] != true || adoptedStatus["adopted"] != true ||
				adoptedStatus["recovery_stage"] != coreauth.RecoveryStageLoaded {
				t.Fatalf("expected delayed adoption to report adopted=true loaded, got %#v", adoptedStatus)
			}
			if _, hasAdoptErr := adoptedStatus["adoption_error"]; hasAdoptErr {
				t.Fatalf("expected adoption_error cleared after delayed adoption, got %#v", adoptedStatus)
			}
		})
	}
}

func TestStartOAuthV8UntargetedAntigravityRecoveryErrorPreserved(t *testing.T) {
	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)

	legacyPath := filepath.Join(authDir, "antigravity-unverified@example.com.json")
	rawLegacy, errMarshal := json.Marshal(map[string]any{
		"type":          "antigravity",
		"email":         "unverified@example.com",
		"access_token":  "ag-unverifiable-old-token",
		"refresh_token": "ag-old-refresh",
		"project_id":    "ag-proj-old",
	})
	if errMarshal != nil {
		t.Fatalf("marshal legacy antigravity: %v", errMarshal)
	}
	if errWrite := os.WriteFile(legacyPath, rawLegacy, 0o600); errWrite != nil {
		t.Fatalf("write legacy antigravity: %v", errWrite)
	}

	acct := v8UntargetedAntigravityAccount{
		email:     "unverified@example.com",
		subject:   "10005",
		projectID: "ag-proj-new",
		access:    "ag-access-new",
		refresh:   "ag-refresh-new",
	}
	orig := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return &v8UntargetedAntigravityService{
			byCode:        map[string]v8UntargetedAntigravityAccount{"ag-unverified-code": acct},
			byAccessToken: map[string]v8UntargetedAntigravityAccount{acct.access: acct},
		}
	}
	t.Cleanup(func() { newAntigravityOAuthService = orig })

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir, Port: 8317}, manager)
	router := newV8UntargetedOAuthRouter(h)

	state := startUntargetedOAuthV8(t, router, "antigravity")
	submitOAuthCallbackV8(t, router, "antigravity", state, "ag-unverified-code")

	status := pollOAuthStatusUntilDone(t, router, state)
	if status["status"] != "error" {
		t.Fatalf("status = %#v, want error", status)
	}
	errMsg, _ := status["error"].(string)
	if !strings.Contains(errMsg, "name") && !strings.Contains(errMsg, "auth_index") {
		t.Fatalf("error = %q, want targeted credential recovery guidance", errMsg)
	}
}

func TestStartOAuthV8UntargetedLoginDelayedAdoptionWindowsNormalizedID(t *testing.T) {
	claudeMixedID := claude.CredentialFileName("Alice@Example.com", "org-win-1", "acct-win-1")
	devinMixedID := "devin-Alice.json"

	cases := []struct {
		provider      string
		code          string
		mixedID       string
		unrelatedAuth func(lowerID, path string) *coreauth.Auth
		installStub   func(t *testing.T)
	}{
		{
			provider: "claude",
			code:     "claude-win-code",
			mixedID:  claudeMixedID,
			unrelatedAuth: func(lowerID, path string) *coreauth.Auth {
				return &coreauth.Auth{
					ID:       lowerID,
					FileName: lowerID,
					Provider: "claude",
					Status:   coreauth.StatusActive,
					Attributes: map[string]string{
						coreauth.AttributePath:          path,
						coreauth.AttributeSource:        path,
						coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
					},
					Metadata: map[string]any{
						"type":          "claude",
						"email":         "Alice@Example.com",
						"access_token":  "claude-unrelated-access",
						"refresh_token": "claude-unrelated-refresh",
					},
				}
			},
			installStub: func(t *testing.T) {
				orig := newClaudeOAuthService
				newClaudeOAuthService = func(*config.Config, string) claudeOAuthService {
					return &v8UntargetedClaudeService{
						accounts: map[string]claude.ClaudeTokenData{
							"claude-win-code": {
								AccessToken:      "claude-win-access",
								RefreshToken:     "claude-win-refresh",
								Email:            "Alice@Example.com",
								AccountUUID:      "acct-win-1",
								OrganizationUUID: "org-win-1",
							},
						},
					}
				}
				t.Cleanup(func() { newClaudeOAuthService = orig })
			},
		},
		{
			provider: "devin",
			code:     "devin-win-code",
			mixedID:  devinMixedID,
			unrelatedAuth: func(lowerID, path string) *coreauth.Auth {
				unrelatedTok := devin.FormatSessionToken("devin-unrelated-tok")
				return &coreauth.Auth{
					ID:       lowerID,
					FileName: lowerID,
					Provider: "devin",
					Status:   coreauth.StatusActive,
					Attributes: map[string]string{
						coreauth.AttributePath:          path,
						coreauth.AttributeSource:        path,
						coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
						"api_key":                       unrelatedTok,
						"session_token":                 unrelatedTok,
					},
					Metadata: map[string]any{
						"type":          "devin",
						"api_key":       unrelatedTok,
						"session_token": unrelatedTok,
						"auth_kind":     "oauth",
					},
				}
			},
			installStub: func(t *testing.T) {
				orig := newDevinOAuthService
				newDevinOAuthService = func(*config.Config) devinOAuthService {
					return &fakeDevinOAuthService{
						exchange: func(_ context.Context, _, _ string) (string, error) {
							return "devin-win-tok", nil
						},
						create: func(_ context.Context, token string) (*coreauth.Auth, error) {
							sessionToken := devin.FormatSessionToken(token)
							return &coreauth.Auth{
								ID:       devinMixedID,
								FileName: devinMixedID,
								Provider: "devin",
								Status:   coreauth.StatusActive,
								Attributes: map[string]string{
									"api_key":       sessionToken,
									"session_token": sessionToken,
									"auth_kind":     "oauth",
								},
								Metadata: map[string]any{
									"type":          "devin",
									"api_key":       sessionToken,
									"session_token": sessionToken,
									"auth_kind":     "oauth",
								},
							}, nil
						},
					}
				}
				t.Cleanup(func() { newDevinOAuthService = orig })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			tc.installStub(t)
			authDir := t.TempDir()
			manager := coreauth.NewManager(nil, nil, nil)
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir, Port: 8317}, manager)
			h.SetPostAuthPersistHook(func(context.Context, *coreauth.Auth) error {
				return errors.New("simulated sync registration failure")
			})
			router := newV8UntargetedOAuthRouter(h)

			state := startUntargetedOAuthV8(t, router, tc.provider)
			submitOAuthCallbackV8(t, router, tc.provider, state, tc.code)

			initialStatus := pollOAuthStatusUntilDone(t, router, state)
			if initialStatus["status"] != "ok" || initialStatus["auth_id"] != tc.mixedID || initialStatus["saved"] != true || initialStatus["adopted"] != false {
				t.Fatalf("initialStatus = %#v, want saved=true adopted=false for %q", initialStatus, tc.mixedID)
			}

			lowerID := strings.ToLower(tc.mixedID)
			if lowerID == tc.mixedID {
				t.Fatalf("test setup requires mixed-case ID, got %q", tc.mixedID)
			}
			savedPath := filepath.Join(authDir, tc.mixedID)

			origIsWindows := isWindowsRuntime
			t.Cleanup(func() { isWindowsRuntime = origIsWindows })

			// On Windows, an unrelated grant at the lowercased ID must not falsely satisfy adoption.
			isWindowsRuntime = func() bool { return true }
			if errUpsert := h.upsertAuthRecord(context.Background(), tc.unrelatedAuth(lowerID, savedPath)); errUpsert != nil {
				t.Fatalf("upsert unrelated auth: %v", errUpsert)
			}
			unrelatedStatus := pollOAuthStatusUntilDone(t, router, state)
			if unrelatedStatus["adopted"] != false || unrelatedStatus["auth_id"] != tc.mixedID {
				t.Fatalf("unrelated lowercased auth must not be adopted: %#v", unrelatedStatus)
			}

			// Simulate delayed file-watcher adoption on Windows (lowercase file-relative ID without forced preferredID).
			h.SetPostAuthPersistHook(nil)
			adoptedFromDisk, errBuild := h.buildAuthFromFileData(savedPath, nil)
			if errBuild != nil {
				t.Fatalf("buildAuthFromFileData: %v", errBuild)
			}
			adoptedFromDisk.ID = lowerID
			if errUpsert := h.upsertAuthRecord(context.Background(), adoptedFromDisk); errUpsert != nil {
				t.Fatalf("upsert delayed watcher auth: %v", errUpsert)
			}

			// On non-Windows hosts, exact ID matching stays strict.
			isWindowsRuntime = func() bool { return false }
			nonWinStatus := pollOAuthStatusUntilDone(t, router, state)
			if nonWinStatus["adopted"] != false || nonWinStatus["auth_id"] != tc.mixedID {
				t.Fatalf("non-Windows poll must keep exact ID matching: %#v", nonWinStatus)
			}

			// On Windows, a matching file-backed credential registered under the lowercased ID is adopted.
			isWindowsRuntime = func() bool { return true }
			adoptedStatus := pollOAuthStatusUntilDone(t, router, state)
			if adoptedStatus["status"] != "ok" || adoptedStatus["saved"] != true || adoptedStatus["adopted"] != true ||
				adoptedStatus["recovery_stage"] != coreauth.RecoveryStageLoaded || adoptedStatus["auth_id"] != lowerID {
				t.Fatalf("expected delayed Windows adoption with auth_id=%q, got %#v", lowerID, adoptedStatus)
			}
			if _, hasAdoptErr := adoptedStatus["adoption_error"]; hasAdoptErr {
				t.Fatalf("expected adoption_error cleared after delayed adoption, got %#v", adoptedStatus)
			}
			credIDs := listCredentialIDsV8(t, router)
			if !credIDs[lowerID] {
				t.Fatalf("credentials list %v missing normalized auth_id %q", credIDs, lowerID)
			}

			// Subsequent poll continues returning the adopted normalized ID.
			repeatStatus := pollOAuthStatusUntilDone(t, router, state)
			if repeatStatus["adopted"] != true || repeatStatus["auth_id"] != lowerID {
				t.Fatalf("repeat poll = %#v, want adopted=true auth_id=%q", repeatStatus, lowerID)
			}
		})
	}
}

package management

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type stubAntigravityProjectOAuthService struct {
	email      string
	projectID  string
	projectErr error
}

func (s *stubAntigravityProjectOAuthService) BuildAuthURL(state, _ string) string {
	return "https://accounts.google.com/o/oauth2/v2/auth?state=" + state
}

func (s *stubAntigravityProjectOAuthService) ExchangeCodeForTokens(_ context.Context, code, _ string) (*antigravity.TokenResponse, error) {
	return &antigravity.TokenResponse{
		AccessToken:  "ag-access-" + code,
		RefreshToken: "ag-refresh-" + code,
		ExpiresIn:    3600,
		TokenType:    "Bearer",
	}, nil
}

func (s *stubAntigravityProjectOAuthService) FetchUserInfo(_ context.Context, _ string) (string, error) {
	return s.email, nil
}

func (s *stubAntigravityProjectOAuthService) FetchProjectID(_ context.Context, _ string) (string, error) {
	return s.projectID, s.projectErr
}

func (s *stubAntigravityProjectOAuthService) FetchLoginIdentity(ctx context.Context, token string) (string, string, error) {
	email, errInfo := s.FetchUserInfo(ctx, token)
	return email, "10001", errInfo
}

func (s *stubAntigravityProjectOAuthService) FetchLoginProject(ctx context.Context, token string) (antigravity.LoginProject, error) {
	id, errProject := s.FetchProjectID(ctx, token)
	return antigravity.LoginProject{ID: strings.TrimSpace(id)}, errProject
}

func TestRequestAntigravityTokenFailsSessionWhenFetchProjectIDErrorsWithoutProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name       string
		email      string
		projectID  string
		projectErr error
	}{
		{
			name:  "tos_violation_403",
			email: "broken-proj@example.com",
			projectErr: &antigravity.HTTPStatusError{
				StatusCodeValue: http.StatusForbidden,
				Message:         "request failed with status 403: TOS_VIOLATION",
			},
		},
		{
			name:  "validation_required_403",
			email: "validation-required@example.com",
			projectErr: &antigravity.HTTPStatusError{
				StatusCodeValue: http.StatusForbidden,
				Message:         "request failed with status 403: VALIDATION_REQUIRED",
			},
		},
		{
			name:       "upstream_transport_error",
			email:      "transport-fail@example.com",
			projectErr: errors.New("dial tcp: connection refused"),
		},
		{
			name:      "empty_project_id",
			email:     "empty-proj@example.com",
			projectID: "   ",
		},
		{
			name:      "placeholder_project_id",
			email:     "placeholder-proj@example.com",
			projectID: "default-cli-project",
		},
		{
			name:      "malformed_project_id",
			email:     "malformed-proj@example.com",
			projectID: "projects/example-project",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origFactory := newAntigravityOAuthService
			newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
				return &stubAntigravityProjectOAuthService{
					email:      tc.email,
					projectID:  tc.projectID,
					projectErr: tc.projectErr,
				}
			}
			t.Cleanup(func() { newAntigravityOAuthService = origFactory })

			authDir := t.TempDir()
			manager := coreauth.NewManager(nil, nil, nil)
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

			router := gin.New()
			router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
			router.GET("/status", h.GetAuthStatus)

			startRec := httptest.NewRecorder()
			startReq := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"antigravity"}`))
			startReq.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(startRec, startReq)
			if startRec.Code != http.StatusOK {
				t.Fatalf("StartOAuthV8 status = %d, body = %s", startRec.Code, startRec.Body.String())
			}

			var startResp struct {
				State string `json:"state"`
			}
			if errUnmarshal := json.Unmarshal(startRec.Body.Bytes(), &startResp); errUnmarshal != nil {
				t.Fatalf("unmarshal start response: %v", errUnmarshal)
			}
			if strings.TrimSpace(startResp.State) == "" {
				t.Fatalf("expected non-empty state, got %s", startRec.Body.String())
			}
			t.Cleanup(func() { CancelOAuthSession(startResp.State) })

			if _, errCb := WriteOAuthCallbackFileForPendingSession(authDir, "antigravity", startResp.State, "ag-code", ""); errCb != nil {
				t.Fatalf("write callback file: %v", errCb)
			}

			statusResp := waitForOAuthStatus(t, router, startResp.State)
			if statusResp.Status != "error" || statusResp.Error != "Failed to verify project or account eligibility" {
				t.Fatalf("status = %#v, want status=error error=%q", statusResp, "Failed to verify project or account eligibility")
			}

			entries, errReadDir := os.ReadDir(authDir)
			if errReadDir != nil {
				t.Fatalf("read authDir: %v", errReadDir)
			}
			for _, entry := range entries {
				if strings.HasSuffix(entry.Name(), ".json") {
					t.Fatalf("unexpected credential file persisted on FetchProjectID failure: %s", entry.Name())
				}
			}

			if registered := manager.List(); len(registered) != 0 {
				t.Fatalf("expected no auth registered in manager on FetchProjectID failure, got %d (%+v)", len(registered), registered)
			}
		})
	}
}

func TestRequestAntigravityTokenSucceedsAndTrimsProjectIDWithoutProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return &stubAntigravityProjectOAuthService{
			email:     "healthy-proj@example.com",
			projectID: "  ag-proj-123  ",
		}
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)

	startRec := httptest.NewRecorder()
	startReq := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"antigravity"}`))
	startReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("StartOAuthV8 status = %d, body = %s", startRec.Code, startRec.Body.String())
	}

	var startResp struct {
		State string `json:"state"`
	}
	if errUnmarshal := json.Unmarshal(startRec.Body.Bytes(), &startResp); errUnmarshal != nil {
		t.Fatalf("unmarshal start response: %v", errUnmarshal)
	}
	t.Cleanup(func() { CancelOAuthSession(startResp.State) })

	if _, errCb := WriteOAuthCallbackFileForPendingSession(authDir, "antigravity", startResp.State, "ag-code", ""); errCb != nil {
		t.Fatalf("write callback file: %v", errCb)
	}

	statusResp := waitForOAuthStatus(t, router, startResp.State)
	if statusResp.Status != "ok" {
		t.Fatalf("status = %#v, want ok", statusResp)
	}

	expectedFile := "antigravity-" + antigravity.LoginAccountBinding("10001") + ".json"
	if _, errStat := os.Stat(filepath.Join(authDir, expectedFile)); errStat != nil {
		t.Fatalf("expected persisted credential file %s: %v", expectedFile, errStat)
	}

	registered := manager.List()
	if len(registered) != 1 {
		t.Fatalf("expected 1 registered auth, got %d", len(registered))
	}
	gotProject, _ := registered[0].Metadata["project_id"].(string)
	if gotProject != "ag-proj-123" {
		t.Fatalf("registered Metadata[project_id] = %q, want %q", gotProject, "ag-proj-123")
	}
}

type stubAntigravityPKCEOAuthService struct {
	stubAntigravityProjectOAuthService
	mu            sync.Mutex
	state         string
	codeChallenge string
	codeVerifier  string
}

func (s *stubAntigravityPKCEOAuthService) BuildAuthURLWithPKCE(state, _ string, codeChallenge string) string {
	s.mu.Lock()
	s.state = state
	s.codeChallenge = codeChallenge
	s.mu.Unlock()
	return "https://accounts.google.com/o/oauth2/v2/auth?state=" + state + "&code_challenge=" + codeChallenge + "&code_challenge_method=S256"
}

func (s *stubAntigravityPKCEOAuthService) ExchangeCodeForTokensWithPKCE(_ context.Context, code, _ string, codeVerifier string) (*antigravity.TokenResponse, error) {
	s.mu.Lock()
	s.codeVerifier = codeVerifier
	s.mu.Unlock()
	return &antigravity.TokenResponse{
		AccessToken:  "ag-pkce-access-" + code,
		RefreshToken: "ag-pkce-refresh-" + code,
		ExpiresIn:    3600,
		TokenType:    "Bearer",
	}, nil
}

func TestRequestAntigravityTokenUsesPKCES256WhenSupported(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stub := &stubAntigravityPKCEOAuthService{
		stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{
			email:     "pkce-user@example.com",
			projectID: "ag-proj-pkce",
		},
	}
	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return stub
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)

	startRec := httptest.NewRecorder()
	startReq := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"antigravity"}`))
	startReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("StartOAuthV8 status = %d, body = %s", startRec.Code, startRec.Body.String())
	}

	var startResp struct {
		State string `json:"state"`
		URL   string `json:"url"`
	}
	if errUnmarshal := json.Unmarshal(startRec.Body.Bytes(), &startResp); errUnmarshal != nil {
		t.Fatalf("unmarshal start response: %v", errUnmarshal)
	}
	t.Cleanup(func() { CancelOAuthSession(startResp.State) })
	if !strings.Contains(startResp.URL, "code_challenge_method=S256") {
		t.Fatalf("start URL missing PKCE S256: %q", startResp.URL)
	}

	if _, errCb := WriteOAuthCallbackFileForPendingSession(authDir, "antigravity", startResp.State, "pkce-code", ""); errCb != nil {
		t.Fatalf("write callback file: %v", errCb)
	}

	statusResp := waitForOAuthStatus(t, router, startResp.State)
	if statusResp.Status != "ok" {
		t.Fatalf("status = %#v, want ok", statusResp)
	}

	stub.mu.Lock()
	challenge := stub.codeChallenge
	verifier := stub.codeVerifier
	stub.mu.Unlock()
	if challenge == "" || verifier == "" {
		t.Fatalf("expected non-empty PKCE challenge (%q) and verifier (%q)", challenge, verifier)
	}
	digest := sha256.Sum256([]byte(verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(digest[:])
	if challenge != wantChallenge {
		t.Fatalf("PKCE challenge %q does not match SHA256(verifier) %q", challenge, wantChallenge)
	}
}

func TestRequestAntigravityTokenLegacyV0RetainsNonPKCEBehavior(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stub := &stubAntigravityPKCEOAuthService{
		stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{
			email:     "legacy-v0@example.com",
			projectID: "ag-proj-legacy-v0",
		},
	}
	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return stub
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	router := gin.New()
	router.GET("/v0/management/antigravity-auth-url", h.RequestAntigravityToken)
	router.GET("/status", h.GetAuthStatus)

	startRec := httptest.NewRecorder()
	startReq := httptest.NewRequest(http.MethodGet, "/v0/management/antigravity-auth-url", nil)
	router.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("legacy RequestAntigravityToken status = %d, body = %s", startRec.Code, startRec.Body.String())
	}

	var startResp struct {
		State string `json:"state"`
		URL   string `json:"url"`
	}
	if errUnmarshal := json.Unmarshal(startRec.Body.Bytes(), &startResp); errUnmarshal != nil {
		t.Fatalf("unmarshal legacy start response: %v", errUnmarshal)
	}
	t.Cleanup(func() { CancelOAuthSession(startResp.State) })
	if strings.Contains(startResp.URL, "code_challenge_method=S256") || strings.Contains(startResp.URL, "code_challenge=") {
		t.Fatalf("legacy /v0/management/antigravity-auth-url must not emit PKCE params: %q", startResp.URL)
	}

	if _, errCb := WriteOAuthCallbackFileForPendingSession(authDir, "antigravity", startResp.State, "legacy-code", ""); errCb != nil {
		t.Fatalf("write callback file: %v", errCb)
	}

	statusResp := waitForOAuthStatus(t, router, startResp.State)
	if statusResp.Status != "ok" {
		t.Fatalf("status = %#v, want ok", statusResp)
	}

	stub.mu.Lock()
	challenge := stub.codeChallenge
	verifier := stub.codeVerifier
	stub.mu.Unlock()
	if challenge != "" || verifier != "" {
		t.Fatalf("legacy /v0/management/antigravity-auth-url must not invoke PKCE hooks: challenge=%q verifier=%q", challenge, verifier)
	}
}

func TestAntigravityV8AbortsSessionWhenCallbackTargetUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &stubAntigravityPKCEOAuthService{}
	original := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService { return stub }
	t.Cleanup(func() { newAntigravityOAuthService = original })

	// No management server port is configured, so no callback target is available.
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)
	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url?is_webui=true", strings.NewReader("{\"provider\":\"antigravity\"}"))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	stub.mu.Lock()
	state := stub.state
	stub.mu.Unlock()
	if recorder.Code != http.StatusInternalServerError || state == "" || IsOAuthSessionPending(state, "antigravity") {
		t.Fatal("failed V8 callback setup left a pending OAuth session")
	}
}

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
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

type stubAntigravityProjectOAuthService struct {
	email      string
	projectID  string
	projectErr error
	identityFn func(context.Context, string) (string, string, error)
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
	if s.identityFn != nil {
		return s.identityFn(ctx, token)
	}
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

type antigravityMemoryStore struct {
	mu      sync.Mutex
	authDir string
	entries []*coreauth.Auth
	saved   []*coreauth.Auth
}

func (s *antigravityMemoryStore) AuthDir() string {
	return s.authDir
}

func (s *antigravityMemoryStore) List(context.Context) ([]*coreauth.Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*coreauth.Auth, 0, len(s.entries))
	for _, entry := range s.entries {
		if entry != nil {
			out = append(out, entry.Clone())
		}
	}
	return out, nil
}

func (s *antigravityMemoryStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cloned := auth.Clone()
	s.saved = append(s.saved, cloned)
	for i, entry := range s.entries {
		if entry != nil && entry.ID == cloned.ID {
			s.entries[i] = cloned
			return cloned.ID, nil
		}
	}
	s.entries = append(s.entries, cloned)
	return cloned.ID, nil
}

func (s *antigravityMemoryStore) Delete(context.Context, string) error {
	return errors.New("unexpected deletion")
}

func runAntigravityV8UntargetedLogin(t *testing.T, router *gin.Engine, authDir, code string) oauthStatusResponse {
	t.Helper()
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
	if _, errCb := WriteOAuthCallbackFileForPendingSession(authDir, "antigravity", startResp.State, code, ""); errCb != nil {
		t.Fatalf("write callback file: %v", errCb)
	}
	return waitForOAuthStatus(t, router, startResp.State)
}

func TestAntigravityV8UntargetedReloginReusesPreBindingFileWithValidBearer(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		email    = "legacy-user@example.com"
		subject  = "10001"
		oldToken = "old-valid-access-token"
		fileName = "antigravity-legacy-user@example.com.json"
	)

	authDir := t.TempDir()
	legacyPath := filepath.Join(authDir, fileName)
	legacyContent := map[string]any{
		"type":            "antigravity",
		"email":           email,
		"project_id":      "old-project",
		"access_token":    oldToken,
		"refresh_token":   "old-refresh-token",
		"disabled":        true,
		"proxy_url":       "http://127.0.0.1:7890",
		"priority":        float64(3),
		"excluded_models": []any{"legacy-model"},
		"paid_tier":       "g1-pro-tier",
	}
	rawLegacy, errMarshal := json.Marshal(legacyContent)
	if errMarshal != nil {
		t.Fatalf("marshal legacy credential: %v", errMarshal)
	}
	if errWrite := os.WriteFile(legacyPath, rawLegacy, 0o600); errWrite != nil {
		t.Fatalf("write legacy credential: %v", errWrite)
	}

	var checkedOldBearer bool
	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return &stubAntigravityProjectOAuthService{
			email:     email,
			projectID: "ag-proj-123",
			identityFn: func(_ context.Context, bearer string) (string, string, error) {
				if bearer == oldToken {
					checkedOldBearer = true
				}
				return email, subject, nil
			},
		}
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	manager := coreauth.NewManager(nil, nil, nil)
	_, _ = manager.Register(context.Background(), &coreauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "antigravity",
		Disabled: true,
		Status:   coreauth.StatusDisabled,
		ProxyURL: "http://127.0.0.1:7890",
		Metadata: legacyContent,
		Attributes: map[string]string{
			coreauth.AttributePath: legacyPath,
		},
	})
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)

	statusResp := runAntigravityV8UntargetedLogin(t, router, authDir, "fresh-code")
	if statusResp.Status != "ok" {
		t.Fatalf("status = %#v, want ok", statusResp)
	}
	if !checkedOldBearer {
		t.Fatal("expected legacy proof identity check on existing access token")
	}

	dirEntries, errReadDir := os.ReadDir(authDir)
	if errReadDir != nil {
		t.Fatalf("read authDir: %v", errReadDir)
	}
	var jsonFiles []string
	for _, entry := range dirEntries {
		if strings.HasSuffix(entry.Name(), ".json") {
			jsonFiles = append(jsonFiles, entry.Name())
		}
	}
	if len(jsonFiles) != 1 || jsonFiles[0] != fileName {
		t.Fatalf("json files in authDir = %v, want only [%s]", jsonFiles, fileName)
	}

	savedRaw, errRead := os.ReadFile(legacyPath)
	if errRead != nil {
		t.Fatalf("read updated legacy file: %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(savedRaw, &saved); errUnmarshal != nil {
		t.Fatalf("unmarshal updated legacy file: %v", errUnmarshal)
	}
	if saved["access_token"] != "ag-access-fresh-code" {
		t.Fatalf("access_token = %v, want ag-access-fresh-code", saved["access_token"])
	}
	if saved[antigravity.LoginAccountBindingKey] != antigravity.LoginAccountBinding(subject) {
		t.Fatalf("binding = %v, want %s", saved[antigravity.LoginAccountBindingKey], antigravity.LoginAccountBinding(subject))
	}
	if saved["disabled"] != true || saved["proxy_url"] != "http://127.0.0.1:7890" || saved["priority"] != float64(3) {
		t.Fatalf("operator policy not preserved: disabled=%v proxy_url=%v priority=%v", saved["disabled"], saved["proxy_url"], saved["priority"])
	}
	if _, hasPaidTier := saved["paid_tier"]; hasPaidTier {
		t.Fatalf("expected stale paid_tier to be cleared, got %v", saved["paid_tier"])
	}

	registered := manager.List()
	if len(registered) != 1 || registered[0].ID != fileName {
		t.Fatalf("registered auths = %d (%+v), want single in-place record %s", len(registered), registered, fileName)
	}
}

func TestAntigravityV8UntargetedReloginReusesAlreadyBoundLegacyNamedFile(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		email    = "bound-user@example.com"
		subject  = "10001"
		fileName = "antigravity-bound-user@example.com.json"
	)
	binding := antigravity.LoginAccountBinding(subject)

	authDir := t.TempDir()
	filePath := filepath.Join(authDir, fileName)
	existingContent := map[string]any{
		"type":                             "antigravity",
		"email":                            email,
		"project_id":                       "old-project",
		"access_token":                     "expired-access-token",
		"refresh_token":                    "expired-refresh-token",
		antigravity.LoginAccountBindingKey: binding,
		"proxy_url":                        "direct",
		"priority":                         float64(7),
	}
	rawExisting, errMarshal := json.Marshal(existingContent)
	if errMarshal != nil {
		t.Fatalf("marshal existing credential: %v", errMarshal)
	}
	if errWrite := os.WriteFile(filePath, rawExisting, 0o600); errWrite != nil {
		t.Fatalf("write existing credential: %v", errWrite)
	}

	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return &stubAntigravityProjectOAuthService{
			email:     email,
			projectID: "ag-proj-456",
			identityFn: func(_ context.Context, bearer string) (string, string, error) {
				if bearer == "expired-access-token" {
					return "", "", errors.New("expired token must not be probed when binding already matches")
				}
				return email, subject, nil
			},
		}
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)

	statusResp := runAntigravityV8UntargetedLogin(t, router, authDir, "relogin-code")
	if statusResp.Status != "ok" {
		t.Fatalf("status = %#v, want ok", statusResp)
	}

	dirEntries, errReadDir := os.ReadDir(authDir)
	if errReadDir != nil {
		t.Fatalf("read authDir: %v", errReadDir)
	}
	var jsonFiles []string
	for _, entry := range dirEntries {
		if strings.HasSuffix(entry.Name(), ".json") {
			jsonFiles = append(jsonFiles, entry.Name())
		}
	}
	if len(jsonFiles) != 1 || jsonFiles[0] != fileName {
		t.Fatalf("json files in authDir = %v, want only [%s]", jsonFiles, fileName)
	}

	savedRaw, errRead := os.ReadFile(filePath)
	if errRead != nil {
		t.Fatalf("read updated bound file: %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(savedRaw, &saved); errUnmarshal != nil {
		t.Fatalf("unmarshal updated bound file: %v", errUnmarshal)
	}
	if saved["access_token"] != "ag-access-relogin-code" {
		t.Fatalf("access_token = %v, want ag-access-relogin-code", saved["access_token"])
	}
	if saved["proxy_url"] != "direct" || saved["priority"] != float64(7) {
		t.Fatalf("custom fields not preserved: proxy_url=%v priority=%v", saved["proxy_url"], saved["priority"])
	}
}

func TestAntigravityV8UntargetedReloginRejectsUnverifiableLegacyFileAndGuidesRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		email    = "expired-legacy@example.com"
		oldToken = "expired-old-access-token"
		fileName = "antigravity-expired-legacy@example.com.json"
	)

	cases := []struct {
		name       string
		oldSubject string
		oldErr     error
	}{
		{name: "expired_or_unavailable_bearer", oldErr: errors.New("401 unauthorized")},
		{name: "different_google_subject", oldSubject: "20002"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			authDir := t.TempDir()
			legacyPath := filepath.Join(authDir, fileName)
			initialRaw := `{"type":"antigravity","email":"` + email + `","access_token":"` + oldToken + `","refresh_token":"old-refresh"}`
			if errWrite := os.WriteFile(legacyPath, []byte(initialRaw), 0o600); errWrite != nil {
				t.Fatalf("write legacy file: %v", errWrite)
			}

			origFactory := newAntigravityOAuthService
			newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
				return &stubAntigravityProjectOAuthService{
					email:     email,
					projectID: "ag-proj-789",
					identityFn: func(_ context.Context, bearer string) (string, string, error) {
						if bearer == oldToken {
							return email, tc.oldSubject, tc.oldErr
						}
						return email, "10001", nil
					},
				}
			}
			t.Cleanup(func() { newAntigravityOAuthService = origFactory })

			manager := coreauth.NewManager(nil, nil, nil)
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

			router := gin.New()
			router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
			router.GET("/status", h.GetAuthStatus)

			statusResp := runAntigravityV8UntargetedLogin(t, router, authDir, "unverified-code")
			if statusResp.Status != "error" {
				t.Fatalf("status = %#v, want error", statusResp)
			}
			if !strings.Contains(statusResp.Error, "name") && !strings.Contains(statusResp.Error, "auth_index") {
				t.Fatalf("error = %q, want actionable targeted credential recovery guidance", statusResp.Error)
			}

			afterRaw, errRead := os.ReadFile(legacyPath)
			if errRead != nil || string(afterRaw) != initialRaw {
				t.Fatalf("legacy file modified on rejected login: got %q (err=%v)", string(afterRaw), errRead)
			}
			canonicalPath := filepath.Join(authDir, "antigravity-"+antigravity.LoginAccountBinding("10001")+".json")
			if _, errStat := os.Stat(canonicalPath); !os.IsNotExist(errStat) {
				t.Fatalf("canonical file must not be forked on rejected login, stat err = %v", errStat)
			}
		})
	}
}

func TestAntigravityV8TargetedRecoveryThenUntargetedRelogin(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		email    = "recover-then-relogin@example.com"
		subject  = "10001"
		fileName = "antigravity-recover-then-relogin@example.com.json"
	)

	authDir := t.TempDir()
	filePath := filepath.Join(authDir, fileName)
	initialRaw := `{"type":"antigravity","email":"` + email + `","access_token":"expired-access","refresh_token":"old-refresh","proxy_url":"http://127.0.0.1:8888","priority":4,"paid_tier":"g1-pro-tier"}`
	if errWrite := os.WriteFile(filePath, []byte(initialRaw), 0o600); errWrite != nil {
		t.Fatalf("write legacy file: %v", errWrite)
	}

	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return &stubAntigravityProjectOAuthService{
			email:     email,
			projectID: "ag-proj-recover",
			identityFn: func(_ context.Context, bearer string) (string, string, error) {
				if bearer == "expired-access" {
					return "", "", errors.New("401 unauthorized")
				}
				return email, subject, nil
			},
		}
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	manager := coreauth.NewManager(nil, nil, nil)
	_, _ = manager.Register(context.Background(), &coreauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":          "antigravity",
			"email":         email,
			"access_token":  "expired-access",
			"refresh_token": "old-refresh",
			"proxy_url":     "http://127.0.0.1:8888",
			"priority":      float64(4),
			"paid_tier":     "g1-pro-tier",
		},
		Attributes: map[string]string{
			coreauth.AttributePath: filePath,
		},
	})
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)

	// 1. Targeted recovery binds the expired pre-binding file in place and preserves custom fields.
	startRec := httptest.NewRecorder()
	startReq := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"antigravity","name":"`+fileName+`"}`))
	startReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("targeted StartOAuthV8 status = %d, body = %s", startRec.Code, startRec.Body.String())
	}
	var startResp struct {
		State string `json:"state"`
	}
	if errUnmarshal := json.Unmarshal(startRec.Body.Bytes(), &startResp); errUnmarshal != nil {
		t.Fatalf("unmarshal targeted start response: %v", errUnmarshal)
	}
	t.Cleanup(func() { CancelOAuthSession(startResp.State) })
	if _, errCb := WriteOAuthCallbackFileForPendingSession(authDir, "antigravity", startResp.State, "recover-code", ""); errCb != nil {
		t.Fatalf("write targeted callback: %v", errCb)
	}
	recoverStatus := waitForOAuthStatus(t, router, startResp.State)
	if recoverStatus.Status != "ok" {
		t.Fatalf("targeted recovery status = %#v, want ok", recoverStatus)
	}

	recoveredRaw, errReadRecovered := os.ReadFile(filePath)
	if errReadRecovered != nil {
		t.Fatalf("read recovered file: %v", errReadRecovered)
	}
	var recovered map[string]any
	if errUnmarshal := json.Unmarshal(recoveredRaw, &recovered); errUnmarshal != nil {
		t.Fatalf("unmarshal recovered file: %v", errUnmarshal)
	}
	if _, hasPaidTier := recovered["paid_tier"]; hasPaidTier {
		t.Fatalf("expected stale paid_tier to be cleared on targeted recovery, got %v", recovered["paid_tier"])
	}

	// 2. Subsequent untargeted re-login succeeds in place using the newly persisted binding.
	reloginStatus := runAntigravityV8UntargetedLogin(t, router, authDir, "second-code")
	if reloginStatus.Status != "ok" {
		t.Fatalf("subsequent untargeted relogin status = %#v, want ok", reloginStatus)
	}
	finalRaw, errReadFinal := os.ReadFile(filePath)
	if errReadFinal != nil {
		t.Fatalf("read final file: %v", errReadFinal)
	}
	var final map[string]any
	if errUnmarshal := json.Unmarshal(finalRaw, &final); errUnmarshal != nil {
		t.Fatalf("unmarshal final file: %v", errUnmarshal)
	}
	if final["access_token"] != "ag-access-second-code" || final["proxy_url"] != "http://127.0.0.1:8888" || final["priority"] != float64(4) {
		t.Fatalf("subsequent untargeted relogin lost fields or token: %#v", final)
	}
}

func TestAntigravityV8UntargetedReloginReusesBoundRecordOnNonFileStore(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		email    = "backend-user@example.com"
		subject  = "10001"
		customID = "antigravity-custom-slot.json"
	)
	binding := antigravity.LoginAccountBinding(subject)

	existing := &coreauth.Auth{
		ID:       customID,
		FileName: customID,
		Provider: "antigravity",
		Disabled: true,
		Status:   coreauth.StatusDisabled,
		ProxyURL: "direct",
		Metadata: map[string]any{
			"type":                             "antigravity",
			"email":                            "old-alias@example.com",
			antigravity.LoginAccountBindingKey: binding,
			"disabled":                         true,
			"proxy_url":                        "direct",
			"excluded_models":                  []any{"private-*"},
		},
	}
	memStore := &antigravityMemoryStore{entries: []*coreauth.Auth{existing}}

	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return &stubAntigravityProjectOAuthService{
			email:     email,
			projectID: "ag-proj-mem",
		}
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	authDir := t.TempDir()
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	h.tokenStore = memStore

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)

	statusResp := runAntigravityV8UntargetedLogin(t, router, authDir, "mem-code")
	if statusResp.Status != "ok" {
		t.Fatalf("status = %#v, want ok", statusResp)
	}

	memStore.mu.Lock()
	defer memStore.mu.Unlock()
	if len(memStore.entries) != 1 || memStore.entries[0].ID != customID {
		t.Fatalf("store entries = %d (%+v), want single in-place record %s", len(memStore.entries), memStore.entries, customID)
	}
	got := memStore.entries[0]
	if got.Metadata["access_token"] != "ag-access-mem-code" || !got.Disabled || got.ProxyURL != "direct" {
		t.Fatalf("updated record did not preserve policy or tokens: %+v", got)
	}
}

func TestAntigravityV8UntargetedReloginNonFileStoreRejectsCorruptFileOnDisk(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		email   = "corrupt-git@example.com"
		subject = "10001"
	)
	binding := antigravity.LoginAccountBinding(subject)

	storeDir := t.TempDir()
	corruptPath := filepath.Join(storeDir, "antigravity-"+binding+".json")
	const corruptBody = "{corrupt"
	if errWrite := os.WriteFile(corruptPath, []byte(corruptBody), 0o600); errWrite != nil {
		t.Fatalf("write corrupt file: %v", errWrite)
	}

	memStore := &antigravityMemoryStore{authDir: storeDir}
	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
		return &stubAntigravityProjectOAuthService{
			email:     email,
			projectID: "ag-proj-corrupt",
		}
	}
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	authDir := t.TempDir()
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	h.tokenStore = memStore

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)

	statusResp := runAntigravityV8UntargetedLogin(t, router, authDir, "corrupt-code")
	if statusResp.Status != "error" {
		t.Fatalf("status = %#v, want error", statusResp)
	}
	memStore.mu.Lock()
	savedCount := len(memStore.saved)
	memStore.mu.Unlock()
	if savedCount != 0 {
		t.Fatalf("store.Save called %d times on corrupt target file, want 0", savedCount)
	}
	afterRaw, errRead := os.ReadFile(corruptPath)
	if errRead != nil || string(afterRaw) != corruptBody {
		t.Fatalf("corrupt file modified: got %q (err=%v)", string(afterRaw), errRead)
	}
}

func TestAntigravityV8UntargetedReloginRuntimeOwnerVerification(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		email    = "runtime-check@example.com"
		subject  = "10001"
		oldToken = "verified-legacy-token"
		fileName = "antigravity-runtime-check@example.com.json"
	)

	t.Run("rejects_unbound_runtime_with_different_access_token", func(t *testing.T) {
		authDir := t.TempDir()
		legacyPath := filepath.Join(authDir, fileName)
		initialRaw := `{"type":"antigravity","email":"` + email + `","access_token":"` + oldToken + `","refresh_token":"old-refresh"}`
		if errWrite := os.WriteFile(legacyPath, []byte(initialRaw), 0o600); errWrite != nil {
			t.Fatalf("write legacy file: %v", errWrite)
		}

		origFactory := newAntigravityOAuthService
		newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
			return &stubAntigravityProjectOAuthService{
				email:     email,
				projectID: "ag-proj-rt",
				identityFn: func(_ context.Context, _ string) (string, string, error) {
					return email, subject, nil
				},
			}
		}
		t.Cleanup(func() { newAntigravityOAuthService = origFactory })

		manager := coreauth.NewManager(nil, nil, nil)
		_, _ = manager.Register(context.Background(), &coreauth.Auth{
			ID:       fileName,
			FileName: fileName,
			Provider: "antigravity",
			Metadata: map[string]any{
				"type":         "antigravity",
				"email":        email,
				"access_token": "different-unproven-runtime-token",
			},
		})
		h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

		router := gin.New()
		router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
		router.GET("/status", h.GetAuthStatus)

		statusResp := runAntigravityV8UntargetedLogin(t, router, authDir, "rt-reject-code")
		if statusResp.Status != "error" {
			t.Fatalf("status = %#v, want error when runtime holds different unbound access token", statusResp)
		}
		afterRaw, errRead := os.ReadFile(legacyPath)
		if errRead != nil || string(afterRaw) != initialRaw {
			t.Fatalf("legacy file modified on rejected runtime mismatch: got %q (err=%v)", string(afterRaw), errRead)
		}
	})

	t.Run("accepts_email_less_legacy_file_when_runtime_holds_proven_token", func(t *testing.T) {
		authDir := t.TempDir()
		legacyPath := filepath.Join(authDir, fileName)
		initialRaw := `{"type":"antigravity","access_token":"` + oldToken + `","refresh_token":"old-refresh"}`
		if errWrite := os.WriteFile(legacyPath, []byte(initialRaw), 0o600); errWrite != nil {
			t.Fatalf("write legacy file: %v", errWrite)
		}

		origFactory := newAntigravityOAuthService
		newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
			return &stubAntigravityProjectOAuthService{
				email:     email,
				projectID: "ag-proj-rt",
				identityFn: func(_ context.Context, _ string) (string, string, error) {
					return email, subject, nil
				},
			}
		}
		t.Cleanup(func() { newAntigravityOAuthService = origFactory })

		manager := coreauth.NewManager(nil, nil, nil)
		_, _ = manager.Register(context.Background(), &coreauth.Auth{
			ID:       fileName,
			FileName: fileName,
			Provider: "antigravity",
			Metadata: map[string]any{
				"type":         "antigravity",
				"access_token": oldToken,
			},
		})
		h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

		router := gin.New()
		router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
		router.GET("/status", h.GetAuthStatus)

		statusResp := runAntigravityV8UntargetedLogin(t, router, authDir, "rt-ok-code")
		if statusResp.Status != "ok" {
			t.Fatalf("status = %#v, want ok for email-less legacy file with proven runtime bearer", statusResp)
		}
	})
}

type stubAntigravityExchangeErrOAuthService struct {
	stubAntigravityPKCEOAuthService
	exchangeErr error
}

func (s *stubAntigravityExchangeErrOAuthService) ExchangeCodeForTokens(context.Context, string, string) (*antigravity.TokenResponse, error) {
	return nil, s.exchangeErr
}

func (s *stubAntigravityExchangeErrOAuthService) ExchangeCodeForTokensWithPKCE(context.Context, string, string, string) (*antigravity.TokenResponse, error) {
	return nil, s.exchangeErr
}

func TestRequestAntigravityTokenV8LogsRedactedExchangeError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const proxyURL = "http://user:s3cret@proxy.example:8443"

	cases := []struct {
		name         string
		exchangeErr  error
		body         string
		wantInLog    string
		wantNotInLog []string
	}{
		{
			name:        "logs_exchange_error",
			exchangeErr: errors.New("antigravity token exchange: request failed: status 400: invalid_grant: Bad Request"),
			body:        `{"provider":"antigravity"}`,
			wantInLog:   "invalid_grant",
		},
		{
			name:         "redacts_session_proxy_credentials",
			exchangeErr:  errors.New(`Post "` + proxyURL + `": dial failed`),
			body:         `{"provider":"antigravity","proxy_url":"` + proxyURL + `"}`,
			wantInLog:    "dial failed",
			wantNotInLog: []string{"s3cret"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
			hook := logtest.NewGlobal()
			t.Cleanup(func() { log.StandardLogger().ReplaceHooks(origHooks) })

			origFactory := newAntigravityOAuthService
			newAntigravityOAuthService = func(*config.Config) antigravityOAuthService {
				return &stubAntigravityExchangeErrOAuthService{exchangeErr: tc.exchangeErr}
			}
			t.Cleanup(func() { newAntigravityOAuthService = origFactory })

			authDir := t.TempDir()
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, coreauth.NewManager(nil, nil, nil))

			router := gin.New()
			router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
			router.GET("/status", h.GetAuthStatus)

			startRec := httptest.NewRecorder()
			startReq := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(tc.body))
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
			if statusResp.Status != "error" || statusResp.Error != "Failed to exchange token" {
				t.Fatalf("status = %#v, want status=error error=%q", statusResp, "Failed to exchange token")
			}

			var found bool
			for _, entry := range hook.AllEntries() {
				for _, secret := range tc.wantNotInLog {
					if strings.Contains(entry.Message, secret) {
						t.Fatalf("log entry leaked %q: %q", secret, entry.Message)
					}
				}
				if entry.Level == log.ErrorLevel && strings.Contains(entry.Message, "Failed to exchange token") && strings.Contains(entry.Message, tc.wantInLog) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no error log entry containing %q and %q; entries = %v", "Failed to exchange token", tc.wantInLog, hook.AllEntries())
			}
		})
	}
}

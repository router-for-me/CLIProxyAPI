package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type stubAntigravityEnterpriseOAuthService struct {
	stubAntigravityProjectOAuthService
	mu            sync.Mutex
	licenceErr    error
	gotRefresh    string
	gotProjectID  string
	consumerCalls int
}

func (s *stubAntigravityEnterpriseOAuthService) FetchLoginProject(ctx context.Context, token string) (antigravity.LoginProject, error) {
	s.mu.Lock()
	s.consumerCalls++
	s.mu.Unlock()
	return s.stubAntigravityProjectOAuthService.FetchLoginProject(ctx, token)
}

func (s *stubAntigravityEnterpriseOAuthService) FetchEnterpriseLoginProject(_ context.Context, refreshToken, _ string, projectID string) (antigravity.LoginProject, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gotRefresh, s.gotProjectID = refreshToken, projectID
	if s.licenceErr != nil {
		return antigravity.LoginProject{}, s.licenceErr
	}
	return antigravity.LoginProject{ID: projectID, PaidTier: "enterprise-tier", AuthMode: antigravity.AuthModeBusinessLicensedEnterprise, LicenseLocation: "europe"}, nil
}

func newAntigravityEnterpriseLoginRouter(t *testing.T, stub antigravityOAuthService) (*gin.Engine, *coreauth.Manager, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService { return stub }
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	router := gin.New()
	router.GET("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.GET("/status", h.GetAuthStatus)
	return router, manager, authDir
}

func TestAntigravityEnterpriseLoginSavesEnterpriseCredential(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  func() *http.Request
	}{
		{"query parameters", func() *http.Request {
			query := url.Values{"provider": {"antigravity"}, "auth_mode": {"business_licensed_enterprise"}, "project_id": {"acme-gemini-prod"}}
			return httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?"+query.Encode(), nil)
		}},
		{"JSON body", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url",
				strings.NewReader(`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"projects/acme-gemini-prod"}`))
			req.Header.Set("Content-Type", "application/json")
			return req
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The consumer onboarding path fails, proving enterprise login never uses it.
			stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{
				email:      "admin@acme.example",
				projectErr: errors.New("consumer onboarding must not run"),
			}}
			router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)

			startRec := httptest.NewRecorder()
			router.ServeHTTP(startRec, tc.req())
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
			if statusResp := waitForOAuthStatus(t, router, startResp.State); statusResp.Status != "ok" {
				t.Fatalf("status = %#v, want ok", statusResp)
			}

			if stub.consumerCalls != 0 {
				t.Fatalf("consumer onboarding ran %d times, want 0", stub.consumerCalls)
			}
			if stub.gotRefresh != "ag-refresh-ag-code" || stub.gotProjectID != "acme-gemini-prod" {
				t.Fatalf("licence check got (refresh=%q, project=%q), want the login refresh token and acme-gemini-prod", stub.gotRefresh, stub.gotProjectID)
			}
			registered := manager.List()
			if len(registered) != 1 {
				t.Fatalf("expected 1 registered auth, got %d", len(registered))
			}
			meta := registered[0].Metadata
			for key, want := range map[string]string{
				"auth_mode":  "business_licensed_enterprise",
				"project_id": "acme-gemini-prod",
				"paid_tier":  "enterprise-tier",
			} {
				if got, _ := meta[key].(string); got != want {
					t.Errorf("Metadata[%s] = %q, want %q", key, got, want)
				}
			}
			// The stub authorization response carries no scope, so auth/aicode is
			// not granted. That says nothing about the Business AICode route.
			if granted, _ := meta["aicode_scope_granted"].(bool); granted {
				t.Errorf("Metadata[aicode_scope_granted] = %v, want false", meta["aicode_scope_granted"])
			}
			if coreauth.AntigravityAICodeGrantDeniedForScope(registered[0], coreauth.AntigravityAICodeTokenScope(registered[0])) {
				t.Error("the saved credential must not be scope-denied on its Business AICode route")
			}
			if !coreauth.AntigravityUsesEnterpriseAICodeRoute(registered[0]) {
				t.Error("the saved credential should route to Business AICode")
			}
		})
	}
}

func TestAntigravityEnterpriseLoginRejectsBadOptionsBeforeStartingSession(t *testing.T) {
	stub := &stubAntigravityEnterpriseOAuthService{}
	router, _, _ := newAntigravityEnterpriseLoginRouter(t, stub)
	for _, tc := range []struct {
		body      string
		wantError string
	}{
		{`{"provider":"antigravity","auth_mode":"business_agent_platform_paygo"}`, "invalid auth_mode"},
		{`{"provider":"antigravity","auth_mode":42}`, "invalid auth_mode"},
		{`{"provider":"antigravity","auth_mode":"business_licensed_enterprise"}`, "project_id is required for enterprise login"},
		{`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"default-cli-project"}`, "invalid project_id"},
		{`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"Not A Project"}`, "invalid project_id"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantError) {
			t.Errorf("body %s: status = %d, response = %s, want 400 with %q", tc.body, rec.Code, rec.Body.String(), tc.wantError)
		}
	}
}

// The start response acknowledges the account type the session completes. A
// client that asked for an enterprise login relies on it to tell this server
// from one that accepts the options and ignores them.
func TestAntigravityLoginStartAcknowledgesAuthMode(t *testing.T) {
	stub := &stubAntigravityEnterpriseOAuthService{}
	router, _, _ := newAntigravityEnterpriseLoginRouter(t, stub)
	for _, tc := range []struct {
		name, body            string
		wantMode, wantProject any
	}{
		{"enterprise", `{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"projects/acme-gemini-prod"}`, "business_licensed_enterprise", "acme-gemini-prod"},
		{"explicit consumer", `{"provider":"antigravity","auth_mode":"personal_consumer"}`, "personal_consumer", nil},
		{"no mode", `{"provider":"antigravity"}`, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("StartOAuthV8 status = %d, body = %s", rec.Code, rec.Body.String())
			}
			var resp map[string]any
			if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
				t.Fatalf("unmarshal start response: %v", errUnmarshal)
			}
			state, _ := resp["state"].(string)
			t.Cleanup(func() { CancelOAuthSession(state) })
			if resp["auth_mode"] != tc.wantMode || resp["project_id"] != tc.wantProject {
				t.Fatalf("acknowledgment = (auth_mode=%v, project_id=%v), want (%v, %v)", resp["auth_mode"], resp["project_id"], tc.wantMode, tc.wantProject)
			}
		})
	}
}

func TestAntigravityEnterpriseLoginFailsWhenLicenceCannotBeVerified(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"account without a licence", &antigravity.HTTPStatusError{StatusCodeValue: http.StatusForbidden, Message: "GEMINI_ENTERPRISE_LICENSE_REQUIRED"}},
		{"licence held for another project", errors.New("antigravity enterprise licence: the account holds no licence for this project")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAntigravityEnterpriseLoginFailsWhenLicenceCannotBeVerified(t, tc.err)
		})
	}
}

func testAntigravityEnterpriseLoginFailsWhenLicenceCannotBeVerified(t *testing.T, licenceErr error) {
	stub := &stubAntigravityEnterpriseOAuthService{
		stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{email: "admin@acme.example"},
		licenceErr:                         licenceErr,
	}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)

	startRec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url",
		strings.NewReader(`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"acme-gemini-prod"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(startRec, req)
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
	if statusResp.Status != "error" || statusResp.Error != "Failed to verify the enterprise licence for this project" {
		t.Fatalf("status = %#v, want the enterprise licence error", statusResp)
	}
	if registered := manager.List(); len(registered) != 0 {
		t.Fatalf("expected no credential after a failed licence check, got %d", len(registered))
	}
	if saved, _ := filepath.Glob(filepath.Join(authDir, "*.json")); len(saved) != 0 {
		t.Fatalf("a failed licence check must save nothing, found %v", saved)
	}
}

func TestAntigravityLoginOptionsKeepEnterpriseModeOnTargetedRelogin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	existing := &coreauth.Auth{ID: "antigravity-enterprise.json", Provider: "antigravity", Metadata: map[string]any{
		"auth_mode":  "business_licensed_enterprise",
		"project_id": "acme-gemini-prod",
	}}
	if _, errRegister := manager.Register(context.Background(), existing); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	resolve := func(query string, targeted bool) (antigravityLoginOptions, error) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?"+query, nil)
		if targeted {
			ctx.Set(oauthSessionTargetContextKey, oauthRecoveryTarget{OAuthReauthorizationTarget: sdkAuth.OAuthReauthorizationTarget{AuthID: existing.ID}})
		}
		return h.resolveAntigravityLoginOptions(ctx)
	}

	if opts, err := resolve("", true); err != nil || opts != (antigravityLoginOptions{authMode: "business_licensed_enterprise", projectID: "acme-gemini-prod"}) {
		t.Fatalf("targeted re-login options = (%+v, %v), want the stored enterprise mode and project", opts, err)
	}
	if opts, err := resolve("auth_mode=personal_consumer", true); err != nil || opts != (antigravityLoginOptions{authMode: "personal_consumer"}) {
		t.Fatalf("explicit personal re-login options = (%+v, %v), want personal_consumer", opts, err)
	}
	if opts, err := resolve("", false); err != nil || opts != (antigravityLoginOptions{}) {
		t.Fatalf("untargeted login options = (%+v, %v), want none", opts, err)
	}
}

// An administrator quota_project attribute outranks everything a login saves.
// A re-login for a different project is rejected before the user signs in.
func TestAntigravityLoginOptionsRejectProjectConflictingWithQuotaProjectAttribute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	existing := &coreauth.Auth{ID: "antigravity-enterprise.json", Provider: "antigravity",
		Attributes: map[string]string{"quota_project": "projects/pinned-project"},
		Metadata: map[string]any{
			"auth_mode":  "business_licensed_enterprise",
			"project_id": "acme-gemini-prod",
		},
	}
	if _, errRegister := manager.Register(context.Background(), existing); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	resolve := func(query string) (antigravityLoginOptions, error) {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?"+query, nil)
		ctx.Set(oauthSessionTargetContextKey, oauthRecoveryTarget{OAuthReauthorizationTarget: sdkAuth.OAuthReauthorizationTarget{AuthID: existing.ID}})
		return h.resolveAntigravityLoginOptions(ctx)
	}

	want := antigravityLoginOptions{authMode: "business_licensed_enterprise", projectID: "pinned-project"}
	if opts, err := resolve(""); err != nil || opts != want {
		t.Fatalf("inherited options = (%+v, %v), want the pinned quota project", opts, err)
	}
	if opts, err := resolve("project_id=pinned-project"); err != nil || opts != want {
		t.Fatalf("matching project options = (%+v, %v), want the pinned quota project", opts, err)
	}
	for _, query := range []string{"project_id=other-project", "auth_mode=business_licensed_enterprise&project_id=other-project"} {
		if _, err := resolve(query); err == nil || err.Error() != antigravityQuotaProjectConflictMessage {
			t.Errorf("resolve(%q) error = %v, want %q", query, err, antigravityQuotaProjectConflictMessage)
		}
	}
	if opts, err := resolve("auth_mode=personal_consumer"); err != nil || opts != (antigravityLoginOptions{authMode: "personal_consumer"}) {
		t.Fatalf("personal re-login options = (%+v, %v), want no project check", opts, err)
	}
}

func startAntigravityEnterpriseLogin(t *testing.T, router *gin.Engine, authDir, body, code string) oauthStatusResponse {
	t.Helper()
	startRec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(startRec, req)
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

func readAuthFileJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read %s: %v", path, errRead)
	}
	var out map[string]any
	if errUnmarshal := json.Unmarshal(raw, &out); errUnmarshal != nil {
		t.Fatalf("unmarshal %s: %v", path, errUnmarshal)
	}
	return out
}

// assertEnterpriseQuotaProject checks the stored file and the registered
// credential both resolve to the project whose licence was verified.
func assertEnterpriseQuotaProject(t *testing.T, manager *coreauth.Manager, path, id, want string) {
	t.Helper()
	stored := readAuthFileJSON(t, path)
	if stale, _ := stored["quota_project"].(string); stale != "" {
		t.Errorf("stored quota_project = %q, want it cleared", stale)
	}
	if got, _ := stored["project_id"].(string); got != want {
		t.Errorf("stored project_id = %q, want %q", got, want)
	}
	if got, _ := stored["priority"].(float64); got != 4 {
		t.Errorf("stored priority = %v, want operator metadata preserved", stored["priority"])
	}
	registered, ok := manager.GetByID(id)
	if !ok || registered == nil {
		t.Fatalf("credential %s is not registered", id)
	}
	if got := coreauth.ResolveAntigravityAICodeQuotaProject(registered); got != want {
		t.Errorf("effective quota project = %q, want %q", got, want)
	}
}

// A stored quota_project outranks project_id. Re-login with a new project must
// leave inference on the project whose licence was verified, not the old one.
func TestAntigravityEnterpriseTargetedReloginReplacesStaleQuotaProject(t *testing.T) {
	const fileName = "antigravity-admin@acme.example.json"
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{email: "admin@acme.example"}}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)
	filePath := filepath.Join(authDir, fileName)
	stored := map[string]any{
		"type":          "antigravity",
		"email":         "admin@acme.example",
		"access_token":  "expired-access",
		"refresh_token": "old-refresh",
		"auth_mode":     "business_licensed_enterprise",
		"project_id":    "old-project",
		"quota_project": "old-project",
		"priority":      float64(4),
	}
	raw, errMarshal := json.Marshal(stored)
	if errMarshal != nil {
		t.Fatalf("marshal stored credential: %v", errMarshal)
	}
	if errWrite := os.WriteFile(filePath, raw, 0o600); errWrite != nil {
		t.Fatalf("write stored credential: %v", errWrite)
	}
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID: fileName, FileName: fileName, Provider: "antigravity", Metadata: stored,
		Attributes: map[string]string{coreauth.AttributePath: filePath},
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	// The mode is inherited from the stored credential; only the project changes.
	status := startAntigravityEnterpriseLogin(t, router, authDir, `{"provider":"antigravity","name":"`+fileName+`","project_id":"new-project"}`, "relogin-code")
	if status.Status != "ok" {
		t.Fatalf("targeted re-login status = %#v, want ok", status)
	}
	if stub.gotProjectID != "new-project" {
		t.Fatalf("licence verified against %q, want new-project", stub.gotProjectID)
	}
	assertEnterpriseQuotaProject(t, manager, filePath, fileName, "new-project")
}

func TestAntigravityEnterpriseUntargetedReloginReplacesStaleQuotaProject(t *testing.T) {
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{email: "admin@acme.example"}}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)

	login := func(project, code string) {
		t.Helper()
		body := `{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"` + project + `"}`
		if status := startAntigravityEnterpriseLogin(t, router, authDir, body, code); status.Status != "ok" {
			t.Fatalf("login for %s status = %#v, want ok", project, status)
		}
	}
	login("old-project", "first-code")
	fileName := "antigravity-" + antigravity.LoginAccountBinding("10001") + ".json"
	filePath := filepath.Join(authDir, fileName)

	// An operator then pins the quota project and a priority in the stored file.
	stored := readAuthFileJSON(t, filePath)
	stored["quota_project"] = "old-project"
	stored["priority"] = float64(4)
	raw, errMarshal := json.Marshal(stored)
	if errMarshal != nil {
		t.Fatalf("marshal stored credential: %v", errMarshal)
	}
	if errWrite := os.WriteFile(filePath, raw, 0o600); errWrite != nil {
		t.Fatalf("write stored credential: %v", errWrite)
	}

	login("new-project", "second-code")
	if stub.gotProjectID != "new-project" {
		t.Fatalf("licence verified against %q, want new-project", stub.gotProjectID)
	}
	assertEnterpriseQuotaProject(t, manager, filePath, fileName, "new-project")
}

// An untargeted login that names no account type keeps the enterprise mode of
// the credential already stored for the account, so it must verify the licence
// for the stored project instead of onboarding a consumer project.
func TestAntigravityUntargetedLoginWithoutModeKeepsStoredEnterpriseProject(t *testing.T) {
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{email: "admin@acme.example"}}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)

	if status := startAntigravityEnterpriseLogin(t, router, authDir,
		`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"acme-gemini-prod"}`, "first-code"); status.Status != "ok" {
		t.Fatalf("enterprise login status = %#v, want ok", status)
	}
	fileName := "antigravity-" + antigravity.LoginAccountBinding("10001") + ".json"
	filePath := filepath.Join(authDir, fileName)

	// Consumer onboarding now fails, proving the second login never runs it.
	stub.mu.Lock()
	stub.projectErr = errors.New("consumer onboarding must not run")
	stub.gotRefresh, stub.gotProjectID = "", ""
	stub.mu.Unlock()

	if status := startAntigravityEnterpriseLogin(t, router, authDir, `{"provider":"antigravity"}`, "second-code"); status.Status != "ok" {
		t.Fatalf("untargeted re-login status = %#v, want ok", status)
	}
	stub.mu.Lock()
	consumerCalls, gotRefresh, gotProjectID := stub.consumerCalls, stub.gotRefresh, stub.gotProjectID
	stub.mu.Unlock()
	if consumerCalls != 0 {
		t.Fatalf("consumer onboarding ran %d times, want 0", consumerCalls)
	}
	if gotRefresh != "ag-refresh-second-code" || gotProjectID != "acme-gemini-prod" {
		t.Fatalf("licence check got (refresh=%q, project=%q), want the new refresh token and the stored project", gotRefresh, gotProjectID)
	}
	stored := readAuthFileJSON(t, filePath)
	if mode, project := stored["auth_mode"], stored["project_id"]; mode != antigravity.AuthModeBusinessLicensedEnterprise || project != "acme-gemini-prod" {
		t.Fatalf("stored (auth_mode, project_id) = (%v, %v), want the verified enterprise route", mode, project)
	}
	if registered, ok := manager.GetByID(fileName); !ok || coreauth.ResolveAntigravityAICodeQuotaProject(registered) != "acme-gemini-prod" {
		t.Fatalf("registered credential does not resolve to the verified enterprise project")
	}
}

// An untargeted login learns which credential it replaces only after sign-in.
// A conflicting quota_project attribute on that credential fails the session.
func TestAntigravityEnterpriseUntargetedLoginRejectsConflictingQuotaProjectAttribute(t *testing.T) {
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{email: "admin@acme.example"}}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)
	fileName := "antigravity-" + antigravity.LoginAccountBinding("10001") + ".json"
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID: fileName, FileName: fileName, Provider: "antigravity",
		Attributes: map[string]string{"quota_project": "pinned-project", "runtime_only": "true"},
		Metadata: map[string]any{
			"auth_mode": "business_licensed_enterprise", "project_id": "pinned-project",
			antigravity.LoginAccountBindingKey: antigravity.LoginAccountBinding("10001"),
		},
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}

	status := startAntigravityEnterpriseLogin(t, router, authDir,
		`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"other-project"}`, "conflict-code")
	if status.Status != "error" || status.Error != antigravityQuotaProjectConflictMessage {
		t.Fatalf("status = %#v, want the quota project conflict error", status)
	}
	if _, errStat := os.Stat(filepath.Join(authDir, fileName)); !os.IsNotExist(errStat) {
		t.Fatalf("a rejected login must not save a credential (stat error = %v)", errStat)
	}
}

// seedAntigravityCredentialFile stores a credential under fileName and registers
// it with the given administrator attributes, as a loaded auth file would be.
func seedAntigravityCredentialFile(t *testing.T, manager *coreauth.Manager, authDir, fileName string, stored map[string]any, attributes map[string]string) (string, []byte) {
	t.Helper()
	filePath := filepath.Join(authDir, fileName)
	raw, errMarshal := json.Marshal(stored)
	if errMarshal != nil {
		t.Fatalf("marshal stored credential: %v", errMarshal)
	}
	if errWrite := os.WriteFile(filePath, raw, 0o600); errWrite != nil {
		t.Fatalf("write stored credential: %v", errWrite)
	}
	attrs := map[string]string{coreauth.AttributePath: filePath}
	for key, value := range attributes {
		attrs[key] = value
	}
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID: fileName, FileName: fileName, Provider: "antigravity", Metadata: stored, Attributes: attrs,
	}); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	return filePath, raw
}

func assertAntigravityCredentialFileUntouched(t *testing.T, authDir, filePath string, want []byte) {
	t.Helper()
	got, errRead := os.ReadFile(filePath)
	if errRead != nil {
		t.Fatalf("read stored credential: %v", errRead)
	}
	if string(got) != string(want) {
		t.Fatalf("a rejected login changed the stored credential:\n got %s\nwant %s", got, want)
	}
	if saved, _ := filepath.Glob(filepath.Join(authDir, "*.json")); len(saved) != 1 {
		t.Fatalf("a rejected login must not add a credential, found %v", saved)
	}
}

// The account's credential may be stored under a name the login would not pick,
// such as an older email-based file. The verified account binding finds it, so
// the administrator's quota project on that credential still blocks a login for
// another project.
func TestAntigravityEnterpriseUntargetedLoginChecksCredentialFoundByBinding(t *testing.T) {
	const fileName = "antigravity-admin@acme.example.json"
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{email: "admin@acme.example"}}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)
	filePath, raw := seedAntigravityCredentialFile(t, manager, authDir, fileName, map[string]any{
		"type":                             "antigravity",
		"email":                            "admin@acme.example",
		"access_token":                     "expired-access",
		"refresh_token":                    "old-refresh",
		"auth_mode":                        "business_licensed_enterprise",
		"project_id":                       "pinned-project",
		antigravity.LoginAccountBindingKey: antigravity.LoginAccountBinding("10001"),
	}, map[string]string{"quota_project": "pinned-project"})

	status := startAntigravityEnterpriseLogin(t, router, authDir,
		`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"other-project"}`, "conflict-code")
	if status.Status != "error" || status.Error != antigravityQuotaProjectConflictMessage {
		t.Fatalf("status = %#v, want the quota project conflict error", status)
	}
	assertAntigravityCredentialFileUntouched(t, authDir, filePath, raw)
}

// A second credential that only shares the email is not the account's
// credential. It neither lends its enterprise route nor blocks the login.
func TestAntigravityUntargetedLoginDoesNotTrustEmailAlone(t *testing.T) {
	const fileName = "antigravity-other-account.json"
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{email: "admin@acme.example"}}
	_, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)
	seedAntigravityCredentialFile(t, manager, authDir, fileName, map[string]any{
		"type":                             "antigravity",
		"email":                            "admin@acme.example",
		"auth_mode":                        "business_licensed_enterprise",
		"project_id":                       "pinned-project",
		antigravity.LoginAccountBindingKey: antigravity.LoginAccountBinding("20002"),
	}, map[string]string{"quota_project": "pinned-project"})
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	if found := h.antigravityCredentialForSubject("10001"); found != nil {
		t.Fatalf("credential for another subject matched by email: %s", found.ID)
	}
	if opts := h.inheritStoredAntigravityEnterpriseLogin(antigravityLoginOptions{}, "10001"); opts != (antigravityLoginOptions{}) {
		t.Fatalf("login inherited %+v from a credential of another account", opts)
	}
	if found := h.antigravityCredentialForSubject("20002"); found == nil || found.ID != fileName {
		t.Fatalf("credential for its own subject not found: %+v", found)
	}
}

// Omitting the account type inherits the enterprise route of the account's
// credential even when that credential is stored under an email-based name.
func TestAntigravityUntargetedLoginWithoutModeInheritsEnterpriseFromBoundFile(t *testing.T) {
	const fileName = "antigravity-admin@acme.example.json"
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{
		email:      "admin@acme.example",
		projectErr: errors.New("consumer onboarding must not run"),
	}}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)
	filePath, _ := seedAntigravityCredentialFile(t, manager, authDir, fileName, map[string]any{
		"type":                             "antigravity",
		"email":                            "admin@acme.example",
		"access_token":                     "expired-access",
		"refresh_token":                    "old-refresh",
		"auth_mode":                        "business_licensed_enterprise",
		"project_id":                       "acme-gemini-prod",
		"priority":                         float64(4),
		antigravity.LoginAccountBindingKey: antigravity.LoginAccountBinding("10001"),
	}, nil)

	if status := startAntigravityEnterpriseLogin(t, router, authDir, `{"provider":"antigravity"}`, "second-code"); status.Status != "ok" {
		t.Fatalf("untargeted re-login status = %#v, want ok", status)
	}
	stub.mu.Lock()
	consumerCalls, gotRefresh, gotProjectID := stub.consumerCalls, stub.gotRefresh, stub.gotProjectID
	stub.mu.Unlock()
	if consumerCalls != 0 {
		t.Fatalf("consumer onboarding ran %d times, want 0", consumerCalls)
	}
	if gotRefresh != "ag-refresh-second-code" || gotProjectID != "acme-gemini-prod" {
		t.Fatalf("licence check got (refresh=%q, project=%q), want the new refresh token and the stored project", gotRefresh, gotProjectID)
	}
	if saved, _ := filepath.Glob(filepath.Join(authDir, "*.json")); len(saved) != 1 || saved[0] != filePath {
		t.Fatalf("credential files = %v, want only %s", saved, filePath)
	}
	stored := readAuthFileJSON(t, filePath)
	if stored["auth_mode"] != antigravity.AuthModeBusinessLicensedEnterprise || stored["access_token"] != "ag-access-second-code" {
		t.Fatalf("stored (auth_mode, access_token) = (%v, %v), want the refreshed enterprise credential", stored["auth_mode"], stored["access_token"])
	}
	assertEnterpriseQuotaProject(t, manager, filePath, fileName, "acme-gemini-prod")
}

// A file from before account bindings is located by email and then proved with
// its own bearer inside the save. Only then is the replaced credential known,
// so the administrator's quota project is checked again at that point.
func TestAntigravityEnterpriseLoginRechecksQuotaProjectOnTheAdoptedCredential(t *testing.T) {
	const (
		fileName = "antigravity-admin@acme.example.json"
		oldToken = "old-valid-access-token"
	)
	var provedOldBearer bool
	stub := &stubAntigravityEnterpriseOAuthService{stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{
		email: "admin@acme.example",
		identityFn: func(_ context.Context, bearer string) (string, string, error) {
			if bearer == oldToken {
				provedOldBearer = true
			}
			return "admin@acme.example", "10001", nil
		},
	}}
	router, manager, authDir := newAntigravityEnterpriseLoginRouter(t, stub)
	filePath, raw := seedAntigravityCredentialFile(t, manager, authDir, fileName, map[string]any{
		"type":          "antigravity",
		"email":         "admin@acme.example",
		"access_token":  oldToken,
		"refresh_token": "old-refresh",
		"project_id":    "pinned-project",
	}, map[string]string{"quota_project": "pinned-project"})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	if found := h.antigravityCredentialForSubject("10001"); found != nil {
		t.Fatalf("an unbound file must not be matched before the save proves it, got %s", found.ID)
	}

	status := startAntigravityEnterpriseLogin(t, router, authDir,
		`{"provider":"antigravity","auth_mode":"business_licensed_enterprise","project_id":"other-project"}`, "conflict-code")
	if status.Status != "error" || status.Error != antigravityQuotaProjectConflictMessage {
		t.Fatalf("status = %#v, want the quota project conflict error", status)
	}
	if !provedOldBearer {
		t.Fatal("the save must prove the stored file with its own bearer before adopting it")
	}
	assertAntigravityCredentialFileUntouched(t, authDir, filePath, raw)
	if registered, ok := manager.GetByID(fileName); !ok || coreauth.ResolveAntigravityAICodeQuotaProject(registered) != "pinned-project" {
		t.Fatal("the registered credential must keep the administrator's quota project")
	}
}

func TestListAuthFilesExposesAntigravityAuthModeOnV8Only(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	for _, auth := range []*coreauth.Auth{
		{ID: "enterprise.json", FileName: "enterprise.json", Provider: "antigravity", Metadata: map[string]any{"auth_mode": "business_licensed_enterprise", "project_id": "acme-gemini-prod"}},
		{ID: "consumer.json", FileName: "consumer.json", Provider: "antigravity", Metadata: map[string]any{"project_id": "consumer-proj-1"}},
	} {
		// Credentials without a file path are listed only when runtime-only.
		auth.Attributes = map[string]string{"runtime_only": "true"}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register auth: %v", errRegister)
		}
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)

	listFiles := func(v8 bool) map[string]map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil)
		h.ListAuthFiles(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Files []map[string]any `json:"files"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
			t.Fatalf("failed to unmarshal files: %v", errUnmarshal)
		}
		out := make(map[string]map[string]any, len(resp.Files))
		for _, f := range resp.Files {
			id, _ := f["id"].(string)
			out[id] = f
		}
		return out
	}

	v8Files := listFiles(true)
	if got := v8Files["enterprise.json"]["auth_mode"]; got != "business_licensed_enterprise" {
		t.Fatalf("v8 enterprise auth_mode = %v, want business_licensed_enterprise", got)
	}
	if _, present := v8Files["consumer.json"]["auth_mode"]; present {
		t.Fatal("v8 consumer entry must not carry auth_mode")
	}
	if _, present := listFiles(false)["enterprise.json"]["auth_mode"]; present {
		t.Fatal("a listing without the v8 contract must not gain auth_mode")
	}
}

package management

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/antigravityhttp"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type stubAntigravityUnifiedOAuthService struct {
	stubAntigravityPKCEOAuthService
	muUnified   sync.Mutex
	redirectURI string
	unifiedCode string
}

func (s *stubAntigravityUnifiedOAuthService) BuildUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge string) string {
	s.mu.Lock()
	s.state = state
	s.codeChallenge = codeChallenge
	s.mu.Unlock()
	s.muUnified.Lock()
	s.redirectURI = redirectURI
	s.muUnified.Unlock()
	return antigravity.NewAntigravityAuth(nil, nil).BuildUnifiedAuthURLWithPKCE(state, redirectURI, codeChallenge)
}

func (s *stubAntigravityUnifiedOAuthService) ExchangeUnifiedCodeForTokensWithPKCE(_ context.Context, code, redirectURI, codeVerifier string) (*antigravity.TokenResponse, error) {
	s.mu.Lock()
	s.codeVerifier = codeVerifier
	s.mu.Unlock()
	s.muUnified.Lock()
	s.redirectURI = redirectURI
	s.unifiedCode = code
	s.muUnified.Unlock()
	return &antigravity.TokenResponse{
		AccessToken:  "ag-unified-access-" + code,
		RefreshToken: "ag-unified-refresh-" + code,
		ExpiresIn:    3600,
		TokenType:    "Bearer",
		Scope:        "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/aicode",
		OAuthClient:  antigravity.OAuthClientUnified,
	}, nil
}

func TestStartOAuthV8AntigravityUnifiedDefaultLoopbackFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)

	stub := &stubAntigravityUnifiedOAuthService{
		stubAntigravityPKCEOAuthService: stubAntigravityPKCEOAuthService{
			stubAntigravityProjectOAuthService: stubAntigravityProjectOAuthService{
				email:     "user@example.com",
				projectID: "aicode-consumers",
			},
		},
	}
	origFactory := newAntigravityOAuthService
	newAntigravityOAuthService = func(*config.Config) antigravityOAuthService { return stub }
	t.Cleanup(func() { newAntigravityOAuthService = origFactory })

	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)

	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	router.POST("/v8/management/oauth/callback", h.PostOAuthCallbackV8)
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

	wantRedirect := fmt.Sprintf("http://localhost:%d/oauth-callback", antigravity.CallbackPort)
	parsedURL, errParse := url.Parse(startResp.URL)
	if errParse != nil {
		t.Fatalf("parse auth URL: %v", errParse)
	}
	q := parsedURL.Query()
	if q.Get("client_id") != antigravity.UnifiedClientID {
		t.Fatalf("client_id = %q, want %q", q.Get("client_id"), antigravity.UnifiedClientID)
	}
	if q.Get("redirect_uri") != wantRedirect {
		t.Fatalf("redirect_uri = %q, want %q", q.Get("redirect_uri"), wantRedirect)
	}
	if q.Get("scope") != antigravity.FlexibleAPIScope {
		t.Fatalf("scope = %q, want %q", q.Get("scope"), antigravity.FlexibleAPIScope)
	}

	// Standard WebUI payload: only {provider, redirect_url} without top-level state.
	cbURL := wantRedirect + "?state=" + url.QueryEscape(startResp.State) + "&code=4/0LoopbackUnifiedCode"
	cbBody := `{"provider":"antigravity","redirect_url":"` + cbURL + `"}`
	cbRec := httptest.NewRecorder()
	cbReq := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/callback", strings.NewReader(cbBody))
	cbReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusOK {
		t.Fatalf("PostOAuthCallbackV8 status = %d, body = %s", cbRec.Code, cbRec.Body.String())
	}

	statusResp := waitForOAuthStatus(t, router, startResp.State)
	if statusResp.Status != "ok" {
		t.Fatalf("status = %#v, want ok", statusResp)
	}

	stub.mu.Lock()
	challenge := stub.codeChallenge
	verifier := stub.codeVerifier
	stub.mu.Unlock()
	digest := sha256.Sum256([]byte(verifier))
	if want := base64.RawURLEncoding.EncodeToString(digest[:]); challenge != want {
		t.Fatalf("PKCE challenge %q != SHA256(verifier) %q", challenge, want)
	}

	stub.muUnified.Lock()
	gotRedirect := stub.redirectURI
	gotCode := stub.unifiedCode
	stub.muUnified.Unlock()
	if gotRedirect != wantRedirect || gotCode != "4/0LoopbackUnifiedCode" {
		t.Fatalf("unified exchange got (redirect=%q, code=%q)", gotRedirect, gotCode)
	}

	expectedFile := filepath.Join(authDir, "antigravity-"+antigravity.LoginAccountBinding("10001")+".json")
	rawSaved, errRead := os.ReadFile(expectedFile)
	if errRead != nil {
		t.Fatalf("read saved credential: %v", errRead)
	}
	var saved map[string]any
	if errUnmarshal := json.Unmarshal(rawSaved, &saved); errUnmarshal != nil {
		t.Fatalf("unmarshal saved credential: %v", errUnmarshal)
	}
	if saved[antigravity.OAuthClientMetadataKey] != antigravity.OAuthClientUnified {
		t.Fatalf("saved oauth_client = %v, want %q", saved[antigravity.OAuthClientMetadataKey], antigravity.OAuthClientUnified)
	}
}

func TestRefreshAntigravityOAuthAccessTokenV0VsV8Isolation(t *testing.T) {
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotForm, _ = url.ParseQuery(string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-at","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer srv.Close()

	prevURL := antigravityOAuthTokenURL
	antigravityOAuthTokenURL = srv.URL
	defer func() { antigravityOAuthTokenURL = prevURL }()

	h := NewHandlerWithoutConfigFilePath(&config.Config{}, nil)
	auth := &coreauth.Auth{
		ID:       "ag-unified.json",
		Provider: "antigravity",
		Metadata: map[string]any{
			"type":          "antigravity",
			"refresh_token": "unified-rt",
			"oauth_client":  "unified",
			"expired":       time.Now().Add(-time.Hour).Format(time.RFC3339),
		},
	}

	// Legacy v0 path (allowUnified=false) must retain original Consumer client behavior.
	tokV0, errV0 := h.refreshAntigravityOAuthAccessToken(context.Background(), auth, "")
	if errV0 != nil || tokV0 != "new-at" {
		t.Fatalf("v0 refreshAntigravityOAuthAccessToken() = (%q, %v), want (new-at, nil)", tokV0, errV0)
	}
	if gotForm.Get("client_id") != antigravity.ClientID || gotForm.Get("client_secret") != antigravity.ClientSecret || gotForm.Get("scope") != "" {
		t.Fatalf("v0 refresh used (%q, %q, scope=%q), want legacy consumer without scope", gotForm.Get("client_id"), gotForm.Get("client_secret"), gotForm.Get("scope"))
	}

	// V8 path (allowUnified=true) selects Unified client and explicit consumer scopes for unified credentials.
	tokV8, errV8 := h.refreshAntigravityOAuthAccessTokenWithOptions(context.Background(), auth, "", true)
	if errV8 != nil || tokV8 != "new-at" {
		t.Fatalf("v8 refreshAntigravityOAuthAccessTokenWithOptions() = (%q, %v), want (new-at, nil)", tokV8, errV8)
	}
	if gotForm.Get("client_id") != antigravity.UnifiedClientID || gotForm.Get("client_secret") != antigravity.UnifiedClientSecret || gotForm.Get("scope") != strings.Join(antigravity.Scopes, " ") {
		t.Fatalf("v8 refresh used (%q, %q, scope=%q), want unified with explicit scopes", gotForm.Get("client_id"), gotForm.Get("client_secret"), gotForm.Get("scope"))
	}

	// V8 unified refresh falls back to UnifiedBusinessScopes on scope refusal.
	var refusalScopes []string
	refusalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f, _ := url.ParseQuery(string(body))
		refusalScopes = append(refusalScopes, f.Get("scope"))
		w.Header().Set("Content-Type", "application/json")
		if len(refusalScopes) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"biz-at","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer refusalSrv.Close()
	antigravityOAuthTokenURL = refusalSrv.URL
	tokFallback, errFallback := h.refreshAntigravityOAuthAccessTokenWithOptions(context.Background(), auth, "", true)
	if errFallback != nil || tokFallback != "biz-at" || len(refusalScopes) != 2 {
		t.Fatalf("v8 scope-refusal fallback = (%q, %v, scopes=%v), want (biz-at, nil, 2 attempts)", tokFallback, errFallback, refusalScopes)
	}
	if refusalScopes[0] != strings.Join(antigravity.Scopes, " ") || refusalScopes[1] != strings.Join(antigravity.UnifiedBusinessScopes, " ") {
		t.Fatalf("v8 fallback scopes = %v", refusalScopes)
	}

	// Verify trusted Cloud Code APICall target gating.
	uGood, _ := url.Parse("https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels")
	uBadHost, _ := url.Parse("https://evil.example.com/v1internal:fetchAvailableModels")
	uAICode, _ := url.Parse("https://aicode.googleapis.com/v1alpha:fetchQuotaStatus")
	if !antigravityhttp.IsTrustedCloudCodeTarget(uGood, "") {
		t.Fatal("expected daily-cloudcode-pa /v1internal target to be trusted")
	}
	if antigravityhttp.IsTrustedCloudCodeTarget(uGood, "evil.example.com") {
		t.Fatal("untrusted Host override must be rejected")
	}
	if antigravityhttp.IsTrustedCloudCodeTarget(uBadHost, "") || antigravityhttp.IsTrustedCloudCodeTarget(uAICode, "") {
		t.Fatal("non-cloudcode or v1alpha targets must not receive automatic Account-Track")
	}
}

package management

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"

	"github.com/gin-gonic/gin"
	googleaiplan "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleaiplan"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type fakeGoogleAIPlanOAuthService struct {
	exchange func(context.Context, *http.Client, googleaiplan.ExchangeRequest) (*googleaiplan.RefreshResult, error)
	create   func(googleaiplan.RecordRequest) (*coreauth.Auth, error)
}

func (f *fakeGoogleAIPlanOAuthService) BuildAuthorizationURL(clientID, authorizeEndpoint, redirectURI, codeChallenge, state string) string {
	return googleaiplan.BuildAuthorizationURL(clientID, authorizeEndpoint, redirectURI, codeChallenge, state)
}

func (f *fakeGoogleAIPlanOAuthService) GeneratePKCECodes() (*googleaiplan.PKCECodes, error) {
	return googleaiplan.GeneratePKCECodes()
}

func (f *fakeGoogleAIPlanOAuthService) GenerateDPoPKey() (*googleaiplan.DPoPKey, error) {
	return googleaiplan.GenerateDPoPKey()
}

func (f *fakeGoogleAIPlanOAuthService) ExchangeCode(ctx context.Context, httpClient *http.Client, req googleaiplan.ExchangeRequest) (*googleaiplan.RefreshResult, error) {
	if f.exchange != nil {
		return f.exchange(ctx, httpClient, req)
	}
	return &googleaiplan.RefreshResult{
		TokenResponse: googleaiplan.TokenResponse{AccessToken: "at", RefreshToken: "rt", ExpiresIn: 3600},
		DPoPNonce:     "nonce",
	}, nil
}

func (f *fakeGoogleAIPlanOAuthService) CreateAuthRecord(req googleaiplan.RecordRequest) (*coreauth.Auth, error) {
	if f.create != nil {
		return f.create(req)
	}
	return &coreauth.Auth{
		ID: "google-ai-plan-test.json", FileName: "google-ai-plan-test.json", Provider: "google-ai-plan",
		Metadata: map[string]any{"type": "google-ai-plan", "access_token": "at", "auth_kind": "oauth"},
	}, nil
}

func TestRequestGoogleAIPlanTokenRequiresClientID(t *testing.T) {
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir(), Port: 8317}, nil)
	router := gin.New()
	router.GET("/google-ai-plan-auth-url", h.RequestGoogleAIPlanToken)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/google-ai-plan-auth-url", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("start without client-id: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "client-id") {
		t.Fatalf("error should name the missing setting: %s", w.Body.String())
	}
}

func TestGoogleAIPlanRemoteOAuthFlow(t *testing.T) {
	authDir := t.TempDir()
	cfg := &config.Config{AuthDir: authDir, Port: 8317}
	cfg.GoogleAIPlan.ClientID = "cid"
	cfg.GoogleAIPlan.ClientSecret = "secret"
	h := NewHandlerWithoutConfigFilePath(cfg, nil)
	exchanged := make(chan googleaiplan.ExchangeRequest, 1)
	service := &fakeGoogleAIPlanOAuthService{exchange: func(ctx context.Context, httpClient *http.Client, req googleaiplan.ExchangeRequest) (*googleaiplan.RefreshResult, error) {
		if ctx.Err() != nil {
			t.Error("login inherited completed HTTP request cancellation")
		}
		exchanged <- req
		return &googleaiplan.RefreshResult{
			TokenResponse: googleaiplan.TokenResponse{AccessToken: "at", RefreshToken: "rt", ExpiresIn: 3600},
			DPoPNonce:     "nonce",
		}, nil
	}}
	originalFactory := newGoogleAIPlanOAuthService
	newGoogleAIPlanOAuthService = func() googleAIPlanOAuthService { return service }
	t.Cleanup(func() { newGoogleAIPlanOAuthService = originalFactory })

	router := gin.New()
	router.GET("/google-ai-plan-auth-url", h.RequestGoogleAIPlanToken)
	router.POST("/oauth-callback", h.PostOAuthCallback)
	router.GET("/get-auth-status", h.GetAuthStatus)
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/google-ai-plan-auth-url?is_webui=true", nil).WithContext(requestCtx))
	cancelRequest()
	if w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	var start struct{ State, URL, Status string }
	if errDecode := json.Unmarshal(w.Body.Bytes(), &start); errDecode != nil {
		t.Fatal(errDecode)
	}
	t.Cleanup(func() { CancelOAuthSession(start.State) })
	u, errParse := url.Parse(start.URL)
	if errParse != nil {
		t.Fatal(errParse)
	}
	query := u.Query()
	if start.Status != "ok" || start.State == "" || query.Get("state") != start.State {
		t.Fatalf("invalid authorization response: %s", w.Body.String())
	}
	if query.Get("client_id") != "cid" || query.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorization URL params: %s", w.Body.String())
	}
	if got := query.Get("redirect_uri"); got != "http://127.0.0.1:8317/google-ai-plan/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}
	if query.Get("code_verifier") != "" {
		t.Fatal("PKCE verifier exposed")
	}
	if !strings.Contains(query.Get("scope"), "peruserquota") {
		t.Fatalf("scope missing plan quota scope: %q", query.Get("scope"))
	}

	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/get-auth-status?state="+start.State, nil))
	if !strings.Contains(w.Body.String(), `"status":"wait"`) {
		t.Fatalf("pending: %s", w.Body.String())
	}

	redirect := query.Get("redirect_uri") + "?code=remote-code&state=" + start.State
	body, errMarshal := json.Marshal(map[string]string{"provider": "google-ai-plan", "redirect_url": redirect})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/oauth-callback", strings.NewReader(string(body))))
	if w.Code != http.StatusOK {
		t.Fatalf("callback: %d %s", w.Code, w.Body.String())
	}
	select {
	case req := <-exchanged:
		if req.Code != "remote-code" {
			t.Errorf("code = %q", req.Code)
		}
		if req.RedirectURI != query.Get("redirect_uri") {
			t.Errorf("redirect_uri = %q", req.RedirectURI)
		}
		digest := sha256.Sum256([]byte(req.CodeVerifier))
		if base64.RawURLEncoding.EncodeToString(digest[:]) != query.Get("code_challenge") {
			t.Fatal("PKCE challenge does not match verifier")
		}
		if req.ClientID != "cid" || req.ClientSecret != "secret" {
			t.Errorf("client credentials not forwarded: %+v", req)
		}
		if req.DPoPKey == nil || req.DPoPKey.D == "" {
			t.Fatal("DPoP key not forwarded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("token exchange did not start")
	}

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		w = httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/get-auth-status?state="+start.State, nil))
		var status map[string]string
		if errDecode := json.Unmarshal(w.Body.Bytes(), &status); errDecode != nil {
			t.Fatal(errDecode)
		}
		if status["status"] == "ok" {
			break
		}
		if status["status"] == "error" {
			t.Fatalf("login failed: %v", status)
		}
		select {
		case <-deadline.C:
			t.Fatal("login did not complete")
		case <-ticker.C:
		}
	}
	data, errRead := os.ReadFile(filepath.Join(authDir, "google-ai-plan-test.json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	var record map[string]any
	if errDecode := json.Unmarshal(data, &record); errDecode != nil {
		t.Fatal(errDecode)
	}
	if record["access_token"] != "at" || record["type"] != "google-ai-plan" || record["auth_kind"] != "oauth" {
		t.Fatalf("unexpected credential: %v", record)
	}

	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/oauth-callback", strings.NewReader(string(body))))
	if w.Code != http.StatusConflict {
		t.Fatalf("replay: %d %s", w.Code, w.Body.String())
	}
}

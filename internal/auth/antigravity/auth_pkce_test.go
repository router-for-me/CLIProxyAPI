package antigravity

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
)

func TestAntigravityAuthURLAndExchangePKCES256(t *testing.T) {
	if AICodeScope != "https://www.googleapis.com/auth/aicode" {
		t.Fatalf("AICodeScope = %q, want %q", AICodeScope, "https://www.googleapis.com/auth/aicode")
	}
	if AICodeAPIEndpoint != "https://aicode.googleapis.com" {
		t.Fatalf("AICodeAPIEndpoint = %q, want %q", AICodeAPIEndpoint, "https://aicode.googleapis.com")
	}
	if AICodeAPIVersion != "v1alpha" {
		t.Fatalf("AICodeAPIVersion = %q, want %q", AICodeAPIVersion, "v1alpha")
	}
	if BusinessAICodeAPIEndpoint != "https://businessaicode.googleapis.com" {
		t.Fatalf("BusinessAICodeAPIEndpoint = %q, want %q", BusinessAICodeAPIEndpoint, "https://businessaicode.googleapis.com")
	}

	pkce, errPKCE := GeneratePKCECodes()
	if errPKCE != nil {
		t.Fatalf("GeneratePKCECodes() error: %v", errPKCE)
	}
	if pkce == nil {
		t.Fatal("GeneratePKCECodes() returned nil")
	}
	if len(pkce.CodeVerifier) < 43 || len(pkce.CodeVerifier) > 128 {
		t.Fatalf("CodeVerifier length = %d, want [43, 128]", len(pkce.CodeVerifier))
	}
	if strings.ContainsAny(pkce.CodeVerifier, "+/=") {
		t.Fatalf("CodeVerifier contains non-base64url characters: %q", pkce.CodeVerifier)
	}
	expectedDigest := sha256.Sum256([]byte(pkce.CodeVerifier))
	expectedChallenge := base64.RawURLEncoding.EncodeToString(expectedDigest[:])
	if pkce.CodeChallenge != expectedChallenge {
		t.Fatalf("CodeChallenge = %q, want %q", pkce.CodeChallenge, expectedChallenge)
	}

	pkce2, errPKCE2 := GeneratePKCECodes()
	if errPKCE2 != nil {
		t.Fatalf("second GeneratePKCECodes() error: %v", errPKCE2)
	}
	if pkce2.CodeVerifier == pkce.CodeVerifier {
		t.Fatal("expected distinct PKCE verifiers across calls")
	}

	const redirectURI = "http://localhost:51121/oauth-callback"
	const state = "state-pkce-123"

	authSvc := NewAntigravityAuth(nil, nil)
	rawAuthURL := authSvc.BuildAuthURLWithPKCE(state, redirectURI, pkce.CodeChallenge)
	parsedURL, errParse := url.Parse(rawAuthURL)
	if errParse != nil {
		t.Fatalf("url.Parse(BuildAuthURLWithPKCE) error: %v", errParse)
	}
	q := parsedURL.Query()
	if got := q.Get("code_challenge"); got != pkce.CodeChallenge {
		t.Fatalf("code_challenge = %q, want %q", got, pkce.CodeChallenge)
	}
	if got := q.Get("code_challenge_method"); got != "S256" {
		t.Fatalf("code_challenge_method = %q, want S256", got)
	}
	if got := q.Get("access_type"); got != "offline" {
		t.Fatalf("access_type = %q, want offline", got)
	}
	if got := q.Get("prompt"); got != "consent" {
		t.Fatalf("prompt = %q, want consent", got)
	}
	if got := q.Get("response_type"); got != "code" {
		t.Fatalf("response_type = %q, want code", got)
	}
	if got := q.Get("client_id"); got != ClientID {
		t.Fatalf("client_id = %q, want %q", got, ClientID)
	}
	if got := q.Get("redirect_uri"); got != redirectURI {
		t.Fatalf("redirect_uri = %q, want %q", got, redirectURI)
	}
	if got := q.Get("state"); got != state {
		t.Fatalf("state = %q, want %q", got, state)
	}

	scopeSet := make(map[string]struct{})
	for _, s := range strings.Fields(q.Get("scope")) {
		scopeSet[s] = struct{}{}
	}
	wantScopes := []string{
		"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
		AICodeScope,
		"https://www.googleapis.com/auth/cclog",
		"https://www.googleapis.com/auth/experimentsandconfigs",
	}
	if len(scopeSet) != len(wantScopes) {
		t.Fatalf("scope count = %d (%v), want %d", len(scopeSet), scopeSet, len(wantScopes))
	}
	for _, want := range wantScopes {
		if _, ok := scopeSet[want]; !ok {
			t.Fatalf("missing required scope %q in %q", want, q.Get("scope"))
		}
	}

	// Backward-compatible wrapper must omit PKCE parameters.
	legacyURL, errLegacy := url.Parse(authSvc.BuildAuthURL(state, ""))
	if errLegacy != nil {
		t.Fatalf("url.Parse(BuildAuthURL) error: %v", errLegacy)
	}
	if got := legacyURL.Query().Get("code_challenge"); got != "" {
		t.Fatalf("legacy BuildAuthURL code_challenge = %q, want empty", got)
	}
	if got := legacyURL.Query().Get("code_challenge_method"); got != "" {
		t.Fatalf("legacy BuildAuthURL code_challenge_method = %q, want empty", got)
	}
	if got := legacyURL.Query().Get("redirect_uri"); got != redirectURI {
		t.Fatalf("legacy BuildAuthURL default redirect_uri = %q, want %q", got, redirectURI)
	}

	var capturedForm url.Values
	var capturedURL string
	var capturedContentType string
	exchangeClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			capturedURL = req.URL.String()
			capturedContentType = req.Header.Get("Content-Type")
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			form, errForm := url.ParseQuery(string(body))
			if errForm != nil {
				return nil, errForm
			}
			capturedForm = form
			return jsonResponse(`{"access_token":"at-pkce","refresh_token":"rt-pkce","expires_in":3600,"token_type":"Bearer"}`), nil
		}),
	}
	exchangeSvc := NewAntigravityAuth(nil, exchangeClient)
	tok, errExchange := exchangeSvc.ExchangeCodeForTokensWithPKCE(context.Background(), "auth-code-xyz", redirectURI, pkce.CodeVerifier)
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokensWithPKCE() error: %v", errExchange)
	}
	if capturedURL != TokenEndpoint {
		t.Fatalf("token endpoint = %q, want %q", capturedURL, TokenEndpoint)
	}
	if capturedContentType != "application/x-www-form-urlencoded" {
		t.Fatalf("Content-Type = %q, want application/x-www-form-urlencoded", capturedContentType)
	}
	if got := capturedForm.Get("code"); got != "auth-code-xyz" {
		t.Fatalf("form code = %q, want auth-code-xyz", got)
	}
	if got := capturedForm.Get("client_id"); got != ClientID {
		t.Fatalf("form client_id = %q, want %q", got, ClientID)
	}
	if got := capturedForm.Get("client_secret"); got != ClientSecret {
		t.Fatalf("form client_secret = %q, want %q", got, ClientSecret)
	}
	if got := capturedForm.Get("redirect_uri"); got != redirectURI {
		t.Fatalf("form redirect_uri = %q, want %q", got, redirectURI)
	}
	if got := capturedForm.Get("grant_type"); got != "authorization_code" {
		t.Fatalf("form grant_type = %q, want authorization_code", got)
	}
	if got := capturedForm.Get("code_verifier"); got != pkce.CodeVerifier {
		t.Fatalf("form code_verifier = %q, want %q", got, pkce.CodeVerifier)
	}
	if tok.AccessToken != "at-pkce" || tok.RefreshToken != "rt-pkce" || tok.ExpiresIn != 3600 {
		t.Fatalf("unexpected TokenResponse: %+v", tok)
	}

	// Backward-compatible ExchangeCodeForTokens omits code_verifier.
	capturedForm = nil
	if _, errLegacyEx := exchangeSvc.ExchangeCodeForTokens(context.Background(), "auth-code-legacy", redirectURI); errLegacyEx != nil {
		t.Fatalf("ExchangeCodeForTokens() error: %v", errLegacyEx)
	}
	if _, hasVerifier := capturedForm["code_verifier"]; hasVerifier {
		t.Fatalf("legacy ExchangeCodeForTokens unexpectedly sent code_verifier: %v", capturedForm)
	}
}

package auth

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestOAuthProvidersMatchDefaultManager(t *testing.T) {
	manager := NewDefaultManager(nil)
	for key, provider := range oauthProviders {
		if provider.Name != "copilot" && manager.authenticators[provider.Name] == nil {
			t.Fatalf("%s missing in default manager", key)
		}
		if provider.BrowserSession != "" && (!IsBrowserSession(provider.BrowserSession) || OAuthSessionProvider(key) != provider.BrowserSession) {
			t.Fatalf("%s does not round trip through the session registry", key)
		}
	}
	for _, key := range []string{"meta", "muse", "copilot", "kimi", "kimi-ai", "plugin"} {
		if IsBrowserSession(OAuthSessionProvider(key)) {
			t.Fatalf("%s unexpectedly accepts authorization codes", key)
		}
		if _, err := BeginBrowserLogin(t.Context(), nil, key, "state", false); err == nil {
			t.Fatalf("browser login accepted %s", key)
		}
	}
	if _, err := BeginBrowserLogin(t.Context(), nil, "google-ultra", "state", true); !errors.Is(err, ErrLoginNotConfigured) {
		t.Fatalf("missing client settings: %v", err)
	}
	if _, err := BeginBrowserLogin(t.Context(), nil, "codex", " ", false); err == nil {
		t.Fatal("missing state accepted")
	}
}

type browserGrantTransport func(*http.Request) (*http.Response, error)

func (f browserGrantTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBrowserLoginGoogleUltraExchange(t *testing.T) {
	cfg := &config.Config{}
	cfg.GoogleUltra.ClientID = "test-client"
	cfg.GoogleUltra.ClientSecret = "test-secret"
	cfg.GoogleUltra.ClientVersion = "test/1"
	login, err := BeginBrowserLogin(t.Context(), cfg, "google-ultra", "state", true)
	if err != nil {
		t.Fatal(err)
	}
	verifier := grantString(login.SessionData, "code_verifier")
	nonce := grantString(login.SessionData, "nonce")
	encoded, errMarshal := json.Marshal(login)
	if errMarshal != nil || verifier == "" || nonce == "" || bytes.Contains(encoded, []byte(verifier)) || bytes.Contains(encoded, []byte(cfg.GoogleUltra.ClientSecret)) {
		t.Fatal("invalid or exposed private session data")
	}
	calls := 0
	client := &http.Client{Transport: browserGrantTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != googleultra.TokenURL || r.Header.Get("DPoP") == "" || r.FormValue("code_verifier") != verifier ||
			r.FormValue("redirect_uri") != login.SessionData["redirect_uri"] || r.FormValue("code") != "code" || r.FormValue("client_id") != cfg.GoogleUltra.ClientID {
			t.Fatal("invalid exchange request")
		}
		claims, errClaims := json.Marshal(map[string]any{
			"iss": "https://accounts.google.com", "sub": "fixture", "aud": cfg.GoogleUltra.ClientID, "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix(),
		})
		if errClaims != nil {
			t.Fatal(errClaims)
		}
		raw, errRaw := json.Marshal(map[string]any{
			"id_token":     base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims) + ".sig",
			"access_token": "fixture-access", "refresh_token": "fixture-refresh", "token_type": "Bearer", "expires_in": 3600, "scope": googleultra.DefaultScope,
		})
		if errRaw != nil {
			t.Fatal(errRaw)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}
	for _, key := range []string{"nonce", "redirect_uri", "code_verifier"} {
		value := login.SessionData[key]
		delete(login.SessionData, key)
		if _, errComplete := CompleteBrowserLogin(t.Context(), cfg, login.SessionProvider, "state", "code", login.SessionData, client); errComplete == nil || calls != 0 {
			t.Fatalf("missing %s didn't stop exchange", key)
		}
		login.SessionData[key] = value
	}
	record, errComplete := CompleteBrowserLogin(t.Context(), cfg, login.SessionProvider, "state", "code", login.SessionData, client)
	if errComplete != nil || record == nil || calls != 1 {
		t.Fatalf("exchange failed: %v", errComplete)
	}
	fields, errFields := LoginCredentialMetadata(record)
	if errFields != nil || fields["type"] != "google-ultra" || fields["account_id"] != "fixture" || fields["dpop"] == nil ||
		fields["access_token"] != "fixture-access" || fields["refresh_token"] != "fixture-refresh" {
		t.Fatal("missing credential or renewal data")
	}
	saved, errSave := json.Marshal(fields)
	if errSave != nil || bytes.Contains(saved, []byte(verifier)) || bytes.Contains(saved, []byte(cfg.GoogleUltra.ClientSecret)) {
		t.Fatal("login-only secrets persisted")
	}
}

func TestOAuthReauthorizationCodexBrowserLoginPreservesSIWC(t *testing.T) {
	current := &coreauth.Auth{ID: "team/account.json", Provider: "codex", Metadata: map[string]any{
		"account_id": "account", "email": "user@example.com", "plan_type": "free",
		"access_token": "old", "refresh_token": "expired", "use_siwc": true,
		"siwc": map[string]any{"access_token": "secondary", "refresh_token": "secondary-refresh"},
	}}
	client := &http.Client{Transport: browserGrantTransport(func(*http.Request) (*http.Response, error) {
		body, err := json.Marshal(map[string]any{
			"id_token": makeTestCodexJWT("plus", "account"), "expires_in": 3600,
			"access_token": "fresh", "refresh_token": "rotated",
		})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	for _, policy := range []OAuthReauthorizationPolicy{OAuthRequireSameAccount, OAuthFileCompatibility} {
		target, err := PrepareOAuthReauthorization(current, policy)
		if err != nil {
			t.Fatal(err)
		}
		session, errStart := BeginBrowserLogin(t.Context(), nil, target.Provider, "state", false)
		if errStart != nil {
			t.Fatal(errStart)
		}
		login, errLogin := CompleteBrowserLogin(t.Context(), nil, session.SessionProvider, "state", "code", session.SessionData, client)
		if errLogin != nil {
			t.Fatal(errLogin)
		}
		if errApply := target.Apply(login, nil); errApply != nil {
			t.Fatal(errApply)
		}
		coreauth.MergeExistingAuthMetadata(login, current.Metadata)
		fields, errFields := LoginCredentialMetadata(login)
		if errFields != nil || login.ID != current.ID || fields["plan_type"] != "plus" ||
			fields["access_token"] != "fresh" || fields["refresh_token"] != "rotated" {
			t.Fatal("primary login was not updated in place")
		}
		siwc, _ := fields["siwc"].(map[string]any)
		if fields["use_siwc"] != true || siwc["access_token"] != "secondary" || siwc["refresh_token"] != "secondary-refresh" {
			t.Fatal("primary login changed the SIWC binding")
		}
	}
}

func TestBrowserLoginXAIClient(t *testing.T) {
	const endpoint = "https://auth.x.ai/oauth2/token"
	data := map[string]any{"code_verifier": "fixture-verifier", "token_endpoint": endpoint}
	exchange := func(client *http.Client) error {
		_, err := CompleteBrowserLogin(t.Context(), nil, "xai", "state", "code", data, client)
		return err
	}

	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	defaults := 0
	http.DefaultTransport = browserGrantTransport(func(req *http.Request) (*http.Response, error) {
		defaults++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewBufferString(`{"access_token":"fixture"}`))}, nil
	})

	// A host transport can deny the exchange. Never retry through the default client.
	denied := errors.New("denied by host")
	calls := 0
	client := &http.Client{Transport: browserGrantTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodPost || req.URL.String() != endpoint ||
			req.PostFormValue("grant_type") != "authorization_code" || req.PostFormValue("code_verifier") != "fixture-verifier" {
			t.Fatal("unexpected xAI token request")
		}
		return nil, denied
	})}
	if err := exchange(client); !errors.Is(err, denied) || calls != 1 || defaults != 0 {
		t.Errorf("host exchange: calls=%d default=%d err=%v", calls, defaults, err)
	}
	if err := exchange(nil); err != nil || defaults != 1 {
		t.Errorf("default exchange: calls=%d err=%v", defaults, err)
	}
}

package googleultra

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"errors"
	"math/big"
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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	testGoogleUltraClientID      = "test-google-ultra-client-id.apps.googleusercontent.com"
	testGoogleUltraClientSecret  = "test-google-ultra-client-secret"
	testGoogleUltraClientVersion = "test-client/1.0.0"
)

func testGoogleUltraConfig() *config.Config {
	return &config.Config{
		GoogleUltra: config.GoogleUltraConfig{
			ClientID:      testGoogleUltraClientID,
			ClientSecret:  testGoogleUltraClientSecret,
			ClientVersion: testGoogleUltraClientVersion,
		},
	}
}

type decodedDPoP struct {
	header    map[string]any
	claims    map[string]any
	signed    []byte
	signature []byte
}

func decodeDPoPForTest(t *testing.T, proof string) decodedDPoP {
	t.Helper()
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT parts, got %d", len(parts))
	}
	headerBytes, errH := base64.RawURLEncoding.DecodeString(parts[0])
	if errH != nil {
		t.Fatalf("decode header: %v", errH)
	}
	claimsBytes, errC := base64.RawURLEncoding.DecodeString(parts[1])
	if errC != nil {
		t.Fatalf("decode claims: %v", errC)
	}
	sigBytes, errS := base64.RawURLEncoding.DecodeString(parts[2])
	if errS != nil {
		t.Fatalf("decode signature: %v", errS)
	}
	var header, claims map[string]any
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	return decodedDPoP{
		header:    header,
		claims:    claims,
		signed:    []byte(parts[0] + "." + parts[1]),
		signature: sigBytes,
	}
}

func verifyDPoPSignature(t *testing.T, decoded decodedDPoP) {
	t.Helper()
	if len(decoded.signature) != 64 {
		t.Fatalf("signature length = %d, want 64 (raw R||S)", len(decoded.signature))
	}
	jwkMap, ok := decoded.header["jwk"].(map[string]any)
	if !ok {
		t.Fatalf("header missing jwk: %#v", decoded.header)
	}
	if _, hasD := jwkMap["d"]; hasD {
		t.Fatal("DPoP header jwk must never expose private key d")
	}
	if len(jwkMap) != 4 {
		t.Fatalf("DPoP header jwk must contain only kty/crv/x/y, got %#v", jwkMap)
	}
	xRaw, _ := base64.RawURLEncoding.DecodeString(jwkMap["x"].(string))
	yRaw, _ := base64.RawURLEncoding.DecodeString(jwkMap["y"].(string))
	pub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xRaw),
		Y:     new(big.Int).SetBytes(yRaw),
	}
	digest := sha256.Sum256(decoded.signed)
	r := new(big.Int).SetBytes(decoded.signature[:32])
	s := new(big.Int).SetBytes(decoded.signature[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("ECDSA P-256 verification failed for DPoP proof")
	}
}

func makeTestIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal id_token claims: %v", err)
	}
	return header + "." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

func TestResolveClientSettings(t *testing.T) {
	if IsConfigured(nil) {
		t.Fatal("nil config must not be configured")
	}
	_, errEmpty := ResolveClientSettings(&config.Config{})
	if !errors.Is(errEmpty, ErrNotConfigured) {
		t.Fatalf("empty config err = %v, want ErrNotConfigured", errEmpty)
	}
	for _, key := range []string{ConfigKeyClientID, ConfigKeyClientSecret, ConfigKeyClientVersion} {
		if !strings.Contains(errEmpty.Error(), key) {
			t.Fatalf("missing config key %q in error: %v", key, errEmpty)
		}
	}

	partial := &config.Config{
		GoogleUltra: config.GoogleUltraConfig{
			ClientID:     testGoogleUltraClientID,
			ClientSecret: testGoogleUltraClientSecret,
		},
	}
	_, errPartial := ResolveClientSettings(partial)
	if !errors.Is(errPartial, ErrNotConfigured) || !strings.Contains(errPartial.Error(), ConfigKeyClientVersion) {
		t.Fatalf("partial config err = %v, want missing %s", errPartial, ConfigKeyClientVersion)
	}

	invalidHeaderCfg := testGoogleUltraConfig()
	invalidHeaderCfg.GoogleUltra.ClientVersion = "bad\r\nversion"
	if _, errInvalid := ResolveClientSettings(invalidHeaderCfg); !errors.Is(errInvalid, ErrNotConfigured) || !strings.Contains(errInvalid.Error(), ConfigKeyClientVersion) {
		t.Fatalf("invalid header ClientVersion err = %v, want ErrNotConfigured mentioning %s", errInvalid, ConfigKeyClientVersion)
	}

	settings, errOK := ResolveClientSettings(testGoogleUltraConfig())
	if errOK != nil {
		t.Fatalf("configured settings failed: %v", errOK)
	}
	if settings.ClientID != testGoogleUltraClientID || settings.ClientSecret != testGoogleUltraClientSecret || settings.ClientVersion != testGoogleUltraClientVersion {
		t.Fatalf("unexpected settings: %+v", settings)
	}
}

func TestBuildAuthURL(t *testing.T) {
	auth := NewGoogleUltraAuth(testGoogleUltraConfig(), nil)
	u1, err := url.Parse(auth.BuildAuthURL("st-1", "nc-1", "http://127.0.0.1:8787/oauth2callback", "ch-1", false))
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	q1 := u1.Query()
	if q1.Get("client_id") != testGoogleUltraClientID {
		t.Fatalf("client_id = %q, want %q", q1.Get("client_id"), testGoogleUltraClientID)
	}
	if !HasPlanScope(q1.Get("scope")) {
		t.Fatalf("scope %q missing plan scope", q1.Get("scope"))
	}
	if q1.Get("prompt") != "" {
		t.Fatalf("default prompt = %q, want empty", q1.Get("prompt"))
	}
	if q1.Get("code_challenge_method") != "S256" || q1.Get("nonce") != "nc-1" || q1.Get("state") != "st-1" {
		t.Fatalf("unexpected oauth query params: %v", q1)
	}

	u2, err := url.Parse(auth.BuildAuthURL("st-1", "nc-1", "http://127.0.0.1:8787/oauth2callback", "ch-1", true))
	if err != nil {
		t.Fatalf("parse reconsent url: %v", err)
	}
	if u2.Query().Get("prompt") != "consent" {
		t.Fatalf("reconsent prompt = %q, want consent", u2.Query().Get("prompt"))
	}
}

func TestExchangeCode_DPoPAndIDToken(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var gotDPoP string
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDPoP = r.Header.Get("DPoP")
		_ = r.ParseForm()
		gotForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("DPoP-Nonce", "exchange-nonce-ignored")
		idTok := makeTestIDToken(t, map[string]any{
			"sub":   "google-sub-123",
			"email": "ultra@example.com",
			"iss":   "https://accounts.google.com",
			"aud":   testGoogleUltraClientID,
			"nonce": "nonce-abc",
			"exp":   now.Add(time.Hour).Unix(),
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":             "access-1",
			"refresh_token":            "refresh-1",
			"expires_in":               3600,
			"refresh_token_expires_in": 604800,
			"scope":                    DefaultScope,
			"id_token":                 idTok,
			"token_type":               "Bearer",
		})
	}))
	defer srv.Close()

	authSvc := NewGoogleUltraAuth(testGoogleUltraConfig(), srv.Client())
	authSvc.tokenURL = srv.URL
	authSvc.nowFunc = func() time.Time { return now }

	tok, jwk, id, err := authSvc.ExchangeCode(context.Background(), "auth-code-1", "verifier-1", "http://127.0.0.1:8787/oauth2callback", "nonce-abc")
	if err != nil {
		t.Fatalf("ExchangeCode failed: %v", err)
	}
	if gotForm.Get("grant_type") != "authorization_code" || gotForm.Get("code_verifier") != "verifier-1" || gotForm.Get("client_id") != testGoogleUltraClientID || gotForm.Get("client_secret") != testGoogleUltraClientSecret {
		t.Fatalf("unexpected form: %v", gotForm)
	}
	decoded := decodeDPoPForTest(t, gotDPoP)
	verifyDPoPSignature(t, decoded)
	if decoded.claims["jti"] != CodeDPoPJTI("auth-code-1") {
		t.Fatalf("exchange jti = %v, want sha256(code)", decoded.claims["jti"])
	}
	if _, hasNonce := decoded.claims["nonce"]; hasNonce {
		t.Fatal("exchange proof must not include nonce")
	}
	if tok.DPoPNonce != "" {
		t.Fatalf("exchange token response must not persist exchange nonce, got %q", tok.DPoPNonce)
	}
	if id.Sub != "google-sub-123" || id.Email != "ultra@example.com" {
		t.Fatalf("unexpected identity: %+v", id)
	}
	if jwk == nil || jwk.D == "" {
		t.Fatal("expected generated private DPoP JWK")
	}
}

func TestExchangeCode_RejectsMissingScopeOrRefreshToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("code") == "no-scope" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "a",
				"refresh_token": "r",
				"expires_in":    3600,
				"scope":         "openid email",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "a",
			"expires_in":   3600,
			"scope":        DefaultScope,
		})
	}))
	defer srv.Close()

	disabledSvc := NewGoogleUltraAuth(&config.Config{}, srv.Client())
	disabledSvc.tokenURL = srv.URL
	if _, _, _, err := disabledSvc.ExchangeCode(context.Background(), "code", "v", "http://127.0.0.1:8787/oauth2callback", "n"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("disabled ExchangeCode err = %v, want ErrNotConfigured", err)
	}

	authSvc := NewGoogleUltraAuth(testGoogleUltraConfig(), srv.Client())
	authSvc.tokenURL = srv.URL

	if _, _, _, err := authSvc.ExchangeCode(context.Background(), "no-scope", "v", "http://127.0.0.1:8787/oauth2callback", "n"); !errors.Is(err, ErrScopeMissing) {
		t.Fatalf("err = %v, want ErrScopeMissing", err)
	}
	if _, _, _, err := authSvc.ExchangeCode(context.Background(), "no-refresh", "v", "http://127.0.0.1:8787/oauth2callback", "n"); !errors.Is(err, ErrMissingRefreshToken) {
		t.Fatalf("err = %v, want ErrMissingRefreshToken", err)
	}
	if _, _, _, err := authSvc.ExchangeCode(context.Background(), "code", "v", "http://127.0.0.1:8787/oauth2callback", ""); err == nil {
		t.Fatal("expected ExchangeCode to reject empty expectedNonce")
	}
	if errStr := (&OAuthError{HTTPStatus: 400, Code: "invalid_grant", Description: "secret-echo"}).Error(); strings.Contains(errStr, "secret-echo") {
		t.Fatalf("OAuthError.Error() leaked description: %q", errStr)
	}
}

func TestRefreshTokens_DPoPNonceRetryAndRotation(t *testing.T) {
	_, jwk, errKey := GenerateDPoPKey()
	if errKey != nil {
		t.Fatalf("GenerateDPoPKey: %v", errKey)
	}

	var proofs []decodedDPoP
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		decoded := decodeDPoPForTest(t, r.Header.Get("DPoP"))
		verifyDPoPSignature(t, decoded)
		proofs = append(proofs, decoded)
		w.Header().Set("Content-Type", "application/json")
		if callCount == 1 {
			w.Header().Set("DPoP-Nonce", "nonce-1")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "use_dpop_nonce"})
			return
		}
		w.Header().Set("DPoP-Nonce", "nonce-2")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":             "new-access",
			"expires_in":               3599,
			"refresh_token_expires_in": 600000,
		})
	}))
	defer srv.Close()

	disabledSvc := NewGoogleUltraAuth(&config.Config{}, srv.Client())
	disabledSvc.tokenURL = srv.URL
	if _, err := disabledSvc.RefreshTokens(context.Background(), "refresh-token-1", &DPoPConfig{JWK: jwk}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("disabled RefreshTokens err = %v, want ErrNotConfigured", err)
	}

	authSvc := NewGoogleUltraAuth(testGoogleUltraConfig(), srv.Client())
	authSvc.tokenURL = srv.URL

	tok, err := authSvc.RefreshTokens(context.Background(), "refresh-token-1", &DPoPConfig{JWK: jwk})
	if err != nil {
		t.Fatalf("RefreshTokens failed: %v", err)
	}
	if len(proofs) != 2 {
		t.Fatalf("attempts = %d, want 2", len(proofs))
	}
	if _, has := proofs[0].claims["nonce"]; has {
		t.Fatal("first refresh attempt should have no nonce")
	}
	if proofs[1].claims["nonce"] != "nonce-1" {
		t.Fatalf("second attempt nonce = %v, want nonce-1", proofs[1].claims["nonce"])
	}
	if proofs[0].claims["jti"] == proofs[1].claims["jti"] {
		t.Fatal("retry must generate a fresh jti")
	}
	if tok.AccessToken != "new-access" || tok.DPoPNonce != "nonce-2" {
		t.Fatalf("unexpected refreshed token: %+v", tok)
	}
}

func TestRefreshTokens_ClockSkewRetryAndStopsAfterOneRetry(t *testing.T) {
	_, jwk, errKey := GenerateDPoPKey()
	if errKey != nil {
		t.Fatalf("GenerateDPoPKey: %v", errKey)
	}
	localNow := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	serverNow := localNow.Add(10 * time.Minute)

	var iats []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoded := decodeDPoPForTest(t, r.Header.Get("DPoP"))
		verifyDPoPSignature(t, decoded)
		iats = append(iats, int64(decoded.claims["iat"].(float64)))
		w.Header().Set("Content-Type", "application/json")
		if len(iats) == 1 {
			w.Header().Set("Date", serverNow.Format(http.TimeFormat))
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "skew-recovered",
			"expires_in":   3600,
		})
	}))
	defer srv.Close()

	authSvc := NewGoogleUltraAuth(testGoogleUltraConfig(), srv.Client())
	authSvc.tokenURL = srv.URL
	authSvc.nowFunc = func() time.Time { return localNow }

	tok, err := authSvc.RefreshTokens(context.Background(), "refresh-token-1", &DPoPConfig{JWK: jwk})
	if err != nil {
		t.Fatalf("RefreshTokens skew retry failed: %v", err)
	}
	if tok.AccessToken != "skew-recovered" || len(iats) != 2 || iats[1] != serverNow.Unix() {
		t.Fatalf("unexpected skew retry result: tok=%+v iats=%v want=%d", tok, iats, serverNow.Unix())
	}

	// Verify missing DPoP key fails immediately without network calls.
	_, errMissing := authSvc.RefreshTokens(context.Background(), "refresh-token-1", nil)
	var oauthErr *OAuthError
	if !errors.As(errMissing, &oauthErr) || oauthErr.Code != "invalid_grant" {
		t.Fatalf("missing dpop err = %v, want OAuthError(invalid_grant)", errMissing)
	}
}

func TestRevokeAndTokenStorageRoundTrip(t *testing.T) {
	var gotDPoP string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDPoP = r.Header.Get("DPoP")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
	}))
	defer srv.Close()

	authSvc := NewGoogleUltraAuth(nil, srv.Client())
	authSvc.revokeURL = srv.URL
	if err := authSvc.RevokeToken(context.Background(), "refresh-1"); err != nil {
		t.Fatalf("RevokeToken(invalid_token) failed: %v", err)
	}
	if gotDPoP != "" {
		t.Fatalf("RevokeToken must not send DPoP header, got %q", gotDPoP)
	}

	_, jwk, errKey := GenerateDPoPKey()
	if errKey != nil {
		t.Fatalf("GenerateDPoPKey: %v", errKey)
	}
	tmp := t.TempDir()
	path := filepath.Join(tmp, CredentialFileName("user@example.com", "sub-1"))
	ts := &GoogleUltraTokenStorage{
		AccessToken:      "acc",
		RefreshToken:     "ref",
		ExpiresIn:        3600,
		Email:            "user@example.com",
		AccountID:        "sub-1",
		SubscriptionType: SubscriptionType,
		Scope:            DefaultScope,
		DPoP:             &DPoPConfig{JWK: jwk, Nonce: "n-1"},
	}
	if err := ts.SaveTokenToFile(path); err != nil {
		t.Fatalf("SaveTokenToFile: %v", err)
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("ReadFile: %v", errRead)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	loaded := ExtractDPoPConfig(meta)
	if loaded == nil || loaded.Nonce != "n-1" || loaded.JWK == nil || loaded.JWK.D != jwk.D {
		t.Fatalf("ExtractDPoPConfig mismatch: %+v", loaded)
	}
	if info, errStat := os.Stat(path); errStat != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credential file perm = %v (err=%v), want 0600", info.Mode().Perm(), errStat)
	}
}

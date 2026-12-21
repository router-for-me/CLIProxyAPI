package googleultra

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

// ErrScopeMissing indicates Google sign-in completed without the required per-user quota scope.
var ErrScopeMissing = errors.New("google-ultra: sign-in finished without the required Gemini permission (generative-language.peruserquota)")

// ErrMissingRefreshToken indicates Google returned no refresh token during code exchange.
var ErrMissingRefreshToken = errors.New("google-ultra: Google returned no refresh token for this sign-in")

// TokenResponse represents the parsed response from Google OAuth token endpoint.
type TokenResponse struct {
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	Scope                 string `json:"scope"`
	IDToken               string `json:"id_token"`
	TokenType             string `json:"token_type"`
	DPoPNonce             string `json:"-"`
}

// Identity holds the verified Google account claims from the OIDC ID token.
type Identity struct {
	Sub   string
	Email string
}

// OAuthError captures a structured error from Google OAuth token endpoint.
type OAuthError struct {
	HTTPStatus  int
	Code        string
	Description string
	Message     string
}

// Error implements the error interface.
func (e *OAuthError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) != "" {
		return e.Message
	}
	if e.Code != "" {
		return fmt.Sprintf("google-ultra oauth error (%d): %s", e.HTTPStatus, e.Code)
	}
	return fmt.Sprintf("google-ultra oauth error: HTTP %d", e.HTTPStatus)
}

// StatusCode returns the HTTP status code associated with this error.
func (e *OAuthError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.HTTPStatus
}

// ErrorCode returns the OAuth error code.
func (e *OAuthError) ErrorCode() string {
	if e == nil {
		return ""
	}
	return e.Code
}

// GoogleUltraAuth implements Google AI Ultra OAuth authorization, token exchange, DPoP refresh, and revocation.
type GoogleUltraAuth struct {
	httpClient    *http.Client
	authURL       string
	tokenURL      string
	revokeURL     string
	clientID      string
	clientSecret  string
	clientVersion string
	nowFunc       func() time.Time
}

// SetTokenURL overrides the OAuth token endpoint URL (primarily for tests).
func (g *GoogleUltraAuth) SetTokenURL(rawURL string) {
	if g == nil {
		return
	}
	if trimmed := strings.TrimSpace(rawURL); trimmed != "" {
		g.tokenURL = trimmed
	}
}

// NewGoogleUltraAuth creates a new Google AI Ultra OAuth service.
func NewGoogleUltraAuth(cfg *config.Config, httpClient *http.Client) *GoogleUltraAuth {
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: TokenTimeout}
		if cfg != nil {
			client = util.SetProxy(&cfg.SDKConfig, client)
		}
	}
	svc := &GoogleUltraAuth{
		httpClient: client,
		authURL:    AuthURL,
		tokenURL:   TokenURL,
		revokeURL:  RevokeURL,
		nowFunc:    time.Now,
	}
	if cfg != nil {
		svc.clientID = strings.TrimSpace(cfg.GoogleUltra.ClientID)
		svc.clientSecret = strings.TrimSpace(cfg.GoogleUltra.ClientSecret)
		svc.clientVersion = strings.TrimSpace(cfg.GoogleUltra.ClientVersion)
	}
	return svc
}

// ValidateConfig checks whether all required google-ultra OAuth client settings are configured.
func (a *GoogleUltraAuth) ValidateConfig() (ClientSettings, error) {
	if a == nil {
		return validateClientSettings(ClientSettings{})
	}
	return validateClientSettings(ClientSettings{
		ClientID:      a.clientID,
		ClientSecret:  a.clientSecret,
		ClientVersion: a.clientVersion,
	})
}

func (a *GoogleUltraAuth) now() time.Time {
	if a != nil && a.nowFunc != nil {
		return a.nowFunc()
	}
	return time.Now()
}

// BuildAuthURL constructs the Google OAuth 2.0 authorization URL with PKCE S256 and OIDC nonce.
// Prompt is omitted by default per Google guidance unless reconsent is explicitly requested.
func (a *GoogleUltraAuth) BuildAuthURL(state, nonce, redirectURI, codeChallenge string, reconsent bool) string {
	clientID := ""
	if a != nil {
		clientID = strings.TrimSpace(a.clientID)
	}
	params := url.Values{}
	params.Set("client_id", clientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", DefaultScope)
	params.Set("code_challenge", codeChallenge)
	params.Set("code_challenge_method", "S256")
	params.Set("state", state)
	params.Set("nonce", nonce)
	if reconsent {
		params.Set("prompt", "consent")
	}
	base := AuthURL
	if a != nil && strings.TrimSpace(a.authURL) != "" {
		base = a.authURL
	}
	return base + "?" + params.Encode()
}

// HasPlanScope reports whether the granted OAuth scope list includes the Google AI Ultra plan scope.
func HasPlanScope(scope string) bool {
	for _, field := range strings.Fields(scope) {
		if field == PlanScope {
			return true
		}
	}
	return false
}

// ExchangeCode exchanges an authorization code for tokens bound to a fresh ECDSA P-256 DPoP key.
// The exchange DPoP nonce is intentionally not persisted because sign-in and refresh use separate server nonces.
func (a *GoogleUltraAuth) ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI, expectedNonce string) (*TokenResponse, *DPoPJWK, *Identity, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	settings, errCfg := a.ValidateConfig()
	if errCfg != nil {
		return nil, nil, nil, errCfg
	}
	code = strings.TrimSpace(code)
	codeVerifier = strings.TrimSpace(codeVerifier)
	redirectURI = strings.TrimSpace(redirectURI)
	expectedNonce = strings.TrimSpace(expectedNonce)
	if code == "" || codeVerifier == "" || redirectURI == "" || expectedNonce == "" {
		return nil, nil, nil, fmt.Errorf("google-ultra: authorization code, PKCE verifier, redirect URI, and nonce are required")
	}

	priv, jwk, errKey := GenerateDPoPKey()
	if errKey != nil {
		return nil, nil, nil, errKey
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("code_verifier", codeVerifier)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", settings.ClientID)
	form.Set("client_secret", settings.ClientSecret)

	tokenResp, errToken := a.requestToken(ctx, form, priv, "")
	if errToken != nil {
		return nil, nil, nil, errToken
	}

	if !HasPlanScope(tokenResp.Scope) {
		return nil, nil, nil, ErrScopeMissing
	}
	if strings.TrimSpace(tokenResp.RefreshToken) == "" {
		return nil, nil, nil, ErrMissingRefreshToken
	}

	identity, errIdentity := VerifyIDToken(tokenResp.IDToken, settings.ClientID, expectedNonce, a.now())
	if errIdentity != nil {
		return nil, nil, nil, errIdentity
	}

	// Sign-in and refresh use separate server nonces; clear exchange nonce.
	tokenResp.DPoPNonce = ""
	return tokenResp, jwk, identity, nil
}

// RefreshTokens refreshes an access token using the device-bound DPoP key.
// Retries at most once on HTTP 400 when Google asks for a new DPoP-Nonce (use_dpop_nonce)
// or indicates clock skew (invalid_dpop_proof with a parseable Date header).
func (a *GoogleUltraAuth) RefreshTokens(ctx context.Context, refreshToken string, dpopCfg *DPoPConfig) (*TokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	settings, errCfg := a.ValidateConfig()
	if errCfg != nil {
		return nil, errCfg
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, &OAuthError{
			HTTPStatus: http.StatusUnauthorized,
			Code:       "invalid_grant",
			Message:    "google-ultra: missing refresh token (invalid_grant)",
		}
	}
	if dpopCfg == nil || dpopCfg.JWK == nil {
		return nil, &OAuthError{
			HTTPStatus: http.StatusUnauthorized,
			Code:       "invalid_grant",
			Message:    "google-ultra: credential is not bound to a DPoP device key; sign in again (invalid_grant)",
		}
	}

	priv, errParse := ParseDPoPJWK(dpopCfg.JWK)
	if errParse != nil {
		return nil, &OAuthError{
			HTTPStatus: http.StatusUnauthorized,
			Code:       "invalid_grant",
			Message:    fmt.Sprintf("google-ultra: invalid DPoP device key; sign in again (invalid_grant): %v", errParse),
		}
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", settings.ClientID)
	form.Set("client_secret", settings.ClientSecret)

	tokenResp, errToken := a.requestToken(ctx, form, priv, strings.TrimSpace(dpopCfg.Nonce))
	if errToken != nil {
		return nil, errToken
	}

	if strings.TrimSpace(tokenResp.Scope) != "" && !HasPlanScope(tokenResp.Scope) {
		return nil, &OAuthError{
			HTTPStatus: http.StatusUnauthorized,
			Code:       "invalid_scope",
			Message:    "google-ultra: refreshed token no longer grants the Gemini per-user quota permission; sign in again (invalid_grant)",
		}
	}

	return tokenResp, nil
}

// RevokeToken revokes a Google AI Ultra refresh token without a DPoP header.
func (a *GoogleUltraAuth) RevokeToken(ctx context.Context, refreshToken string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil
	}
	endpoint := RevokeURL
	if a != nil && strings.TrimSpace(a.revokeURL) != "" {
		endpoint = a.revokeURL
	}
	form := url.Values{}
	form.Set("token", refreshToken)

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if errReq != nil {
		return fmt.Errorf("google-ultra: failed to build revoke request: %w", errReq)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, errDo := a.httpClient.Do(req)
	if errDo != nil {
		return fmt.Errorf("google-ultra: revoke request failed")
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("google-ultra: close revoke response body error: %v", errClose)
		}
	}()

	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusBadRequest {
		body, _ := readBoundedBody(resp.Body, MaxTokenResponseBytes)
		var errPayload struct {
			Error string `json:"error"`
		}
		if errUnmarshal := json.Unmarshal(body, &errPayload); errUnmarshal == nil && strings.TrimSpace(errPayload.Error) == "invalid_token" {
			return nil
		}
	}
	return fmt.Errorf("google-ultra: could not revoke access (HTTP %d)", resp.StatusCode)
}

type tokenHTTPResult struct {
	statusCode int
	headers    http.Header
	body       []byte
	errCode    string
	errDesc    string
}

func (a *GoogleUltraAuth) postToken(ctx context.Context, form url.Values, priv *ecdsa.PrivateKey, nonce string, skew time.Duration) (*tokenHTTPResult, error) {
	refreshing := form.Get("grant_type") == "refresh_token"
	var jti string
	var proofNonce string
	if refreshing {
		var errJTI error
		jti, errJTI = RandomDPoPJTI()
		if errJTI != nil {
			return nil, errJTI
		}
		proofNonce = nonce
	} else {
		jti = CodeDPoPJTI(form.Get("code"))
	}

	endpoint := TokenURL
	if a != nil && strings.TrimSpace(a.tokenURL) != "" {
		endpoint = a.tokenURL
	}

	proof, errProof := BuildDPoPProof(priv, http.MethodPost, endpoint, jti, proofNonce, a.now().Add(skew))
	if errProof != nil {
		return nil, errProof
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if errReq != nil {
		return nil, fmt.Errorf("google-ultra: failed to build token request: %w", errReq)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("DPoP", proof)

	resp, errDo := a.httpClient.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("google-ultra: token request failed: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("google-ultra: close token response body error: %v", errClose)
		}
	}()

	body, errRead := readBoundedBody(resp.Body, MaxTokenResponseBytes)
	if errRead != nil {
		return nil, fmt.Errorf("google-ultra: failed to read token response: %w", errRead)
	}

	res := &tokenHTTPResult{
		statusCode: resp.StatusCode,
		headers:    resp.Header.Clone(),
		body:       body,
	}
	var errFields struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if errUnmarshal := json.Unmarshal(body, &errFields); errUnmarshal == nil {
		res.errCode = strings.TrimSpace(errFields.Error)
		res.errDesc = strings.TrimSpace(errFields.ErrorDescription)
	}
	return res, nil
}

func (a *GoogleUltraAuth) requestToken(ctx context.Context, form url.Values, priv *ecdsa.PrivateKey, initialNonce string) (*TokenResponse, error) {
	refreshing := form.Get("grant_type") == "refresh_token"
	nonce := strings.TrimSpace(initialNonce)

	res, errPost := a.postToken(ctx, form, priv, nonce, 0)
	if errPost != nil {
		return nil, errPost
	}

	if refreshing && res.statusCode == http.StatusBadRequest {
		retryNonce := strings.TrimSpace(res.headers.Get("DPoP-Nonce"))
		if res.errCode == "use_dpop_nonce" && retryNonce != "" {
			nonce = retryNonce
			res, errPost = a.postToken(ctx, form, priv, nonce, 0)
			if errPost != nil {
				return nil, errPost
			}
		} else if res.errCode == "invalid_dpop_proof" {
			if serverTime, errDate := http.ParseTime(strings.TrimSpace(res.headers.Get("Date"))); errDate == nil {
				skew := serverTime.Sub(a.now())
				res, errPost = a.postToken(ctx, form, priv, nonce, skew)
				if errPost != nil {
					return nil, errPost
				}
			}
		}
	}

	if res.statusCode < 200 || res.statusCode >= 300 || res.errCode != "" {
		return nil, &OAuthError{
			HTTPStatus:  res.statusCode,
			Code:        res.errCode,
			Description: res.errDesc,
		}
	}

	var tokenResp TokenResponse
	if errDecode := json.Unmarshal(res.body, &tokenResp); errDecode != nil {
		return nil, &OAuthError{
			HTTPStatus: res.statusCode,
			Code:       "invalid_response",
			Message:    fmt.Sprintf("google-ultra: failed to decode token response: %v", errDecode),
		}
	}

	tokenResp.AccessToken = strings.TrimSpace(tokenResp.AccessToken)
	tokenResp.RefreshToken = strings.TrimSpace(tokenResp.RefreshToken)
	tokenResp.Scope = strings.TrimSpace(tokenResp.Scope)
	tokenResp.IDToken = strings.TrimSpace(tokenResp.IDToken)
	tokenResp.TokenType = strings.TrimSpace(tokenResp.TokenType)
	if tokenResp.AccessToken == "" || tokenResp.ExpiresIn <= 0 {
		return nil, &OAuthError{
			HTTPStatus: res.statusCode,
			Code:       "invalid_response",
			Message:    "google-ultra: token response had no usable access_token or expires_in",
		}
	}

	if nextNonce := strings.TrimSpace(res.headers.Get("DPoP-Nonce")); nextNonce != "" {
		tokenResp.DPoPNonce = nextNonce
	} else {
		tokenResp.DPoPNonce = nonce
	}
	return &tokenResp, nil
}

// VerifyIDToken validates the OIDC ID token claims returned directly from Google token endpoint over TLS.
func VerifyIDToken(idToken, expectedClientID, expectedNonce string, now time.Time) (*Identity, error) {
	parts := strings.Split(strings.TrimSpace(idToken), ".")
	if len(parts) < 2 {
		return nil, fmt.Errorf("google-ultra: Google returned an invalid ID token")
	}
	payloadBytes, errDecode := base64.RawURLEncoding.DecodeString(parts[1])
	if errDecode != nil {
		return nil, fmt.Errorf("google-ultra: failed to decode ID token payload")
	}
	var claims struct {
		Sub   string `json:"sub"`
		Email string `json:"email"`
		Iss   string `json:"iss"`
		Aud   string `json:"aud"`
		Nonce string `json:"nonce"`
		Exp   *int64 `json:"exp"`
	}
	if errUnmarshal := json.Unmarshal(payloadBytes, &claims); errUnmarshal != nil {
		return nil, fmt.Errorf("google-ultra: failed to parse ID token claims")
	}
	sub := strings.TrimSpace(claims.Sub)
	if sub == "" {
		return nil, fmt.Errorf("google-ultra: Google returned an ID token without subject")
	}
	if claims.Iss != "https://accounts.google.com" && claims.Iss != "accounts.google.com" {
		return nil, fmt.Errorf("google-ultra: Google returned an ID token with unexpected issuer")
	}
	expectedClientID = strings.TrimSpace(expectedClientID)
	if expectedClientID == "" || claims.Aud != expectedClientID {
		return nil, fmt.Errorf("google-ultra: Google returned an ID token with unexpected audience")
	}
	expectedNonce = strings.TrimSpace(expectedNonce)
	if expectedNonce == "" || claims.Nonce != expectedNonce {
		return nil, fmt.Errorf("google-ultra: Google returned an ID token with mismatched nonce")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if claims.Exp == nil || *claims.Exp < now.Add(-60*time.Second).Unix() {
		return nil, fmt.Errorf("google-ultra: Google returned an expired ID token")
	}
	return &Identity{
		Sub:   sub,
		Email: strings.TrimSpace(claims.Email),
	}, nil
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	limited := io.LimitReader(r, maxBytes+1)
	data, errRead := io.ReadAll(limited)
	if errRead != nil {
		return nil, errRead
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response body exceeds %d bytes", maxBytes)
	}
	return data, nil
}

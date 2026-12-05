// Package googleaiplan implements OAuth2 authentication for the Google AI plan
// (Google AI Ultra) per-user-quota endpoint. Sign-in uses a Google "Desktop app"
// OAuth client with a loopback redirect and PKCE; refresh tokens are DPoP-bound
// (RFC 9449) to a P-256 key generated at sign-in and stored next to the tokens.
package googleaiplan

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// AuthorizeEndpoint is Google's OAuth authorization endpoint.
	AuthorizeEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"
	// TokenEndpoint is Google's OAuth token endpoint.
	TokenEndpoint = "https://oauth2.googleapis.com/token"
	// QuotaScope is the scope granting access to the plan's per-user quota.
	QuotaScope = "https://www.googleapis.com/auth/generative-language.peruserquota"
	// Scopes is the full scope set requested at sign-in.
	Scopes = "openid email profile " + QuotaScope
)

// TokenResponse is Google's token endpoint response.
type TokenResponse struct {
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token,omitempty"`
	ExpiresIn             int64  `json:"expires_in,omitempty"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in,omitempty"`
	TokenType             string `json:"token_type,omitempty"`
	Scope                 string `json:"scope,omitempty"`
	IDToken               string `json:"id_token,omitempty"`
}

// errorResponse mirrors Google's token error body.
type errorResponse struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description,omitempty"`
}

// DPoPKey is the EC private JWK (P-256) a sign-in is bound to. Only kty, crv, x
// and y are sent in DPoP proof headers; d stays in the stored credential.
type DPoPKey struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

// GenerateDPoPKey creates the P-256 key pair a fresh sign-in is bound to.
func GenerateDPoPKey() (*DPoPKey, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return jwkFromPrivateKey(privateKey), nil
}

func jwkFromPrivateKey(privateKey *ecdsa.PrivateKey) *DPoPKey {
	return &DPoPKey{
		Kty: "EC",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(privateKey.PublicKey.X.FillBytes(make([]byte, 32))),
		Y:   base64.RawURLEncoding.EncodeToString(privateKey.PublicKey.Y.FillBytes(make([]byte, 32))),
		D:   base64.RawURLEncoding.EncodeToString(privateKey.D.FillBytes(make([]byte, 32))),
	}
}

func (k *DPoPKey) privateKey() (*ecdsa.PrivateKey, error) {
	if k == nil || k.D == "" {
		return nil, fmt.Errorf("googleaiplan: missing DPoP private key")
	}
	d, err := base64.RawURLEncoding.DecodeString(k.D)
	if err != nil {
		return nil, fmt.Errorf("googleaiplan: invalid DPoP private key: %w", err)
	}
	x, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, fmt.Errorf("googleaiplan: invalid DPoP x: %w", err)
	}
	y, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil {
		return nil, fmt.Errorf("googleaiplan: invalid DPoP y: %w", err)
	}
	curve := elliptic.P256()
	if len(d) != 32 || len(x) != 32 || len(y) != 32 {
		return nil, fmt.Errorf("googleaiplan: DPoP key is not P-256")
	}
	return &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)},
		D:         new(big.Int).SetBytes(d),
	}, nil
}

// DPoPProof builds the RFC 9449 proof JWT for the token endpoint: ES256 with a
// raw R||S signature, and only kty/crv/x/y in the public JWK header. htu is the
// token endpoint URI the proof is sent to.
func DPoPProof(key *DPoPKey, jti string, iat time.Time, nonce, htu string) (string, error) {
	privateKey, err := key.privateKey()
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(map[string]any{
		"typ": "dpop+jwt",
		"alg": "ES256",
		"jwk": map[string]string{"kty": key.Kty, "crv": key.Crv, "x": key.X, "y": key.Y},
	})
	if err != nil {
		return "", err
	}
	claims := map[string]any{
		"jti": jti,
		"htm": http.MethodPost,
		"htu": htu,
		"iat": iat.Unix(),
	}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, privateKey, digest[:])
	if err != nil {
		return "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// RefreshRequest carries the credential state needed to refresh a plan token.
type RefreshRequest struct {
	RefreshToken  string
	ClientID      string
	ClientSecret  string
	DPoPKey       *DPoPKey
	DPoPNonce     string
	TokenEndpoint string
}

// RefreshResult is the refreshed credential state to persist.
type RefreshResult struct {
	TokenResponse
	// DPoPNonce is the server nonce to persist for the next refresh.
	DPoPNonce string
}

// RefreshToken exchanges the refresh token for a fresh access token. A refresh
// retries at most twice: once with Google's DPoP-Nonce (use_dpop_nonce) and once
// with the server clock (invalid_dpop_proof).
func RefreshToken(ctx context.Context, httpClient *http.Client, req RefreshRequest) (*RefreshResult, error) {
	tokenEndpoint := req.TokenEndpoint
	if tokenEndpoint == "" {
		tokenEndpoint = TokenEndpoint
	}
	nonce := req.DPoPNonce
	skew := time.Duration(0)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		jti := make([]byte, 18)
		if _, err := rand.Read(jti); err != nil {
			return nil, err
		}
		proof, err := DPoPProof(req.DPoPKey, base64.RawURLEncoding.EncodeToString(jti), time.Now().Add(skew), nonce, tokenEndpoint)
		if err != nil {
			return nil, err
		}
		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {req.RefreshToken},
			"client_id":     {req.ClientID},
			"client_secret": {req.ClientSecret},
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		httpReq.Header.Set("Accept", "application/json")
		httpReq.Header.Set("DPoP", proof)
		resp, err := httpClient.Do(httpReq)
		if err != nil {
			return nil, err
		}
		body, errRead := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		if errClose := resp.Body.Close(); errClose != nil {
			return nil, errClose
		}
		if errRead != nil {
			return nil, errRead
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var token TokenResponse
			if err := json.Unmarshal(body, &token); err != nil {
				return nil, fmt.Errorf("googleaiplan: token response: %w", err)
			}
			if token.AccessToken == "" {
				return nil, fmt.Errorf("googleaiplan: token response had no access_token")
			}
			return &RefreshResult{TokenResponse: token, DPoPNonce: resp.Header.Get("DPoP-Nonce")}, nil
		}
		var errBody errorResponse
		_ = json.Unmarshal(body, &errBody)
		lastErr = fmt.Errorf("googleaiplan: refresh failed: HTTP %d %s", resp.StatusCode, strings.TrimSpace(errBody.Error+" "+errBody.ErrorDescription))
		if resp.StatusCode != http.StatusBadRequest {
			return nil, lastErr
		}
		retryNonce := resp.Header.Get("DPoP-Nonce")
		serverTime, errParse := http.ParseTime(resp.Header.Get("Date"))
		switch {
		case errBody.Error == "use_dpop_nonce" && retryNonce != "":
			nonce = retryNonce
		case errBody.Error == "invalid_dpop_proof" && errParse == nil:
			skew = serverTime.Sub(time.Now())
		default:
			return nil, lastErr
		}
	}
	return nil, lastErr
}

// ExchangeRequest carries the state of a just-completed loopback sign-in.
type ExchangeRequest struct {
	Code          string
	CodeVerifier  string
	RedirectURI   string
	ClientID      string
	ClientSecret  string
	DPoPKey       *DPoPKey
	TokenEndpoint string
}

// ExchangeCode trades the loopback authorization code for tokens.
func ExchangeCode(ctx context.Context, httpClient *http.Client, req ExchangeRequest) (*RefreshResult, error) {
	tokenEndpoint := req.TokenEndpoint
	if tokenEndpoint == "" {
		tokenEndpoint = TokenEndpoint
	}
	// The exchange jti is the code's hash, with no nonce.
	codeDigest := sha256.Sum256([]byte(req.Code))
	proof, err := DPoPProof(req.DPoPKey, base64.RawURLEncoding.EncodeToString(codeDigest[:]), time.Now(), "", tokenEndpoint)
	if err != nil {
		return nil, err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {req.Code},
		"code_verifier": {req.CodeVerifier},
		"redirect_uri":  {req.RedirectURI},
		"client_id":     {req.ClientID},
		"client_secret": {req.ClientSecret},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("DPoP", proof)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("googleaiplan: code exchange failed: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	var token TokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return nil, fmt.Errorf("googleaiplan: token response: %w", err)
	}
	if token.AccessToken == "" {
		return nil, fmt.Errorf("googleaiplan: token response had no access_token")
	}
	return &RefreshResult{TokenResponse: token, DPoPNonce: resp.Header.Get("DPoP-Nonce")}, nil
}

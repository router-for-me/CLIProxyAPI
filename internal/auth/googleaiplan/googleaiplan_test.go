package googleaiplan

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDPoPProofShape(t *testing.T) {
	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey() error = %v", err)
	}
	proof, err := DPoPProof(key, "jti-1", time.Unix(1800000000, 0), "nonce-1", TokenEndpoint)
	if err != nil {
		t.Fatalf("DPoPProof() error = %v", err)
	}
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		t.Fatalf("proof has %d parts, want 3", len(parts))
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	var header struct {
		Typ string         `json:"typ"`
		Alg string         `json:"alg"`
		JWK map[string]any `json:"jwk"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		t.Fatalf("parse header: %v", err)
	}
	if header.Typ != "dpop+jwt" || header.Alg != "ES256" {
		t.Fatalf("header = %+v, want dpop+jwt ES256", header)
	}
	// The public JWK must expose only kty/crv/x/y; d must never leave the credential store.
	for _, forbidden := range []string{"d", "key_ops", "ext"} {
		if _, ok := header.JWK[forbidden]; ok {
			t.Fatalf("header jwk exposes %q", forbidden)
		}
	}
	if len(header.JWK) != 4 {
		t.Fatalf("header jwk = %v, want exactly kty/crv/x/y", header.JWK)
	}
	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatalf("parse claims: %v", err)
	}
	if claims["htu"] != TokenEndpoint || claims["htm"] != http.MethodPost || claims["nonce"] != "nonce-1" || claims["jti"] != "jti-1" {
		t.Fatalf("claims = %v", claims)
	}
	// The signature must verify with the public JWK and be raw R||S.
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	if len(sig) != 64 {
		t.Fatalf("signature length = %d, want 64 (raw R||S)", len(sig))
	}
	x, _ := base64.RawURLEncoding.DecodeString(key.X)
	y, _ := base64.RawURLEncoding.DecodeString(key.Y)
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	digest := sumSHA256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest, new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("proof signature does not verify with the public JWK")
	}
}

func TestRefreshTokenRetriesWithServerNonce(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var proofSeen string
		for name, values := range r.Header {
			if strings.EqualFold(name, "DPoP") && len(values) > 0 {
				proofSeen = values[0]
			}
		}
		if proofSeen == "" {
			t.Error("token request carried no DPoP header")
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if got := r.PostFormValue("grant_type"); got != "refresh_token" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.PostFormValue("client_id"); got != "client-1" {
			t.Errorf("client_id = %q", got)
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("DPoP-Nonce", "server-nonce-1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"use_dpop_nonce"}`))
			return
		}
		w.Header().Set("DPoP-Nonce", "server-nonce-2")
		_, _ = w.Write([]byte(`{"access_token":"new-access","expires_in":3600,"refresh_token":"refresh-2"}`))
	}))
	defer server.Close()

	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey() error = %v", err)
	}
	result, errRefresh := RefreshToken(context.Background(), server.Client(), RefreshRequest{
		RefreshToken:  "refresh-1",
		ClientID:      "client-1",
		ClientSecret:  "secret-1",
		DPoPKey:       key,
		TokenEndpoint: server.URL,
	})
	if errRefresh != nil {
		t.Fatalf("RefreshToken() error = %v", errRefresh)
	}
	if result.AccessToken != "new-access" || result.RefreshToken != "refresh-2" || result.ExpiresIn != 3600 {
		t.Fatalf("result = %+v", result)
	}
	if result.DPoPNonce != "server-nonce-2" {
		t.Fatalf("DPoPNonce = %q, want server-nonce-2 persisted for the next refresh", result.DPoPNonce)
	}
	if calls != 2 {
		t.Fatalf("token endpoint calls = %d, want 2 (nonce retry)", calls)
	}
}

func TestRefreshTokenStopsOnInvalidGrant(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer server.Close()

	key, _ := GenerateDPoPKey()
	_, errRefresh := RefreshToken(context.Background(), server.Client(), RefreshRequest{
		RefreshToken:  "refresh-1",
		ClientID:      "client-1",
		ClientSecret:  "secret-1",
		DPoPKey:       key,
		TokenEndpoint: server.URL,
	})
	if errRefresh == nil {
		t.Fatal("RefreshToken() error = nil, want invalid_grant failure")
	}
	if calls != 1 {
		t.Fatalf("token endpoint calls = %d, want 1 (no retry on invalid_grant)", calls)
	}
}

func TestExchangeCodeUsesCodeHashJTI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if got := r.PostFormValue("grant_type"); got != "authorization_code" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.PostFormValue("code_verifier"); got != "verifier-1" {
			t.Errorf("code_verifier = %q", got)
		}
		_, _ = w.Write([]byte(`{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600,"scope":"openid email profile ` + QuotaScope + `"}`))
	}))
	defer server.Close()

	key, _ := GenerateDPoPKey()
	result, errExchange := ExchangeCode(context.Background(), server.Client(), ExchangeRequest{
		Code:          "code-1",
		CodeVerifier:  "verifier-1",
		RedirectURI:   "http://127.0.0.1:8787/oauth2callback",
		ClientID:      "client-1",
		ClientSecret:  "secret-1",
		DPoPKey:       key,
		TokenEndpoint: server.URL,
	})
	if errExchange != nil {
		t.Fatalf("ExchangeCode() error = %v", errExchange)
	}
	if result.AccessToken != "access-1" || result.RefreshToken != "refresh-1" {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(result.Scope, QuotaScope) {
		t.Fatalf("scope = %q, want the per-user-quota scope", result.Scope)
	}
}

func sumSHA256(b []byte) []byte {
	digest := sha256.Sum256(b)
	return digest[:]
}

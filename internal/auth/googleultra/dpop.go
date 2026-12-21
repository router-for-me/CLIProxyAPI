package googleultra

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
)

const p256CoordinateBytes = 32

// DPoPJWK stores the RFC 9449 ES256 (P-256) device key pair in JWK format.
type DPoPJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

// DPoPConfig holds the device JWK and optional server-provided DPoP nonce.
type DPoPConfig struct {
	JWK   *DPoPJWK `json:"jwk"`
	Nonce string   `json:"nonce,omitempty"`
}

type dpopPublicJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type dpopHeader struct {
	Typ string        `json:"typ"`
	Alg string        `json:"alg"`
	JWK dpopPublicJWK `json:"jwk"`
}

type dpopClaims struct {
	JTI   string `json:"jti"`
	HTM   string `json:"htm"`
	HTU   string `json:"htu"`
	IAT   int64  `json:"iat"`
	Nonce string `json:"nonce,omitempty"`
}

// GenerateDPoPKey generates a fresh P-256 ECDSA key pair for binding a Google AI Ultra refresh token.
func GenerateDPoPKey() (*ecdsa.PrivateKey, *DPoPJWK, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("google-ultra: failed to generate DPoP key: %w", err)
	}
	jwk := &DPoPJWK{
		Kty: "EC",
		Crv: "P-256",
		X:   encodeP256Int(priv.X),
		Y:   encodeP256Int(priv.Y),
		D:   encodeP256Int(priv.D),
	}
	return priv, jwk, nil
}

// ParseDPoPJWK validates and parses a P-256 EC private JWK.
func ParseDPoPJWK(jwk *DPoPJWK) (*ecdsa.PrivateKey, error) {
	if jwk == nil {
		return nil, fmt.Errorf("google-ultra: missing DPoP JWK")
	}
	if jwk.Kty != "EC" || jwk.Crv != "P-256" {
		return nil, fmt.Errorf("google-ultra: unsupported DPoP JWK key type or curve")
	}
	xBytes, errX := base64.RawURLEncoding.DecodeString(strings.TrimSpace(jwk.X))
	if errX != nil || len(xBytes) == 0 || len(xBytes) > p256CoordinateBytes {
		return nil, fmt.Errorf("google-ultra: invalid DPoP JWK x coordinate")
	}
	yBytes, errY := base64.RawURLEncoding.DecodeString(strings.TrimSpace(jwk.Y))
	if errY != nil || len(yBytes) == 0 || len(yBytes) > p256CoordinateBytes {
		return nil, fmt.Errorf("google-ultra: invalid DPoP JWK y coordinate")
	}
	dBytes, errD := base64.RawURLEncoding.DecodeString(strings.TrimSpace(jwk.D))
	if errD != nil || len(dBytes) == 0 || len(dBytes) > p256CoordinateBytes {
		return nil, fmt.Errorf("google-ultra: invalid DPoP JWK private scalar")
	}

	curve := elliptic.P256()
	x := new(big.Int).SetBytes(xBytes)
	y := new(big.Int).SetBytes(yBytes)
	d := new(big.Int).SetBytes(dBytes)
	if d.Sign() <= 0 || d.Cmp(curve.Params().N) >= 0 {
		return nil, fmt.Errorf("google-ultra: DPoP JWK private scalar out of range")
	}
	if !curve.IsOnCurve(x, y) {
		return nil, fmt.Errorf("google-ultra: DPoP JWK public point is not on P-256")
	}
	derivedX, derivedY := curve.ScalarBaseMult(d.Bytes())
	if derivedX.Cmp(x) != 0 || derivedY.Cmp(y) != 0 {
		return nil, fmt.Errorf("google-ultra: DPoP JWK public point does not match private key")
	}

	return &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: curve,
			X:     x,
			Y:     y,
		},
		D: d,
	}, nil
}

// BuildDPoPProof constructs a signed RFC 9449 DPoP proof JWT using ES256 (IEEE P1363 raw R||S).
func BuildDPoPProof(priv *ecdsa.PrivateKey, htm, htu, jti, nonce string, now time.Time) (string, error) {
	if priv == nil || priv.Curve != elliptic.P256() || priv.X == nil || priv.Y == nil || priv.D == nil {
		return "", fmt.Errorf("google-ultra: invalid P-256 DPoP private key")
	}
	if strings.TrimSpace(jti) == "" {
		return "", fmt.Errorf("google-ultra: DPoP jti is required")
	}
	if strings.TrimSpace(htm) == "" || strings.TrimSpace(htu) == "" {
		return "", fmt.Errorf("google-ultra: DPoP htm and htu are required")
	}
	if now.IsZero() {
		now = time.Now()
	}

	header := dpopHeader{
		Typ: "dpop+jwt",
		Alg: "ES256",
		JWK: dpopPublicJWK{
			Kty: "EC",
			Crv: "P-256",
			X:   encodeP256Int(priv.X),
			Y:   encodeP256Int(priv.Y),
		},
	}
	claims := dpopClaims{
		JTI:   jti,
		HTM:   htm,
		HTU:   htu,
		IAT:   now.Unix(),
		Nonce: strings.TrimSpace(nonce),
	}

	headerJSON, errHeader := json.Marshal(header)
	if errHeader != nil {
		return "", fmt.Errorf("google-ultra: failed to marshal DPoP header: %w", errHeader)
	}
	claimsJSON, errClaims := json.Marshal(claims)
	if errClaims != nil {
		return "", fmt.Errorf("google-ultra: failed to marshal DPoP claims: %w", errClaims)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, errSign := ecdsa.Sign(rand.Reader, priv, digest[:])
	if errSign != nil {
		return "", fmt.Errorf("google-ultra: failed to sign DPoP proof: %w", errSign)
	}

	rawSig := make([]byte, p256CoordinateBytes*2)
	r.FillBytes(rawSig[:p256CoordinateBytes])
	s.FillBytes(rawSig[p256CoordinateBytes:])

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(rawSig), nil
}

// CodeDPoPJTI computes the authorization code exchange DPoP jti as base64url(sha256(code)).
func CodeDPoPJTI(code string) string {
	sum := sha256.Sum256([]byte(code))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// RandomDPoPJTI generates a random 24-byte base64url DPoP jti for refresh requests.
func RandomDPoPJTI() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("google-ultra: failed to generate DPoP jti: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// ExtractDPoPConfig reads the DPoP key and optional nonce from credential metadata.
func ExtractDPoPConfig(metadata map[string]any) *DPoPConfig {
	if len(metadata) == 0 {
		return nil
	}
	raw, ok := metadata["dpop"]
	if !ok || raw == nil {
		return nil
	}
	if cfg, isPtr := raw.(*DPoPConfig); isPtr && cfg != nil && cfg.JWK != nil {
		return &DPoPConfig{
			Nonce: strings.TrimSpace(cfg.Nonce),
			JWK: &DPoPJWK{
				Kty: strings.TrimSpace(cfg.JWK.Kty),
				Crv: strings.TrimSpace(cfg.JWK.Crv),
				X:   strings.TrimSpace(cfg.JWK.X),
				Y:   strings.TrimSpace(cfg.JWK.Y),
				D:   strings.TrimSpace(cfg.JWK.D),
			},
		}
	}
	if cfg, isVal := raw.(DPoPConfig); isVal && cfg.JWK != nil {
		return &DPoPConfig{
			Nonce: strings.TrimSpace(cfg.Nonce),
			JWK: &DPoPJWK{
				Kty: strings.TrimSpace(cfg.JWK.Kty),
				Crv: strings.TrimSpace(cfg.JWK.Crv),
				X:   strings.TrimSpace(cfg.JWK.X),
				Y:   strings.TrimSpace(cfg.JWK.Y),
				D:   strings.TrimSpace(cfg.JWK.D),
			},
		}
	}
	m, okMap := raw.(map[string]any)
	if !okMap {
		return nil
	}
	rawJWK, okJWK := m["jwk"].(map[string]any)
	if !okJWK {
		return nil
	}
	kty, _ := rawJWK["kty"].(string)
	crv, _ := rawJWK["crv"].(string)
	x, _ := rawJWK["x"].(string)
	y, _ := rawJWK["y"].(string)
	d, _ := rawJWK["d"].(string)
	if strings.TrimSpace(kty) == "" || strings.TrimSpace(crv) == "" || strings.TrimSpace(x) == "" || strings.TrimSpace(y) == "" || strings.TrimSpace(d) == "" {
		return nil
	}
	nonce, _ := m["nonce"].(string)
	return &DPoPConfig{
		JWK: &DPoPJWK{
			Kty: strings.TrimSpace(kty),
			Crv: strings.TrimSpace(crv),
			X:   strings.TrimSpace(x),
			Y:   strings.TrimSpace(y),
			D:   strings.TrimSpace(d),
		},
		Nonce: strings.TrimSpace(nonce),
	}
}

// DPoPToMetadataMap converts DPoPConfig into a plain JSON-friendly map for auth.Metadata.
func DPoPToMetadataMap(cfg *DPoPConfig) map[string]any {
	if cfg == nil || cfg.JWK == nil {
		return nil
	}
	out := map[string]any{
		"jwk": map[string]any{
			"kty": cfg.JWK.Kty,
			"crv": cfg.JWK.Crv,
			"x":   cfg.JWK.X,
			"y":   cfg.JWK.Y,
			"d":   cfg.JWK.D,
		},
	}
	if nonce := strings.TrimSpace(cfg.Nonce); nonce != "" {
		out["nonce"] = nonce
	}
	return out
}

func encodeP256Int(v *big.Int) string {
	buf := make([]byte, p256CoordinateBytes)
	v.FillBytes(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

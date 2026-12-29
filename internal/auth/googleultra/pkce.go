package googleultra

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"

	"github.com/MoeForge/moego/base64"
)

// PKCECodes holds a PKCE S256 verifier and challenge pair.
type PKCECodes struct {
	CodeVerifier  string
	CodeChallenge string
}

// GeneratePKCECodes creates a random PKCE verifier and its S256 challenge.
func GeneratePKCECodes() (*PKCECodes, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("google-ultra: failed to generate PKCE verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return &PKCECodes{
		CodeVerifier:  verifier,
		CodeChallenge: challenge,
	}, nil
}

// GenerateNonce creates a random URL-safe OIDC nonce.
func GenerateNonce() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("google-ultra: failed to generate OAuth nonce: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

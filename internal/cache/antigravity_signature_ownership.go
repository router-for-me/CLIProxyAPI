package cache

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"

	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
)

const antigravitySignatureOwnershipCapacity = 16384

type antigravitySignatureOwnershipKey struct {
	scope   string
	sigHash [32]byte
}

var (
	antigravitySignatureOwnershipMu sync.RWMutex
	antigravitySignatureOwnership   = NewBoundedLRU[antigravitySignatureOwnershipKey, struct{}](antigravitySignatureOwnershipCapacity, nil)
	antigravitySignatureOwners      = NewBoundedLRU[[32]byte, string](antigravitySignatureOwnershipCapacity, nil)
)

func normalizeAntigravityOwnershipSignature(rawSignature string) string {
	sig := strings.TrimSpace(internalsignature.SignaturePayloadWithoutProviderPrefix(rawSignature))
	if sig == "" || internalsignature.IsGeminiThoughtSignatureBypass(sig) {
		return ""
	}
	return sig
}

// RecordAntigravityCredentialSignature records that rawSignature was observed
// from an upstream Antigravity response under the given credential scope.
func RecordAntigravityCredentialSignature(scope, rawSignature string) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return
	}
	sig := normalizeAntigravityOwnershipSignature(rawSignature)
	if sig == "" {
		return
	}
	sigHash := sha256.Sum256([]byte(sig))
	key := antigravitySignatureOwnershipKey{
		scope:   scope,
		sigHash: sigHash,
	}
	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	owners := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()
	store.GetOrAdd(key, func() struct{} { return struct{}{} })
	owners.GetOrAdd(sigHash, func() string { return scope })
}

// HasAntigravityCredentialSignature reports whether rawSignature was previously
// observed on an upstream response for the exact credential scope.
func HasAntigravityCredentialSignature(scope, rawSignature string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return false
	}
	sig := normalizeAntigravityOwnershipSignature(rawSignature)
	if sig == "" {
		return false
	}
	key := antigravitySignatureOwnershipKey{
		scope:   scope,
		sigHash: sha256.Sum256([]byte(sig)),
	}
	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	antigravitySignatureOwnershipMu.RUnlock()
	_, ok := store.Peek(key)
	return ok
}

// IsForeignAntigravityThoughtSignature reports whether rawSignature was recorded
// as owned by a different credential scope (ownerScope != currentScope).
// Returns false when rawSignature is empty, a bypass sentinel, owned by
// currentScope, or never previously recorded.
func IsForeignAntigravityThoughtSignature(ctx context.Context, rawSignature, currentScope string) bool {
	currentScope = strings.TrimSpace(currentScope)
	if currentScope == "" && ctx != nil {
		if ctxScope, ok := SignatureCacheScope(ctx); ok {
			currentScope = strings.TrimSpace(ctxScope)
		}
	}
	if currentScope == "" {
		return false
	}
	sig := normalizeAntigravityOwnershipSignature(rawSignature)
	if sig == "" {
		return false
	}
	sigHash := sha256.Sum256([]byte(sig))
	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	owners := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()
	if _, owned := store.Peek(antigravitySignatureOwnershipKey{scope: currentScope, sigHash: sigHash}); owned {
		return false
	}
	ownerScope, ok := owners.Peek(sigHash)
	return ok && ownerScope != "" && ownerScope != currentScope
}

// ClearAntigravityCredentialSignatures resets the in-memory credential signature
// ownership registry. Intended for tests.
func ClearAntigravityCredentialSignatures() {
	antigravitySignatureOwnershipMu.Lock()
	antigravitySignatureOwnership = NewBoundedLRU[antigravitySignatureOwnershipKey, struct{}](antigravitySignatureOwnershipCapacity, nil)
	antigravitySignatureOwners = NewBoundedLRU[[32]byte, string](antigravitySignatureOwnershipCapacity, nil)
	antigravitySignatureOwnershipMu.Unlock()
}

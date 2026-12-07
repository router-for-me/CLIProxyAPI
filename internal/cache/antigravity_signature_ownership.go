package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	log "github.com/sirupsen/logrus"
)

const (
	antigravitySignatureOwnershipCapacity = 16384
	antigravitySignatureOwnerKVPrefix     = "cpa:ag:sigown:v1:"
)

type antigravitySignatureOwnerEntry struct {
	ownerHash string
	expiresAt time.Time
	homeMode  bool
	// pending is positive upstream evidence that has not yet reached Home KV.
	pending bool
}

var (
	antigravitySignatureOwnershipMu  sync.Mutex
	antigravitySignatureOwnershipNow = time.Now
	antigravitySignatureOwners       = NewBoundedLRU[[32]byte, *antigravitySignatureOwnerEntry](antigravitySignatureOwnershipCapacity, nil)
)

func normalizeAntigravityOwnershipSignature(rawSignature string) string {
	sig := strings.TrimSpace(internalsignature.SignaturePayloadWithoutProviderPrefix(rawSignature))
	if sig == "" || internalsignature.IsGeminiThoughtSignatureBypass(sig) {
		return ""
	}
	return sig
}

func antigravitySignatureOwnerKVKey(sigHashHex string) string {
	return antigravitySignatureOwnerKVPrefix + sigHashHex
}

// RecordAntigravityCredentialSignature records an upstream observation without a request context.
func RecordAntigravityCredentialSignature(scope, rawSignature string) {
	RecordAntigravityCredentialSignatureContext(context.Background(), scope, rawSignature)
}

// RecordAntigravityCredentialSignatureContext registers positive upstream evidence.
// The first owner wins; per-scope markers cannot override a conflicting owner.
func RecordAntigravityCredentialSignatureContext(ctx context.Context, scope, rawSignature string) {
	scope = strings.TrimSpace(scope)
	sig := normalizeAntigravityOwnershipSignature(rawSignature)
	if scope == "" || sig == "" {
		return
	}
	sigHash := sha256.Sum256([]byte(sig))
	scopeHash := homekv.HashKeyPart(scope)
	client, homeMode, errClient := currentSignatureKVClient()
	now := antigravitySignatureOwnershipNow()
	antigravitySignatureOwnershipMu.Lock()
	owners := antigravitySignatureOwners
	previous, exists := owners.Get(sigHash)
	// In Home mode a synchronized local record is only an observation. NX
	// decides ownership because the remote lease might already have expired.
	if exists && now.Before(previous.expiresAt) && previous.ownerHash != scopeHash && (!homeMode || previous.pending) {
		antigravitySignatureOwnershipMu.Unlock()
		return
	}
	entry := antigravitySignatureOwnerEntry{ownerHash: scopeHash, expiresAt: now.Add(ThoughtSignatureTTL()), homeMode: homeMode, pending: homeMode}
	if exists {
		*previous = entry
	} else {
		owners.GetOrAdd(sigHash, func() *antigravitySignatureOwnerEntry {
			return &antigravitySignatureOwnerEntry{ownerHash: entry.ownerHash, expiresAt: entry.expiresAt, homeMode: entry.homeMode, pending: entry.pending}
		})
	}
	antigravitySignatureOwnershipMu.Unlock()
	if !homeMode || errClient != nil || client == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	publishAntigravitySignatureOwner(ctx, client, owners, sigHash, entry)
}

func readAntigravitySignatureOwner(ctx context.Context, client signatureKVClient, key string) (string, bool, error) {
	value, found, errGet := client.KVGet(ctx, key)
	if errGet != nil || !found {
		return "", found, errGet
	}
	owner := string(value)
	if decoded, errDecode := hex.DecodeString(owner); errDecode != nil || len(decoded) != sha256.Size {
		return "", true, nil
	}
	return owner, true, nil
}

func publishAntigravitySignatureOwner(ctx context.Context, client signatureKVClient, owners *BoundedLRU[[32]byte, *antigravitySignatureOwnerEntry], sigHash [32]byte, entry antigravitySignatureOwnerEntry) string {
	remaining := entry.expiresAt.Sub(antigravitySignatureOwnershipNow()).Truncate(time.Millisecond)
	if remaining <= 0 || ctx == nil || ctx.Err() != nil {
		return ""
	}
	key := antigravitySignatureOwnerKVKey(hex.EncodeToString(sigHash[:]))
	written, errSet := client.KVSet(ctx, key, []byte(entry.ownerHash), homekv.KVSetOptions{PX: remaining, NX: true})
	if errSet != nil {
		log.Debugf("home kv antigravity signature owner set failed: %v", errSet)
		return ""
	}
	owner := entry.ownerHash
	if !written {
		var errGet error
		owner, _, errGet = readAntigravitySignatureOwner(ctx, client, key)
		if errGet != nil || owner == "" {
			// A confirmed NX conflict invalidates the pending claim even if
			// cancellation or a KV failure prevents reading the winning owner.
			rememberAntigravitySignatureOwner(owners, sigHash, entry, entry.ownerHash)
			return ""
		}
		// Even when the CAS loses to a deletion or replacement, this NX
		// conflict must consume the pending local claim.
		rememberAntigravitySignatureOwner(owners, sigHash, entry, owner)
		if owner == entry.ownerHash && !renewAntigravitySignatureOwner(ctx, client, key, owner, ThoughtSignatureTTL()) {
			return ""
		}
	}
	if ctx.Err() != nil || !antigravitySignatureOwnershipNow().Before(entry.expiresAt) {
		return ""
	}
	rememberAntigravitySignatureOwner(owners, sigHash, entry, owner)
	return owner
}

func rememberAntigravitySignatureOwner(owners *BoundedLRU[[32]byte, *antigravitySignatureOwnerEntry], sigHash [32]byte, expected antigravitySignatureOwnerEntry, owner string) {
	antigravitySignatureOwnershipMu.Lock()
	defer antigravitySignatureOwnershipMu.Unlock()
	current, ok := owners.Get(sigHash)
	if owner != expected.ownerHash || !ok || *current == expected {
		// An adopted owner is never used as local proof of a Home lease.
		entry := antigravitySignatureOwnerEntry{ownerHash: owner, expiresAt: expected.expiresAt, homeMode: true}
		if ok {
			*current = entry
		} else {
			owners.GetOrAdd(sigHash, func() *antigravitySignatureOwnerEntry { return &entry })
		}
	}
}

type antigravitySignatureOwnershipCAS interface {
	KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error)
}

func renewAntigravitySignatureOwner(ctx context.Context, client signatureKVClient, key, owner string, ttl time.Duration) bool {
	cas, ok := client.(antigravitySignatureOwnershipCAS)
	if !ok || ctx.Err() != nil {
		return false
	}
	value := []byte(owner)
	swapped, errCAS := cas.KVCompareAndSwap(ctx, key, value, true, value, ttl)
	return errCAS == nil && swapped && ctx.Err() == nil
}

func lookupAntigravitySignatureOwner(ctx context.Context, rawSignature, requestedOwner string) string {
	sig := normalizeAntigravityOwnershipSignature(rawSignature)
	if sig == "" || ctx == nil || ctx.Err() != nil {
		return ""
	}
	sigHash := sha256.Sum256([]byte(sig))
	client, homeMode, errClient := currentSignatureKVClient()
	antigravitySignatureOwnershipMu.Lock()
	owners := antigravitySignatureOwners
	local, exists := owners.Get(sigHash)
	if !homeMode {
		var owner string
		if exists && !local.homeMode {
			now := antigravitySignatureOwnershipNow()
			if now.Before(local.expiresAt) {
				owner = local.ownerHash
				if requestedOwner != "" && owner == requestedOwner {
					local.expiresAt = now.Add(ThoughtSignatureTTL())
				}
			}
		}
		antigravitySignatureOwnershipMu.Unlock()
		return owner
	}
	var entry antigravitySignatureOwnerEntry
	if exists {
		entry = *local
	}
	antigravitySignatureOwnershipMu.Unlock()
	if errClient != nil || client == nil {
		return ""
	}
	key := antigravitySignatureOwnerKVKey(hex.EncodeToString(sigHash[:]))
	owner, found, errGet := readAntigravitySignatureOwner(ctx, client, key)
	if errGet != nil || ctx.Err() != nil {
		return ""
	}
	if found {
		if exists && (entry.pending || (owner != "" && entry.ownerHash != owner)) {
			observed := owner
			if observed == "" {
				observed = entry.ownerHash
			}
			rememberAntigravitySignatureOwner(owners, sigHash, entry, observed)
		}
		if requestedOwner != "" && owner == requestedOwner && !renewAntigravitySignatureOwner(ctx, client, key, owner, ThoughtSignatureTTL()) {
			return ""
		}
		return owner
	}
	if requestedOwner != "" && exists && entry.pending && entry.ownerHash == requestedOwner {
		return publishAntigravitySignatureOwner(ctx, client, owners, sigHash, entry)
	}
	return ""
}

// HasAntigravityCredentialSignature reports whether the exact scope has a live owner lease.
func HasAntigravityCredentialSignature(scope, rawSignature string) bool {
	return HasAntigravityCredentialSignatureContext(context.Background(), scope, rawSignature)
}

// HasAntigravityCredentialSignatureContext is the positive ownership check for requests.
func HasAntigravityCredentialSignatureContext(ctx context.Context, scope, rawSignature string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return false
	}
	owner := homekv.HashKeyPart(scope)
	return lookupAntigravitySignatureOwner(ctx, rawSignature, owner) == owner && ctx.Err() == nil
}

// IsForeignAntigravityThoughtSignature reports a positively identified different owner.
// A negative result does not authorize a signature; callers must require ownership.
func IsForeignAntigravityThoughtSignature(ctx context.Context, rawSignature, currentScope string) bool {
	currentScope = strings.TrimSpace(currentScope)
	if currentScope == "" {
		if scope, ok := SignatureCacheScope(ctx); ok {
			currentScope = strings.TrimSpace(scope)
		}
	}
	if currentScope == "" {
		return false
	}
	owner := lookupAntigravitySignatureOwner(ctx, rawSignature, "")
	return owner != "" && owner != homekv.HashKeyPart(currentScope)
}

// ClearAntigravityCredentialSignatures resets the local ownership registry for tests.
func ClearAntigravityCredentialSignatures() {
	antigravitySignatureOwnershipMu.Lock()
	antigravitySignatureOwners = NewBoundedLRU[[32]byte, *antigravitySignatureOwnerEntry](antigravitySignatureOwnershipCapacity, nil)
	antigravitySignatureOwnershipMu.Unlock()
}

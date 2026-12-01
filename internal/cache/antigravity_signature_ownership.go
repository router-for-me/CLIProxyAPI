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
	antigravitySignatureScopedKVPrefix    = "cpa:ag:sigown:v1:s:"
)

type antigravitySignatureOwnershipKey struct {
	scopeHash string
	sigHash   [32]byte
}

type antigravitySignatureScopedEntry struct {
	mu         sync.Mutex
	syncedToKV bool
	expiresAt  time.Time
	gen        uint64
}

func (e *antigravitySignatureScopedEntry) markLocalUnsynced(expiresAt time.Time) {
	e.mu.Lock()
	e.syncedToKV = false
	if expiresAt.After(e.expiresAt) {
		e.expiresAt = expiresAt
	}
	e.gen++
	e.mu.Unlock()
}

func (e *antigravitySignatureScopedEntry) markSynced(expiresAt time.Time) {
	e.mu.Lock()
	e.syncedToKV = true
	if expiresAt.After(e.expiresAt) {
		e.expiresAt = expiresAt
	}
	e.gen++
	e.mu.Unlock()
}

func (e *antigravitySignatureScopedEntry) snapshot() (syncedToKV bool, expiresAt time.Time, gen uint64) {
	e.mu.Lock()
	syncedToKV = e.syncedToKV
	expiresAt = e.expiresAt
	gen = e.gen
	e.mu.Unlock()
	return syncedToKV, expiresAt, gen
}

func (e *antigravitySignatureScopedEntry) isLiveAt(now time.Time) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	live := !e.expiresAt.IsZero() && now.Before(e.expiresAt)
	e.mu.Unlock()
	return live
}

func (e *antigravitySignatureScopedEntry) invalidateIfUnchanged(expectedGen uint64) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.gen == expectedGen {
		e.syncedToKV = true
		e.expiresAt = time.Time{}
		e.gen++
	}
	e.mu.Unlock()
}

type antigravitySignatureOwnerEntry struct {
	mu         sync.Mutex
	ownerHash  string
	syncedToKV bool
	expiresAt  time.Time
	gen        uint64
}

func (e *antigravitySignatureOwnerEntry) recordLocalUnsynced(scopeHash string, now, expiresAt time.Time, homeMode bool) {
	e.mu.Lock()
	if e.ownerHash == "" || (homeMode && !e.expiresAt.IsZero() && !now.Before(e.expiresAt)) {
		e.ownerHash = scopeHash
	}
	e.syncedToKV = false
	if expiresAt.After(e.expiresAt) {
		e.expiresAt = expiresAt
	}
	e.gen++
	e.mu.Unlock()
}

func (e *antigravitySignatureOwnerEntry) markSynced(ownerHash string, expiresAt time.Time) {
	e.mu.Lock()
	if ownerHash != "" {
		e.ownerHash = ownerHash
	}
	e.syncedToKV = true
	if expiresAt.After(e.expiresAt) {
		e.expiresAt = expiresAt
	}
	e.gen++
	e.mu.Unlock()
}

// refreshSyncedIfPresent updates sync state and extends expiry only when this
// entry already holds a concrete, unexpired ownerHash. It never populates an
// empty ownerHash or extends an already-expired local owner entry when the
// remote owner value was not read.
func (e *antigravitySignatureOwnerEntry) refreshSyncedIfPresent(expiresAt time.Time) {
	if e == nil {
		return
	}
	e.mu.Lock()
	now := antigravitySignatureOwnershipNow()
	if e.ownerHash == "" || e.expiresAt.IsZero() || !now.Before(e.expiresAt) {
		e.mu.Unlock()
		return
	}
	e.syncedToKV = true
	if expiresAt.After(e.expiresAt) {
		e.expiresAt = expiresAt
	}
	e.gen++
	e.mu.Unlock()
}

func (e *antigravitySignatureOwnerEntry) snapshot() (ownerHash string, syncedToKV bool, expiresAt time.Time, gen uint64) {
	e.mu.Lock()
	ownerHash = e.ownerHash
	syncedToKV = e.syncedToKV
	expiresAt = e.expiresAt
	gen = e.gen
	e.mu.Unlock()
	return ownerHash, syncedToKV, expiresAt, gen
}

func (e *antigravitySignatureOwnerEntry) liveOwnerAt(now time.Time) string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	ownerHash := ""
	if e.ownerHash != "" && !e.expiresAt.IsZero() && now.Before(e.expiresAt) {
		ownerHash = e.ownerHash
	}
	e.mu.Unlock()
	return ownerHash
}

func (e *antigravitySignatureOwnerEntry) invalidateIfUnchanged(expectedGen uint64) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.gen == expectedGen {
		e.ownerHash = ""
		e.syncedToKV = true
		e.expiresAt = time.Time{}
		e.gen++
	}
	e.mu.Unlock()
}

var (
	antigravitySignatureOwnershipMu  sync.RWMutex
	antigravitySignatureOwnershipNow = time.Now
	antigravitySignatureOwnership    = NewBoundedLRU[antigravitySignatureOwnershipKey, *antigravitySignatureScopedEntry](antigravitySignatureOwnershipCapacity, nil)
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

func antigravitySignatureScopedKVKey(scopeHash, sigHashHex string) string {
	return antigravitySignatureScopedKVPrefix + scopeHash + ":" + sigHashHex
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
	scopeHash := homekv.HashKeyPart(scope)
	key := antigravitySignatureOwnershipKey{
		scopeHash: scopeHash,
		sigHash:   sigHash,
	}
	client, homeMode, errClient := currentSignatureKVClient()
	now := antigravitySignatureOwnershipNow()
	expiresAt := now.Add(SignatureCacheTTL)
	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	owners := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()
	scopedEntry := store.GetOrAdd(key, func() *antigravitySignatureScopedEntry {
		return &antigravitySignatureScopedEntry{expiresAt: expiresAt}
	})
	scopedEntry.markLocalUnsynced(expiresAt)
	ownerEntry := owners.GetOrAdd(sigHash, func() *antigravitySignatureOwnerEntry {
		return &antigravitySignatureOwnerEntry{ownerHash: scopeHash, expiresAt: expiresAt}
	})
	ownerEntry.recordLocalUnsynced(scopeHash, now, expiresAt, homeMode)

	if homeMode {
		if errClient != nil {
			log.Errorf("home kv best-effort antigravity signature ownership set failed prefix=cpa:ag:sigown:*: %v", errClient)
			return
		}
		ctx := context.Background()
		sigHashHex := hex.EncodeToString(sigHash[:])
		scopedKey := antigravitySignatureScopedKVKey(scopeHash, sigHashHex)
		if _, errSet := client.KVSet(ctx, scopedKey, []byte("1"), homekv.KVSetOptions{EX: SignatureCacheTTL}); errSet != nil {
			log.Errorf("home kv best-effort antigravity signature scoped ownership set failed prefix=cpa:ag:sigown:*: %v", errSet)
		} else {
			scopedEntry.markSynced(expiresAt)
		}
		ownerKey := antigravitySignatureOwnerKVKey(sigHashHex)
		written, errOwnerSet := client.KVSet(ctx, ownerKey, []byte(scopeHash), homekv.KVSetOptions{EX: SignatureCacheTTL, NX: true})
		if errOwnerSet != nil {
			log.Errorf("home kv best-effort antigravity signature owner set failed prefix=cpa:ag:sigown:*: %v", errOwnerSet)
		} else if written {
			ownerEntry.markSynced(scopeHash, expiresAt)
		} else {
			if refreshed, errExpire := client.KVExpire(ctx, ownerKey, SignatureCacheTTL); errExpire != nil {
				log.Errorf("home kv best-effort antigravity signature owner expire failed prefix=cpa:ag:sigown:*: %v", errExpire)
			} else if refreshed {
				ownerEntry.refreshSyncedIfPresent(expiresAt)
			}
		}
	}
}

func refreshAntigravityOwnershipHomeKVOnScopedHit(ctx context.Context, client signatureKVClient, scopeHash, scopedKey, ownerKey string) (ownerSynced bool, restoredOwnerHash string) {
	if _, errExpire := client.KVExpire(ctx, scopedKey, SignatureCacheTTL); errExpire != nil {
		log.Errorf("home kv best-effort antigravity signature scoped ownership expire failed prefix=cpa:ag:sigown:*: %v", errExpire)
	}
	if refreshedOwner, errOwnerExpire := client.KVExpire(ctx, ownerKey, SignatureCacheTTL); errOwnerExpire != nil {
		log.Errorf("home kv best-effort antigravity signature owner expire failed prefix=cpa:ag:sigown:*: %v", errOwnerExpire)
	} else if refreshedOwner {
		return true, ""
	} else {
		written, errRestore := client.KVSet(ctx, ownerKey, []byte(scopeHash), homekv.KVSetOptions{EX: SignatureCacheTTL, NX: true})
		if errRestore != nil {
			log.Errorf("home kv best-effort antigravity signature owner restore failed prefix=cpa:ag:sigown:*: %v", errRestore)
		} else if written {
			return true, scopeHash
		}
	}
	return false, ""
}

func refreshAntigravityOwnershipHomeKVOnOwnerHit(ctx context.Context, client signatureKVClient, ownerScopeHash, ownerKey, sigHashHex string, restoreScoped bool) (scopedSynced bool) {
	if _, errExpire := client.KVExpire(ctx, ownerKey, SignatureCacheTTL); errExpire != nil {
		log.Errorf("home kv best-effort antigravity signature owner expire failed prefix=cpa:ag:sigown:*: %v", errExpire)
	}
	ownerScopedKey := antigravitySignatureScopedKVKey(ownerScopeHash, sigHashHex)
	if restoreScoped {
		if _, errSet := client.KVSet(ctx, ownerScopedKey, []byte("1"), homekv.KVSetOptions{EX: SignatureCacheTTL}); errSet != nil {
			log.Errorf("home kv best-effort antigravity signature scoped ownership restore failed prefix=cpa:ag:sigown:*: %v", errSet)
			return false
		}
		return true
	}
	refreshedScoped, errScopedExpire := client.KVExpire(ctx, ownerScopedKey, SignatureCacheTTL)
	if errScopedExpire != nil {
		log.Errorf("home kv best-effort antigravity signature scoped ownership expire failed prefix=cpa:ag:sigown:*: %v", errScopedExpire)
		return false
	}
	return refreshedScoped
}

func backfillAntigravityScopedKV(ctx context.Context, client signatureKVClient, scopedKey string, entry *antigravitySignatureScopedEntry) bool {
	if entry == nil {
		return false
	}
	synced, expiresAt, _ := entry.snapshot()
	if synced {
		return false
	}
	now := antigravitySignatureOwnershipNow()
	if !now.Before(expiresAt) {
		return false
	}
	remaining := expiresAt.Sub(now).Truncate(time.Millisecond)
	if remaining < time.Millisecond {
		return true
	}
	// Use PX for exact millisecond remaining TTL and NX so a stale local entry
	// never overwrites or shortens a newer remote scoped lease.
	if _, errSet := client.KVSet(ctx, scopedKey, []byte("1"), homekv.KVSetOptions{PX: remaining, NX: true}); errSet != nil {
		log.Errorf("home kv best-effort antigravity signature scoped ownership backfill failed prefix=cpa:ag:sigown:*: %v", errSet)
	} else {
		entry.markSynced(expiresAt)
	}
	return true
}

func backfillAntigravityOwnerKV(ctx context.Context, client signatureKVClient, ownerKey string, entry *antigravitySignatureOwnerEntry) (string, bool) {
	if entry == nil {
		return "", false
	}
	ownerHash, synced, expiresAt, _ := entry.snapshot()
	if ownerHash == "" || synced {
		return "", false
	}
	now := antigravitySignatureOwnershipNow()
	if !now.Before(expiresAt) {
		return "", false
	}
	remaining := expiresAt.Sub(now).Truncate(time.Millisecond)
	if remaining < time.Millisecond {
		return ownerHash, true
	}
	written, errSet := client.KVSet(ctx, ownerKey, []byte(ownerHash), homekv.KVSetOptions{PX: remaining, NX: true})
	if errSet != nil {
		log.Errorf("home kv best-effort antigravity signature owner backfill failed prefix=cpa:ag:sigown:*: %v", errSet)
		return ownerHash, true
	}
	if written {
		entry.markSynced(ownerHash, expiresAt)
		return ownerHash, true
	}
	// NX conflict: a remote owner already exists in Home KV. Adopt it without shortening its remote TTL.
	if rawRemoteOwner, found, errRemoteGet := client.KVGet(ctx, ownerKey); errRemoteGet != nil {
		log.Errorf("home kv best-effort antigravity signature owner adopt after NX conflict failed prefix=cpa:ag:sigown:*: %v", errRemoteGet)
	} else if found {
		if remoteOwner := strings.TrimSpace(string(rawRemoteOwner)); remoteOwner != "" {
			entry.markSynced(remoteOwner, expiresAt)
			return remoteOwner, true
		}
	}
	return ownerHash, true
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
	sigHash := sha256.Sum256([]byte(sig))
	scopeHash := homekv.HashKeyPart(scope)
	key := antigravitySignatureOwnershipKey{
		scopeHash: scopeHash,
		sigHash:   sigHash,
	}
	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	owners := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()
	localScopedEntry, hasLocalScoped := store.Get(key)
	localOwnerEntry, hasLocalOwner := owners.Get(sigHash)

	client, homeMode, errClient := currentSignatureKVClient()
	if !homeMode {
		return hasLocalScoped && localScopedEntry != nil
	}

	localOwnedHome := func() bool {
		now := antigravitySignatureOwnershipNow()
		if hasLocalScoped && localScopedEntry.isLiveAt(now) {
			return true
		}
		return hasLocalOwner && localOwnerEntry.liveOwnerAt(now) == scopeHash
	}

	if errClient != nil {
		log.Errorf("home kv best-effort antigravity signature ownership get failed prefix=cpa:ag:sigown:*: %v", errClient)
		return localOwnedHome()
	}
	ctx := context.Background()
	sigHashHex := hex.EncodeToString(sigHash[:])
	scopedKey := antigravitySignatureScopedKVKey(scopeHash, sigHashHex)
	ownerKey := antigravitySignatureOwnerKVKey(sigHashHex)

	var scopedGenBeforeGet uint64
	if hasLocalScoped && localScopedEntry != nil {
		_, _, scopedGenBeforeGet = localScopedEntry.snapshot()
	}
	if _, found, errGet := client.KVGet(ctx, scopedKey); errGet != nil {
		log.Errorf("home kv best-effort antigravity signature scoped ownership get failed prefix=cpa:ag:sigown:*: %v", errGet)
		return localOwnedHome()
	} else if found {
		refreshedExpiry := antigravitySignatureOwnershipNow().Add(SignatureCacheTTL)
		ownerSynced, restoredOwnerHash := refreshAntigravityOwnershipHomeKVOnScopedHit(ctx, client, scopeHash, scopedKey, ownerKey)
		hydratedScoped := store.GetOrAdd(key, func() *antigravitySignatureScopedEntry {
			return &antigravitySignatureScopedEntry{syncedToKV: true, expiresAt: refreshedExpiry}
		})
		hydratedScoped.markSynced(refreshedExpiry)
		if restoredOwnerHash != "" {
			hydratedOwner := owners.GetOrAdd(sigHash, func() *antigravitySignatureOwnerEntry {
				return &antigravitySignatureOwnerEntry{ownerHash: restoredOwnerHash, syncedToKV: true, expiresAt: refreshedExpiry}
			})
			hydratedOwner.markSynced(restoredOwnerHash, refreshedExpiry)
		} else if ownerSynced && hasLocalOwner {
			localOwnerEntry.refreshSyncedIfPresent(refreshedExpiry)
		}
		return true
	}
	if hasLocalScoped && backfillAntigravityScopedKV(ctx, client, scopedKey, localScopedEntry) {
		if hasLocalOwner {
			_, _ = backfillAntigravityOwnerKV(ctx, client, ownerKey, localOwnerEntry)
		}
		return true
	}
	if hasLocalScoped {
		localScopedEntry.invalidateIfUnchanged(scopedGenBeforeGet)
	}

	var ownerGenBeforeGet uint64
	if hasLocalOwner && localOwnerEntry != nil {
		_, _, _, ownerGenBeforeGet = localOwnerEntry.snapshot()
	}
	if rawOwner, found, errOwnerGet := client.KVGet(ctx, ownerKey); errOwnerGet != nil {
		log.Errorf("home kv best-effort antigravity signature owner get failed prefix=cpa:ag:sigown:*: %v", errOwnerGet)
		return localOwnedHome()
	} else if found {
		kvOwner := strings.TrimSpace(string(rawOwner))
		if kvOwner != "" {
			refreshedExpiry := antigravitySignatureOwnershipNow().Add(SignatureCacheTTL)
			scopedSynced := refreshAntigravityOwnershipHomeKVOnOwnerHit(ctx, client, kvOwner, ownerKey, sigHashHex, kvOwner == scopeHash)
			hydratedScoped := store.GetOrAdd(antigravitySignatureOwnershipKey{scopeHash: kvOwner, sigHash: sigHash}, func() *antigravitySignatureScopedEntry {
				return &antigravitySignatureScopedEntry{syncedToKV: scopedSynced, expiresAt: refreshedExpiry}
			})
			if scopedSynced {
				hydratedScoped.markSynced(refreshedExpiry)
			} else {
				hydratedScoped.markLocalUnsynced(refreshedExpiry)
			}
			hydratedOwner := owners.GetOrAdd(sigHash, func() *antigravitySignatureOwnerEntry {
				return &antigravitySignatureOwnerEntry{ownerHash: kvOwner, syncedToKV: true, expiresAt: refreshedExpiry}
			})
			hydratedOwner.markSynced(kvOwner, refreshedExpiry)
			return kvOwner == scopeHash
		}
	}
	if hasLocalOwner {
		if ownerHash, okBackfill := backfillAntigravityOwnerKV(ctx, client, ownerKey, localOwnerEntry); okBackfill {
			return ownerHash == scopeHash
		}
		localOwnerEntry.invalidateIfUnchanged(ownerGenBeforeGet)
	}
	return false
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
	currentScopeHash := homekv.HashKeyPart(currentScope)
	currentKey := antigravitySignatureOwnershipKey{scopeHash: currentScopeHash, sigHash: sigHash}
	antigravitySignatureOwnershipMu.RLock()
	store := antigravitySignatureOwnership
	owners := antigravitySignatureOwners
	antigravitySignatureOwnershipMu.RUnlock()
	localScopedEntry, hasLocalScoped := store.Get(currentKey)
	localOwnerEntry, hasLocalOwner := owners.Get(sigHash)

	client, homeMode, errClient := currentSignatureKVClient()
	if !homeMode {
		localOwned := hasLocalScoped && localScopedEntry != nil
		localOwnerHash := ""
		if hasLocalOwner && localOwnerEntry != nil {
			localOwnerHash, _, _, _ = localOwnerEntry.snapshot()
		}
		return !localOwned && localOwnerHash != "" && localOwnerHash != currentScopeHash
	}

	localForeignHome := func() bool {
		now := antigravitySignatureOwnershipNow()
		if hasLocalScoped && localScopedEntry.isLiveAt(now) {
			return false
		}
		if !hasLocalOwner {
			return false
		}
		liveOwnerHash := localOwnerEntry.liveOwnerAt(now)
		return liveOwnerHash != "" && liveOwnerHash != currentScopeHash
	}

	if errClient != nil {
		log.Errorf("home kv best-effort antigravity signature foreign check failed prefix=cpa:ag:sigown:*: %v", errClient)
		return localForeignHome()
	}
	kvCtx := ctx
	if kvCtx == nil {
		kvCtx = context.Background()
	}
	sigHashHex := hex.EncodeToString(sigHash[:])
	scopedKey := antigravitySignatureScopedKVKey(currentScopeHash, sigHashHex)
	ownerKey := antigravitySignatureOwnerKVKey(sigHashHex)

	var scopedGenBeforeGet uint64
	if hasLocalScoped && localScopedEntry != nil {
		_, _, scopedGenBeforeGet = localScopedEntry.snapshot()
	}
	if _, found, errGet := client.KVGet(kvCtx, scopedKey); errGet != nil {
		log.Errorf("home kv best-effort antigravity signature scoped foreign check failed prefix=cpa:ag:sigown:*: %v", errGet)
		return localForeignHome()
	} else if found {
		refreshedExpiry := antigravitySignatureOwnershipNow().Add(SignatureCacheTTL)
		ownerSynced, restoredOwnerHash := refreshAntigravityOwnershipHomeKVOnScopedHit(kvCtx, client, currentScopeHash, scopedKey, ownerKey)
		hydratedScoped := store.GetOrAdd(currentKey, func() *antigravitySignatureScopedEntry {
			return &antigravitySignatureScopedEntry{syncedToKV: true, expiresAt: refreshedExpiry}
		})
		hydratedScoped.markSynced(refreshedExpiry)
		if restoredOwnerHash != "" {
			hydratedOwner := owners.GetOrAdd(sigHash, func() *antigravitySignatureOwnerEntry {
				return &antigravitySignatureOwnerEntry{ownerHash: restoredOwnerHash, syncedToKV: true, expiresAt: refreshedExpiry}
			})
			hydratedOwner.markSynced(restoredOwnerHash, refreshedExpiry)
		} else if ownerSynced && hasLocalOwner {
			localOwnerEntry.refreshSyncedIfPresent(refreshedExpiry)
		}
		return false
	}
	if hasLocalScoped && backfillAntigravityScopedKV(kvCtx, client, scopedKey, localScopedEntry) {
		if hasLocalOwner {
			_, _ = backfillAntigravityOwnerKV(kvCtx, client, ownerKey, localOwnerEntry)
		}
		return false
	}
	if hasLocalScoped {
		localScopedEntry.invalidateIfUnchanged(scopedGenBeforeGet)
	}

	var ownerGenBeforeGet uint64
	if hasLocalOwner && localOwnerEntry != nil {
		_, _, _, ownerGenBeforeGet = localOwnerEntry.snapshot()
	}
	if rawOwner, found, errOwnerGet := client.KVGet(kvCtx, ownerKey); errOwnerGet != nil {
		log.Errorf("home kv best-effort antigravity signature owner foreign check failed prefix=cpa:ag:sigown:*: %v", errOwnerGet)
		return localForeignHome()
	} else if found {
		kvOwner := strings.TrimSpace(string(rawOwner))
		if kvOwner != "" {
			refreshedExpiry := antigravitySignatureOwnershipNow().Add(SignatureCacheTTL)
			scopedSynced := refreshAntigravityOwnershipHomeKVOnOwnerHit(kvCtx, client, kvOwner, ownerKey, sigHashHex, kvOwner == currentScopeHash)
			hydratedScoped := store.GetOrAdd(antigravitySignatureOwnershipKey{scopeHash: kvOwner, sigHash: sigHash}, func() *antigravitySignatureScopedEntry {
				return &antigravitySignatureScopedEntry{syncedToKV: scopedSynced, expiresAt: refreshedExpiry}
			})
			if scopedSynced {
				hydratedScoped.markSynced(refreshedExpiry)
			} else {
				hydratedScoped.markLocalUnsynced(refreshedExpiry)
			}
			hydratedOwner := owners.GetOrAdd(sigHash, func() *antigravitySignatureOwnerEntry {
				return &antigravitySignatureOwnerEntry{ownerHash: kvOwner, syncedToKV: true, expiresAt: refreshedExpiry}
			})
			hydratedOwner.markSynced(kvOwner, refreshedExpiry)
			return kvOwner != currentScopeHash
		}
	}
	if hasLocalOwner {
		if ownerHash, okBackfill := backfillAntigravityOwnerKV(kvCtx, client, ownerKey, localOwnerEntry); okBackfill {
			if ownerScopedEntry, okOwnerScoped := store.Get(antigravitySignatureOwnershipKey{scopeHash: ownerHash, sigHash: sigHash}); okOwnerScoped {
				ownerScopedKey := antigravitySignatureScopedKVKey(ownerHash, sigHashHex)
				_ = backfillAntigravityScopedKV(kvCtx, client, ownerScopedKey, ownerScopedEntry)
			}
			return ownerHash != currentScopeHash
		}
		localOwnerEntry.invalidateIfUnchanged(ownerGenBeforeGet)
	}
	return false
}

// ClearAntigravityCredentialSignatures resets the in-memory credential signature
// ownership registry. Intended for tests.
func ClearAntigravityCredentialSignatures() {
	antigravitySignatureOwnershipMu.Lock()
	antigravitySignatureOwnership = NewBoundedLRU[antigravitySignatureOwnershipKey, *antigravitySignatureScopedEntry](antigravitySignatureOwnershipCapacity, nil)
	antigravitySignatureOwners = NewBoundedLRU[[32]byte, *antigravitySignatureOwnerEntry](antigravitySignatureOwnershipCapacity, nil)
	antigravitySignatureOwnershipMu.Unlock()
}

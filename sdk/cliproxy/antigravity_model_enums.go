package cliproxy

import (
	"context"
	"crypto/sha256"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const antigravityRemovedEpochMaxEntries = 4096

func (s *Service) antigravityManager() *coreauth.Manager {
	if s == nil {
		return nil
	}
	return s.coreManager
}

func (s *Service) antigravitySuppressionOwnerID() uint64 {
	if s == nil {
		return 0
	}
	if id := s.antigravitySuppressionOwner.Load(); id != 0 {
		return id
	}
	candidate := coreauth.NextAntigravitySuppressionOwnerID()
	if s.antigravitySuppressionOwner.CompareAndSwap(0, candidate) {
		return candidate
	}
	return s.antigravitySuppressionOwner.Load()
}

func (s *Service) antigravityManagerSuppressionID() uint64 {
	if s == nil || s.coreManager == nil {
		return 0
	}
	return s.coreManager.AntigravitySuppressionOwnerID()
}

func (s *Service) antigravityPublishedSnapshotLocked(authID string) (antigravityPublishedSnapshotRef, bool) {
	if s == nil || s.antigravitySnapshotsClosed || s.antigravityPublishedSnapshots == nil {
		return antigravityPublishedSnapshotRef{}, false
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return antigravityPublishedSnapshotRef{}, false
	}
	pub, ok := s.antigravityPublishedSnapshots[authID]
	return pub, ok
}

func (s *Service) setAntigravityPublishedSnapshotLocked(authID string, pub antigravityPublishedSnapshotRef) {
	if s == nil || s.antigravitySnapshotsClosed {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	prev := s.antigravityPublishedSnapshots[authID]
	wasSuppressed := prev.pendingKVClear && prev.pendingKVClearAICodeForce
	prevEpoch := prev.pendingKVClearRegistration
	prevRegID := prev.pendingKVClearRegistrationID
	nowSuppressed := pub.pendingKVClear && pub.pendingKVClearAICodeForce
	nowEpoch := pub.pendingKVClearRegistration
	nowRegID := pub.pendingKVClearRegistrationID
	if pub.isEmpty() {
		delete(s.antigravityPublishedSnapshots, authID)
	} else {
		if s.antigravityPublishedSnapshots == nil {
			s.antigravityPublishedSnapshots = make(map[string]antigravityPublishedSnapshotRef)
		}
		s.antigravityPublishedSnapshots[authID] = pub
	}
	if wasSuppressed && nowSuppressed && prevRegID != 0 && prevRegID == nowRegID && prevEpoch != 0 && nowEpoch >= prevEpoch {
		coreauth.AdvanceAntigravityAICodeMetadataSuppressedForManager(s.antigravitySuppressionOwnerID(), s.antigravityManagerSuppressionID(), nowEpoch, authID)
		return
	}
	if nowSuppressed {
		coreauth.SetAntigravityAICodeMetadataSuppressedForManager(s.antigravitySuppressionOwnerID(), s.antigravityManagerSuppressionID(), nowEpoch, authID, true)
	}
	if wasSuppressed && (!nowSuppressed || prevEpoch != nowEpoch) {
		coreauth.SetAntigravityAICodeMetadataSuppressedForManager(s.antigravitySuppressionOwnerID(), s.antigravityManagerSuppressionID(), prevEpoch, authID, false)
	}
}

type antigravityRemovedEpochEntry struct {
	removedEpoch       uint64
	disabledEpoch      uint64
	disabledGeneration uint64
	updatedAt          time.Time
}

type antigravityPublishedSnapshotStaleState struct {
	staleRegistry      bool
	staleKV            bool
	forceKVClear       bool
	forceAICodeKVClear bool
	pendingRevoke      bool
	pendingKVClear     bool
}

func (st antigravityPublishedSnapshotStaleState) anyStale() bool {
	return st.staleRegistry || st.staleKV || st.forceAICodeKVClear
}

type antigravityPublishedSnapshotRef struct {
	// KV model-enum snapshot publication state (updated only on confirmed KV snapshot presence/write).
	kvPublished      bool
	cacheKey         string
	revision         uint64
	routeFingerprint string
	grant            [sha256.Size]byte
	registration     uint64
	generation       uint64

	// GlobalModelRegistry catalog provenance (updated immediately when ReplaceClientModels succeeds with non-empty models).
	registered                 bool
	registeredCacheKey         string
	registeredRouteFingerprint string
	registeredRegistration     uint64
	registeredGeneration       uint64

	// Durable pending stale-route revocation state until ReplaceClientModels(..., nil) succeeds,
	// a valid catalog replaces it, or the auth is unregistered/removed.
	pendingRevoke             bool
	pendingRevokeCacheKey     string
	pendingRevokeRouteFP      string
	pendingRevokeRegistration uint64
	pendingRevokeGeneration   uint64

	// Durable pending stale-route KV snapshot clear state, independent of
	// GlobalModelRegistry revocation, until KV deletion succeeds, a newer valid
	// KV snapshot is published, or the auth is unregistered/removed.
	pendingKVClear               bool
	pendingKVClearForce          bool
	pendingKVClearAICodeForce    bool
	pendingKVClearCacheKey       string
	pendingKVClearRouteFP        string
	pendingKVClearRegistration   uint64
	pendingKVClearRegistrationID uint64
	pendingKVClearGeneration     uint64
}

func (r antigravityPublishedSnapshotRef) isEmpty() bool {
	return !r.kvPublished && !r.registered && !r.pendingRevoke && !r.pendingKVClear
}

func (r antigravityPublishedSnapshotRef) maxVersion() (uint64, uint64) {
	var bestEpoch, bestGen uint64
	consider := func(active bool, epoch, gen uint64) {
		if !active || epoch == 0 {
			return
		}
		if epoch > bestEpoch || (epoch == bestEpoch && gen > bestGen) {
			bestEpoch = epoch
			bestGen = gen
		}
	}
	consider(r.kvPublished, r.registration, r.generation)
	consider(r.registered, r.registeredRegistration, r.registeredGeneration)
	consider(r.pendingRevoke, r.pendingRevokeRegistration, r.pendingRevokeGeneration)
	consider(r.pendingKVClear, r.pendingKVClearRegistration, r.pendingKVClearGeneration)
	return bestEpoch, bestGen
}

func antigravitySnapshotVersionBefore(epochA, genA, epochB, genB uint64) bool {
	if epochA == 0 || epochB == 0 {
		return false
	}
	if epochA != epochB {
		return epochA < epochB
	}
	return genA > 0 && genB > 0 && genA < genB
}

func antigravityEntryAtOrBeforeVersion(entryEpoch, entryGen, boundEpoch, boundGen uint64) bool {
	if boundEpoch == 0 || entryEpoch == 0 {
		return true
	}
	if entryEpoch != boundEpoch {
		return entryEpoch < boundEpoch
	}
	return boundGen == 0 || entryGen == 0 || entryGen <= boundGen
}

func (r *antigravityPublishedSnapshotRef) clearKV() {
	r.kvPublished = false
	r.cacheKey = ""
	r.revision = 0
	r.routeFingerprint = ""
	r.grant = [sha256.Size]byte{}
	r.registration = 0
	r.generation = 0
}

func (r *antigravityPublishedSnapshotRef) clearRegistered() {
	r.registered = false
	r.registeredCacheKey = ""
	r.registeredRouteFingerprint = ""
	r.registeredRegistration = 0
	r.registeredGeneration = 0
}

func (r *antigravityPublishedSnapshotRef) clearPendingRevoke() {
	r.pendingRevoke = false
	r.pendingRevokeCacheKey = ""
	r.pendingRevokeRouteFP = ""
	r.pendingRevokeRegistration = 0
	r.pendingRevokeGeneration = 0
}

func (r *antigravityPublishedSnapshotRef) clearPendingKVClear() {
	r.pendingKVClear = false
	r.pendingKVClearForce = false
	r.pendingKVClearAICodeForce = false
	r.pendingKVClearCacheKey = ""
	r.pendingKVClearRouteFP = ""
	r.pendingKVClearRegistration = 0
	r.pendingKVClearRegistrationID = 0
	r.pendingKVClearGeneration = 0
}

func (s *Service) pruneAntigravityRemovedEpochsLocked(now time.Time) {
	if s == nil || len(s.antigravityRemovedEpochs) <= antigravityRemovedEpochMaxEntries {
		return
	}
	for k, entry := range s.antigravityRemovedEpochs {
		if now.Sub(entry.updatedAt) > 2*antigravityCapabilityCacheTTL {
			delete(s.antigravityRemovedEpochs, k)
		}
	}
	for len(s.antigravityRemovedEpochs) > antigravityRemovedEpochMaxEntries {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, entry := range s.antigravityRemovedEpochs {
			if first || entry.updatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = entry.updatedAt
				first = false
			}
		}
		if first {
			break
		}
		delete(s.antigravityRemovedEpochs, oldestKey)
	}
}

func (s *Service) recordAntigravityRemovedEpochLocked(authID string, removedEpoch uint64, now time.Time) {
	if s == nil || s.antigravitySnapshotsClosed {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" || removedEpoch == 0 {
		return
	}
	if s.antigravityRemovedEpochs == nil {
		s.antigravityRemovedEpochs = make(map[string]antigravityRemovedEpochEntry)
	}
	entry := s.antigravityRemovedEpochs[authID]
	if removedEpoch >= entry.removedEpoch {
		entry.removedEpoch = removedEpoch
	}
	if entry.disabledEpoch <= removedEpoch {
		entry.disabledEpoch = 0
		entry.disabledGeneration = 0
	}
	entry.updatedAt = now
	s.antigravityRemovedEpochs[authID] = entry
	s.pruneAntigravityRemovedEpochsLocked(now)
}

func (s *Service) recordAntigravityDisabledEpochLocked(authID string, disabledEpoch, disabledGeneration uint64, now time.Time) {
	if s == nil || s.antigravitySnapshotsClosed {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" || disabledEpoch == 0 || disabledGeneration == 0 {
		return
	}
	if s.antigravityRemovedEpochs == nil {
		s.antigravityRemovedEpochs = make(map[string]antigravityRemovedEpochEntry)
	}
	entry := s.antigravityRemovedEpochs[authID]
	if disabledEpoch <= entry.removedEpoch {
		return
	}
	if disabledEpoch > entry.disabledEpoch || (disabledEpoch == entry.disabledEpoch && disabledGeneration > entry.disabledGeneration) {
		entry.disabledEpoch = disabledEpoch
		entry.disabledGeneration = disabledGeneration
	}
	entry.updatedAt = now
	s.antigravityRemovedEpochs[authID] = entry
	s.pruneAntigravityRemovedEpochsLocked(now)
}

// antigravityRegistrationFencedLocked reports whether writes for authID at
// (authRegistration, authGeneration) are fenced because this Service has shut
// down, by an already-recorded removal or disable lower bound, or superseded
// by a newer (RegistrationEpoch, Generation) tracked on this Service.
//
// Within the same RegistrationEpoch, the disabled Generation lower bound is
// intentionally preserved across re-enablement so delayed pre-disable tasks
// waking up after a newer Generation publishes remain fenced out. Only when
// RegistrationEpoch itself strictly advances (or GC/Shutdown reclaims the entry)
// is an obsolete previous-epoch fence pruned.
func (s *Service) antigravityRegistrationFencedLocked(authID string, authRegistration, authGeneration uint64) bool {
	if s == nil || s.antigravitySnapshotsClosed {
		return true
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return true
	}
	if pub, hasPub := s.antigravityPublishedSnapshots[authID]; hasPub && authRegistration > 0 {
		maxEpoch, maxGen := pub.maxVersion()
		if antigravitySnapshotVersionBefore(authRegistration, authGeneration, maxEpoch, maxGen) {
			return true
		}
	}
	fence, hasFence := s.antigravityRemovedEpochs[authID]
	if !hasFence || authRegistration == 0 {
		return false
	}
	changed := false
	if fence.removedEpoch > 0 {
		if authRegistration <= fence.removedEpoch {
			return true
		}
		fence.removedEpoch = 0
		changed = true
	}
	if fence.disabledEpoch > 0 {
		if authRegistration < fence.disabledEpoch {
			return true
		}
		if authRegistration == fence.disabledEpoch {
			if authGeneration == 0 || authGeneration <= fence.disabledGeneration {
				return true
			}
			// Keep disabledEpoch/disabledGeneration intact as the monotonic lower
			// bound for this RegistrationEpoch so older generations stay fenced.
		} else {
			fence.disabledEpoch = 0
			fence.disabledGeneration = 0
			changed = true
		}
	}
	if changed {
		if fence.removedEpoch == 0 && fence.disabledEpoch == 0 {
			delete(s.antigravityRemovedEpochs, authID)
		} else {
			s.antigravityRemovedEpochs[authID] = fence
		}
	}
	return false
}

// clearAntigravityPublishedSnapshotForAuth reclaims tracked registry/revocation
// (and optionally KV snapshot / pending KV clear) provenance for authID when a
// client is unregistered or removed. When expectedRegistration > 0, entries
// belonging to a newer registration epoch are preserved, and when removeAll is
// true a monotonic removal fence is recorded to prevent in-flight stale clears
// from resurrecting pending state after unregistration.
func (s *Service) clearAntigravityPublishedSnapshotForAuth(authID string, expectedRegistration uint64, removeAll bool) {
	if s == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	if s.antigravitySnapshotsClosed {
		return
	}
	pub, exists := s.antigravityPublishedSnapshots[authID]
	pubMaxReg, _ := pub.maxVersion()
	if exists {
		matchesEpoch := func(entryRegistration uint64) bool {
			return expectedRegistration == 0 || entryRegistration == 0 || entryRegistration <= expectedRegistration
		}
		if pub.registered && matchesEpoch(pub.registeredRegistration) {
			pub.clearRegistered()
		}
		if pub.pendingRevoke && matchesEpoch(pub.pendingRevokeRegistration) {
			pub.clearPendingRevoke()
		}
		if removeAll && pub.kvPublished && matchesEpoch(pub.registration) {
			pub.clearKV()
		}
		if removeAll && pub.pendingKVClear && matchesEpoch(pub.pendingKVClearRegistration) {
			pub.clearPendingKVClear()
		}
		s.setAntigravityPublishedSnapshotLocked(authID, pub)
	}
	if removeAll {
		fenceEpoch := expectedRegistration
		if fenceEpoch == 0 && exists {
			fenceEpoch = pubMaxReg
		}
		if fenceEpoch > 0 {
			s.recordAntigravityRemovedEpochLocked(authID, fenceEpoch, antigravityNowFunc())
		}
	}
}

// clearAntigravityPublishedSnapshotForDisabledAuth reclaims tracked provenance
// for a disabled auth and records a generation-scoped disable fence so in-flight
// work from <= disabledGeneration cannot resurrect pending state while still
// allowing re-enablement at a newer Generation on the same RegistrationEpoch.
func (s *Service) clearAntigravityPublishedSnapshotForDisabledAuth(authID string, expectedRegistration, disabledGeneration uint64) {
	if s == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	if s.antigravitySnapshotsClosed {
		return
	}
	if pub, exists := s.antigravityPublishedSnapshots[authID]; exists {
		matchesVersion := func(entryRegistration, entryGeneration uint64) bool {
			return antigravityEntryAtOrBeforeVersion(entryRegistration, entryGeneration, expectedRegistration, disabledGeneration)
		}
		if pub.registered && matchesVersion(pub.registeredRegistration, pub.registeredGeneration) {
			pub.clearRegistered()
		}
		if pub.pendingRevoke && matchesVersion(pub.pendingRevokeRegistration, pub.pendingRevokeGeneration) {
			pub.clearPendingRevoke()
		}
		if pub.kvPublished && matchesVersion(pub.registration, pub.generation) {
			pub.clearKV()
		}
		if pub.pendingKVClear && matchesVersion(pub.pendingKVClearRegistration, pub.pendingKVClearGeneration) {
			pub.clearPendingKVClear()
		}
		s.setAntigravityPublishedSnapshotLocked(authID, pub)
	}
	if expectedRegistration > 0 && disabledGeneration > 0 {
		s.recordAntigravityDisabledEpochLocked(authID, expectedRegistration, disabledGeneration, antigravityNowFunc())
	}
}

// shutdownAntigravitySnapshotTracking reclaims all published snapshot tracking
// and removal/disable fence entries owned by this Service and marks tracking
// closed so late in-flight workers completing after Shutdown cannot re-insert
// any entries.
func (s *Service) shutdownAntigravitySnapshotTracking() {
	if s == nil {
		return
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	if ownerID := s.antigravitySuppressionOwner.Load(); ownerID != 0 {
		coreauth.ClearAntigravityAICodeMetadataSuppressedOwner(ownerID)
	}
	s.antigravitySnapshotsClosed = true
	s.antigravityPublishedSnapshots = nil
	s.antigravityRemovedEpochs = nil
}

func antigravityPublishedSnapshotStaleStateForRef(pub antigravityPublishedSnapshotRef, hasPub bool, cacheKey, snapshotRouteFP string) antigravityPublishedSnapshotStaleState {
	if !hasPub {
		return antigravityPublishedSnapshotStaleState{}
	}
	var st antigravityPublishedSnapshotStaleState
	if pub.pendingRevoke {
		st.pendingRevoke = true
		st.staleRegistry = true
	}
	if pub.pendingKVClear {
		st.pendingKVClear = true
		st.staleKV = true
		if pub.pendingKVClearForce || (pub.pendingKVClearCacheKey != "" && cacheKey != "" && pub.pendingKVClearCacheKey != cacheKey) {
			st.forceKVClear = true
		}
		if pub.pendingKVClearAICodeForce {
			st.forceAICodeKVClear = true
		}
	}
	if pub.registered {
		regKeyMismatch := pub.registeredCacheKey != "" && cacheKey != "" && pub.registeredCacheKey != cacheKey
		regFPMismatch := snapshotRouteFP != "" && pub.registeredRouteFingerprint != "" && pub.registeredRouteFingerprint != snapshotRouteFP
		if regKeyMismatch || regFPMismatch {
			st.staleRegistry = true
			st.staleKV = true
			if regKeyMismatch {
				st.forceKVClear = true
			}
		}
	}
	if pub.kvPublished {
		kvKeyMismatch := pub.cacheKey != "" && cacheKey != "" && pub.cacheKey != cacheKey
		kvFPMismatch := snapshotRouteFP != "" && pub.routeFingerprint != "" && pub.routeFingerprint != snapshotRouteFP
		if kvKeyMismatch || kvFPMismatch {
			st.staleKV = true
			if kvKeyMismatch {
				st.forceKVClear = true
			}
			if !pub.registered && !pub.pendingKVClear {
				st.staleRegistry = true
			}
		}
	}
	return st
}

func (s *Service) antigravityPublishedSnapshotStaleStateLocked(authID, cacheKey, snapshotRouteFP string) antigravityPublishedSnapshotStaleState {
	pub, hasPub := s.antigravityPublishedSnapshotLocked(authID)
	return antigravityPublishedSnapshotStaleStateForRef(pub, hasPub, cacheKey, snapshotRouteFP)
}

func (s *Service) antigravityPublishedSnapshotStaleForRouteLocked(authID, cacheKey, snapshotRouteFP string) bool {
	return s.antigravityPublishedSnapshotStaleStateLocked(authID, cacheKey, snapshotRouteFP).anyStale()
}

func (s *Service) hasPendingAICodeKVClearLocked(auth *coreauth.Auth) bool {
	if s == nil || auth == nil {
		return false
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return false
	}
	pub, ok := s.antigravityPublishedSnapshotLocked(authID)
	if !ok || !pub.pendingKVClear || !pub.pendingKVClearAICodeForce {
		return false
	}
	if auth.RegistrationEpoch != 0 && pub.pendingKVClearRegistration != 0 && pub.pendingKVClearRegistration != auth.RegistrationEpoch {
		liveRegID := auth.AntigravityEnumRegistrationID()
		if pub.pendingKVClearRegistrationID == 0 || liveRegID == 0 || liveRegID != pub.pendingKVClearRegistrationID {
			return false
		}
	}
	return true
}

func (s *Service) hasPendingAICodeKVClear(auth *coreauth.Auth) bool {
	if s == nil || auth == nil || strings.TrimSpace(auth.ID) == "" {
		return false
	}
	antigravityCapabilityMu.RLock()
	defer antigravityCapabilityMu.RUnlock()
	return s.hasPendingAICodeKVClearLocked(auth)
}

func antigravityProbeRefreshGrant(auth *coreauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	for _, key := range []string{"refresh_token", "refreshToken"} {
		if grant, _ := auth.Metadata[key].(string); strings.TrimSpace(grant) != "" {
			return strings.TrimSpace(grant)
		}
	}
	return ""
}

func antigravityModelEnumGrant(auth *coreauth.Auth) [sha256.Size]byte {
	return sha256.Sum256([]byte(coreauth.AntigravityAuthGrantFingerprint(auth)))
}

func (s *Service) antigravitySnapshotNeedsPublishLocked(auth *coreauth.Auth, cacheKey string, entry antigravityCapabilityCacheEntry, expectedRouteFP string) bool {
	if s == nil || s.antigravitySnapshotsClosed || auth == nil || entry.snapshotEnums == nil || entry.hints.revision == 0 {
		return false
	}
	if !entry.snapshotPublished {
		return true
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return false
	}
	published, ok := s.antigravityPublishedSnapshotLocked(authID)
	if !ok || !published.kvPublished {
		return true
	}
	return published.pendingRevoke ||
		published.pendingKVClear ||
		published.cacheKey != cacheKey ||
		published.revision != entry.hints.revision ||
		published.routeFingerprint != expectedRouteFP ||
		published.grant != antigravityModelEnumGrant(auth) ||
		published.registration != auth.RegistrationEpoch
}

func (s *Service) antigravitySeededSnapshotStaleLocked(auth *coreauth.Auth, entry antigravityCapabilityCacheEntry, expectedRouteFP string) bool {
	if s == nil || s.antigravitySnapshotsClosed || auth == nil || auth.ID == "" || entry.snapshotEnums != nil || entry.hints.ModelIDs == nil {
		return false
	}
	published, ok := s.antigravityPublishedSnapshotLocked(auth.ID)
	if !ok {
		return false
	}
	if published.pendingRevoke || published.pendingKVClear {
		return true
	}
	if !published.kvPublished {
		return false
	}
	return published.routeFingerprint != expectedRouteFP ||
		published.grant != antigravityModelEnumGrant(auth) ||
		published.registration != auth.RegistrationEpoch
}

func (s *Service) checkSeededAntigravityModelEnums(ctx context.Context, auth *coreauth.Auth) {
	if auth == nil {
		return
	}
	key := s.antigravityCapabilityKey(auth)
	expectedRouteFP := s.antigravitySnapshotRouteFingerprint(auth)
	grant := antigravityModelEnumGrant(auth)
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	needsCheck := entry.checkSeededEnums || s.antigravitySeededSnapshotStaleLocked(auth, entry, expectedRouteFP)
	antigravityCapabilityMu.RUnlock()
	if !needsCheck {
		return
	}
	missing, errCheck := coreauth.AntigravityModelEnumSnapshotMissing(ctx, auth)
	if errCheck != nil {
		return
	}
	var snapCaps coreauth.AntigravityModelCatalogCapabilities
	var okCaps bool
	if !missing {
		if snapMeta, okSnap := s.lookupExistingAICodeMetadata(ctx, auth); okSnap &&
			snapMeta.RouteFingerprint != "" && snapMeta.RouteFingerprint != expectedRouteFP {
			missing = true
		} else {
			snapCaps, okCaps = s.lookupExistingModelCapabilities(ctx, auth)
		}
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current := antigravityCapabilityCache[key]
	if current.hints.revision == entry.hints.revision {
		current.checkSeededEnums = false
		if !missing && okCaps && !snapCaps.IsEmpty() {
			mergeAntigravityCatalogCapabilitiesIntoHints(&current.hints, snapCaps)
			current.snapshotCapabilities = buildCoreModelCatalogCapabilities(current.hints)
		}
		authID := strings.TrimSpace(auth.ID)
		if missing {
			current.expiresAt = antigravityNowFunc()
			if authID != "" {
				if pub, hasPub := s.antigravityPublishedSnapshotLocked(authID); hasPub && pub.kvPublished {
					pub.clearKV()
					s.setAntigravityPublishedSnapshotLocked(authID, pub)
				}
			}
		} else if authID != "" && !s.antigravityRegistrationFencedLocked(authID, auth.RegistrationEpoch, auth.Generation) {
			pub, _ := s.antigravityPublishedSnapshotLocked(authID)
			if pub.pendingKVClear {
				// Do not adopt an unverified KV snapshot while a stale KV clear is still pending.
				current.expiresAt = antigravityNowFunc()
			} else {
				pub.kvPublished = true
				pub.cacheKey = key
				pub.revision = current.hints.revision
				pub.routeFingerprint = expectedRouteFP
				pub.grant = grant
				pub.registration = auth.RegistrationEpoch
				pub.generation = auth.Generation
				s.setAntigravityPublishedSnapshotLocked(authID, pub)
			}
		}
		antigravityCapabilityCache[key] = current
	}
}

func (s *Service) publishAntigravityModelEnums(ctx context.Context, auth *coreauth.Auth, key string, revision uint64) {
	s.publishAntigravityModelEnumsWithResult(ctx, auth, key, revision)
}

// publishAntigravityModelEnumsWithResult persists the current snapshot to KV
// and reports true only when a KV write attempt failed.
func (s *Service) publishAntigravityModelEnumsWithResult(ctx context.Context, auth *coreauth.Auth, key string, revision uint64) bool {
	if auth == nil {
		return false
	}
	mgr := s.antigravityManager()
	if mgr != nil {
		current, exists := mgr.GetByID(auth.ID)
		if !exists || isAntigravityAuthDisabled(current) || s.antigravityCapabilityKey(current) != key {
			return false
		}
		auth = current
	}
	expectedRouteFP := s.antigravitySnapshotRouteFingerprint(auth)
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	needsPublish := entry.hints.revision == revision && s.antigravitySnapshotNeedsPublishLocked(auth, key, entry, expectedRouteFP)
	pendingAICodeKVClear := s.hasPendingAICodeKVClearLocked(auth)
	snapshotAICodeMeta := entry.snapshotAICodeMeta
	snapshotAICodeFresh := entry.snapshotAICodeFresh
	snapshotCapabilities := entry.snapshotCapabilities
	strippedForPendingClear := false
	if pendingAICodeKVClear && snapshotAICodeMeta != nil && !snapshotAICodeMeta.IsEmpty() && !snapshotAICodeFresh {
		// Never write inherited/unvalidated AICode metadata to KV while a forced
		// AICode KV clear is still pending.
		snapshotAICodeMeta = buildCoreAICodeCatalogMetadata(antigravityModelCapabilityHints{}, expectedRouteFP)
		strippedForPendingClear = true
	}
	antigravityCapabilityMu.RUnlock()
	if !needsPublish {
		return false
	}
	// Account refresh workers serialize publication per auth without holding
	// the shared capability lock during KV I/O. The regular scan retries misses.
	grant := antigravityModelEnumGrant(auth)
	grantChanged := grant != entry.snapshotEnumGrant
	if !grantChanged {
		store := coreauth.StoreAntigravityModelCatalogWithCapabilities
		if mgr != nil {
			store = mgr.StoreAntigravityModelCatalogWithCapabilities
		}
		if !store(ctx, auth, entry.snapshotEnums, entry.snapshotGroups, entry.snapshotThinkingWebSearch, entry.snapshotDeprecatedReroutes, entry.snapshotDeprecatedEnums, snapshotAICodeMeta, snapshotCapabilities) {
			antigravityCapabilityMu.Lock()
			current := antigravityCapabilityCache[key]
			if current.hints.revision == revision {
				if strippedForPendingClear {
					stripAntigravityAICodeMetadata(&current.hints)
					current.hints.aicodeFreshlyValidated = false
					current.hints.suppressAICodeMetadata = true
					current.snapshotAICodeMeta = snapshotAICodeMeta
					current.snapshotAICodeFresh = false
					antigravityCapabilityCache[key] = current
				}
				if current.hints.suppressAICodeMetadata {
					authID := strings.TrimSpace(auth.ID)
					if authID != "" && !s.antigravityRegistrationFencedLocked(authID, auth.RegistrationEpoch, auth.Generation) {
						pub, _ := s.antigravityPublishedSnapshotLocked(authID)
						pub.pendingKVClear = true
						pub.pendingKVClearForce = true
						pub.pendingKVClearAICodeForce = true
						pub.pendingKVClearCacheKey = key
						pub.pendingKVClearRouteFP = expectedRouteFP
						pub.pendingKVClearRegistration = auth.RegistrationEpoch
						pub.pendingKVClearRegistrationID = auth.AntigravityEnumRegistrationID()
						pub.pendingKVClearGeneration = auth.Generation
						s.setAntigravityPublishedSnapshotLocked(authID, pub)
					}
				}
			}
			antigravityCapabilityMu.Unlock()
			return true
		}
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current := antigravityCapabilityCache[key]
	if current.hints.revision == revision {
		if grantChanged {
			current.snapshotEnums = nil
			current.snapshotGroups = nil
			current.snapshotThinkingWebSearch = nil
			current.snapshotDeprecatedReroutes = nil
			current.snapshotDeprecatedEnums = nil
			current.snapshotCapabilities = nil
			current.snapshotAICodeMeta = nil
			current.snapshotAICodeFresh = false
			current.snapshotRouteFingerprint = ""
			current.snapshotPublished = false
			current.expiresAt = antigravityNowFunc()
		} else {
			if strippedForPendingClear {
				stripAntigravityAICodeMetadata(&current.hints)
				current.hints.aicodeFreshlyValidated = false
				current.hints.suppressAICodeMetadata = true
				current.snapshotAICodeMeta = snapshotAICodeMeta
				current.snapshotAICodeFresh = false
			}
			current.snapshotPublished = true
			authID := strings.TrimSpace(auth.ID)
			if authID != "" && !s.antigravityRegistrationFencedLocked(authID, auth.RegistrationEpoch, auth.Generation) {
				pub, _ := s.antigravityPublishedSnapshotLocked(authID)
				pub.kvPublished = true
				pub.cacheKey = key
				pub.revision = revision
				pub.routeFingerprint = expectedRouteFP
				pub.grant = grant
				pub.registration = auth.RegistrationEpoch
				pub.generation = auth.Generation
				snapshotAICodeEmpty := snapshotAICodeMeta == nil || snapshotAICodeMeta.IsEmpty()
				freshForPendingKey := snapshotAICodeFresh && (pub.pendingKVClearCacheKey == "" || pub.pendingKVClearCacheKey == key)
				if !pub.pendingKVClearAICodeForce || snapshotAICodeEmpty || freshForPendingKey {
					pub.clearPendingKVClear()
				}
				s.setAntigravityPublishedSnapshotLocked(authID, pub)
			}
		}
		antigravityCapabilityCache[key] = current
	}
	return false
}

package cliproxy

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

const (
	antigravityModelBaseURLDaily          = sdkauth.AntigravityModelBaseURLDaily
	antigravityModelsPath                 = sdkauth.AntigravityModelsPath
	antigravityPersistedHintsMetaKey      = sdkauth.AntigravityPersistedHintsMetaKey
	antigravityCapabilityCacheTTL         = registry.ModelsRefreshInterval
	antigravityCapabilityRetryBase        = time.Minute
	antigravityCapabilityRetryMax         = 30 * time.Minute
	antigravityAuthErrorRetryBase         = 5 * time.Minute
	antigravityForbiddenRetryBase         = 5 * time.Minute
	antigravityForbiddenRetryMax          = 60 * time.Minute
	antigravityRefreshScanInterval        = time.Minute
	antigravityFailureMaxCount            = uint8(5)
	antigravityAICodeScopeCooldown        = antigravity.AICodeScopeMissingCooldown
	antigravityAICodeTokenRefreshBuffer   = 5 * time.Minute
	antigravityAICodeTokenRequestTimeout  = 30 * time.Second
	antigravityAICodeProbeCacheCapacity   = 4096
	antigravityAICodeFlagUseFetchLicenses = coreauth.AntigravityAICodeFlagUseFetchLicenses
)

type antigravityProbeStatus = sdkauth.AntigravityProbeStatus

type antigravityModelCapabilityProbeResult struct {
	hints                antigravityModelCapabilityHints
	status               antigravityProbeStatus
	broadBearerAuthError bool
}

const (
	antigravityProbeStatusSuccess        = sdkauth.AntigravityProbeStatusSuccess
	antigravityProbeStatusAuthError      = sdkauth.AntigravityProbeStatusAuthError
	antigravityProbeStatusTransientError = sdkauth.AntigravityProbeStatusTransientError
	antigravityProbeStatusForbidden      = sdkauth.AntigravityProbeStatusForbidden
)

type antigravityCapabilityCacheEntry struct {
	hints                      antigravityModelCapabilityHints
	expiresAt                  time.Time
	lastUsed                   time.Time
	probeRevision              uint64
	appliedRevision            uint64
	appliedEpoch               uint64
	persistedRevision          uint64
	snapshotEnums              map[string]string
	snapshotGroups             map[string]map[string]int
	snapshotThinkingWebSearch  map[string]bool
	snapshotDeprecatedReroutes map[string]string
	snapshotDeprecatedEnums    map[string]string
	snapshotCapabilities       *coreauth.AntigravityModelCatalogCapabilities
	snapshotAICodeMeta         *coreauth.AntigravityAICodeCatalogMetadata
	snapshotAICodeFresh        bool
	snapshotEnumGrant          [sha256.Size]byte
	snapshotRouteFingerprint   string
	snapshotPublished          bool
	checkSeededEnums           bool
	pending                    bool
}

// Keep attempt history beyond nextRetry; deleting it at retry time would turn
// exponential backoff back into a fixed interval. Inactive histories expire with
// the same retention horizon as inactive successful catalogs.
type antigravityFailureState struct {
	failures    uint8
	lastFailure time.Time
	nextRetry   time.Time
	terminal    bool
	authID      string
}

type antigravityTerminalFailureRef struct {
	key         string
	authID      string
	lastFailure time.Time
}

type antigravityPublishedSnapshotGCCandidate struct {
	authID                       string
	generation                   uint64
	registeredGeneration         uint64
	pendingRevoke                bool
	pendingRevokeRegistration    uint64
	pendingRevokeGeneration      uint64
	pendingRevokeCacheKey        string
	pendingRevokeRouteFP         string
	pendingKVClear               bool
	pendingKVClearRegistration   uint64
	pendingKVClearRegistrationID uint64
	pendingKVClearAdvanceEpoch   uint64
	pendingKVClearAdvanceGen     uint64
	pendingKVClearGeneration     uint64
	pendingKVClearCacheKey       string
	pendingKVClearRouteFP        string
	registered                   bool
	registeredRegistration       uint64
	registeredCacheKey           string
	registeredRouteFingerprint   string
}

func nextAntigravityFailure(previous antigravityFailureState, now time.Time, randomInt64N func(int64) int64) antigravityFailureState {
	// Five failures reach the capped window: 2, 4, 8, 16, 30 minutes.
	return nextAntigravityFailureWithPolicy(previous, now, antigravityCapabilityRetryBase, antigravityCapabilityRetryMax, randomInt64N)
}

func nextAntigravityAuthErrorFailure(previous antigravityFailureState, now time.Time, randomInt64N func(int64) int64) antigravityFailureState {
	// Three failures reach the capped window: 10, 20, 30 minutes while keeping token-scoped recovery on refresh.
	return nextAntigravityFailureWithPolicy(previous, now, antigravityAuthErrorRetryBase, antigravityCapabilityRetryMax, randomInt64N)
}

func nextAntigravityForbiddenFailure(previous antigravityFailureState, now time.Time, randomInt64N func(int64) int64) antigravityFailureState {
	// Four failures reach the capped window: 10, 20, 40, 60 minutes (equal jitter 30-60 minutes at cap).
	return nextAntigravityFailureWithPolicy(previous, now, antigravityForbiddenRetryBase, antigravityForbiddenRetryMax, randomInt64N)
}

func nextAntigravityFailureWithPolicy(previous antigravityFailureState, now time.Time, base, maxWindow time.Duration, randomInt64N func(int64) int64) antigravityFailureState {
	if now.Sub(previous.lastFailure) > 2*antigravityCapabilityCacheTTL {
		previous.failures = 0
	}
	// Advance consecutive failure count independently of when a shorter-ramp policy hits
	// its window cap so mixed 401 -> 5xx sequences on the same token preserve full 5xx backoff.
	failures := min(previous.failures, antigravityFailureMaxCount-1) + 1
	window := min(2*base, maxWindow)
	for step := uint8(1); step < failures && window < maxWindow; step++ {
		if window > maxWindow/2 {
			window = maxWindow
			break
		}
		window *= 2
	}
	// Equal jitter retains a minimum delay, including at the cap.
	half := window / 2
	delay := half + time.Duration(randomInt64N(int64(half)+1))
	return antigravityFailureState{failures: failures, lastFailure: now, nextRetry: now.Add(delay)}
}

func isAntigravityAuthDisabled(auth *coreauth.Auth) bool {
	return auth != nil && (auth.Disabled || auth.Status == coreauth.StatusDisabled)
}

func isAntigravityRefreshTerminallyRejected(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	refreshToken := ""
	if auth.Metadata != nil {
		refreshToken, _ = auth.Metadata["refresh_token"].(string)
		refreshToken = strings.TrimSpace(refreshToken)
		if refreshToken == "" {
			refreshToken, _ = auth.Metadata["refreshToken"].(string)
			refreshToken = strings.TrimSpace(refreshToken)
		}
	}
	rejected := strings.TrimSpace(auth.RejectedRefreshToken)
	if rejected != "" {
		return refreshToken == "" || refreshToken == rejected
	}
	return auth.RequiresSignIn
}

// antigravityTerminalAuthFailureKey scopes confirmed terminal 401 suppression to
// the credential identity, registration epoch, and access_token only, independent
// of route attributes such as User-Agent or proxy URL.
func antigravityTerminalAuthFailureKey(auth *coreauth.Auth, accessToken string) string {
	if auth == nil {
		return ""
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return ""
	}
	tokenHash := fmt.Sprintf("%x", sha256.Sum256([]byte(accessToken)))
	identity := auth.ID
	if identity == "" {
		identity = tokenHash
	}
	return fmt.Sprintf("terminal:%q/%d/%s", identity, auth.RegistrationEpoch, tokenHash)
}

func isAntigravityTokenTerminallySuppressed(auth *coreauth.Auth) bool {
	if !isAntigravityRefreshTerminallyRejected(auth) {
		return false
	}
	token := coreauth.AntigravityAccessToken(auth)
	terminalKey := antigravityTerminalAuthFailureKey(auth, token)
	if terminalKey == "" {
		return false
	}
	antigravityCapabilityMu.RLock()
	suppressed := antigravityAuthFailureCache[terminalKey].terminal
	antigravityCapabilityMu.RUnlock()
	return suppressed
}

func shouldSkipAntigravityModelProbe(auth *coreauth.Auth, now time.Time) bool {
	if auth == nil || isAntigravityAuthDisabled(auth) {
		return true
	}
	if coreauth.HasUnauthorizedAuthFailure(auth) || coreauth.HasAntigravityTOSViolation(auth) {
		return true
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	if auth.AuthKind() == coreauth.AuthKindAPIKey {
		if coreauth.AntigravityAccessToken(auth) == "" {
			return true
		}
	} else if !auth.HasValidAccessToken(now) {
		return true
	}
	return isAntigravityTokenTerminallySuppressed(auth)
}

func (s *Service) pruneStaleAntigravityTerminalFailures(candidates []antigravityTerminalFailureRef) {
	if s == nil || s.coreManager == nil || len(candidates) == 0 {
		return
	}
	var stale []antigravityTerminalFailureRef
	for _, cand := range candidates {
		currentAuth, exists := s.coreManager.GetByID(cand.authID)
		if !exists || currentAuth == nil || isAntigravityAuthDisabled(currentAuth) || !isAntigravityRefreshTerminallyRejected(currentAuth) {
			stale = append(stale, cand)
			continue
		}
		currentToken := coreauth.AntigravityAccessToken(currentAuth)
		if antigravityTerminalAuthFailureKey(currentAuth, currentToken) != cand.key {
			stale = append(stale, cand)
		}
	}
	if len(stale) == 0 {
		return
	}
	antigravityCapabilityMu.Lock()
	for _, cand := range stale {
		if entry, ok := antigravityAuthFailureCache[cand.key]; ok && entry.terminal && entry.lastFailure.Equal(cand.lastFailure) {
			delete(antigravityAuthFailureCache, cand.key)
		}
	}
	antigravityCapabilityMu.Unlock()
}

func reserveAntigravityCapabilityEntryLocked(key string) bool {
	const capacity = 4096
	if _, exists := antigravityCapabilityCache[key]; exists || len(antigravityCapabilityCache) < capacity {
		return true
	}
	var oldestKey string
	var oldest time.Time
	for candidate, entry := range antigravityCapabilityCache {
		if !entry.pending && (oldestKey == "" || entry.lastUsed.Before(oldest)) {
			oldestKey, oldest = candidate, entry.lastUsed
		}
	}
	if oldestKey == "" {
		return false
	}
	delete(antigravityCapabilityCache, oldestKey)
	return true
}

func evictAntigravityCapabilityEntriesLocked(authID string, maxEpoch uint64) {
	prefix := fmt.Sprintf("%q/", authID)
	for key := range antigravityCapabilityCache {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			rawEpoch, _, _ := strings.Cut(rest, "/")
			if epoch, err := strconv.ParseUint(rawEpoch, 10, 64); err == nil && epoch <= maxEpoch {
				delete(antigravityCapabilityCache, key)
			}
		}
	}
}

func antigravityCapabilityCacheHasKeyLocked(key string) bool {
	if key == "" {
		return false
	}
	_, exists := antigravityCapabilityCache[key]
	return exists
}

func hasNonEmptyModels(models []*ModelInfo) bool {
	for _, model := range models {
		if model != nil && model.ID != "" {
			return true
		}
	}
	return false
}

func antigravityGCAccompanyingVersionAtOrBefore(entryEpoch, entryGen, boundEpoch, boundGen uint64) bool {
	if boundEpoch == 0 {
		return entryEpoch == 0 && entryGen <= boundGen
	}
	if entryEpoch != boundEpoch {
		return entryEpoch < boundEpoch
	}
	return entryGen <= boundGen
}

func (s *Service) filterStaleAntigravityPublishedSnapshots(candidates []antigravityPublishedSnapshotGCCandidate) []antigravityPublishedSnapshotGCCandidate {
	if s == nil || s.coreManager == nil || len(candidates) == 0 {
		return nil
	}
	mgr := s.coreManager
	var stale []antigravityPublishedSnapshotGCCandidate
	for _, cand := range candidates {
		authID := strings.TrimSpace(cand.authID)
		if authID == "" {
			continue
		}
		cand.authID = authID
		currentAuth, exists := mgr.GetByID(authID)
		if !exists || currentAuth == nil || isAntigravityAuthDisabled(currentAuth) {
			stale = append(stale, cand)
			continue
		}
		if cand.pendingRevoke || cand.pendingKVClear {
			revokeStale := cand.pendingRevoke && cand.pendingRevokeRegistration != 0 && currentAuth.RegistrationEpoch != cand.pendingRevokeRegistration
			kvClearAdvanceEpoch := uint64(0)
			kvClearStale := false
			if cand.pendingKVClear && cand.pendingKVClearRegistration != 0 && currentAuth.RegistrationEpoch != cand.pendingKVClearRegistration {
				liveRegID := currentAuth.AntigravityEnumRegistrationID()
				if cand.pendingKVClearRegistrationID != 0 && liveRegID != 0 && liveRegID == cand.pendingKVClearRegistrationID {
					if currentAuth.RegistrationEpoch > cand.pendingKVClearRegistration {
						kvClearAdvanceEpoch = currentAuth.RegistrationEpoch
					}
				} else {
					kvClearStale = true
				}
			}
			if revokeStale || kvClearStale || kvClearAdvanceEpoch != 0 {
				cand.pendingRevoke = revokeStale
				cand.pendingKVClear = kvClearStale
				cand.pendingKVClearAdvanceEpoch = kvClearAdvanceEpoch
				cand.pendingKVClearAdvanceGen = currentAuth.Generation
				stale = append(stale, cand)
			}
			continue
		}
		if cand.registered {
			if (cand.registeredRegistration != 0 && currentAuth.RegistrationEpoch != cand.registeredRegistration) ||
				len(GlobalModelRegistry().GetModelsForClient(authID)) == 0 {
				stale = append(stale, cand)
			}
		}
	}
	return stale
}

func (s *Service) commitStaleAntigravityPublishedSnapshots(stale []antigravityPublishedSnapshotGCCandidate) {
	if s == nil || len(stale) == 0 {
		return
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	if s.antigravitySnapshotsClosed {
		return
	}
	for _, cand := range stale {
		pub, ok := s.antigravityPublishedSnapshotLocked(cand.authID)
		if !ok {
			continue
		}
		if cand.pendingRevoke {
			if pub.pendingRevoke &&
				pub.pendingRevokeRegistration == cand.pendingRevokeRegistration &&
				pub.pendingRevokeGeneration == cand.pendingRevokeGeneration &&
				pub.pendingRevokeCacheKey == cand.pendingRevokeCacheKey &&
				pub.pendingRevokeRouteFP == cand.pendingRevokeRouteFP {
				pub.clearPendingRevoke()
				if pub.registered &&
					pub.registeredGeneration == cand.registeredGeneration &&
					antigravityGCAccompanyingVersionAtOrBefore(pub.registeredRegistration, pub.registeredGeneration, cand.pendingRevokeRegistration, cand.pendingRevokeGeneration) {
					pub.clearRegistered()
				}
				if pub.kvPublished &&
					pub.generation == cand.generation &&
					antigravityGCAccompanyingVersionAtOrBefore(pub.registration, pub.generation, cand.pendingRevokeRegistration, cand.pendingRevokeGeneration) {
					pub.clearKV()
				}
			}
		}
		if cand.pendingKVClear {
			if pub.pendingKVClear &&
				pub.pendingKVClearRegistration == cand.pendingKVClearRegistration &&
				pub.pendingKVClearRegistrationID == cand.pendingKVClearRegistrationID &&
				pub.pendingKVClearGeneration == cand.pendingKVClearGeneration &&
				pub.pendingKVClearCacheKey == cand.pendingKVClearCacheKey &&
				pub.pendingKVClearRouteFP == cand.pendingKVClearRouteFP {
				pub.clearPendingKVClear()
				if pub.registered &&
					pub.registeredGeneration == cand.registeredGeneration &&
					antigravityGCAccompanyingVersionAtOrBefore(pub.registeredRegistration, pub.registeredGeneration, cand.pendingKVClearRegistration, cand.pendingKVClearGeneration) {
					pub.clearRegistered()
				}
				if pub.kvPublished &&
					pub.generation == cand.generation &&
					antigravityGCAccompanyingVersionAtOrBefore(pub.registration, pub.generation, cand.pendingKVClearRegistration, cand.pendingKVClearGeneration) {
					pub.clearKV()
				}
			}
		} else if cand.pendingKVClearAdvanceEpoch != 0 {
			if pub.pendingKVClear &&
				pub.pendingKVClearRegistration == cand.pendingKVClearRegistration &&
				pub.pendingKVClearRegistrationID == cand.pendingKVClearRegistrationID &&
				pub.pendingKVClearGeneration == cand.pendingKVClearGeneration &&
				pub.pendingKVClearCacheKey == cand.pendingKVClearCacheKey &&
				pub.pendingKVClearRouteFP == cand.pendingKVClearRouteFP {
				pub.pendingKVClearRegistration = cand.pendingKVClearAdvanceEpoch
				if cand.pendingKVClearAdvanceGen != 0 {
					pub.pendingKVClearGeneration = cand.pendingKVClearAdvanceGen
				}
			}
		}
		if cand.registered {
			if pub.registered &&
				pub.registeredRegistration == cand.registeredRegistration &&
				pub.registeredGeneration == cand.registeredGeneration &&
				pub.registeredCacheKey == cand.registeredCacheKey &&
				pub.registeredRouteFingerprint == cand.registeredRouteFingerprint {
				pub.clearRegistered()
				if pub.kvPublished &&
					pub.generation == cand.generation &&
					antigravityGCAccompanyingVersionAtOrBefore(pub.registration, pub.generation, cand.registeredRegistration, cand.registeredGeneration) &&
					!antigravityCapabilityCacheHasKeyLocked(pub.cacheKey) {
					pub.clearKV()
				}
			}
		}
		s.setAntigravityPublishedSnapshotLocked(cand.authID, pub)
	}
}

func (s *Service) pruneStaleAntigravityPublishedSnapshots(candidates []antigravityPublishedSnapshotGCCandidate) {
	stale := s.filterStaleAntigravityPublishedSnapshots(candidates)
	s.commitStaleAntigravityPublishedSnapshots(stale)
}

// clearDeletedAntigravityKVPublished clears kvPublished provenance for auth
// after local KV/LRU deletion succeeds, guarded by version and fence checks so
// a newer published snapshot is never cleared.
func (s *Service) clearDeletedAntigravityKVPublished(auth *coreauth.Auth) {
	if s == nil || auth == nil {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	if s.antigravityRegistrationFencedLocked(authID, auth.RegistrationEpoch, auth.Generation) {
		return
	}
	pub, hasPub := s.antigravityPublishedSnapshotLocked(authID)
	if !hasPub || !pub.kvPublished {
		return
	}
	if !antigravityEntryAtOrBeforeVersion(pub.registration, pub.generation, auth.RegistrationEpoch, auth.Generation) {
		return
	}
	pub.clearKV()
	s.setAntigravityPublishedSnapshotLocked(authID, pub)
}

// antigravityStaleRouteDeleteGuard holds s.cfgMu.RLock continuously across both
// verifying the effective global-config capability route and running deleteFn so
// a concurrent global ProxyURL reload cannot interleave between route checking
// and local KV/LRU deletion. When deleteFn deletes the active publishing
// backend's snapshot without error, it also clears matching kvPublished
// provenance under antigravityCapabilityMu before releasing s.cfgMu.RLock
// (while authMutationLock and lockAntigravityModelEnumKey remain held) so a
// waiting config switch-back immediately after deletion cannot leave kvPublished
// true for the deleted snapshot, while cleaning only a leftover stale LRU entry
// leaves an untouched active KV snapshot's kvPublished intact.
// Lock order: authMutationLock -> lockAntigravityModelEnumKey -> cfgMu.RLock -> antigravityCapabilityMu / KV / LRU.
// Never acquires mgr.mu while holding s.cfgMu.RLock.
func (s *Service) antigravityStaleRouteDeleteGuard(cacheKey string) func(current *coreauth.Auth, deleteFn func() (bool, error)) (bool, error) {
	return func(current *coreauth.Auth, deleteFn func() (bool, error)) (bool, error) {
		if s != nil {
			s.cfgMu.RLock()
			defer s.cfgMu.RUnlock()
			if antigravityCapabilityKeyWithConfig(current, s.cfg) != cacheKey {
				return true, nil
			}
		} else if antigravityCapabilityKeyWithConfig(current, nil) != cacheKey {
			return true, nil
		}
		if deleteFn == nil {
			return false, nil
		}
		deletedPublished, errDel := deleteFn()
		if errDel == nil && deletedPublished && s != nil {
			s.clearDeletedAntigravityKVPublished(current)
		}
		return false, errDel
	}
}

func (s *Service) clearStaleAntigravityRouteState(ctx context.Context, auth *coreauth.Auth, cacheKey, snapshotRouteFingerprint string, retained *antigravityModelCapabilityHints, staleState antigravityPublishedSnapshotStaleState, touchSameRouteOnNoClear bool) {
	if auth == nil || retained == nil {
		return
	}
	mgr := s.antigravityManager()
	forceInvalidate := (staleState.forceKVClear && retained.ModelIDs == nil) || staleState.forceAICodeKVClear
	clearedStaleRoute := false
	superseded := false
	var kvErr error
	if snapshotRouteFingerprint != "" || forceInvalidate {
		if mgr != nil {
			clearedStaleRoute, superseded, kvErr = mgr.ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(ctx, auth, snapshotRouteFingerprint, forceInvalidate, s.antigravityStaleRouteDeleteGuard(cacheKey))
		} else {
			clearedStaleRoute, kvErr = coreauth.ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(ctx, auth, snapshotRouteFingerprint, forceInvalidate)
		}
	}
	if superseded {
		return
	}
	if kvErr == nil && !clearedStaleRoute && !staleState.anyStale() {
		if touchSameRouteOnNoClear {
			coreauth.StoreAntigravityModelEnums(ctx, auth, nil)
		}
		return
	}
	if auth.ID == "" {
		if retained.ModelIDs == nil && (clearedStaleRoute || staleState.staleRegistry) {
			retained.staleRouteCleared = true
		}
		return
	}
	if s == nil {
		return
	}
	// Check live auth identity BEFORE acquiring s.cfgMu.RLock to preserve the
	// global lock order (mgr.mu -> cfgMu.RLock -> antigravityCapabilityMu) and
	// avoid a 3-way deadlock with PersistMetadataEntry + commitConfigUpdate.
	var currentAuth *coreauth.Auth
	if mgr != nil {
		var exists bool
		currentAuth, exists = mgr.GetByID(auth.ID)
		if !exists || currentAuth == nil || isAntigravityAuthDisabled(currentAuth) ||
			currentAuth.RegistrationEpoch != auth.RegistrationEpoch ||
			(auth.Generation > 0 && currentAuth.Generation != auth.Generation) {
			return
		}
	}
	// Hold cfgMu.RLock across global-config route verification and snapshot
	// provenance update. Lock order: cfgMu.RLock -> antigravityCapabilityMu.
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if currentAuth != nil && antigravityCapabilityKeyWithConfig(currentAuth, s.cfg) != cacheKey {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	if s.antigravityRegistrationFencedLocked(authID, auth.RegistrationEpoch, auth.Generation) {
		return
	}
	pub, hasPub := s.antigravityPublishedSnapshotLocked(authID)
	hadOnlyPendingKVClear := hasPub && pub.pendingKVClear && !pub.pendingRevoke && !pub.registered
	staleBeforeClear := antigravityPublishedSnapshotStaleStateForRef(pub, hasPub, cacheKey, snapshotRouteFingerprint)
	if kvErr == nil {
		if pub.pendingKVClear {
			pub.clearPendingKVClear()
		}
		if hasPub && pub.kvPublished {
			routeMismatch := snapshotRouteFingerprint != "" && pub.routeFingerprint != "" && pub.routeFingerprint != snapshotRouteFingerprint
			keyMismatch := forceInvalidate && (cacheKey == "" || pub.cacheKey == "" || pub.cacheKey != cacheKey)
			if routeMismatch || keyMismatch || (clearedStaleRoute && forceInvalidate) {
				pub.clearKV()
			}
		}
	}
	if retained.ModelIDs != nil {
		if kvErr != nil && staleState.forceAICodeKVClear {
			pub.pendingKVClear = true
			pub.pendingKVClearForce = true
			pub.pendingKVClearAICodeForce = true
			pub.pendingKVClearCacheKey = cacheKey
			pub.pendingKVClearRouteFP = snapshotRouteFingerprint
			pub.pendingKVClearRegistration = auth.RegistrationEpoch
			pub.pendingKVClearRegistrationID = auth.AntigravityEnumRegistrationID()
			pub.pendingKVClearGeneration = auth.Generation
			s.setAntigravityPublishedSnapshotLocked(authID, pub)
			return
		}
		if hasPub {
			s.setAntigravityPublishedSnapshotLocked(authID, pub)
		}
		return
	}
	latestEntry := antigravityCapabilityCache[cacheKey]
	if latestEntry.hints.ModelIDs != nil {
		if kvErr != nil && staleState.forceAICodeKVClear {
			pub.pendingKVClear = true
			pub.pendingKVClearForce = true
			pub.pendingKVClearAICodeForce = true
			pub.pendingKVClearCacheKey = cacheKey
			pub.pendingKVClearRouteFP = snapshotRouteFingerprint
			pub.pendingKVClearRegistration = auth.RegistrationEpoch
			pub.pendingKVClearRegistrationID = auth.AntigravityEnumRegistrationID()
			pub.pendingKVClearGeneration = auth.Generation
			s.setAntigravityPublishedSnapshotLocked(authID, pub)
			return
		}
		if hasPub {
			s.setAntigravityPublishedSnapshotLocked(authID, pub)
		}
		return
	}
	if kvErr != nil && (staleBeforeClear.staleKV || staleState.staleKV || staleState.forceAICodeKVClear || (!hasPub && (ctx == nil || ctx.Err() == nil))) {
		pub.pendingKVClear = true
		pub.pendingKVClearForce = pub.pendingKVClearForce || forceInvalidate
		pub.pendingKVClearAICodeForce = pub.pendingKVClearAICodeForce || staleState.forceAICodeKVClear
		pub.pendingKVClearCacheKey = cacheKey
		pub.pendingKVClearRouteFP = snapshotRouteFingerprint
		pub.pendingKVClearRegistration = auth.RegistrationEpoch
		pub.pendingKVClearRegistrationID = auth.AntigravityEnumRegistrationID()
		pub.pendingKVClearGeneration = auth.Generation
	}
	// Keep pending revocation durable until ReplaceClientModels(..., nil)
	// succeeds, a newer valid catalog is published, or the auth is removed.
	needsPendingRevoke := staleBeforeClear.staleRegistry || (retained.strictAICodeDenial && pub.registered) ||
		(clearedStaleRoute && !hadOnlyPendingKVClear && (!hasPub || !pub.registered))
	if needsPendingRevoke {
		pub.pendingRevoke = true
		pub.pendingRevokeCacheKey = cacheKey
		pub.pendingRevokeRouteFP = snapshotRouteFingerprint
		pub.pendingRevokeRegistration = auth.RegistrationEpoch
		pub.pendingRevokeGeneration = auth.Generation
		retained.staleRouteCleared = true
	}
	s.setAntigravityPublishedSnapshotLocked(authID, pub)
}

func antigravityTokenFailureKey(cacheKey, accessToken string) string {
	return cacheKey + fmt.Sprintf("/%x", sha256.Sum256([]byte(accessToken)))
}

func antigravityFailureNextRetryLocked(cacheKey, tokenFailureKey string) time.Time {
	nextRetry := antigravityAuthFailureCache[tokenFailureKey].nextRetry
	if routeRetry := antigravityAuthFailureCache[cacheKey].nextRetry; routeRetry.After(nextRetry) {
		nextRetry = routeRetry
	}
	return nextRetry
}

type antigravityAICodeProbeTokenEntry struct {
	accessToken string
	// scope is the OAuth scope the token was minted for; empty means AICodeScope.
	scope     string
	expiresAt time.Time
}

type antigravityAICodeProbeOutcome int

const (
	antigravityAICodeProbeSkipped antigravityAICodeProbeOutcome = iota
	antigravityAICodeProbeSuccess
	antigravityAICodeProbeTransientError
	antigravityAICodeProbeAuthError
	antigravityAICodeProbeScopeCooldown
	antigravityAICodeProbeLocationNotEligible
	antigravityAICodeProbeBackendPermissionDenied
	antigravityAICodeProbeStrictDenial
	antigravityAICodeProbeCatalogInvalid
	antigravityAICodeProbeUnsupported
	antigravityAICodeProbeRateLimited
)

type antigravityAICodeLicenseOutcome int

const (
	antigravityAICodeLicenseNotAttempted antigravityAICodeLicenseOutcome = iota
	antigravityAICodeLicenseSuccess
	antigravityAICodeLicenseTransientError
	antigravityAICodeLicenseScopeInsufficient
	antigravityAICodeLicenseLocationNotEligible
	antigravityAICodeLicenseBackendPermissionDenied
	antigravityAICodeLicenseStrictDenial
)

var (
	antigravityNowFunc             = time.Now
	antigravityModelUserAgent      = misc.AntigravityUserAgent
	antigravityModelDefaultBaseURL = antigravityModelBaseURLDaily
	antigravityCapabilityMu        sync.RWMutex
	antigravityCapabilityCache     = make(map[string]antigravityCapabilityCacheEntry)
	antigravityAuthFailureCache    = make(map[string]antigravityFailureState)
	antigravityCapabilityGroup     singleflight.Group
	antigravityProbeSequence       atomic.Uint64
	antigravityProbeSlots          = make(chan struct{}, modelRegistrationMaxWorkersPerCategory)

	antigravityAICodeTokenEndpoint   = antigravity.TokenEndpoint
	antigravityAICodeProdEndpoint    = antigravity.AICodeAPIEndpoint
	antigravityAICodePreprodEndpoint = antigravity.AICodePreprodAPIEndpoint
	antigravityAICodeTokenCacheMu    sync.Mutex
	antigravityAICodeTokenCache      = helps.NewBoundedLRU[string, antigravityAICodeProbeTokenEntry](antigravityAICodeProbeCacheCapacity)
	antigravityAICodeTokenGroup      atomic.Pointer[singleflight.Group]
	// antigravityAICodeTokenFlightRegisteredHook is an optional test-only callback
	// invoked right after a caller synchronously registers onto antigravityAICodeTokenGroup.
	antigravityAICodeTokenFlightRegisteredHook func(credKey string)
)

func init() {
	antigravityAICodeTokenGroup.Store(&singleflight.Group{})
	helps.RegisterAntigravityAICodeScopeEvictionHook(func(key string) {
		evictAntigravityAICodeToken(key)
	})
}

func resetAntigravityAICodeProbeCaches() {
	antigravityAICodeTokenCacheMu.Lock()
	antigravityAICodeTokenCache.Purge()
	antigravityAICodeTokenCacheMu.Unlock()
	helps.ResetAntigravityAICodeScopeCooldown()
	helps.ResetAntigravityAICodeBareDenials()
	antigravityAICodeTokenGroup.Store(&singleflight.Group{})
}

type antigravityModelCapabilityHints struct {
	catalogModels         map[string]sdkauth.AntigravityCatalogModel
	unavailableModelIDs   map[string]struct{}
	aicodeCatalogEndpoint string
	WebSearchModelIDs     map[string]struct{}
	// Nil means unknown; an empty non-nil set is an authoritative empty catalog.
	ModelIDs                                     map[string]struct{}
	modelEnums                                   map[string]string
	thinkingGroups                               map[string]map[string]int
	thinkingWebSearch                            map[string]bool
	thinkingGroupWebSearch                       map[string]bool
	explicitThinkingWebSearch                    map[string]bool
	deprecatedModelReroutes                      map[string]string
	deprecatedModelEnums                         map[string]string
	adaptiveThinkingModelIDs                     map[string]struct{}
	thoughtCirculationModelIDs                   map[string]struct{}
	deferredToolLoadingModelIDs                  map[string]struct{}
	midConversationDeveloperInstructionsModelIDs map[string]struct{}
	modelThinkingLevels                          map[string]string
	tieredModelIDs                               *sdkauth.AntigravityTieredModelConfig
	aicodeExperiences                            map[string]string
	aicodeSurfaceConfig                          *sdkauth.AICodeSurfaceConfig
	aicodeUserTier                               string
	aicodeUserTierEndpoint                       string
	aicodeExperimentFlags                        map[string]bool
	aicodeFlagsLoaded                            bool
	revision                                     uint64
	updatedAt                                    time.Time
	expiresAt                                    time.Time
	routeFingerprint                             string
	grantFingerprint                             string
	staleRouteCleared                            bool
	strictAICodeDenial                           bool
	suppressAICodeMetadata                       bool
	aicodeFreshlyValidated                       bool
}

func stripAntigravityAICodeMetadata(hints *antigravityModelCapabilityHints) {
	if hints == nil {
		return
	}
	hints.aicodeExperiences = nil
	hints.aicodeSurfaceConfig = nil
	hints.aicodeUserTier = ""
	hints.aicodeUserTierEndpoint = ""
	hints.aicodeCatalogEndpoint = ""
	hints.aicodeExperimentFlags = nil
	hints.aicodeFlagsLoaded = false
}

func (h antigravityModelCapabilityHints) clone() antigravityModelCapabilityHints {
	return antigravityModelCapabilityHints{
		catalogModels:                                (sdkauth.AntigravityModelCapabilityHints{CatalogModels: h.catalogModels}).Clone().CatalogModels,
		unavailableModelIDs:                          maps.Clone(h.unavailableModelIDs),
		aicodeCatalogEndpoint:                        h.aicodeCatalogEndpoint,
		WebSearchModelIDs:                            maps.Clone(h.WebSearchModelIDs),
		ModelIDs:                                     maps.Clone(h.ModelIDs),
		thinkingGroupWebSearch:                       maps.Clone(h.thinkingGroupWebSearch),
		explicitThinkingWebSearch:                    maps.Clone(h.explicitThinkingWebSearch),
		deprecatedModelReroutes:                      maps.Clone(h.deprecatedModelReroutes),
		deprecatedModelEnums:                         maps.Clone(h.deprecatedModelEnums),
		adaptiveThinkingModelIDs:                     maps.Clone(h.adaptiveThinkingModelIDs),
		thoughtCirculationModelIDs:                   maps.Clone(h.thoughtCirculationModelIDs),
		deferredToolLoadingModelIDs:                  maps.Clone(h.deferredToolLoadingModelIDs),
		midConversationDeveloperInstructionsModelIDs: maps.Clone(h.midConversationDeveloperInstructionsModelIDs),
		modelThinkingLevels:                          maps.Clone(h.modelThinkingLevels),
		tieredModelIDs:                               h.tieredModelIDs.Clone(),
		aicodeExperiences:                            maps.Clone(h.aicodeExperiences),
		aicodeSurfaceConfig:                          h.aicodeSurfaceConfig.Clone(),
		aicodeUserTier:                               strings.Clone(h.aicodeUserTier),
		aicodeUserTierEndpoint:                       strings.Clone(h.aicodeUserTierEndpoint),
		aicodeExperimentFlags:                        maps.Clone(h.aicodeExperimentFlags),
		aicodeFlagsLoaded:                            h.aicodeFlagsLoaded,
		revision:                                     h.revision,
		updatedAt:                                    h.updatedAt,
		expiresAt:                                    h.expiresAt,
		routeFingerprint:                             h.routeFingerprint,
		grantFingerprint:                             h.grantFingerprint,
		staleRouteCleared:                            h.staleRouteCleared,
		strictAICodeDenial:                           h.strictAICodeDenial,
		suppressAICodeMetadata:                       h.suppressAICodeMetadata,
		aicodeFreshlyValidated:                       h.aicodeFreshlyValidated,
	}
}

func (h antigravityModelCapabilityHints) canPersistCatalog() bool {
	return h.ModelIDs != nil || h.strictAICodeDenial
}

func (h antigravityModelCapabilityHints) hasAICodeMetadata() bool {
	return h.aicodeFlagsLoaded ||
		len(h.aicodeExperiences) > 0 ||
		!h.aicodeSurfaceConfig.IsEmpty() ||
		strings.TrimSpace(h.aicodeUserTier) != "" ||
		len(h.aicodeExperimentFlags) > 0
}

func isCrossRouteAICodePersistedHints(persisted antigravityModelCapabilityHints, expectedRouteFingerprint, _ string) bool {
	return expectedRouteFingerprint == "" || strings.TrimSpace(persisted.routeFingerprint) != strings.TrimSpace(expectedRouteFingerprint)
}

func resolveAntigravityModelUserAgent(auth *coreauth.Auth, cfgs ...*config.Config) string {
	var platform string
	if len(cfgs) > 0 && cfgs[0] != nil {
		platform = cfgs[0].Antigravity.UserAgentPlatform
	}
	if ua := coreauth.AntigravityUserAgentOverride(auth, platform); ua != "" {
		return ua
	}
	return antigravityModelUserAgent()
}

func resolveAntigravityAICodeModeWithConfig(cfg *config.Config) string {
	var mode string
	if cfg != nil {
		mode = cfg.Antigravity.AICodeEndpointMode
	}
	return coreauth.ResolveAntigravityAICodeMode(mode)
}

// resolveAntigravityAICodeModeForAuth resolves the AICode endpoint mode for one
// credential: enterprise subscriptions use v1alpha whatever the service-wide mode is.
func resolveAntigravityAICodeModeForAuth(auth *coreauth.Auth, cfg *config.Config) string {
	var mode string
	if cfg != nil {
		mode = cfg.Antigravity.AICodeEndpointMode
	}
	return coreauth.ResolveAntigravityAICodeModeForAuth(auth, mode)
}

func resolveAntigravityAICodeProbeBaseURL(auth *coreauth.Auth) (baseURL string, hasExplicitBaseURL bool) {
	return coreauth.ResolveAntigravityAICodeEndpoint(auth, antigravityAICodeProdEndpoint)
}

// antigravityCapabilityKey isolates catalogs by account, project, route and client
// fingerprint. Token rotation alone does not invalidate a successful catalog.
func (s *Service) antigravityCapabilityKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	var cfg *config.Config
	if s != nil {
		s.cfgMu.RLock()
		cfg = s.cfg
		s.cfgMu.RUnlock()
	}
	return antigravityCapabilityKeyWithConfig(auth, cfg)
}

func antigravityCapabilityKeyWithConfig(auth *coreauth.Auth, cfg *config.Config) string {
	if auth == nil {
		return ""
	}
	return antigravityCapabilityKeyForRouteWithAICode(
		auth,
		effectiveAntigravityV1InternalEndpoint(auth),
		antigravityModelFetchProxyURLWithConfig(auth, cfg),
		resolveAntigravityModelUserAgent(auth, cfg),
		resolveAntigravityAICodeModeForAuth(auth, cfg),
	)
}

func resolveAntigravityAICodeProbeQuotaProject(auth *coreauth.Auth) string {
	return coreauth.ResolveAntigravityAICodeQuotaProject(auth)
}

func antigravitySnapshotRouteFingerprint(auth *coreauth.Auth, aicodeMode string) string {
	return coreauth.AntigravitySnapshotRouteFingerprintForMode(auth, aicodeMode)
}

func (s *Service) antigravitySnapshotRouteFingerprint(auth *coreauth.Auth) string {
	var cfg *config.Config
	if s != nil {
		s.cfgMu.RLock()
		cfg = s.cfg
		s.cfgMu.RUnlock()
	}
	return antigravitySnapshotRouteFingerprint(auth, resolveAntigravityAICodeModeForAuth(auth, cfg))
}

func antigravityCapabilityKeyForRouteWithAICode(auth *coreauth.Auth, endpoint, proxy, userAgent, aicodeMode string) string {
	baseKey := antigravityCapabilityKeyForRoute(auth, endpoint, proxy, userAgent)
	if aicodeMode == "" || aicodeMode == internalconfig.AntigravityAICodeEndpointModeV1Internal {
		return baseKey
	}
	aicodeBaseURL, explicit := resolveAntigravityAICodeProbeBaseURL(auth)
	return fmt.Sprintf("%s|aicode=%s|%q|%t|%q", baseKey, aicodeMode, aicodeBaseURL, explicit, coreauth.AntigravityAICodeRouteResource(auth))
}

func antigravityCapabilityKeyForRoute(auth *coreauth.Auth, endpoint, proxy, userAgent string) string {
	project := coreauth.AntigravityProjectID(auth)
	identity := auth.ID
	if identity == "" {
		token := coreauth.AntigravityAccessToken(auth)
		identity = fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	}
	return fmt.Sprintf("%q/%d/%q/%q/%q/%q/%q", identity, auth.RegistrationEpoch, coreauth.AntigravityAuthGrantFingerprint(auth), project, endpoint, proxy, userAgent)
}

func antigravityCapabilityRouteFingerprintWithAICode(auth *coreauth.Auth, proxyURL, userAgent, aicodeMode string) string {
	route, _ := coreauth.AntigravityProbeRoute(auth, proxyURL, userAgent, aicodeMode, antigravityAICodeProdEndpoint)
	return route
}

func (s *Service) cachedAntigravityHints(auth *coreauth.Auth) antigravityModelCapabilityHints {
	if auth == nil || isAntigravityAuthDisabled(auth) {
		return antigravityModelCapabilityHints{}
	}
	var cfg *config.Config
	if s != nil {
		s.cfgMu.RLock()
		cfg = s.cfg
		s.cfgMu.RUnlock()
	}
	endpoint := effectiveAntigravityV1InternalEndpoint(auth)
	proxyURL := antigravityModelFetchProxyURLWithConfig(auth, cfg)
	userAgent := resolveAntigravityModelUserAgent(auth, cfg)
	aicodeMode := resolveAntigravityAICodeModeForAuth(auth, cfg)
	key := antigravityCapabilityKeyForRouteWithAICode(auth, endpoint, proxyURL, userAgent, aicodeMode)
	routeFingerprint := antigravityCapabilityRouteFingerprintWithAICode(auth, proxyURL, userAgent, aicodeMode)
	return s.cachedAntigravityHintsForKey(auth, endpoint, routeFingerprint, key, aicodeMode)
}

func antigravityCatalogScopeDenied(auth *coreauth.Auth, mode string) bool {
	if auth == nil || (mode != internalconfig.AntigravityAICodeEndpointModeAuto && mode != internalconfig.AntigravityAICodeEndpointModeV1Alpha) {
		return false
	}
	// aicode_scope_granted is about auth/aicode. A Business AICode route needs
	// cloud-platform and is denied only by a scope record that lacks it.
	if tokenScope := coreauth.AntigravityAICodeTokenScope(auth); tokenScope == antigravity.BusinessAICodeScope {
		return coreauth.AntigravityAICodeGrantDeniedForScope(auth, tokenScope)
	}
	value, exists := auth.Metadata["aicode_scope_granted"]
	granted, _ := value.(bool)
	return exists && !granted
}

func (s *Service) cachedAntigravityHintsForKey(auth *coreauth.Auth, endpoint, routeFingerprint, key, aicodeMode string) antigravityModelCapabilityHints {
	if antigravityCatalogScopeDenied(auth, aicodeMode) {
		return antigravityModelCapabilityHints{strictAICodeDenial: true, suppressAICodeMetadata: true}
	}
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	pendingAICodeKVClear := s.hasPendingAICodeKVClearLocked(auth)
	antigravityCapabilityMu.RUnlock()
	if entry.hints.ModelIDs != nil || entry.hints.strictAICodeDenial {
		hints := entry.hints.clone()
		if pendingAICodeKVClear && !hints.aicodeFreshlyValidated {
			stripAntigravityAICodeMetadata(&hints)
			hints.suppressAICodeMetadata = true
		}
		return hints
	}
	persisted, ok := s.persistedAntigravityHintsForAuth(auth, endpoint, routeFingerprint, aicodeMode)
	if !ok {
		hints := entry.hints.clone()
		if pendingAICodeKVClear && !hints.aicodeFreshlyValidated {
			stripAntigravityAICodeMetadata(&hints)
			hints.suppressAICodeMetadata = true
		}
		return hints
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	pendingAICodeKVClear = s.hasPendingAICodeKVClearLocked(auth)
	if !pendingAICodeKVClear {
		entry = seedAntigravityCapabilityCacheLocked(key, persisted, routeFingerprint, aicodeMode)
	} else {
		entry = antigravityCapabilityCache[key]
	}
	hints := entry.hints.clone()
	if pendingAICodeKVClear && !hints.aicodeFreshlyValidated {
		stripAntigravityAICodeMetadata(&hints)
		hints.suppressAICodeMetadata = true
	}
	return hints
}

func persistedAntigravityHintsExpiresAt(persisted antigravityModelCapabilityHints, expectedRouteFingerprint string, now time.Time) time.Time {
	expectedRouteFingerprint = strings.TrimSpace(expectedRouteFingerprint)
	persistedRouteFingerprint := strings.TrimSpace(persisted.routeFingerprint)
	if expectedRouteFingerprint == "" || persistedRouteFingerprint == "" || persistedRouteFingerprint != expectedRouteFingerprint {
		return time.Time{}
	}
	var candidate time.Time
	switch {
	case !persisted.expiresAt.IsZero():
		candidate = persisted.expiresAt
		if !persisted.updatedAt.IsZero() {
			if updatedCap := persisted.updatedAt.Add(antigravityCapabilityCacheTTL); updatedCap.Before(candidate) {
				candidate = updatedCap
			}
		}
	case !persisted.updatedAt.IsZero():
		candidate = persisted.updatedAt.Add(antigravityCapabilityCacheTTL)
	default:
		return time.Time{}
	}
	if maxExpiry := now.Add(antigravityCapabilityCacheTTL); candidate.After(maxExpiry) {
		candidate = maxExpiry
	}
	if !candidate.After(now) {
		return time.Time{}
	}
	return candidate
}

func seedAntigravityCapabilityCacheLocked(cacheKey string, persisted antigravityModelCapabilityHints, expectedRouteFingerprint, aicodeMode string) antigravityCapabilityCacheEntry {
	entry := antigravityCapabilityCache[cacheKey]
	if entry.hints.ModelIDs != nil || entry.hints.strictAICodeDenial || !reserveAntigravityCapabilityEntryLocked(cacheKey) {
		return entry
	}
	if isCrossRouteAICodePersistedHints(persisted, expectedRouteFingerprint, aicodeMode) {
		return entry
	}
	now := antigravityNowFunc()
	seeded := persisted.clone()
	seeded.revision = antigravityProbeSequence.Add(1)
	entry.hints = seeded
	entry.snapshotCapabilities = buildCoreModelCatalogCapabilities(seeded)
	entry.persistedRevision = seeded.revision
	if persistedAntigravityCatalogNeedsDescriptors(seeded.ModelIDs) ||
		(aicodeMode != "" && aicodeMode != internalconfig.AntigravityAICodeEndpointModeV1Internal && !seeded.aicodeFlagsLoaded) {
		entry.expiresAt = time.Time{}
	} else {
		entry.expiresAt = persistedAntigravityHintsExpiresAt(seeded, expectedRouteFingerprint, now)
	}
	entry.checkSeededEnums = !entry.expiresAt.IsZero()
	entry.lastUsed = now
	antigravityCapabilityCache[cacheKey] = entry
	return entry
}

// Persisted hints contain IDs but not their descriptions. A catalog with
// non-static IDs can seed the allowlist, but must not defer live discovery.
func persistedAntigravityCatalogNeedsDescriptors(ids map[string]struct{}) bool {
	if len(ids) == 0 {
		return false
	}
	known := make(map[string]struct{})
	for _, model := range registry.GetAntigravityModels() {
		if model != nil {
			known[normalizeAntigravityFetchedModelID(model.ID)] = struct{}{}
		}
	}
	for id := range ids {
		if _, ok := known[id]; !ok {
			return true
		}
	}
	return false
}

func (s *Service) persistedAntigravityHintsForAuth(auth *coreauth.Auth, endpoint, expectedRouteFingerprint, aicodeMode string) (antigravityModelCapabilityHints, bool) {
	if auth == nil || auth.RequiresSignIn || antigravityCatalogScopeDenied(auth, aicodeMode) || shouldSkipAntigravityModelProbe(auth, antigravityNowFunc()) {
		return antigravityModelCapabilityHints{}, false
	}
	activeGrantFP := coreauth.AntigravityAuthGrantFingerprint(auth)
	var current *coreauth.Auth
	if s != nil && s.coreManager != nil && auth.ID != "" {
		var exists bool
		current, exists = s.coreManager.GetByID(auth.ID)
		if !exists || current == nil || isAntigravityAuthDisabled(current) || current.RegistrationEpoch != auth.RegistrationEpoch {
			return antigravityModelCapabilityHints{}, false
		}
		if coreauth.AntigravityAuthGrantFingerprint(current) != activeGrantFP || shouldSkipAntigravityModelProbe(current, antigravityNowFunc()) || current.RequiresSignIn ||
			s.antigravityCapabilityKey(current) != s.antigravityCapabilityKey(auth) {
			return antigravityModelCapabilityHints{}, false
		}
		auth = current
	}
	project := coreauth.AntigravityProjectID(auth)
	matches := func(hints antigravityModelCapabilityHints) bool {
		if activeGrantFP == "" || hints.grantFingerprint != activeGrantFP || isCrossRouteAICodePersistedHints(hints, expectedRouteFingerprint, aicodeMode) ||
			persistedAntigravityHintsExpiresAt(hints, expectedRouteFingerprint, antigravityNowFunc()).IsZero() {
			return false
		}
		if hints.hasAICodeMetadata() {
			baseURL, _ := resolveAntigravityAICodeProbeBaseURL(auth)
			return aicodeMode != internalconfig.AntigravityAICodeEndpointModeV1Internal && hints.aicodeCatalogEndpoint != "" &&
				hints.aicodeCatalogEndpoint == coreauth.AntigravityAICodeEndpointFingerprint(baseURL)
		}
		return true
	}
	if hints, ok := parsePersistedAntigravityCapabilityHints(auth.Metadata, project, endpoint); ok && matches(hints) {
		return hints, true
	}
	return antigravityModelCapabilityHints{}, false
}

func (s *Service) persistAntigravityCapabilityHints(ctx context.Context, auth *coreauth.Auth, expectedKey, endpoint string, hints antigravityModelCapabilityHints) bool {
	if s == nil || s.coreManager == nil || auth == nil || auth.ID == "" || isAntigravityAuthDisabled(auth) || expectedKey == "" || !hints.canPersistCatalog() || hints.revision == 0 {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[expectedKey]
	stale := !entry.hints.canPersistCatalog() || entry.hints.revision != hints.revision || entry.persistedRevision >= hints.revision
	antigravityCapabilityMu.RUnlock()
	if stale {
		return false
	}
	project := coreauth.AntigravityProjectID(auth)
	if strings.TrimSpace(hints.grantFingerprint) == "" {
		hints.grantFingerprint = coreauth.AntigravityAuthGrantFingerprint(auth)
	}
	var value any
	if !hints.strictAICodeDenial {
		value = buildPersistedAntigravityCapabilityHintsValue(project, endpoint, hints)
	}
	persisted, preempted := s.coreManager.PersistMetadataEntry(ctx, auth.ID, auth.RegistrationEpoch, antigravityPersistedHintsMetaKey, value, func(existing *coreauth.Auth) bool {
		if existing == nil || isAntigravityAuthDisabled(existing) || existing.Provider != auth.Provider || existing.RegistrationEpoch != auth.RegistrationEpoch || s.antigravityCapabilityKey(existing) != expectedKey {
			return false
		}
		antigravityCapabilityMu.RLock()
		currentEntry := antigravityCapabilityCache[expectedKey]
		valid := currentEntry.hints.canPersistCatalog() && currentEntry.hints.revision == hints.revision && currentEntry.persistedRevision < hints.revision
		antigravityCapabilityMu.RUnlock()
		return valid
	})
	if !persisted {
		return preempted
	}
	antigravityCapabilityMu.Lock()
	current := antigravityCapabilityCache[expectedKey]
	if current.hints.revision == hints.revision && current.persistedRevision < hints.revision {
		current.persistedRevision = hints.revision
		antigravityCapabilityCache[expectedKey] = current
	}
	antigravityCapabilityMu.Unlock()
	return false
}

func buildPersistedAntigravityCapabilityHintsValue(project, endpoint string, hints antigravityModelCapabilityHints) map[string]any {
	return sdkauth.BuildPersistedAntigravityCapabilityHints(project, endpoint, sdkauth.AntigravityModelCapabilityHints{
		ModelIDs:                                     hints.ModelIDs,
		UnavailableModelIDs:                          hints.unavailableModelIDs,
		WebSearchModelIDs:                            persistedAntigravityWebSearchModelIDs(hints),
		ThinkingWebSearch:                            persistedAntigravityThinkingWebSearch(hints),
		DeprecatedModelReroutes:                      hints.deprecatedModelReroutes,
		DeprecatedModelEnums:                         hints.deprecatedModelEnums,
		AdaptiveThinkingModelIDs:                     hints.adaptiveThinkingModelIDs,
		ThoughtCirculationModelIDs:                   hints.thoughtCirculationModelIDs,
		DeferredToolLoadingModelIDs:                  hints.deferredToolLoadingModelIDs,
		MidConversationDeveloperInstructionsModelIDs: hints.midConversationDeveloperInstructionsModelIDs,
		ModelThinkingLevels:                          hints.modelThinkingLevels,
		TieredModelIDs:                               hints.tieredModelIDs,
		AICodeExperiences:                            hints.aicodeExperiences,
		AICodeSurfaceConfig:                          hints.aicodeSurfaceConfig,
		AICodeUserTier:                               hints.aicodeUserTier,
		AICodeUserTierEndpoint:                       hints.aicodeUserTierEndpoint,
		AICodeCatalogEndpoint:                        hints.aicodeCatalogEndpoint,
		AICodeExperimentFlags:                        hints.aicodeExperimentFlags,
		AICodeFlagsLoaded:                            hints.aicodeFlagsLoaded,
		UpdatedAt:                                    hints.updatedAt,
		ExpiresAt:                                    hints.expiresAt,
		RouteFingerprint:                             hints.routeFingerprint,
		GrantFingerprint:                             hints.grantFingerprint,
	})
}

func parsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkauth.ParsePersistedAntigravityCapabilityHints(metadata, expectedProject, expectedEndpoint)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	return antigravityModelCapabilityHints{
		ModelIDs:                                     hints.ModelIDs,
		unavailableModelIDs:                          hints.UnavailableModelIDs,
		WebSearchModelIDs:                            hints.WebSearchModelIDs,
		thinkingGroupWebSearch:                       maps.Clone(hints.ThinkingWebSearch),
		explicitThinkingWebSearch:                    persistedDisabledThinkingWebSearch(hints.ThinkingWebSearch),
		deprecatedModelReroutes:                      hints.DeprecatedModelReroutes,
		deprecatedModelEnums:                         hints.DeprecatedModelEnums,
		adaptiveThinkingModelIDs:                     hints.AdaptiveThinkingModelIDs,
		thoughtCirculationModelIDs:                   hints.ThoughtCirculationModelIDs,
		deferredToolLoadingModelIDs:                  hints.DeferredToolLoadingModelIDs,
		midConversationDeveloperInstructionsModelIDs: hints.MidConversationDeveloperInstructionsModelIDs,
		modelThinkingLevels:                          hints.ModelThinkingLevels,
		tieredModelIDs:                               hints.TieredModelIDs.Clone(),
		aicodeExperiences:                            hints.AICodeExperiences,
		aicodeSurfaceConfig:                          hints.AICodeSurfaceConfig,
		aicodeUserTier:                               hints.AICodeUserTier,
		aicodeUserTierEndpoint:                       hints.AICodeUserTierEndpoint,
		aicodeCatalogEndpoint:                        hints.AICodeCatalogEndpoint,
		aicodeExperimentFlags:                        hints.AICodeExperimentFlags,
		aicodeFlagsLoaded:                            hints.AICodeFlagsLoaded,
		updatedAt:                                    hints.UpdatedAt,
		expiresAt:                                    hints.ExpiresAt,
		routeFingerprint:                             hints.RouteFingerprint,
		grantFingerprint:                             hints.GrantFingerprint,
	}, true
}

func (s *Service) fetchAntigravityModelCapabilityHintsForAuth(ctx context.Context, auth *coreauth.Auth) antigravityModelCapabilityHints {
	_, hints := s.fetchAntigravityModelCapabilityHints(ctx, auth)
	return hints
}

// Return the key captured with the HTTP User-Agent so publication cannot label a
// result with a version resolved before or after the actual probe snapshot.
func (s *Service) fetchAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth) (string, antigravityModelCapabilityHints) {
	if auth == nil || auth.Metadata == nil || shouldSkipAntigravityModelProbe(auth, antigravityNowFunc()) || s.antigravityHomeEnabled() {
		return "", antigravityModelCapabilityHints{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var cfg *config.Config
	if s != nil {
		s.cfgMu.RLock()
		cfg = s.cfg
		s.cfgMu.RUnlock()
	}
	v1internalURLs := effectiveAntigravityV1InternalBaseURLs(auth)
	effectiveEndpoint := effectiveAntigravityV1InternalEndpoint(auth)
	proxyURL := antigravityModelFetchProxyURLWithConfig(auth, cfg)
	userAgent := resolveAntigravityModelUserAgent(auth, cfg)
	aicodeMode := resolveAntigravityAICodeModeForAuth(auth, cfg)
	cacheKey := antigravityCapabilityKeyForRouteWithAICode(auth, effectiveEndpoint, proxyURL, userAgent, aicodeMode)
	routeFingerprint := antigravityCapabilityRouteFingerprintWithAICode(auth, proxyURL, userAgent, aicodeMode)
	snapshotRouteFingerprint := antigravitySnapshotRouteFingerprint(auth, aicodeMode)
	accessToken := coreauth.AntigravityAccessToken(auth)
	if accessToken == "" || ctx.Err() != nil {
		return cacheKey, s.cachedAntigravityHintsForKey(auth, effectiveEndpoint, routeFingerprint, cacheKey, aicodeMode)
	}
	// Keep singleflight and transient/401 failure keys token-scoped, while 403 forbidden
	// failures use cacheKey so routine access_token rotation does not reset backoff.
	flightKey := antigravityTokenFailureKey(cacheKey, accessToken)
	lookup := func() (antigravityModelCapabilityHints, bool) {
		persisted, hasPersisted := s.persistedAntigravityHintsForAuth(auth, effectiveEndpoint, routeFingerprint, aicodeMode)
		antigravityCapabilityMu.Lock()
		entry, exists := antigravityCapabilityCache[cacheKey]
		pendingAICodeKVClear := s.hasPendingAICodeKVClearLocked(auth)
		if entry.hints.ModelIDs == nil && !entry.hints.strictAICodeDenial && hasPersisted && !pendingAICodeKVClear {
			entry = seedAntigravityCapabilityCacheLocked(cacheKey, persisted, routeFingerprint, aicodeMode)
			exists = true
		}
		now := antigravityNowFunc()
		if exists {
			if pendingAICodeKVClear {
				pub, _ := s.antigravityPublishedSnapshotLocked(auth.ID)
				staleForRoute := pub.pendingKVClearCacheKey != "" && pub.pendingKVClearCacheKey != cacheKey
				if !entry.hints.aicodeFreshlyValidated || staleForRoute {
					stripAntigravityAICodeMetadata(&entry.hints)
					entry.hints.aicodeFreshlyValidated = false
					entry.hints.suppressAICodeMetadata = true
					if entry.snapshotAICodeMeta != nil && !entry.snapshotAICodeMeta.IsEmpty() {
						entry.snapshotAICodeMeta = buildCoreAICodeCatalogMetadata(entry.hints, snapshotRouteFingerprint)
					}
					entry.snapshotAICodeFresh = false
				}
			}
			entry.lastUsed = now
			antigravityCapabilityCache[cacheKey] = entry
		}
		hints := entry.hints.clone()
		if pendingAICodeKVClear && !hints.aicodeFreshlyValidated {
			stripAntigravityAICodeMetadata(&hints)
			hints.suppressAICodeMetadata = true
		}
		cached := now.Before(entry.expiresAt) || now.Before(antigravityFailureNextRetryLocked(cacheKey, flightKey))
		if antigravityCatalogScopeDenied(auth, aicodeMode) && !hints.strictAICodeDenial {
			cached = false
		}
		var staleState antigravityPublishedSnapshotStaleState
		candidate := s.antigravityPublishedSnapshotStaleStateLocked(auth.ID, cacheKey, snapshotRouteFingerprint)
		if cached && hints.ModelIDs == nil {
			staleState = candidate
		} else if candidate.forceAICodeKVClear && pendingAICodeKVClear {
			// Drain forced AICode KV clears even after backoff expires so a stale
			// pending-delete KV snapshot is removed before the next probe runs.
			staleState.forceAICodeKVClear = true
			staleState.pendingKVClear = candidate.pendingKVClear
			staleState.staleKV = true
		}
		antigravityCapabilityMu.Unlock()
		if staleState.anyStale() && ctx.Err() == nil {
			targetAuth := auth
			if s != nil && s.coreManager != nil && auth.ID != "" {
				currentAuth, currentExists := s.coreManager.GetByID(auth.ID)
				if !currentExists || currentAuth == nil || isAntigravityAuthDisabled(currentAuth) ||
					currentAuth.RegistrationEpoch != auth.RegistrationEpoch ||
					s.antigravityCapabilityKey(currentAuth) != cacheKey {
					return hints, cached
				}
				targetAuth = currentAuth
			}
			s.clearStaleAntigravityRouteState(ctx, targetAuth, cacheKey, snapshotRouteFingerprint, &hints, staleState, false)
		}
		return hints, cached
	}
	if hints, cached := lookup(); cached {
		return cacheKey, hints
	}
	// The initiating caller owns the shared HTTP operation. Followers may cancel
	// their own wait without canceling that operation or blocking a refresh worker.
	resultCh := antigravityCapabilityGroup.DoChan(flightKey, func() (any, error) {
		if hints, cached := lookup(); cached {
			return hints, nil
		}
		ctx, finish, active := s.beginAntigravityAccountProbe(ctx, auth, cacheKey, flightKey, accessToken)
		if !active {
			return s.cachedAntigravityHintsForKey(auth, effectiveEndpoint, routeFingerprint, cacheKey, aicodeMode), nil
		}
		defer finish()
		revision := antigravityProbeSequence.Add(1)
		antigravityCapabilityMu.Lock()
		if !reserveAntigravityCapabilityEntryLocked(cacheKey) {
			antigravityCapabilityMu.Unlock()
			return antigravityModelCapabilityHints{}, nil
		}
		entry := antigravityCapabilityCache[cacheKey]
		entry.probeRevision, entry.lastUsed, entry.pending = revision, antigravityNowFunc(), true
		antigravityCapabilityCache[cacheKey] = entry
		antigravityCapabilityMu.Unlock()
		defer func() {
			antigravityCapabilityMu.Lock()
			current := antigravityCapabilityCache[cacheKey]
			if current.probeRevision == revision {
				current.pending = false
				antigravityCapabilityCache[cacheKey] = current
			}
			antigravityCapabilityMu.Unlock()
		}()
		select {
		case antigravityProbeSlots <- struct{}{}:
		case <-ctx.Done():
			hints, _ := lookup()
			return hints, nil
		}
		defer func() { <-antigravityProbeSlots }()
		// Re-check current credential eligibility after waiting for a probe slot,
		// since token expiry passes without emitting an auth-change notification.
		probeAuth := auth
		if s.coreManager != nil && auth.ID != "" {
			currentAuth, exists := s.coreManager.GetByID(auth.ID)
			if !exists || currentAuth == nil || currentAuth.RegistrationEpoch != auth.RegistrationEpoch {
				return s.cachedAntigravityHintsForKey(auth, effectiveEndpoint, routeFingerprint, cacheKey, aicodeMode), nil
			}
			currentToken := coreauth.AntigravityAccessToken(currentAuth)
			if currentToken != accessToken {
				return s.cachedAntigravityHintsForKey(auth, effectiveEndpoint, routeFingerprint, cacheKey, aicodeMode), nil
			}
			probeAuth = currentAuth
		}
		if ctx.Err() != nil || shouldSkipAntigravityModelProbe(probeAuth, antigravityNowFunc()) {
			return s.cachedAntigravityHintsForKey(auth, effectiveEndpoint, routeFingerprint, cacheKey, aicodeMode), nil
		}
		probeResult := s.probeAntigravityModelCapabilityHints(ctx, probeAuth, cfg, aicodeMode, v1internalURLs, proxyURL, accessToken, userAgent, cacheKey, routeFingerprint, snapshotRouteFingerprint)
		hints, status := probeResult.hints, probeResult.status
		terminalFailureKey := antigravityTerminalAuthFailureKey(probeAuth, accessToken)
		terminalAuthError := false
		terminalAuthID := probeAuth.ID
		if status == antigravityProbeStatusAuthError && probeResult.broadBearerAuthError {
			latestAuth := probeAuth
			if s.coreManager != nil && auth.ID != "" {
				if currentAuth, exists := s.coreManager.GetByID(auth.ID); exists && currentAuth != nil && currentAuth.RegistrationEpoch == auth.RegistrationEpoch {
					latestAuth = currentAuth
				}
			}
			terminalAuthError = isAntigravityRefreshTerminallyRejected(latestAuth)
			terminalAuthID = latestAuth.ID
			terminalFailureKey = antigravityTerminalAuthFailureKey(latestAuth, accessToken)
		}
		var staleTerminalCandidates []antigravityTerminalFailureRef
		var stalePublishedCandidates []antigravityPublishedSnapshotGCCandidate
		antigravityCapabilityMu.Lock()
		current := antigravityCapabilityCache[cacheKey]
		if ctx.Err() != nil || current.probeRevision != revision {
			retained := current.hints.clone()
			antigravityCapabilityMu.Unlock()
			return retained, nil
		}
		now := antigravityNowFunc()
		for key, other := range antigravityCapabilityCache {
			if key != cacheKey && !other.pending && now.Sub(other.lastUsed) > 2*antigravityCapabilityCacheTTL {
				delete(antigravityCapabilityCache, key)
			}
		}
		mgr := s.antigravityManager()
		if s != nil && !s.antigravitySnapshotsClosed {
			for authID, published := range s.antigravityPublishedSnapshots {
				if authID == probeAuth.ID {
					continue
				}
				if published.pendingRevoke || published.pendingKVClear {
					if mgr != nil {
						stalePublishedCandidates = append(stalePublishedCandidates, antigravityPublishedSnapshotGCCandidate{
							authID:                       authID,
							generation:                   published.generation,
							registeredGeneration:         published.registeredGeneration,
							pendingRevoke:                published.pendingRevoke,
							pendingRevokeRegistration:    published.pendingRevokeRegistration,
							pendingRevokeGeneration:      published.pendingRevokeGeneration,
							pendingRevokeCacheKey:        published.pendingRevokeCacheKey,
							pendingRevokeRouteFP:         published.pendingRevokeRouteFP,
							pendingKVClear:               published.pendingKVClear,
							pendingKVClearRegistration:   published.pendingKVClearRegistration,
							pendingKVClearRegistrationID: published.pendingKVClearRegistrationID,
							pendingKVClearGeneration:     published.pendingKVClearGeneration,
							pendingKVClearCacheKey:       published.pendingKVClearCacheKey,
							pendingKVClearRouteFP:        published.pendingKVClearRouteFP,
						})
					}
					continue
				}
				kvAlive := published.kvPublished && (published.cacheKey == cacheKey || antigravityCapabilityCacheHasKeyLocked(published.cacheKey))
				regAlive := published.registered && (published.registeredCacheKey == cacheKey || antigravityCapabilityCacheHasKeyLocked(published.registeredCacheKey))
				if !kvAlive && !regAlive {
					if published.registered {
						if mgr != nil {
							stalePublishedCandidates = append(stalePublishedCandidates, antigravityPublishedSnapshotGCCandidate{
								authID:                     authID,
								generation:                 published.generation,
								registered:                 true,
								registeredRegistration:     published.registeredRegistration,
								registeredGeneration:       published.registeredGeneration,
								registeredCacheKey:         published.registeredCacheKey,
								registeredRouteFingerprint: published.registeredRouteFingerprint,
							})
						}
						continue
					}
					delete(s.antigravityPublishedSnapshots, authID)
				}
			}
			for authID, fence := range s.antigravityRemovedEpochs {
				if now.Sub(fence.updatedAt) > 2*antigravityCapabilityCacheTTL {
					delete(s.antigravityRemovedEpochs, authID)
				}
			}
		}
		for key, failure := range antigravityAuthFailureCache {
			if failure.terminal {
				if s.coreManager != nil && failure.authID != "" && now.Sub(failure.lastFailure) > 2*antigravityCapabilityCacheTTL {
					staleTerminalCandidates = append(staleTerminalCandidates, antigravityTerminalFailureRef{
						key:         key,
						authID:      failure.authID,
						lastFailure: failure.lastFailure,
					})
				}
				continue
			}
			if now.Sub(failure.lastFailure) > 2*antigravityCapabilityCacheTTL {
				delete(antigravityAuthFailureCache, key)
			}
		}
		if status == antigravityProbeStatusSuccess && hints.ModelIDs != nil {
			if s.hasPendingAICodeKVClearLocked(probeAuth) && !hints.aicodeFreshlyValidated {
				stripAntigravityAICodeMetadata(&hints)
				hints.suppressAICodeMetadata = true
			}
			expiresAt := now.Add(antigravityCapabilityCacheTTL)
			hints.revision = revision
			hints.updatedAt = now
			hints.expiresAt = expiresAt
			hints.routeFingerprint = routeFingerprint
			hints.grantFingerprint = coreauth.AntigravityAuthGrantFingerprint(probeAuth)
			snapshotEnums := hints.modelEnums
			if snapshotEnums == nil {
				snapshotEnums = make(map[string]string)
			}
			current.snapshotEnums = snapshotEnums
			current.snapshotGroups = hints.thinkingGroups
			current.snapshotThinkingWebSearch = hints.thinkingWebSearch
			current.snapshotDeprecatedReroutes = hints.deprecatedModelReroutes
			current.snapshotDeprecatedEnums = hints.deprecatedModelEnums
			current.snapshotCapabilities = buildCoreModelCatalogCapabilities(hints)
			current.snapshotAICodeMeta = buildCoreAICodeCatalogMetadata(hints, snapshotRouteFingerprint)
			current.snapshotAICodeFresh = hints.aicodeFreshlyValidated
			current.snapshotEnumGrant = antigravityModelEnumGrant(probeAuth)
			current.snapshotRouteFingerprint = snapshotRouteFingerprint
			current.snapshotPublished = false
			current.checkSeededEnums = false
			hints.thinkingGroupWebSearch = extractAntigravityThinkingGroupWebSearch(hints.thinkingGroups)
			hints.explicitThinkingWebSearch = normalizeAntigravityExplicitThinkingWebSearch(hints.thinkingWebSearch)
			hints.modelEnums = nil
			hints.thinkingGroups = nil
			hints.thinkingWebSearch = nil
			current.hints, current.expiresAt, current.lastUsed = hints.clone(), expiresAt, now
			antigravityCapabilityCache[cacheKey] = current
			delete(antigravityAuthFailureCache, flightKey)
			delete(antigravityAuthFailureCache, cacheKey)
			if terminalFailureKey != "" {
				delete(antigravityAuthFailureCache, terminalFailureKey)
			}
			antigravityCapabilityMu.Unlock()
			s.pruneStaleAntigravityTerminalFailures(staleTerminalCandidates)
			s.pruneStaleAntigravityPublishedSnapshots(stalePublishedCandidates)
			return hints, nil
		}
		forceStrictAICodeClear := false
		switch status {
		case antigravityProbeStatusForbidden:
			// 403 forbidden failures persist across routine access_token rotation via cacheKey.
			antigravityAuthFailureCache[cacheKey] = nextAntigravityForbiddenFailure(antigravityAuthFailureCache[cacheKey], now, rand.Int64N)
			if hints.strictAICodeDenial {
				// Never mask a strict AICode denial (TOS_VIOLATION, AI_POLICY_REQUIRED,
				// VALIDATION_REQUIRED, etc.) with stale cached AICode config or tier.
				current.hints = antigravityModelCapabilityHints{strictAICodeDenial: true, staleRouteCleared: true, suppressAICodeMetadata: true, revision: revision}
				current.snapshotEnums = nil
				current.snapshotGroups = nil
				current.snapshotThinkingWebSearch = nil
				current.snapshotDeprecatedReroutes = nil
				current.snapshotDeprecatedEnums = nil
				current.snapshotCapabilities = nil
				current.snapshotAICodeMeta = nil
				current.snapshotAICodeFresh = false
				current.expiresAt = time.Time{}
				antigravityCapabilityCache[cacheKey] = current
				forceStrictAICodeClear = true
			}
		case antigravityProbeStatusAuthError:
			if terminalAuthError && terminalFailureKey != "" {
				// Refresh grant is terminally rejected and upstream v1internal confirmed this broad
				// access_token is unauthorized; suppress further probes for this credential+token independent of route metadata.
				delete(antigravityAuthFailureCache, flightKey)
				antigravityAuthFailureCache[terminalFailureKey] = antigravityFailureState{
					failures:    antigravityFailureMaxCount,
					lastFailure: now,
					terminal:    true,
					authID:      terminalAuthID,
				}
			} else if probeResult.broadBearerAuthError {
				// 401 unauthorized failures on the broad bearer back off longer for the same token while retrying immediately on token refresh.
				antigravityAuthFailureCache[flightKey] = nextAntigravityAuthErrorFailure(antigravityAuthFailureCache[flightKey], now, rand.Int64N)
			} else {
				// AICode-only auth failure while v1internal failed transiently (e.g. HTTP 503):
				// keep standard transient backoff so the valid broad bearer recovers promptly once v1internal returns 200.
				antigravityAuthFailureCache[flightKey] = nextAntigravityFailure(antigravityAuthFailureCache[flightKey], now, rand.Int64N)
			}
		default:
			// Missing models (including legacy capability-only responses) and transient errors
			// are not a successful catalog. Preserve last success and increase the jittered backoff.
			antigravityAuthFailureCache[flightKey] = nextAntigravityFailure(antigravityAuthFailureCache[flightKey], now, rand.Int64N)
		}
		republishStrippedAICode := false
		forceAICodeKVClear := false
		if hints.suppressAICodeMetadata && !forceStrictAICodeClear {
			// Immediately revoke stale AICode metadata (use-jetski-endpoint,
			// experiences, surfaceConfig, tier, experiment flags) on
			// LOCATION_NOT_ELIGIBLE, backend 403, or AICode auth errors even when
			// v1internal returns partial hints (ModelIDs == nil) or fails transiently
			// (for example HTTP 503), while preserving any retained v1internal model catalog.
			stripAntigravityAICodeMetadata(&current.hints)
			current.hints.aicodeFreshlyValidated = false
			current.hints.suppressAICodeMetadata = true
			current.snapshotAICodeMeta = buildCoreAICodeCatalogMetadata(current.hints, snapshotRouteFingerprint)
			current.snapshotAICodeFresh = false
			if current.hints.ModelIDs != nil {
				current.hints.revision = revision
				if current.snapshotEnums != nil {
					current.snapshotPublished = false
					republishStrippedAICode = true
				} else {
					forceAICodeKVClear = true
				}
			} else {
				forceAICodeKVClear = true
			}
			antigravityCapabilityCache[cacheKey] = current
		}
		retained := current.hints.clone()
		if status == antigravityProbeStatusSuccess && len(hints.WebSearchModelIDs) > 0 {
			retained.WebSearchModelIDs = hints.WebSearchModelIDs
		}
		staleState := s.antigravityPublishedSnapshotStaleStateLocked(probeAuth.ID, cacheKey, snapshotRouteFingerprint)
		if forceStrictAICodeClear || forceAICodeKVClear {
			staleState.forceAICodeKVClear = true
		}
		antigravityCapabilityMu.Unlock()
		s.clearStaleAntigravityRouteState(ctx, probeAuth, cacheKey, snapshotRouteFingerprint, &retained, staleState, !forceStrictAICodeClear && !republishStrippedAICode && !staleState.forceAICodeKVClear)
		if republishStrippedAICode && s.publishAntigravityModelEnumsWithResult(ctx, probeAuth, cacheKey, revision) {
			// Fall back to forced AICode KV clear when republishing the stripped
			// snapshot fails so pendingKVClearAICodeForce stays armed on KV outage.
			retryState := antigravityPublishedSnapshotStaleState{
				staleKV:            true,
				forceAICodeKVClear: true,
			}
			s.clearStaleAntigravityRouteState(ctx, probeAuth, cacheKey, snapshotRouteFingerprint, &retained, retryState, false)
		}
		s.pruneStaleAntigravityTerminalFailures(staleTerminalCandidates)
		s.pruneStaleAntigravityPublishedSnapshots(stalePublishedCandidates)
		return retained, nil
	})
	select {
	case <-ctx.Done():
		hints, _ := lookup()
		return cacheKey, hints
	case result := <-resultCh:
		if result.Err != nil || result.Val == nil {
			hints, _ := lookup()
			return cacheKey, hints
		}
		return cacheKey, result.Val.(antigravityModelCapabilityHints).clone()
	}
}

func convertSDKCapabilityHints(hints sdkauth.AntigravityModelCapabilityHints) antigravityModelCapabilityHints {
	return antigravityModelCapabilityHints{
		catalogModels:               hints.CatalogModels,
		unavailableModelIDs:         hints.UnavailableModelIDs,
		aicodeCatalogEndpoint:       hints.AICodeCatalogEndpoint,
		ModelIDs:                    hints.ModelIDs,
		WebSearchModelIDs:           hints.WebSearchModelIDs,
		modelEnums:                  hints.ModelEnums,
		thinkingGroups:              hints.ThinkingGroups,
		thinkingWebSearch:           hints.ThinkingWebSearch,
		deprecatedModelReroutes:     hints.DeprecatedModelReroutes,
		deprecatedModelEnums:        hints.DeprecatedModelEnums,
		adaptiveThinkingModelIDs:    hints.AdaptiveThinkingModelIDs,
		thoughtCirculationModelIDs:  hints.ThoughtCirculationModelIDs,
		deferredToolLoadingModelIDs: hints.DeferredToolLoadingModelIDs,
		midConversationDeveloperInstructionsModelIDs: hints.MidConversationDeveloperInstructionsModelIDs,
		modelThinkingLevels:                          hints.ModelThinkingLevels,
		tieredModelIDs:                               hints.TieredModelIDs.Clone(),
		aicodeExperiences:                            hints.AICodeExperiences,
		aicodeSurfaceConfig:                          hints.AICodeSurfaceConfig,
		aicodeUserTier:                               hints.AICodeUserTier,
		aicodeUserTierEndpoint:                       hints.AICodeUserTierEndpoint,
		aicodeExperimentFlags:                        hints.AICodeExperimentFlags,
		aicodeFlagsLoaded:                            hints.AICodeFlagsLoaded,
	}
}

func convertSDKSurfaceConfigToCore(sc *sdkauth.AICodeSurfaceConfig) *coreauth.AntigravityAICodeSurfaceConfig {
	if sc.IsEmpty() {
		return nil
	}
	convGroup := func(g *sdkauth.AICodeExperienceGroup) *coreauth.AntigravityAICodeExperienceGroup {
		if g.IsEmpty() {
			return nil
		}
		var names []string
		if len(g.ExperienceNames) > 0 {
			names = make([]string, len(g.ExperienceNames))
			for i, name := range g.ExperienceNames {
				names[i] = strings.Clone(name)
			}
		}
		return &coreauth.AntigravityAICodeExperienceGroup{
			ExperienceNames:   names,
			DefaultExperience: strings.Clone(g.DefaultExperience),
		}
	}
	out := &coreauth.AntigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    convGroup(sc.ImageGenerationExperiences),
		CommitMessageExperiences:      convGroup(sc.CommitMessageExperiences),
		WebSearchExperiences:          convGroup(sc.WebSearchExperiences),
		AgentExperiences:              convGroup(sc.AgentExperiences),
		TieredFlashLiteExperiences:    convGroup(sc.TieredFlashLiteExperiences),
		TieredFlashExperiences:        convGroup(sc.TieredFlashExperiences),
		TieredProExperiences:          convGroup(sc.TieredProExperiences),
		AudioTranscriptionExperiences: convGroup(sc.AudioTranscriptionExperiences),
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

func convertCoreSurfaceConfigToSDK(sc *coreauth.AntigravityAICodeSurfaceConfig) *sdkauth.AICodeSurfaceConfig {
	if sc.IsEmpty() {
		return nil
	}
	convGroup := func(g *coreauth.AntigravityAICodeExperienceGroup) *sdkauth.AICodeExperienceGroup {
		if g.IsEmpty() {
			return nil
		}
		var names []string
		if len(g.ExperienceNames) > 0 {
			names = make([]string, len(g.ExperienceNames))
			for i, name := range g.ExperienceNames {
				names[i] = strings.Clone(name)
			}
		}
		return &sdkauth.AICodeExperienceGroup{
			ExperienceNames:   names,
			DefaultExperience: strings.Clone(g.DefaultExperience),
		}
	}
	out := &sdkauth.AICodeSurfaceConfig{
		ImageGenerationExperiences:    convGroup(sc.ImageGenerationExperiences),
		CommitMessageExperiences:      convGroup(sc.CommitMessageExperiences),
		WebSearchExperiences:          convGroup(sc.WebSearchExperiences),
		AgentExperiences:              convGroup(sc.AgentExperiences),
		TieredFlashLiteExperiences:    convGroup(sc.TieredFlashLiteExperiences),
		TieredFlashExperiences:        convGroup(sc.TieredFlashExperiences),
		TieredProExperiences:          convGroup(sc.TieredProExperiences),
		AudioTranscriptionExperiences: convGroup(sc.AudioTranscriptionExperiences),
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

func buildCoreAICodeCatalogMetadata(hints antigravityModelCapabilityHints, snapshotRouteFP string) *coreauth.AntigravityAICodeCatalogMetadata {
	surface := convertSDKSurfaceConfigToCore(hints.aicodeSurfaceConfig)
	userTier := strings.TrimSpace(hints.aicodeUserTier)
	trimmedRouteFP := strings.TrimSpace(snapshotRouteFP)
	if len(hints.aicodeExperiences) == 0 && surface == nil && userTier == "" && len(hints.aicodeExperimentFlags) == 0 && !hints.aicodeFlagsLoaded && trimmedRouteFP == "" {
		return nil
	}
	tierEndpoint := ""
	if userTier != "" {
		tierEndpoint = coreauth.AntigravityAICodeEndpointFingerprint(hints.aicodeUserTierEndpoint)
	}
	return &coreauth.AntigravityAICodeCatalogMetadata{
		Experiences:      maps.Clone(hints.aicodeExperiences),
		SurfaceConfig:    surface,
		UserTier:         userTier,
		UserTierEndpoint: tierEndpoint,
		ExperimentFlags:  maps.Clone(hints.aicodeExperimentFlags),
		FlagsLoaded:      hints.aicodeFlagsLoaded,
		RouteFingerprint: trimmedRouteFP,
	}
}

func (s *Service) lookupVerifiedPriorAICodeMetadata(ctx context.Context, auth *coreauth.Auth, cacheKey, expectedRouteFP, expectedSnapshotRouteFP string) (coreauth.AntigravityAICodeCatalogMetadata, bool) {
	if auth == nil || strings.TrimSpace(expectedSnapshotRouteFP) == "" {
		return coreauth.AntigravityAICodeCatalogMetadata{}, false
	}
	activeGrantFP := coreauth.AntigravityAuthGrantFingerprint(auth)
	antigravityCapabilityMu.RLock()
	if s.hasPendingAICodeKVClearLocked(auth) {
		antigravityCapabilityMu.RUnlock()
		return coreauth.AntigravityAICodeCatalogMetadata{}, false
	}
	var cachedHints antigravityModelCapabilityHints
	var cachedSnapshotRouteFP string
	var cachedSnapshotMeta *coreauth.AntigravityAICodeCatalogMetadata
	var ownsKV bool
	hasCacheLookup := cacheKey != "" && expectedRouteFP != ""
	if hasCacheLookup {
		pub, ok := s.antigravityPublishedSnapshotLocked(auth.ID)
		ownsKV = ok && pub.kvPublished && pub.cacheKey == cacheKey && pub.routeFingerprint == expectedSnapshotRouteFP &&
			pub.grant == antigravityModelEnumGrant(auth) && pub.registration == auth.RegistrationEpoch
		entry := antigravityCapabilityCache[cacheKey]
		cachedHints = entry.hints.clone()
		cachedSnapshotRouteFP = entry.snapshotRouteFingerprint
		if entry.snapshotAICodeMeta != nil {
			cloned := entry.snapshotAICodeMeta.Clone()
			cachedSnapshotMeta = &cloned
		}
	}
	antigravityCapabilityMu.RUnlock()

	if hasCacheLookup {
		if cachedHints.strictAICodeDenial || (cachedHints.suppressAICodeMetadata &&
			strings.TrimSpace(cachedHints.grantFingerprint) == activeGrantFP &&
			strings.TrimSpace(cachedHints.routeFingerprint) == expectedRouteFP) {
			return coreauth.AntigravityAICodeCatalogMetadata{}, false
		}
		if cachedSnapshotMeta != nil && !cachedSnapshotMeta.IsEmpty() &&
			cachedSnapshotRouteFP == expectedSnapshotRouteFP &&
			strings.TrimSpace(cachedHints.grantFingerprint) == activeGrantFP {
			return cachedSnapshotMeta.Clone(), true
		}
		if strings.TrimSpace(cachedHints.grantFingerprint) == activeGrantFP &&
			strings.TrimSpace(cachedHints.routeFingerprint) == expectedRouteFP {
			if meta := buildCoreAICodeCatalogMetadata(cachedHints, expectedSnapshotRouteFP); meta != nil && !meta.IsEmpty() {
				return meta.Clone(), true
			}
		}
	}
	// A dispatch fingerprint alone does not distinguish proxy or legacy origin
	// changes. Reuse KV metadata only when publication owns this exact cache key.
	if !ownsKV || s.hasPendingAICodeKVClear(auth) {
		return coreauth.AntigravityAICodeCatalogMetadata{}, false
	}
	if prevMeta, okPrev := s.lookupExistingAICodeMetadata(ctx, auth); okPrev && !prevMeta.IsEmpty() {
		if strings.TrimSpace(prevMeta.RouteFingerprint) == expectedSnapshotRouteFP {
			if s.hasPendingAICodeKVClear(auth) {
				return coreauth.AntigravityAICodeCatalogMetadata{}, false
			}
			return prevMeta, true
		}
	}
	return coreauth.AntigravityAICodeCatalogMetadata{}, false
}

func convertSDKTieredModelConfigToCore(cfg *sdkauth.AntigravityTieredModelConfig) *coreauth.AntigravityTieredModelConfig {
	if cfg.IsEmpty() {
		return nil
	}
	cloneSlice := func(in []string) []string {
		if len(in) == 0 {
			return nil
		}
		out := make([]string, len(in))
		for i, v := range in {
			out[i] = strings.Clone(v)
		}
		return out
	}
	return &coreauth.AntigravityTieredModelConfig{
		FlashLite: cloneSlice(cfg.FlashLite),
		Flash:     cloneSlice(cfg.Flash),
		Pro:       cloneSlice(cfg.Pro),
	}
}

func convertCoreTieredModelConfigToSDK(cfg *coreauth.AntigravityTieredModelConfig) *sdkauth.AntigravityTieredModelConfig {
	if cfg.IsEmpty() {
		return nil
	}
	cloneSlice := func(in []string) []string {
		if len(in) == 0 {
			return nil
		}
		out := make([]string, len(in))
		for i, v := range in {
			out[i] = strings.Clone(v)
		}
		return out
	}
	return &sdkauth.AntigravityTieredModelConfig{
		FlashLite: cloneSlice(cfg.FlashLite),
		Flash:     cloneSlice(cfg.Flash),
		Pro:       cloneSlice(cfg.Pro),
	}
}

func buildCoreModelCatalogCapabilities(hints antigravityModelCapabilityHints) *coreauth.AntigravityModelCatalogCapabilities {
	var catalogModelIDs map[string]struct{}
	if len(hints.ModelIDs) > 0 {
		enumIDs := make(map[string]struct{}, len(hints.modelEnums))
		for id, enum := range hints.modelEnums {
			if strings.TrimSpace(enum) != "" {
				if norm := normalizeAntigravityFetchedModelID(id); norm != "" {
					enumIDs[norm] = struct{}{}
				}
			}
		}
		for id := range hints.ModelIDs {
			norm := normalizeAntigravityFetchedModelID(id)
			if norm == "" {
				continue
			}
			if _, hasEnum := enumIDs[norm]; hasEnum {
				continue
			}
			if _, denied := hints.unavailableModelIDs[norm]; denied {
				continue
			}
			if _, _, isGeminiVariant := antigravitycatalog.BareGeminiFamilyID(norm); !isGeminiVariant && !antigravitycatalog.IsBareGeminiFamilyID(norm) {
				continue
			}
			if catalogModelIDs == nil {
				catalogModelIDs = make(map[string]struct{})
			}
			catalogModelIDs[norm] = struct{}{}
		}
	}
	if len(catalogModelIDs) == 0 &&
		len(hints.adaptiveThinkingModelIDs) == 0 &&
		len(hints.thoughtCirculationModelIDs) == 0 &&
		len(hints.deferredToolLoadingModelIDs) == 0 &&
		len(hints.midConversationDeveloperInstructionsModelIDs) == 0 &&
		len(hints.modelThinkingLevels) == 0 &&
		hints.tieredModelIDs.IsEmpty() {
		return nil
	}
	return &coreauth.AntigravityModelCatalogCapabilities{
		CatalogModelIDs:                              catalogModelIDs,
		AdaptiveThinkingModelIDs:                     maps.Clone(hints.adaptiveThinkingModelIDs),
		ThoughtCirculationModelIDs:                   maps.Clone(hints.thoughtCirculationModelIDs),
		DeferredToolLoadingModelIDs:                  maps.Clone(hints.deferredToolLoadingModelIDs),
		MidConversationDeveloperInstructionsModelIDs: maps.Clone(hints.midConversationDeveloperInstructionsModelIDs),
		ModelThinkingLevels:                          maps.Clone(hints.modelThinkingLevels),
		TieredModelIDs:                               convertSDKTieredModelConfigToCore(hints.tieredModelIDs),
	}
}

func mergeAntigravityCatalogModelSet(dst *map[string]struct{}, src map[string]struct{}) {
	if len(src) == 0 {
		return
	}
	if *dst == nil {
		*dst = make(map[string]struct{}, len(src))
	}
	for id := range src {
		normID := normalizeAntigravityFetchedModelID(id)
		if normID != "" {
			(*dst)[normID] = struct{}{}
		}
	}
}

func mergeAntigravityCatalogCapabilitiesIntoHints(hints *antigravityModelCapabilityHints, caps coreauth.AntigravityModelCatalogCapabilities) {
	if hints == nil || caps.IsEmpty() {
		return
	}
	mergeAntigravityCatalogModelSet(&hints.adaptiveThinkingModelIDs, caps.AdaptiveThinkingModelIDs)
	mergeAntigravityCatalogModelSet(&hints.thoughtCirculationModelIDs, caps.ThoughtCirculationModelIDs)
	mergeAntigravityCatalogModelSet(&hints.deferredToolLoadingModelIDs, caps.DeferredToolLoadingModelIDs)
	mergeAntigravityCatalogModelSet(&hints.midConversationDeveloperInstructionsModelIDs, caps.MidConversationDeveloperInstructionsModelIDs)
	if len(caps.ModelThinkingLevels) > 0 {
		if hints.modelThinkingLevels == nil {
			hints.modelThinkingLevels = make(map[string]string, len(caps.ModelThinkingLevels))
		}
		for id, level := range caps.ModelThinkingLevels {
			normID := normalizeAntigravityFetchedModelID(id)
			if normID == "" || strings.TrimSpace(level) == "" {
				continue
			}
			if _, exists := hints.modelThinkingLevels[normID]; !exists {
				hints.modelThinkingLevels[normID] = strings.Clone(strings.TrimSpace(level))
			}
		}
	}
	if hints.tieredModelIDs.IsEmpty() && !caps.TieredModelIDs.IsEmpty() {
		hints.tieredModelIDs = convertCoreTieredModelConfigToSDK(caps.TieredModelIDs)
	}
}

func (s *Service) lookupExistingModelCapabilities(ctx context.Context, auth *coreauth.Auth) (coreauth.AntigravityModelCatalogCapabilities, bool) {
	if auth == nil {
		return coreauth.AntigravityModelCatalogCapabilities{}, false
	}
	if s != nil && s.coreManager != nil {
		return s.coreManager.LookupAntigravityModelCapabilities(ctx, auth)
	}
	return coreauth.LookupAntigravityModelCapabilities(ctx, auth)
}

func (s *Service) hydrateAntigravityCapabilityHintsFromKV(ctx context.Context, auth *coreauth.Auth, hints *antigravityModelCapabilityHints) bool {
	if auth == nil || hints == nil {
		return false
	}
	caps, ok := s.lookupExistingModelCapabilities(ctx, auth)
	if !ok || caps.IsEmpty() {
		return false
	}
	mergeAntigravityCatalogCapabilitiesIntoHints(hints, caps)
	return true
}

func (s *Service) lookupExistingAICodeMetadata(ctx context.Context, auth *coreauth.Auth) (coreauth.AntigravityAICodeCatalogMetadata, bool) {
	if auth == nil {
		return coreauth.AntigravityAICodeCatalogMetadata{}, false
	}
	if s != nil && s.coreManager != nil {
		return s.coreManager.LookupAntigravityAICodeSnapshot(ctx, auth)
	}
	return coreauth.LookupAntigravityAICodeSnapshot(ctx, auth)
}

func antigravityAICodeProbeCredentialKey(auth *coreauth.Auth, refreshToken string) string {
	if auth == nil || strings.TrimSpace(refreshToken) == "" {
		return ""
	}
	return helps.AntigravityAICodeCacheKey(auth, "")
}

func isAntigravityAICodeScopeCooldown(credKey string, now time.Time) bool {
	if credKey == "" {
		return false
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	return helps.IsAntigravityAICodeScopeCooldown(credKey, now)
}

func markAntigravityAICodeScopeInsufficient(credKey string, now time.Time) {
	if credKey == "" {
		return
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	helps.MarkAntigravityAICodeScopeMissing(credKey, now, antigravityAICodeScopeCooldown)
}

func (s *Service) warnAntigravitySignOutMissingAICodeScope(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, mode, credKey string, flags map[string]bool, now time.Time) {
	if auth == nil || strings.TrimSpace(credKey) == "" {
		return
	}
	effectiveFlags := flags
	if effectiveFlags == nil && ctx != nil {
		if meta, ok := s.lookupExistingAICodeMetadata(ctx, auth); ok {
			routeMatch := true
			if meta.RouteFingerprint != "" {
				var expectedFP string
				if strings.TrimSpace(mode) != "" {
					expectedFP = coreauth.AntigravitySnapshotRouteFingerprintForMode(auth, mode)
				} else if cfg != nil {
					expectedFP = coreauth.AntigravitySnapshotRouteFingerprint(auth, cfg)
				}
				if expectedFP != "" && meta.RouteFingerprint != expectedFP {
					routeMatch = false
				}
			}
			if routeMatch {
				effectiveFlags = meta.ExperimentFlags
			}
		}
	}
	if len(effectiveFlags) == 0 {
		return
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	helps.WarnSignOutMissingAICodeScopeIfEnabled(auth.ID, credKey, effectiveFlags, now, antigravityAICodeScopeCooldown)
}

func getFreshAntigravityAICodeToken(credKey string, now time.Time) (string, bool) {
	return getFreshAntigravityAICodeTokenForScope(credKey, antigravity.AICodeScope, now)
}

// getFreshAntigravityAICodeTokenForScope returns the cached token only when it
// was minted for tokenScope. A credential whose route changed keeps its cache
// key, so a token minted for the previous route must read as a miss.
func getFreshAntigravityAICodeTokenForScope(credKey, tokenScope string, now time.Time) (string, bool) {
	if credKey == "" {
		return "", false
	}
	antigravityAICodeTokenCacheMu.Lock()
	defer antigravityAICodeTokenCacheMu.Unlock()
	entry, ok := antigravityAICodeTokenCache.Get(credKey)
	if !ok || entry.accessToken == "" || !antigravity.AICodeTokenScopeMatches(entry.scope, tokenScope) {
		return "", false
	}
	if entry.expiresAt.After(now.Add(antigravityAICodeTokenRefreshBuffer)) {
		return entry.accessToken, true
	}
	return "", false
}

func evictAntigravityAICodeToken(credKey string) {
	if credKey == "" {
		return
	}
	antigravityAICodeTokenCacheMu.Lock()
	antigravityAICodeTokenCache.Delete(credKey)
	antigravityAICodeTokenCacheMu.Unlock()
}

func evictAntigravityAICodeTokenIfMatch(credKey, failedToken string) {
	if credKey == "" {
		return
	}
	failedToken = strings.TrimSpace(failedToken)
	if failedToken == "" {
		evictAntigravityAICodeToken(credKey)
		return
	}
	antigravityAICodeTokenCacheMu.Lock()
	defer antigravityAICodeTokenCacheMu.Unlock()
	entry, ok := antigravityAICodeTokenCache.Get(credKey)
	if !ok || entry.accessToken == "" {
		return
	}
	if subtle.ConstantTimeCompare([]byte(entry.accessToken), []byte(failedToken)) == 1 {
		antigravityAICodeTokenCache.Delete(credKey)
	}
}

func skipAntigravityAICodeProbeForTOS(auth *coreauth.Auth, cfg *config.Config) bool {
	return cfg != nil && cfg.Antigravity.SkipRefreshOnTOSViolation && coreauth.HasAntigravityTOSViolation(auth)
}

func newAntigravityAICodeProbeTokenClient(proxyURL string) (*http.Client, func(), error) {
	transport, mode, errProxy := proxyutil.BuildHTTPTransport(strings.TrimSpace(proxyURL))
	if errProxy != nil {
		return nil, func() {}, errProxy
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if transport == nil {
		if mode == proxyutil.ModeInherit {
			if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
				transport = base.Clone()
			} else {
				// Always construct an isolated HTTP/1.1 transport even when an embedder replaces
				// http.DefaultTransport with a non-*http.Transport RoundTripper, so refresh_token
				// exchanges never fall back to Transport: nil.
				transport = &http.Transport{
					Proxy: http.ProxyFromEnvironment,
					DialContext: (&net.Dialer{
						Timeout:   30 * time.Second,
						KeepAlive: 30 * time.Second,
					}).DialContext,
					MaxIdleConns:          100,
					IdleConnTimeout:       90 * time.Second,
					TLSHandshakeTimeout:   10 * time.Second,
					ExpectContinueTimeout: 1 * time.Second,
				}
			}
		} else {
			transport = &http.Transport{}
		}
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	transport.Protocols = &protocols
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	} else {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	}
	transport.TLSClientConfig.NextProtos = nil
	client.Transport = transport
	return client, transport.CloseIdleConnections, nil
}

func acquireAntigravityAICodeAccessToken(ctx context.Context, credKey, refreshToken, proxyURL string, userAgents ...string) (string, sdkauth.AntigravityProbeStatus, error) {
	return acquireAntigravityAICodeAccessTokenForScope(ctx, credKey, refreshToken, proxyURL, nil, antigravity.AICodeScope, userAgents...)
}

// acquireAntigravityAICodeAccessTokenForScope mints the downscoped token an
// AICode route accepts (see antigravity.AICodeTokenScope), using the OAuth
// client credentials matching metadata.
func acquireAntigravityAICodeAccessTokenForScope(ctx context.Context, credKey, refreshToken, proxyURL string, metadata map[string]any, tokenScope string, userAgents ...string) (string, sdkauth.AntigravityProbeStatus, error) {
	now := antigravityNowFunc()
	if isAntigravityAICodeScopeCooldown(credKey, now) {
		return "", sdkauth.AntigravityProbeStatusScopeInsufficient, fmt.Errorf("aicode scope cooldown active")
	}
	if cached, ok := getFreshAntigravityAICodeTokenForScope(credKey, tokenScope, now); ok {
		return cached, sdkauth.AntigravityProbeStatusSuccess, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return "", sdkauth.AntigravityProbeStatusTransientError, errCtx
	}

	type tokenFlightResult struct {
		token  string
		status sdkauth.AntigravityProbeStatus
	}
	// The flight is partitioned by scope so a mint for one route never answers a
	// caller that needs the token of another.
	flightCh := antigravityAICodeTokenGroup.Load().DoChan(antigravity.AICodeTokenFlightKey(credKey, tokenScope), func() (any, error) {
		flightNow := antigravityNowFunc()
		exchangeGuard, cooldownActive := helps.BeginAntigravityAICodeTokenExchange(credKey, flightNow)
		if cooldownActive {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, fmt.Errorf("aicode scope cooldown active")
		}
		defer exchangeGuard.Finish()
		if cached, ok := getFreshAntigravityAICodeTokenForScope(credKey, tokenScope, flightNow); ok {
			return tokenFlightResult{token: cached, status: sdkauth.AntigravityProbeStatusSuccess}, nil
		}

		client, cleanup, errClient := newAntigravityAICodeProbeTokenClient(proxyURL)
		if errClient != nil {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("build aicode token client: %w", errClient)
		}
		defer cleanup()

		// Detach caller cancellation so one caller timing out or canceling does not
		// abort other singleflight waiters sharing this credential acquisition.
		tokenCtx, cancelToken := context.WithTimeout(context.WithoutCancel(ctx), antigravityAICodeTokenRequestTimeout)
		defer cancelToken()

		var ua string
		if len(userAgents) > 0 {
			ua = userAgents[0]
		}
		httpReq, errReq := sdkauth.NewAntigravityAICodeGrantRequestForScope(tokenCtx, antigravityAICodeTokenEndpoint, refreshToken, ua, metadata, tokenScope)
		if errReq != nil {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("create aicode token request: %w", errReq)
		}

		reqStart := antigravityNowFunc()
		resp, errHTTP := client.Do(httpReq)
		if errHTTP != nil {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("execute aicode token request: %w", errHTTP)
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("antigravity aicode token exchange: close body error: %v", errClose)
			}
		}()

		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, antigravity.AICodeTokenMaxResponseBytes+1))
		if errRead != nil || len(bodyBytes) > antigravity.AICodeTokenMaxResponseBytes {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("read aicode token response failed")
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError(bodyBytes)
			if (hasRPC && rpcErr.IsScopeInsufficientForHTTPStatus(resp.StatusCode)) ||
				helps.IsAICodeInsufficientScopeError(resp.StatusCode, bodyBytes) {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, fmt.Errorf("aicode token exchange rejected for missing scope")
			}
			status := sdkauth.AntigravityProbeStatusTransientError
			if resp.StatusCode == http.StatusUnauthorized ||
				antigravity.ParseTerminalOAuthGrantError(resp.StatusCode, bodyBytes) != "" {
				status = sdkauth.AntigravityProbeStatusAuthError
			}
			return tokenFlightResult{status: status}, fmt.Errorf("aicode token exchange failed with status %d", resp.StatusCode)
		}
		if rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError(bodyBytes); hasRPC {
			mappedStatus := antigravity.MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
			if rpcErr.IsScopeInsufficientForHTTPStatus(mappedStatus) {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, fmt.Errorf("aicode token exchange in-band scope error")
			}
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("aicode token exchange in-band error: %s", rpcErr.Summary())
		}
		accessToken, expiresIn, errGrant := antigravity.ParseAICodeTokenGrantForScope(bodyBytes, tokenScope)
		if errors.Is(errGrant, antigravity.ErrUnusableAICodeTokenGrant) {
			markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, errGrant
		}
		if errors.Is(errGrant, antigravity.ErrInvalidAICodeToken) {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusAuthError}, errGrant
		}
		if errGrant != nil {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, errGrant
		}
		expiresAt := antigravity.AICodeTokenExpiresAt(reqStart, expiresIn)
		commitNow := antigravityNowFunc()
		if !expiresAt.After(commitNow) {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusAuthError}, antigravity.ErrInvalidAICodeToken
		}
		if !helps.CommitAntigravityAICodeTokenIfUnchanged(exchangeGuard, commitNow, func() {
			antigravityAICodeTokenCacheMu.Lock()
			antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
				accessToken: accessToken,
				scope:       tokenScope,
				expiresAt:   expiresAt,
			})
			antigravityAICodeTokenCacheMu.Unlock()
		}) {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, fmt.Errorf("aicode scope cooldown activated during token exchange")
		}
		return tokenFlightResult{token: accessToken, status: sdkauth.AntigravityProbeStatusSuccess}, nil
	})
	if hook := antigravityAICodeTokenFlightRegisteredHook; hook != nil {
		hook(credKey)
	}
	select {
	case <-ctx.Done():
		return "", sdkauth.AntigravityProbeStatusTransientError, ctx.Err()
	case sfRes := <-flightCh:
		if res, ok := sfRes.Val.(tokenFlightResult); ok {
			if sfRes.Err != nil {
				return "", res.status, sfRes.Err
			}
			return res.token, res.status, nil
		}
		return "", sdkauth.AntigravityProbeStatusTransientError, sfRes.Err
	}
}

func antigravityAutoSelectsAICode(cfg *sdkauth.AICodeConfigResponse) bool {
	jetski, _ := cfg.BoolFlag(coreauth.AntigravityAICodeFlagUseJetskiEndpoint)
	migrate, _ := cfg.BoolFlag(coreauth.AntigravityAICodeFlagEnableInferenceTrafficMigration)
	preprod, _ := cfg.BoolFlag(coreauth.AntigravityAICodeFlagUsePreprodEndpoint)
	return jetski || migrate || preprod
}

// antigravityBusinessProbeTier turns the result of a Business AICode licence
// lookup into the licences and the tier the catalog request must send. The live
// tier of the credential's project outranks the tier stored at login, and an
// operator's tier attribute outranks both. A failed lookup keeps the stored
// tier and returns no licences.
func antigravityBusinessProbeTier(auth *coreauth.Auth, storedTier string, licenses *sdkauth.AICodeLicensesResponse, status sdkauth.AntigravityProbeStatus, errFetch error) (*sdkauth.AICodeLicensesResponse, string) {
	if errFetch != nil || status != sdkauth.AntigravityProbeStatusSuccess || licenses == nil {
		log.Debugf("antigravity aicode probe: licence lookup before fetchConfig failed (%v); using the stored tier: %v", status, errFetch)
		return nil, storedTier
	}
	return licenses, helps.AntigravityAICodeUserTierWithSelection(auth, coreauth.AntigravityModelSelection{AICodeUserTier: licenses.PrimaryUserTier()})
}

func (s *Service) probeAntigravityAICodeControlPlane(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, mode, proxyURL, userAgent string) (*sdkauth.AICodeConfigResponse, *sdkauth.AICodeLicensesResponse, string, antigravityAICodeProbeOutcome, antigravityAICodeLicenseOutcome) {
	if auth == nil || auth.AuthKind() == coreauth.AuthKindAPIKey || skipAntigravityAICodeProbeForTOS(auth, cfg) {
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	refreshToken := antigravityProbeRefreshGrant(auth)
	if refreshToken == "" || (auth.RequiresSignIn && auth.RejectedRefreshToken == refreshToken) {
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	credKey := antigravityAICodeProbeCredentialKey(auth, refreshToken)
	if helps.HasAntigravityAICodeBareDenial(credKey, antigravityNowFunc()) {
		return nil, nil, "", antigravityAICodeProbeBackendPermissionDenied, antigravityAICodeLicenseNotAttempted
	}
	if now := antigravityNowFunc(); isAntigravityAICodeScopeCooldown(credKey, now) {
		s.warnAntigravitySignOutMissingAICodeScope(ctx, auth, cfg, mode, credKey, nil, now)
		return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
	}

	tokenUA := ""
	if cfg != nil && cfg.Antigravity.UserAgentPlatform != "" {
		tokenUA = userAgent
	}
	baseURL, hasExplicitBaseURL := resolveAntigravityAICodeProbeBaseURL(auth)
	// Business AICode rejects the AICode-only token the consumer hosts require.
	tokenScope := antigravity.AICodeTokenScope(helps.IsAntigravityBusinessAICodeHost(baseURL))
	aicodeToken, tokStatus, errTok := acquireAntigravityAICodeAccessTokenForScope(ctx, credKey, refreshToken, proxyURL, auth.Metadata, tokenScope, tokenUA)
	if errTok != nil || tokStatus != sdkauth.AntigravityProbeStatusSuccess || aicodeToken == "" {
		switch tokStatus {
		case sdkauth.AntigravityProbeStatusScopeInsufficient:
			s.warnAntigravitySignOutMissingAICodeScope(ctx, auth, cfg, mode, credKey, nil, antigravityNowFunc())
			return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
		case sdkauth.AntigravityProbeStatusAuthError:
			log.Warnf("antigravity aicode probe: downscoped token acquisition returned auth error: %v", errTok)
			return nil, nil, "", antigravityAICodeProbeAuthError, antigravityAICodeLicenseNotAttempted
		default:
			log.Warnf("antigravity aicode probe: downscoped token acquisition failed: %v", errTok)
			return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
		}
	}

	quotaProject := resolveAntigravityAICodeProbeQuotaProject(auth)

	probeReq := sdkauth.AICodeProbeRequest{
		HTTPClient:      s.antigravitySharedProbeClient(ctx, cfg, auth),
		BaseURL:         baseURL,
		ProxyURL:        proxyURL,
		AccessToken:     aicodeToken,
		QuotaProject:    quotaProject,
		UserAgent:       userAgent,
		AuthMode:        helps.AntigravityAuthMode(auth),
		UserTier:        helps.AntigravityAICodeUserTier(auth),
		LicenseLocation: coreauth.AntigravityLicenseLocation(auth),
	}
	classifyConfigFailure := func(stage string, cfgStatus sdkauth.AntigravityProbeStatus, errCfg error, flags map[string]bool) antigravityAICodeProbeOutcome {
		switch cfgStatus {
		case sdkauth.AntigravityProbeStatusUnsupported:
			return antigravityAICodeProbeUnsupported
		case sdkauth.AntigravityProbeStatusRateLimited:
			return antigravityAICodeProbeRateLimited
		case sdkauth.AntigravityProbeStatusScopeInsufficient:
			now := antigravityNowFunc()
			markAntigravityAICodeScopeInsufficient(credKey, now)
			s.warnAntigravitySignOutMissingAICodeScope(ctx, auth, cfg, mode, credKey, flags, now)
			return antigravityAICodeProbeScopeCooldown
		case sdkauth.AntigravityProbeStatusLocationNotEligible:
			log.Warnf("antigravity aicode probe: %s returned LOCATION_NOT_ELIGIBLE; rejecting AICode catalog: %v", stage, errCfg)
			return antigravityAICodeProbeLocationNotEligible
		case sdkauth.AntigravityProbeStatusBackendPermissionDenied:
			helps.RememberAntigravityAICodeBareDenial(credKey, antigravityNowFunc())
			log.Warnf("antigravity aicode probe: %s returned backend 403 PERMISSION_DENIED; rejecting AICode catalog: %v", stage, errCfg)
			return antigravityAICodeProbeBackendPermissionDenied
		case sdkauth.AntigravityProbeStatusForbidden:
			log.Warnf("antigravity aicode probe: %s returned strict forbidden denial: %v", stage, errCfg)
			return antigravityAICodeProbeStrictDenial
		case sdkauth.AntigravityProbeStatusUnauthorized:
			evictAntigravityAICodeTokenIfMatch(credKey, probeReq.AccessToken)
			log.Warnf("antigravity aicode probe: %s returned unauthorized: %v", stage, errCfg)
			return antigravityAICodeProbeAuthError
		default:
			log.Warnf("antigravity aicode probe: %s failed: %v", stage, errCfg)
			return antigravityAICodeProbeTransientError
		}
	}

	retried401 := false
	refreshTokenOn401 := func(failedToken string, flags map[string]bool) (retried bool, failureOutcome antigravityAICodeProbeOutcome) {
		if retried401 {
			return false, antigravityAICodeProbeSkipped
		}
		retried401 = true
		evictAntigravityAICodeTokenIfMatch(credKey, failedToken)
		freshToken, freshStatus, errFresh := acquireAntigravityAICodeAccessTokenForScope(ctx, credKey, refreshToken, proxyURL, auth.Metadata, tokenScope, tokenUA)
		if errFresh != nil || freshStatus != sdkauth.AntigravityProbeStatusSuccess || freshToken == "" {
			switch freshStatus {
			case sdkauth.AntigravityProbeStatusScopeInsufficient:
				s.warnAntigravitySignOutMissingAICodeScope(ctx, auth, cfg, mode, credKey, flags, antigravityNowFunc())
				return false, antigravityAICodeProbeScopeCooldown
			case sdkauth.AntigravityProbeStatusAuthError:
				log.Warnf("antigravity aicode probe: post-401 token refresh returned auth error: %v", errFresh)
				return false, antigravityAICodeProbeAuthError
			default:
				log.Warnf("antigravity aicode probe: post-401 token refresh failed: %v", errFresh)
				return false, antigravityAICodeProbeAuthError
			}
		}
		if failedToken != "" && subtle.ConstantTimeCompare([]byte(freshToken), []byte(failedToken)) == 1 {
			evictAntigravityAICodeTokenIfMatch(credKey, freshToken)
			return false, antigravityAICodeProbeAuthError
		}
		probeReq.AccessToken = freshToken
		return true, antigravityAICodeProbeSkipped
	}

	// Business AICode requires the licence tier on fetchConfig. Read the licence
	// first, so a tier that changed since the login does not deny the catalog
	// with no way to discover the new one. A 401 here spends the probe's one
	// token refresh and reads the licence again; otherwise an expired cached
	// token would send the stale stored tier and waste the retry on fetchConfig.
	var businessLicenses *sdkauth.AICodeLicensesResponse
	if helps.IsAntigravityBusinessAICodeHost(probeReq.BaseURL) {
		licResp, licStatus, errLic := sdkauth.FetchAICodeLicenses(ctx, probeReq)
		if licStatus == sdkauth.AntigravityProbeStatusUnauthorized {
			retried, failureOutcome := refreshTokenOn401(probeReq.AccessToken, nil)
			if !retried && failureOutcome != antigravityAICodeProbeSkipped {
				if failureOutcome == antigravityAICodeProbeScopeCooldown {
					return nil, nil, "", failureOutcome, antigravityAICodeLicenseScopeInsufficient
				}
				return nil, nil, "", failureOutcome, antigravityAICodeLicenseTransientError
			}
			if retried {
				licResp, licStatus, errLic = sdkauth.FetchAICodeLicenses(ctx, probeReq)
			}
		}
		businessLicenses, probeReq.UserTier = antigravityBusinessProbeTier(auth, probeReq.UserTier, licResp, licStatus, errLic)
	}

	cfgResp, cfgStatus, errCfg := sdkauth.FetchAICodeConfig(ctx, probeReq)
	if (errCfg != nil || cfgStatus != sdkauth.AntigravityProbeStatusSuccess || cfgResp == nil) &&
		cfgStatus == sdkauth.AntigravityProbeStatusUnauthorized {
		retried, failureOutcome := refreshTokenOn401(probeReq.AccessToken, nil)
		if !retried && failureOutcome != antigravityAICodeProbeSkipped {
			return nil, nil, "", failureOutcome, antigravityAICodeLicenseNotAttempted
		}
		if retried {
			cfgResp, cfgStatus, errCfg = sdkauth.FetchAICodeConfig(ctx, probeReq)
			if cfgStatus == sdkauth.AntigravityProbeStatusUnsupported || cfgStatus == sdkauth.AntigravityProbeStatusTransientError {
				return nil, nil, "", antigravityAICodeProbeAuthError, antigravityAICodeLicenseNotAttempted
			}
		}
	}
	if errCfg != nil || cfgStatus != sdkauth.AntigravityProbeStatusSuccess || cfgResp == nil {
		return nil, nil, "", classifyConfigFailure("fetchConfig", cfgStatus, errCfg, nil), antigravityAICodeLicenseNotAttempted
	}

	// Prod/Preprod consistency protection: when prod enables preprod without an explicit
	// endpoint override, confirm and adopt config from the preprod endpoint.
	if preprodEnabled, _ := cfgResp.BoolFlag(coreauth.AntigravityAICodeFlagUsePreprodEndpoint); !hasExplicitBaseURL && preprodEnabled {
		preprodReq := probeReq
		preprodReq.BaseURL = strings.TrimRight(strings.TrimSpace(antigravityAICodePreprodEndpoint), "/")
		preprodResp, preprodStatus, errPreprod := sdkauth.FetchAICodeConfig(ctx, preprodReq)
		if (errPreprod != nil || preprodStatus != sdkauth.AntigravityProbeStatusSuccess || preprodResp == nil) &&
			preprodStatus == sdkauth.AntigravityProbeStatusUnauthorized {
			retried, failureOutcome := refreshTokenOn401(preprodReq.AccessToken, cfgResp.BoolFlags)
			if !retried && failureOutcome != antigravityAICodeProbeSkipped {
				return nil, nil, "", failureOutcome, antigravityAICodeLicenseNotAttempted
			}
			if retried {
				preprodReq.AccessToken = probeReq.AccessToken
				preprodResp, preprodStatus, errPreprod = sdkauth.FetchAICodeConfig(ctx, preprodReq)
				if preprodStatus == sdkauth.AntigravityProbeStatusUnsupported || preprodStatus == sdkauth.AntigravityProbeStatusTransientError {
					return nil, nil, "", antigravityAICodeProbeAuthError, antigravityAICodeLicenseNotAttempted
				}
			}
		}
		if errPreprod != nil || preprodStatus != sdkauth.AntigravityProbeStatusSuccess || preprodResp == nil {
			return nil, nil, "", classifyConfigFailure("preprod fetchConfig", preprodStatus, errPreprod, cfgResp.BoolFlags), antigravityAICodeLicenseNotAttempted
		}
		if preprodStillEnabled, _ := preprodResp.BoolFlag(coreauth.AntigravityAICodeFlagUsePreprodEndpoint); !preprodStillEnabled {
			log.Warn("antigravity aicode probe: contradictory prod/preprod flag state (preprod returned use-aicode-preprod-endpoint=false); treating as transient error")
			return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
		}
		cfgResp = preprodResp
		probeReq.BaseURL = preprodReq.BaseURL
	}

	// Enforce all 4 Hub 2.36.0 fetchConfig catalog validation gates BEFORE
	// merging or publishing AICode catalog hints so incomplete/corrupt configs
	// (e.g. {} or malformed model enums) fall back to preserve v1internal.
	if errCatalog := sdkauth.ValidateAICodeConfigCatalog(cfgResp); errCatalog != nil {
		if errors.Is(errCatalog, sdkauth.ErrAICodeCatalogUnavailable) {
			return nil, nil, "", antigravityAICodeProbeStrictDenial, antigravityAICodeLicenseNotAttempted
		}
		log.Warnf("antigravity aicode probe: fetchConfig failed catalog validation gates (%v); preserving v1internal catalog", errCatalog)
		return nil, nil, "", antigravityAICodeProbeCatalogInvalid, antigravityAICodeLicenseNotAttempted
	}

	var licensesResp *sdkauth.AICodeLicensesResponse
	licenseOutcome := antigravityAICodeLicenseNotAttempted
	fetchLicensesFlag, _ := cfgResp.BoolFlag(antigravityAICodeFlagUseFetchLicenses)
	if mode == internalconfig.AntigravityAICodeEndpointModeV1Alpha || (fetchLicensesFlag && antigravityAutoSelectsAICode(cfgResp)) {
		// A Business probe already read the licence it sent the tier of.
		licResp, licStatus, errLic := businessLicenses, sdkauth.AntigravityProbeStatusSuccess, error(nil)
		if licResp == nil {
			licResp, licStatus, errLic = sdkauth.FetchAICodeLicenses(ctx, probeReq)
		}
		if (errLic != nil || licStatus != sdkauth.AntigravityProbeStatusSuccess || licResp == nil) &&
			licStatus == sdkauth.AntigravityProbeStatusUnauthorized {
			retried, failureOutcome := refreshTokenOn401(probeReq.AccessToken, cfgResp.BoolFlags)
			if !retried && failureOutcome != antigravityAICodeProbeSkipped {
				if failureOutcome == antigravityAICodeProbeScopeCooldown {
					return nil, nil, "", failureOutcome, antigravityAICodeLicenseScopeInsufficient
				}
				return nil, nil, "", failureOutcome, antigravityAICodeLicenseTransientError
			}
			if retried {
				licResp, licStatus, errLic = sdkauth.FetchAICodeLicenses(ctx, probeReq)
				if licStatus == sdkauth.AntigravityProbeStatusUnsupported || licStatus == sdkauth.AntigravityProbeStatusTransientError {
					return nil, nil, "", antigravityAICodeProbeAuthError, antigravityAICodeLicenseTransientError
				}
			}
		}
		if errLic != nil || licStatus != sdkauth.AntigravityProbeStatusSuccess || licResp == nil {
			switch licStatus {
			case sdkauth.AntigravityProbeStatusScopeInsufficient:
				now := antigravityNowFunc()
				markAntigravityAICodeScopeInsufficient(credKey, now)
				s.warnAntigravitySignOutMissingAICodeScope(ctx, auth, cfg, mode, credKey, cfgResp.BoolFlags, now)
				return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseScopeInsufficient
			case sdkauth.AntigravityProbeStatusLocationNotEligible:
				log.Warnf("antigravity aicode probe: fetchLicenses returned LOCATION_NOT_ELIGIBLE; rejecting AICode catalog: %v", errLic)
				return nil, nil, "", antigravityAICodeProbeLocationNotEligible, antigravityAICodeLicenseLocationNotEligible
			case sdkauth.AntigravityProbeStatusBackendPermissionDenied:
				helps.RememberAntigravityAICodeBareDenial(credKey, antigravityNowFunc())
				log.Warnf("antigravity aicode probe: fetchLicenses returned backend 403 PERMISSION_DENIED; rejecting AICode catalog: %v", errLic)
				return nil, nil, "", antigravityAICodeProbeBackendPermissionDenied, antigravityAICodeLicenseBackendPermissionDenied
			case sdkauth.AntigravityProbeStatusForbidden:
				log.Warnf("antigravity aicode probe: fetchLicenses returned strict forbidden denial: %v", errLic)
				return nil, nil, "", antigravityAICodeProbeStrictDenial, antigravityAICodeLicenseStrictDenial
			case sdkauth.AntigravityProbeStatusUnauthorized:
				evictAntigravityAICodeTokenIfMatch(credKey, probeReq.AccessToken)
				return nil, nil, "", antigravityAICodeProbeAuthError, antigravityAICodeLicenseTransientError
			case sdkauth.AntigravityProbeStatusRateLimited:
				return nil, nil, "", antigravityAICodeProbeRateLimited, antigravityAICodeLicenseTransientError
			default:
				licenseOutcome = antigravityAICodeLicenseTransientError
				log.Warnf("antigravity aicode probe: fetchLicenses failed (retaining fetchConfig): %v", errLic)
			}
		} else {
			licensesResp = licResp
			licenseOutcome = antigravityAICodeLicenseSuccess
		}
	}

	return cfgResp, licensesResp, strings.TrimRight(strings.TrimSpace(probeReq.BaseURL), "/"), antigravityAICodeProbeSuccess, licenseOutcome
}

func filterNonAICodeProbeBaseURLs(baseURLs []string, aicodeTargetURL string) []string {
	return coreauth.FilterAntigravityNonAICodeBaseURLs(baseURLs, aicodeTargetURL, antigravityModelDefaultBaseURL)
}

func effectiveAntigravityV1InternalBaseURLs(auth *coreauth.Auth) []string {
	aicodeTargetBaseURL, _ := resolveAntigravityAICodeProbeBaseURL(auth)
	return filterNonAICodeProbeBaseURLs(antigravityModelBaseURLs(auth), aicodeTargetBaseURL)
}

func (s *Service) antigravitySharedProbeClient(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) *http.Client {
	if cfg == nil || !cfg.Antigravity.ConnectionPool.ShareWithProbes {
		return nil
	}
	if s != nil && s.coreManager != nil {
		ctx = s.coreManager.WithAuthTransport(ctx, auth)
	}
	return executor.NewAntigravityProbeClient(ctx, cfg, auth)
}

func effectiveAntigravityV1InternalEndpoint(auth *coreauth.Auth) string {
	if urls := effectiveAntigravityV1InternalBaseURLs(auth); len(urls) > 0 {
		return urls[0]
	}
	return strings.TrimRight(strings.TrimSpace(antigravityModelDefaultBaseURL), "/")
}

func (s *Service) probeAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, aicodeMode string, baseURLs []string, proxyURL, accessToken, userAgent, cacheKey, routeFingerprint, snapshotRouteFingerprint string) antigravityModelCapabilityProbeResult {
	if antigravityCatalogScopeDenied(auth, aicodeMode) {
		return antigravityModelCapabilityProbeResult{hints: antigravityModelCapabilityHints{strictAICodeDenial: true}, status: antigravityProbeStatusForbidden}
	}
	if helps.HasAntigravityAICodeBareDenial(helps.AntigravityAICodeCacheKey(auth, ""), antigravityNowFunc()) {
		return antigravityModelCapabilityProbeResult{hints: antigravityModelCapabilityHints{strictAICodeDenial: true}, status: antigravityProbeStatusForbidden}
	}
	project := coreauth.AntigravityProjectID(auth)
	aicodeTargetBaseURL, _ := resolveAntigravityAICodeProbeBaseURL(auth)
	v1internalURLs := filterNonAICodeProbeBaseURLs(baseURLs, aicodeTargetBaseURL)
	var (
		v1internalHints  sdkauth.AntigravityModelCapabilityHints
		v1internalStatus = sdkauth.AntigravityProbeStatusTransientError
	)
	fetchV1Internal := func() {
		if len(v1internalURLs) == 0 {
			return
		}
		v1internalHints, v1internalStatus = sdkauth.FetchAntigravityAvailableModels(ctx, sdkauth.AntigravityModelProbeRequest{
			HTTPClient: s.antigravitySharedProbeClient(ctx, cfg, auth),
			BaseURLs:   v1internalURLs, ProxyURL: proxyURL, AccessToken: accessToken, ProjectID: project, UserAgent: userAgent,
			AccountTrack: antigravity.AccountTrackForMetadata(auth.Metadata),
		})
	}
	explicit := aicodeMode == internalconfig.AntigravityAICodeEndpointModeV1Alpha
	if !explicit {
		fetchV1Internal()
	}
	if aicodeMode == internalconfig.AntigravityAICodeEndpointModeAuto && v1internalStatus != sdkauth.AntigravityProbeStatusSuccess && v1internalStatus != sdkauth.AntigravityProbeStatusTransientError {
		return antigravityModelCapabilityProbeResult{status: v1internalStatus, broadBearerAuthError: v1internalStatus == sdkauth.AntigravityProbeStatusAuthError}
	}
	broadBearerAuthError := v1internalStatus == sdkauth.AntigravityProbeStatusAuthError
	if aicodeMode != internalconfig.AntigravityAICodeEndpointModeAuto && aicodeMode != internalconfig.AntigravityAICodeEndpointModeV1Alpha {
		out := convertSDKCapabilityHints(v1internalHints)
		if s.hasPendingAICodeKVClear(auth) {
			stripAntigravityAICodeMetadata(&out)
			out.suppressAICodeMetadata = true
		}
		return antigravityModelCapabilityProbeResult{
			hints:                out,
			status:               v1internalStatus,
			broadBearerAuthError: broadBearerAuthError,
		}
	}
	if ctx != nil && ctx.Err() != nil {
		out := convertSDKCapabilityHints(v1internalHints)
		if s.hasPendingAICodeKVClear(auth) {
			stripAntigravityAICodeMetadata(&out)
			out.suppressAICodeMetadata = true
		}
		return antigravityModelCapabilityProbeResult{
			hints:                out,
			status:               v1internalStatus,
			broadBearerAuthError: broadBearerAuthError,
		}
	}

	cfgResp, licensesResp, resolvedAICodeEndpoint, aicodeOutcome, licenseOutcome := s.probeAntigravityAICodeControlPlane(ctx, auth, cfg, aicodeMode, proxyURL, userAgent)
	antigravityCapabilityMu.RLock()
	previouslyDenied := antigravityCapabilityCache[cacheKey].hints.strictAICodeDenial
	antigravityCapabilityMu.RUnlock()
	switch aicodeOutcome {
	case antigravityAICodeProbeStrictDenial, antigravityAICodeProbeLocationNotEligible, antigravityAICodeProbeBackendPermissionDenied, antigravityAICodeProbeAuthError, antigravityAICodeProbeScopeCooldown:
		return antigravityModelCapabilityProbeResult{
			hints:  antigravityModelCapabilityHints{strictAICodeDenial: true},
			status: antigravityProbeStatusForbidden,
		}
	case antigravityAICodeProbeRateLimited:
		return antigravityModelCapabilityProbeResult{status: antigravityProbeStatusTransientError}
	case antigravityAICodeProbeUnsupported:
		if previouslyDenied {
			return antigravityModelCapabilityProbeResult{status: antigravityProbeStatusTransientError}
		}
		if explicit && (ctx == nil || ctx.Err() == nil) {
			fetchV1Internal()
			// An unsupported route cannot keep authorizing its stale catalog. Only a
			// complete, newly verified legacy catalog can replace it.
			if v1internalStatus != sdkauth.AntigravityProbeStatusSuccess || v1internalHints.ModelIDs == nil {
				return antigravityModelCapabilityProbeResult{hints: antigravityModelCapabilityHints{strictAICodeDenial: true}, status: antigravityProbeStatusForbidden}
			}
		}
	}
	if aicodeOutcome == antigravityAICodeProbeSuccess && cfgResp != nil {
		merged := sdkauth.MergeAICodeConfigIntoCapabilityHints(sdkauth.AntigravityModelCapabilityHints{}, cfgResp, licensesResp, true)
		if !explicit && !antigravityAutoSelectsAICode(cfgResp) {
			// Auto stays on v1internal unless the upstream flags select v1alpha.
			// Do not grant a model on a route that never listed it.
			if v1internalStatus != sdkauth.AntigravityProbeStatusSuccess || v1internalHints.ModelIDs == nil {
				return antigravityModelCapabilityProbeResult{status: antigravityProbeStatusTransientError}
			}
			alphaMeta := merged
			merged = v1internalHints
			merged.AICodeExperiences = alphaMeta.AICodeExperiences
			merged.AICodeSurfaceConfig = alphaMeta.AICodeSurfaceConfig
			merged.AICodeExperimentFlags = alphaMeta.AICodeExperimentFlags
			merged.AICodeFlagsLoaded = alphaMeta.AICodeFlagsLoaded
			merged.AICodeUserTier = alphaMeta.AICodeUserTier
		}
		out := convertSDKCapabilityHints(merged)
		out.aicodeFreshlyValidated = true
		out.aicodeCatalogEndpoint = coreauth.AntigravityAICodeEndpointFingerprint(resolvedAICodeEndpoint)
		resolvedAICodeEndpointFP := coreauth.AntigravityAICodeEndpointFingerprint(resolvedAICodeEndpoint)
		switch licenseOutcome {
		case antigravityAICodeLicenseSuccess:
			if strings.TrimSpace(out.aicodeUserTier) != "" {
				out.aicodeUserTierEndpoint = resolvedAICodeEndpointFP
			} else {
				out.aicodeUserTierEndpoint = ""
			}
		case antigravityAICodeLicenseTransientError, antigravityAICodeLicenseScopeInsufficient:
			if resolvedAICodeEndpointFP != "" && !s.hasPendingAICodeKVClear(auth) {
				if prevMeta, okPrev := s.lookupVerifiedPriorAICodeMetadata(ctx, auth, cacheKey, routeFingerprint, snapshotRouteFingerprint); okPrev {
					if priorTier := strings.TrimSpace(prevMeta.UserTier); priorTier != "" &&
						coreauth.AntigravityAICodeEndpointFingerprint(prevMeta.UserTierEndpoint) == resolvedAICodeEndpointFP {
						out.aicodeUserTier = strings.Clone(priorTier)
						out.aicodeUserTierEndpoint = resolvedAICodeEndpointFP
					}
				}
			}
		}
		return antigravityModelCapabilityProbeResult{
			hints:  out,
			status: antigravityProbeStatusSuccess,
		}
	}
	if previouslyDenied {
		// A transient, partial or skipped AICode probe is not new authorization.
		return antigravityModelCapabilityProbeResult{status: antigravityProbeStatusTransientError}
	}
	pendingAICodeKVClear := s.hasPendingAICodeKVClear(auth)
	if v1internalStatus == sdkauth.AntigravityProbeStatusSuccess {
		out := convertSDKCapabilityHints(v1internalHints)
		if pendingAICodeKVClear {
			// Never inherit stale AICode metadata from a pending-delete KV snapshot
			// or prior cache when AICode did not freshly succeed.
			stripAntigravityAICodeMetadata(&out)
			out.suppressAICodeMetadata = true
			return antigravityModelCapabilityProbeResult{
				hints:  out,
				status: antigravityProbeStatusSuccess,
			}
		}
		// Preserve last verified same-scope AICode metadata on transient v1alpha errors,
		// including preprod configuration contradictions, but not on denials.
		if aicodeOutcome == antigravityAICodeProbeTransientError || aicodeOutcome == antigravityAICodeProbeCatalogInvalid {
			if prevMeta, okPrev := s.lookupVerifiedPriorAICodeMetadata(ctx, auth, cacheKey, routeFingerprint, snapshotRouteFingerprint); okPrev && !prevMeta.IsEmpty() {
				if prevMeta.FlagsLoaded && (prevMeta.ExperimentFlags[coreauth.AntigravityAICodeFlagUseJetskiEndpoint] ||
					prevMeta.ExperimentFlags[coreauth.AntigravityAICodeFlagEnableInferenceTrafficMigration] || prevMeta.ExperimentFlags[coreauth.AntigravityAICodeFlagUsePreprodEndpoint]) {
					// Do not combine a legacy list with a previous v1alpha route.
					return antigravityModelCapabilityProbeResult{status: antigravityProbeStatusTransientError}
				}
				out.aicodeExperiences = maps.Clone(prevMeta.Experiences)
				out.aicodeSurfaceConfig = convertCoreSurfaceConfigToSDK(prevMeta.SurfaceConfig)
				out.aicodeUserTier = strings.Clone(prevMeta.UserTier)
				out.aicodeUserTierEndpoint = coreauth.AntigravityAICodeEndpointFingerprint(prevMeta.UserTierEndpoint)
				out.aicodeExperimentFlags = maps.Clone(prevMeta.ExperimentFlags)
				out.aicodeFlagsLoaded = prevMeta.FlagsLoaded
			}
		}
		return antigravityModelCapabilityProbeResult{
			hints:  out,
			status: antigravityProbeStatusSuccess,
		}
	}
	out := convertSDKCapabilityHints(v1internalHints)
	if pendingAICodeKVClear {
		stripAntigravityAICodeMetadata(&out)
		out.suppressAICodeMetadata = true
	}
	return antigravityModelCapabilityProbeResult{
		hints:                out,
		status:               v1internalStatus,
		broadBearerAuthError: broadBearerAuthError,
	}
}

func (s *Service) antigravityModelFetchProxyURL(auth *coreauth.Auth) string {
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
	}
	if s != nil {
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		return antigravityModelFetchProxyURLWithConfig(auth, s.cfg)
	}
	return ""
}

func antigravityModelFetchProxyURLWithConfig(auth *coreauth.Auth, cfg *config.Config) string {
	if auth != nil {
		if proxyURL := strings.TrimSpace(auth.ProxyURL); proxyURL != "" {
			return proxyURL
		}
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.ProxyURL)
	}
	return ""
}

func antigravityModelBaseURLs(auth *coreauth.Auth) []string {
	return coreauth.AntigravityModelProbeBaseURLs(auth)
}

func parseAntigravityModelCapabilityHints(body []byte) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkauth.ParseAntigravityModelCapabilityHints(body)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	return convertSDKCapabilityHints(hints), true
}

func applyAntigravityFetchedModelCapabilities(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	explicitWS := resolvedAntigravityExplicitThinkingWebSearch(hints)
	if len(models) == 0 || (len(hints.WebSearchModelIDs) == 0 && len(hints.modelThinkingLevels) == 0 && len(explicitWS) == 0) {
		return models
	}

	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := normalizeAntigravityFetchedModelID(model.ID)
		if _, ok := hints.WebSearchModelIDs[modelID]; ok {
			model.SupportsWebSearch = true
		}
		explicit, hasExplicit := explicitWS[modelID]
		if !hasExplicit && model.SourceModelID != "" {
			explicit, hasExplicit = explicitWS[normalizeAntigravityFetchedModelID(model.SourceModelID)]
		}
		if hasExplicit {
			ws := explicit
			model.SupportsWebSearch = ws
			if model.NativeCapabilities != nil {
				caps := *model.NativeCapabilities
				caps.WebSearch = &ws
				model.NativeCapabilities = &caps
			} else {
				model.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &ws}
			}
		}
		if level := strings.TrimSpace(hints.modelThinkingLevels[modelID]); level != "" {
			if model.Thinking == nil {
				model.Thinking = &registry.ThinkingSupport{
					Levels: []string{strings.Clone(level)},
				}
			} else if model.Thinking.Min == 0 && model.Thinking.Max == 0 && len(model.Thinking.Levels) > 0 && !slices.Contains(model.Thinking.Levels, level) {
				copyThinking := *model.Thinking
				copyThinking.Levels = append(append([]string(nil), model.Thinking.Levels...), strings.Clone(level))
				model.Thinking = &copyThinking
			}
		}
	}
	return models
}

func normalizeAntigravityFetchedModelID(modelID string) string {
	return sdkauth.NormalizeAntigravityModelID(modelID)
}

// WaitAntigravityProbes waits for any in-flight asynchronous Antigravity capability probes to complete.
func (s *Service) WaitAntigravityProbes() {
	if s == nil {
		return
	}
	s.antigravityProbeWg.Wait()
}

// Native Antigravity reconciliation belongs to fenced registry publication,
// whether from cache or a network refresh. Cache availability alone is not enough.
func (s *Service) reconcileRegisteredModelStates(ctx context.Context, auth *coreauth.Auth) {
	if auth == nil || s.coreManager == nil {
		return
	}
	if strings.EqualFold(auth.Provider, "antigravity") && !s.antigravityHomeEnabled() {
		return
	}
	s.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)
}

func (s *Service) antigravityHomeEnabled() bool {
	if s == nil {
		return false
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg != nil && s.cfg.Home.Enabled
}

func cloneAntigravityModelInfo(model *ModelInfo) *ModelInfo {
	if model == nil {
		return nil
	}
	cloned := *model
	if model.NativeCapabilities != nil {
		copyCaps := *model.NativeCapabilities
		if model.NativeCapabilities.WebSearch != nil {
			ws := *model.NativeCapabilities.WebSearch
			copyCaps.WebSearch = &ws
		}
		cloned.NativeCapabilities = &copyCaps
	}
	if len(model.SupportedGenerationMethods) > 0 {
		cloned.SupportedGenerationMethods = append([]string(nil), model.SupportedGenerationMethods...)
	}
	if len(model.SupportedParameters) > 0 {
		cloned.SupportedParameters = append([]string(nil), model.SupportedParameters...)
	}
	if len(model.SupportedInputModalities) > 0 {
		cloned.SupportedInputModalities = append([]string(nil), model.SupportedInputModalities...)
	}
	if len(model.SupportedOutputModalities) > 0 {
		cloned.SupportedOutputModalities = append([]string(nil), model.SupportedOutputModalities...)
	}
	if model.Thinking != nil {
		copyThinking := *model.Thinking
		if len(model.Thinking.Levels) > 0 {
			copyThinking.Levels = append([]string(nil), model.Thinking.Levels...)
		}
		cloned.Thinking = &copyThinking
	}
	return &cloned
}

func cloneAntigravityModelInfos(models []*ModelInfo) []*ModelInfo {
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if cloned := cloneAntigravityModelInfo(model); cloned != nil {
			out = append(out, cloned)
		}
	}
	return out
}

// addAntigravityCatalogModelInfos publishes only descriptors from the live, authorized catalog.
func addAntigravityCatalogModelInfos(models []*ModelInfo, hints antigravityModelCapabilityHints, excluded []string, business bool) []*ModelInfo {
	known := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			known[normalizeAntigravityFetchedModelID(model.ID)] = struct{}{}
		}
	}
	groupWebSearch := resolvedAntigravityThinkingGroupWebSearch(hints)
	for _, id := range slices.Sorted(maps.Keys(hints.catalogModels)) {
		if _, ok := known[id]; ok {
			continue
		}
		if _, allowed := hints.ModelIDs[id]; !allowed {
			continue
		}
		if _, denied := hints.unavailableModelIDs[id]; denied || coreauth.AntigravityModelExcluded(id, excluded) {
			continue
		}
		switch id {
		case sdkauth.AntigravityOrchestratorProModelID, sdkauth.AntigravityOrchestratorProG1ModelID, sdkauth.AntigravityOrchestratorWorkerModelID:
			// Even business credentials must have this exact ID from the server.
			if !business {
				continue
			}
		}
		desc := hints.catalogModels[id]
		model := &ModelInfo{ID: id, Name: id, Object: "model", Type: "antigravity", OwnedBy: "antigravity", DisplayName: desc.DisplayName, Description: desc.Description,
			ContextLength: desc.InputTokenLimit, MaxCompletionTokens: desc.OutputTokenLimit,
			SupportedInputModalities: slices.Clone(desc.InputModalities), SupportedOutputModalities: slices.Clone(desc.OutputModalities)}
		if model.DisplayName == "" {
			model.DisplayName = id
		}
		if len(desc.ThinkingLevels) != 0 {
			model.Thinking = &registry.ThinkingSupport{Levels: slices.Clone(desc.ThinkingLevels)}
		}
		if inherited, listed := groupWebSearch[id]; listed {
			if inherited {
				webSearch := true
				model.SupportsWebSearch = true
				model.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &webSearch}
			}
		} else if registry.AntigravityStaticCatalogVariantSupportsWebSearch(id) {
			webSearch := true
			model.SupportsWebSearch = true
			model.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &webSearch}
		}
		models = append(models, model)
	}
	return models
}

func resolvedAntigravityThinkingGroupWebSearch(hints antigravityModelCapabilityHints) map[string]bool {
	if len(hints.thinkingGroupWebSearch) > 0 {
		return hints.thinkingGroupWebSearch
	}
	if len(hints.thinkingGroups) > 0 {
		return extractAntigravityThinkingGroupWebSearch(hints.thinkingGroups)
	}
	return nil
}

func resolvedAntigravityExplicitThinkingWebSearch(hints antigravityModelCapabilityHints) map[string]bool {
	if len(hints.explicitThinkingWebSearch) > 0 {
		return hints.explicitThinkingWebSearch
	}
	if len(hints.thinkingWebSearch) > 0 {
		return normalizeAntigravityExplicitThinkingWebSearch(hints.thinkingWebSearch)
	}
	return nil
}

func normalizeAntigravityExplicitThinkingWebSearch(explicitWebSearch map[string]bool) map[string]bool {
	if len(explicitWebSearch) == 0 {
		return nil
	}
	var out map[string]bool
	for rawID, enabled := range explicitWebSearch {
		if id := normalizeAntigravityFetchedModelID(rawID); id != "" {
			if out == nil {
				out = make(map[string]bool, len(explicitWebSearch))
			}
			out[id] = enabled
		}
	}
	return out
}

func extractAntigravityThinkingGroupWebSearch(groups map[string]map[string]int) map[string]bool {
	if len(groups) == 0 {
		return nil
	}
	normalizedGroups := make(map[string]map[string]int, len(groups))
	candidateIDs := make(map[string]struct{})
	for group, levels := range groups {
		normGroup := normalizeAntigravityFetchedModelID(group)
		if normGroup == "" || len(levels) == 0 {
			continue
		}
		normLevels := make(map[string]int, len(levels))
		for level, limit := range levels {
			if !antigravitycatalog.ValidThinkingSuffix(level) || limit < 0 {
				continue
			}
			normLevel := strings.ToLower(strings.TrimSpace(level))
			normLevels[normLevel] = limit
			if id := normalizeAntigravityFetchedModelID(normGroup + "-" + normLevel); id != "" {
				candidateIDs[id] = struct{}{}
			}
		}
		if len(normLevels) > 0 {
			normalizedGroups[normGroup] = normLevels
		}
	}
	if len(candidateIDs) == 0 {
		return nil
	}
	out := make(map[string]bool, len(candidateIDs))
	for id := range candidateIDs {
		owner := ""
		for end := len(id); end > 0; {
			end = strings.LastIndexByte(id[:end], '-')
			if end <= 0 {
				break
			}
			group := id[:end]
			suffix := id[end+1:]
			if !antigravitycatalog.ValidThinkingSuffix(suffix) {
				continue
			}
			if levels, ok := normalizedGroups[group]; ok {
				if _, listed := levels[suffix]; listed {
					owner = group
					break
				}
			}
		}
		if owner == "" {
			continue
		}
		levels := normalizedGroups[owner]
		memberLevels := make([]string, 0, len(levels))
		for level := range levels {
			memberLevels = append(memberLevels, level)
		}
		out[id] = registry.AntigravityStaticThinkingVariantSupportsWebSearch(owner, id, memberLevels...)
	}
	return out
}

func persistedAntigravityWebSearchModelIDs(hints antigravityModelCapabilityHints) map[string]struct{} {
	groupWebSearch := resolvedAntigravityThinkingGroupWebSearch(hints)
	explicitWS := resolvedAntigravityExplicitThinkingWebSearch(hints)
	if len(groupWebSearch) == 0 && len(explicitWS) == 0 {
		return hints.WebSearchModelIDs
	}
	var out map[string]struct{}
	ensureOut := func() {
		if out == nil {
			out = make(map[string]struct{}, len(hints.WebSearchModelIDs)+len(groupWebSearch))
		}
	}
	for id := range hints.WebSearchModelIDs {
		ensureOut()
		out[id] = struct{}{}
	}
	for id, inherited := range groupWebSearch {
		if !inherited {
			continue
		}
		if len(hints.ModelIDs) > 0 {
			if _, ok := hints.ModelIDs[id]; !ok {
				continue
			}
		}
		ensureOut()
		out[id] = struct{}{}
	}
	for id, enabled := range explicitWS {
		if enabled {
			if len(hints.ModelIDs) > 0 {
				if _, ok := hints.ModelIDs[id]; !ok {
					continue
				}
			}
			ensureOut()
			out[id] = struct{}{}
		} else if out != nil {
			delete(out, id)
		}
	}
	return out
}

func persistedAntigravityThinkingWebSearch(hints antigravityModelCapabilityHints) map[string]bool {
	groupWebSearch := resolvedAntigravityThinkingGroupWebSearch(hints)
	explicitWS := resolvedAntigravityExplicitThinkingWebSearch(hints)
	if len(groupWebSearch) == 0 && len(explicitWS) == 0 {
		return nil
	}
	var out map[string]bool
	set := func(id string, enabled bool) {
		if len(hints.ModelIDs) > 0 {
			if _, ok := hints.ModelIDs[id]; !ok {
				return
			}
		}
		if out == nil {
			out = make(map[string]bool, len(groupWebSearch)+len(explicitWS))
		}
		out[id] = enabled
	}
	for id, inherited := range groupWebSearch {
		if !inherited {
			if _, advertised := hints.WebSearchModelIDs[id]; advertised {
				set(id, true)
				continue
			}
		}
		set(id, inherited)
	}
	for id, enabled := range explicitWS {
		set(id, enabled)
	}
	return out
}

func persistedDisabledThinkingWebSearch(persisted map[string]bool) map[string]bool {
	var out map[string]bool
	for id, enabled := range persisted {
		if enabled {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[id] = false
	}
	return out
}

func synthesizeAntigravityDeprecatedModelInfos(models, staticModels []*ModelInfo, hints antigravityModelCapabilityHints, excluded ...string) []*ModelInfo {
	if hints.ModelIDs == nil || len(hints.deprecatedModelReroutes) == 0 {
		return models
	}
	byID := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		if m != nil {
			byID[normalizeAntigravityFetchedModelID(m.ID)] = m
		}
	}
	staticByID := make(map[string]*ModelInfo, len(staticModels))
	for _, m := range staticModels {
		if m != nil {
			staticByID[normalizeAntigravityFetchedModelID(m.ID)] = m
		}
	}
	resolver := sdkauth.AntigravityModelCapabilityHints{
		DeprecatedModelReroutes: hints.deprecatedModelReroutes,
		DeprecatedModelEnums:    hints.deprecatedModelEnums,
	}
	oldIDs := make([]string, 0, len(hints.deprecatedModelReroutes))
	for oldID := range hints.deprecatedModelReroutes {
		oldIDs = append(oldIDs, oldID)
	}
	slices.Sort(oldIDs)
	for _, oldID := range oldIDs {
		normOld := normalizeAntigravityFetchedModelID(oldID)
		if normOld == "" {
			continue
		}
		if _, blocked := hints.unavailableModelIDs[normOld]; blocked {
			continue
		}
		if _, alreadyPresent := byID[normOld]; alreadyPresent {
			continue
		}
		targetID, _, ok := resolver.ResolveDeprecatedModel(normOld)
		if !ok || targetID == "" {
			continue
		}
		normTarget := normalizeAntigravityFetchedModelID(targetID)
		if coreauth.AntigravityModelExcluded(normTarget, excluded) || coreauth.AntigravityModelExcluded(normOld, excluded) {
			continue
		}
		if _, targetAvailable := hints.ModelIDs[normTarget]; !targetAvailable {
			continue
		}
		_, wsTarget := hints.WebSearchModelIDs[normTarget]
		_, wsOld := hints.WebSearchModelIDs[normOld]
		hasWS := wsTarget || wsOld
		var created *ModelInfo
		if base := byID[normTarget]; base != nil {
			created = cloneAntigravityModelInfo(base)
		} else if staticTarget := staticByID[normTarget]; staticTarget != nil {
			created = cloneAntigravityModelInfo(staticTarget)
		} else if staticOld := staticByID[normOld]; staticOld != nil {
			created = cloneAntigravityModelInfo(staticOld)
		} else {
			continue
		}
		created.ID = normOld
		created.Name = normOld
		created.SourceModelID = normTarget
		if created.DisplayName != "" {
			created.DisplayName = normOld
		}
		if hasWS {
			created.SupportsWebSearch = true
		}
		models = append(models, created)
		byID[normOld] = created
	}
	return models
}

type antigravityBareGeminiFamilyCandidate struct {
	base         *ModelInfo
	basePriority int
	levels       map[string]struct{}
}

var antigravityVariantDisplaySuffixes = [...]string{
	" (Minimal)",
	" (Low)",
	" (Medium)",
	" (High)",
	" (XHigh)",
	" (Extra High)",
	" (Max)",
	" (Tiered)",
}

func stripAntigravityVariantDisplaySuffix(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, suffix := range antigravityVariantDisplaySuffixes {
		if strings.HasSuffix(lower, strings.ToLower(suffix)) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)])
		}
	}
	return trimmed
}

// synthesizeAntigravityBareGeminiFamilyModels publishes bare Gemini family IDs
// (for example "gemini-4-neon" from "gemini-4-neon-low|medium|high|xhigh", or
// "gemini-3.8-flash" from "gemini-3.8-flash-tiered") so Gemini-API clients such
// as agy that strip effort suffixes and send thinkingConfig.thinkingLevel can
// route natively without manual oauth.model-alias entries.
func explicitOAuthAliasTargets(cfg *config.Config, provider, authKind string, attributes map[string]string) map[string]struct{} {
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" {
		return nil
	}
	aliases := oauthModelAliasesForAuth(cfg, channel, attributes)
	if len(aliases) == 0 {
		return nil
	}
	var reserved map[string]struct{}
	for _, entry := range aliases {
		alias := normalizeAntigravityFetchedModelID(entry.Alias)
		name := normalizeAntigravityFetchedModelID(entry.Name)
		if alias == "" || alias == name {
			continue
		}
		if reserved == nil {
			reserved = make(map[string]struct{}, len(aliases))
		}
		reserved[alias] = struct{}{}
	}
	return reserved
}

func synthesizeAntigravityBareGeminiFamilyModels(models []*ModelInfo, hints antigravityModelCapabilityHints, excluded []string, reservedAliases map[string]struct{}) []*ModelInfo {
	// Only synthesize bare Gemini families when the account has an authoritative
	// catalog (live or persisted); without hints.ModelIDs runtime selection has
	// no credential snapshot to resolve bare IDs to concrete variants.
	if len(hints.ModelIDs) == 0 {
		return models
	}
	existing := make(map[string]struct{}, len(models))
	for _, m := range models {
		if m != nil {
			if norm := normalizeAntigravityFetchedModelID(m.ID); norm != "" {
				existing[norm] = struct{}{}
			}
		}
	}
	var normalizedGroups map[string]map[string]int
	if len(hints.thinkingGroups) > 0 {
		normalizedGroups = make(map[string]map[string]int, len(hints.thinkingGroups))
		for group, levels := range hints.thinkingGroups {
			normGroup := normalizeAntigravityFetchedModelID(group)
			if normGroup == "" {
				continue
			}
			normLevels := normalizedGroups[normGroup]
			if normLevels == nil {
				normLevels = make(map[string]int, len(levels))
				normalizedGroups[normGroup] = normLevels
			}
			for lvl, limit := range levels {
				normLevels[strings.ToLower(strings.TrimSpace(lvl))] = limit
			}
		}
	}
	families := make(map[string]*antigravityBareGeminiFamilyCandidate)
	addCandidate := func(normID string, base *ModelInfo) {
		family, variant, ok := antigravitycatalog.BareGeminiFamilyID(normID)
		if !ok {
			return
		}
		if _, alreadyPresent := existing[family]; alreadyPresent {
			return
		}
		if _, reserved := reservedAliases[family]; reserved {
			return
		}
		if _, blocked := hints.unavailableModelIDs[family]; blocked {
			return
		}
		if coreauth.AntigravityModelExcluded(family, excluded) {
			return
		}
		if groupLevels, hasGroup := normalizedGroups[family]; hasGroup {
			// Mirror runtime ThinkingGroups eligibility: undeclared or zero-limit
			// members cannot serve as bare-family switch targets.
			if limit, listed := groupLevels[variant]; !listed || limit <= 0 {
				return
			}
		}
		priority := antigravitycatalog.BareGeminiVariantPriority(variant)
		if priority < 0 {
			return
		}
		cand := families[family]
		if cand == nil {
			cand = &antigravityBareGeminiFamilyCandidate{
				base:         base,
				basePriority: priority,
			}
			families[family] = cand
		} else if priority < cand.basePriority {
			cand.base = base
			cand.basePriority = priority
		}
		if variant != "tiered" {
			if cand.levels == nil {
				cand.levels = make(map[string]struct{})
			}
			cand.levels[variant] = struct{}{}
		}
	}
	for _, m := range models {
		if m == nil {
			continue
		}
		normID := normalizeAntigravityFetchedModelID(m.ID)
		if normID == "" {
			continue
		}
		// Only synthesize bare families from variants genuinely present in the
		// account catalog, never from synthetic deprecated-reroute aliases.
		if _, present := hints.ModelIDs[normID]; !present {
			continue
		}
		addCandidate(normID, m)
	}
	// On persisted cold-start (no live catalog descriptors yet), dynamic suffixed
	// Gemini IDs may only exist in hints.ModelIDs. Synthesize minimal family models
	// so registration matches persisted runtime resolution.
	if len(hints.catalogModels) == 0 && len(hints.ModelIDs) > 0 {
		groupWebSearch := resolvedAntigravityThinkingGroupWebSearch(hints)
		explicitWS := resolvedAntigravityExplicitThinkingWebSearch(hints)
		for _, id := range slices.Sorted(maps.Keys(hints.ModelIDs)) {
			normID := normalizeAntigravityFetchedModelID(id)
			if normID == "" {
				continue
			}
			if _, alreadyModel := existing[normID]; alreadyModel {
				continue
			}
			if _, denied := hints.unavailableModelIDs[normID]; denied || coreauth.AntigravityModelExcluded(normID, excluded) {
				continue
			}
			if _, _, ok := antigravitycatalog.BareGeminiFamilyID(normID); !ok {
				continue
			}
			placeholder := &ModelInfo{
				ID:          normID,
				Name:        normID,
				Object:      "model",
				Type:        "antigravity",
				OwnedBy:     "antigravity",
				DisplayName: normID,
			}
			ws := false
			if explicit, hasExplicit := explicitWS[normID]; hasExplicit {
				ws = explicit
			} else if _, hasWS := hints.WebSearchModelIDs[normID]; hasWS {
				ws = true
			} else if inherited, hasGroup := groupWebSearch[normID]; hasGroup {
				ws = inherited
			} else if registry.AntigravityStaticModelOrVariantSupportsWebSearch(normID) {
				ws = true
			}
			if ws {
				placeholder.SupportsWebSearch = true
				placeholder.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &ws}
			}
			addCandidate(normID, placeholder)
		}
	}
	if len(families) == 0 {
		return models
	}
	levelOrder := antigravitycatalog.CanonicalThinkingLevelOrder()
	for _, family := range slices.Sorted(maps.Keys(families)) {
		cand := families[family]
		if cand == nil || cand.base == nil {
			continue
		}
		created := cloneAntigravityModelInfo(cand.base)
		created.ID = family
		created.Name = family
		created.SourceModelID = ""
		created.MetadataModelID = ""
		created.OAuthAlias = ""
		created.OAuthAliasSource = ""
		if strings.EqualFold(strings.TrimSpace(created.DisplayName), strings.TrimSpace(cand.base.ID)) {
			created.DisplayName = family
		} else if displayName := stripAntigravityVariantDisplaySuffix(created.DisplayName); displayName != "" {
			created.DisplayName = displayName
		} else {
			created.DisplayName = family
		}
		if strings.EqualFold(strings.TrimSpace(created.Description), strings.TrimSpace(cand.base.ID)) {
			created.Description = family
		} else if desc := stripAntigravityVariantDisplaySuffix(created.Description); desc != "" {
			created.Description = desc
		}
		if len(cand.levels) > 0 {
			orderedLevels := make([]string, 0, len(cand.levels))
			for _, lvl := range levelOrder {
				if _, has := cand.levels[lvl]; has {
					orderedLevels = append(orderedLevels, lvl)
				}
			}
			if created.Thinking == nil {
				created.Thinking = &registry.ThinkingSupport{Levels: orderedLevels}
			} else {
				created.Thinking.Levels = orderedLevels
			}
		}
		models = append(models, created)
	}
	return models
}

func filterAntigravityModels(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	if hints.ModelIDs == nil {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model != nil {
			if _, ok := hints.ModelIDs[normalizeAntigravityFetchedModelID(model.ID)]; ok {
				filtered = append(filtered, model)
			}
		}
	}
	return filtered
}

func (s *Service) antigravityModelsForHints(auth *coreauth.Auth, hints antigravityModelCapabilityHints) []*ModelInfo {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	return s.antigravityModelsForHintsWithConfig(auth, hints, cfg)
}

func (s *Service) antigravityModelsForHintsWithConfig(auth *coreauth.Auth, hints antigravityModelCapabilityHints, cfg *config.Config) []*ModelInfo {
	models, _ := s.antigravityModelsAndCandidatesForHintsWithConfig(auth, hints, cfg)
	return models
}

func (s *Service) antigravityModelsAndCandidatesForHintsWithConfig(auth *coreauth.Auth, hints antigravityModelCapabilityHints, cfg *config.Config) ([]*ModelInfo, []*ModelInfo) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	staticModels := registry.GetAntigravityModels()
	baseModels := filterAntigravityModels(staticModels, hints)
	excluded := coreauth.AntigravityExcludedModels(auth, cfg)
	mode := helps.AntigravityAuthMode(auth)
	business := mode == helps.AntigravityAuthModeBusinessAgentPlatformPaygo || mode == helps.AntigravityAuthModeBusinessLicensedEnterprise

	// Preserve eligible native models before exclusions, aliases, and prefixes for management pickers.
	candidates := cloneAntigravityModelInfos(baseModels)
	candidates = addAntigravityCatalogModelInfos(candidates, hints, nil, business)
	candidates = synthesizeAntigravityDeprecatedModelInfos(candidates, staticModels, hints)
	candidates = applyAntigravityFetchedModelCapabilities(candidates, hints)
	candidates = synthesizeAntigravityBareGeminiFamilyModels(candidates, hints, nil, nil)
	candidates = appendDistinctModels(candidates, s.pluginModelsForProvider("antigravity"))
	candidates = applyOAuthSettingsForAuth(cfg, "antigravity", auth.AuthKind(), candidates)

	reservedAliases := explicitOAuthAliasTargets(cfg, "antigravity", auth.AuthKind(), auth.Attributes)
	models := addAntigravityCatalogModelInfos(baseModels, hints, excluded, business)
	models = synthesizeAntigravityDeprecatedModelInfos(models, staticModels, hints, excluded...)
	models = applyAntigravityFetchedModelCapabilities(models, hints)
	models = applyExcludedModels(models, excluded)
	models = synthesizeAntigravityBareGeminiFamilyModels(models, hints, excluded, reservedAliases)
	models = applyOAuthModelAliasForAuth(cfg, "antigravity", auth.AuthKind(), auth.Attributes, models)
	models = s.appendPluginModels("antigravity", models, excluded)
	models = applyOAuthSettingsForAuth(cfg, "antigravity", auth.AuthKind(), models)
	return applyModelPrefixes(models, auth.Prefix, cfg.ForceModelPrefix), candidates
}

func (s *Service) asyncProbeAntigravityCapabilities(ctx context.Context, auth *coreauth.Auth, providerKey string) {
	s.queueAntigravityModelRefresh(ctx, auth, providerKey)
}

func (s *Service) probeAndRegisterAntigravityModels(ctx context.Context, auth *coreauth.Auth, providerKey string, expectedEpoch, expectedRegEpoch uint64) (string, antigravityModelCapabilityHints) {
	expectedKey, hints := s.fetchAntigravityModelCapabilityHints(ctx, auth)
	s.applyAntigravityModelHints(ctx, auth, providerKey, hints, expectedKey, expectedEpoch, expectedRegEpoch)
	return expectedKey, hints
}

// Request results change Generation, not these registration inputs. Compare the
// actual model settings so exclusions and account aliases cannot be replayed stale.
func antigravityAuthModelSettingsEqual(a, b *coreauth.Auth) bool {
	return a != nil && b != nil && a.Provider == b.Provider && a.Prefix == b.Prefix &&
		a.RegistrationEpoch == b.RegistrationEpoch && a.Disabled == b.Disabled &&
		(a.Status == coreauth.StatusDisabled) == (b.Status == coreauth.StatusDisabled) &&
		a.AuthKind() == b.AuthKind() && maps.Equal(a.Attributes, b.Attributes)
}

func (s *Service) applyAntigravityModelHints(ctx context.Context, auth *coreauth.Auth, providerKey string, hints antigravityModelCapabilityHints, expectedKey string, expectedEpoch, expectedRegEpoch uint64) {
	if s == nil || auth == nil || (ctx != nil && ctx.Err() != nil) || isAntigravityAuthDisabled(auth) || s.antigravityHomeEnabled() || s.antigravityCapabilityKey(auth) != expectedKey {
		return
	}
	if hints.ModelIDs == nil && len(hints.WebSearchModelIDs) == 0 && !hints.staleRouteCleared {
		return
	}
	if s.coreManager != nil {
		current, exists := s.coreManager.GetByID(auth.ID)
		if !exists || current == nil || isAntigravityAuthDisabled(current) || current.Provider != auth.Provider || current.RegistrationEpoch != expectedEpoch || !antigravityAuthModelSettingsEqual(current, auth) || s.antigravityCapabilityKey(current) != expectedKey {
			return
		}
	}
	publish := func(current *coreauth.Auth) bool {
		if current == nil || (ctx != nil && ctx.Err() != nil) {
			return false
		}
		// Keep the config snapshot stable through publication while preserving
		// lock order: auth mutation lock -> cfgMu.RLock -> antigravityCapabilityMu -> registry.
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		if s.cfg != nil && s.cfg.Home.Enabled {
			return false
		}
		if antigravityCapabilityKeyWithConfig(current, s.cfg) != expectedKey {
			return false
		}
		if hints.ModelIDs != nil {
			models, candidates := s.antigravityModelsAndCandidatesForHintsWithConfig(current, hints, s.cfg)
			// Fence the cache-to-registry publication as well as the network result.
			// A newer successful catalog must never be replaced by an older caller.
			antigravityCapabilityMu.Lock()
			defer antigravityCapabilityMu.Unlock()
			entry := antigravityCapabilityCache[expectedKey]
			if entry.hints.revision != hints.revision {
				return false
			}
			reg := registry.GetGlobalRegistry()
			appliedEpoch, ok := reg.ReplaceClientModelsWithCandidates(current.ID, providerKey, expectedRegEpoch, models, candidates)
			if ok {
				entry.appliedRevision = hints.revision
				entry.appliedEpoch = appliedEpoch
				antigravityCapabilityCache[expectedKey] = entry
				authID := strings.TrimSpace(current.ID)
				if authID != "" && !s.antigravityRegistrationFencedLocked(authID, current.RegistrationEpoch, current.Generation) {
					pub, _ := s.antigravityPublishedSnapshotLocked(authID)
					if pub.pendingRevoke {
						pub.clearPendingRevoke()
						pub.clearKV()
					}
					if hasNonEmptyModels(models) {
						pub.registered = true
						pub.registeredCacheKey = expectedKey
						pub.registeredRouteFingerprint = antigravitySnapshotRouteFingerprint(current, resolveAntigravityAICodeModeForAuth(current, s.cfg))
						pub.registeredRegistration = current.RegistrationEpoch
						pub.registeredGeneration = current.Generation
					} else {
						pub.clearRegistered()
					}
					s.setAntigravityPublishedSnapshotLocked(authID, pub)
				}
			}
			return ok
		}
		if hints.staleRouteCleared || hints.strictAICodeDenial {
			// Stale-route snapshot was cleared after switching routes and failing all probes.
			// Retract the prior route's models unless a newer catalog succeeded for expectedKey.
			antigravityCapabilityMu.Lock()
			defer antigravityCapabilityMu.Unlock()
			entry := antigravityCapabilityCache[expectedKey]
			if entry.hints.ModelIDs != nil {
				return false
			}
			reg := registry.GetGlobalRegistry()
			_, ok := reg.ReplaceClientModels(current.ID, providerKey, expectedRegEpoch, nil)
			if ok && current.ID != "" {
				authID := strings.TrimSpace(current.ID)
				if pub, hasPub := s.antigravityPublishedSnapshotLocked(authID); hasPub {
					if pub.registered && antigravityEntryAtOrBeforeVersion(pub.registeredRegistration, pub.registeredGeneration, current.RegistrationEpoch, current.Generation) {
						pub.clearRegistered()
					}
					if pub.pendingRevoke && antigravityEntryAtOrBeforeVersion(pub.pendingRevokeRegistration, pub.pendingRevokeGeneration, current.RegistrationEpoch, current.Generation) {
						pub.clearPendingRevoke()
					}
					s.setAntigravityPublishedSnapshotLocked(authID, pub)
				}
			}
			return ok
		}
		// Older capability-only responses cannot revoke model entitlements.
		aliasMap := buildAntigravityReverseAliasMapWithConfig(current, s.cfg)
		return GlobalModelRegistry().ApplyClientModelCapabilities(current.ID, expectedRegEpoch, func(id string, info *ModelInfo) {
			if _, ok := hints.WebSearchModelIDs[resolveAntigravityUpstreamModelID(id, current.Prefix, aliasMap)]; ok {
				info.SupportsWebSearch = true
			}
		})
	}
	var updated bool
	if s.coreManager != nil {
		updated = s.coreManager.PublishIfRegistrationCurrentContext(ctx, auth.ID, expectedEpoch, auth.Prefix, auth.Provider, isAntigravityAuthDisabled(auth), auth.AuthKind(), auth.Attributes, publish)
	} else {
		updated = publish(auth)
	}
	if updated && s.coreManager != nil {
		s.coreManager.ReconcileRegistryModelStates(ctx, auth.ID)
		s.coreManager.RefreshSchedulerEntry(auth.ID)
	}
}

// refreshAntigravityModels schedules account refreshes without waiting for the batch.
// One unfinished request must not block other accounts' retry or expiry deadlines.
// Network concurrency remains bounded by antigravityProbeSlots.
func (s *Service) refreshAntigravityModels(ctx context.Context) {
	if s == nil || s.coreManager == nil || s.antigravityHomeEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// A version change also invalidates connected probes. Cancel them before
	// queuing successors so a stalled old request cannot hold its account worker.
	s.cancelStaleAntigravityProbes("")
	s.cfgMu.RLock()
	modeCfg := s.cfg
	s.cfgMu.RUnlock()
	for _, auth := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if auth == nil || shouldSkipAntigravityModelProbe(auth, antigravityNowFunc()) || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		snapshot := auth.Clone()
		key := s.antigravityCapabilityKey(snapshot)
		routeFP := s.antigravitySnapshotRouteFingerprint(snapshot)
		token := coreauth.AntigravityAccessToken(snapshot)
		failureKey := antigravityTokenFailureKey(key, token)
		epoch := GlobalModelRegistry().ClientRegistrationEpoch(snapshot.ID)
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[key]
		registered := entry.appliedRevision == entry.hints.revision && entry.appliedEpoch == epoch
		persisted := s.coreManager == nil || entry.hints.ModelIDs == nil || entry.persistedRevision == entry.hints.revision
		needsPublish := s.antigravitySnapshotNeedsPublishLocked(snapshot, key, entry, routeFP)
		seededStale := s.antigravitySeededSnapshotStaleLocked(snapshot, entry, routeFP)
		staleRevoke := entry.hints.ModelIDs == nil && s.antigravityPublishedSnapshotStaleForRouteLocked(snapshot.ID, key, routeFP)
		scopeRevoked := antigravityCatalogScopeDenied(snapshot, resolveAntigravityAICodeModeForAuth(snapshot, modeCfg)) && !entry.hints.strictAICodeDenial
		fresh := !needsPublish && !entry.checkSeededEnums && !seededStale && !staleRevoke && !scopeRevoked && ((antigravityNowFunc().Before(entry.expiresAt) && registered && persisted) || antigravityNowFunc().Before(antigravityFailureNextRetryLocked(key, failureKey)))
		antigravityCapabilityMu.RUnlock()
		if fresh {
			continue
		}
		s.scheduleAntigravityModelRefresh(ctx, snapshot)
	}
}

func (s *Service) scheduleAntigravityModelRefresh(ctx context.Context, auth *coreauth.Auth) {
	s.queueAntigravityModelRefresh(ctx, auth, "antigravity")
}

// nextAntigravityModelRefreshDelay preserves retry jitter in actual scheduling,
// rather than rounding every account's deadline up to the same minute tick.
// The upper bound still discovers accounts/config changes that bypass a wakeup.
func (s *Service) nextAntigravityModelRefreshDelay() time.Duration {
	now := antigravityNowFunc()
	next := now.Add(antigravityRefreshScanInterval)
	if s == nil || s.coreManager == nil || s.antigravityHomeEnabled() {
		return antigravityRefreshScanInterval
	}
	for _, auth := range s.coreManager.List() {
		if auth == nil || shouldSkipAntigravityModelProbe(auth, now) || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		key := s.antigravityCapabilityKey(auth)
		token := coreauth.AntigravityAccessToken(auth)
		failureKey := antigravityTokenFailureKey(key, token)
		antigravityCapabilityMu.RLock()
		retry := antigravityFailureNextRetryLocked(key, failureKey)
		expiry := antigravityCapabilityCache[key].expiresAt
		antigravityCapabilityMu.RUnlock()
		for _, deadline := range []time.Time{retry, expiry} {
			if deadline.After(now) && deadline.Before(next) {
				next = deadline
			}
		}
	}
	return next.Sub(now)
}

func (s *Service) runAntigravityModelRefresh(ctx context.Context) {
	wake := s.antigravityModelRefreshWake()
	delay := s.nextAntigravityModelRefreshDelay()
	deadline := antigravityNowFunc().Add(delay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			// Wakeups may advance a timer, never postpone an already due retry.
			delay = s.nextAntigravityModelRefreshDelay()
			earlier := antigravityNowFunc().Add(delay)
			if earlier.Before(deadline) {
				deadline = earlier
				timer.Reset(delay)
			}
			continue
		case <-timer.C:
			s.refreshAntigravityModels(ctx)
		}
		delay = s.nextAntigravityModelRefreshDelay()
		deadline = antigravityNowFunc().Add(delay)
		timer.Reset(delay)
	}
}

func (s *Service) buildAntigravityReverseAliasMap(auth *coreauth.Auth) map[string]string {
	if auth == nil {
		return nil
	}
	if s != nil {
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		return buildAntigravityReverseAliasMapWithConfig(auth, s.cfg)
	}
	return buildAntigravityReverseAliasMapWithConfig(auth, nil)
}

func buildAntigravityReverseAliasMapWithConfig(auth *coreauth.Auth, cfg *config.Config) map[string]string {
	if auth == nil {
		return nil
	}
	channel := coreauth.OAuthModelAliasChannel(auth.Provider, auth.AuthKind())
	aliases := oauthModelAliasesForAuth(cfg, channel, auth.Attributes)
	if len(aliases) == 0 {
		return nil
	}
	aliasMap := make(map[string]string, len(aliases))
	for _, entry := range aliases {
		aliasName := strings.ToLower(strings.TrimSpace(entry.Alias))
		upstreamName := strings.ToLower(strings.TrimSpace(entry.Name))
		if aliasName != "" && upstreamName != "" {
			aliasMap[aliasName] = upstreamName
		}
	}
	return aliasMap
}

func resolveAntigravityUpstreamModelID(modelID string, prefix string, aliasMap map[string]string) string {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	prefix = strings.ToLower(strings.Trim(strings.TrimSpace(prefix), "/"))
	unprefixed := modelID
	if prefix != "" && strings.HasPrefix(modelID, prefix+"/") {
		unprefixed = modelID[len(prefix)+1:]
	}
	if len(aliasMap) > 0 {
		if upstream, ok := aliasMap[unprefixed]; ok && upstream != "" {
			return upstream
		}
	}
	return unprefixed
}

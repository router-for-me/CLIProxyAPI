package cliproxy

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

const (
	antigravityModelBaseURLDaily           = sdkauth.AntigravityModelBaseURLDaily
	antigravityModelsPath                  = sdkauth.AntigravityModelsPath
	antigravityPersistedHintsMetaKey       = sdkauth.AntigravityPersistedHintsMetaKey
	antigravityCapabilityCacheTTL          = registry.ModelsRefreshInterval
	antigravityCapabilityRetryBase         = time.Minute
	antigravityCapabilityRetryMax          = 30 * time.Minute
	antigravityAuthErrorRetryBase          = 5 * time.Minute
	antigravityForbiddenRetryBase          = 5 * time.Minute
	antigravityForbiddenRetryMax           = 60 * time.Minute
	antigravityRefreshScanInterval         = time.Minute
	antigravityFailureMaxCount             = uint8(5)
	antigravityAICodeScopeCooldown         = 6 * time.Hour
	antigravityAICodeTokenRefreshBuffer    = 5 * time.Minute
	antigravityAICodeTokenRequestTimeout   = 30 * time.Second
	antigravityAICodeTokenMaxResponseBytes = 1 << 20
	antigravityAICodeProbeCacheCapacity    = 4096
	antigravityAICodeFlagUseFetchLicenses  = "use-aicode-fetch-licenses"
)

type antigravityProbeStatus = sdkauth.AntigravityProbeStatus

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
	snapshotAICodeMeta         *coreauth.AntigravityAICodeCatalogMetadata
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
	authID                     string
	generation                 uint64
	registeredGeneration       uint64
	pendingRevoke              bool
	pendingRevokeRegistration  uint64
	pendingRevokeGeneration    uint64
	pendingRevokeCacheKey      string
	pendingRevokeRouteFP       string
	pendingKVClear             bool
	pendingKVClearRegistration uint64
	pendingKVClearGeneration   uint64
	pendingKVClearCacheKey     string
	pendingKVClearRouteFP      string
	registered                 bool
	registeredRegistration     uint64
	registeredCacheKey         string
	registeredRouteFingerprint string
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
	if !isAntigravityRefreshTerminallyRejected(auth) || auth.Metadata == nil {
		return false
	}
	token, _ := auth.Metadata["access_token"].(string)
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
	if coreauth.HasUnauthorizedAuthFailure(auth) {
		return true
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	if !auth.HasValidAccessToken(now) {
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
		currentToken, _ := currentAuth.Metadata["access_token"].(string)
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
			kvClearStale := cand.pendingKVClear && cand.pendingKVClearRegistration != 0 && currentAuth.RegistrationEpoch != cand.pendingKVClearRegistration
			if revokeStale || kvClearStale {
				cand.pendingRevoke = revokeStale
				cand.pendingKVClear = kvClearStale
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
	forceInvalidate := staleState.forceKVClear && retained.ModelIDs == nil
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
		if hasPub {
			s.setAntigravityPublishedSnapshotLocked(authID, pub)
		}
		return
	}
	latestEntry := antigravityCapabilityCache[cacheKey]
	if latestEntry.hints.ModelIDs != nil {
		if hasPub {
			s.setAntigravityPublishedSnapshotLocked(authID, pub)
		}
		return
	}
	if kvErr != nil && (staleBeforeClear.staleKV || staleState.staleKV || (!hasPub && (ctx == nil || ctx.Err() == nil))) {
		pub.pendingKVClear = true
		pub.pendingKVClearForce = pub.pendingKVClearForce || forceInvalidate
		pub.pendingKVClearCacheKey = cacheKey
		pub.pendingKVClearRouteFP = snapshotRouteFingerprint
		pub.pendingKVClearRegistration = auth.RegistrationEpoch
		pub.pendingKVClearGeneration = auth.Generation
	}
	// Keep pending revocation durable until ReplaceClientModels(..., nil)
	// succeeds, a newer valid catalog is published, or the auth is removed.
	needsPendingRevoke := staleBeforeClear.staleRegistry ||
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
	expiresAt   time.Time
}

type antigravityAICodeProbeOutcome int

const (
	antigravityAICodeProbeSkipped antigravityAICodeProbeOutcome = iota
	antigravityAICodeProbeSuccess
	antigravityAICodeProbeTransientError
	antigravityAICodeProbeScopeCooldown
)

type antigravityAICodeLicenseOutcome int

const (
	antigravityAICodeLicenseNotAttempted antigravityAICodeLicenseOutcome = iota
	antigravityAICodeLicenseSuccess
	antigravityAICodeLicenseTransientError
	antigravityAICodeLicenseScopeInsufficient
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
	antigravityAICodeTokenCache      = helps.NewBoundedLRU[string, antigravityAICodeProbeTokenEntry](antigravityAICodeProbeCacheCapacity)
	antigravityAICodeCooldownCache   = helps.NewBoundedLRU[string, time.Time](antigravityAICodeProbeCacheCapacity)
	antigravityAICodeTokenGroup      singleflight.Group
)

func resetAntigravityAICodeProbeCaches() {
	antigravityAICodeTokenCache.Purge()
	antigravityAICodeCooldownCache.Purge()
	antigravityAICodeTokenGroup = singleflight.Group{}
}

type antigravityModelCapabilityHints struct {
	WebSearchModelIDs map[string]struct{}
	// Nil means unknown; an empty non-nil set is an authoritative empty catalog.
	ModelIDs                map[string]struct{}
	modelEnums              map[string]string
	thinkingGroups          map[string]map[string]int
	thinkingWebSearch       map[string]bool
	deprecatedModelReroutes map[string]string
	deprecatedModelEnums    map[string]string
	aicodeExperiences       map[string]string
	aicodeSurfaceConfig     *sdkauth.AICodeSurfaceConfig
	aicodeUserTier          string
	aicodeUserTierEndpoint  string
	aicodeExperimentFlags   map[string]bool
	aicodeFlagsLoaded       bool
	revision                uint64
	updatedAt               time.Time
	expiresAt               time.Time
	routeFingerprint        string
	grantFingerprint        string
	staleRouteCleared       bool
}

func (h antigravityModelCapabilityHints) clone() antigravityModelCapabilityHints {
	return antigravityModelCapabilityHints{
		WebSearchModelIDs:       maps.Clone(h.WebSearchModelIDs),
		ModelIDs:                maps.Clone(h.ModelIDs),
		deprecatedModelReroutes: maps.Clone(h.deprecatedModelReroutes),
		deprecatedModelEnums:    maps.Clone(h.deprecatedModelEnums),
		aicodeExperiences:       maps.Clone(h.aicodeExperiences),
		aicodeSurfaceConfig:     h.aicodeSurfaceConfig.Clone(),
		aicodeUserTier:          strings.Clone(h.aicodeUserTier),
		aicodeUserTierEndpoint:  strings.Clone(h.aicodeUserTierEndpoint),
		aicodeExperimentFlags:   maps.Clone(h.aicodeExperimentFlags),
		aicodeFlagsLoaded:       h.aicodeFlagsLoaded,
		revision:                h.revision,
		updatedAt:               h.updatedAt,
		expiresAt:               h.expiresAt,
		routeFingerprint:        h.routeFingerprint,
		grantFingerprint:        h.grantFingerprint,
		staleRouteCleared:       h.staleRouteCleared,
	}
}

func (h antigravityModelCapabilityHints) hasAICodeMetadata() bool {
	return h.aicodeFlagsLoaded ||
		len(h.aicodeExperiences) > 0 ||
		!h.aicodeSurfaceConfig.IsEmpty() ||
		strings.TrimSpace(h.aicodeUserTier) != "" ||
		len(h.aicodeExperimentFlags) > 0
}

func isCrossRouteAICodePersistedHints(persisted antigravityModelCapabilityHints, expectedRouteFingerprint, aicodeMode string) bool {
	persistedRouteFP := strings.TrimSpace(persisted.routeFingerprint)
	expectedRouteFP := strings.TrimSpace(expectedRouteFingerprint)
	if persistedRouteFP == "" || expectedRouteFP == "" || persistedRouteFP == expectedRouteFP {
		return false
	}
	// Reject cross-route persisted hints whenever AICode routing is active or the
	// persisted snapshot carried AICode metadata, while keeping legacy v1internal
	// proxy/User-Agent stale fallback intact.
	isAICodeActive := aicodeMode != "" && aicodeMode != internalconfig.AntigravityAICodeEndpointModeV1Internal
	return isAICodeActive || persisted.hasAICodeMetadata()
}

func resolveAntigravityModelUserAgent(cfg *config.Config, auth *coreauth.Auth) string {
	configured := ""
	if auth != nil {
		if auth.Attributes != nil {
			if ua := strings.TrimSpace(auth.Attributes["user_agent"]); ua != "" {
				configured = ua
			}
		}
		if configured == "" && auth.Metadata != nil {
			if ua, ok := auth.Metadata["user_agent"].(string); ok {
				configured = strings.TrimSpace(ua)
			}
		}
	}
	if configured != "" {
		return misc.AntigravityRequestUserAgent(configured)
	}
	// Apply the same per-account / global device fingerprint profile as the
	// generation path, seeded by the same credential ID, so model-discovery
	// probes never present a second device platform for the credential (which
	// would undo the per-account correlation countermeasure).
	global := ""
	if cfg != nil {
		global = cfg.Antigravity.FingerprintProfile
	}
	seed := ""
	if auth != nil {
		seed = auth.ID
	}
	if platform := internalconfig.ResolveAntigravityCredentialFingerprintPlatform(antigravityModelCredentialFingerprintRaw(auth), global, seed); platform != "" {
		return misc.AntigravityRequestUserAgent(misc.AntigravityUserAgentForPlatform(platform))
	}
	return antigravityModelUserAgent()
}

// antigravityModelCredentialFingerprintRaw returns the credential's own
// "fingerprint_profile" override (attribute first, then metadata), unvalidated.
func antigravityModelCredentialFingerprintRaw(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["fingerprint_profile"]); v != "" {
			return v
		}
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["fingerprint_profile"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func resolveAntigravityAICodeModeWithConfig(cfg *config.Config) string {
	if envVal := strings.TrimSpace(os.Getenv("USE_AICODE")); envVal != "" {
		if b, errParse := strconv.ParseBool(envVal); errParse == nil {
			if b {
				return internalconfig.AntigravityAICodeEndpointModeV1Alpha
			}
			return internalconfig.AntigravityAICodeEndpointModeV1Internal
		}
	}
	if cfg != nil {
		if norm, ok := internalconfig.NormalizeAntigravityAICodeEndpointMode(cfg.Antigravity.AICodeEndpointMode); ok {
			if norm == internalconfig.AntigravityAICodeEndpointModeAuto || norm == internalconfig.AntigravityAICodeEndpointModeV1Alpha {
				return norm
			}
		}
	}
	return internalconfig.AntigravityAICodeEndpointModeV1Internal
}

func resolveAntigravityAICodeProbeBaseURL(auth *coreauth.Auth) (baseURL string, hasExplicitBaseURL bool) {
	if trimmedEnv := strings.TrimRight(strings.TrimSpace(os.Getenv("AICODE_ENDPOINT_URL")), "/"); trimmedEnv != "" {
		return trimmedEnv, true
	}
	if validated, ok := coreauth.ResolveAntigravityCustomAICodeBaseURL(auth); ok {
		return validated, true
	}
	return strings.TrimRight(strings.TrimSpace(antigravityAICodeProdEndpoint), "/"), false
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
		resolveAntigravityModelUserAgent(cfg, auth),
		resolveAntigravityAICodeModeWithConfig(cfg),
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
	return antigravitySnapshotRouteFingerprint(auth, resolveAntigravityAICodeModeWithConfig(cfg))
}

func antigravityCapabilityKeyForRouteWithAICode(auth *coreauth.Auth, endpoint, proxy, userAgent, aicodeMode string) string {
	baseKey := antigravityCapabilityKeyForRoute(auth, endpoint, proxy, userAgent)
	if aicodeMode == "" || aicodeMode == internalconfig.AntigravityAICodeEndpointModeV1Internal {
		return baseKey
	}
	aicodeBaseURL, explicit := resolveAntigravityAICodeProbeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeProbeQuotaProject(auth)
	return fmt.Sprintf("%s|aicode=%s|%q|%t|%q", baseKey, aicodeMode, aicodeBaseURL, explicit, quotaProject)
}

func antigravityCapabilityKeyForRoute(auth *coreauth.Auth, endpoint, proxy, userAgent string) string {
	project, _ := auth.Metadata["project_id"].(string)
	identity := auth.ID
	if identity == "" {
		token, _ := auth.Metadata["access_token"].(string)
		identity = fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	}
	return fmt.Sprintf("%q/%d/%q/%q/%q/%q/%q", identity, auth.RegistrationEpoch, coreauth.AntigravityAuthGrantFingerprint(auth), project, endpoint, proxy, userAgent)
}

func antigravityCapabilityRouteFingerprintWithAICode(auth *coreauth.Auth, proxyURL, userAgent, aicodeMode string) string {
	if aicodeMode == "" || aicodeMode == internalconfig.AntigravityAICodeEndpointModeV1Internal {
		return sdkauth.AntigravityCapabilityRouteFingerprint(proxyURL, userAgent)
	}
	aicodeBaseURL, explicit := resolveAntigravityAICodeProbeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeProbeQuotaProject(auth)
	return sdkauth.AntigravityCapabilityRouteFingerprint(fmt.Sprintf("%s|aicode=%s|%s|%t|%s", proxyURL, aicodeMode, aicodeBaseURL, explicit, quotaProject), userAgent)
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
	userAgent := resolveAntigravityModelUserAgent(cfg, auth)
	aicodeMode := resolveAntigravityAICodeModeWithConfig(cfg)
	key := antigravityCapabilityKeyForRouteWithAICode(auth, endpoint, proxyURL, userAgent, aicodeMode)
	routeFingerprint := antigravityCapabilityRouteFingerprintWithAICode(auth, proxyURL, userAgent, aicodeMode)
	return s.cachedAntigravityHintsForKey(auth, endpoint, routeFingerprint, key, aicodeMode)
}

func (s *Service) cachedAntigravityHintsForKey(auth *coreauth.Auth, endpoint, routeFingerprint, key, aicodeMode string) antigravityModelCapabilityHints {
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	antigravityCapabilityMu.RUnlock()
	if entry.hints.ModelIDs != nil {
		return entry.hints.clone()
	}
	persisted, ok := s.persistedAntigravityHintsForAuth(auth, endpoint, routeFingerprint, aicodeMode)
	if !ok {
		return entry.hints.clone()
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	entry = seedAntigravityCapabilityCacheLocked(key, persisted, routeFingerprint, aicodeMode)
	return entry.hints.clone()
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
	if entry.hints.ModelIDs != nil {
		return entry
	}
	if isCrossRouteAICodePersistedHints(persisted, expectedRouteFingerprint, aicodeMode) {
		return entry
	}
	now := antigravityNowFunc()
	seeded := persisted.clone()
	seeded.revision = antigravityProbeSequence.Add(1)
	entry.hints = seeded
	entry.persistedRevision = seeded.revision
	if aicodeMode != "" && aicodeMode != internalconfig.AntigravityAICodeEndpointModeV1Internal && !seeded.aicodeFlagsLoaded {
		entry.expiresAt = time.Time{}
	} else {
		entry.expiresAt = persistedAntigravityHintsExpiresAt(seeded, expectedRouteFingerprint, now)
	}
	entry.checkSeededEnums = !entry.expiresAt.IsZero()
	entry.lastUsed = now
	antigravityCapabilityCache[cacheKey] = entry
	return entry
}

func (s *Service) persistedAntigravityHintsForAuth(auth *coreauth.Auth, endpoint, expectedRouteFingerprint, aicodeMode string) (antigravityModelCapabilityHints, bool) {
	if auth == nil || isAntigravityAuthDisabled(auth) {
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
		if coreauth.AntigravityAuthGrantFingerprint(current) != activeGrantFP {
			return antigravityModelCapabilityHints{}, false
		}
	}
	project, _ := auth.Metadata["project_id"].(string)
	if hints, ok := parsePersistedAntigravityCapabilityHints(auth.Metadata, project, endpoint); ok {
		if strings.TrimSpace(hints.grantFingerprint) != activeGrantFP {
			return antigravityModelCapabilityHints{}, false
		}
		if !isCrossRouteAICodePersistedHints(hints, expectedRouteFingerprint, aicodeMode) {
			return hints, true
		}
	}
	if current != nil {
		if hints, ok := parsePersistedAntigravityCapabilityHints(current.Metadata, project, endpoint); ok {
			if strings.TrimSpace(hints.grantFingerprint) == activeGrantFP &&
				!isCrossRouteAICodePersistedHints(hints, expectedRouteFingerprint, aicodeMode) {
				return hints, true
			}
		}
	}
	return antigravityModelCapabilityHints{}, false
}

func (s *Service) persistAntigravityCapabilityHints(ctx context.Context, auth *coreauth.Auth, expectedKey, endpoint string, hints antigravityModelCapabilityHints) bool {
	if s == nil || s.coreManager == nil || auth == nil || auth.ID == "" || isAntigravityAuthDisabled(auth) || expectedKey == "" || hints.ModelIDs == nil || hints.revision == 0 {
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
	stale := entry.hints.ModelIDs == nil || entry.hints.revision != hints.revision || entry.persistedRevision >= hints.revision
	antigravityCapabilityMu.RUnlock()
	if stale {
		return false
	}
	project, _ := auth.Metadata["project_id"].(string)
	if strings.TrimSpace(hints.grantFingerprint) == "" {
		hints.grantFingerprint = coreauth.AntigravityAuthGrantFingerprint(auth)
	}
	value := buildPersistedAntigravityCapabilityHintsValue(project, endpoint, hints)
	persisted, preempted := s.coreManager.PersistMetadataEntry(ctx, auth.ID, auth.RegistrationEpoch, antigravityPersistedHintsMetaKey, value, func(existing *coreauth.Auth) bool {
		if existing == nil || isAntigravityAuthDisabled(existing) || existing.Provider != auth.Provider || existing.RegistrationEpoch != auth.RegistrationEpoch || s.antigravityCapabilityKey(existing) != expectedKey {
			return false
		}
		antigravityCapabilityMu.RLock()
		currentEntry := antigravityCapabilityCache[expectedKey]
		valid := currentEntry.hints.ModelIDs != nil && currentEntry.hints.revision == hints.revision && currentEntry.persistedRevision < hints.revision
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
		ModelIDs:                hints.ModelIDs,
		WebSearchModelIDs:       hints.WebSearchModelIDs,
		DeprecatedModelReroutes: hints.deprecatedModelReroutes,
		DeprecatedModelEnums:    hints.deprecatedModelEnums,
		AICodeExperiences:       hints.aicodeExperiences,
		AICodeSurfaceConfig:     hints.aicodeSurfaceConfig,
		AICodeUserTier:          hints.aicodeUserTier,
		AICodeUserTierEndpoint:  hints.aicodeUserTierEndpoint,
		AICodeExperimentFlags:   hints.aicodeExperimentFlags,
		AICodeFlagsLoaded:       hints.aicodeFlagsLoaded,
		UpdatedAt:               hints.updatedAt,
		ExpiresAt:               hints.expiresAt,
		RouteFingerprint:        hints.routeFingerprint,
		GrantFingerprint:        hints.grantFingerprint,
	})
}

func parsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkauth.ParsePersistedAntigravityCapabilityHints(metadata, expectedProject, expectedEndpoint)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	return antigravityModelCapabilityHints{
		ModelIDs:                hints.ModelIDs,
		WebSearchModelIDs:       hints.WebSearchModelIDs,
		deprecatedModelReroutes: hints.DeprecatedModelReroutes,
		deprecatedModelEnums:    hints.DeprecatedModelEnums,
		aicodeExperiences:       hints.AICodeExperiences,
		aicodeSurfaceConfig:     hints.AICodeSurfaceConfig,
		aicodeUserTier:          hints.AICodeUserTier,
		aicodeUserTierEndpoint:  hints.AICodeUserTierEndpoint,
		aicodeExperimentFlags:   hints.AICodeExperimentFlags,
		aicodeFlagsLoaded:       hints.AICodeFlagsLoaded,
		updatedAt:               hints.UpdatedAt,
		expiresAt:               hints.ExpiresAt,
		routeFingerprint:        hints.RouteFingerprint,
		grantFingerprint:        hints.GrantFingerprint,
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
	userAgent := resolveAntigravityModelUserAgent(cfg, auth)
	aicodeMode := resolveAntigravityAICodeModeWithConfig(cfg)
	cacheKey := antigravityCapabilityKeyForRouteWithAICode(auth, effectiveEndpoint, proxyURL, userAgent, aicodeMode)
	routeFingerprint := antigravityCapabilityRouteFingerprintWithAICode(auth, proxyURL, userAgent, aicodeMode)
	snapshotRouteFingerprint := antigravitySnapshotRouteFingerprint(auth, aicodeMode)
	accessToken, _ := auth.Metadata["access_token"].(string)
	accessToken = strings.TrimSpace(accessToken)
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
		if entry.hints.ModelIDs == nil && hasPersisted {
			entry = seedAntigravityCapabilityCacheLocked(cacheKey, persisted, routeFingerprint, aicodeMode)
			exists = true
		}
		now := antigravityNowFunc()
		if exists {
			entry.lastUsed = now
			antigravityCapabilityCache[cacheKey] = entry
		}
		hints := entry.hints.clone()
		cached := now.Before(entry.expiresAt) || now.Before(antigravityFailureNextRetryLocked(cacheKey, flightKey))
		var staleState antigravityPublishedSnapshotStaleState
		if cached && hints.ModelIDs == nil {
			staleState = s.antigravityPublishedSnapshotStaleStateLocked(auth.ID, cacheKey, snapshotRouteFingerprint)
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
			currentToken, _ := currentAuth.Metadata["access_token"].(string)
			if strings.TrimSpace(currentToken) != accessToken {
				return s.cachedAntigravityHintsForKey(auth, effectiveEndpoint, routeFingerprint, cacheKey, aicodeMode), nil
			}
			probeAuth = currentAuth
		}
		if ctx.Err() != nil || shouldSkipAntigravityModelProbe(probeAuth, antigravityNowFunc()) {
			return s.cachedAntigravityHintsForKey(auth, effectiveEndpoint, routeFingerprint, cacheKey, aicodeMode), nil
		}
		hints, status := s.probeAntigravityModelCapabilityHints(ctx, probeAuth, cfg, aicodeMode, v1internalURLs, proxyURL, accessToken, userAgent, cacheKey, routeFingerprint, snapshotRouteFingerprint)
		terminalFailureKey := antigravityTerminalAuthFailureKey(probeAuth, accessToken)
		terminalAuthError := false
		terminalAuthID := probeAuth.ID
		if status == antigravityProbeStatusAuthError {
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
							authID:                     authID,
							generation:                 published.generation,
							registeredGeneration:       published.registeredGeneration,
							pendingRevoke:              published.pendingRevoke,
							pendingRevokeRegistration:  published.pendingRevokeRegistration,
							pendingRevokeGeneration:    published.pendingRevokeGeneration,
							pendingRevokeCacheKey:      published.pendingRevokeCacheKey,
							pendingRevokeRouteFP:       published.pendingRevokeRouteFP,
							pendingKVClear:             published.pendingKVClear,
							pendingKVClearRegistration: published.pendingKVClearRegistration,
							pendingKVClearGeneration:   published.pendingKVClearGeneration,
							pendingKVClearCacheKey:     published.pendingKVClearCacheKey,
							pendingKVClearRouteFP:      published.pendingKVClearRouteFP,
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
			current.snapshotAICodeMeta = buildCoreAICodeCatalogMetadata(hints, snapshotRouteFingerprint)
			current.snapshotEnumGrant = antigravityModelEnumGrant(probeAuth)
			current.snapshotRouteFingerprint = snapshotRouteFingerprint
			current.snapshotPublished = false
			current.checkSeededEnums = false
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
		switch status {
		case antigravityProbeStatusForbidden:
			// 403 forbidden failures persist across routine access_token rotation via cacheKey.
			antigravityAuthFailureCache[cacheKey] = nextAntigravityForbiddenFailure(antigravityAuthFailureCache[cacheKey], now, rand.Int64N)
		case antigravityProbeStatusAuthError:
			if terminalAuthError && terminalFailureKey != "" {
				// Refresh grant is terminally rejected and upstream confirmed this access_token
				// is unauthorized; suppress further probes for this credential+token independent of route metadata.
				delete(antigravityAuthFailureCache, flightKey)
				antigravityAuthFailureCache[terminalFailureKey] = antigravityFailureState{
					failures:    antigravityFailureMaxCount,
					lastFailure: now,
					terminal:    true,
					authID:      terminalAuthID,
				}
			} else {
				// 401 unauthorized failures back off longer for the same token while retrying immediately on token refresh.
				antigravityAuthFailureCache[flightKey] = nextAntigravityAuthErrorFailure(antigravityAuthFailureCache[flightKey], now, rand.Int64N)
			}
		default:
			// Missing models (including legacy capability-only responses) and transient errors
			// are not a successful catalog. Preserve last success and increase the jittered backoff.
			antigravityAuthFailureCache[flightKey] = nextAntigravityFailure(antigravityAuthFailureCache[flightKey], now, rand.Int64N)
		}
		retained := current.hints.clone()
		if status == antigravityProbeStatusSuccess && len(hints.WebSearchModelIDs) > 0 {
			retained.WebSearchModelIDs = hints.WebSearchModelIDs
		}
		staleState := s.antigravityPublishedSnapshotStaleStateLocked(probeAuth.ID, cacheKey, snapshotRouteFingerprint)
		antigravityCapabilityMu.Unlock()
		s.clearStaleAntigravityRouteState(ctx, probeAuth, cacheKey, snapshotRouteFingerprint, &retained, staleState, true)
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
		ModelIDs:                hints.ModelIDs,
		WebSearchModelIDs:       hints.WebSearchModelIDs,
		modelEnums:              hints.ModelEnums,
		thinkingGroups:          hints.ThinkingGroups,
		thinkingWebSearch:       hints.ThinkingWebSearch,
		deprecatedModelReroutes: hints.DeprecatedModelReroutes,
		deprecatedModelEnums:    hints.DeprecatedModelEnums,
		aicodeExperiences:       hints.AICodeExperiences,
		aicodeSurfaceConfig:     hints.AICodeSurfaceConfig,
		aicodeUserTier:          hints.AICodeUserTier,
		aicodeUserTierEndpoint:  hints.AICodeUserTierEndpoint,
		aicodeExperimentFlags:   hints.AICodeExperimentFlags,
		aicodeFlagsLoaded:       hints.AICodeFlagsLoaded,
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
	if cacheKey != "" && expectedRouteFP != "" {
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[cacheKey]
		cachedHints := entry.hints.clone()
		cachedSnapshotRouteFP := entry.snapshotRouteFingerprint
		var cachedSnapshotMeta *coreauth.AntigravityAICodeCatalogMetadata
		if entry.snapshotAICodeMeta != nil {
			cloned := entry.snapshotAICodeMeta.Clone()
			cachedSnapshotMeta = &cloned
		}
		antigravityCapabilityMu.RUnlock()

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
	if prevMeta, okPrev := s.lookupExistingAICodeMetadata(ctx, auth); okPrev && !prevMeta.IsEmpty() {
		if strings.TrimSpace(prevMeta.RouteFingerprint) == expectedSnapshotRouteFP {
			return prevMeta, true
		}
	}
	return coreauth.AntigravityAICodeCatalogMetadata{}, false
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
	if auth == nil {
		return ""
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return ""
	}
	identity := strings.TrimSpace(auth.ID)
	if identity == "" {
		identity = "anon"
	}
	return fmt.Sprintf("%q/%d/%x", identity, auth.RegistrationEpoch, sha256.Sum256([]byte(refreshToken)))
}

func isAntigravityAICodeScopeCooldown(credKey string, now time.Time) bool {
	if credKey == "" {
		return false
	}
	cooldownUntil, ok := antigravityAICodeCooldownCache.Get(credKey)
	if !ok {
		return false
	}
	if now.Before(cooldownUntil) {
		return true
	}
	antigravityAICodeCooldownCache.Delete(credKey)
	return false
}

func markAntigravityAICodeScopeInsufficient(credKey string, now time.Time) {
	if credKey == "" {
		return
	}
	if now.IsZero() {
		now = antigravityNowFunc()
	}
	antigravityAICodeTokenCache.Delete(credKey)
	antigravityAICodeCooldownCache.Set(credKey, now.Add(antigravityAICodeScopeCooldown))
}

func evictAntigravityAICodeToken(credKey string) {
	if credKey == "" {
		return
	}
	antigravityAICodeTokenCache.Delete(credKey)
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

func acquireAntigravityAICodeAccessToken(ctx context.Context, credKey, refreshToken, proxyURL string) (string, sdkauth.AntigravityProbeStatus, error) {
	now := antigravityNowFunc()
	if isAntigravityAICodeScopeCooldown(credKey, now) {
		return "", sdkauth.AntigravityProbeStatusScopeInsufficient, fmt.Errorf("aicode scope cooldown active")
	}
	if entry, ok := antigravityAICodeTokenCache.Get(credKey); ok && entry.accessToken != "" {
		if entry.expiresAt.After(now.Add(antigravityAICodeTokenRefreshBuffer)) {
			return entry.accessToken, sdkauth.AntigravityProbeStatusSuccess, nil
		}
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
	rawRes, errDo, _ := antigravityAICodeTokenGroup.Do(credKey, func() (any, error) {
		flightNow := antigravityNowFunc()
		if isAntigravityAICodeScopeCooldown(credKey, flightNow) {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, fmt.Errorf("aicode scope cooldown active")
		}
		if entry, ok := antigravityAICodeTokenCache.Get(credKey); ok && entry.accessToken != "" {
			if entry.expiresAt.After(flightNow.Add(antigravityAICodeTokenRefreshBuffer)) {
				return tokenFlightResult{token: entry.accessToken, status: sdkauth.AntigravityProbeStatusSuccess}, nil
			}
		}

		client, cleanup, errClient := newAntigravityAICodeProbeTokenClient(proxyURL)
		if errClient != nil {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("build aicode token client: %w", errClient)
		}
		defer cleanup()

		form := url.Values{}
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", refreshToken)
		form.Set("client_id", antigravity.ClientID)
		form.Set("client_secret", antigravity.ClientSecret)
		form.Set("scope", antigravity.AICodeScope)

		tokenCtx, cancelToken := context.WithTimeout(ctx, antigravityAICodeTokenRequestTimeout)
		defer cancelToken()

		httpReq, errReq := http.NewRequestWithContext(tokenCtx, http.MethodPost, antigravityAICodeTokenEndpoint, strings.NewReader(form.Encode()))
		if errReq != nil {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("create aicode token request: %w", errReq)
		}
		httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, errHTTP := client.Do(httpReq)
		if errHTTP != nil {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("execute aicode token request: %w", errHTTP)
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("antigravity aicode token exchange: close body error: %v", errClose)
			}
		}()

		bodyBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, antigravityAICodeTokenMaxResponseBytes+1))
		if errRead != nil || len(bodyBytes) > antigravityAICodeTokenMaxResponseBytes {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("read aicode token response failed")
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError(bodyBytes)
			if (hasRPC && rpcErr.IsScopeInsufficient) || helps.IsAICodeInsufficientScopeError(resp.StatusCode, bodyBytes) {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, fmt.Errorf("aicode token exchange rejected for missing scope")
			}
			status := sdkauth.AntigravityProbeStatusTransientError
			if resp.StatusCode == http.StatusUnauthorized {
				status = sdkauth.AntigravityProbeStatusAuthError
			}
			return tokenFlightResult{status: status}, fmt.Errorf("aicode token exchange failed with status %d", resp.StatusCode)
		}
		if rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError(bodyBytes); hasRPC {
			if rpcErr.IsScopeInsufficient {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return tokenFlightResult{status: sdkauth.AntigravityProbeStatusScopeInsufficient}, fmt.Errorf("aicode token exchange in-band scope error")
			}
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("aicode token exchange in-band error: %s", rpcErr.Summary())
		}
		if !ojson.ValidBytes(bodyBytes) {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusTransientError}, fmt.Errorf("aicode token exchange returned invalid JSON")
		}
		parsed := ojson.ParseBytes(bodyBytes)
		accessToken := strings.TrimSpace(parsed.Get("access_token").String())
		if accessToken == "" {
			return tokenFlightResult{status: sdkauth.AntigravityProbeStatusAuthError}, fmt.Errorf("aicode token exchange returned empty access_token")
		}
		if expiresIn, okExp := antigravity.ParseExactJSONInt64(parsed.Get("expires_in")); okExp && expiresIn > 0 {
			mintedAt := antigravityNowFunc()
			antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
				accessToken: strings.Clone(accessToken),
				expiresAt:   mintedAt.Add(time.Duration(expiresIn) * time.Second),
			})
		}
		return tokenFlightResult{token: strings.Clone(accessToken), status: sdkauth.AntigravityProbeStatusSuccess}, nil
	})
	if res, ok := rawRes.(tokenFlightResult); ok {
		if errDo != nil {
			return "", res.status, errDo
		}
		return res.token, res.status, nil
	}
	return "", sdkauth.AntigravityProbeStatusTransientError, errDo
}

func (s *Service) probeAntigravityAICodeControlPlane(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, mode, proxyURL, userAgent string) (*sdkauth.AICodeConfigResponse, *sdkauth.AICodeLicensesResponse, string, antigravityAICodeProbeOutcome, antigravityAICodeLicenseOutcome) {
	if auth == nil || skipAntigravityAICodeProbeForTOS(auth, cfg) {
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	refreshToken := antigravityProbeRefreshGrant(auth)
	if refreshToken == "" {
		return nil, nil, "", antigravityAICodeProbeSkipped, antigravityAICodeLicenseNotAttempted
	}
	credKey := antigravityAICodeProbeCredentialKey(auth, refreshToken)
	if isAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()) {
		return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
	}

	aicodeToken, tokStatus, errTok := acquireAntigravityAICodeAccessToken(ctx, credKey, refreshToken, proxyURL)
	if errTok != nil || tokStatus != sdkauth.AntigravityProbeStatusSuccess || aicodeToken == "" {
		if tokStatus == sdkauth.AntigravityProbeStatusScopeInsufficient {
			return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
		}
		log.Warnf("antigravity aicode probe: downscoped token acquisition failed: %v", errTok)
		return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
	}

	baseURL, hasExplicitBaseURL := resolveAntigravityAICodeProbeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeProbeQuotaProject(auth)

	probeReq := sdkauth.AICodeProbeRequest{
		BaseURL:      baseURL,
		ProxyURL:     proxyURL,
		AccessToken:  aicodeToken,
		QuotaProject: quotaProject,
		UserAgent:    userAgent,
	}
	cfgResp, cfgStatus, errCfg := sdkauth.FetchAICodeConfig(ctx, probeReq)
	if errCfg != nil || cfgStatus != sdkauth.AntigravityProbeStatusSuccess || cfgResp == nil {
		if cfgStatus == sdkauth.AntigravityProbeStatusScopeInsufficient {
			markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
			return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
		}
		if cfgStatus == sdkauth.AntigravityProbeStatusUnauthorized {
			evictAntigravityAICodeToken(credKey)
		}
		log.Warnf("antigravity aicode probe: fetchConfig failed: %v", errCfg)
		return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
	}

	// Prod/Preprod consistency protection: when prod enables preprod without an explicit
	// endpoint override, confirm and adopt config from the preprod endpoint.
	if preprodEnabled, _ := cfgResp.BoolFlag(coreauth.AntigravityAICodeFlagUsePreprodEndpoint); !hasExplicitBaseURL && preprodEnabled {
		preprodReq := probeReq
		preprodReq.BaseURL = strings.TrimRight(strings.TrimSpace(antigravityAICodePreprodEndpoint), "/")
		preprodResp, preprodStatus, errPreprod := sdkauth.FetchAICodeConfig(ctx, preprodReq)
		if errPreprod != nil || preprodStatus != sdkauth.AntigravityProbeStatusSuccess || preprodResp == nil {
			if preprodStatus == sdkauth.AntigravityProbeStatusScopeInsufficient {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				return nil, nil, "", antigravityAICodeProbeScopeCooldown, antigravityAICodeLicenseNotAttempted
			}
			if preprodStatus == sdkauth.AntigravityProbeStatusUnauthorized {
				evictAntigravityAICodeToken(credKey)
			}
			log.Warnf("antigravity aicode probe: preprod fetchConfig failed after prod enabled preprod flag: %v", errPreprod)
			return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
		}
		if preprodStillEnabled, _ := preprodResp.BoolFlag(coreauth.AntigravityAICodeFlagUsePreprodEndpoint); !preprodStillEnabled {
			log.Warn("antigravity aicode probe: contradictory prod/preprod flag state (preprod returned use-aicode-preprod-endpoint=false); treating as transient error")
			return nil, nil, "", antigravityAICodeProbeTransientError, antigravityAICodeLicenseNotAttempted
		}
		cfgResp = preprodResp
		probeReq.BaseURL = preprodReq.BaseURL
	}

	var licensesResp *sdkauth.AICodeLicensesResponse
	licenseOutcome := antigravityAICodeLicenseNotAttempted
	fetchLicensesFlag, _ := cfgResp.BoolFlag(antigravityAICodeFlagUseFetchLicenses)
	if mode == internalconfig.AntigravityAICodeEndpointModeV1Alpha || fetchLicensesFlag {
		licResp, licStatus, errLic := sdkauth.FetchAICodeLicenses(ctx, probeReq)
		if errLic != nil || licStatus != sdkauth.AntigravityProbeStatusSuccess || licResp == nil {
			if licStatus == sdkauth.AntigravityProbeStatusScopeInsufficient {
				markAntigravityAICodeScopeInsufficient(credKey, antigravityNowFunc())
				licenseOutcome = antigravityAICodeLicenseScopeInsufficient
			} else if licStatus == sdkauth.AntigravityProbeStatusUnauthorized {
				evictAntigravityAICodeToken(credKey)
				licenseOutcome = antigravityAICodeLicenseTransientError
				log.Warnf("antigravity aicode probe: fetchLicenses unauthorized (retaining fetchConfig): %v", errLic)
			} else {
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

func effectiveAntigravityV1InternalEndpoint(auth *coreauth.Auth) string {
	if urls := effectiveAntigravityV1InternalBaseURLs(auth); len(urls) > 0 {
		return urls[0]
	}
	return strings.TrimRight(strings.TrimSpace(antigravityModelDefaultBaseURL), "/")
}

func (s *Service) probeAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, aicodeMode string, baseURLs []string, proxyURL, accessToken, userAgent, cacheKey, routeFingerprint, snapshotRouteFingerprint string) (antigravityModelCapabilityHints, antigravityProbeStatus) {
	project := ""
	if auth != nil && auth.Metadata != nil {
		project, _ = auth.Metadata["project_id"].(string)
	}
	aicodeTargetBaseURL, _ := resolveAntigravityAICodeProbeBaseURL(auth)
	v1internalURLs := filterNonAICodeProbeBaseURLs(baseURLs, aicodeTargetBaseURL)
	var (
		v1internalHints  sdkauth.AntigravityModelCapabilityHints
		v1internalStatus = sdkauth.AntigravityProbeStatusTransientError
	)
	if len(v1internalURLs) > 0 {
		v1internalHints, v1internalStatus = sdkauth.FetchAntigravityAvailableModels(ctx, sdkauth.AntigravityModelProbeRequest{
			BaseURLs:    v1internalURLs,
			ProxyURL:    proxyURL,
			AccessToken: accessToken,
			ProjectID:   project,
			UserAgent:   userAgent,
		})
	}
	if aicodeMode != internalconfig.AntigravityAICodeEndpointModeAuto && aicodeMode != internalconfig.AntigravityAICodeEndpointModeV1Alpha {
		return convertSDKCapabilityHints(v1internalHints), v1internalStatus
	}
	if ctx != nil && ctx.Err() != nil {
		return convertSDKCapabilityHints(v1internalHints), v1internalStatus
	}

	cfgResp, licensesResp, resolvedAICodeEndpoint, aicodeOutcome, licenseOutcome := s.probeAntigravityAICodeControlPlane(ctx, auth, cfg, aicodeMode, proxyURL, userAgent)
	if aicodeOutcome == antigravityAICodeProbeSuccess && cfgResp != nil {
		hasAuthoritativeV1InternalCatalog := v1internalStatus == sdkauth.AntigravityProbeStatusSuccess &&
			(v1internalHints.ModelIDs != nil || len(v1internalHints.ModelEnums) > 0)
		base := sdkauth.AntigravityModelCapabilityHints{}
		if v1internalStatus == sdkauth.AntigravityProbeStatusSuccess {
			base = v1internalHints
		}
		merged := sdkauth.MergeAICodeConfigIntoCapabilityHints(base, cfgResp, licensesResp, !hasAuthoritativeV1InternalCatalog)
		out := convertSDKCapabilityHints(merged)
		resolvedAICodeEndpointFP := coreauth.AntigravityAICodeEndpointFingerprint(resolvedAICodeEndpoint)
		switch licenseOutcome {
		case antigravityAICodeLicenseSuccess:
			if strings.TrimSpace(out.aicodeUserTier) != "" {
				out.aicodeUserTierEndpoint = resolvedAICodeEndpointFP
			} else {
				out.aicodeUserTierEndpoint = ""
			}
		case antigravityAICodeLicenseTransientError, antigravityAICodeLicenseScopeInsufficient:
			if resolvedAICodeEndpointFP != "" {
				if prevMeta, okPrev := s.lookupVerifiedPriorAICodeMetadata(ctx, auth, cacheKey, routeFingerprint, snapshotRouteFingerprint); okPrev {
					if priorTier := strings.TrimSpace(prevMeta.UserTier); priorTier != "" &&
						coreauth.AntigravityAICodeEndpointFingerprint(prevMeta.UserTierEndpoint) == resolvedAICodeEndpointFP {
						out.aicodeUserTier = strings.Clone(priorTier)
						out.aicodeUserTierEndpoint = resolvedAICodeEndpointFP
					}
				}
			}
		}
		return out, antigravityProbeStatusSuccess
	}

	if v1internalStatus == sdkauth.AntigravityProbeStatusSuccess {
		out := convertSDKCapabilityHints(v1internalHints)
		// Preserve last verified same-scope AICode metadata on transient v1alpha errors,
		// preprod contradictions, or scope cooldown (not when explicitly skipped for TOS/no grant).
		if aicodeOutcome == antigravityAICodeProbeTransientError || aicodeOutcome == antigravityAICodeProbeScopeCooldown {
			if prevMeta, okPrev := s.lookupVerifiedPriorAICodeMetadata(ctx, auth, cacheKey, routeFingerprint, snapshotRouteFingerprint); okPrev && !prevMeta.IsEmpty() {
				out.aicodeExperiences = maps.Clone(prevMeta.Experiences)
				out.aicodeSurfaceConfig = convertCoreSurfaceConfigToSDK(prevMeta.SurfaceConfig)
				out.aicodeUserTier = strings.Clone(prevMeta.UserTier)
				out.aicodeUserTierEndpoint = coreauth.AntigravityAICodeEndpointFingerprint(prevMeta.UserTierEndpoint)
				out.aicodeExperimentFlags = maps.Clone(prevMeta.ExperimentFlags)
				out.aicodeFlagsLoaded = prevMeta.FlagsLoaded
			}
		}
		return out, antigravityProbeStatusSuccess
	}
	return convertSDKCapabilityHints(v1internalHints), v1internalStatus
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
	return antigravityModelCapabilityHints{
		ModelIDs:                hints.ModelIDs,
		WebSearchModelIDs:       hints.WebSearchModelIDs,
		modelEnums:              hints.ModelEnums,
		thinkingGroups:          hints.ThinkingGroups,
		thinkingWebSearch:       hints.ThinkingWebSearch,
		deprecatedModelReroutes: hints.DeprecatedModelReroutes,
		deprecatedModelEnums:    hints.DeprecatedModelEnums,
	}, true
}

func applyAntigravityFetchedModelCapabilities(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	if len(models) == 0 || len(hints.WebSearchModelIDs) == 0 {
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

func newDynamicAntigravityModelInfo(id string, supportsWebSearch bool) *ModelInfo {
	info := &ModelInfo{
		ID:                        id,
		Object:                    "model",
		OwnedBy:                   "antigravity",
		Type:                      "antigravity",
		SupportsWebSearch:         supportsWebSearch,
		DisplayName:               id,
		Name:                      id,
		Description:               id,
		ContextLength:             1048576,
		MaxCompletionTokens:       65536,
		SupportedInputModalities:  []string{"text", "image", "audio", "video"},
		SupportedOutputModalities: []string{"text"},
	}
	if supportsWebSearch {
		ws := true
		info.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &ws}
	}
	return info
}

func synthesizeAntigravityOrchestratorModelInfos(models []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
	if hints.ModelIDs == nil {
		return models
	}
	byID := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		if m != nil {
			byID[normalizeAntigravityFetchedModelID(m.ID)] = m
		}
	}
	type synthEntry struct {
		baseID  string
		synthID string
	}
	entries := []synthEntry{
		{baseID: sdkauth.AntigravityOrchestratorBaseProModelID, synthID: sdkauth.AntigravityOrchestratorProModelID},
		{baseID: sdkauth.AntigravityOrchestratorBaseProModelID, synthID: sdkauth.AntigravityOrchestratorProG1ModelID},
		{baseID: sdkauth.AntigravityOrchestratorBaseFlashModelID, synthID: sdkauth.AntigravityOrchestratorWorkerModelID},
	}
	for _, entry := range entries {
		_, synthInCatalog := hints.ModelIDs[entry.synthID]
		_, baseInCatalog := hints.ModelIDs[entry.baseID]
		if !synthInCatalog && !baseInCatalog {
			continue
		}
		if _, alreadyPresent := byID[entry.synthID]; alreadyPresent {
			continue
		}
		_, wsSynth := hints.WebSearchModelIDs[entry.synthID]
		_, wsBase := hints.WebSearchModelIDs[entry.baseID]
		hasWS := wsSynth || wsBase
		var created *ModelInfo
		if base := byID[entry.baseID]; base != nil {
			created = cloneAntigravityModelInfo(base)
			created.ID = entry.synthID
			created.Name = entry.synthID
			if created.DisplayName != "" {
				created.DisplayName = entry.synthID
			}
			if hasWS {
				created.SupportsWebSearch = true
			}
		} else {
			created = newDynamicAntigravityModelInfo(entry.synthID, hasWS)
		}
		models = append(models, created)
		byID[entry.synthID] = created
	}
	return models
}

func synthesizeAntigravityDeprecatedModelInfos(models, staticModels []*ModelInfo, hints antigravityModelCapabilityHints) []*ModelInfo {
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
		if _, alreadyPresent := byID[normOld]; alreadyPresent {
			continue
		}
		targetID, _, ok := resolver.ResolveDeprecatedModel(normOld)
		if !ok || targetID == "" {
			continue
		}
		normTarget := normalizeAntigravityFetchedModelID(targetID)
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
			created = newDynamicAntigravityModelInfo(normOld, hasWS)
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
	if cfg == nil {
		cfg = &config.Config{}
	}
	staticModels := registry.GetAntigravityModels()
	models := filterAntigravityModels(staticModels, hints)
	models = synthesizeAntigravityOrchestratorModelInfos(models, hints)
	models = synthesizeAntigravityDeprecatedModelInfos(models, staticModels, hints)
	models = applyAntigravityFetchedModelCapabilities(models, hints)
	excluded := coreauth.AntigravityExcludedModels(auth, cfg)
	models = applyExcludedModels(models, excluded)
	models = applyOAuthModelAliasForAuth(cfg, "antigravity", auth.AuthKind(), auth.Attributes, models)
	models = s.appendPluginModels("antigravity", models, excluded)
	models = applyOAuthSettingsForAuth(cfg, "antigravity", auth.AuthKind(), models)
	return applyModelPrefixes(models, auth.Prefix, cfg.ForceModelPrefix)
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
			models := s.antigravityModelsForHintsWithConfig(current, hints, s.cfg)
			// Fence the cache-to-registry publication as well as the network result.
			// A newer successful catalog must never be replaced by an older caller.
			antigravityCapabilityMu.Lock()
			defer antigravityCapabilityMu.Unlock()
			entry := antigravityCapabilityCache[expectedKey]
			if entry.hints.revision != hints.revision {
				return false
			}
			reg := registry.GetGlobalRegistry()
			appliedEpoch, ok := reg.ReplaceClientModels(current.ID, providerKey, expectedRegEpoch, models)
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
						pub.registeredRouteFingerprint = antigravitySnapshotRouteFingerprint(current, resolveAntigravityAICodeModeWithConfig(s.cfg))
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
		if hints.staleRouteCleared {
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
		token, _ := snapshot.Metadata["access_token"].(string)
		failureKey := antigravityTokenFailureKey(key, strings.TrimSpace(token))
		epoch := GlobalModelRegistry().ClientRegistrationEpoch(snapshot.ID)
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[key]
		registered := entry.appliedRevision == entry.hints.revision && entry.appliedEpoch == epoch
		persisted := s.coreManager == nil || entry.hints.ModelIDs == nil || entry.persistedRevision == entry.hints.revision
		needsPublish := s.antigravitySnapshotNeedsPublishLocked(snapshot, key, entry, routeFP)
		seededStale := s.antigravitySeededSnapshotStaleLocked(snapshot, entry, routeFP)
		staleRevoke := entry.hints.ModelIDs == nil && s.antigravityPublishedSnapshotStaleForRouteLocked(snapshot.ID, key, routeFP)
		fresh := !needsPublish && !entry.checkSeededEnums && !seededStale && !staleRevoke && ((antigravityNowFunc().Before(entry.expiresAt) && registered && persisted) || antigravityNowFunc().Before(antigravityFailureNextRetryLocked(key, failureKey)))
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
		token, _ := auth.Metadata["access_token"].(string)
		failureKey := antigravityTokenFailureKey(key, strings.TrimSpace(token))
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

package cliproxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"golang.org/x/sync/singleflight"
)

const (
	antigravityModelBaseURLDaily     = sdkauth.AntigravityModelBaseURLDaily
	antigravityModelsPath            = sdkauth.AntigravityModelsPath
	antigravityPersistedHintsMetaKey = sdkauth.AntigravityPersistedHintsMetaKey
	antigravityCapabilityCacheTTL    = registry.ModelsRefreshInterval
	antigravityCapabilityRetryBase   = time.Minute
	antigravityCapabilityRetryMax    = 30 * time.Minute
	antigravityAuthErrorRetryBase    = 5 * time.Minute
	antigravityForbiddenRetryBase    = 5 * time.Minute
	antigravityForbiddenRetryMax     = 60 * time.Minute
	antigravityRefreshScanInterval   = time.Minute
	antigravityFailureMaxCount       = uint8(5)
)

type antigravityProbeStatus = sdkauth.AntigravityProbeStatus

const (
	antigravityProbeStatusSuccess        = sdkauth.AntigravityProbeStatusSuccess
	antigravityProbeStatusAuthError      = sdkauth.AntigravityProbeStatusAuthError
	antigravityProbeStatusTransientError = sdkauth.AntigravityProbeStatusTransientError
	antigravityProbeStatusForbidden      = sdkauth.AntigravityProbeStatusForbidden
)

type antigravityCapabilityCacheEntry struct {
	hints                    antigravityModelCapabilityHints
	expiresAt                time.Time
	summaryExpiresAt         time.Time
	catalogTokenKey          string
	lastUsed                 time.Time
	catalogProbe             antigravityProbeState
	summaryProbe             antigravityProbeState
	summaryFulfilledRevision uint64
	appliedRevision          uint64
	appliedEpoch             uint64
	persistedRevision        uint64
	pendingEnums             map[string]string
	pendingGroups            map[string]map[string]int
	pendingThinkingWebSearch map[string]bool
	pendingEnumGrant         [sha256.Size]byte
	checkSeededEnums         bool
}

type antigravityProbeState struct {
	revision uint64
	pending  bool
}

func (e *antigravityCapabilityCacheEntry) probeState(path string) *antigravityProbeState {
	if path == sdkauth.AntigravityQuotaSummaryPath {
		return &e.summaryProbe
	}
	return &e.catalogProbe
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

func antigravityTokenFailureKey(cacheKey, accessToken string) string {
	return cacheKey + fmt.Sprintf("/%x", sha256.Sum256([]byte(accessToken)))
}

func antigravityAuthErrorFailureKey(tokenFailureKey, path string) string {
	if path == "" || path == antigravityModelsPath {
		return tokenFailureKey
	}
	return tokenFailureKey + ":auth:" + path
}

func antigravityFailureNextRetryLocked(cacheKey, tokenFailureKey, path string) time.Time {
	nextRetry := antigravityAuthFailureCache[cacheKey+path].nextRetry
	authKey := antigravityAuthErrorFailureKey(tokenFailureKey, path)
	for _, key := range []string{authKey, tokenFailureKey + path} {
		if retry := antigravityAuthFailureCache[key].nextRetry; retry.After(nextRetry) {
			nextRetry = retry
		}
	}
	return nextRetry
}

var (
	antigravityNowFunc           = time.Now
	antigravityModelUserAgent    = misc.AntigravityUserAgent
	antigravityCapabilityMu      sync.RWMutex
	antigravityCapabilityCache   = make(map[string]antigravityCapabilityCacheEntry)
	antigravityAuthFailureCache  = make(map[string]antigravityFailureState)
	antigravityCapabilityGroup   singleflight.Group
	antigravityProbeSequence     atomic.Uint64
	antigravityProbeSlots        = make(chan struct{}, modelRegistrationMaxWorkersPerCategory)
	antigravitySummaryProbeSlots = make(chan struct{}, modelRegistrationMaxWorkersPerCategory)

	errAntigravityProbeUnavailable     = errors.New("antigravity model probe unavailable for credential")
	errAntigravityProbeCredentialStale = errors.New("antigravity model probe credential is no longer current")
)

type antigravityModelCapabilityHints struct {
	WebSearchModelIDs map[string]struct{}
	// Nil means unknown; an empty non-nil set is an authoritative empty catalog.
	ModelIDs           map[string]struct{}
	ModelQuotas        map[string]sdkauth.AntigravityModelQuota
	weeklyModelQuotas  map[string]sdkauth.AntigravityModelQuota
	quotaBuckets       []sdkauth.AntigravityQuotaBucket
	modelEnums         map[string]string
	thinkingGroups     map[string]map[string]int
	thinkingWebSearch  map[string]bool
	summaryRequestedAt time.Time
	lookedUpAt         time.Time
	revision           uint64
	updatedAt          time.Time
	expiresAt          time.Time
	routeFingerprint   string
}

type antigravityModelProbeResult struct {
	hints  antigravityModelCapabilityHints
	cached bool
}

func (h antigravityModelCapabilityHints) clone() antigravityModelCapabilityHints {
	h.WebSearchModelIDs = maps.Clone(h.WebSearchModelIDs)
	h.ModelIDs = maps.Clone(h.ModelIDs)
	h.ModelQuotas = maps.Clone(h.ModelQuotas)
	h.weeklyModelQuotas = maps.Clone(h.weeklyModelQuotas)
	h.quotaBuckets = slices.Clone(h.quotaBuckets)
	// Probe enums move to the cache entry's pending fields; cached hints never carry them.
	h.modelEnums, h.thinkingGroups, h.thinkingWebSearch = nil, nil, nil
	return h
}

func (h antigravityModelCapabilityHints) catalogCapabilities() antigravityModelCapabilityHints {
	h.ModelQuotas = nil
	h.weeklyModelQuotas = nil
	return h
}

func resolveAntigravityModelUserAgent(auth *coreauth.Auth) string {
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
	return antigravityModelUserAgent()
}

// antigravityCapabilityKey isolates catalogs by account, project, route and client
// fingerprint. Token rotation alone does not invalidate a successful catalog.
func (s *Service) antigravityCapabilityKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return antigravityCapabilityKeyForRoute(auth, antigravityQuotaSummaryBaseURLs(auth), s.antigravityModelFetchProxyURL(auth), resolveAntigravityModelUserAgent(auth))
}

func antigravityCapabilityKeyWithConfig(auth *coreauth.Auth, cfg *config.Config) string {
	if auth == nil {
		return ""
	}
	return antigravityCapabilityKeyForRoute(auth, antigravityQuotaSummaryBaseURLs(auth), antigravityModelFetchProxyURLWithConfig(auth, cfg), resolveAntigravityModelUserAgent(auth))
}

func antigravityCapabilityKeyForRoute(auth *coreauth.Auth, endpoints []string, proxy, userAgent string) string {
	project, _ := auth.Metadata["project_id"].(string)
	identity := auth.ID
	if identity == "" {
		token, _ := auth.Metadata["access_token"].(string)
		identity = fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	}
	return fmt.Sprintf("%q/%d/%x/%q/%q/%q/%q", identity, auth.RegistrationEpoch, sha256.Sum256([]byte(antigravityProbeRefreshGrant(auth))), project, endpoints, proxy, userAgent)
}

func (s *Service) cachedAntigravityHints(auth *coreauth.Auth) antigravityModelCapabilityHints {
	if auth == nil || isAntigravityAuthDisabled(auth) {
		return antigravityModelCapabilityHints{}
	}
	endpoint := antigravityModelBaseURLs(auth)[0]
	proxyURL := s.antigravityModelFetchProxyURL(auth)
	userAgent := resolveAntigravityModelUserAgent(auth)
	key := antigravityCapabilityKeyForRoute(auth, antigravityQuotaSummaryBaseURLs(auth), proxyURL, userAgent)
	routeFingerprint := sdkauth.AntigravityCapabilityRouteFingerprint(proxyURL, userAgent)
	return s.cachedAntigravityHintsForKey(auth, endpoint, routeFingerprint, key)
}

func (s *Service) cachedAntigravityHintsForKey(auth *coreauth.Auth, endpoint, routeFingerprint, key string) antigravityModelCapabilityHints {
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	antigravityCapabilityMu.RUnlock()
	if entry.hints.ModelIDs != nil {
		return entry.hints.catalogCapabilities().clone()
	}
	persisted, ok := s.persistedAntigravityHintsForAuth(auth, endpoint)
	if !ok {
		return entry.hints.catalogCapabilities().clone()
	}
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	entry = seedAntigravityCapabilityCacheLocked(key, persisted, routeFingerprint)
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

func seedAntigravityCapabilityCacheLocked(cacheKey string, persisted antigravityModelCapabilityHints, expectedRouteFingerprint string) antigravityCapabilityCacheEntry {
	entry := antigravityCapabilityCache[cacheKey]
	if entry.hints.ModelIDs != nil {
		return entry
	}
	now := antigravityNowFunc()
	seeded := persisted.clone()
	seeded.revision = antigravityProbeSequence.Add(1)
	entry.hints = seeded
	entry.persistedRevision = seeded.revision
	entry.expiresAt = persistedAntigravityHintsExpiresAt(seeded, expectedRouteFingerprint, now)
	entry.checkSeededEnums = !entry.expiresAt.IsZero()
	entry.lastUsed = now
	antigravityCapabilityCache[cacheKey] = entry
	return entry
}

func (s *Service) persistedAntigravityHintsForAuth(auth *coreauth.Auth, endpoint string) (antigravityModelCapabilityHints, bool) {
	if auth == nil || isAntigravityAuthDisabled(auth) {
		return antigravityModelCapabilityHints{}, false
	}
	var current *coreauth.Auth
	if s != nil && s.coreManager != nil && auth.ID != "" {
		var exists bool
		current, exists = s.coreManager.GetByID(auth.ID)
		if !exists || current == nil || isAntigravityAuthDisabled(current) || current.RegistrationEpoch != auth.RegistrationEpoch {
			return antigravityModelCapabilityHints{}, false
		}
	}
	project, _ := auth.Metadata["project_id"].(string)
	if hints, ok := parsePersistedAntigravityCapabilityHints(auth.Metadata, project, endpoint); ok {
		return hints, true
	}
	if current != nil {
		return parsePersistedAntigravityCapabilityHints(current.Metadata, project, endpoint)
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
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		UpdatedAt:         hints.updatedAt,
		ExpiresAt:         hints.expiresAt,
		RouteFingerprint:  hints.routeFingerprint,
	})
}

func parsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkauth.ParsePersistedAntigravityCapabilityHints(metadata, expectedProject, expectedEndpoint)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	return antigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		updatedAt:         hints.UpdatedAt,
		expiresAt:         hints.ExpiresAt,
		routeFingerprint:  hints.RouteFingerprint,
	}, true
}

func (s *Service) fetchAntigravityModelCapabilityHintsForAuth(ctx context.Context, auth *coreauth.Auth) antigravityModelCapabilityHints {
	_, hints := s.fetchAntigravityModelCapabilityHints(ctx, auth)
	return hints
}

// Return the key captured with the HTTP User-Agent so publication cannot label a
// result with a version resolved before or after the actual probe snapshot.
func (s *Service) fetchAntigravityModelCapabilityHints(ctx context.Context, auth *coreauth.Auth) (string, antigravityModelCapabilityHints) {
	key, hints, err := s.fetchAntigravityModelHints(ctx, auth, false)
	if err == nil && s.coreManager != nil {
		if windows := hints.quotaWindows(); len(windows) > 0 {
			_ = s.recordAntigravityQuota(ctx, auth, key, windows, hints.lookedUpAt, hints.revision, true)
		}
	}
	return key, hints
}

func (s *Service) fetchAntigravityModelHints(ctx context.Context, auth *coreauth.Auth, usageProbe bool) (string, antigravityModelCapabilityHints, error) {
	if auth == nil || auth.Metadata == nil || shouldSkipAntigravityModelProbe(auth, antigravityNowFunc()) || s.antigravityHomeEnabled() {
		return "", antigravityModelCapabilityHints{}, errAntigravityProbeUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, key := s.antigravityProbeRequest(auth)
	if !usageProbe {
		req.BaseURLs = req.BaseURLs[:1]
		hints, err := s.fetchAntigravityProbeHints(ctx, auth, req, key, antigravityModelsPath, false, 0)
		return key, hints, err
	}
	summary, err := s.fetchAntigravityProbeHints(ctx, auth, req, key, sdkauth.AntigravityQuotaSummaryPath, true, 0)
	if err != nil || len(summary.quotaBuckets) > 0 {
		return key, summary, err
	}
	catalog, err := s.fetchAntigravityCatalogFallback(ctx, auth, req, key, summary, 0)
	return key, catalog, err
}

func (s *Service) antigravityProbeRequest(auth *coreauth.Auth) (sdkauth.AntigravityModelProbeRequest, string) {
	project, _ := auth.Metadata["project_id"].(string)
	token, _ := auth.Metadata["access_token"].(string)
	req := sdkauth.AntigravityModelProbeRequest{
		BaseURLs: antigravityQuotaSummaryBaseURLs(auth), ProxyURL: s.antigravityModelFetchProxyURL(auth),
		AccessToken: strings.TrimSpace(token), ProjectID: project, UserAgent: resolveAntigravityModelUserAgent(auth),
	}
	return req, antigravityCapabilityKeyForRoute(auth, req.BaseURLs, req.ProxyURL, req.UserAgent)
}

func (s *Service) fetchAntigravityCatalogFallback(ctx context.Context, auth *coreauth.Auth, req sdkauth.AntigravityModelProbeRequest, key string, summary antigravityModelCapabilityHints, minCatalogRevision uint64) (antigravityModelCapabilityHints, error) {
	req.BaseURLs = req.BaseURLs[:1]
	catalog, err := s.fetchAntigravityProbeHints(ctx, auth, req, key, antigravityModelsPath, true, minCatalogRevision)
	if ctx.Err() != nil {
		return catalog, ctx.Err()
	}
	if err == nil {
		// Order fallback publication by the empty summary's timestamp and revision so a newer summary wins.
		catalog.lookedUpAt, catalog.revision = summary.lookedUpAt, summary.revision
	}
	return catalog, err
}

func (s *Service) fetchAntigravityProbeHints(ctx context.Context, auth *coreauth.Auth, req sdkauth.AntigravityModelProbeRequest, cacheKey, path string, bypassTTL bool, minCatalogRevision uint64) (antigravityModelCapabilityHints, error) {
	endpoint := req.BaseURLs[0]
	routeFingerprint := sdkauth.AntigravityCapabilityRouteFingerprint(req.ProxyURL, req.UserAgent)
	cached := func() antigravityModelCapabilityHints {
		return s.cachedAntigravityHintsForKey(auth, endpoint, routeFingerprint, cacheKey)
	}
	if err := ctx.Err(); err != nil {
		return cached(), err
	}
	if !s.antigravityDirectAPIEnabled() {
		// Every Cloud Code probe passes here; quota-only mode refuses even a path the entry gates missed.
		return cached(), config.ErrAntigravityDirectAPIDisabled
	}
	if req.AccessToken == "" {
		return cached(), errors.New("antigravity model probe requires an access token")
	}
	tokenFailureKey := antigravityTokenFailureKey(cacheKey, req.AccessToken)
	flightKey := tokenFailureKey + path
	slots := antigravityProbeSlots
	if path == sdkauth.AntigravityQuotaSummaryPath {
		slots = antigravitySummaryProbeSlots
	}
	checkBackoff := func() error {
		if retry := antigravityFailureNextRetryLocked(cacheKey, tokenFailureKey, path); antigravityNowFunc().Before(retry) {
			return fmt.Errorf("antigravity model probe in backoff until %s", retry.UTC().Format(time.RFC3339))
		}
		return nil
	}
	lookup := func() (antigravityModelCapabilityHints, bool, error) {
		persisted, hasPersisted := s.persistedAntigravityHintsForAuth(auth, endpoint)
		antigravityCapabilityMu.Lock()
		defer antigravityCapabilityMu.Unlock()
		entry, exists := antigravityCapabilityCache[cacheKey]
		if entry.hints.ModelIDs == nil && hasPersisted {
			entry = seedAntigravityCapabilityCacheLocked(cacheKey, persisted, routeFingerprint)
			exists = true
		}
		now := antigravityNowFunc()
		if exists {
			entry.lastUsed = now
			antigravityCapabilityCache[cacheKey] = entry
		}
		if err := checkBackoff(); err != nil {
			return entry.hints.catalogCapabilities().clone(), true, err
		}
		fresh := now.Before(entry.expiresAt)
		if minCatalogRevision != 0 && fresh && entry.hints.revision >= minCatalogRevision &&
			entry.catalogTokenKey == tokenFailureKey && (!entry.catalogProbe.pending || entry.catalogProbe.revision == entry.hints.revision) {
			return entry.hints.clone(), true, nil
		}
		return entry.hints.catalogCapabilities().clone(), !bypassTTL && fresh, nil
	}
	// The initiating caller owns the shared HTTP operation. Followers may cancel
	// their own wait without canceling that operation or blocking a refresh worker.
	probe := func() (antigravityModelProbeResult, error) {
		if hints, skip, err := lookup(); skip {
			return antigravityModelProbeResult{hints: hints, cached: err == nil}, err
		}
		ctx, finish, active := s.beginAntigravityAccountProbe(ctx, auth, cacheKey, flightKey, req.AccessToken)
		if !active {
			return antigravityModelProbeResult{hints: cached()}, errAntigravityProbeCredentialStale
		}
		defer finish()
		antigravityCapabilityMu.Lock()
		revision := antigravityProbeSequence.Add(1)
		lookedUpAt := antigravityNowFunc()
		entry := antigravityCapabilityCache[cacheKey]
		*entry.probeState(path) = antigravityProbeState{revision: revision, pending: true}
		entry.lastUsed = lookedUpAt
		antigravityCapabilityCache[cacheKey] = entry
		antigravityCapabilityMu.Unlock()
		defer func() {
			antigravityCapabilityMu.Lock()
			current := antigravityCapabilityCache[cacheKey]
			if state := current.probeState(path); state.revision == revision {
				state.pending = false
				antigravityCapabilityCache[cacheKey] = current
			}
			antigravityCapabilityMu.Unlock()
		}()
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return antigravityModelProbeResult{hints: cached()}, ctx.Err()
		}
		defer func() { <-slots }()
		// A released slot can win the select while cancellation is propagating.
		if err := ctx.Err(); err != nil {
			return antigravityModelProbeResult{hints: cached()}, err
		}
		// Re-check current credential eligibility after waiting for a probe slot,
		// since token expiry passes without emitting an auth-change notification.
		probeAuth := auth
		if s.coreManager != nil && auth.ID != "" {
			currentAuth, exists := s.coreManager.GetByID(auth.ID)
			if !exists || currentAuth == nil || currentAuth.RegistrationEpoch != auth.RegistrationEpoch {
				return antigravityModelProbeResult{hints: cached()}, errAntigravityProbeCredentialStale
			}
			if currentToken, _ := currentAuth.Metadata["access_token"].(string); strings.TrimSpace(currentToken) != req.AccessToken {
				return antigravityModelProbeResult{hints: cached()}, errAntigravityProbeCredentialStale
			}
			probeAuth = currentAuth
		}
		if shouldSkipAntigravityModelProbe(probeAuth, antigravityNowFunc()) {
			return antigravityModelProbeResult{hints: cached()}, errAntigravityProbeUnavailable
		}
		s.cfgMu.RLock()
		lifetime := s.antigravityContext
		s.cfgMu.RUnlock()
		if lifetime != nil && lifetime.Err() != nil {
			return antigravityModelProbeResult{hints: cached()}, lifetime.Err()
		}
		antigravityCapabilityMu.RLock()
		err := checkBackoff()
		antigravityCapabilityMu.RUnlock()
		if err != nil {
			return antigravityModelProbeResult{hints: cached()}, err
		}
		hints, status := probeAntigravity(ctx, req, path)
		hints.lookedUpAt, hints.revision = lookedUpAt, revision
		attempt := s.newAntigravityProbeAttempt(auth, probeAuth, req.AccessToken, routeFingerprint, status)
		hints, err = s.finishAntigravityModelProbe(ctx, attempt, cacheKey, tokenFailureKey, path, hints, status)
		return antigravityModelProbeResult{hints: hints}, err
	}
	for {
		if hints, skip, err := lookup(); skip {
			return hints, err
		}
		var startedOrCanceled atomic.Bool
		resultCh := antigravityCapabilityGroup.DoChan(flightKey, func() (any, error) {
			if !startedOrCanceled.CompareAndSwap(false, true) {
				return antigravityModelProbeResult{}, ctx.Err()
			}
			return probe()
		})
		select {
		case <-ctx.Done():
			// The leader owns its network slot and auth watcher until they unwind.
			if !startedOrCanceled.CompareAndSwap(false, true) {
				<-resultCh
			}
			return cached(), ctx.Err()
		case shared := <-resultCh:
			result := shared.Val.(antigravityModelProbeResult)
			if !result.cached {
				return result.hints.clone(), shared.Err
			}
			if !bypassTTL {
				return result.hints.catalogCapabilities().clone(), shared.Err
			}
		}
	}
}

// antigravityProbeAttempt identifies the credential snapshot and route a probe ran with.
type antigravityProbeAttempt struct {
	probeAuth          *coreauth.Auth
	routeFingerprint   string
	terminalFailureKey string
	terminalAuthID     string
	terminalAuthError  bool
}

// newAntigravityProbeAttempt resolves terminal 401 suppression against the latest same-epoch credential.
func (s *Service) newAntigravityProbeAttempt(auth, probeAuth *coreauth.Auth, accessToken, routeFingerprint string, status antigravityProbeStatus) antigravityProbeAttempt {
	attempt := antigravityProbeAttempt{
		probeAuth:          probeAuth,
		routeFingerprint:   routeFingerprint,
		terminalFailureKey: antigravityTerminalAuthFailureKey(probeAuth, accessToken),
	}
	if probeAuth != nil {
		attempt.terminalAuthID = probeAuth.ID
	}
	if status != antigravityProbeStatusAuthError || probeAuth == nil {
		return attempt
	}
	latestAuth := probeAuth
	if s != nil && s.coreManager != nil && auth != nil && auth.ID != "" {
		if currentAuth, exists := s.coreManager.GetByID(auth.ID); exists && currentAuth != nil && currentAuth.RegistrationEpoch == auth.RegistrationEpoch {
			latestAuth = currentAuth
		}
	}
	attempt.terminalAuthError = isAntigravityRefreshTerminallyRejected(latestAuth)
	attempt.terminalAuthID = latestAuth.ID
	attempt.terminalFailureKey = antigravityTerminalAuthFailureKey(latestAuth, accessToken)
	return attempt
}

func (s *Service) finishAntigravityModelProbe(ctx context.Context, attempt antigravityProbeAttempt, cacheKey, tokenFailureKey, path string, hints antigravityModelCapabilityHints, status antigravityProbeStatus) (antigravityModelCapabilityHints, error) {
	trackTerminal := s != nil && s.coreManager != nil
	result, staleTerminal, catalogFailed, err := recordAntigravityModelProbe(ctx, attempt, cacheKey, tokenFailureKey, path, hints, status, trackTerminal)
	if catalogFailed && attempt.probeAuth != nil {
		// A nil map only renews an existing matching local enum snapshot.
		coreauth.StoreAntigravityModelEnums(ctx, attempt.probeAuth, nil)
	}
	s.pruneStaleAntigravityTerminalFailures(staleTerminal)
	return result, err
}

// recordAntigravityModelProbe applies one probe result to the capability and failure caches.
// catalogFailed reports a current catalog probe that did not return a catalog.
func recordAntigravityModelProbe(ctx context.Context, attempt antigravityProbeAttempt, cacheKey, tokenFailureKey, path string, hints antigravityModelCapabilityHints, status antigravityProbeStatus, trackTerminal bool) (antigravityModelCapabilityHints, []antigravityTerminalFailureRef, bool, error) {
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	current := antigravityCapabilityCache[cacheKey]
	if err := ctx.Err(); err != nil {
		return current.hints.clone(), nil, false, err
	}
	if current.probeState(path).revision != hints.revision {
		return current.hints.clone(), nil, false, errors.New("antigravity model probe was superseded")
	}
	now := antigravityNowFunc()
	for key, other := range antigravityCapabilityCache {
		if key != cacheKey && !other.catalogProbe.pending && !other.summaryProbe.pending && now.Sub(other.lastUsed) > 2*antigravityCapabilityCacheTTL {
			delete(antigravityCapabilityCache, key)
		}
	}
	var staleTerminal []antigravityTerminalFailureRef
	for key, failure := range antigravityAuthFailureCache {
		if failure.terminal {
			// Terminal entries expire only once their credential no longer matches; the caller checks that outside the lock.
			if trackTerminal && failure.authID != "" && now.Sub(failure.lastFailure) > 2*antigravityCapabilityCacheTTL {
				staleTerminal = append(staleTerminal, antigravityTerminalFailureRef{key: key, authID: failure.authID, lastFailure: failure.lastFailure})
			}
			continue
		}
		if now.Sub(failure.lastFailure) > 2*antigravityCapabilityCacheTTL {
			delete(antigravityAuthFailureCache, key)
		}
	}
	forbiddenKey, transientKey := cacheKey+path, tokenFailureKey+path
	authErrorKey := antigravityAuthErrorFailureKey(tokenFailureKey, path)
	summary := path == sdkauth.AntigravityQuotaSummaryPath
	if status == antigravityProbeStatusSuccess && (summary || hints.ModelIDs != nil) {
		delete(antigravityAuthFailureCache, transientKey)
		delete(antigravityAuthFailureCache, forbiddenKey)
		current.lastUsed = now
		if !summary {
			expiresAt := now.Add(antigravityCapabilityCacheTTL)
			hints.updatedAt, hints.expiresAt, hints.routeFingerprint = now, expiresAt, attempt.routeFingerprint
			current.pendingEnums = hints.modelEnums
			current.pendingGroups = hints.thinkingGroups
			current.pendingThinkingWebSearch = hints.thinkingWebSearch
			if attempt.probeAuth != nil {
				current.pendingEnumGrant = antigravityModelEnumGrant(attempt.probeAuth)
			}
			current.checkSeededEnums = false
			hints = hints.clone()
			current.hints = hints
			current.catalogTokenKey = tokenFailureKey
			current.expiresAt = expiresAt
		}
		antigravityCapabilityCache[cacheKey] = current
		// An unsupported summary does not validate the token. An overlapping probe may also have recorded a new 401.
		if (!summary || len(hints.quotaBuckets) > 0) && !hints.lookedUpAt.Before(antigravityAuthFailureCache[authErrorKey].nextRetry) {
			delete(antigravityAuthFailureCache, authErrorKey)
			if attempt.terminalFailureKey != "" {
				delete(antigravityAuthFailureCache, attempt.terminalFailureKey)
			}
		}
		return hints, staleTerminal, false, nil
	}
	probeErr := errors.New("antigravity model probe did not return a catalog")
	if summary {
		probeErr = errors.New("antigravity quota summary probe failed")
	}
	switch status {
	case antigravityProbeStatusForbidden:
		// Endpoint-specific 403s persist across routine token rotation.
		antigravityAuthFailureCache[forbiddenKey] = nextAntigravityForbiddenFailure(antigravityAuthFailureCache[forbiddenKey], now, rand.Int64N)
		probeErr = errors.New("antigravity model probe forbidden (403)")
	case antigravityProbeStatusAuthError:
		if !summary && attempt.terminalAuthError && attempt.terminalFailureKey != "" {
			// The refresh grant is terminally rejected and this access_token is confirmed unauthorized;
			// suppress further probes for this credential and token regardless of route.
			// Fork: only a catalog 401 confirms it; a summary 401 keeps its path-scoped backoff.
			delete(antigravityAuthFailureCache, authErrorKey)
			antigravityAuthFailureCache[attempt.terminalFailureKey] = antigravityFailureState{
				failures:    antigravityFailureMaxCount,
				lastFailure: now,
				terminal:    true,
				authID:      attempt.terminalAuthID,
			}
		} else {
			// 401 unauthorized failures back off longer for the same token while retrying immediately on token refresh.
			antigravityAuthFailureCache[authErrorKey] = nextAntigravityAuthErrorFailure(antigravityAuthFailureCache[authErrorKey], now, rand.Int64N)
		}
		probeErr = errors.New("antigravity model probe unauthorized (401)")
	default:
		previous := antigravityAuthFailureCache[transientKey]
		if authFailure := antigravityAuthFailureCache[authErrorKey]; authFailure.failures > previous.failures {
			previous = authFailure
		}
		antigravityAuthFailureCache[transientKey] = nextAntigravityFailure(previous, now, rand.Int64N)
	}
	retained := current.hints.catalogCapabilities().clone()
	if status == antigravityProbeStatusSuccess && len(hints.WebSearchModelIDs) > 0 {
		retained.WebSearchModelIDs = hints.WebSearchModelIDs
	}
	return retained, staleTerminal, !summary, probeErr
}

func probeAntigravity(ctx context.Context, req sdkauth.AntigravityModelProbeRequest, path string) (antigravityModelCapabilityHints, antigravityProbeStatus) {
	if path == sdkauth.AntigravityQuotaSummaryPath {
		requestedAt := antigravityNowFunc()
		buckets, status := sdkauth.FetchAntigravityQuotaSummary(ctx, req)
		return antigravityModelCapabilityHints{quotaBuckets: buckets, summaryRequestedAt: requestedAt}, status
	}
	hints, status := sdkauth.FetchAntigravityAvailableModels(ctx, req)
	return antigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		ModelQuotas:       hints.ModelQuotas,
		weeklyModelQuotas: hints.WeeklyModelQuotas,
		modelEnums:        hints.ModelEnums,
		thinkingGroups:    hints.ThinkingGroups,
		thinkingWebSearch: hints.ThinkingWebSearch,
	}, status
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

// antigravityQuotaSummaryBaseURLs tries both Cloud Code endpoints unless the credential pins its own.
func antigravityQuotaSummaryBaseURLs(auth *coreauth.Auth) []string {
	if urls := coreauth.AntigravityConfiguredModelBaseURLs(auth); len(urls) > 0 {
		return urls
	}
	return []string{antigravityModelBaseURLDaily, sdkauth.AntigravityModelBaseURLProd}
}

func parseAntigravityModelCapabilityHints(body []byte) (antigravityModelCapabilityHints, bool) {
	hints, ok := sdkauth.ParseAntigravityModelCapabilityHints(body)
	if !ok {
		return antigravityModelCapabilityHints{}, false
	}
	return antigravityModelCapabilityHints{
		ModelIDs:          hints.ModelIDs,
		WebSearchModelIDs: hints.WebSearchModelIDs,
		ModelQuotas:       hints.ModelQuotas,
		weeklyModelQuotas: hints.WeeklyModelQuotas,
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
	models := filterAntigravityModels(registry.GetAntigravityModels(), hints)
	models = applyAntigravityFetchedModelCapabilities(models, hints)
	excluded := coreauth.AntigravityExcludedModels(auth, cfg)
	models = applyExcludedModels(models, excluded)
	models = applyOAuthModelAliasForAuth(cfg, "antigravity", auth.AuthKind(), auth.Attributes, models)
	models = s.appendPluginModels("antigravity", models, excluded)
	models = applyOAuthSettingsForAuth(cfg, "antigravity", auth.AuthKind(), models)
	return applyModelPrefixes(models, auth.Prefix, cfg.ForceModelPrefix)
}

func (s *Service) asyncProbeAntigravityCapabilities(ctx context.Context, auth *coreauth.Auth, providerKey string) {
	s.queueAntigravitySummaryRefresh(ctx, auth)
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
	if hints.ModelIDs == nil && len(hints.WebSearchModelIDs) == 0 {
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
// Each endpoint has its own network concurrency limit.
func (s *Service) refreshAntigravityModels(ctx context.Context) {
	if s == nil || s.coreManager == nil || s.antigravityHomeEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.antigravityDirectAPIEnabled() {
		s.refreshAntigravityCLIQuotaIfDue(ctx)
		return
	}
	// A version change also invalidates connected probes. Cancel them before
	// queuing successors so a stalled old request cannot hold its account worker.
	s.cancelStaleAntigravityProbes("")
	usage := s.NewAntigravityUsageLookup()
	for _, auth := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if auth == nil || shouldSkipAntigravityModelProbe(auth, antigravityNowFunc()) || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		snapshot := auth.Clone()
		key := s.antigravityCapabilityKey(snapshot)
		token, _ := snapshot.Metadata["access_token"].(string)
		failureKey := antigravityTokenFailureKey(key, strings.TrimSpace(token))
		epoch := GlobalModelRegistry().ClientRegistrationEpoch(snapshot.ID)
		antigravityCapabilityMu.RLock()
		entry := antigravityCapabilityCache[key]
		registered := entry.appliedRevision == entry.hints.revision && entry.appliedEpoch == epoch
		persisted := s.coreManager == nil || entry.hints.ModelIDs == nil || entry.persistedRevision == entry.hints.revision
		now := antigravityNowFunc()
		catalogSettled := (now.Before(entry.expiresAt) && registered && persisted) ||
			now.Before(antigravityFailureNextRetryLocked(key, failureKey, antigravityModelsPath))
		// Unpublished probe enums or an unverified seeded snapshot keep the catalog due, even in backoff.
		catalogDue := entry.pendingEnums != nil || entry.checkSeededEnums || !catalogSettled
		summaryDue := usage.Eligible(snapshot) && !now.Before(antigravitySummaryRefreshAtLocked(key, failureKey))
		antigravityCapabilityMu.RUnlock()
		if summaryDue {
			s.queueAntigravitySummaryRefresh(ctx, snapshot)
		}
		if catalogDue {
			s.scheduleAntigravityModelRefresh(ctx, snapshot)
		}
	}
}

func (s *Service) scheduleAntigravityModelRefresh(ctx context.Context, auth *coreauth.Auth) {
	s.queueAntigravityModelRefresh(ctx, auth, "antigravity")
}

func antigravitySummaryRefreshAtLocked(cacheKey, tokenFailureKey string) time.Time {
	entry := antigravityCapabilityCache[cacheKey]
	expiresAt := entry.summaryExpiresAt
	if retry := antigravityFailureNextRetryLocked(cacheKey, tokenFailureKey, sdkauth.AntigravityQuotaSummaryPath); retry.After(expiresAt) {
		return retry
	}
	return expiresAt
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
	if !s.antigravityDirectAPIEnabled() {
		return s.nextAntigravityCLIQuotaDelay()
	}
	usage := s.NewAntigravityUsageLookup()
	for _, auth := range s.coreManager.List() {
		if auth == nil || shouldSkipAntigravityModelProbe(auth, now) || !strings.EqualFold(auth.Provider, "antigravity") {
			continue
		}
		key := s.antigravityCapabilityKey(auth)
		token, _ := auth.Metadata["access_token"].(string)
		failureKey := antigravityTokenFailureKey(key, strings.TrimSpace(token))
		antigravityCapabilityMu.RLock()
		retry := antigravityFailureNextRetryLocked(key, failureKey, antigravityModelsPath)
		expiry := antigravityCapabilityCache[key].expiresAt
		var summary time.Time
		if usage.Eligible(auth) {
			summary = antigravitySummaryRefreshAtLocked(key, failureKey)
		}
		antigravityCapabilityMu.RUnlock()
		for _, deadline := range []time.Time{retry, expiry, summary} {
			if deadline.After(now) && deadline.Before(next) {
				next = deadline
			}
		}
	}
	return next.Sub(now)
}

func (s *Service) runAntigravityModelRefresh(ctx context.Context) {
	wake := s.antigravityModelRefreshWake()
	// Check quota at startup, like Claude/Codex.
	if !s.antigravityDirectAPIEnabled() {
		s.refreshAntigravityModels(ctx)
	}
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

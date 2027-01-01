package auth

import (
	"container/list"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	defaultHomeSessionAliasTTL = time.Hour
	homeSessionAliasCleanupOps = 256
	homeSessionAliasSoftLimit  = 4096

	// homeDispatchedCanonicalSessionIDMetadataKey records the immutable canonical
	// session ID actually dispatched to Home so post-auth interceptors recomputing
	// CanonicalSessionIDMetadataKey cannot split verified binding groups on writeback.
	homeDispatchedCanonicalSessionIDMetadataKey = "_home_dispatched_canonical_session_id"
	homeLCPRouteVersionMetadataKey              = "_home_lcp_route_version"
	homeLCPRouteGrantMetadataKey                = "_home_lcp_route_grant"
	homeLCPPreserveCrossAccountPinMetadataKey   = "_home_lcp_preserve_cross_account_pin"
)

func isHomeLCPPreserveCrossAccountPinMetadata(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	flag, ok := meta[homeLCPPreserveCrossAccountPinMetadataKey].(bool)
	return ok && flag
}

type homeSessionAliasEntry struct {
	canonical         string
	canonicalVerified bool
	expiresAt         time.Time
	aliases           []string
	verifiedAliases   []string
	authID            string
	provider          string
	crossAccount      bool
	lcpRouteGrant     string
	lcpRouteVersion   uint64
}

func (e homeSessionAliasEntry) isVerifiedFor(alias string) bool {
	if !isRealHomeBoundAuthID(e.authID) {
		return false
	}
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return false
	}
	bounded := cliproxysession.BoundSessionIdentity(alias)
	if e.canonicalVerified && (e.canonical == alias || (bounded != "" && cliproxysession.BoundSessionIdentity(e.canonical) == bounded)) {
		return true
	}
	for _, verified := range e.verifiedAliases {
		if verified == alias || (bounded != "" && cliproxysession.BoundSessionIdentity(verified) == bounded) {
			return true
		}
	}
	return false
}

// homeSessionAliasCache reconciles multiple client identifiers for one Home
// session without changing Home's single-session-ID protocol.
type homeSessionAliasCache struct {
	mu               sync.RWMutex
	entries          map[string]homeSessionAliasEntry
	groups           map[string]homeSessionAliasEntry
	evictionOrder    *list.List
	evictionElements map[string]*list.Element
	ops              uint64
	routeSeq         uint64
}

// peekEntry resolves the live Home alias group for one candidate without
// mutating expiration, eviction order, or cleanup counters.
func (c *homeSessionAliasCache) peekEntry(now time.Time, raw string) (homeSessionAliasEntry, bool) {
	if c == nil {
		return homeSessionAliasEntry{}, false
	}
	alias := strings.TrimSpace(raw)
	if alias == "" {
		return homeSessionAliasEntry{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if entry, ok := c.entries[alias]; ok && now.Before(entry.expiresAt) {
		return entry, true
	}
	if entry, ok := c.groups[alias]; ok && now.Before(entry.expiresAt) {
		return entry, true
	}
	return homeSessionAliasEntry{}, false
}

// peekAny resolves the canonical Home session ID for the first live alias
// without mutating expiration, eviction order, or cleanup counters.
func (c *homeSessionAliasCache) peekAny(now time.Time, candidates ...string) (string, bool) {
	if c == nil || len(candidates) == 0 {
		return "", false
	}
	for _, raw := range candidates {
		if entry, ok := c.peekEntry(now, raw); ok {
			return entry.canonical, true
		}
	}
	return "", false
}

func (c *homeSessionAliasCache) canonical(primary, fallback string, ttl time.Duration, now time.Time) string {
	return c.canonicalWithAliases(primary, fallback, nil, ttl, now)
}

func (c *homeSessionAliasCache) canonicalWithAliases(primary, fallback string, extraAliases []string, ttl time.Duration, now time.Time) string {
	primary = strings.TrimSpace(primary)
	fallback = strings.TrimSpace(fallback)
	if primary == "" {
		return ""
	}
	if ttl <= 0 {
		ttl = defaultHomeSessionAliasTTL
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	c.ops++
	if c.ops%homeSessionAliasCleanupOps == 0 {
		c.cleanupLocked(now)
	}

	canonical := primary
	aliases := mergeSessionAliases(nil, primary, fallback)
	if len(extraAliases) > 0 {
		aliases = mergeSessionAliases(aliases, extraAliases...)
	}
	previousGroups := make(map[string]homeSessionAliasEntry, 2)
	remember := func(entry homeSessionAliasEntry) {
		previousGroups[entry.canonical] = entry
	}

	primaryFound := false
	canonicalFromLiveAlias := false
	if existing, ok := c.entryLocked(primary, now); ok {
		primaryFound = true
		canonicalFromLiveAlias = true
		canonical = existing.canonical
		remember(existing)
		aliases = mergeSessionAliases(aliases, existing.aliases...)
	}
	if fallback != "" && fallback != primary {
		if existing, ok := c.entryLocked(fallback, now); ok {
			canonicalFromLiveAlias = true
			if !primaryFound {
				canonical = existing.canonical
			}
			remember(existing)
			aliases = mergeSessionAliases(aliases, existing.aliases...)
		}
	}
	for _, extra := range extraAliases {
		extra = strings.TrimSpace(extra)
		if extra == "" || extra == primary || extra == fallback {
			continue
		}
		if existing, ok := c.entryLocked(extra, now); ok {
			canonicalFromLiveAlias = true
			if !primaryFound {
				canonical = existing.canonical
			}
			remember(existing)
			aliases = mergeSessionAliases(aliases, existing.aliases...)
		}
	}
	if canonicalFromLiveAlias {
		if existing, ok := c.groupLocked(canonical, now); ok {
			remember(existing)
			aliases = mergeSessionAliases(aliases, existing.aliases...)
		}
	}
	if !canonicalFromLiveAlias {
		if _, ok := c.groupLocked(canonical, now); ok {
			return canonical
		}
	}
	// Protect verified canonical keys that exist in c.groups (even when compacted
	// out of c.entries) so pre-RPC merges never overwrite or shadow entries[verifiedCanonical].
	for _, alias := range aliases {
		if existing, ok := c.groupLocked(alias, now); ok && existing.canonical != canonical && isRealHomeBoundAuthID(existing.authID) {
			remember(existing)
		}
		if existing, ok := c.entryLocked(alias, now); ok && existing.canonical != canonical && isRealHomeBoundAuthID(existing.authID) {
			remember(existing)
		}
	}
	var (
		preservedAuthID            string
		preservedProvider          string
		preservedVerifiedAliases   []string
		preservedCanonicalVerified bool
		preservedCrossAccount      bool
	)
	protectedAliases := make(map[string]struct{})
	// Only retain a verified binding when canonical itself already owns it.
	// Never carry over an authID from another canonical group onto an unverified
	// canonical ID before a real execution succeeds, and never destroy or absorb
	// an existing verified binding group during a pre-RPC merge.
	if owner, okOwner := previousGroups[canonical]; okOwner && isRealHomeBoundAuthID(owner.authID) {
		preservedAuthID = owner.authID
		preservedProvider = owner.provider
		preservedVerifiedAliases = owner.verifiedAliases
		preservedCanonicalVerified = owner.canonicalVerified
	}
	for _, previous := range previousGroups {
		if previous.canonical != canonical && isRealHomeBoundAuthID(previous.authID) {
			protectedAliases[previous.canonical] = struct{}{}
			for _, alias := range previous.aliases {
				protectedAliases[alias] = struct{}{}
			}
			for _, verified := range previous.verifiedAliases {
				protectedAliases[verified] = struct{}{}
			}
			continue
		}
		if previous.crossAccount {
			preservedCrossAccount = true
		}
		c.removeGroupLocked(previous)
	}
	if len(protectedAliases) > 0 {
		filtered := make([]string, 0, len(aliases))
		for _, alias := range aliases {
			if _, protected := protectedAliases[alias]; protected {
				continue
			}
			filtered = append(filtered, alias)
		}
		aliases = filtered
	}

	aliases = compactHomeSessionAliases(mergeSessionAliases(aliases, canonical))
	c.setGroupLocked(homeSessionAliasEntry{
		canonical:         canonical,
		canonicalVerified: preservedCanonicalVerified,
		expiresAt:         now.Add(ttl),
		aliases:           aliases,
		verifiedAliases:   preservedVerifiedAliases,
		authID:            preservedAuthID,
		provider:          preservedProvider,
		crossAccount:      preservedCrossAccount,
	})
	c.enforceLimitLocked(homeSessionAliasSoftLimit)
	return canonical
}

// bindAuth records a verified credential binding onto the Home session alias group
// after a normal Home execution succeeds.
func (c *homeSessionAliasCache) bindAuth(canonicalHint, primary, fallback string, extraAliases []string, authID, provider string, crossAccount bool, ttl time.Duration, now time.Time) {
	if c == nil {
		return
	}
	authID = strings.TrimSpace(authID)
	if !isRealHomeBoundAuthID(authID) {
		return
	}
	canonicalHint = strings.TrimSpace(canonicalHint)
	primary = strings.TrimSpace(primary)
	fallback = strings.TrimSpace(fallback)
	if primary == "" {
		primary = canonicalHint
	}
	if primary == "" {
		return
	}
	if ttl <= 0 {
		ttl = defaultHomeSessionAliasTTL
	}
	provider = canonicalSchedulingProvider(provider)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	c.ops++
	if c.ops%homeSessionAliasCleanupOps == 0 {
		c.cleanupLocked(now)
	}

	lookupKeys := mergeSessionAliases(nil, primary, canonicalHint, fallback)
	if len(extraAliases) > 0 {
		lookupKeys = mergeSessionAliases(lookupKeys, extraAliases...)
	}
	lookupSet := make(map[string]struct{}, len(lookupKeys)+1)
	for _, key := range lookupKeys {
		lookupSet[key] = struct{}{}
	}

	// Prefer the actual dispatched canonical session (canonicalHint) over an
	// existing group's canonical so a concurrent pre-RPC merge into an unrelated
	// unverified canonical ID cannot hijack or promote that unverified ID.
	canonical := canonicalHint
	previousGroups := make(map[string]homeSessionAliasEntry, 2)
	for _, key := range lookupKeys {
		if existing, ok := c.entryLocked(key, now); ok {
			if canonical == "" {
				if _, inLookup := lookupSet[existing.canonical]; inLookup || existing.isVerifiedFor(key) {
					canonical = existing.canonical
				}
			}
			previousGroups[existing.canonical] = existing
		}
		if existing, ok := c.groupLocked(key, now); ok {
			if canonical == "" {
				if _, inLookup := lookupSet[existing.canonical]; inLookup || existing.isVerifiedFor(key) {
					canonical = existing.canonical
				}
			}
			previousGroups[existing.canonical] = existing
		}
	}
	if canonical == "" {
		canonical = primary
	}
	lookupSet[canonical] = struct{}{}
	lookupBounded := make(map[string]struct{}, len(lookupSet))
	for key := range lookupSet {
		if bounded := cliproxysession.BoundSessionIdentity(key); bounded != "" {
			lookupBounded[bounded] = struct{}{}
		}
	}
	inLookup := func(alias string) bool {
		if _, ok := lookupSet[alias]; ok {
			return true
		}
		if bounded := cliproxysession.BoundSessionIdentity(alias); bounded != "" {
			_, ok := lookupBounded[bounded]
			return ok
		}
		return false
	}
	if existing, ok := c.groupLocked(canonical, now); ok {
		previousGroups[existing.canonical] = existing
	}

	aliases := append([]string(nil), lookupKeys...)
	verifiedAliases := append([]string(nil), lookupKeys...)
	for _, previous := range previousGroups {
		prevCanonicalInRequest := inLookup(previous.canonical)
		if previous.canonical != canonical && !prevCanonicalInRequest {
			// Detach our verified keys from any unrelated group (e.g., a concurrent
			// pre-RPC alias merge) without promoting or destroying that group.
			// Preserve cross-account history only for keys that were already verified
			// inside previous (never inherit history from unverified aliases).
			takenVerified := false
			for key := range lookupSet {
				if previous.isVerifiedFor(key) {
					takenVerified = true
					break
				}
			}
			if takenVerified {
				if previous.crossAccount {
					crossAccount = true
				}
				if isRealHomeBoundAuthID(previous.authID) && previous.authID != authID {
					crossAccount = true
				}
			}
			c.removeGroupLocked(previous)
			remainingAliases := make([]string, 0, len(previous.aliases))
			for _, alias := range previous.aliases {
				if inLookup(alias) {
					continue
				}
				remainingAliases = append(remainingAliases, alias)
			}
			remainingAliases = compactHomeSessionAliases(mergeSessionAliases(remainingAliases, previous.canonical))
			var remainingVerified []string
			for _, verified := range previous.verifiedAliases {
				if inLookup(verified) {
					continue
				}
				remainingVerified = append(remainingVerified, verified)
			}
			if len(remainingVerified) == 0 && !previous.canonicalVerified && isRealHomeBoundAuthID(previous.authID) {
				previous.authID = ""
				previous.provider = ""
			}
			previous.aliases = remainingAliases
			previous.verifiedAliases = remainingVerified
			c.setGroupLocked(previous)
			continue
		}
		if previous.crossAccount {
			crossAccount = true
		}
		if isRealHomeBoundAuthID(previous.authID) && previous.authID != authID {
			crossAccount = true
		}
		aliases = mergeSessionAliases(aliases, previous.aliases...)
		if len(previous.verifiedAliases) > 0 {
			verifiedAliases = mergeSessionAliases(verifiedAliases, previous.verifiedAliases...)
		}
		c.removeGroupLocked(previous)
	}

	aliases = compactHomeSessionAliases(mergeSessionAliases(aliases, canonical))
	verifiedAliases = compactHomeSessionAliases(mergeSessionAliases(verifiedAliases, canonical))
	c.setGroupLocked(homeSessionAliasEntry{
		canonical:         canonical,
		canonicalVerified: true,
		expiresAt:         now.Add(ttl),
		aliases:           aliases,
		verifiedAliases:   verifiedAliases,
		authID:            authID,
		provider:          provider,
		crossAccount:      crossAccount,
	})
	c.enforceLimitLocked(homeSessionAliasSoftLimit)
}

// unbindAuth clears a stored credential binding on credential-attributed failure
// when the live alias group still points to expectedAuthID.
func (c *homeSessionAliasCache) unbindAuth(canonicalHint, primary, fallback string, extraAliases []string, expectedAuthID string, now time.Time) {
	if c == nil {
		return
	}
	expectedAuthID = strings.TrimSpace(expectedAuthID)
	if !isRealHomeBoundAuthID(expectedAuthID) {
		return
	}
	lookupKeys := mergeSessionAliases(nil, strings.TrimSpace(primary), strings.TrimSpace(canonicalHint), strings.TrimSpace(fallback))
	if len(extraAliases) > 0 {
		lookupKeys = mergeSessionAliases(lookupKeys, extraAliases...)
	}
	if len(lookupKeys) == 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 && len(c.groups) == 0 {
		return
	}
	seen := make(map[string]struct{}, 2)
	for _, key := range lookupKeys {
		var (
			entry homeSessionAliasEntry
			ok    bool
		)
		if entry, ok = c.entryLocked(key, now); !ok {
			entry, ok = c.groupLocked(key, now)
		}
		if !ok {
			continue
		}
		if _, visited := seen[entry.canonical]; visited {
			continue
		}
		seen[entry.canonical] = struct{}{}
		if entry.authID != expectedAuthID {
			continue
		}
		c.removeGroupLocked(entry)
		entry.authID = ""
		entry.provider = ""
		entry.verifiedAliases = nil
		entry.canonicalVerified = false
		c.setGroupLocked(entry)
	}
}

func (c *homeSessionAliasCache) ensureInitializedLocked() {
	if c.entries == nil {
		c.entries = make(map[string]homeSessionAliasEntry)
	}
	if c.groups == nil {
		c.groups = make(map[string]homeSessionAliasEntry)
	}
	if c.evictionOrder == nil {
		c.evictionOrder = list.New()
	}
	if c.evictionElements == nil {
		c.evictionElements = make(map[string]*list.Element)
	}
}

func (c *homeSessionAliasCache) entryLocked(alias string, now time.Time) (homeSessionAliasEntry, bool) {
	entry, ok := c.entries[alias]
	if !ok {
		return homeSessionAliasEntry{}, false
	}
	if now.Before(entry.expiresAt) {
		return entry, true
	}
	if group, exists := c.groups[entry.canonical]; exists && sameHomeSessionAliasGroup(group, entry) {
		c.removeGroupLocked(group)
	} else {
		delete(c.entries, alias)
	}
	return homeSessionAliasEntry{}, false
}

func (c *homeSessionAliasCache) groupLocked(canonical string, now time.Time) (homeSessionAliasEntry, bool) {
	entry, ok := c.groups[canonical]
	if !ok {
		return homeSessionAliasEntry{}, false
	}
	if now.Before(entry.expiresAt) {
		return entry, true
	}
	c.removeGroupLocked(entry)
	return homeSessionAliasEntry{}, false
}

func (c *homeSessionAliasCache) setGroupLocked(entry homeSessionAliasEntry) {
	if existing, ok := c.groups[entry.canonical]; ok {
		c.removeGroupLocked(existing)
	}
	entry.aliases = append([]string(nil), entry.aliases...)
	entry.verifiedAliases = append([]string(nil), entry.verifiedAliases...)
	c.groups[entry.canonical] = entry
	for _, alias := range entry.aliases {
		c.entries[alias] = entry
	}
	c.evictionElements[entry.canonical] = c.evictionOrder.PushBack(entry.canonical)
}

func (c *homeSessionAliasCache) removeGroupLocked(entry homeSessionAliasEntry) {
	current, ok := c.groups[entry.canonical]
	if !ok || !sameHomeSessionAliasGroup(current, entry) {
		return
	}
	for _, alias := range current.aliases {
		mapped, exists := c.entries[alias]
		if exists && sameHomeSessionAliasGroup(mapped, current) {
			delete(c.entries, alias)
		}
	}
	delete(c.groups, current.canonical)
	if element, exists := c.evictionElements[current.canonical]; exists {
		c.evictionOrder.Remove(element)
		delete(c.evictionElements, current.canonical)
	}
}

func sameHomeSessionAliasGroup(left, right homeSessionAliasEntry) bool {
	return left.canonical == right.canonical && left.canonicalVerified == right.canonicalVerified &&
		left.expiresAt.Equal(right.expiresAt) &&
		left.authID == right.authID && left.provider == right.provider &&
		left.crossAccount == right.crossAccount &&
		left.lcpRouteGrant == right.lcpRouteGrant &&
		left.lcpRouteVersion == right.lcpRouteVersion &&
		equalSessionAliases(left.aliases, right.aliases) &&
		equalSessionAliases(left.verifiedAliases, right.verifiedAliases)
}

func (c *homeSessionAliasCache) enforceLimitLocked(limit int) {
	if limit <= 0 {
		return
	}
	for len(c.entries) > limit {
		oldest := c.evictionOrder.Front()
		if oldest == nil {
			return
		}
		canonical, _ := oldest.Value.(string)
		entry, ok := c.groups[canonical]
		if !ok {
			c.evictionOrder.Remove(oldest)
			delete(c.evictionElements, canonical)
			continue
		}
		c.removeGroupLocked(entry)
	}
}

func (c *homeSessionAliasCache) cleanupLocked(now time.Time) {
	for _, entry := range c.groups {
		if !now.Before(entry.expiresAt) {
			c.removeGroupLocked(entry)
		}
	}
}

func (c *homeSessionAliasCache) clear() {
	c.mu.Lock()
	c.entries = nil
	c.groups = nil
	c.evictionOrder = nil
	c.evictionElements = nil
	c.ops = 0
	c.mu.Unlock()
}

func homeSessionAliasTTL(cfg *internalconfig.Config) time.Duration {
	if cfg == nil {
		return defaultHomeSessionAliasTTL
	}
	raw := strings.TrimSpace(cfg.Routing.SessionAffinityTTL)
	if raw == "" {
		return defaultHomeSessionAliasTTL
	}
	parsed, errParse := time.ParseDuration(raw)
	if errParse != nil || parsed <= 0 {
		return defaultHomeSessionAliasTTL
	}
	return parsed
}

func isHierarchyParent(primary, fallback string) bool {
	if fallback == "" || primary == "" || primary == fallback {
		return false
	}
	if strings.Contains(primary, ":agent:") {
		return true
	}
	idx1 := strings.Index(primary, ":")
	idx2 := strings.Index(fallback, ":")
	if idx1 > 0 && idx2 > 0 && primary[:idx1] == fallback[:idx2] {
		return primary[:idx1] != "msg"
	}
	if idx1 == -1 && idx2 == -1 {
		return true
	}
	return false
}

type homeDispatchSessionResult struct {
	lcpBoundSessionID string
	sessionID         string
	parentSessionID   string
	sessionAliases    []string
	matchedLCPAuthID  string
	previousLCPAuthID string
	crossAccount      bool
	keepaliveBound    bool
}

func isRealHomeBoundAuthID(authID string) bool {
	trimmed := strings.TrimSpace(authID)
	return trimmed != "" && trimmed != "home-pending"
}

func isContentHashSessionID(id string) bool {
	trimmed := strings.TrimSpace(id)
	return strings.HasPrefix(trimmed, "msg:") ||
		strings.HasPrefix(trimmed, "derived:") ||
		strings.HasPrefix(trimmed, "ctx:v1:") ||
		strings.HasPrefix(trimmed, "ctx:")
}

func (m *Manager) homeDispatchSessionIDs(opts cliproxyexecutor.Options) (string, string) {
	res := m.resolveHomeDispatchSession(opts)
	return res.sessionID, res.parentSessionID
}

func (m *Manager) resolveHomeDispatchSession(opts cliproxyexecutor.Options) homeDispatchSessionResult {
	if isCountTokensOperationMetadata(opts.Metadata) {
		return homeDispatchSessionResult{}
	}
	isKeepalive := cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest)
	primary, fallback, explicitAliases := extractExplicitSessionIDsWithAliases(opts.Headers, opts.OriginalRequest, opts.Metadata)
	hasAuthoritativeInput := primary != ""
	if primary == "" {
		if canonicalID, ok := opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string); ok && strings.TrimSpace(canonicalID) != "" {
			trimmedCanonical := strings.TrimSpace(canonicalID)
			if !isKeepalive || !isContentHashSessionID(trimmedCanonical) {
				primary = trimmedCanonical
			}
		} else if lcpID, ok := opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string); ok && strings.TrimSpace(lcpID) != "" {
			primary = strings.TrimSpace(lcpID)
		}
	}

	var affinity *SessionAffinitySelector
	if m != nil {
		m.selectorMu.Lock()
		selector := m.selector
		m.selectorMu.Unlock()
		affinity, _ = selector.(*SessionAffinitySelector)
	}

	var (
		matchedLCPAuthID  string
		previousLCPAuthID string
		lcpBoundSessionID string
		crossAccount      bool
	)
	if primary == "" && affinity != nil && affinity.matcher != nil {
		provider := homeAffinityProvider(opts)
		if provider == "" {
			provider = homeDefaultLCPProvider
		}
		if opts.Metadata != nil {
			opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider
		}
		model := sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityModelMetadataKey)
		if model == "" {
			model = sessionMetadataString(opts.Metadata, cliproxyexecutor.RequestedModelMetadataKey)
		}
		namespace := lcpAffinityNamespace(provider, model, opts.Metadata)
		if namespace != "" {
			turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
			if len(turns) > 0 {
				fingerprints, minPrefixLength, tailFingerprints, envDigest := affinity.matcher.PrepareExt(turns)
				if len(fingerprints) > 0 && minPrefixLength > 0 && minPrefixLength <= len(fingerprints) {
					if isKeepalive {
						// Keepalive pings are strictly read-only against LCP state: never refresh TTL,
						// mutate LRU order, or create a home-pending binding on miss. Resolve the matched
						// session via PeekLatestSessionBinding so a shorter newer trajectory on auth B
						// wins over a longer older trajectory on auth A, and reject ambiguous/non-real bindings.
						match, okMatch := affinity.matcher.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
						if !okMatch {
							return homeDispatchSessionResult{}
						}
						keepaliveSessionID := strings.TrimSpace(match.BoundSessionID)
						if keepaliveSessionID == "" {
							if match.IsFork && strings.TrimSpace(match.ParentSessionID) != "" {
								keepaliveSessionID = strings.TrimSpace(match.ParentSessionID)
							} else {
								keepaliveSessionID = strings.TrimSpace(match.SessionID)
							}
						}
						if keepaliveSessionID == "" {
							return homeDispatchSessionResult{}
						}
						latestBinding, okLatest := affinity.matcher.PeekLatestSessionBinding(keepaliveSessionID)
						if latestBinding.Ambiguous || !okLatest || latestBinding.Namespace != namespace || !isRealHomeBoundAuthID(latestBinding.AuthID) {
							return homeDispatchSessionResult{}
						}
						boundAuthID := strings.TrimSpace(latestBinding.AuthID)
						resolvedCrossAccount := match.CrossAccount || latestBinding.CrossAccount
						canonical := keepaliveSessionID
						if m != nil {
							now := time.Now()
							matchedAliasKey := keepaliveSessionID
							aliasEntry, okAlias := m.homeSessionAliases.peekEntry(now, keepaliveSessionID)
							if !okAlias {
								if boundedKeepalive := cliproxysession.BoundSessionIdentity(keepaliveSessionID); boundedKeepalive != "" && boundedKeepalive != keepaliveSessionID {
									if boundedEntry, okBounded := m.homeSessionAliases.peekEntry(now, boundedKeepalive); okBounded {
										aliasEntry = boundedEntry
										okAlias = true
										matchedAliasKey = boundedKeepalive
									}
								}
							}
							if okAlias && aliasEntry.isVerifiedFor(matchedAliasKey) {
								if (aliasEntry.provider != "" && aliasEntry.provider != "antigravity") || strings.TrimSpace(aliasEntry.authID) != boundAuthID {
									return homeDispatchSessionResult{}
								}
								if aliasEntry.canonical != "" {
									canonical = aliasEntry.canonical
								}
								resolvedCrossAccount = resolvedCrossAccount || aliasEntry.crossAccount
							}
						}
						canonical = cliproxysession.BoundSessionIdentity(canonical)
						if canonical == "" {
							return homeDispatchSessionResult{}
						}
						if opts.Metadata != nil {
							opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = keepaliveSessionID
							opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = canonical
							delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
							delete(opts.Metadata, cliproxyexecutor.LCPAccessGenerationMetadataKey)
							delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
							delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
							delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
							if resolvedCrossAccount {
								opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
							}
						}
						return homeDispatchSessionResult{
							sessionID:         canonical,
							lcpBoundSessionID: keepaliveSessionID,
							matchedLCPAuthID:  boundAuthID,
							crossAccount:      resolvedCrossAccount,
							keepaliveBound:    true,
						}
					}

					if match, okMatch := affinity.matcher.MatchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okMatch {
						primary = match.SessionID
						matchedLCPAuthID = match.AuthID
						previousLCPAuthID = match.PreviousAuthID
						lcpBoundSessionID = match.BoundSessionID
						crossAccount = match.CrossAccount
						if match.ParentSessionID != "" {
							fallback = match.ParentSessionID
							if opts.Metadata != nil {
								opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = match.ParentSessionID
							}
						}
						if opts.Metadata != nil {
							opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = match.SessionID
							opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = match.SessionID
							if match.CrossAccount {
								opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
							}
							if match.AccessNumber > 0 {
								opts.Metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey] = match.AccessNumber
							} else {
								delete(opts.Metadata, cliproxyexecutor.LCPAccessGenerationMetadataKey)
							}
							if match.IsFork {
								opts.Metadata[cliproxyexecutor.IsForkMetadataKey] = true
								delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
								opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "fork"
							} else if match.IsCompaction {
								opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
								delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
								opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
							} else {
								delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
								delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
								delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
							}
						}
					} else {
						bindRes := affinity.matcher.BindFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, "home-pending")
						if bindRes.SessionID != "" {
							primary = bindRes.SessionID
							crossAccount = bindRes.CrossAccount
							if bindRes.ParentSessionID != "" {
								fallback = bindRes.ParentSessionID
								if opts.Metadata != nil {
									opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = bindRes.ParentSessionID
								}
							}
							if opts.Metadata != nil {
								opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = bindRes.SessionID
								opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = bindRes.SessionID
								if bindRes.CrossAccount {
									opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
								}
								if bindRes.AccessNumber > 0 {
									opts.Metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey] = bindRes.AccessNumber
								} else {
									delete(opts.Metadata, cliproxyexecutor.LCPAccessGenerationMetadataKey)
								}
								if bindRes.IsFork {
									opts.Metadata[cliproxyexecutor.IsForkMetadataKey] = true
									delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
									opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "fork"
								} else if bindRes.IsCompaction {
									opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
									delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
									opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
								} else {
									delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
									delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
									delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
								}
							}
						}
					}
				}
			}
		}
	}

	if primary == "" && !isKeepalive {
		primary, fallback = extractImplicitSessionIDs(opts.OriginalRequest, opts.Metadata)
		if caller := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey); caller != "" {
			scope := func(id string) string {
				if id == "" {
					return ""
				}
				return strings.SplitN(id, ":", 2)[0] + ":" + home.HashKeyPart(caller+"\x00"+homeAffinityProvider(opts)+"\x00"+id)
			}
			primary, fallback = scope(primary), scope(fallback)
		}
		hasAuthoritativeInput = primary != ""
	}
	if primary == "" || m == nil {
		var sessionAliases []string
		if primary != "" && len(explicitAliases) > 0 {
			sessionAliases = collectHomeDispatchSessionAliases(primary, "", primary, explicitAliases)
		}
		return homeDispatchSessionResult{
			sessionID:         primary,
			sessionAliases:    sessionAliases,
			matchedLCPAuthID:  matchedLCPAuthID,
			previousLCPAuthID: previousLCPAuthID,
			lcpBoundSessionID: lcpBoundSessionID,
			crossAccount:      crossAccount,
		}
	}

	if isKeepalive {
		now := time.Now()
		candidates := make([]string, 0, 2+len(explicitAliases))
		candidates = append(candidates, primary)
		if fallback != "" && fallback != primary && !isHierarchyParent(primary, fallback) {
			candidates = append(candidates, fallback)
		}
		candidates = append(candidates, explicitAliases...)
		candidates = mergeSessionAliases(nil, candidates...)

		type verifiedKeepaliveBinding struct {
			canonical    string
			authID       string
			crossAccount bool
		}
		var (
			resolved    verifiedKeepaliveBinding
			hasResolved bool
		)
		mergeVerified := func(target *verifiedKeepaliveBinding, hasTarget *bool, next verifiedKeepaliveBinding) bool {
			next.canonical = cliproxysession.BoundSessionIdentity(strings.TrimSpace(next.canonical))
			next.authID = strings.TrimSpace(next.authID)
			if next.canonical == "" || !isRealHomeBoundAuthID(next.authID) {
				return true
			}
			if !*hasTarget {
				*target = next
				*hasTarget = true
				return true
			}
			if target.canonical != next.canonical || target.authID != next.authID {
				return false
			}
			target.crossAccount = target.crossAccount || next.crossAccount
			return true
		}

		for _, rawCand := range candidates {
			cand := strings.TrimSpace(rawCand)
			if cand == "" || isContentHashSessionID(cand) {
				continue
			}
			matchedAliasKey := cand
			aliasEntry, hasAlias := m.homeSessionAliases.peekEntry(now, cand)
			if !hasAlias {
				if boundedCand := cliproxysession.BoundSessionIdentity(cand); boundedCand != "" && boundedCand != cand {
					if boundedEntry, okBounded := m.homeSessionAliases.peekEntry(now, boundedCand); okBounded {
						aliasEntry = boundedEntry
						hasAlias = true
						matchedAliasKey = boundedCand
					}
				}
			}
			aliasVerified := hasAlias && aliasEntry.isVerifiedFor(matchedAliasKey)

			var (
				candBinding verifiedKeepaliveBinding
				hasCand     bool
			)
			// Source 1: Single authoritative verified binding store for Home explicit sessions.
			if aliasVerified && (aliasEntry.provider == "" || aliasEntry.provider == "antigravity") {
				if !mergeVerified(&candBinding, &hasCand, verifiedKeepaliveBinding{
					canonical:    aliasEntry.canonical,
					authID:       aliasEntry.authID,
					crossAccount: aliasEntry.crossAccount,
				}) {
					return homeDispatchSessionResult{}
				}
			}

			// Source 2: Uniquely latest live non-pending LCP binding for this candidate (or its verified alias canonical).
			if affinity != nil && affinity.matcher != nil {
				lcpTargets := []string{cand}
				if aliasVerified && aliasEntry.canonical != "" && aliasEntry.canonical != cand {
					lcpTargets = append([]string{aliasEntry.canonical}, lcpTargets...)
				}
				for _, target := range lcpTargets {
					binding, okPeek := affinity.matcher.PeekLatestSessionBinding(target)
					if binding.Ambiguous {
						return homeDispatchSessionResult{}
					}
					if okPeek && isRealHomeBoundAuthID(binding.AuthID) {
						if !mergeVerified(&candBinding, &hasCand, verifiedKeepaliveBinding{
							canonical:    target,
							authID:       binding.AuthID,
							crossAccount: binding.CrossAccount,
						}) {
							return homeDispatchSessionResult{}
						}
					}
				}
			}

			if hasCand {
				if !mergeVerified(&resolved, &hasResolved, candBinding) {
					return homeDispatchSessionResult{}
				}
			}
		}

		// Reject unbound, auth-less, pending, ambiguous, or conflicting keepalive bindings before RPC.
		if !hasResolved || !isRealHomeBoundAuthID(resolved.authID) || resolved.canonical == "" {
			return homeDispatchSessionResult{}
		}
		crossAccount = crossAccount || resolved.crossAccount
		if opts.Metadata != nil {
			opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = resolved.canonical
			if crossAccount {
				opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
			}
		}
		return homeDispatchSessionResult{
			sessionID:        resolved.canonical,
			matchedLCPAuthID: resolved.authID,
			crossAccount:     crossAccount,
			keepaliveBound:   true,
		}
	}

	var parentSessionID string
	var aliasFallback string
	if fallback != "" && fallback != primary {
		if isHierarchyParent(primary, fallback) {
			parentSessionID = fallback
		} else {
			aliasFallback = fallback
		}
	}
	if !hasAuthoritativeInput && parentSessionID == "" && opts.Metadata != nil {
		if metaParent, ok := opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey].(string); ok && strings.TrimSpace(metaParent) != "" {
			parentSessionID = strings.TrimSpace(metaParent)
		}
	}

	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	ttl := homeSessionAliasTTL(cfg)
	now := time.Now()
	canonical := m.homeSessionAliases.canonicalWithAliases(primary, aliasFallback, explicitAliases, ttl, now)
	if parentSessionID != "" {
		if parentSessionID == canonical || parentSessionID == primary || (aliasFallback != "" && parentSessionID == aliasFallback) {
			parentSessionID = ""
		} else {
			parentSessionID = m.homeSessionAliases.canonical(parentSessionID, "", ttl, now)
			if parentSessionID == canonical {
				parentSessionID = ""
			}
		}
	}
	canonical = cliproxysession.BoundSessionIdentity(canonical)
	if parentSessionID != "" {
		parentSessionID = cliproxysession.BoundSessionIdentity(parentSessionID)
	}
	if canonical == parentSessionID {
		parentSessionID = ""
	}
	var sessionAliases []string
	if len(explicitAliases) > 0 {
		sessionAliases = collectHomeDispatchSessionAliases(canonical, parentSessionID, primary, explicitAliases)
	}
	return homeDispatchSessionResult{
		sessionID:         canonical,
		parentSessionID:   parentSessionID,
		sessionAliases:    sessionAliases,
		matchedLCPAuthID:  matchedLCPAuthID,
		previousLCPAuthID: previousLCPAuthID,
		lcpBoundSessionID: lcpBoundSessionID,
		crossAccount:      crossAccount,
	}
}

const homeDefaultLCPProvider = "home"

func homeLCPRouteKey(metadata map[string]any, sessionID string) string {
	caller := sessionMetadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if caller == "" || sessionID == "" {
		return ""
	}
	return "ctx:v1:home-lcp-route:" + home.HashKeyPart(caller+"\x00"+sessionID)
}

func homeLCPRouteGrant(auth *Auth) string {
	if !isAntigravityAuth(auth) {
		return ""
	}
	if registration := strings.TrimSpace(auth.Attributes[AntigravityModelEnumHomeScopeAttribute]); registration != "" {
		return "home:" + registration
	}
	return AntigravityAuthGrantFingerprint(auth)
}

// matchLCPRoute keeps a verified route alive for as long as the same
// caller's prefix binding is active, including turns rejected by Home.
// Reads must not mint a new grant or invalidate an in-flight release version.
func (c *homeSessionAliasCache) matchLCPRoute(key, authID string, ttl time.Duration, now time.Time) (homeSessionAliasEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	route, ok := c.groupLocked(key, now)
	if ok && isRealHomeBoundAuthID(authID) && route.authID == authID && route.lcpRouteVersion != 0 {
		route.expiresAt = now.Add(ttl)
		c.groups[key] = route
		if element := c.evictionElements[key]; element != nil {
			c.evictionOrder.MoveToBack(element)
		}
	}
	return route, ok
}

// A default LCP namespace starts without a route. Once Home returns a
// credential, only that verified provider/credential may use the session.
func (c *homeSessionAliasCache) claimLCPRoute(key, provider, authID, grant string, ttl time.Duration, now time.Time) (uint64, bool) {
	if key == "" || provider == "" || !isRealHomeBoundAuthID(authID) {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	if current, ok := c.groupLocked(key, now); ok && (current.provider != provider || current.authID != authID || current.lcpRouteGrant != grant) {
		return 0, false
	}
	c.routeSeq++
	version := c.routeSeq
	c.setGroupLocked(homeSessionAliasEntry{canonical: key, canonicalVerified: true, authID: authID, provider: provider, lcpRouteGrant: grant, lcpRouteVersion: version, expiresAt: now.Add(ttl)})
	c.enforceLimitLocked(homeSessionAliasSoftLimit)
	return version, true
}

// releaseLCPRoute deletes a cached default-LCP route entry atomically only when
// it still matches expectedAuthID, expectedGrant, and non-zero expectedVersion.
// It reports whether an entry was removed and whether a newer/different live
// route now owns key.
func (c *homeSessionAliasCache) releaseLCPRoute(key, expectedAuthID, expectedGrant string, expectedVersion uint64, now time.Time) (removed bool, conflicted bool) {
	if c == nil {
		return false, false
	}
	key = strings.TrimSpace(key)
	expectedAuthID = strings.TrimSpace(expectedAuthID)
	if key == "" || !isRealHomeBoundAuthID(expectedAuthID) {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.groups) == 0 {
		return false, false
	}
	current, ok := c.groupLocked(key, now)
	if !ok {
		return false, false
	}
	if expectedVersion == 0 || current.authID != expectedAuthID || current.lcpRouteGrant != expectedGrant || current.lcpRouteVersion != expectedVersion {
		return false, true
	}
	c.removeGroupLocked(current)
	return true, false
}

func collectHomeDispatchSessionAliases(canonical, parentSessionID, primary string, explicitAliases []string) []string {
	if len(explicitAliases) == 0 {
		return nil
	}
	const maxAliases = 8
	seen := make(map[string]struct{}, len(explicitAliases)+1)
	aliases := make([]string, 0, min(len(explicitAliases)+1, maxAliases))
	add := func(raw string) {
		if len(aliases) >= maxAliases {
			return
		}
		alias := cliproxysession.BoundSessionIdentity(strings.TrimSpace(raw))
		if alias == "" || alias == canonical || alias == parentSessionID || isContentHashSessionID(alias) {
			return
		}
		if _, exists := seen[alias]; exists {
			return
		}
		seen[alias] = struct{}{}
		aliases = append(aliases, alias)
	}
	for _, alias := range explicitAliases {
		add(alias)
	}
	if primary != "" && primary != canonical {
		add(primary)
	}
	if len(aliases) == 0 {
		return nil
	}
	return aliases
}

// recordHomeSessionBinding updates local Home explicit-session bindings after
// a normal Home execution so subsequent keepalives can pin to the bound auth.
func (m *Manager) recordHomeSessionBinding(result Result) {
	if m == nil || !isRealHomeBoundAuthID(result.AuthID) {
		return
	}
	if isAntigravityKeepaliveResult(result) || isCountTokensResult(result) {
		return
	}
	primary, fallback, explicitAliases := extractExplicitSessionIDsWithAliases(result.Options.Headers, result.Options.OriginalRequest, result.Options.Metadata)
	canonicalHint := sessionMetadataString(result.Options.Metadata, homeDispatchedCanonicalSessionIDMetadataKey)
	if canonicalHint == "" {
		canonicalHint = sessionMetadataString(result.Options.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
	}
	if isContentHashSessionID(canonicalHint) {
		canonicalHint = ""
	}
	var affinity *SessionAffinitySelector
	m.selectorMu.Lock()
	selector := m.selector
	m.selectorMu.Unlock()
	affinity, _ = selector.(*SessionAffinitySelector)

	if primary == "" {
		// Implicit LCP sessions are tracked directly in MerklePrefixMatcher by OnResult.
		// Never record content hashes (msg:/derived:/ctx:) as verified Home session bindings,
		// even when CallerScope is non-empty.
		if canonicalHint == "" || strings.HasPrefix(canonicalHint, "lcp:") || sessionMetadataString(result.Options.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey) != "" {
			if !result.Success {
				m.releaseHomeLCPRouteOnFailure(result, affinity)
			}
			return
		}
	}
	aliasFallback := ""
	if fallback != "" && fallback != primary && !isHierarchyParent(primary, fallback) {
		aliasFallback = fallback
	}

	now := time.Now()
	if result.Success {
		cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
		ttl := homeSessionAliasTTL(cfg)
		m.homeSessionAliases.bindAuth(canonicalHint, primary, aliasFallback, explicitAliases, result.AuthID, result.Provider, isCrossAccountFailoverMetadata(result.Options.Metadata), ttl, now)
		return
	}

	if result.Error != nil && shouldSkipCredentialCooldown(result.Error) {
		return
	}
	if affinity != nil && (affinity.rebindNeverForModel(sessionAffinityResultModel(result)) || (affinity.rebindOnQuotaOnly && !shouldRebindSessionAffinityOnError(result.Error))) {
		return
	}
	m.homeSessionAliases.unbindAuth(canonicalHint, primary, aliasFallback, explicitAliases, result.AuthID, now)
}

func (m *Manager) releaseHomeLCPRouteOnFailure(result Result, affinity *SessionAffinitySelector) {
	if m == nil || result.Success || !isRealHomeBoundAuthID(result.AuthID) {
		return
	}
	if result.Error != nil && shouldSkipCredentialCooldown(result.Error) {
		return
	}
	if isHomeLCPPreserveCrossAccountPinMetadata(result.Options.Metadata) {
		return
	}
	if affinity != nil && (affinity.rebindNeverForModel(sessionAffinityResultModel(result)) || (affinity.rebindOnQuotaOnly && !shouldRebindSessionAffinityOnError(result.Error))) {
		return
	}
	lcpID := sessionMetadataString(result.Options.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
	if lcpID == "" {
		return
	}
	if sessionMetadataString(result.Options.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey) != homeDefaultLCPProvider {
		return
	}
	routeKey := homeLCPRouteKey(result.Options.Metadata, lcpID)
	if routeKey == "" {
		return
	}
	expectedAuthID := strings.TrimSpace(result.AuthID)
	expectedGrant := sessionMetadataString(result.Options.Metadata, homeLCPRouteGrantMetadataKey)
	expectedVersion, _ := result.Options.Metadata[homeLCPRouteVersionMetadataKey].(uint64)
	if expectedVersion == 0 {
		return
	}
	if affinity != nil && affinity.matcher != nil {
		nsModel := canonicalModelKey(result.Model)
		if raw, ok := result.Options.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey].(string); ok && raw != "" {
			nsModel = canonicalModelKey(raw)
		}
		if namespace := affinity.lcpNamespaceForProvider(homeDefaultLCPProvider, nsModel, result.Options.Metadata); namespace != "" {
			if latest, okLatest := affinity.matcher.PeekLatestSessionBindingInNamespace(namespace, lcpID); okLatest && latest.AuthID == expectedAuthID {
				return
			}
		}
	}
	m.homeSessionAliases.releaseLCPRoute(routeKey, expectedAuthID, expectedGrant, expectedVersion, time.Now())
}

func (m *Manager) homeDispatchSessionID(opts cliproxyexecutor.Options) string {
	sessionID, _ := m.homeDispatchSessionIDs(opts)
	return sessionID
}

// A source format is not a provider route: Claude or OpenAI input may be routed
// to several providers by Home. Unknown routes use a caller-isolated Home
// namespace and must verify the returned provider and credential.
func homeAffinityProvider(opts cliproxyexecutor.Options) string {
	provider := canonicalLCPProvider(sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey))
	if provider != "" && provider != "home" && provider != "mixed" {
		return provider
	}
	if providerFromSourceFormat(opts.SourceFormat) == "antigravity" {
		return "antigravity"
	}
	return ""
}

func withHomeAffinityProvider(opts cliproxyexecutor.Options, providers []string) cliproxyexecutor.Options {
	if len(providers) == 1 {
		provider := canonicalLCPProvider(providers[0])
		if provider != "" && provider != "home" && provider != "mixed" {
			opts.Metadata = cloneRequestMetadata(opts.Metadata)
			opts.EnsureMetadata()[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider
		}
	}
	return opts
}

func providerFromSourceFormat(format sdktranslator.Format) string {
	switch {
	case strings.EqualFold(string(format), string(sdktranslator.FormatAntigravity)):
		return "antigravity"
	case strings.EqualFold(string(format), string(sdktranslator.FormatGemini)):
		return "google"
	case strings.EqualFold(string(format), string(sdktranslator.FormatClaude)):
		return "claude"
	case strings.EqualFold(string(format), string(sdktranslator.FormatInteractions)):
		return "devin"
	default:
		return "openai"
	}
}

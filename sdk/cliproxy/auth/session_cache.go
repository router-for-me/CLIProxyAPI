package auth

import (
	"container/list"
	"maps"
	"strings"
	"sync"
	"time"

	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

const (
	maxStableSessionAliases  = 64
	defaultMaxSessionEntries = 65536
)

// sessionBinding records selection order independently of TTL refreshes and eviction order.
type sessionBinding struct {
	callerScope          string
	sessionID            string
	aliasSessionIDs      []string
	affinityOnlyAliases  map[string]struct{}
	aliasKeySessionIDs   map[string]string
	primaryKeySessionIDs map[string]string
	provider             string
	sequence             uint64
}

// sessionEntry stores an auth binding, its identifier aliases, and expiration.
type sessionEntry struct {
	authID       string
	expiresAt    time.Time
	aliases      []string
	binding      sessionBinding
	crossAccount bool
}

// SessionCache provides TTL-based session to auth mapping with automatic cleanup.
type SessionCache struct {
	mu                       sync.RWMutex
	entries                  map[string]sessionEntry
	groups                   map[string]sessionEntry
	evictionOrder            *list.List
	evictionElements         map[string]*list.Element
	maxEntries               int
	ttl                      time.Duration
	nowFunc                  func() time.Time
	stopCh                   chan struct{}
	stopOnce                 sync.Once
	sessionGroups            map[string]map[string]struct{}
	affinityAliasGroups      map[string]map[string]struct{}
	bindingSequence          uint64
	invalidationEpoch        uint64
	releasedSessions         *sessionReleaseTracker
	releasedAuths            *sessionReleaseTracker
	releasedUnprotectedAuths *authModelReleaseTracker
	releasedHistory          *sessionHistoryTracker
	failedOwners             *sessionHistoryTracker
	protectModel             func(string) bool
}

type sessionReleaseEntry struct {
	key   string
	epoch uint64
}

type sessionReleaseTracker struct {
	maxEntries      int
	order           *list.List
	entries         map[string]*list.Element
	evictedMaxEpoch uint64
}

func newSessionReleaseTracker(maxEntries int) *sessionReleaseTracker {
	if maxEntries <= 0 {
		maxEntries = defaultMaxSessionEntries
	}
	return &sessionReleaseTracker{
		maxEntries: maxEntries,
		order:      list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func (t *sessionReleaseTracker) record(key string, epoch uint64) {
	if t == nil || key == "" || epoch == 0 {
		return
	}
	if elem, ok := t.entries[key]; ok {
		elem.Value = sessionReleaseEntry{key: key, epoch: epoch}
		t.order.MoveToBack(elem)
		return
	}
	elem := t.order.PushBack(sessionReleaseEntry{key: key, epoch: epoch})
	t.entries[key] = elem
	for t.order.Len() > t.maxEntries {
		oldest := t.order.Front()
		if oldest == nil {
			break
		}
		t.order.Remove(oldest)
		if entry, ok := oldest.Value.(sessionReleaseEntry); ok {
			delete(t.entries, entry.key)
			if entry.epoch > t.evictedMaxEpoch {
				t.evictedMaxEpoch = entry.epoch
			}
		}
	}
}

func (t *sessionReleaseTracker) epoch(key string) uint64 {
	if t == nil || key == "" {
		return 0
	}
	if elem, ok := t.entries[key]; ok {
		if entry, okEntry := elem.Value.(sessionReleaseEntry); okEntry {
			if entry.epoch > t.evictedMaxEpoch {
				return entry.epoch
			}
		}
	}
	return t.evictedMaxEpoch
}

type authModelReleaseRecord struct {
	epoch          uint64
	excludedModels map[string]struct{}
	shouldKeep     func(string) bool
}

type authModelReleaseEntry struct {
	authID  string
	records []authModelReleaseRecord
}

type authModelReleaseTracker struct {
	maxEntries      int
	order           *list.List
	entries         map[string]*list.Element
	evictedMaxEpoch uint64
}

func newAuthModelReleaseTracker(maxEntries int) *authModelReleaseTracker {
	if maxEntries <= 0 {
		maxEntries = defaultMaxSessionEntries
	}
	return &authModelReleaseTracker{
		maxEntries: maxEntries,
		order:      list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func isStringSetSuperset(superset, subset map[string]struct{}) bool {
	if len(subset) == 0 {
		return true
	}
	if len(superset) < len(subset) {
		return false
	}
	for k := range subset {
		if _, ok := superset[k]; !ok {
			return false
		}
	}
	return true
}

func (t *authModelReleaseTracker) record(authID string, epoch uint64, excludedModels map[string]struct{}, shouldKeep func(string) bool) {
	if t == nil || authID == "" || epoch == 0 {
		return
	}
	var excludedCopy map[string]struct{}
	if len(excludedModels) > 0 {
		excludedCopy = make(map[string]struct{}, len(excludedModels))
		for k := range excludedModels {
			if norm := canonicalModelLookupKey(k); norm != "" {
				excludedCopy[norm] = struct{}{}
			}
		}
	}
	rec := authModelReleaseRecord{
		epoch:          epoch,
		excludedModels: excludedCopy,
		shouldKeep:     shouldKeep,
	}
	if elem, ok := t.entries[authID]; ok {
		entry := elem.Value.(authModelReleaseEntry)
		if rec.shouldKeep == nil {
			kept := entry.records[:0]
			for _, older := range entry.records {
				if older.shouldKeep == nil && isStringSetSuperset(older.excludedModels, rec.excludedModels) {
					continue
				}
				kept = append(kept, older)
			}
			entry.records = kept
		}
		entry.records = append(entry.records, rec)
		const maxRecordsPerAuth = 16
		if len(entry.records) > maxRecordsPerAuth {
			dropped := entry.records[0]
			if dropped.epoch > t.evictedMaxEpoch {
				t.evictedMaxEpoch = dropped.epoch
			}
			entry.records = append([]authModelReleaseRecord(nil), entry.records[1:]...)
		}
		elem.Value = entry
		t.order.MoveToBack(elem)
		return
	}
	elem := t.order.PushBack(authModelReleaseEntry{
		authID:  authID,
		records: []authModelReleaseRecord{rec},
	})
	t.entries[authID] = elem
	for t.order.Len() > t.maxEntries {
		oldest := t.order.Front()
		if oldest == nil {
			break
		}
		t.order.Remove(oldest)
		if entry, ok := oldest.Value.(authModelReleaseEntry); ok {
			delete(t.entries, entry.authID)
			for _, older := range entry.records {
				if older.epoch > t.evictedMaxEpoch {
					t.evictedMaxEpoch = older.epoch
				}
			}
		}
	}
}

func (t *authModelReleaseTracker) clear(authID string) {
	if t == nil || authID == "" {
		return
	}
	if elem, ok := t.entries[authID]; ok {
		t.order.Remove(elem)
		delete(t.entries, authID)
	}
}

func (t *authModelReleaseTracker) isReleasedAfter(authID string, minEpoch uint64, model string) bool {
	if t == nil || authID == "" {
		return false
	}
	if t.evictedMaxEpoch > minEpoch {
		return true
	}
	elem, ok := t.entries[authID]
	if !ok {
		return false
	}
	entry, okEntry := elem.Value.(authModelReleaseEntry)
	if !okEntry {
		return false
	}
	modelKey := canonicalModelLookupKey(model)
	for _, rec := range entry.records {
		if rec.epoch <= minEpoch {
			continue
		}
		if rec.shouldKeep != nil {
			if model == "" || !rec.shouldKeep(model) {
				return true
			}
			continue
		}
		if modelKey == "" {
			return true
		}
		if _, excluded := rec.excludedModels[modelKey]; !excluded {
			return true
		}
	}
	return false
}

type sessionHistoryEntry struct {
	key          string
	authID       string
	provider     string
	callerScope  string
	sessionIDs   []string
	crossAccount bool
	expiresAt    time.Time
}

type sessionHistoryTracker struct {
	maxEntries int
	order      *list.List
	entries    map[string]*list.Element
	bySession  map[string]map[string]struct{}
}

func newSessionHistoryTracker(maxEntries int) *sessionHistoryTracker {
	if maxEntries <= 0 {
		maxEntries = defaultMaxSessionEntries
	}
	return &sessionHistoryTracker{
		maxEntries: maxEntries,
		order:      list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func dedupeSessionIDs(sessionIDs []string) []string {
	if len(sessionIDs) == 0 {
		return nil
	}
	var out []string
	var seen map[string]struct{}
	for _, raw := range sessionIDs {
		sid := strings.TrimSpace(raw)
		if sid == "" {
			continue
		}
		if len(out) == 0 {
			out = []string{sid}
			continue
		}
		if len(out) == 1 && out[0] == sid {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(sessionIDs))
			seen[out[0]] = struct{}{}
		}
		if _, dup := seen[sid]; dup {
			continue
		}
		seen[sid] = struct{}{}
		out = append(out, sid)
	}
	return out
}

func (t *sessionHistoryTracker) indexSessionIDs(key string, sessionIDs []string) {
	if t == nil || key == "" || len(sessionIDs) == 0 {
		return
	}
	if t.bySession == nil {
		t.bySession = make(map[string]map[string]struct{})
	}
	for _, sid := range sessionIDs {
		if sid == "" {
			continue
		}
		keys := t.bySession[sid]
		if keys == nil {
			keys = make(map[string]struct{})
			t.bySession[sid] = keys
		}
		keys[key] = struct{}{}
	}
}

func (t *sessionHistoryTracker) unindexSessionIDs(key string, sessionIDs []string) {
	if t == nil || key == "" || len(sessionIDs) == 0 || len(t.bySession) == 0 {
		return
	}
	for _, sid := range sessionIDs {
		keys := t.bySession[sid]
		if keys == nil {
			continue
		}
		delete(keys, key)
		if len(keys) == 0 {
			delete(t.bySession, sid)
		}
	}
}

func (t *sessionHistoryTracker) record(key, authID string, crossAccount bool) {
	t.recordWithExpiry(key, authID, crossAccount, time.Time{})
}

func (t *sessionHistoryTracker) recordWithExpiry(key, authID string, crossAccount bool, expiresAt time.Time) {
	t.recordFailedOwner(key, authID, "", "", crossAccount, expiresAt, nil)
}

func (t *sessionHistoryTracker) recordFailedOwner(key, authID, provider, callerScope string, crossAccount bool, expiresAt time.Time, sessionIDs []string) {
	if t == nil || key == "" || authID == "" {
		return
	}
	indexed := dedupeSessionIDs(sessionIDs)
	if elem, ok := t.entries[key]; ok {
		if prev, okPrev := elem.Value.(sessionHistoryEntry); okPrev {
			if prev.crossAccount || (prev.authID != "" && prev.authID != authID) {
				crossAccount = true
			}
			t.unindexSessionIDs(key, prev.sessionIDs)
		}
		elem.Value = sessionHistoryEntry{
			key:          key,
			authID:       authID,
			provider:     provider,
			callerScope:  callerScope,
			sessionIDs:   indexed,
			crossAccount: crossAccount,
			expiresAt:    expiresAt,
		}
		t.indexSessionIDs(key, indexed)
		t.order.MoveToBack(elem)
		return
	}
	elem := t.order.PushBack(sessionHistoryEntry{
		key:          key,
		authID:       authID,
		provider:     provider,
		callerScope:  callerScope,
		sessionIDs:   indexed,
		crossAccount: crossAccount,
		expiresAt:    expiresAt,
	})
	t.entries[key] = elem
	t.indexSessionIDs(key, indexed)
	for t.order.Len() > t.maxEntries {
		oldest := t.order.Front()
		if oldest == nil {
			break
		}
		t.order.Remove(oldest)
		if entry, ok := oldest.Value.(sessionHistoryEntry); ok {
			t.unindexSessionIDs(entry.key, entry.sessionIDs)
			delete(t.entries, entry.key)
		}
	}
}

func (t *sessionHistoryTracker) get(key string) (string, bool, bool) {
	return t.getAt(key, time.Time{})
}

func (t *sessionHistoryTracker) getAt(key string, now time.Time) (string, bool, bool) {
	if t == nil || key == "" {
		return "", false, false
	}
	if elem, ok := t.entries[key]; ok {
		if entry, okEntry := elem.Value.(sessionHistoryEntry); okEntry {
			if !now.IsZero() && !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
				return "", false, false
			}
			return entry.authID, entry.crossAccount, true
		}
	}
	return "", false, false
}

func (t *sessionHistoryTracker) pruneExpired(now time.Time) {
	if t == nil || now.IsZero() {
		return
	}
	for elem := t.order.Front(); elem != nil; {
		next := elem.Next()
		if entry, ok := elem.Value.(sessionHistoryEntry); ok && !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
			t.order.Remove(elem)
			t.unindexSessionIDs(entry.key, entry.sessionIDs)
			delete(t.entries, entry.key)
		}
		elem = next
	}
}

func (t *sessionHistoryTracker) delete(key string) {
	if t == nil || key == "" {
		return
	}
	if elem, ok := t.entries[key]; ok {
		if entry, okEntry := elem.Value.(sessionHistoryEntry); okEntry {
			t.unindexSessionIDs(entry.key, entry.sessionIDs)
		}
		t.order.Remove(elem)
		delete(t.entries, key)
	}
}

func (t *sessionHistoryTracker) deleteBySessionID(sid string) {
	if t == nil || sid == "" || len(t.bySession) == 0 {
		return
	}
	keys := t.bySession[sid]
	if len(keys) == 0 {
		return
	}
	toDelete := make([]string, 0, len(keys))
	for key := range keys {
		toDelete = append(toDelete, key)
	}
	for _, key := range toDelete {
		t.delete(key)
	}
}

func (t *sessionHistoryTracker) deleteByScopedSessionID(provider, callerScope, sid string) {
	if t == nil || sid == "" || len(t.bySession) == 0 {
		return
	}
	keys := t.bySession[sid]
	if len(keys) == 0 {
		return
	}
	var toDelete []string
	for key := range keys {
		if elem, ok := t.entries[key]; ok {
			if entry, okEntry := elem.Value.(sessionHistoryEntry); okEntry &&
				entry.provider == provider && entry.callerScope == callerScope {
				toDelete = append(toDelete, key)
			}
		}
	}
	for _, key := range toDelete {
		t.delete(key)
	}
}

// NewSessionCache creates a cache with the specified TTL.
// A background goroutine periodically cleans expired entries.
func NewSessionCache(ttl time.Duration) *SessionCache {
	return NewSessionCacheWithCapacity(ttl, defaultMaxSessionEntries)
}

// NewSessionCacheWithCapacity creates a cache with the specified TTL and max entries limit.
func NewSessionCacheWithCapacity(ttl time.Duration, maxEntries int) *SessionCache {
	return newSessionCacheWithOptions(ttl, maxEntries, nil)
}

func newSessionCacheWithOptions(ttl time.Duration, maxEntries int, nowFunc func() time.Time) *SessionCache {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxSessionEntries
	}
	c := &SessionCache{
		entries:          make(map[string]sessionEntry),
		groups:           make(map[string]sessionEntry),
		evictionOrder:    list.New(),
		evictionElements: make(map[string]*list.Element),
		maxEntries:       maxEntries,
		ttl:              ttl,
		nowFunc:          nowFunc,
		stopCh:           make(chan struct{}),
	}
	go c.cleanupLoop()
	return c
}

func (c *SessionCache) now() time.Time {
	if c != nil && c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

func (c *SessionCache) ensureInitializedLocked() {
	if c.sessionGroups == nil {
		c.sessionGroups = make(map[string]map[string]struct{})
	}
	if c.affinityAliasGroups == nil {
		c.affinityAliasGroups = make(map[string]map[string]struct{})
	}
	if c.entries == nil {
		c.entries = make(map[string]sessionEntry)
	}
	if c.groups == nil {
		c.groups = make(map[string]sessionEntry)
	}
	if c.evictionOrder == nil {
		c.evictionOrder = list.New()
	}
	if c.evictionElements == nil {
		c.evictionElements = make(map[string]*list.Element)
	}
	if c.releasedSessions == nil {
		c.releasedSessions = newSessionReleaseTracker(c.maxEntries)
	}
	if c.releasedAuths == nil {
		c.releasedAuths = newSessionReleaseTracker(c.maxEntries)
	}
	if c.releasedUnprotectedAuths == nil {
		c.releasedUnprotectedAuths = newAuthModelReleaseTracker(c.maxEntries)
	}
	if c.releasedHistory == nil {
		c.releasedHistory = newSessionHistoryTracker(c.maxEntries)
	}
	if c.failedOwners == nil {
		c.failedOwners = newSessionHistoryTracker(c.maxEntries)
	}
}

// TTL returns the configured session affinity lifetime.
func (c *SessionCache) TTL() time.Duration {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ttl
}

// InvalidationEpoch returns the current monotonic invalidation epoch.
func (c *SessionCache) InvalidationEpoch() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.invalidationEpoch
}

func (c *SessionCache) isReleasedAfter(authID string, sessionIDs []string, minEpoch uint64, scoped ...string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isReleasedAfterLocked(authID, sessionIDs, minEpoch, scoped...)
}

func (c *SessionCache) isReleasedAfterForModel(authID string, sessionIDs []string, minEpoch uint64, model string, scoped ...string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isReleasedAfterForModelLocked(authID, sessionIDs, minEpoch, model, scoped...)
}

func (c *SessionCache) isReleasedAfterForModelLocked(authID string, sessionIDs []string, minEpoch uint64, model string, scoped ...string) bool {
	if c.isReleasedAfterLocked(authID, sessionIDs, minEpoch, scoped...) {
		return true
	}
	if c.releasedUnprotectedAuths != nil && c.releasedUnprotectedAuths.isReleasedAfter(authID, minEpoch, model) {
		return true
	}
	return false
}

func (c *SessionCache) isReleasedAfterLocked(authID string, sessionIDs []string, minEpoch uint64, scoped ...string) bool {
	if c.releasedAuths != nil && c.releasedAuths.epoch(authID) > minEpoch {
		return true
	}
	if c.releasedSessions == nil {
		return false
	}
	for _, sid := range sessionIDs {
		if sid != "" && (c.releasedSessions.epoch(sid) > minEpoch ||
			(len(scoped) == 2 && c.releasedSessions.epoch(sessionHistoryKey(scoped[0], sid, scoped[1])) > minEpoch)) {
			return true
		}
	}
	return false
}

// Get retrieves the auth ID bound to a session, if still valid.
// Does NOT refresh the TTL on access.
func (c *SessionCache) Get(sessionID string) (string, bool) {
	authID, _, ok := c.GetWithState(sessionID)
	return authID, ok
}

// GetWithState retrieves the bound auth ID and cross-account failover lineage
// without refreshing TTL or changing eviction order.
func (c *SessionCache) GetWithState(sessionID string) (string, bool, bool) {
	_, _, authID, crossAccount, ok := c.GetWithBinding(sessionID)
	return authID, crossAccount, ok
}

// PeekWithBinding retrieves the canonical session ID, verified alias session IDs,
// bound auth ID, and cross-account failover lineage strictly read-only under
// RLock without refreshing TTL, changing eviction order, acquiring a write lock,
// or deleting expired entries.
func (c *SessionCache) PeekWithBinding(sessionID string) (string, []string, string, bool, bool) {
	canonical, aliasIDs, authID, _, crossAccount, ok := c.peekWithBindingProvider(sessionID)
	return canonical, aliasIDs, authID, crossAccount, ok
}

func (c *SessionCache) peekWithBindingProvider(sessionID string) (string, []string, string, string, bool, bool) {
	if c == nil || sessionID == "" {
		return "", nil, "", "", false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.entries[sessionID]
	if !ok || !c.now().Before(entry.expiresAt) {
		return "", nil, "", "", false, false
	}
	var aliasIDs []string
	if len(entry.binding.aliasSessionIDs) > 0 {
		aliasIDs = append([]string(nil), entry.binding.aliasSessionIDs...)
	}
	return entry.binding.sessionID, aliasIDs, entry.authID, entry.binding.provider, entry.crossAccount, true
}

// GetWithBinding retrieves the canonical session ID, verified alias session IDs,
// bound auth ID, and cross-account failover lineage without refreshing TTL or
// changing eviction order.
func (c *SessionCache) GetWithBinding(sessionID string) (string, []string, string, bool, bool) {
	if c == nil || sessionID == "" {
		return "", nil, "", false, false
	}
	c.mu.RLock()
	now := c.now()
	entry, ok := c.entries[sessionID]
	if ok && now.Before(entry.expiresAt) {
		canonical := entry.binding.sessionID
		var aliasIDs []string
		if len(entry.binding.aliasSessionIDs) > 0 {
			aliasIDs = append([]string(nil), entry.binding.aliasSessionIDs...)
		}
		c.mu.RUnlock()
		return canonical, aliasIDs, entry.authID, entry.crossAccount, true
	}
	c.mu.RUnlock()
	if !ok {
		return "", nil, "", false, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	entry, ok = c.entries[sessionID]
	if !ok {
		return "", nil, "", false, false
	}
	if c.now().Before(entry.expiresAt) {
		var aliasIDs []string
		if len(entry.binding.aliasSessionIDs) > 0 {
			aliasIDs = append([]string(nil), entry.binding.aliasSessionIDs...)
		}
		return entry.binding.sessionID, aliasIDs, entry.authID, entry.crossAccount, true
	}
	c.removeAliasGroupLocked(entry)
	return "", nil, "", false, false
}

func isBindingAffinityOnlyAlias(binding *sessionBinding, sessionID string) bool {
	if binding == nil || sessionID == "" || binding.sessionID == "" || binding.sessionID == sessionID {
		return false
	}
	if cliproxysession.IsVerifiedAntigravityFNVAlias(binding.sessionID, sessionID) ||
		cliproxysession.IsVerifiedAntigravityFNVAlias(sessionID, binding.sessionID) {
		return false
	}
	_, ok := binding.affinityOnlyAliases[sessionID]
	return ok
}

// peekWithAffinityOnly retrieves the bound auth ID, cross-account state, and whether
// querySessionID is recorded as an affinity-only alias on the matched binding,
// strictly read-only under RLock without mutating TTL, eviction order, or expired entries.
func (c *SessionCache) peekWithAffinityOnly(cacheKey, querySessionID string) (string, bool, bool, bool) {
	if c == nil || cacheKey == "" {
		return "", false, false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.entries[cacheKey]
	if !ok || !c.now().Before(entry.expiresAt) {
		return "", false, false, false
	}
	return entry.authID, entry.crossAccount, isBindingAffinityOnlyAlias(&entry.binding, querySessionID), true
}

// getWithAffinityOnly retrieves the bound auth ID, binding provider, cross-account
// state, and whether querySessionID is recorded as an affinity-only alias on the
// matched binding without refreshing TTL or changing eviction order.
func (c *SessionCache) getWithAffinityOnly(cacheKey, querySessionID string) (string, string, bool, bool, bool) {
	if c == nil || cacheKey == "" {
		return "", "", false, false, false
	}
	c.mu.RLock()
	now := c.now()
	entry, ok := c.entries[cacheKey]
	if ok && now.Before(entry.expiresAt) {
		authID := entry.authID
		boundProvider := entry.binding.provider
		crossAccount := entry.crossAccount
		affinityOnly := isBindingAffinityOnlyAlias(&entry.binding, querySessionID)
		c.mu.RUnlock()
		return authID, boundProvider, crossAccount, affinityOnly, true
	}
	c.mu.RUnlock()
	if !ok {
		return "", "", false, false, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	entry, ok = c.entries[cacheKey]
	if !ok {
		return "", "", false, false, false
	}
	if c.now().Before(entry.expiresAt) {
		return entry.authID, entry.binding.provider, entry.crossAccount, isBindingAffinityOnlyAlias(&entry.binding, querySessionID), true
	}
	c.removeAliasGroupLocked(entry)
	return "", "", false, false, false
}

// GetAndRefresh retrieves the auth ID bound to a session and refreshes the TTL
// for every identifier known to represent the same logical session.
func (c *SessionCache) GetAndRefresh(sessionID string) (string, bool) {
	authID, _, ok := c.GetAndRefreshWithState(sessionID)
	return authID, ok
}

// GetAndRefreshWithState retrieves the bound auth ID and cross-account history
// flag while refreshing TTL for every identifier of the same logical session.
func (c *SessionCache) GetAndRefreshWithState(sessionID string) (string, bool, bool) {
	_, _, authID, crossAccount, ok := c.GetAndRefreshWithBinding(sessionID)
	return authID, crossAccount, ok
}

// GetAndRefreshWithBinding retrieves the canonical session ID, verified alias
// session IDs, bound auth ID, and cross-account history flag while refreshing
// TTL for every identifier of the same logical session.
func (c *SessionCache) GetAndRefreshWithBinding(sessionID string) (string, []string, string, bool, bool) {
	canonical, aliasIDs, authID, _, crossAccount, ok := c.getAndRefreshWithBindingProvider(sessionID)
	return canonical, aliasIDs, authID, crossAccount, ok
}

func (c *SessionCache) getAndRefreshWithBindingProvider(sessionID string) (string, []string, string, string, bool, bool) {
	if c == nil || sessionID == "" {
		return "", nil, "", "", false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	entry, ok := c.entries[sessionID]
	if !ok {
		return "", nil, "", "", false, false
	}
	now := c.now()
	if !now.Before(entry.expiresAt) {
		c.removeAliasGroupLocked(entry)
		return "", nil, "", "", false, false
	}

	aliases := compactSessionAliases(mergeSessionAliases([]string{sessionID}, entry.aliases...))
	c.replaceAliasGroupsLocked(entry.authID, now.Add(c.ttl), aliases, entry.binding, entry.crossAccount, entry)
	var aliasIDs []string
	if len(entry.binding.aliasSessionIDs) > 0 {
		aliasIDs = append([]string(nil), entry.binding.aliasSessionIDs...)
	}
	return entry.binding.sessionID, aliasIDs, entry.authID, entry.binding.provider, entry.crossAccount, true
}

// Set binds a session to an auth ID with TTL refresh. Existing aliases for the
// same logical session remain attached when the binding is refreshed or moved.
func (c *SessionCache) Set(sessionID, authID string) {
	if c == nil {
		return
	}
	c.SetAliases(authID, sessionID)
}

// SetAliases binds multiple identifiers for one logical session to an auth ID.
func (c *SessionCache) SetAliases(authID string, sessionIDs ...string) {
	c.setAliases(authID, sessionBinding{}, false, sessionIDs...)
}

// setSessionAliases records a real selection, including reuse of an existing binding.
// Result-driven Touch calls preserve this order rather than becoming new selections.
func (c *SessionCache) setSessionAliases(authID, provider, sessionID string, keys ...string) {
	c.setAliases(authID, sessionBinding{sessionID: sessionID, provider: provider}, false, keys...)
}

func (c *SessionCache) setSessionAliasesWithState(authID, provider, sessionID string, aliasSessionIDs []string, crossAccount bool, keys ...string) {
	binding := sessionBinding{
		sessionID:       sessionID,
		aliasSessionIDs: compactBindingAliasSessionIDs(sessionID, aliasSessionIDs),
		provider:        provider,
	}
	c.setAliases(authID, binding, crossAccount, keys...)
}

type sessionAliasCandidate struct {
	sessionID           string
	cacheKey            string
	verifiedSameSession bool
}

func cloneStringSet(src map[string]struct{}) map[string]struct{} {
	if len(src) == 0 {
		return nil
	}
	return maps.Clone(src)
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	return maps.Clone(src)
}

func compactBindingAliasKeySessionIDs(aliases []string, sessionID string, aliasSessionIDs []string, keySessionIDs map[string]string) map[string]string {
	if len(keySessionIDs) == 0 || len(aliases) == 0 || len(aliasSessionIDs) == 0 {
		return nil
	}
	validSIDs := make(map[string]struct{}, len(aliasSessionIDs))
	for _, sid := range aliasSessionIDs {
		if sid != "" && sid != sessionID {
			validSIDs[sid] = struct{}{}
		}
	}
	if len(validSIDs) == 0 {
		return nil
	}
	var compacted map[string]string
	for _, key := range aliases {
		sid, ok := keySessionIDs[key]
		if !ok {
			continue
		}
		if _, valid := validSIDs[sid]; !valid {
			continue
		}
		if compacted == nil {
			compacted = make(map[string]string, min(len(keySessionIDs), len(aliases)))
		}
		compacted[key] = sid
	}
	return compacted
}

// pruneBindingAliasesToKeys compacts alias metadata against the surviving group keys.
// When aliasKeySessionIDs tracks key-to-session mappings, any alias session ID no
// longer backed by at least one surviving key in aliases is pruned before re-indexing.
func compactBindingPrimaryKeySessionIDs(aliases []string, keySessionIDs map[string]string) map[string]string {
	if len(keySessionIDs) == 0 || len(aliases) == 0 {
		return nil
	}
	surviving := make(map[string]struct{}, len(aliases))
	for _, key := range aliases {
		surviving[key] = struct{}{}
	}
	var compacted map[string]string
	for key, sid := range keySessionIDs {
		if sid == "" {
			continue
		}
		if _, ok := surviving[key]; !ok {
			continue
		}
		if compacted == nil {
			compacted = make(map[string]string, len(keySessionIDs))
		}
		compacted[key] = sid
	}
	return compacted
}

func pruneBindingAliasesToKeys(aliases []string, binding sessionBinding) sessionBinding {
	binding.primaryKeySessionIDs = compactBindingPrimaryKeySessionIDs(aliases, binding.primaryKeySessionIDs)
	if len(binding.aliasSessionIDs) == 0 {
		binding.aliasSessionIDs = nil
		binding.affinityOnlyAliases = nil
		binding.aliasKeySessionIDs = nil
		return binding
	}
	if len(binding.aliasKeySessionIDs) > 0 {
		survivingKeys := make(map[string]struct{}, len(aliases))
		for _, key := range aliases {
			survivingKeys[key] = struct{}{}
		}
		trackedSIDs := make(map[string]struct{}, len(binding.aliasKeySessionIDs))
		backedSIDs := make(map[string]struct{}, len(binding.aliasKeySessionIDs))
		for key, sid := range binding.aliasKeySessionIDs {
			if sid == "" || sid == binding.sessionID {
				continue
			}
			trackedSIDs[sid] = struct{}{}
			if _, ok := survivingKeys[key]; ok {
				backedSIDs[sid] = struct{}{}
			}
		}
		filtered := make([]string, 0, len(binding.aliasSessionIDs))
		for _, sid := range binding.aliasSessionIDs {
			if sid == "" || sid == binding.sessionID {
				continue
			}
			if _, tracked := trackedSIDs[sid]; tracked {
				if _, backed := backedSIDs[sid]; !backed {
					continue
				}
			}
			filtered = append(filtered, sid)
		}
		binding.aliasSessionIDs = filtered
	}
	binding.aliasSessionIDs = compactBindingAliasSessionIDs(binding.sessionID, binding.aliasSessionIDs)
	binding.affinityOnlyAliases = compactBindingAffinityOnlyAliases(binding.sessionID, binding.aliasSessionIDs, binding.affinityOnlyAliases)
	binding.aliasKeySessionIDs = compactBindingAliasKeySessionIDs(aliases, binding.sessionID, binding.aliasSessionIDs, binding.aliasKeySessionIDs)
	return binding
}

func mergeAddedAliasesIntoBinding(base, added sessionBinding) sessionBinding {
	var verifiedInCall map[string]struct{}
	if len(added.aliasSessionIDs) > 0 {
		verifiedInCall = make(map[string]struct{}, len(added.aliasSessionIDs))
		for _, sid := range added.aliasSessionIDs {
			if sid == "" || sid == base.sessionID {
				continue
			}
			if _, affOnly := added.affinityOnlyAliases[sid]; !affOnly {
				verifiedInCall[sid] = struct{}{}
			}
		}
	}
	mergedAffinityOnly := cloneStringSet(added.affinityOnlyAliases)
	for sid := range base.affinityOnlyAliases {
		if _, promoted := verifiedInCall[sid]; promoted {
			continue
		}
		if mergedAffinityOnly == nil {
			mergedAffinityOnly = make(map[string]struct{}, len(base.affinityOnlyAliases))
		}
		mergedAffinityOnly[sid] = struct{}{}
	}
	mergedAliasKeySessionIDs := cloneStringMap(added.aliasKeySessionIDs)
	for key, sid := range base.aliasKeySessionIDs {
		if mergedAliasKeySessionIDs == nil {
			mergedAliasKeySessionIDs = make(map[string]string, len(base.aliasKeySessionIDs))
		}
		if _, exists := mergedAliasKeySessionIDs[key]; !exists {
			mergedAliasKeySessionIDs[key] = sid
		}
	}
	mergedPrimaryKeySessionIDs := cloneStringMap(added.primaryKeySessionIDs)
	for key, sid := range base.primaryKeySessionIDs {
		if mergedPrimaryKeySessionIDs == nil {
			mergedPrimaryKeySessionIDs = make(map[string]string, len(base.primaryKeySessionIDs))
		}
		if _, exists := mergedPrimaryKeySessionIDs[key]; !exists {
			mergedPrimaryKeySessionIDs[key] = sid
		}
	}
	base.aliasSessionIDs = mergeSessionAliases(added.aliasSessionIDs, base.aliasSessionIDs...)
	base.affinityOnlyAliases = mergedAffinityOnly
	base.aliasKeySessionIDs = mergedAliasKeySessionIDs
	base.primaryKeySessionIDs = mergedPrimaryKeySessionIDs
	return base
}

func removeDeletedKeyFromBinding(binding sessionBinding, deletedKey string, surviving []string) sessionBinding {
	deletedSID := binding.aliasKeySessionIDs[deletedKey]
	if deletedSID != "" {
		for _, key := range surviving {
			if binding.aliasKeySessionIDs[key] == deletedSID {
				deletedSID = ""
				break
			}
		}
	}
	if len(binding.aliasSessionIDs) > 0 && (deletedSID != "" || deletedKey != "") {
		filtered := make([]string, 0, len(binding.aliasSessionIDs))
		for _, sid := range binding.aliasSessionIDs {
			if sid == deletedKey || (deletedSID != "" && sid == deletedSID) {
				continue
			}
			filtered = append(filtered, sid)
		}
		binding.aliasSessionIDs = filtered
	}
	binding.affinityOnlyAliases = compactBindingAffinityOnlyAliases(
		binding.sessionID,
		binding.aliasSessionIDs,
		binding.affinityOnlyAliases,
	)
	binding.aliasKeySessionIDs = compactBindingAliasKeySessionIDs(
		surviving,
		binding.sessionID,
		binding.aliasSessionIDs,
		binding.aliasKeySessionIDs,
	)
	binding.primaryKeySessionIDs = compactBindingPrimaryKeySessionIDs(surviving, binding.primaryKeySessionIDs)
	return binding
}

func compactBindingAffinityOnlyAliases(sessionID string, aliasSessionIDs []string, affinityOnly map[string]struct{}) map[string]struct{} {
	if len(affinityOnly) == 0 || len(aliasSessionIDs) == 0 {
		return nil
	}
	var compacted map[string]struct{}
	for _, alias := range aliasSessionIDs {
		if alias == "" || alias == sessionID {
			continue
		}
		if _, ok := affinityOnly[alias]; !ok {
			continue
		}
		if compacted == nil {
			compacted = make(map[string]struct{}, min(len(affinityOnly), len(aliasSessionIDs)))
		}
		compacted[alias] = struct{}{}
	}
	return compacted
}

func isIdentityEquivalentAliasCandidate(canonicalSessionID string, candidate sessionAliasCandidate) bool {
	if candidate.sessionID == "" {
		return false
	}
	if candidate.verifiedSameSession {
		return true
	}
	return cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalSessionID, candidate.sessionID) ||
		cliproxysession.IsVerifiedAntigravityFNVAlias(candidate.sessionID, canonicalSessionID)
}

// sessionBindingOwnsIdentity reports whether b owns sid as its canonical session
// identity or as an identity-equivalent alias (including verified FNV-1a64
// cascade/sessionId aliases and non-affinity-only aliases). Affinity-only aliases
// (e.g., an explicit header session carrying a shared body cascade_id) return false.
func sessionBindingOwnsIdentity(b *sessionBinding, sid string) bool {
	if b == nil || sid == "" {
		return false
	}
	if b.sessionID == sid {
		return true
	}
	hasAlias := false
	for _, alias := range b.aliasSessionIDs {
		if alias == sid {
			hasAlias = true
			break
		}
	}
	if !hasAlias {
		return false
	}
	if cliproxysession.IsVerifiedAntigravityFNVAlias(b.sessionID, sid) ||
		cliproxysession.IsVerifiedAntigravityFNVAlias(sid, b.sessionID) {
		return true
	}
	_, affinityOnly := b.affinityOnlyAliases[sid]
	return !affinityOnly
}

// bindingIdentitySessionIDs returns the canonical session ID plus all
// identity-equivalent alias session IDs (excluding affinity-only aliases).
// Only these IDs participate in cross-model sessionGroups indexing, lookup,
// and cross-account propagation.
func bindingIdentitySessionIDs(binding sessionBinding) []string {
	if binding.sessionID == "" && len(binding.aliasSessionIDs) == 0 {
		return nil
	}
	ids := make([]string, 0, 1+len(binding.aliasSessionIDs))
	if binding.sessionID != "" {
		ids = append(ids, binding.sessionID)
	}
	for _, alias := range binding.aliasSessionIDs {
		if alias == "" || alias == binding.sessionID {
			continue
		}
		if sessionBindingOwnsIdentity(&binding, alias) {
			ids = append(ids, alias)
		}
	}
	return mergeSessionAliases(nil, ids...)
}

func (c *SessionCache) isForeignOwnedAliasLocked(canonicalSessionID, provider, callerScope string, candidate sessionAliasCandidate, now time.Time) bool {
	if canonicalSessionID == "" {
		return false
	}
	identityEquivalent := isIdentityEquivalentAliasCandidate(canonicalSessionID, candidate)
	isAllowedOwner := func(ownerSID string) bool {
		if ownerSID == "" || ownerSID == canonicalSessionID {
			return true
		}
		return identityEquivalent && ownerSID == candidate.sessionID
	}
	if candidate.cacheKey != "" {
		if entry, ok := c.entries[candidate.cacheKey]; ok {
			if !now.Before(entry.expiresAt) {
				c.removeAliasGroupLocked(entry)
			} else if !isAllowedOwner(entry.binding.sessionID) {
				return true
			}
		}
	}
	if candidate.sessionID != "" {
		for key := range c.sessionGroups[candidate.sessionID] {
			peer, okPeer := c.groups[key]
			if !okPeer || peer.binding.callerScope != callerScope || !now.Before(peer.expiresAt) || !sessionBindingOwnsIdentity(&peer.binding, candidate.sessionID) {
				continue
			}
			if provider != "" && peer.binding.provider != "" && peer.binding.provider != provider {
				continue
			}
			if !isAllowedOwner(peer.binding.sessionID) {
				return true
			}
		}
	}
	return false
}

// detachForeignPrimaryKeyLocked detaches primaryKey from any unexpired binding
// group owned by a different canonical session ID, keeping the foreign group's
// remaining keys and canonical binding intact without merging it into the new
// canonical session.
func (c *SessionCache) detachForeignPrimaryKeyLocked(primaryKey, canonicalSessionID string, now time.Time) {
	if primaryKey == "" || canonicalSessionID == "" {
		return
	}
	entry, ok := c.entries[primaryKey]
	if !ok {
		return
	}
	if !now.Before(entry.expiresAt) {
		c.removeAliasGroupLocked(entry)
		return
	}
	if entry.binding.sessionID == "" || sessionBindingOwnsIdentity(&entry.binding, canonicalSessionID) ||
		cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalSessionID, entry.binding.sessionID) {
		return
	}
	c.removeAliasGroupLocked(entry)

	surviving := make([]string, 0, len(entry.aliases))
	for _, alias := range entry.aliases {
		if alias != primaryKey {
			surviving = append(surviving, alias)
		}
	}
	if len(surviving) == 0 {
		return
	}

	survivingBinding := entry.binding
	if len(survivingBinding.aliasSessionIDs) > 0 {
		filtered := make([]string, 0, len(survivingBinding.aliasSessionIDs))
		for _, sid := range survivingBinding.aliasSessionIDs {
			if sid == canonicalSessionID || sid == primaryKey {
				continue
			}
			filtered = append(filtered, sid)
		}
		survivingBinding.aliasSessionIDs = filtered
	}
	survivingBinding.affinityOnlyAliases = compactBindingAffinityOnlyAliases(
		survivingBinding.sessionID,
		survivingBinding.aliasSessionIDs,
		survivingBinding.affinityOnlyAliases,
	)
	c.replaceAliasGroupsLocked(entry.authID, entry.expiresAt, surviving, survivingBinding, entry.crossAccount)
}

// setSessionAliasesPreserveForeignOwners atomically checks alias ownership under
// c.mu.Lock() before binding, detaching the exact canonicalCacheKey if previously
// registered as an alias of a different canonical session while keeping shared
// fallback affinity keys (such as conv: alongside a rotating prompt_cache_key)
// eligible for group merge, and skipping any candidate alias already owned by
// an unexpired binding with a different canonical session ID.
func (c *SessionCache) setSessionAliasesPreserveForeignOwners(authID, provider, canonicalSessionID, canonicalCacheKey string, crossAccount bool, primaryKeys []string, aliasCandidates []sessionAliasCandidate, callerScopes ...string) {
	_ = c.setSessionAliasesPreserveForeignOwnersGuarded(authID, provider, canonicalSessionID, canonicalCacheKey, crossAccount, primaryKeys, nil, aliasCandidates, 0, nil, false, callerScopes...)
}

type concurrentExplicitBinding struct {
	sessionID    string
	aliases      []string
	authID       string
	provider     string
	crossAccount bool
	fromAlias    bool
}

func (c *SessionCache) setSessionAliasesPreserveForeignOwnersIfEpoch(authID, provider, canonicalSessionID, canonicalCacheKey string, crossAccount bool, primaryKeys []string, primaryKeySessionIDs map[string]string, aliasCandidates []sessionAliasCandidate, minEpoch uint64, guardedSessionIDs []string, callerScopes ...string) bool {
	return c.setSessionAliasesPreserveForeignOwnersGuarded(authID, provider, canonicalSessionID, canonicalCacheKey, crossAccount, primaryKeys, primaryKeySessionIDs, aliasCandidates, minEpoch, guardedSessionIDs, true, callerScopes...)
}

func (c *SessionCache) peekExactBindingLocked(key string, now time.Time) (string, []string, string, string, bool, bool) {
	if key == "" {
		return "", nil, "", "", false, false
	}
	entry, ok := c.entries[key]
	if !ok || !now.Before(entry.expiresAt) {
		return "", nil, "", "", false, false
	}
	var aliasIDs []string
	if len(entry.binding.aliasSessionIDs) > 0 {
		aliasIDs = append([]string(nil), entry.binding.aliasSessionIDs...)
	}
	return entry.binding.sessionID, aliasIDs, entry.authID, entry.binding.provider, entry.crossAccount, true
}

func (c *SessionCache) lookupExplicitAffinityLocked(sessionID, key, callerScope string, agProviders map[string]struct{}, preferExactModel bool, now time.Time) (string, []string, string, string, bool, bool) {
	if preferExactModel {
		if canonical, aliases, authID, boundProvider, crossAccount, ok := c.peekExactBindingLocked(key, now); ok {
			return canonical, aliases, authID, boundProvider, crossAccount, true
		}
	}
	if canonical, aliases, authID, boundProvider, crossAccount, ok := c.latestSessionBindingWithProviderLocked(sessionID, agProviders, callerScope, now); ok {
		return canonical, aliases, authID, boundProvider, crossAccount, true
	}
	if preferExactModel {
		return "", nil, "", "", false, false
	}
	return c.peekExactBindingLocked(key, now)
}

// setSessionAliasesPreserveForeignOwnersIfUnchanged atomically writes a new or replacement
// explicit binding unless a live binding already exists for the primary, alias, or fallback
// identity pointing to an auth ID not in replaceableAuthIDs. When an unexpected binding is
// present, it leaves existing bindings untouched and returns concurrent=true so the caller
// can adopt it or enforce rebind policy without overwriting it.
func (c *SessionCache) peekConcurrentExplicitBinding(
	replaceableAuthIDs map[string]struct{},
	lookupPrimaryID, lookupPrimaryKey string,
	lookupFallbackID, lookupFallbackKey string,
	lookupAliasIDs, lookupAliasKeys []string,
	agProviders map[string]struct{},
	preferExactModel bool,
	callerScopes ...string,
) (concurrentExplicitBinding, bool) {
	if c == nil {
		return concurrentExplicitBinding{}, false
	}
	isReplaceable := func(id string) bool {
		if id == "" {
			return true
		}
		_, okReplace := replaceableAuthIDs[id]
		return okReplace
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := c.now()
	callerScope := sessionBindingCallerScope(callerScopes)

	if matchedSID, matchedAliases, existingAuthID, existingProvider, existingXA, hit := c.lookupExplicitAffinityLocked(lookupPrimaryID, lookupPrimaryKey, callerScope, agProviders, preferExactModel, now); hit && !isReplaceable(existingAuthID) {
		return concurrentExplicitBinding{
			sessionID:    matchedSID,
			aliases:      matchedAliases,
			authID:       existingAuthID,
			provider:     existingProvider,
			crossAccount: existingXA,
		}, true
	}
	for idx := 0; idx < len(lookupAliasKeys) && idx < len(lookupAliasIDs); idx++ {
		if matchedSID, matchedAliases, existingAuthID, existingProvider, existingXA, hit := c.lookupExplicitAffinityLocked(lookupAliasIDs[idx], lookupAliasKeys[idx], callerScope, agProviders, preferExactModel, now); hit && !isReplaceable(existingAuthID) {
			return concurrentExplicitBinding{
				sessionID:    matchedSID,
				aliases:      matchedAliases,
				authID:       existingAuthID,
				provider:     existingProvider,
				crossAccount: existingXA,
				fromAlias:    true,
			}, true
		}
	}
	if lookupFallbackKey != "" {
		if matchedSID, matchedAliases, existingAuthID, existingProvider, existingXA, hit := c.lookupExplicitAffinityLocked(lookupFallbackID, lookupFallbackKey, callerScope, agProviders, preferExactModel, now); hit && !isReplaceable(existingAuthID) {
			return concurrentExplicitBinding{
				sessionID:    matchedSID,
				aliases:      matchedAliases,
				authID:       existingAuthID,
				provider:     existingProvider,
				crossAccount: existingXA,
			}, true
		}
	}
	return concurrentExplicitBinding{}, false
}

func (c *SessionCache) setSessionAliasesPreserveForeignOwnersIfUnchanged(
	authID, provider, canonicalSessionID, canonicalCacheKey string,
	crossAccount bool,
	primaryKeys []string,
	primaryKeySessionIDs map[string]string,
	aliasCandidates []sessionAliasCandidate,
	minEpoch uint64,
	guardedSessionIDs []string,
	replaceableAuthIDs map[string]struct{},
	lookupPrimaryID, lookupPrimaryKey string,
	lookupFallbackID, lookupFallbackKey string,
	lookupAliasIDs, lookupAliasKeys []string,
	agProviders map[string]struct{},
	preferExactModel bool,
	callerScopes ...string,
) (bool, concurrentExplicitBinding, bool) {
	bound, existing, concurrent, _ := c.setSessionAliasesPreserveForeignOwnersIfUnchangedWithEpoch(
		authID, provider, canonicalSessionID, canonicalCacheKey,
		crossAccount, primaryKeys, primaryKeySessionIDs, aliasCandidates,
		minEpoch, guardedSessionIDs, replaceableAuthIDs,
		lookupPrimaryID, lookupPrimaryKey, lookupFallbackID, lookupFallbackKey,
		lookupAliasIDs, lookupAliasKeys, agProviders, preferExactModel, callerScopes...,
	)
	return bound, existing, concurrent
}

func (c *SessionCache) setSessionAliasesPreserveForeignOwnersIfUnchangedWithEpoch(
	authID, provider, canonicalSessionID, canonicalCacheKey string,
	crossAccount bool,
	primaryKeys []string,
	primaryKeySessionIDs map[string]string,
	aliasCandidates []sessionAliasCandidate,
	minEpoch uint64,
	guardedSessionIDs []string,
	replaceableAuthIDs map[string]struct{},
	lookupPrimaryID, lookupPrimaryKey string,
	lookupFallbackID, lookupFallbackKey string,
	lookupAliasIDs, lookupAliasKeys []string,
	agProviders map[string]struct{},
	preferExactModel bool,
	callerScopes ...string,
) (bool, concurrentExplicitBinding, bool, uint64) {
	if c == nil || authID == "" {
		return false, concurrentExplicitBinding{}, false, 0
	}
	isReplaceable := func(id string) bool {
		if id == "" {
			return true
		}
		_, okReplace := replaceableAuthIDs[id]
		return okReplace
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()
	callerScope := sessionBindingCallerScope(callerScopes)

	if matchedSID, matchedAliases, existingAuthID, existingProvider, existingXA, hit := c.lookupExplicitAffinityLocked(lookupPrimaryID, lookupPrimaryKey, callerScope, agProviders, preferExactModel, now); hit && !isReplaceable(existingAuthID) {
		return false, concurrentExplicitBinding{
			sessionID:    matchedSID,
			aliases:      matchedAliases,
			authID:       existingAuthID,
			provider:     existingProvider,
			crossAccount: existingXA,
		}, true, c.invalidationEpoch
	}
	for idx := 0; idx < len(lookupAliasKeys) && idx < len(lookupAliasIDs); idx++ {
		if matchedSID, matchedAliases, existingAuthID, existingProvider, existingXA, hit := c.lookupExplicitAffinityLocked(lookupAliasIDs[idx], lookupAliasKeys[idx], callerScope, agProviders, preferExactModel, now); hit && !isReplaceable(existingAuthID) {
			return false, concurrentExplicitBinding{
				sessionID:    matchedSID,
				aliases:      matchedAliases,
				authID:       existingAuthID,
				provider:     existingProvider,
				crossAccount: existingXA,
				fromAlias:    true,
			}, true, c.invalidationEpoch
		}
	}
	if lookupFallbackKey != "" {
		if matchedSID, matchedAliases, existingAuthID, existingProvider, existingXA, hit := c.lookupExplicitAffinityLocked(lookupFallbackID, lookupFallbackKey, callerScope, agProviders, preferExactModel, now); hit && !isReplaceable(existingAuthID) {
			return false, concurrentExplicitBinding{
				sessionID:    matchedSID,
				aliases:      matchedAliases,
				authID:       existingAuthID,
				provider:     existingProvider,
				crossAccount: existingXA,
			}, true, c.invalidationEpoch
		}
	}

	if c.isReleasedAfterForModelLocked(authID, guardedSessionIDs, minEpoch, sessionAffinityCacheKeyModel(canonicalCacheKey), provider, callerScope) {
		return false, concurrentExplicitBinding{}, false, c.invalidationEpoch
	}
	if canonicalCacheKey != "" {
		for _, primaryKey := range primaryKeys {
			if primaryKey != canonicalCacheKey {
				continue
			}
			c.detachForeignPrimaryKeyLocked(primaryKey, canonicalSessionID, now)
			break
		}
	}
	keys, binding, _ := c.collectAcceptedAliasesLocked(canonicalSessionID, provider, callerScope, primaryKeys, aliasCandidates, now)
	binding.sessionID = canonicalSessionID
	binding.provider = provider
	binding.primaryKeySessionIDs = cloneStringMap(primaryKeySessionIDs)
	c.setAliasesLocked(authID, binding, true, crossAccount, now, keys...)
	return true, concurrentExplicitBinding{}, false, c.invalidationEpoch
}

// setSessionAliasesAdoptedPreserveOtherLiveBindings refreshes or attaches only those primary
// and alias keys that are currently unbound/expired, already bound to authID, or bound to an
// auth ID in replaceableAuthIDs, skipping any key currently bound to another live credential
// so adopting one concurrent binding updates replaceable old bindings without overwriting
// unrelated live concurrent bindings (such as a separate fallback key).
func (c *SessionCache) setSessionAliasesAdoptedPreserveOtherLiveBindings(
	authID, provider, canonicalSessionID, canonicalCacheKey string,
	crossAccount bool,
	primaryKeys []string,
	primaryKeySessionIDs map[string]string,
	aliasCandidates []sessionAliasCandidate,
	minEpoch uint64,
	guardedSessionIDs []string,
	replaceableAuthIDs map[string]struct{},
	agProviders map[string]struct{},
	preferExactModel bool,
	callerScopes ...string,
) bool {
	if c == nil || authID == "" {
		return false
	}
	isProtectedOtherAuth := func(existingAuthID string) bool {
		if existingAuthID == "" || existingAuthID == authID {
			return false
		}
		_, okReplace := replaceableAuthIDs[existingAuthID]
		return !okReplace
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()
	callerScope := sessionBindingCallerScope(callerScopes)

	if c.isReleasedAfterLocked(authID, guardedSessionIDs, minEpoch, provider, callerScope) {
		return false
	}

	keyHasConflictingLiveBinding := func(sid, key string) bool {
		if _, _, existingAuthID, _, _, hit := c.lookupExplicitAffinityLocked(sid, key, callerScope, agProviders, preferExactModel, now); hit && isProtectedOtherAuth(existingAuthID) {
			return true
		}
		if _, _, existingAuthID, _, _, hit := c.peekExactBindingLocked(key, now); hit && isProtectedOtherAuth(existingAuthID) {
			return true
		}
		return false
	}

	filteredPrimaryKeys := make([]string, 0, len(primaryKeys))
	filteredPrimarySIDs := make(map[string]string, len(primaryKeySessionIDs))
	canonicalKept := false
	for _, key := range primaryKeys {
		sid := primaryKeySessionIDs[key]
		if keyHasConflictingLiveBinding(sid, key) {
			continue
		}
		filteredPrimaryKeys = append(filteredPrimaryKeys, key)
		if sid != "" {
			filteredPrimarySIDs[key] = sid
		}
		if key == canonicalCacheKey {
			canonicalKept = true
		}
	}

	filteredAliases := make([]sessionAliasCandidate, 0, len(aliasCandidates))
	for _, candidate := range aliasCandidates {
		if keyHasConflictingLiveBinding(candidate.sessionID, candidate.cacheKey) {
			continue
		}
		filteredAliases = append(filteredAliases, candidate)
	}

	if len(filteredPrimaryKeys) == 0 && len(filteredAliases) == 0 {
		return false
	}
	if canonicalKept && canonicalCacheKey != "" {
		c.detachForeignPrimaryKeyLocked(canonicalCacheKey, canonicalSessionID, now)
	}
	keys, binding, _ := c.collectAcceptedAliasesLocked(canonicalSessionID, provider, callerScope, filteredPrimaryKeys, filteredAliases, now)
	if len(keys) == 0 {
		return false
	}
	binding.sessionID = canonicalSessionID
	binding.provider = provider
	binding.primaryKeySessionIDs = filteredPrimarySIDs
	c.setAliasesLocked(authID, binding, true, crossAccount, now, keys...)
	return true
}

func (c *SessionCache) setSessionAliasesPreserveForeignOwnersGuarded(authID, provider, canonicalSessionID, canonicalCacheKey string, crossAccount bool, primaryKeys []string, primaryKeySessionIDs map[string]string, aliasCandidates []sessionAliasCandidate, minEpoch uint64, guardedSessionIDs []string, checkEpoch bool, callerScopes ...string) bool {
	if c == nil || authID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	if checkEpoch && c.isReleasedAfterLocked(authID, guardedSessionIDs, minEpoch, provider, sessionBindingCallerScope(callerScopes)) {
		return false
	}
	now := c.now()

	if canonicalCacheKey != "" {
		for _, primaryKey := range primaryKeys {
			if primaryKey != canonicalCacheKey {
				continue
			}
			c.detachForeignPrimaryKeyLocked(primaryKey, canonicalSessionID, now)
			break
		}
	}

	keys, binding, _ := c.collectAcceptedAliasesLocked(canonicalSessionID, provider, sessionBindingCallerScope(callerScopes), primaryKeys, aliasCandidates, now)
	binding.sessionID = canonicalSessionID
	binding.provider = provider
	binding.primaryKeySessionIDs = cloneStringMap(primaryKeySessionIDs)
	c.setAliasesLocked(authID, binding, true, crossAccount, now, keys...)
	return true
}

func (c *SessionCache) setAliasesWithCrossAccountPreserveForeignOwners(authID, provider, canonicalSessionID, canonicalCacheKey string, crossAccount bool, primaryKeys []string, aliasCandidates []sessionAliasCandidate, callerScopes ...string) {
	_ = c.setAliasesWithCrossAccountPreserveForeignOwnersGuarded(authID, provider, canonicalSessionID, canonicalCacheKey, crossAccount, primaryKeys, nil, aliasCandidates, 0, nil, false, callerScopes...)
}

func (c *SessionCache) setAliasesWithCrossAccountPreserveForeignOwnersIfEpoch(authID, provider, canonicalSessionID, canonicalCacheKey string, crossAccount bool, primaryKeys []string, primaryKeySessionIDs map[string]string, aliasCandidates []sessionAliasCandidate, minEpoch uint64, guardedSessionIDs []string, callerScopes ...string) bool {
	return c.setAliasesWithCrossAccountPreserveForeignOwnersGuarded(authID, provider, canonicalSessionID, canonicalCacheKey, crossAccount, primaryKeys, primaryKeySessionIDs, aliasCandidates, minEpoch, guardedSessionIDs, true, callerScopes...)
}

func (c *SessionCache) setAliasesWithCrossAccountPreserveForeignOwnersGuarded(authID, provider, canonicalSessionID, canonicalCacheKey string, crossAccount bool, primaryKeys []string, primaryKeySessionIDs map[string]string, aliasCandidates []sessionAliasCandidate, minEpoch uint64, guardedSessionIDs []string, checkEpoch bool, callerScopes ...string) bool {
	if c == nil || authID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	if checkEpoch && c.isReleasedAfterLocked(authID, guardedSessionIDs, minEpoch, provider, sessionBindingCallerScope(callerScopes)) {
		return false
	}
	now := c.now()

	if canonicalCacheKey != "" {
		for _, primaryKey := range primaryKeys {
			if primaryKey != canonicalCacheKey {
				continue
			}
			c.detachForeignPrimaryKeyLocked(primaryKey, canonicalSessionID, now)
			break
		}
	}

	keys, addedAliases, acceptedIdentityAliasIDs := c.collectAcceptedAliasesLocked(canonicalSessionID, provider, sessionBindingCallerScope(callerScopes), primaryKeys, aliasCandidates, now)
	addedAliases.sessionID = canonicalSessionID
	addedAliases.provider = provider
	addedAliases.primaryKeySessionIDs = cloneStringMap(primaryKeySessionIDs)
	c.setAliasesLocked(authID, addedAliases, false, crossAccount, now, keys...)
	if crossAccount {
		c.markSessionIDsCrossAccountForProviderLocked(provider, addedAliases.callerScope, authID, now, append([]string{canonicalSessionID}, acceptedIdentityAliasIDs...)...)
	}
	return true
}

func (c *SessionCache) collectAcceptedAliasesLocked(canonicalSessionID, provider, callerScope string, primaryKeys []string, aliasCandidates []sessionAliasCandidate, now time.Time) ([]string, sessionBinding, []string) {
	keys := make([]string, 0, len(primaryKeys)+len(aliasCandidates))
	keys = append(keys, primaryKeys...)
	acceptedAliasIDs := make([]string, 0, len(aliasCandidates))
	acceptedIdentityAliasIDs := make([]string, 0, len(aliasCandidates))
	var acceptedAffinityOnly map[string]struct{}
	var acceptedAliasKeySessionIDs map[string]string
	for _, candidate := range aliasCandidates {
		if c.isForeignOwnedAliasLocked(canonicalSessionID, provider, callerScope, candidate, now) {
			continue
		}
		if candidate.cacheKey != "" {
			keys = append(keys, candidate.cacheKey)
		}
		if candidate.sessionID != "" {
			acceptedAliasIDs = append(acceptedAliasIDs, candidate.sessionID)
			if candidate.cacheKey != "" && candidate.sessionID != canonicalSessionID {
				if acceptedAliasKeySessionIDs == nil {
					acceptedAliasKeySessionIDs = make(map[string]string)
				}
				acceptedAliasKeySessionIDs[candidate.cacheKey] = candidate.sessionID
			}
			if isIdentityEquivalentAliasCandidate(canonicalSessionID, candidate) {
				acceptedIdentityAliasIDs = append(acceptedIdentityAliasIDs, candidate.sessionID)
			} else {
				if acceptedAffinityOnly == nil {
					acceptedAffinityOnly = make(map[string]struct{})
				}
				acceptedAffinityOnly[candidate.sessionID] = struct{}{}
			}
		}
	}
	dedupedAliases := mergeSessionAliases(nil, acceptedAliasIDs...)
	aliasBinding := sessionBinding{
		callerScope:         callerScope,
		aliasSessionIDs:     dedupedAliases,
		affinityOnlyAliases: compactBindingAffinityOnlyAliases(canonicalSessionID, dedupedAliases, acceptedAffinityOnly),
		aliasKeySessionIDs:  acceptedAliasKeySessionIDs,
	}
	return keys, aliasBinding, acceptedIdentityAliasIDs
}

func (c *SessionCache) setAliasesWithCrossAccount(authID string, crossAccount bool, sessionIDs ...string) {
	c.setAliases(authID, sessionBinding{}, crossAccount, sessionIDs...)
}

func (c *SessionCache) setAliases(authID string, binding sessionBinding, crossAccount bool, sessionIDs ...string) {
	if c == nil || authID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	recordSelection := binding.sessionID != "" && binding.provider != ""
	c.setAliasesLocked(authID, binding, recordSelection, crossAccount, c.now(), sessionIDs...)
}

func (c *SessionCache) setAliasesLocked(authID string, binding sessionBinding, recordSelection, crossAccount bool, now time.Time, sessionIDs ...string) {
	aliases := mergeSessionAliases(nil, sessionIDs...)
	previousGroups := make([]sessionEntry, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		entry, ok := c.entries[sessionID]
		if !ok {
			continue
		}
		if !now.Before(entry.expiresAt) {
			c.removeAliasGroupLocked(entry)
			continue
		}
		if entry.crossAccount || (entry.authID != "" && entry.authID != authID) {
			crossAccount = true
		}
		previousGroups = append(previousGroups, entry)
		aliases = mergeSessionAliases(aliases, entry.aliases...)
	}
	aliases = compactSessionAliases(aliases)
	if len(aliases) == 0 {
		return
	}
	if recordSelection && binding.sessionID != "" && binding.provider != "" {
		c.bindingSequence++
		binding.sequence = c.bindingSequence
		// Track identity-equivalent aliases explicitly supplied by the caller so prior
		// affinity-only flags never downgrade a newly verified same-session alias,
		// while preserving affinity-only status for inherited aliases.
		var verifiedInCall map[string]struct{}
		if len(binding.aliasSessionIDs) > 0 {
			verifiedInCall = make(map[string]struct{}, len(binding.aliasSessionIDs))
			for _, sid := range binding.aliasSessionIDs {
				if sid == "" || sid == binding.sessionID {
					continue
				}
				if _, affOnly := binding.affinityOnlyAliases[sid]; !affOnly {
					verifiedInCall[sid] = struct{}{}
				}
			}
		}
		mergedAffinityOnly := cloneStringSet(binding.affinityOnlyAliases)
		mergedAliasKeySessionIDs := cloneStringMap(binding.aliasKeySessionIDs)
		mergedPrimaryKeySessionIDs := cloneStringMap(binding.primaryKeySessionIDs)
		// Preserve existing alias session IDs from prior groups of the same logical session,
		// capping at maxStableSessionAliases so oldest aliases are evicted from sessionGroups.
		for _, previous := range previousGroups {
			if previous.binding.sessionID == binding.sessionID {
				for key, sid := range previous.binding.primaryKeySessionIDs {
					if mergedPrimaryKeySessionIDs == nil {
						mergedPrimaryKeySessionIDs = make(map[string]string, len(previous.binding.primaryKeySessionIDs))
					}
					if _, exists := mergedPrimaryKeySessionIDs[key]; !exists {
						mergedPrimaryKeySessionIDs[key] = sid
					}
				}
				if len(previous.binding.aliasSessionIDs) > 0 {
					binding.aliasSessionIDs = mergeSessionAliases(binding.aliasSessionIDs, previous.binding.aliasSessionIDs...)
					for sid := range previous.binding.affinityOnlyAliases {
						if _, promoted := verifiedInCall[sid]; promoted {
							continue
						}
						if mergedAffinityOnly == nil {
							mergedAffinityOnly = make(map[string]struct{}, len(previous.binding.affinityOnlyAliases))
						}
						mergedAffinityOnly[sid] = struct{}{}
					}
					for key, sid := range previous.binding.aliasKeySessionIDs {
						if mergedAliasKeySessionIDs == nil {
							mergedAliasKeySessionIDs = make(map[string]string, len(previous.binding.aliasKeySessionIDs))
						}
						if _, exists := mergedAliasKeySessionIDs[key]; !exists {
							mergedAliasKeySessionIDs[key] = sid
						}
					}
				}
			}
		}
		binding.affinityOnlyAliases = mergedAffinityOnly
		binding.aliasKeySessionIDs = mergedAliasKeySessionIDs
		binding.primaryKeySessionIDs = mergedPrimaryKeySessionIDs
	} else {
		added := binding
		binding = sessionBinding{}
		selectedPreviousAuthID := ""
		for _, previous := range previousGroups {
			if previous.binding.sequence > binding.sequence || (binding.sequence == 0 && binding.sessionID == "" && previous.binding.sessionID != "") {
				binding = previous.binding
				selectedPreviousAuthID = previous.authID
			}
		}
		if selectedPreviousAuthID != "" && selectedPreviousAuthID != authID {
			// Never carry an older credential's provider onto a different bound credential.
			binding.provider = added.provider
		}
		if binding.sessionID == "" && added.sessionID != "" {
			binding.sessionID = added.sessionID
			binding.callerScope = added.callerScope
			if binding.provider == "" {
				binding.provider = added.provider
			}
		}
		if len(added.aliasSessionIDs) > 0 || len(added.aliasKeySessionIDs) > 0 || len(added.primaryKeySessionIDs) > 0 {
			binding = mergeAddedAliasesIntoBinding(binding, added)
		}
	}
	binding = pruneBindingAliasesToKeys(aliases, binding)
	currentModel := sessionAffinityCacheKeyModel(aliases[0])
	currentProtected := currentModel != "" && c.protectModel != nil && c.protectModel(currentModel)
	var stalePeers []sessionEntry
	if binding.provider != "" {
		visited := make(map[string]struct{}, 1+len(binding.aliasSessionIDs))
		queue := make([]string, 0, 1+len(binding.aliasSessionIDs))
		enqueue := func(sid string) {
			if sid == "" {
				return
			}
			if _, seen := visited[sid]; seen {
				return
			}
			visited[sid] = struct{}{}
			queue = append(queue, sid)
		}
		for _, sid := range bindingIdentitySessionIDs(binding) {
			enqueue(sid)
		}
		for head := 0; head < len(queue); head++ {
			sid := queue[head]
			for key := range c.sessionGroups[sid] {
				peer, okPeer := c.groups[key]
				if !okPeer || peer.binding.provider != binding.provider || peer.binding.callerScope != binding.callerScope || !now.Before(peer.expiresAt) || !sessionBindingOwnsIdentity(&peer.binding, sid) {
					continue
				}
				peerModel := ""
				if len(peer.aliases) > 0 {
					peerModel = sessionAffinityCacheKeyModel(peer.aliases[0])
				}
				isolatedProtectedPeer := peerModel != currentModel && (currentProtected || c.isProtectedPeerModel(peer))
				if !isolatedProtectedPeer {
					if peer.crossAccount || (peer.authID != "" && peer.authID != authID) {
						crossAccount = true
					}
					if recordSelection && binding.provider == "antigravity" && peer.authID != authID {
						stalePeers = append(stalePeers, peer)
					}
				}
				for _, peerSID := range bindingIdentitySessionIDs(peer.binding) {
					enqueue(peerSID)
				}
			}
		}
	}
	c.replaceAliasGroupsLocked(authID, now.Add(c.ttl), aliases, binding, crossAccount, previousGroups...)
	if recordSelection && c.releasedHistory != nil {
		for _, sid := range bindingIdentitySessionIDs(binding) {
			c.releasedHistory.delete(sessionHistoryKey(binding.provider, sid, binding.callerScope))
		}
		for _, sid := range binding.primaryKeySessionIDs {
			c.releasedHistory.delete(sessionHistoryKey(binding.provider, sid, binding.callerScope))
		}
	}
	if recordSelection && c.failedOwners != nil {
		for _, sid := range bindingIdentitySessionIDs(binding) {
			c.failedOwners.delete(sessionHistoryKey(binding.provider, sid, binding.callerScope))
		}
		for _, sid := range binding.primaryKeySessionIDs {
			c.failedOwners.delete(sessionHistoryKey(binding.provider, sid, binding.callerScope))
		}
		for _, alias := range aliases {
			c.failedOwners.delete(alias)
		}
	}
	// Preserve verified alias reachability without refreshing sibling TTLs or
	// letting their old credential become eligible again.
	for _, peer := range stalePeers {
		key := peer.aliases[0]
		current, ok := c.groups[key]
		if !ok || current.binding.sequence != peer.binding.sequence || current.authID == authID {
			continue
		}
		current.authID = authID
		current.crossAccount = true
		c.groups[key] = current
		for _, alias := range current.aliases {
			if entry, exists := c.entries[alias]; exists && sameSessionEntryGroup(entry, peer) {
				c.entries[alias] = current
			}
		}
	}
	if crossAccount {
		c.markSessionGroupsCrossAccountLocked(binding, authID, now)
	}
}

func sessionAffinityCacheKeyModel(cacheKey string) string {
	idx := strings.LastIndex(cacheKey, "::")
	if idx < 0 || idx+2 >= len(cacheKey) {
		return ""
	}
	return cacheKey[idx+2:]
}

func sessionAffinityCacheKeyProvider(cacheKey, callerScope string) string {
	rest := cacheKey
	if callerScope != "" {
		prefix := callerScope + "\x00"
		if !strings.HasPrefix(rest, prefix) {
			return ""
		}
		rest = rest[len(prefix):]
	}
	idx := strings.Index(rest, "::")
	if idx <= 0 {
		return ""
	}
	prov := rest[:idx]
	if strings.ContainsRune(prov, '\x00') {
		return ""
	}
	return prov
}

func (c *SessionCache) isProtectedPeerModel(peer sessionEntry) bool {
	if c == nil || c.protectModel == nil || len(peer.aliases) == 0 {
		return false
	}
	if model := sessionAffinityCacheKeyModel(peer.aliases[0]); model != "" {
		return c.protectModel(model)
	}
	return false
}

func (c *SessionCache) markGroupCrossAccountLocked(primaryKey string) {
	group, ok := c.groups[primaryKey]
	if !ok || group.crossAccount {
		return
	}
	group.crossAccount = true
	c.groups[primaryKey] = group
	for _, alias := range group.aliases {
		if current, exists := c.entries[alias]; exists && sameSessionEntryGroup(current, group) {
			c.entries[alias] = group
		}
	}
}

func (c *SessionCache) markSessionIDsCrossAccountForProviderLocked(provider, callerScope, sourceAuthID string, now time.Time, sessionIDs ...string) {
	if len(sessionIDs) == 0 {
		return
	}
	visited := make(map[string]struct{}, len(sessionIDs))
	queue := make([]string, 0, len(sessionIDs))
	enqueue := func(sid string) {
		if sid == "" {
			return
		}
		if _, seen := visited[sid]; seen {
			return
		}
		visited[sid] = struct{}{}
		queue = append(queue, sid)
	}
	for _, sid := range sessionIDs {
		enqueue(sid)
	}
	for head := 0; head < len(queue); head++ {
		sid := queue[head]
		for key := range c.sessionGroups[sid] {
			peer, okPeer := c.groups[key]
			if !okPeer || peer.binding.callerScope != callerScope || !now.Before(peer.expiresAt) || !sessionBindingOwnsIdentity(&peer.binding, sid) {
				continue
			}
			if provider != "" && peer.binding.provider != "" && peer.binding.provider != provider {
				continue
			}
			if sourceAuthID != "" && peer.authID != "" && peer.authID != sourceAuthID && c.isProtectedPeerModel(peer) {
				continue
			}
			c.markGroupCrossAccountLocked(key)
			for _, peerSID := range bindingIdentitySessionIDs(peer.binding) {
				enqueue(peerSID)
			}
		}
	}
}

func (c *SessionCache) markSessionGroupsCrossAccountLocked(binding sessionBinding, sourceAuthID string, now time.Time) {
	c.markSessionIDsCrossAccountForProviderLocked(binding.provider, binding.callerScope, sourceAuthID, now, bindingIdentitySessionIDs(binding)...)
}

// MarkCrossAccount marks the session group(s) referenced by keys—and any live
// peer groups sharing the same logical session IDs—as having crossed distinct
// credentials without refreshing TTL or altering eviction order.
func (c *SessionCache) MarkCrossAccount(keys ...string) {
	if c == nil || len(keys) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()
	for _, key := range keys {
		if key == "" {
			continue
		}
		entry, ok := c.entries[key]
		if !ok || !now.Before(entry.expiresAt) || len(entry.aliases) == 0 {
			continue
		}
		c.markGroupCrossAccountLocked(entry.aliases[0])
		c.markSessionGroupsCrossAccountLocked(entry.binding, entry.authID, now)
	}
}

// MarkSessionCrossAccount marks all live binding groups indexed under any of
// sessionIDs as having crossed distinct credentials without mutating TTL or LRU.
func (c *SessionCache) MarkSessionCrossAccount(sessionIDs ...string) {
	c.MarkSessionCrossAccountForAuth("", sessionIDs...)
}

// MarkSessionCrossAccountForAuth marks live unscoped binding groups indexed
// under any of sessionIDs as having crossed distinct credentials while
// preserving protected per-model bindings still pinned to a different credential.
func (c *SessionCache) MarkSessionCrossAccountForAuth(sourceAuthID string, sessionIDs ...string) {
	c.MarkSessionCrossAccountForScopeAndAuth("", sourceAuthID, sessionIDs...)
}

// MarkSessionCrossAccountForScopeAndAuth marks live binding groups in
// callerScope indexed under any of sessionIDs as having crossed distinct
// credentials while preserving protected per-model bindings still pinned to a
// different credential.
func (c *SessionCache) MarkSessionCrossAccountForScopeAndAuth(callerScope, sourceAuthID string, sessionIDs ...string) {
	if c == nil || len(sessionIDs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	c.markSessionIDsCrossAccountForProviderLocked("", callerScope, sourceAuthID, c.now(), sessionIDs...)
}

func (c *SessionCache) replaceAliasGroupsLocked(authID string, expiresAt time.Time, aliases []string, binding sessionBinding, crossAccount bool, previousGroups ...sessionEntry) {
	for _, previous := range previousGroups {
		c.removeAliasGroupLocked(previous)
	}
	if len(aliases) == 0 {
		return
	}
	primaryKey := aliases[0]
	if existing, ok := c.groups[primaryKey]; ok {
		c.removeAliasGroupLocked(existing)
	}
	bindingCopy := pruneBindingAliasesToKeys(aliases, binding)
	entry := sessionEntry{authID: authID, expiresAt: expiresAt, aliases: append([]string(nil), aliases...), binding: bindingCopy, crossAccount: crossAccount}
	c.groups[primaryKey] = entry
	if bindingCopy.sequence != 0 {
		for _, sid := range bindingIdentitySessionIDs(bindingCopy) {
			if c.sessionGroups[sid] == nil {
				c.sessionGroups[sid] = make(map[string]struct{})
			}
			c.sessionGroups[sid][primaryKey] = struct{}{}
		}
		for sid := range bindingCopy.affinityOnlyAliases {
			if c.affinityAliasGroups[sid] == nil {
				c.affinityAliasGroups[sid] = make(map[string]struct{})
			}
			c.affinityAliasGroups[sid][primaryKey] = struct{}{}
		}
	}
	for _, alias := range aliases {
		c.entries[alias] = entry
	}
	c.evictionElements[primaryKey] = c.evictionOrder.PushBack(primaryKey)
	if c.maxEntries > 0 && len(c.entries) > c.maxEntries {
		c.evictExcessLocked()
	}
}

func (c *SessionCache) evictExcessLocked() {
	for len(c.entries) > c.maxEntries {
		oldest := c.evictionOrder.Front()
		if oldest == nil {
			break
		}
		primaryKey, _ := oldest.Value.(string)
		group, ok := c.groups[primaryKey]
		if !ok {
			c.evictionOrder.Remove(oldest)
			delete(c.evictionElements, primaryKey)
			continue
		}
		c.removeAliasGroupLocked(group)
	}
}

func (c *SessionCache) removeAliasGroupLocked(entry sessionEntry) {
	if len(entry.aliases) == 0 {
		return
	}
	primaryKey := entry.aliases[0]
	if currentGroup, ok := c.groups[primaryKey]; ok && sameSessionEntryGroup(currentGroup, entry) {
		delete(c.groups, primaryKey)
		for _, sid := range bindingIdentitySessionIDs(currentGroup.binding) {
			if groups := c.sessionGroups[sid]; groups != nil {
				delete(groups, primaryKey)
				if len(groups) == 0 {
					delete(c.sessionGroups, sid)
				}
			}
		}
		for sid := range currentGroup.binding.affinityOnlyAliases {
			if groups := c.affinityAliasGroups[sid]; groups != nil {
				delete(groups, primaryKey)
				if len(groups) == 0 {
					delete(c.affinityAliasGroups, sid)
				}
			}
		}
		if elem, ok := c.evictionElements[primaryKey]; ok {
			c.evictionOrder.Remove(elem)
			delete(c.evictionElements, primaryKey)
		}
	}
	for _, alias := range entry.aliases {
		current, ok := c.entries[alias]
		if !ok || current.authID != entry.authID || !current.expiresAt.Equal(entry.expiresAt) ||
			!equalSessionAliases(current.aliases, entry.aliases) {
			continue
		}
		delete(c.entries, alias)
	}
}

func sameSessionEntryGroup(left, right sessionEntry) bool {
	return left.authID == right.authID && left.expiresAt.Equal(right.expiresAt) &&
		equalSessionAliases(left.aliases, right.aliases)
}

func compactBindingAliasSessionIDs(sessionID string, aliasSessionIDs []string) []string {
	if len(aliasSessionIDs) == 0 {
		return nil
	}
	compacted := make([]string, 0, min(len(aliasSessionIDs), maxStableSessionAliases))
	seen := make(map[string]struct{}, cap(compacted))
	for _, alias := range aliasSessionIDs {
		if alias == "" || alias == sessionID {
			continue
		}
		if _, dup := seen[alias]; dup {
			continue
		}
		seen[alias] = struct{}{}
		compacted = append(compacted, alias)
		if len(compacted) >= maxStableSessionAliases {
			break
		}
	}
	if len(compacted) == 0 {
		return nil
	}
	return compacted
}

func compactSessionAliases(aliases []string) []string {
	return compactSessionAliasesWith(aliases, isLocalPromptCacheSessionAlias)
}

func compactHomeSessionAliases(aliases []string) []string {
	return compactSessionAliasesWith(aliases, func(alias string) bool {
		return strings.HasPrefix(alias, "pck:")
	})
}

func compactSessionAliasesWith(aliases []string, isPromptCacheAlias func(string) bool) []string {
	compacted := make([]string, 0, len(aliases))
	hasPromptCacheKey := false
	stableAliases := 0
	for _, alias := range aliases {
		if isPromptCacheAlias(alias) {
			if hasPromptCacheKey {
				continue
			}
			hasPromptCacheKey = true
		} else {
			if stableAliases >= maxStableSessionAliases {
				continue
			}
			stableAliases++
		}
		compacted = append(compacted, alias)
	}
	return compacted
}

func isLocalPromptCacheSessionAlias(alias string) bool {
	if strings.HasPrefix(alias, "pck:") {
		return true
	}
	_, sessionAndModel, ok := strings.Cut(alias, "::")
	return ok && strings.HasPrefix(sessionAndModel, "pck:")
}

func equalSessionAliases(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func mergeSessionAliases(existing []string, candidates ...string) []string {
	aliases := make([]string, 0, len(existing)+len(candidates))
	seen := make(map[string]struct{}, cap(aliases))
	add := func(alias string) {
		if alias == "" {
			return
		}
		if _, ok := seen[alias]; ok {
			return
		}
		seen[alias] = struct{}{}
		aliases = append(aliases, alias)
	}
	for _, alias := range existing {
		add(alias)
	}
	for _, alias := range candidates {
		add(alias)
	}
	return aliases
}

func sessionBindingCallerScope(scopes []string) string {
	if len(scopes) == 0 {
		return ""
	}
	return scopes[0]
}

// latestSessionAuth observes the newest live selection on the requested real providers.
// It does not refresh TTL or eviction order and visits only this session's groups.
func (c *SessionCache) latestSessionAuth(sessionID string, providers map[string]struct{}, callerScopes ...string) string {
	authID, _ := c.latestSessionAuthWithState(sessionID, providers, callerScopes...)
	return authID
}

// latestSessionAuthWithState observes the newest live selection on the requested
// real providers along with whether the session has cross-account history.
// It does not refresh TTL or eviction order.
func (c *SessionCache) latestSessionAuthWithState(sessionID string, providers map[string]struct{}, callerScopes ...string) (string, bool) {
	_, _, authID, crossAccount, _ := c.latestSessionBindingWithState(sessionID, providers, callerScopes...)
	return authID, crossAccount
}

// latestSessionBindingWithState observes the newest live selection on the requested
// real providers, returning the canonical session ID, verified alias session IDs,
// and bound auth ID from the same verified cache group without refreshing TTL or
// eviction order.
func (c *SessionCache) latestSessionBindingWithState(sessionID string, providers map[string]struct{}, callerScopes ...string) (string, []string, string, bool, bool) {
	canonical, aliasIDs, authID, _, crossAccount, ok := c.latestSessionBindingWithProvider(sessionID, providers, callerScopes...)
	return canonical, aliasIDs, authID, crossAccount, ok
}

func (c *SessionCache) latestSessionBindingWithProvider(sessionID string, providers map[string]struct{}, callerScopes ...string) (string, []string, string, string, bool, bool) {
	if c == nil || sessionID == "" || len(providers) == 0 {
		return "", nil, "", "", false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.latestSessionBindingWithProviderLocked(sessionID, providers, sessionBindingCallerScope(callerScopes), c.now())
}

func (c *SessionCache) latestSessionBindingWithProviderLocked(sessionID string, providers map[string]struct{}, callerScope string, now time.Time) (string, []string, string, string, bool, bool) {
	if c == nil || sessionID == "" || len(providers) == 0 || len(c.sessionGroups[sessionID]) == 0 {
		return "", nil, "", "", false, false
	}
	var latest sessionEntry
	crossAccount := false
	firstAuthID := ""
	visited := map[string]struct{}{sessionID: {}}
	queue := []string{sessionID}
	visitedKeys := make(map[string]struct{})
	enqueue := func(sid string) {
		if sid == "" {
			return
		}
		if _, seen := visited[sid]; seen {
			return
		}
		visited[sid] = struct{}{}
		queue = append(queue, sid)
	}
	for head := 0; head < len(queue); head++ {
		sid := queue[head]
		for key := range c.sessionGroups[sid] {
			if _, seenKey := visitedKeys[key]; seenKey {
				continue
			}
			entry, okEntry := c.groups[key]
			if !okEntry {
				continue
			}
			if _, ok := providers[entry.binding.provider]; !ok || entry.binding.callerScope != callerScope || !now.Before(entry.expiresAt) || !sessionBindingOwnsIdentity(&entry.binding, sid) {
				continue
			}
			visitedKeys[key] = struct{}{}
			if entry.crossAccount {
				crossAccount = true
			}
			if firstAuthID == "" {
				firstAuthID = entry.authID
			} else if entry.authID != firstAuthID {
				crossAccount = true
			}
			if entry.binding.sequence > latest.binding.sequence {
				latest = entry
			}
			for _, peerSID := range bindingIdentitySessionIDs(entry.binding) {
				enqueue(peerSID)
			}
		}
	}
	if latest.authID == "" {
		return "", nil, "", "", false, false
	}
	canonical := latest.binding.sessionID
	if canonical == "" {
		canonical = sessionID
	}
	var aliasIDs []string
	if len(latest.binding.aliasSessionIDs) > 0 {
		aliasIDs = append([]string(nil), latest.binding.aliasSessionIDs...)
	}
	return canonical, aliasIDs, latest.authID, latest.binding.provider, crossAccount, true
}

// latestParentAffinityAuth observes the newest live auth ID for parentSessionID
// across the requested real providers, checking identity-owned sessionGroups
// first and falling back to affinityAliasGroups (e.g., an explicit-header parent
// carrying a body cascade_id). It returns ONLY the parent auth ID without
// refreshing TTL, altering eviction order, or exposing/propagating crossAccount.
func (c *SessionCache) latestParentAffinityAuth(parentSessionID string, providers map[string]struct{}, callerScopes ...string) string {
	if c == nil || parentSessionID == "" || len(providers) == 0 {
		return ""
	}
	if authID := c.latestSessionAuth(parentSessionID, providers, callerScopes...); authID != "" {
		return authID
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := c.now()
	var latest sessionEntry
	for key := range c.affinityAliasGroups[parentSessionID] {
		entry, okEntry := c.groups[key]
		if !okEntry {
			continue
		}
		if _, ok := providers[entry.binding.provider]; !ok || entry.binding.callerScope != sessionBindingCallerScope(callerScopes) || !now.Before(entry.expiresAt) {
			continue
		}
		if _, okAlias := entry.binding.affinityOnlyAliases[parentSessionID]; !okAlias {
			continue
		}
		if entry.binding.sequence > latest.binding.sequence {
			latest = entry
		}
	}
	return latest.authID
}

// Touch refreshes the expiration for a session binding if it currently matches expectedAuthID.
func (c *SessionCache) Touch(sessionID, expectedAuthID string) bool {
	_, _, _, _, _, ok := c.touchWithDetails(sessionID, expectedAuthID)
	return ok
}

func (c *SessionCache) touchWithDetails(sessionID, expectedAuthID string) (observedAt, expiresAt time.Time, epoch uint64, crossAccount bool, identitySessionIDs []string, ok bool) {
	if c == nil || sessionID == "" || expectedAuthID == "" {
		return time.Time{}, time.Time{}, 0, false, nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()
	entry, exists := c.entries[sessionID]
	if !exists || entry.authID != expectedAuthID || !now.Before(entry.expiresAt) {
		return time.Time{}, time.Time{}, 0, false, nil, false
	}
	expires := now.Add(c.ttl)
	aliases := compactSessionAliases(mergeSessionAliases([]string{sessionID}, entry.aliases...))
	c.replaceAliasGroupsLocked(expectedAuthID, expires, aliases, entry.binding, entry.crossAccount, entry)
	return now, expires, c.invalidationEpoch, entry.crossAccount, bindingIdentitySessionIDs(entry.binding), true
}

// CompareAndDelete removes the session binding only if it is currently bound to expectedAuthID.
func (c *SessionCache) CompareAndDelete(sessionID, expectedAuthID string) bool {
	if c == nil || sessionID == "" || expectedAuthID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	entry, ok := c.entries[sessionID]
	if !ok || entry.authID != expectedAuthID {
		return false
	}
	surviving := make([]string, 0, len(entry.aliases))
	for _, alias := range entry.aliases {
		if alias != sessionID {
			surviving = append(surviving, alias)
		}
	}
	c.recordFailedOwnerLocked(entry, sessionID, surviving)
	c.removeAliasGroupLocked(entry)
	if len(surviving) > 0 {
		survivingBinding := removeDeletedKeyFromBinding(entry.binding, sessionID, surviving)
		c.replaceAliasGroupsLocked(entry.authID, entry.expiresAt, surviving, survivingBinding, entry.crossAccount)
	}
	return true
}

// Invalidate removes a specific session binding without allowing another alias
// in the same group to recreate it on its next refresh.
func (c *SessionCache) Invalidate(sessionID string) {
	if c == nil || sessionID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	entry, ok := c.entries[sessionID]
	if !ok {
		return
	}
	c.removeAliasGroupLocked(entry)

	surviving := make([]string, 0, len(entry.aliases))
	for _, alias := range entry.aliases {
		if alias != sessionID {
			surviving = append(surviving, alias)
		}
	}
	if len(surviving) > 0 {
		survivingBinding := removeDeletedKeyFromBinding(entry.binding, sessionID, surviving)
		c.replaceAliasGroupsLocked(entry.authID, entry.expiresAt, surviving, survivingBinding, entry.crossAccount)
	}
}

// InvalidateAuth removes all sessions bound to a specific auth ID.
// Used when an auth becomes unavailable.
func (c *SessionCache) InvalidateAuth(authID string) {
	_ = c.InvalidateAuthCount(authID)
}

func sessionHistoryKey(provider, sessionID, callerScope string) string {
	if sessionID == "" {
		return ""
	}
	return callerScope + "\x00" + provider + "\x00" + sessionID
}

func (c *SessionCache) failedOwnerExpiryLocked(group sessionEntry, now time.Time) (time.Time, bool) {
	expiresAt := group.expiresAt
	if expiresAt.IsZero() && c.ttl > 0 {
		expiresAt = now.Add(c.ttl)
	}
	if !expiresAt.IsZero() && !now.Before(expiresAt) {
		return time.Time{}, false
	}
	return expiresAt, true
}

func failedGroupIdentitySessionIDs(binding sessionBinding) []string {
	ids := bindingIdentitySessionIDs(binding)
	if len(binding.primaryKeySessionIDs) == 0 {
		return dedupeSessionIDs(ids)
	}
	out := make([]string, 0, len(ids)+len(binding.primaryKeySessionIDs))
	out = append(out, ids...)
	for _, sid := range binding.primaryKeySessionIDs {
		out = append(out, sid)
	}
	return dedupeSessionIDs(out)
}

func untypedCacheKeySessionIDs(cacheKey string) []string {
	if cacheKey == "" {
		return nil
	}
	out := []string{cacheKey}
	firstSep := strings.Index(cacheKey, "::")
	if firstSep < 0 {
		return out
	}
	rest := cacheKey[firstSep+2:]
	lastSep := strings.LastIndex(rest, "::")
	if lastSep < 0 {
		return out
	}
	if sid := rest[:lastSep]; sid != "" && sid != cacheKey {
		out = append(out, sid)
	}
	return out
}

func failedAliasSessionIDs(group sessionEntry, identities []string, key string) []string {
	if aliasSID := group.binding.aliasKeySessionIDs[key]; aliasSID != "" {
		out := make([]string, 0, len(identities)+1)
		out = append(out, identities...)
		out = append(out, aliasSID)
		return out
	}
	if len(identities) > 0 {
		return identities
	}
	return untypedCacheKeySessionIDs(key)
}

func (c *SessionCache) recordFailedOwnerLocked(group sessionEntry, deletedKey string, surviving []string) {
	if c == nil || c.failedOwners == nil || group.authID == "" {
		return
	}
	expiresAt, ok := c.failedOwnerExpiryLocked(group, c.now())
	if !ok {
		return
	}
	identities := failedGroupIdentitySessionIDs(group.binding)
	c.failedOwners.recordFailedOwner(deletedKey, group.authID, group.binding.provider, group.binding.callerScope, false, expiresAt, failedAliasSessionIDs(group, identities, deletedKey))
	if len(surviving) == 0 {
		for _, sid := range identities {
			c.failedOwners.recordFailedOwner(sessionHistoryKey(group.binding.provider, sid, group.binding.callerScope), group.authID, group.binding.provider, group.binding.callerScope, false, expiresAt, identities)
		}
		return
	}
	if sid := group.binding.primaryKeySessionIDs[deletedKey]; sid != "" {
		c.failedOwners.recordFailedOwner(sessionHistoryKey(group.binding.provider, sid, group.binding.callerScope), group.authID, group.binding.provider, group.binding.callerScope, false, expiresAt, identities)
	}
	if deletedSID := group.binding.aliasKeySessionIDs[deletedKey]; deletedSID != "" {
		for _, key := range surviving {
			if group.binding.aliasKeySessionIDs[key] == deletedSID {
				return
			}
		}
		c.failedOwners.recordFailedOwner(sessionHistoryKey(group.binding.provider, deletedSID, group.binding.callerScope), group.authID, group.binding.provider, group.binding.callerScope, false, expiresAt, failedAliasSessionIDs(group, identities, deletedKey))
	}
}

func (c *SessionCache) failedSessionOwner(providers []string, sessionIDs []string, cacheKeys []string, callerScopes ...string) string {
	if c == nil || (len(sessionIDs) == 0 && len(cacheKeys) == 0) {
		return ""
	}
	now := c.now()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.failedOwners == nil {
		return ""
	}
	scope := sessionBindingCallerScope(callerScopes)
	for _, sid := range sessionIDs {
		if sid == "" {
			continue
		}
		for _, provider := range providers {
			if authID, _, ok := c.failedOwners.getAt(sessionHistoryKey(provider, sid, scope), now); ok && authID != "" {
				return authID
			}
		}
		if authID, _, ok := c.failedOwners.getAt(sessionHistoryKey("", sid, scope), now); ok && authID != "" {
			return authID
		}
	}
	for _, key := range cacheKeys {
		if authID, _, ok := c.failedOwners.getAt(key, now); ok && authID != "" {
			return authID
		}
	}
	return ""
}

func (c *SessionCache) recordFailedGroupOwnerLocked(group sessionEntry) {
	if c == nil || c.failedOwners == nil || group.authID == "" {
		return
	}
	expiresAt, ok := c.failedOwnerExpiryLocked(group, c.now())
	if !ok {
		return
	}
	identities := failedGroupIdentitySessionIDs(group.binding)
	for _, sid := range identities {
		c.failedOwners.recordFailedOwner(sessionHistoryKey(group.binding.provider, sid, group.binding.callerScope), group.authID, group.binding.provider, group.binding.callerScope, false, expiresAt, identities)
	}
	for _, alias := range group.aliases {
		c.failedOwners.recordFailedOwner(alias, group.authID, group.binding.provider, group.binding.callerScope, false, expiresAt, failedAliasSessionIDs(group, identities, alias))
	}
}

func (c *SessionCache) deleteFailedGroupOwnerLocked(group sessionEntry) {
	if c == nil || c.failedOwners == nil {
		return
	}
	for _, sid := range bindingIdentitySessionIDs(group.binding) {
		c.failedOwners.delete(sessionHistoryKey(group.binding.provider, sid, group.binding.callerScope))
	}
	for _, sid := range group.binding.primaryKeySessionIDs {
		c.failedOwners.delete(sessionHistoryKey(group.binding.provider, sid, group.binding.callerScope))
	}
	for _, alias := range group.aliases {
		c.failedOwners.delete(alias)
	}
}

func (c *SessionCache) recordReleasedGroupHistoryLocked(group sessionEntry) {
	if c == nil || c.releasedHistory == nil || group.authID == "" {
		return
	}
	for _, sid := range bindingIdentitySessionIDs(group.binding) {
		c.releasedHistory.record(sessionHistoryKey(group.binding.provider, sid, group.binding.callerScope), group.authID, group.crossAccount)
	}
	for _, sid := range group.binding.primaryKeySessionIDs {
		c.releasedHistory.record(sessionHistoryKey(group.binding.provider, sid, group.binding.callerScope), group.authID, group.crossAccount)
	}
}

func (c *SessionCache) releasedSessionHistory(providers []string, sessionIDs []string, callerScopes ...string) (string, bool, bool) {
	if c == nil || len(sessionIDs) == 0 {
		return "", false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.releasedHistory == nil {
		return "", false, false
	}
	var prevAuthID string
	crossAccount := false
	found := false
	check := func(provider, sid string) {
		if sid == "" {
			return
		}
		authID, xa, ok := c.releasedHistory.get(sessionHistoryKey(provider, sid, sessionBindingCallerScope(callerScopes)))
		if !ok {
			return
		}
		found = true
		if xa {
			crossAccount = true
		}
		if prevAuthID == "" {
			prevAuthID = authID
		} else if authID != "" && authID != prevAuthID {
			crossAccount = true
		}
	}
	for _, sid := range sessionIDs {
		for _, provider := range providers {
			check(provider, sid)
		}
		check("", sid)
	}
	return prevAuthID, crossAccount, found
}

// InvalidateAuthCount removes all session groups bound to authID, advances the
// invalidation epoch so older in-flight selections cannot recreate them, and
// returns the number of removed groups.
func (c *SessionCache) InvalidateAuthCount(authID string) int {
	if c == nil || authID == "" {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	removed := 0
	for _, group := range c.groups {
		if group.authID == authID {
			c.recordFailedGroupOwnerLocked(group)
			c.recordReleasedGroupHistoryLocked(group)
			c.removeAliasGroupLocked(group)
			removed++
		}
	}
	c.invalidationEpoch++
	c.releasedAuths.record(authID, c.invalidationEpoch)
	c.releasedUnprotectedAuths.clear(authID)
	return removed
}

// InvalidateAuthUnprotectedCount removes session groups bound to authID except
// those protected by shouldKeep. When shouldKeep is nil, it delegates to
// InvalidateAuthCount so auth-level release protection is also recorded.
func (c *SessionCache) InvalidateAuthUnprotectedCount(authID string, shouldKeep func(model string) bool) int {
	if c == nil || authID == "" {
		return 0
	}
	if shouldKeep == nil {
		return c.InvalidateAuthCount(authID)
	}
	return c.invalidateAuthUnprotectedLockedHelper(authID, nil, shouldKeep)
}

func (c *SessionCache) invalidateAuthUnprotectedWithModels(authID string, excludedModels map[string]struct{}) int {
	if c == nil || authID == "" {
		return 0
	}
	if len(excludedModels) == 0 {
		return c.InvalidateAuthCount(authID)
	}
	return c.invalidateAuthUnprotectedLockedHelper(authID, excludedModels, nil)
}

func (c *SessionCache) invalidateAuthUnprotectedLockedHelper(authID string, excludedModels map[string]struct{}, shouldKeep func(model string) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	removed := 0
	for _, group := range c.groups {
		if group.authID != authID {
			continue
		}
		keep := false
		for _, alias := range group.aliases {
			model := sessionAffinityCacheKeyModel(alias)
			if model == "" {
				continue
			}
			if shouldKeep != nil {
				if shouldKeep(model) {
					keep = true
					break
				}
				continue
			}
			if key := canonicalModelLookupKey(model); key != "" {
				if _, ok := excludedModels[key]; ok {
					keep = true
					break
				}
			}
		}
		if keep {
			continue
		}
		c.recordFailedGroupOwnerLocked(group)
		c.recordReleasedGroupHistoryLocked(group)
		c.removeAliasGroupLocked(group)
		removed++
	}
	c.invalidationEpoch++
	c.releasedUnprotectedAuths.record(authID, c.invalidationEpoch, excludedModels, shouldKeep)
	return removed
}

// untypedCacheKeyMatchesAnySessionID is only used for legacy entries written
// without sessionBinding metadata (where group.binding.sessionID is empty).
func untypedCacheKeyMatchesAnySessionID(cacheKey string, targets map[string]struct{}) bool {
	if cacheKey == "" || len(targets) == 0 {
		return false
	}
	if _, ok := targets[cacheKey]; ok {
		return true
	}
	firstSep := strings.Index(cacheKey, "::")
	if firstSep < 0 {
		return false
	}
	rest := cacheKey[firstSep+2:]
	lastSep := strings.LastIndex(rest, "::")
	if lastSep < 0 {
		return false
	}
	_, ok := targets[rest[:lastSep]]
	return ok
}

// InvalidateSessions removes every session binding group owned by any session ID
// in sessionIDs, records the release epoch for each candidate ID to guard against
// stale concurrent binds, and returns the number of removed bindings.
func (c *SessionCache) InvalidateSessions(sessionIDs []string) int {
	removed, _ := c.invalidateSessionsWithVerified(sessionIDs)
	return removed
}

func (c *SessionCache) invalidateSessionsWithVerified(sessionIDs []string) (int, []string) {
	if c == nil || len(sessionIDs) == 0 {
		return 0, nil
	}
	targets := make(map[string]struct{}, len(sessionIDs))
	for _, rawID := range sessionIDs {
		sid := strings.TrimSpace(rawID)
		if sid != "" {
			targets[sid] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return 0, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()

	c.invalidationEpoch++
	epoch := c.invalidationEpoch
	for sid := range targets {
		c.releasedSessions.record(sid, epoch)
	}

	groupsSnapshot := make([]sessionEntry, 0, len(c.groups))
	for _, group := range c.groups {
		groupsSnapshot = append(groupsSnapshot, group)
	}

	// Expand only verified identities linked in a caller/provider namespace.
	// Affinity-only aliases are still detached, never promoted into release targets.
	type scopedIdentity struct{ provider, caller, id string }
	var queue []scopedIdentity
	verified := make(map[scopedIdentity]struct{})
	addVerified := func(binding sessionBinding, sid string) {
		scope := scopedIdentity{binding.provider, binding.callerScope, sid}
		if _, ok := verified[scope]; ok || sid == "" {
			return
		}
		verified[scope] = struct{}{}
		queue = append(queue, scope)
		c.releasedSessions.record(sessionHistoryKey(scope.provider, sid, scope.caller), epoch)
	}
	for _, group := range groupsSnapshot {
		for _, sid := range bindingIdentitySessionIDs(group.binding) {
			if _, ok := targets[sid]; ok {
				addVerified(group.binding, sid)
			}
		}
		for _, sid := range group.binding.primaryKeySessionIDs {
			if _, ok := targets[sid]; ok {
				for _, owned := range bindingIdentitySessionIDs(group.binding) {
					addVerified(group.binding, owned)
				}
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		scope := queue[head]
		for key := range c.sessionGroups[scope.id] {
			group := c.groups[key]
			if group.binding.provider != scope.provider || group.binding.callerScope != scope.caller {
				continue
			}
			for _, sid := range bindingIdentitySessionIDs(group.binding) {
				addVerified(group.binding, sid)
			}
		}
	}
	removed := 0
	releasedBindingSeen := make(map[string]struct{})
	var releasedBindingKeys []string
	for _, group := range groupsSnapshot {
		removeWholeGroup := false
		var matchedAffinityOnlyKeys []string

		if group.binding.sessionID != "" {
			if _, ok := targets[group.binding.sessionID]; ok {
				removeWholeGroup = true
			}
			if !removeWholeGroup {
				for _, sid := range bindingIdentitySessionIDs(group.binding) {
					if _, ok := verified[scopedIdentity{group.binding.provider, group.binding.callerScope, sid}]; ok {
						removeWholeGroup = true
						break
					}
				}
			}
			if !removeWholeGroup {
				for _, sid := range group.binding.primaryKeySessionIDs {
					if _, ok := targets[sid]; ok {
						removeWholeGroup = true
						break
					}
				}
			}
			if !removeWholeGroup {
				for aliasKey, aliasSID := range group.binding.aliasKeySessionIDs {
					if _, ok := targets[aliasSID]; !ok {
						continue
					}
					if isBindingAffinityOnlyAlias(&group.binding, aliasSID) {
						matchedAffinityOnlyKeys = append(matchedAffinityOnlyKeys, aliasKey)
					} else {
						removeWholeGroup = true
						break
					}
				}
			}
		} else {
			for _, aliasKey := range group.aliases {
				if untypedCacheKeyMatchesAnySessionID(aliasKey, targets) {
					removeWholeGroup = true
					break
				}
			}
		}

		if removeWholeGroup {
			if group.binding.sessionID != "" && len(group.aliases) > 0 {
				identities := bindingIdentitySessionIDs(group.binding)
				for _, aliasKey := range group.aliases {
					modelKey := sessionAffinityCacheKeyModel(aliasKey)
					routeProvider := sessionAffinityCacheKeyProvider(aliasKey, group.binding.callerScope)
					if routeProvider == "" {
						routeProvider = group.binding.provider
					}
					for _, sid := range identities {
						bk := ExplicitSessionBindingKey(group.binding.callerScope, routeProvider, modelKey, sid)
						if bk == "" {
							continue
						}
						if _, exists := releasedBindingSeen[bk]; exists {
							continue
						}
						releasedBindingSeen[bk] = struct{}{}
						releasedBindingKeys = append(releasedBindingKeys, bk)
					}
				}
			}
			c.deleteFailedGroupOwnerLocked(group)
			c.recordReleasedGroupHistoryLocked(group)
			c.removeAliasGroupLocked(group)
			removed++
			continue
		}

		if len(matchedAffinityOnlyKeys) > 0 {
			dropKeys := make(map[string]struct{}, len(matchedAffinityOnlyKeys))
			for _, key := range matchedAffinityOnlyKeys {
				dropKeys[key] = struct{}{}
				if c.failedOwners != nil {
					c.failedOwners.delete(key)
				}
			}
			c.removeAliasGroupLocked(group)
			surviving := make([]string, 0, len(group.aliases))
			for _, aliasKey := range group.aliases {
				if _, drop := dropKeys[aliasKey]; !drop {
					surviving = append(surviving, aliasKey)
				}
			}
			if len(surviving) > 0 {
				survivingBinding := group.binding
				for _, key := range matchedAffinityOnlyKeys {
					survivingBinding = removeDeletedKeyFromBinding(survivingBinding, key, surviving)
				}
				c.replaceAliasGroupsLocked(group.authID, group.expiresAt, surviving, survivingBinding, group.crossAccount)
			}
			removed++
		}
	}
	if c.failedOwners != nil {
		for sid := range targets {
			c.failedOwners.deleteBySessionID(sid)
		}
		for scope := range verified {
			c.failedOwners.deleteByScopedSessionID(scope.provider, scope.caller, scope.id)
		}
	}
	return removed, releasedBindingKeys
}

// Stop terminates the background cleanup goroutine.
func (c *SessionCache) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		if c.stopCh != nil {
			close(c.stopCh)
		}
	})
}

func (c *SessionCache) cleanupLoop() {
	interval := c.ttl / 2
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.cleanup()
		}
	}
}

// Len returns the current count of tracked session aliases.
func (c *SessionCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

func (c *SessionCache) cleanup() {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	for _, group := range c.groups {
		if !now.Before(group.expiresAt) {
			c.removeAliasGroupLocked(group)
		}
	}
	c.failedOwners.pruneExpired(now)
}

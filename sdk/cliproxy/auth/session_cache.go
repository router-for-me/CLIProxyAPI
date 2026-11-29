package auth

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

const (
	maxStableSessionAliases  = 64
	defaultMaxSessionEntries = 65536
)

// sessionBinding records selection order independently of TTL refreshes and eviction order.
type sessionBinding struct {
	sessionID       string
	aliasSessionIDs []string
	provider        string
	sequence        uint64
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
	mu               sync.RWMutex
	entries          map[string]sessionEntry
	groups           map[string]sessionEntry
	evictionOrder    *list.List
	evictionElements map[string]*list.Element
	maxEntries       int
	ttl              time.Duration
	nowFunc          func() time.Time
	stopCh           chan struct{}
	stopOnce         sync.Once
	sessionGroups    map[string]map[string]struct{}
	bindingSequence  uint64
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
	if c == nil || sessionID == "" {
		return "", false, false
	}
	c.mu.RLock()
	now := c.now()
	entry, ok := c.entries[sessionID]
	if ok && now.Before(entry.expiresAt) {
		c.mu.RUnlock()
		return entry.authID, entry.crossAccount, true
	}
	c.mu.RUnlock()
	if !ok {
		return "", false, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	entry, ok = c.entries[sessionID]
	if !ok {
		return "", false, false
	}
	if c.now().Before(entry.expiresAt) {
		return entry.authID, entry.crossAccount, true
	}
	c.removeAliasGroupLocked(entry)
	return "", false, false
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
	if c == nil || sessionID == "" {
		return "", false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	entry, ok := c.entries[sessionID]
	if !ok {
		return "", false, false
	}
	now := c.now()
	if !now.Before(entry.expiresAt) {
		c.removeAliasGroupLocked(entry)
		return "", false, false
	}

	aliases := compactSessionAliases(mergeSessionAliases([]string{sessionID}, entry.aliases...))
	c.replaceAliasGroupsLocked(entry.authID, now.Add(c.ttl), aliases, entry.binding, entry.crossAccount, entry)
	return entry.authID, entry.crossAccount, true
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

func (c *SessionCache) setAliasesWithCrossAccount(authID string, crossAccount bool, sessionIDs ...string) {
	c.setAliases(authID, sessionBinding{}, crossAccount, sessionIDs...)
}

func bindingSessionIDs(binding sessionBinding) []string {
	if binding.sessionID == "" && len(binding.aliasSessionIDs) == 0 {
		return nil
	}
	return mergeSessionAliases([]string{binding.sessionID}, binding.aliasSessionIDs...)
}

func (c *SessionCache) setAliases(authID string, binding sessionBinding, crossAccount bool, sessionIDs ...string) {
	if c == nil || authID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()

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
	if binding.sessionID != "" && binding.provider != "" {
		c.bindingSequence++
		binding.sequence = c.bindingSequence
		// Preserve existing alias session IDs from prior groups of the same logical session,
		// capping at maxStableSessionAliases so oldest aliases are evicted from sessionGroups.
		for _, previous := range previousGroups {
			if previous.binding.sessionID == binding.sessionID && len(previous.binding.aliasSessionIDs) > 0 {
				binding.aliasSessionIDs = mergeSessionAliases(binding.aliasSessionIDs, previous.binding.aliasSessionIDs...)
			}
		}
		binding.aliasSessionIDs = compactBindingAliasSessionIDs(binding.sessionID, binding.aliasSessionIDs)
	} else {
		for _, previous := range previousGroups {
			if previous.binding.sequence > binding.sequence {
				binding = previous.binding
			}
		}
	}
	if binding.provider != "" {
		for _, sid := range bindingSessionIDs(binding) {
			for key := range c.sessionGroups[sid] {
				peer, okPeer := c.groups[key]
				if !okPeer || peer.binding.provider != binding.provider || !now.Before(peer.expiresAt) {
					continue
				}
				if peer.crossAccount || (peer.authID != "" && peer.authID != authID) {
					crossAccount = true
				}
			}
		}
	}
	c.replaceAliasGroupsLocked(authID, now.Add(c.ttl), aliases, binding, crossAccount, previousGroups...)
	if crossAccount {
		c.markSessionGroupsCrossAccountLocked(binding, now)
	}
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

func (c *SessionCache) markSessionGroupsCrossAccountLocked(binding sessionBinding, now time.Time) {
	for _, sid := range bindingSessionIDs(binding) {
		for key := range c.sessionGroups[sid] {
			peer, okPeer := c.groups[key]
			if !okPeer || !now.Before(peer.expiresAt) {
				continue
			}
			if binding.provider != "" && peer.binding.provider != "" && peer.binding.provider != binding.provider {
				continue
			}
			c.markGroupCrossAccountLocked(key)
		}
	}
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
		c.markSessionGroupsCrossAccountLocked(entry.binding, now)
	}
}

// MarkSessionCrossAccount marks all live binding groups indexed under any of
// sessionIDs as having crossed distinct credentials without mutating TTL or LRU.
func (c *SessionCache) MarkSessionCrossAccount(sessionIDs ...string) {
	if c == nil || len(sessionIDs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()
	for _, sid := range sessionIDs {
		if sid == "" {
			continue
		}
		for key := range c.sessionGroups[sid] {
			peer, okPeer := c.groups[key]
			if !okPeer || !now.Before(peer.expiresAt) {
				continue
			}
			c.markGroupCrossAccountLocked(key)
		}
	}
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
	bindingCopy := binding
	if len(binding.aliasSessionIDs) > 0 {
		bindingCopy.aliasSessionIDs = compactBindingAliasSessionIDs(binding.sessionID, binding.aliasSessionIDs)
	}
	entry := sessionEntry{authID: authID, expiresAt: expiresAt, aliases: append([]string(nil), aliases...), binding: bindingCopy, crossAccount: crossAccount}
	c.groups[primaryKey] = entry
	if bindingCopy.sequence != 0 {
		for _, sid := range bindingSessionIDs(bindingCopy) {
			if c.sessionGroups[sid] == nil {
				c.sessionGroups[sid] = make(map[string]struct{})
			}
			c.sessionGroups[sid][primaryKey] = struct{}{}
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
		for _, sid := range bindingSessionIDs(currentGroup.binding) {
			if groups := c.sessionGroups[sid]; groups != nil {
				delete(groups, primaryKey)
				if len(groups) == 0 {
					delete(c.sessionGroups, sid)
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

// latestSessionAuth observes the newest live selection on the requested real providers.
// It does not refresh TTL or eviction order and visits only this session's groups.
func (c *SessionCache) latestSessionAuth(sessionID string, providers map[string]struct{}) string {
	authID, _ := c.latestSessionAuthWithState(sessionID, providers)
	return authID
}

// latestSessionAuthWithState observes the newest live selection on the requested
// real providers along with whether the session has cross-account history.
// It does not refresh TTL or eviction order.
func (c *SessionCache) latestSessionAuthWithState(sessionID string, providers map[string]struct{}) (string, bool) {
	_, authID, crossAccount, _ := c.latestSessionBindingWithState(sessionID, providers)
	return authID, crossAccount
}

// latestSessionBindingWithState observes the newest live selection on the requested
// real providers, returning both the canonical session ID and bound auth ID from the
// same verified cache group without refreshing TTL or eviction order.
func (c *SessionCache) latestSessionBindingWithState(sessionID string, providers map[string]struct{}) (string, string, bool, bool) {
	if c == nil || sessionID == "" || len(providers) == 0 {
		return "", "", false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := c.now()
	var latest sessionEntry
	crossAccount := false
	firstAuthID := ""
	for key := range c.sessionGroups[sessionID] {
		entry := c.groups[key]
		if _, ok := providers[entry.binding.provider]; !ok || !now.Before(entry.expiresAt) {
			continue
		}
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
	}
	if latest.authID == "" {
		return "", "", false, false
	}
	canonical := latest.binding.sessionID
	if canonical == "" {
		canonical = sessionID
	}
	return canonical, latest.authID, crossAccount, true
}

// Touch refreshes the expiration for a session binding if it currently matches expectedAuthID.
func (c *SessionCache) Touch(sessionID, expectedAuthID string) bool {
	if c == nil || sessionID == "" || expectedAuthID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	now := c.now()
	entry, ok := c.entries[sessionID]
	if !ok || entry.authID != expectedAuthID || !now.Before(entry.expiresAt) {
		return false
	}
	aliases := compactSessionAliases(mergeSessionAliases([]string{sessionID}, entry.aliases...))
	c.replaceAliasGroupsLocked(expectedAuthID, now.Add(c.ttl), aliases, entry.binding, entry.crossAccount, entry)
	return true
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
	c.removeAliasGroupLocked(entry)

	surviving := make([]string, 0, len(entry.aliases))
	for _, alias := range entry.aliases {
		if alias != sessionID {
			surviving = append(surviving, alias)
		}
	}
	if len(surviving) > 0 {
		c.replaceAliasGroupsLocked(entry.authID, entry.expiresAt, surviving, entry.binding, entry.crossAccount)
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
		c.replaceAliasGroupsLocked(entry.authID, entry.expiresAt, surviving, entry.binding, entry.crossAccount)
	}
}

// InvalidateAuth removes all sessions bound to a specific auth ID.
// Used when an auth becomes unavailable.
func (c *SessionCache) InvalidateAuth(authID string) {
	if c == nil || authID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitializedLocked()
	for _, group := range c.groups {
		if group.authID == authID {
			c.removeAliasGroupLocked(group)
		}
	}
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
}

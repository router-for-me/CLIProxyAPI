package helps

import (
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const antigravityAICodeSharedCooldownCapacity = 8192

type antigravityAICodeScopeCooldownEntry struct {
	until      time.Time
	generation uint64
}

// AntigravityAICodeExchangeGuard pins an active in-flight AICode token exchange
// for a grant-scoped cacheKey so any concurrent MarkAntigravityAICodeScopeMissing
// invalidates the exchange even if >8192 other keys churn and evict cacheKey
// from the bounded cooldown LRU before commit time.
type AntigravityAICodeExchangeGuard struct {
	key         string
	generation  uint64
	invalidated bool
	finished    bool
}

var (
	antigravityAICodeScopeCooldownMu     sync.Mutex
	antigravityAICodeScopeCooldownSeq    uint64
	antigravityAICodeScopeCooldownCache  = NewBoundedLRU[string, antigravityAICodeScopeCooldownEntry](antigravityAICodeSharedCooldownCapacity)
	antigravityAICodeInFlight            = make(map[string]map[*AntigravityAICodeExchangeGuard]struct{})
	antigravityAICodeScopeEvictionMu     sync.RWMutex
	antigravityAICodeScopeEvictionHooks  []func(key string)
	antigravityAICodeScopeSignOutWarnMu  sync.Mutex
	antigravityAICodeScopeSignOutWarnLRU = NewBoundedLRU[string, time.Time](antigravityAICodeSharedCooldownCapacity)
)

// RegisterAntigravityAICodeScopeEvictionHook registers a callback invoked
// whenever any component marks a grant-scoped AICode credential key as missing
// auth/aicode scope, so both the executor and model probe immediately evict
// cached AICode access tokens for that grant.
func RegisterAntigravityAICodeScopeEvictionHook(fn func(key string)) {
	if fn == nil {
		return
	}
	antigravityAICodeScopeEvictionMu.Lock()
	antigravityAICodeScopeEvictionHooks = append(antigravityAICodeScopeEvictionHooks, fn)
	antigravityAICodeScopeEvictionMu.Unlock()
}

// AntigravityAICodeScopeCooldownState atomically reports whether cacheKey is
// currently within the shared grant-scoped AICode missing-scope cooldown window
// and returns the current monotonic cooldown generation for cacheKey. Callers
// capture generation before starting an in-flight /token or Home exchange and
// pass it to CommitAntigravityAICodeTokenIfUnchanged before caching/returning.
func AntigravityAICodeScopeCooldownState(cacheKey string, now time.Time) (active bool, generation uint64) {
	key := strings.TrimSpace(cacheKey)
	if key == "" {
		return false, 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	antigravityAICodeScopeCooldownMu.Lock()
	defer antigravityAICodeScopeCooldownMu.Unlock()
	entry, ok := antigravityAICodeScopeCooldownCache.Get(key)
	if !ok {
		return false, 0
	}
	return now.Before(entry.until), entry.generation
}

// AntigravityAICodeScopeCooldownGeneration returns the current monotonic
// cooldown generation for cacheKey (0 if never marked).
func AntigravityAICodeScopeCooldownGeneration(cacheKey string) uint64 {
	key := strings.TrimSpace(cacheKey)
	if key == "" {
		return 0
	}
	antigravityAICodeScopeCooldownMu.Lock()
	defer antigravityAICodeScopeCooldownMu.Unlock()
	entry, ok := antigravityAICodeScopeCooldownCache.Get(key)
	if !ok {
		return 0
	}
	return entry.generation
}

// IsAntigravityAICodeScopeCooldown reports whether cacheKey is currently within
// the shared grant-scoped AICode missing-scope cooldown window.
func IsAntigravityAICodeScopeCooldown(cacheKey string, now time.Time) bool {
	active, _ := AntigravityAICodeScopeCooldownState(cacheKey, now)
	return active
}

// BeginAntigravityAICodeTokenExchange atomically checks whether cacheKey is in
// scope cooldown and, if not, pins an in-flight exchange guard under the shared
// cooldown lock. Callers MUST defer guard.Finish() when cooldownActive is false.
func BeginAntigravityAICodeTokenExchange(cacheKey string, now time.Time) (guard *AntigravityAICodeExchangeGuard, cooldownActive bool) {
	key := strings.TrimSpace(cacheKey)
	if key == "" {
		return &AntigravityAICodeExchangeGuard{}, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	antigravityAICodeScopeCooldownMu.Lock()
	defer antigravityAICodeScopeCooldownMu.Unlock()
	var gen uint64
	if entry, ok := antigravityAICodeScopeCooldownCache.Get(key); ok {
		if now.Before(entry.until) {
			return nil, true
		}
		gen = entry.generation
	}
	g := &AntigravityAICodeExchangeGuard{
		key:        key,
		generation: gen,
	}
	active := antigravityAICodeInFlight[key]
	if active == nil {
		active = make(map[*AntigravityAICodeExchangeGuard]struct{})
		antigravityAICodeInFlight[key] = active
	}
	active[g] = struct{}{}
	return g, false
}

// Finish unpins the exchange guard from the active in-flight map. It is safe
// to call multiple times or on a nil receiver.
func (g *AntigravityAICodeExchangeGuard) Finish() {
	if g == nil || g.key == "" {
		return
	}
	antigravityAICodeScopeCooldownMu.Lock()
	if !g.finished {
		g.finished = true
		if active := antigravityAICodeInFlight[g.key]; active != nil {
			delete(active, g)
			if len(active) == 0 {
				delete(antigravityAICodeInFlight, g.key)
			}
		}
	}
	antigravityAICodeScopeCooldownMu.Unlock()
}

// CommitAntigravityAICodeTokenIfUnchanged atomically verifies under the shared
// cooldown lock that the pinned exchange guard has not been invalidated by a
// concurrent MarkAntigravityAICodeScopeMissing call (immune to LRU eviction)
// and that no cooldown is currently active, invoking commitFn while holding the
// lock before returning true. If a concurrent cooldown occurred while the token
// exchange was in flight, commitFn is not called and false is returned so the
// caller discards the newly minted token.
func CommitAntigravityAICodeTokenIfUnchanged(guard *AntigravityAICodeExchangeGuard, now time.Time, commitFn func()) bool {
	if guard == nil {
		return false
	}
	if guard.key == "" {
		if commitFn != nil {
			commitFn()
		}
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	antigravityAICodeScopeCooldownMu.Lock()
	defer antigravityAICodeScopeCooldownMu.Unlock()
	if guard.invalidated {
		return false
	}
	if entry, ok := antigravityAICodeScopeCooldownCache.Get(guard.key); ok {
		if entry.generation != guard.generation || now.Before(entry.until) {
			return false
		}
	}
	if commitFn != nil {
		commitFn()
	}
	return true
}

// MarkAntigravityAICodeScopeMissing records the shared grant-scoped AICode
// scope cooldown for cacheKey, advances its monotonic generation, invalidates
// every active in-flight exchange guard for cacheKey, and notifies all
// registered token eviction hooks after releasing the cooldown lock.
func MarkAntigravityAICodeScopeMissing(cacheKey string, now time.Time, ttl time.Duration) {
	key := strings.TrimSpace(cacheKey)
	if key == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	if ttl <= 0 {
		return
	}
	antigravityAICodeScopeCooldownMu.Lock()
	antigravityAICodeScopeCooldownSeq++
	gen := antigravityAICodeScopeCooldownSeq
	antigravityAICodeScopeCooldownCache.Set(key, antigravityAICodeScopeCooldownEntry{
		until:      now.Add(ttl),
		generation: gen,
	})
	for guard := range antigravityAICodeInFlight[key] {
		guard.invalidated = true
	}
	antigravityAICodeScopeCooldownMu.Unlock()

	antigravityAICodeScopeEvictionMu.RLock()
	hooks := append(([]func(string))(nil), antigravityAICodeScopeEvictionHooks...)
	antigravityAICodeScopeEvictionMu.RUnlock()
	for _, hook := range hooks {
		hook(key)
	}
}

// WarnSignOutMissingAICodeScopeIfEnabled emits a rate-limited structured
// operator warning when the Mendel sign-out-missing-aicode-scope flag is
// enabled and a credential enters or hits auth/aicode scope cooldown.
// Rate-limiting is shared across both background SDK probes and runtime
// executors so each credential logs at most once per cooldown window.
func WarnSignOutMissingAICodeScopeIfEnabled(authID, cacheKey string, experimentFlags map[string]bool, now time.Time, ttl time.Duration) bool {
	key := strings.TrimSpace(cacheKey)
	if key == "" || !experimentFlags[cliproxyauth.AntigravityAICodeFlagSignOutMissingAICodeScope] {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if ttl <= 0 {
		ttl = antigravity.AICodeScopeMissingCooldown
	}
	antigravityAICodeScopeSignOutWarnMu.Lock()
	if warnedUntil, ok := antigravityAICodeScopeSignOutWarnLRU.Get(key); ok && now.Before(warnedUntil) {
		antigravityAICodeScopeSignOutWarnMu.Unlock()
		return false
	}
	antigravityAICodeScopeSignOutWarnLRU.Set(key, now.Add(ttl))
	antigravityAICodeScopeSignOutWarnMu.Unlock()

	trimmedAuthID := strings.TrimSpace(authID)
	log.WithFields(log.Fields{
		"auth_id":        trimmedAuthID,
		"flag":           cliproxyauth.AntigravityAICodeFlagSignOutMissingAICodeScope,
		"required_scope": antigravity.AICodeScope,
		"cooldown":       ttl.String(),
	}).Warnf(
		"antigravity: credential %s is missing %s scope while %s is enabled; re-authenticate this account to grant auth/aicode scope (falling back to v1internal for %s)",
		trimmedAuthID,
		antigravity.AICodeScope,
		cliproxyauth.AntigravityAICodeFlagSignOutMissingAICodeScope,
		ttl,
	)
	return true
}

// ResetAntigravityAICodeScopeCooldown clears the shared grant-scoped AICode
// scope cooldown cache, sign-out warning rate-limit cache, and in-flight guard
// map (intended for deterministic tests).
func ResetAntigravityAICodeScopeCooldown() {
	antigravityAICodeScopeCooldownMu.Lock()
	antigravityAICodeScopeCooldownCache.Purge()
	clear(antigravityAICodeInFlight)
	antigravityAICodeScopeCooldownMu.Unlock()
	antigravityAICodeScopeSignOutWarnMu.Lock()
	antigravityAICodeScopeSignOutWarnLRU.Purge()
	antigravityAICodeScopeSignOutWarnMu.Unlock()
}

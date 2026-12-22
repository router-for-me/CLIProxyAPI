package helps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	// GoogleUltraMonthlyResetMaxDelay bounds how far in the future an observed
	// monthly allowance resetTime may lie before it is treated as unusable.
	// A monthly window plus billing/timezone slack prevents bogus far-future
	// timestamps from pinning a credential indefinitely.
	GoogleUltraMonthlyResetMaxDelay = 45 * 24 * time.Hour

	googleUltraUsageCacheTTL         = 2 * time.Minute
	googleUltraUsageNegativeCacheTTL = 30 * time.Second
	googleUltraUsageCacheMaxEntries  = 512
)

// GoogleUltraUsageQuota represents the parsed account-wide monthly allowance
// snapshot from GET /v1alpha:getUsagePerUserQuota.
type GoogleUltraUsageQuota struct {
	HasRemainingPercent bool
	RemainingPercent    float64
	HasResetTime        bool
	ResetAt             time.Time
}

// Exhausted reports whether the observed usage snapshot confirms zero
// remaining monthly allowance. Proto3 JSON may omit a zero remainingPercentage
// scalar when resetTime is present; an explicitly positive remainingPercentage
// indicates the allowance has not been exhausted (or has just reset).
func (q GoogleUltraUsageQuota) Exhausted() bool {
	if q.HasRemainingPercent {
		return q.RemainingPercent <= 0
	}
	return q.HasResetTime
}

// IsGoogleUltraMonthlyAllowanceError reports whether an upstream HTTP 429
// response explicitly indicates exhaustion of the pooled account-wide Google
// AI Ultra monthly allowance in third-party apps. Daily per-model limits and
// generic rate/capacity limits return false and remain model-scoped.
func IsGoogleUltraMonthlyAllowanceError(statusCode int, body []byte) bool {
	if statusCode != http.StatusTooManyRequests || len(body) == 0 {
		return false
	}
	msg := extractGoogleUltraErrorMessage(body)
	if msg == "" {
		return false
	}
	lower := strings.ToLower(msg)
	if !strings.Contains(lower, "monthly") {
		return false
	}
	if !strings.Contains(lower, "allowance") && !strings.Contains(lower, "google ai ultra") {
		return false
	}
	return strings.Contains(lower, "reached") ||
		strings.Contains(lower, "exhausted") ||
		strings.Contains(lower, "exceeded") ||
		strings.Contains(lower, "wait for it to reset")
}

func extractGoogleUltraErrorMessage(body []byte) string {
	unwrapped := bytes.TrimSpace(UnwrapGoogleRPCErrorObjectBytes(body))
	if len(unwrapped) > 0 && unwrapped[0] == '{' {
		for _, path := range []string{"error.message", "interaction.error.message", "response.error.message", "message"} {
			if node := ojson.GetBytesNoCopy(unwrapped, path); node.Exists() && node.Type == ojson.String {
				if msg := strings.TrimSpace(node.String()); msg != "" {
					return msg
				}
			}
		}
	}
	return strings.TrimSpace(string(body))
}

// ParseGoogleUltraUsageQuota decodes a GET /v1alpha:getUsagePerUserQuota JSON
// payload. An empty object ({}) or malformed fields return ok=false.
func ParseGoogleUltraUsageQuota(body []byte) (GoogleUltraUsageQuota, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' || !ojson.ValidBytes(trimmed) {
		return GoogleUltraUsageQuota{}, false
	}

	var out GoogleUltraUsageQuota

	remNode := ojson.GetBytesNoCopy(trimmed, "remainingPercentage")
	if !remNode.Exists() {
		remNode = ojson.GetBytesNoCopy(trimmed, "remaining_percentage")
	}
	if remNode.Exists() && remNode.Type != ojson.Null {
		if remNode.Type != ojson.Number {
			return GoogleUltraUsageQuota{}, false
		}
		val := remNode.Float()
		if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val > 100 {
			return GoogleUltraUsageQuota{}, false
		}
		out.HasRemainingPercent = true
		out.RemainingPercent = val
	}

	resetNode := ojson.GetBytesNoCopy(trimmed, "resetTime")
	if !resetNode.Exists() {
		resetNode = ojson.GetBytesNoCopy(trimmed, "reset_time")
	}
	if resetNode.Exists() && resetNode.Type != ojson.Null {
		if resetNode.Type != ojson.String {
			return GoogleUltraUsageQuota{}, false
		}
		raw := strings.TrimSpace(resetNode.String())
		if raw != "" {
			parsed, errParse := time.Parse(time.RFC3339Nano, raw)
			if errParse != nil {
				return GoogleUltraUsageQuota{}, false
			}
			out.HasResetTime = true
			out.ResetAt = parsed
		}
	}

	if !out.HasRemainingPercent && !out.HasResetTime {
		return GoogleUltraUsageQuota{}, false
	}
	return out, true
}

// GoogleUltraQuotaRetryAfter converts an observed monthly resetTime into a
// positive bounded Retry-After duration relative to now.
func GoogleUltraQuotaRetryAfter(resetAt, now time.Time) *time.Duration {
	if resetAt.IsZero() || now.IsZero() {
		return nil
	}
	delay := resetAt.Sub(now)
	if delay <= 0 || delay > GoogleUltraMonthlyResetMaxDelay {
		return nil
	}
	return &delay
}

// GoogleUltraQuotaSignalRetryAfter derives a bounded Retry-After duration from
// previously observed quota signals stored on auth.Quota.Signals when a live
// usage lookup is unavailable.
func GoogleUltraQuotaSignalRetryAfter(signals map[string]string, now time.Time) *time.Duration {
	if len(signals) == 0 || now.IsZero() {
		return nil
	}
	if rawRem := strings.TrimSpace(signals["monthly_quota_remaining_percent"]); rawRem != "" {
		rawRem = strings.TrimSpace(strings.TrimSuffix(rawRem, "%"))
		if pct, errParse := strconv.ParseFloat(rawRem, 64); errParse == nil && !math.IsNaN(pct) && !math.IsInf(pct, 0) && pct > 0 {
			return nil
		}
	}
	rawReset := strings.TrimSpace(signals["monthly_quota_reset_at"])
	if rawReset == "" {
		rawReset = strings.TrimSpace(signals["reset_time"])
	}
	if rawReset == "" {
		return nil
	}
	resetAt, errParse := time.Parse(time.RFC3339Nano, rawReset)
	if errParse != nil {
		return nil
	}
	return GoogleUltraQuotaRetryAfter(resetAt, now)
}

// GoogleUltraUsageCacheKey builds a stable cache key scoped to the auth ID,
// usage endpoint URL, and a SHA-256 fingerprint of the credential token so raw
// tokens are never stored as map keys and rotated accounts never collide.
func GoogleUltraUsageCacheKey(authID, usageURL, credential string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(credential)))
	return strings.TrimSpace(authID) + "\x00" + strings.TrimSpace(usageURL) + "\x00" + hex.EncodeToString(sum[:])
}

type googleUltraUsageCacheEntry struct {
	quota     GoogleUltraUsageQuota
	ok        bool
	expiresAt time.Time
}

type googleUltraUsageFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	finished bool
	quota    GoogleUltraUsageQuota
	ok       bool
}

// GoogleUltraUsageCache caches and coalesces GET /v1alpha:getUsagePerUserQuota
// lookups per credential. It avoids artificial network timeouts while still
// canceling an in-flight request immediately if all waiting callers cancel.
type GoogleUltraUsageCache struct {
	mu       sync.Mutex
	entries  map[string]googleUltraUsageCacheEntry
	inflight map[string]*googleUltraUsageFlight
	nowFunc  func() time.Time
}

// NewGoogleUltraUsageCache creates a new bounded usage cache for Google AI Ultra.
func NewGoogleUltraUsageCache() *GoogleUltraUsageCache {
	return &GoogleUltraUsageCache{
		entries:  make(map[string]googleUltraUsageCacheEntry),
		inflight: make(map[string]*googleUltraUsageFlight),
	}
}

// SetNowFunc installs a controllable clock for deterministic unit tests.
func (c *GoogleUltraUsageCache) SetNowFunc(fn func() time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.nowFunc = fn
	c.mu.Unlock()
}

func (c *GoogleUltraUsageCache) nowLocked() time.Time {
	if c != nil && c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

// Lookup returns a cached usage snapshot for key or coalesces concurrent
// callers into a single fetch invocation. fetch returns (quota, ok, cacheNegative).
func (c *GoogleUltraUsageCache) Lookup(
	ctx context.Context,
	key string,
	fetch func(context.Context) (GoogleUltraUsageQuota, bool, bool),
) (GoogleUltraUsageQuota, bool) {
	if fetch == nil {
		return GoogleUltraUsageQuota{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		if ctx.Err() != nil {
			return GoogleUltraUsageQuota{}, false
		}
		quota, ok, _ := fetch(ctx)
		return quota, ok
	}

	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]googleUltraUsageCacheEntry)
	}
	if c.inflight == nil {
		c.inflight = make(map[string]*googleUltraUsageFlight)
	}
	now := c.nowLocked()
	if entry, exists := c.entries[key]; exists {
		if entry.expiresAt.After(now) {
			c.mu.Unlock()
			return entry.quota, entry.ok
		}
		delete(c.entries, key)
	}
	if ctx.Err() != nil {
		c.mu.Unlock()
		return GoogleUltraUsageQuota{}, false
	}

	if existing := c.inflight[key]; existing != nil {
		existing.waiters++
		c.mu.Unlock()
		return c.waitFlight(ctx, key, existing)
	}

	// Detach from caller request values (e.g. pooled *gin.Context) so a shared
	// flight can never read recycled request state after the first caller leaves.
	flightCtx, cancel := context.WithCancel(context.Background())
	flight := &googleUltraUsageFlight{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	c.inflight[key] = flight
	c.mu.Unlock()

	go func() {
		defer cancel()
		quota, ok, cacheNegative := fetch(flightCtx)

		c.mu.Lock()
		stillActive := c.inflight[key] == flight && flightCtx.Err() == nil
		flight.quota = quota
		flight.ok = ok
		flight.finished = true
		if c.inflight[key] == flight {
			delete(c.inflight, key)
		}
		if stillActive {
			doneAt := c.nowLocked()
			var expiresAt time.Time
			if ok {
				expiresAt = doneAt.Add(googleUltraUsageCacheTTL)
				if quota.HasResetTime && quota.ResetAt.After(doneAt) && quota.ResetAt.Before(expiresAt) {
					expiresAt = quota.ResetAt
				}
			} else if cacheNegative {
				expiresAt = doneAt.Add(googleUltraUsageNegativeCacheTTL)
			}
			if expiresAt.After(doneAt) {
				c.storeLocked(key, googleUltraUsageCacheEntry{
					quota:     quota,
					ok:        ok,
					expiresAt: expiresAt,
				}, doneAt)
			}
		}
		close(flight.done)
		c.mu.Unlock()
	}()

	return c.waitFlight(ctx, key, flight)
}

func (c *GoogleUltraUsageCache) waitFlight(ctx context.Context, key string, flight *googleUltraUsageFlight) (GoogleUltraUsageQuota, bool) {
	select {
	case <-flight.done:
		return flight.quota, flight.ok
	case <-ctx.Done():
		c.mu.Lock()
		flight.waiters--
		if flight.waiters <= 0 && !flight.finished {
			if c.inflight[key] == flight {
				delete(c.inflight, key)
			}
			flight.cancel()
		}
		c.mu.Unlock()
		return GoogleUltraUsageQuota{}, false
	}
}

func (c *GoogleUltraUsageCache) storeLocked(key string, entry googleUltraUsageCacheEntry, now time.Time) {
	if _, exists := c.entries[key]; !exists && len(c.entries) >= googleUltraUsageCacheMaxEntries {
		for k, v := range c.entries {
			if !v.expiresAt.After(now) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= googleUltraUsageCacheMaxEntries {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, v := range c.entries {
				if first || v.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expiresAt
					first = false
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = entry
}

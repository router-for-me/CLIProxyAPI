package management

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apiCallQuotaSuccessTTL       = 60 * time.Second
	apiCallQuotaRateLimitDefault = 60 * time.Second
	apiCallQuotaRateLimitMin     = 15 * time.Second
	apiCallQuotaRateLimitMax     = 5 * time.Minute
	apiCallQuotaCacheMaxEntries  = 256
)

type apiCallCacheStatus string

const (
	apiCallCacheBypass    apiCallCacheStatus = "bypass"
	apiCallCacheHit       apiCallCacheStatus = "hit"
	apiCallCacheCoalesced apiCallCacheStatus = "coalesced"
	apiCallCacheMiss      apiCallCacheStatus = "miss"
)

type apiCallCacheEntry struct {
	response  apiCallResponse
	expiresAt time.Time
}

type apiCallInflight struct {
	done     chan struct{}
	response apiCallResponse
	err      error
}

// apiCallQuotaCache coalesces concurrent identical GET requests to known
// provider quota endpoints through POST /v0/management/api-call and caches
// short-lived 2xx and 429 (Retry-After) responses across management clients.
//
// Its zero value is ready to use.
type apiCallQuotaCache struct {
	mu            sync.Mutex
	entries       map[[sha256.Size]byte]apiCallCacheEntry
	inflight      map[[sha256.Size]byte]*apiCallInflight
	nowFunc       func() time.Time
	cacheableFunc func(method string, parsedURL *url.URL, data string) bool
}

func (c *apiCallQuotaCache) now() time.Time {
	if c != nil && c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

func (c *apiCallQuotaCache) isCacheable(method string, parsedURL *url.URL, data string) bool {
	if c != nil && c.cacheableFunc != nil {
		return c.cacheableFunc(method, parsedURL, data)
	}
	return isCacheableQuotaAPICall(method, parsedURL, data)
}

// isCacheableQuotaAPICall reports whether an api-call request targets a known
// read-only provider usage/quota endpoint safe to coalesce and briefly cache.
func isCacheableQuotaAPICall(method string, parsedURL *url.URL, data string) bool {
	if method != http.MethodGet || strings.TrimSpace(data) != "" || parsedURL == nil {
		return false
	}
	if !strings.EqualFold(parsedURL.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsedURL.Hostname()))
	path := strings.TrimRight(parsedURL.Path, "/")
	switch host {
	case "api.anthropic.com":
		return path == "/api/oauth/usage"
	case "chatgpt.com":
		return path == "/backend-api/wham/usage"
	case "cli-chat-proxy.grok.com":
		return path == "/v1/billing"
	default:
		return false
	}
}

func hasNoCacheDirective(value string) bool {
	for _, part := range strings.Split(value, ",") {
		directive := strings.ToLower(strings.TrimSpace(part))
		if directive == "no-cache" || directive == "no-store" || directive == "max-age=0" {
			return true
		}
	}
	return false
}

// apiCallBypassesCache reports whether the caller requested a fresh upstream read
// via Cache-Control: no-cache / no-store / max-age=0 on either the outer
// management HTTP request or the inner forwarded header map.
func apiCallBypassesCache(outerHeaders http.Header, bodyHeaders map[string]string) bool {
	for _, value := range outerHeaders.Values("Cache-Control") {
		if hasNoCacheDirective(value) {
			return true
		}
	}
	for key, value := range bodyHeaders {
		if strings.EqualFold(strings.TrimSpace(key), "cache-control") && hasNoCacheDirective(value) {
			return true
		}
	}
	return false
}

func buildAPICallCacheKey(
	authIndex string,
	method string,
	parsedURL *url.URL,
	proxyURL string,
	resolvedHeaders map[string]string,
) [sha256.Size]byte {
	hasher := sha256.New()
	writeField := func(value string) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(value)))
		_, _ = hasher.Write(lenBuf[:])
		_, _ = hasher.Write([]byte(value))
	}

	writeField(strings.TrimSpace(authIndex))
	writeField(method)
	writeField(canonicalAPICallURL(parsedURL))
	writeField(strings.TrimSpace(proxyURL))

	headerKeys := make([]string, 0, len(resolvedHeaders))
	normalized := make(map[string]string, len(resolvedHeaders))
	for key, value := range resolvedHeaders {
		lower := strings.ToLower(strings.TrimSpace(key))
		if lower == "" || lower == "cache-control" || lower == "pragma" {
			continue
		}
		if _, exists := normalized[lower]; !exists {
			headerKeys = append(headerKeys, lower)
		}
		normalized[lower] = strings.TrimSpace(value)
	}
	sort.Strings(headerKeys)
	for _, key := range headerKeys {
		writeField(key)
		writeField(normalized[key])
	}

	var out [sha256.Size]byte
	hasher.Sum(out[:0])
	return out
}

func canonicalAPICallURL(parsedURL *url.URL) string {
	if parsedURL == nil {
		return ""
	}
	clone := *parsedURL
	clone.Scheme = strings.ToLower(clone.Scheme)
	clone.Host = strings.ToLower(clone.Host)
	clone.Fragment = ""
	if clone.RawQuery != "" {
		clone.RawQuery = clone.Query().Encode()
	}
	return clone.String()
}

func parseAPICallRetryAfter(headers map[string][]string, now time.Time) time.Duration {
	var raw string
	for key, values := range headers {
		if strings.EqualFold(strings.TrimSpace(key), "retry-after") && len(values) > 0 {
			raw = strings.TrimSpace(values[0])
			break
		}
	}
	if raw == "" {
		return apiCallQuotaRateLimitDefault
	}
	var delay time.Duration
	if secs, errFloat := strconv.ParseFloat(raw, 64); errFloat == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) {
		if secs <= 0 {
			return apiCallQuotaRateLimitDefault
		}
		delay = time.Duration(secs * float64(time.Second))
	} else if parsedTime, errTime := http.ParseTime(raw); errTime == nil {
		delay = parsedTime.Sub(now)
		if delay <= 0 {
			return apiCallQuotaRateLimitDefault
		}
	} else {
		return apiCallQuotaRateLimitDefault
	}
	if delay < apiCallQuotaRateLimitMin {
		return apiCallQuotaRateLimitMin
	}
	if delay > apiCallQuotaRateLimitMax {
		return apiCallQuotaRateLimitMax
	}
	return delay
}

func apiCallCacheTTL(resp apiCallResponse, now time.Time) time.Duration {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return apiCallQuotaSuccessTTL
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return parseAPICallRetryAfter(resp.Header, now)
	}
	return 0
}

func cloneAPICallResponse(resp apiCallResponse) apiCallResponse {
	clonedHeaders := make(map[string][]string, len(resp.Header))
	for key, values := range resp.Header {
		copied := make([]string, len(values))
		copy(copied, values)
		clonedHeaders[key] = copied
	}
	return apiCallResponse{
		StatusCode: resp.StatusCode,
		Header:     clonedHeaders,
		Body:       resp.Body,
	}
}

func (c *apiCallQuotaCache) evictLocked(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			delete(c.entries, key)
		}
	}
	for len(c.entries) >= apiCallQuotaCacheMaxEntries {
		var oldestKey [sha256.Size]byte
		var oldestAt time.Time
		first := true
		for key, entry := range c.entries {
			if first || entry.expiresAt.Before(oldestAt) {
				oldestKey = key
				oldestAt = entry.expiresAt
				first = false
			}
		}
		if first {
			break
		}
		delete(c.entries, oldestKey)
	}
}

func (c *apiCallQuotaCache) storeLocked(key [sha256.Size]byte, resp apiCallResponse, now time.Time) {
	ttl := apiCallCacheTTL(resp, now)
	if ttl <= 0 {
		return
	}
	if c.entries == nil {
		c.entries = make(map[[sha256.Size]byte]apiCallCacheEntry)
	}
	if len(c.entries) >= apiCallQuotaCacheMaxEntries {
		c.evictLocked(now)
	}
	c.entries[key] = apiCallCacheEntry{
		response:  cloneAPICallResponse(resp),
		expiresAt: now.Add(ttl),
	}
}

func (c *apiCallQuotaCache) do(
	ctx context.Context,
	key [sha256.Size]byte,
	bypass bool,
	fetch func(context.Context) (apiCallResponse, error),
) (apiCallResponse, apiCallCacheStatus, error) {
	if c == nil {
		resp, err := fetch(ctx)
		return resp, apiCallCacheBypass, err
	}

	if bypass {
		resp, err := fetch(ctx)
		if err == nil {
			c.mu.Lock()
			c.storeLocked(key, resp, c.now())
			c.mu.Unlock()
		}
		return resp, apiCallCacheBypass, err
	}

	c.mu.Lock()
	now := c.now()
	if entry, ok := c.entries[key]; ok {
		if now.Before(entry.expiresAt) {
			resp := cloneAPICallResponse(entry.response)
			c.mu.Unlock()
			return resp, apiCallCacheHit, nil
		}
		delete(c.entries, key)
	}
	if pending := c.inflight[key]; pending != nil {
		c.mu.Unlock()
		select {
		case <-pending.done:
			if pending.err != nil {
				return apiCallResponse{}, apiCallCacheCoalesced, pending.err
			}
			return cloneAPICallResponse(pending.response), apiCallCacheCoalesced, nil
		case <-ctx.Done():
			return apiCallResponse{}, apiCallCacheCoalesced, ctx.Err()
		}
	}
	if c.inflight == nil {
		c.inflight = make(map[[sha256.Size]byte]*apiCallInflight)
	}
	call := &apiCallInflight{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	// Decouple the shared upstream call from any single caller's cancellation so
	// coalesced waiters are not aborted if the first caller disconnects.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultAPICallTimeout)
	go func() {
		defer cancel()
		resp, err := fetch(fetchCtx)
		c.mu.Lock()
		call.response = resp
		call.err = err
		if err == nil {
			c.storeLocked(key, resp, c.now())
		}
		delete(c.inflight, key)
		close(call.done)
		c.mu.Unlock()
	}()

	select {
	case <-call.done:
		if call.err != nil {
			return apiCallResponse{}, apiCallCacheMiss, call.err
		}
		return cloneAPICallResponse(call.response), apiCallCacheMiss, nil
	case <-ctx.Done():
		return apiCallResponse{}, apiCallCacheMiss, ctx.Err()
	}
}

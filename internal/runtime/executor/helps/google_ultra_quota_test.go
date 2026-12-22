package helps

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsGoogleUltraMonthlyAllowanceError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{
			name:   "reported_monthly_allowance_json",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"You've reached your monthly Google AI Ultra allowance in third-party apps. Switch to a Gemini API key (https://aistudio.google.com/apikey) or wait for it to reset.","code":"RESOURCE_EXHAUSTED"}}`,
			want:   true,
		},
		{
			name:   "you_have_reached_variant",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"You have reached your monthly Google AI Ultra allowance in third-party apps. Wait for it to reset."}}`,
			want:   true,
		},
		{
			name:   "array_wrapped_rpc_error",
			status: http.StatusTooManyRequests,
			body:   `[{"error":{"message":"You've reached your monthly Google AI Ultra allowance in third-party apps. Switch to a Gemini API key or wait for it to reset."}}]`,
			want:   true,
		},
		{
			name:   "interaction_nested_error",
			status: http.StatusTooManyRequests,
			body:   `{"event_type":"error","interaction":{"error":{"message":"Monthly Google AI Ultra allowance exhausted."}}}`,
			want:   true,
		},
		{
			name:   "plain_text_monthly_allowance",
			status: http.StatusTooManyRequests,
			body:   `You've reached your monthly Google AI Ultra allowance in third-party apps. Switch to a Gemini API key or wait for it to reset.`,
			want:   true,
		},
		{
			name:   "non_429_status_ignored",
			status: http.StatusForbidden,
			body:   `{"error":{"message":"You've reached your monthly Google AI Ultra allowance in third-party apps."}}`,
			want:   false,
		},
		{
			name:   "daily_per_model_limit_not_matched",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"You have reached today's AI Ultra limit for gemini-4-hydrogen. It refreshes in 2 hours, 15 minutes and 30 seconds."}}`,
			want:   false,
		},
		{
			name:   "generic_resource_exhausted_not_matched",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"Resource has been exhausted (e.g. check quota).","code":"RESOURCE_EXHAUSTED"}}`,
			want:   false,
		},
		{
			name:   "unrelated_monthly_wording_not_matched",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"Monthly allowance lookup temporarily unavailable."}}`,
			want:   false,
		},
		{
			name:   "empty_body",
			status: http.StatusTooManyRequests,
			body:   "",
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGoogleUltraMonthlyAllowanceError(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("IsGoogleUltraMonthlyAllowanceError(%d, %q) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

func TestParseGoogleUltraUsageQuota(t *testing.T) {
	resetStr := "2027-01-01T00:00:00Z"
	resetAt, _ := time.Parse(time.RFC3339, resetStr)

	t.Run("exhausted_zero_remaining_and_reset_time", func(t *testing.T) {
		q, ok := ParseGoogleUltraUsageQuota([]byte(`{"remainingPercentage":0,"resetTime":"2027-01-01T00:00:00Z","modelUsages":[{"modelId":"gemini-4-neon","usedPercentage":100}]}`))
		if !ok || !q.HasRemainingPercent || q.RemainingPercent != 0 || !q.HasResetTime || !q.ResetAt.Equal(resetAt) || !q.Exhausted() {
			t.Fatalf("ParseGoogleUltraUsageQuota = (%+v, %v)", q, ok)
		}
	})

	t.Run("proto3_omitted_zero_remaining", func(t *testing.T) {
		q, ok := ParseGoogleUltraUsageQuota([]byte(`{"resetTime":"2027-01-01T00:00:00Z"}`))
		if !ok || q.HasRemainingPercent || !q.HasResetTime || !q.ResetAt.Equal(resetAt) || !q.Exhausted() {
			t.Fatalf("ParseGoogleUltraUsageQuota(proto3 omitted 0) = (%+v, %v)", q, ok)
		}
	})

	t.Run("snake_case_fields", func(t *testing.T) {
		q, ok := ParseGoogleUltraUsageQuota([]byte(`{"remaining_percentage":0,"reset_time":"2027-01-01T00:00:00Z"}`))
		if !ok || !q.Exhausted() || !q.ResetAt.Equal(resetAt) {
			t.Fatalf("ParseGoogleUltraUsageQuota(snake_case) = (%+v, %v)", q, ok)
		}
	})

	t.Run("positive_remaining_not_exhausted", func(t *testing.T) {
		q, ok := ParseGoogleUltraUsageQuota([]byte(`{"remainingPercentage":100,"resetTime":"2027-01-01T00:00:00Z"}`))
		if !ok || !q.HasRemainingPercent || q.RemainingPercent != 100 || q.Exhausted() {
			t.Fatalf("ParseGoogleUltraUsageQuota(100%%) = (%+v, %v), want Exhausted=false", q, ok)
		}
	})

	for _, bad := range []string{
		`{}`,
		`[]`,
		`not-json`,
		`{"remainingPercentage":"0","resetTime":"2027-01-01T00:00:00Z"}`,
		`{"remainingPercentage":-1,"resetTime":"2027-01-01T00:00:00Z"}`,
		`{"remainingPercentage":101,"resetTime":"2027-01-01T00:00:00Z"}`,
		`{"remainingPercentage":0,"resetTime":"not-a-timestamp"}`,
	} {
		if q, ok := ParseGoogleUltraUsageQuota([]byte(bad)); ok {
			t.Fatalf("ParseGoogleUltraUsageQuota(%s) = (%+v, true), want ok=false", bad, q)
		}
	}
}

func TestGoogleUltraQuotaRetryAfterAndSignals(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	if d := GoogleUltraQuotaRetryAfter(now.Add(16*24*time.Hour), now); d == nil || *d != 16*24*time.Hour {
		t.Fatalf("GoogleUltraQuotaRetryAfter(16d) = %v, want 16d", d)
	}
	if d := GoogleUltraQuotaRetryAfter(now, now); d != nil {
		t.Fatalf("GoogleUltraQuotaRetryAfter(now) = %v, want nil", d)
	}
	if d := GoogleUltraQuotaRetryAfter(now.Add(-time.Minute), now); d != nil {
		t.Fatalf("GoogleUltraQuotaRetryAfter(past) = %v, want nil", d)
	}
	if d := GoogleUltraQuotaRetryAfter(now.Add(GoogleUltraMonthlyResetMaxDelay+time.Second), now); d != nil {
		t.Fatalf("GoogleUltraQuotaRetryAfter(>max) = %v, want nil", d)
	}

	if d := GoogleUltraQuotaSignalRetryAfter(map[string]string{
		"monthly_quota_remaining_percent": "0%",
		"monthly_quota_reset_at":          now.Add(12 * 24 * time.Hour).Format(time.RFC3339),
	}, now); d == nil || *d != 12*24*time.Hour {
		t.Fatalf("GoogleUltraQuotaSignalRetryAfter(exhausted) = %v, want 12d", d)
	}
	if d := GoogleUltraQuotaSignalRetryAfter(map[string]string{
		"monthly_quota_remaining_percent": "50%",
		"monthly_quota_reset_at":          now.Add(12 * 24 * time.Hour).Format(time.RFC3339),
	}, now); d != nil {
		t.Fatalf("GoogleUltraQuotaSignalRetryAfter(50%%) = %v, want nil", d)
	}
}

func TestGoogleUltraUsageCache_TTLNegativeSingleflightAndCancellation(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	curNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	cache := NewGoogleUltraUsageCache()
	cache.SetNowFunc(curNow)

	// Cache key must hash raw credential material and isolate accounts.
	keyA := GoogleUltraUsageCacheKey("auth-1", "https://example.test/v1alpha:getUsagePerUserQuota", "secret-token-A")
	keyB := GoogleUltraUsageCacheKey("auth-1", "https://example.test/v1alpha:getUsagePerUserQuota", "secret-token-B")
	if keyA == keyB {
		t.Fatal("distinct credentials under same auth ID produced identical cache keys")
	}
	if strings.Contains(keyA, "secret-token-A") {
		t.Fatalf("cache key leaked raw credential token: %q", keyA)
	}

	// Positive cache hit and expiration clamped to resetAt when sooner than 2m.
	var calls atomic.Int32
	q1 := GoogleUltraUsageQuota{
		HasRemainingPercent: true,
		RemainingPercent:    0,
		HasResetTime:        true,
		ResetAt:             curNow().Add(45 * time.Second),
	}
	got, ok := cache.Lookup(context.Background(), keyA, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		calls.Add(1)
		return q1, true, false
	})
	if !ok || !got.ResetAt.Equal(q1.ResetAt) || calls.Load() != 1 {
		t.Fatalf("first Lookup = (%+v, %v, calls=%d)", got, ok, calls.Load())
	}
	advance(30 * time.Second)
	got, ok = cache.Lookup(context.Background(), keyA, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		calls.Add(1)
		return GoogleUltraUsageQuota{}, false, false
	})
	if !ok || !got.ResetAt.Equal(q1.ResetAt) || calls.Load() != 1 {
		t.Fatalf("cached Lookup before resetAt = (%+v, %v, calls=%d)", got, ok, calls.Load())
	}
	advance(20 * time.Second) // past 45s resetAt
	q2 := GoogleUltraUsageQuota{HasResetTime: true, ResetAt: curNow().Add(10 * 24 * time.Hour)}
	got, ok = cache.Lookup(context.Background(), keyA, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		calls.Add(1)
		return q2, true, false
	})
	if !ok || !got.ResetAt.Equal(q2.ResetAt) || calls.Load() != 2 {
		t.Fatalf("refetched Lookup after resetAt = (%+v, %v, calls=%d)", got, ok, calls.Load())
	}

	// Negative cache holds for 30s, then re-fetches.
	var negCalls atomic.Int32
	if _, okNeg := cache.Lookup(context.Background(), keyB, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		negCalls.Add(1)
		return GoogleUltraUsageQuota{}, false, true
	}); okNeg {
		t.Fatal("expected negative Lookup to return ok=false")
	}
	if _, okNeg := cache.Lookup(context.Background(), keyB, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		negCalls.Add(1)
		return q2, true, false
	}); okNeg || negCalls.Load() != 1 {
		t.Fatalf("expected negative cache hit: ok=%v calls=%d", okNeg, negCalls.Load())
	}
	advance(31 * time.Second)
	if _, okPos := cache.Lookup(context.Background(), keyB, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		negCalls.Add(1)
		return q2, true, false
	}); !okPos || negCalls.Load() != 2 {
		t.Fatalf("expected negative cache expiry: ok=%v calls=%d", okPos, negCalls.Load())
	}

	// Singleflight: canceling one of two waiters does not cancel the shared fetch;
	// canceling the sole waiter cancels the fetch immediately without caching.
	keyShared := GoogleUltraUsageCacheKey("auth-shared", "https://example.test/v1alpha:getUsagePerUserQuota", "tok-shared")
	started := make(chan struct{})
	release := make(chan struct{})
	var sharedCalls atomic.Int32

	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	var ok1, ok2 bool
	go func() {
		defer wg.Done()
		_, ok1 = cache.Lookup(ctx1, keyShared, func(fctx context.Context) (GoogleUltraUsageQuota, bool, bool) {
			sharedCalls.Add(1)
			close(started)
			select {
			case <-release:
				return q2, true, false
			case <-fctx.Done():
				return GoogleUltraUsageQuota{}, false, true
			}
		})
	}()
	<-started
	go func() {
		defer wg.Done()
		_, ok2 = cache.Lookup(context.Background(), keyShared, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
			sharedCalls.Add(1)
			return GoogleUltraUsageQuota{}, false, false
		})
	}()
	// Wait until the second waiter joins inflight before canceling waiter 1.
	for {
		cache.mu.Lock()
		f := cache.inflight[keyShared]
		joined := f != nil && f.waiters == 2
		cache.mu.Unlock()
		if joined {
			break
		}
		runtime.Gosched()
	}
	cancel1()
	close(release)
	wg.Wait()
	if ok1 {
		t.Fatal("canceled waiter 1 unexpectedly returned ok=true")
	}
	if !ok2 || sharedCalls.Load() != 1 {
		t.Fatalf("remaining waiter 2 failed or duplicated fetch: ok2=%v calls=%d", ok2, sharedCalls.Load())
	}

	// Sole waiter cancellation cancels flightCtx immediately and does not cache.
	keyCancel := GoogleUltraUsageCacheKey("auth-cancel", "https://example.test/v1alpha:getUsagePerUserQuota", "tok-cancel")
	cancelStarted := make(chan struct{})
	flightCanceled := make(chan struct{})
	soleCtx, soleCancel := context.WithCancel(context.Background())
	go func() {
		<-cancelStarted
		soleCancel()
	}()
	if _, okSole := cache.Lookup(soleCtx, keyCancel, func(fctx context.Context) (GoogleUltraUsageQuota, bool, bool) {
		close(cancelStarted)
		<-fctx.Done()
		close(flightCanceled)
		return GoogleUltraUsageQuota{}, false, true
	}); okSole {
		t.Fatal("canceled sole Lookup returned ok=true")
	}
	<-flightCanceled
	// A fresh call immediately afterwards must NOT see a cached negative entry.
	var afterCancelCalls atomic.Int32
	if _, okAfter := cache.Lookup(context.Background(), keyCancel, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		afterCancelCalls.Add(1)
		return q2, true, false
	}); !okAfter || afterCancelCalls.Load() != 1 {
		t.Fatalf("post-cancel Lookup = (ok=%v, calls=%d), want (true, 1)", okAfter, afterCancelCalls.Load())
	}

	// Flight context must be detached from caller context values (e.g. pooled Gin context).
	type callerCtxKey struct{}
	keyDetached := GoogleUltraUsageCacheKey("auth-detached", "https://example.test/v1alpha:getUsagePerUserQuota", "tok-detached")
	callerCtx := context.WithValue(context.Background(), callerCtxKey{}, "caller-only-value")
	var leakedVal any
	if _, okDetached := cache.Lookup(callerCtx, keyDetached, func(fctx context.Context) (GoogleUltraUsageQuota, bool, bool) {
		leakedVal = fctx.Value(callerCtxKey{})
		return q2, true, false
	}); !okDetached {
		t.Fatal("detached Lookup returned ok=false")
	}
	if leakedVal != nil {
		t.Fatalf("flight context leaked caller value: %v", leakedVal)
	}

	// A canceled old flight that returns a valid result after being evicted from
	// inflight must NOT write to the cache or overwrite a newer flight's entry.
	keyEvicted := GoogleUltraUsageCacheKey("auth-evicted", "https://example.test/v1alpha:getUsagePerUserQuota", "tok-evicted")
	staleQuota := GoogleUltraUsageQuota{HasResetTime: true, ResetAt: curNow().Add(2 * 24 * time.Hour)}
	freshQuota := GoogleUltraUsageQuota{HasResetTime: true, ResetAt: curNow().Add(20 * 24 * time.Hour)}
	oldStarted := make(chan struct{})
	oldRelease := make(chan struct{})
	oldDone := make(chan struct{})
	oldCtx, oldCancel := context.WithCancel(context.Background())

	go func() {
		defer close(oldDone)
		_, _ = cache.Lookup(oldCtx, keyEvicted, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
			close(oldStarted)
			<-oldRelease
			return staleQuota, true, false
		})
	}()
	<-oldStarted
	cache.mu.Lock()
	oldFlight := cache.inflight[keyEvicted]
	cache.mu.Unlock()
	if oldFlight == nil {
		t.Fatal("expected old flight to be registered in inflight map")
	}
	oldCancel()
	<-oldDone

	// Start and complete a newer flight for the same key before the evicted old fetch finishes.
	gotFresh, okFresh := cache.Lookup(context.Background(), keyEvicted, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		return freshQuota, true, false
	})
	if !okFresh || !gotFresh.ResetAt.Equal(freshQuota.ResetAt) {
		t.Fatalf("fresh Lookup = (%+v, %v), want ResetAt=%v", gotFresh, okFresh, freshQuota.ResetAt)
	}

	// Let the evicted old goroutine finish and wait deterministically on oldFlight.done.
	close(oldRelease)
	<-oldFlight.done
	gotCached, okCached := cache.Lookup(context.Background(), keyEvicted, func(context.Context) (GoogleUltraUsageQuota, bool, bool) {
		t.Error("unexpected refetch; fresh entry should still be cached")
		return GoogleUltraUsageQuota{}, false, false
	})
	if !okCached || !gotCached.ResetAt.Equal(freshQuota.ResetAt) {
		t.Fatalf("cached entry after evicted flight = (%+v, %v), want fresh ResetAt=%v", gotCached, okCached, freshQuota.ResetAt)
	}
}

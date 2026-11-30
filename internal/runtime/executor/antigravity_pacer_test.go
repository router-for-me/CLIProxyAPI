package executor

import (
	"context"
	"testing"
	"time"
)

func TestAntigravityRateLimiterDisabled(t *testing.T) {
	if antigravityRateLimiter("acct", 0) != nil {
		t.Fatal("rpm=0 must disable pacing")
	}
	if antigravityRateLimiter("", 60) != nil {
		t.Fatal("empty authID must disable pacing")
	}
}

func TestAntigravityRateLimiterStableAndDistinct(t *testing.T) {
	a := antigravityRateLimiter("acct-pace", 60)
	b := antigravityRateLimiter("acct-pace", 60)
	if a == nil || a != b {
		t.Fatal("same (auth,rpm) must return the same shared limiter")
	}
	if c := antigravityRateLimiter("acct-pace", 120); c == a {
		t.Fatal("different rpm must yield a different limiter")
	}
	if d := antigravityRateLimiter("other-acct", 60); d == a {
		t.Fatal("different credential must yield a different limiter")
	}
}

func TestAntigravityRateLimiterThrottles(t *testing.T) {
	// 60 rpm => 1 token/sec, burst rpm/6 = 10. Draining the burst then one more
	// Wait must block for a measurable interval.
	lim := antigravityRateLimiter("acct-throttle", 60)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		if err := lim.Wait(ctx); err != nil {
			t.Fatalf("burst token %d unexpectedly blocked: %v", i, err)
		}
	}
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	// The 11th token at 1/sec is not yet available; Wait must hit the deadline.
	if err := lim.Wait(cctx); err == nil {
		t.Fatalf("expected throttling to block past the burst, but Wait returned after %s", time.Since(start))
	}
}

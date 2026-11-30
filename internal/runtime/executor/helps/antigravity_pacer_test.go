package helps

import (
	"context"
	"errors"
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

func TestAcquireAntigravityPaceThrottlesAndReturnsContextError(t *testing.T) {
	// 60 rpm => 1 token/sec, burst rpm/6 = 10. Draining the burst then one more
	// acquire must block until the context actually ends.
	const id = "acct-throttle"
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		if err := AcquireAntigravityPace(ctx, id, 60); err != nil {
			t.Fatalf("burst token %d unexpectedly failed: %v", i, err)
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := AcquireAntigravityPace(cctx, id, 60)
	elapsed := time.Since(start)
	// The next token is ~1s away, past the 300ms deadline. Unlike
	// rate.Limiter.Wait (which fails immediately with a non-context error), the
	// pacer must really wait and then surface the context's own error so the
	// caller treats it as request-scoped rather than a credential failure.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("pacer returned after %s; it must block until the deadline instead of failing fast", elapsed)
	}
}

func TestAcquireAntigravityPaceDisabled(t *testing.T) {
	if err := AcquireAntigravityPace(context.Background(), "acct", 0); err != nil {
		t.Fatalf("rpm=0 must be a no-op, got %v", err)
	}
	if err := AcquireAntigravityPace(context.Background(), "", 60); err != nil {
		t.Fatalf("empty credential id must be a no-op, got %v", err)
	}
}

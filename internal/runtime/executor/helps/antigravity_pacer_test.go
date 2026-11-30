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

func TestAcquireAntigravityPaceCancelledWaiterFreesItsSlot(t *testing.T) {
	// 600 rpm => 100ms interval, burst 100. Use rpm=6 instead: interval 10s,
	// burst 1, so a queued waiter that cancels must not delay the next one.
	const id = "acct-reclaim"
	if err := AcquireAntigravityPace(context.Background(), id, 6); err != nil {
		t.Fatalf("burst token failed: %v", err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- AcquireAntigravityPace(cctx, id, 6) }()
	// Wait until the first waiter is queued.
	p := antigravityRateLimiter(id, 6)
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.queue)
		p.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter never queued")
		}
		time.Sleep(time.Millisecond)
	}
	second := make(chan error, 1)
	go func() { second <- AcquireAntigravityPace(context.Background(), id, 6) }()
	for {
		p.mu.Lock()
		n := len(p.queue)
		p.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second waiter never queued")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first waiter: want context.Canceled, got %v", err)
	}
	// The cancelled waiter left the queue, so the second is now head: it is
	// served after one interval, not two.
	p.mu.Lock()
	n := len(p.queue)
	p.mu.Unlock()
	if n != 1 {
		t.Fatalf("queue length after cancel = %d, want 1", n)
	}
	select {
	case <-second:
		t.Fatal("second waiter must still be waiting for its token")
	case <-time.After(50 * time.Millisecond):
	}
}

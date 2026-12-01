package helps

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

type fakePacerTimer struct {
	clock   *fakePacerClock
	due     time.Time
	f       func()
	stopped bool
}

func (t *fakePacerTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

type fakePacerClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakePacerTimer
}

func newFakePacerClock() *fakePacerClock {
	return &fakePacerClock{now: time.Unix(1700000000, 0)}
}

func (c *fakePacerClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakePacerClock) AfterFunc(d time.Duration, f func()) pacerTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakePacerTimer{clock: c, due: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

// advance moves time forward and fires every live timer that became due.
func (c *fakePacerClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakePacerTimer
	for _, t := range c.timers {
		if !t.stopped && !t.due.After(c.now) {
			t.stopped = true
			due = append(due, t)
		}
	}
	c.mu.Unlock()
	for _, t := range due {
		t.f()
	}
}

func (c *fakePacerClock) liveTimers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

func startAcquire(ctx context.Context, p *antigravityPacer) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- p.acquire(ctx) }()
	return ch
}

// waitQueued yields until n waiters are queued; it relies on scheduling only.
func waitQueued(p *antigravityPacer, n int) {
	for p.queueLen() != n {
		runtime.Gosched()
	}
}

func TestPacerRegistryDisabledAndSharedPerAuth(t *testing.T) {
	r := newPacerRegistry(newFakePacerClock())
	if r.get("a", 0) != nil || r.get("", 60) != nil {
		t.Fatal("rpm<=0 or empty auth id must disable pacing")
	}
	a := r.get("a", 60)
	if a == nil || a != r.get("a", 60) {
		t.Fatal("same auth must share one pacer")
	}
	if r.get("b", 60) == a {
		t.Fatal("different auth must get a different pacer")
	}
}

func TestPacerRegistryRPMChangeResetsInPlace(t *testing.T) {
	r := newPacerRegistry(newFakePacerClock())
	a := r.get("a", 60)
	for i := 1; i <= 5; i++ {
		_ = r.get("a", 60+i)
	}
	if got := r.get("a", 120); got != a {
		t.Fatal("rpm change must reuse the credential's pacer")
	}
	if len(r.pacers) != 1 {
		t.Fatalf("registry size = %d, want 1", len(r.pacers))
	}
	if a.rpm != 120 || a.interval != 500*time.Millisecond || a.burst != 20 {
		t.Fatalf("pacer not reconfigured: rpm=%d interval=%s burst=%v", a.rpm, a.interval, a.burst)
	}
}

func TestPacerBurstThenRefill(t *testing.T) {
	clock := newFakePacerClock()
	p := newAntigravityPacer(clock, 60) // 1 token/s, burst 10
	for i := 0; i < 10; i++ {
		if err := p.acquire(context.Background()); err != nil {
			t.Fatalf("burst token %d: %v", i, err)
		}
	}
	done := startAcquire(context.Background(), p)
	waitQueued(p, 1)
	select {
	case <-done:
		t.Fatal("acquire must block once the burst is drained")
	default:
	}
	clock.advance(999 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("token granted before it refilled")
	default:
	}
	clock.advance(time.Millisecond)
	if err := <-done; err != nil {
		t.Fatalf("acquire after refill: %v", err)
	}
}

func TestPacerFIFOOrder(t *testing.T) {
	clock := newFakePacerClock()
	p := newAntigravityPacer(clock, 1) // burst 1, one token per minute
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := startAcquire(context.Background(), p)
	waitQueued(p, 1)
	second := startAcquire(context.Background(), p)
	waitQueued(p, 2)
	clock.advance(time.Minute)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	select {
	case <-second:
		t.Fatal("second waiter must wait for its own token")
	default:
	}
	clock.advance(time.Minute)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
}

func TestPacerCancelledWaiterFreesItsPlace(t *testing.T) {
	clock := newFakePacerClock()
	p := newAntigravityPacer(clock, 1)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancelled := startAcquire(ctx, p)
	waitQueued(p, 1)
	live := startAcquire(context.Background(), p)
	waitQueued(p, 2)

	cancel()
	if err := <-cancelled; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter error = %v, want context.Canceled", err)
	}
	if p.queueLen() != 1 {
		t.Fatalf("queue length = %d, want 1 after cancellation", p.queueLen())
	}
	// The live waiter is served by the first refill, not the second.
	clock.advance(time.Minute)
	if err := <-live; err != nil {
		t.Fatal(err)
	}
}

func TestPacerCancelLastWaiterStopsTimer(t *testing.T) {
	clock := newFakePacerClock()
	p := newAntigravityPacer(clock, 1)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := startAcquire(ctx, p)
	waitQueued(p, 1)
	cancel()
	<-done
	if n := clock.liveTimers(); n != 0 {
		t.Fatalf("live timers = %d, want 0 once the queue is empty", n)
	}
}

func TestPacerAlreadyCancelledContextConsumesNothing(t *testing.T) {
	p := newAntigravityPacer(newFakePacerClock(), 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if err := p.acquire(context.Background()); err != nil {
		t.Fatalf("token must still be available: %v", err)
	}
}

func TestPacerGrantedThenCancelledTokenIsReturned(t *testing.T) {
	clock := newFakePacerClock()
	p := newAntigravityPacer(clock, 1)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Grant a token to a waiter, then cancel it as if its context ended in the
	// same instant: the token must go back to the bucket.
	w := &pacerWaiter{ready: make(chan struct{})}
	p.mu.Lock()
	p.queue = append(p.queue, w)
	p.mu.Unlock()
	clock.advance(time.Minute)
	p.mu.Lock()
	p.dispatchLocked()
	granted := w.granted
	p.mu.Unlock()
	if !granted {
		t.Fatal("waiter should have been granted a token")
	}
	p.cancelWaiter(w)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatalf("returned token must be reusable: %v", err)
	}
}

func TestPacerRPMChangeWithQueuedWaiter(t *testing.T) {
	clock := newFakePacerClock()
	r := newPacerRegistry(clock)
	p := r.get("a", 1)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := startAcquire(context.Background(), p)
	waitQueued(p, 1)
	r.get("a", 60) // interval drops to 1s; the pending timer is re-armed
	clock.advance(time.Second)
	if err := <-done; err != nil {
		t.Fatalf("waiter must be served under the new rate: %v", err)
	}
}

func TestPacerCancellationWinsWhenGrantAndCancelRace(t *testing.T) {
	clock := newFakePacerClock()
	p := newAntigravityPacer(clock, 1)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A waiter whose token was granted at the same instant its context ended:
	// both select arms are ready. Cancellation must win and the token must return.
	w := &pacerWaiter{ready: make(chan struct{}), granted: true}
	close(w.ready)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.waitGranted(ctx, w); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitGranted() = %v, want context.Canceled", err)
	}
	if err := p.acquire(context.Background()); err != nil {
		t.Fatalf("token granted to a cancelled waiter must be reusable: %v", err)
	}
}

func TestPacerRegistryDisableDrainsQueuedWaiters(t *testing.T) {
	clock := newFakePacerClock()
	r := newPacerRegistry(clock)
	p := r.get("a", 1)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := startAcquire(context.Background(), p)
	waitQueued(p, 1)
	// Pacing is disabled by a reload: the queued waiter must be released at once,
	// without any clock advance, instead of waiting out the former rate.
	r.applyAll(0)
	if err := <-done; err != nil {
		t.Fatalf("drained waiter must succeed, got %v", err)
	}
	if p.queueLen() != 0 {
		t.Fatalf("queue length after drain = %d, want 0", p.queueLen())
	}
	if clock.liveTimers() != 0 {
		t.Fatal("drain must stop the pending timer")
	}
}

func TestPacerRefundReturnsTokenAndServesNextWaiter(t *testing.T) {
	clock := newFakePacerClock()
	r := newPacerRegistry(clock)
	p := r.get("a", 1)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := startAcquire(context.Background(), p)
	waitQueued(p, 1)
	r.refund("a")
	if err := <-done; err != nil {
		t.Fatalf("refunded token must serve the queued waiter, got %v", err)
	}
	r.refund("unknown") // no pacer for the credential: must be a no-op
}

func TestPacerRegistryApplyAllUpdatesRate(t *testing.T) {
	r := newPacerRegistry(newFakePacerClock())
	a := r.get("a", 60)
	r.applyAll(120)
	if a.rpm != 120 {
		t.Fatalf("reload must update existing pacers in place, rpm = %d", a.rpm)
	}
}

func TestAcquireWithDisabledRateDoesNotDrainEnabledPacer(t *testing.T) {
	const id = "stale-disabled-caller"
	p := antigravityPacers.get(id, 1)
	t.Cleanup(p.drain)
	if err := p.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := startAcquire(context.Background(), p)
	waitQueued(p, 1)
	// A request still running on a replaced zero-RPM executor must not release the
	// queue built under the newly enabled limit.
	if err := AcquireAntigravityPace(context.Background(), id, 0); err != nil {
		t.Fatalf("disabled acquire must be a no-op, got %v", err)
	}
	if p.queueLen() != 1 {
		t.Fatalf("queue length = %d, want 1: a stale disabled caller drained the pacer", p.queueLen())
	}
	p.drain()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

package helps

import (
	"context"
	"sync"
	"time"
)

// pacerClock abstracts time so the pacer can be driven deterministically in tests.
type pacerClock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) pacerTimer
}

type pacerTimer interface {
	Stop() bool
}

type realPacerClock struct{}

func (realPacerClock) Now() time.Time { return time.Now() }

func (realPacerClock) AfterFunc(d time.Duration, f func()) pacerTimer {
	return time.AfterFunc(d, f)
}

// AntigravityPacerRegistry holds one FIFO token bucket per credential for
// antigravity.rate-limit.rpm. A registry is owned by one service: only that
// service's configuration (re)load writes the rate (SetRPM), and the request path
// only reads it (Acquire). A request still running on a replaced executor
// therefore cannot restore a retired rate, and two embedded services never touch
// each other's queues. Entries are a few words each and bounded by the number of
// credentials that were ever paced, so they are not released on removal.
type AntigravityPacerRegistry struct {
	mu     sync.Mutex
	clock  pacerClock
	rpm    int
	pacers map[string]*antigravityPacer
}

// NewAntigravityPacerRegistry returns an empty registry with pacing disabled
// until SetRPM is called with a positive rate.
func NewAntigravityPacerRegistry() *AntigravityPacerRegistry {
	return newPacerRegistry(realPacerClock{})
}

func newPacerRegistry(clock pacerClock) *AntigravityPacerRegistry {
	return &AntigravityPacerRegistry{clock: clock, pacers: make(map[string]*antigravityPacer)}
}

// SetRPM applies a (re)loaded rate. A positive rpm updates every existing pacer
// in place (queued waiters continue under the new rate); rpm <= 0 disables
// pacing and drains every queue so no request stays waiting at the former rate.
func (r *AntigravityPacerRegistry) SetRPM(rpm int) {
	if r == nil {
		return
	}
	if rpm < 0 {
		rpm = 0
	}
	r.mu.Lock()
	if r.rpm == rpm {
		r.mu.Unlock()
		return
	}
	r.rpm = rpm
	pacers := make([]*antigravityPacer, 0, len(r.pacers))
	for _, p := range r.pacers {
		pacers = append(pacers, p)
	}
	r.mu.Unlock()
	for _, p := range pacers {
		if rpm <= 0 {
			p.drain()
		} else {
			p.setRPM(rpm)
		}
	}
}

// get returns the pacer for authID at the registry's current rate, or nil when
// pacing is disabled or authID is empty. It never changes the rate.
func (r *AntigravityPacerRegistry) get(authID string) *antigravityPacer {
	if r == nil || authID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rpm <= 0 {
		return nil
	}
	p, ok := r.pacers[authID]
	if !ok {
		p = newAntigravityPacer(r.clock, r.rpm)
		r.pacers[authID] = p
	}
	return p
}

// Acquire blocks until the credential's budget allows one more client request,
// honoring context cancellation. It is a no-op when the registry is nil, pacing
// is disabled or authID is empty. The only error it returns is ctx.Err(), which
// callers treat as request-scoped rather than a credential failure.
func (r *AntigravityPacerRegistry) Acquire(ctx context.Context, authID string) error {
	p := r.get(authID)
	if p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return p.acquire(ctx)
}

// Refund returns one unused permit for authID, for a request that acquired a
// permit and was then rejected locally before any upstream send.
func (r *AntigravityPacerRegistry) Refund(authID string) {
	if r == nil || authID == "" {
		return
	}
	r.mu.Lock()
	p := r.pacers[authID]
	r.mu.Unlock()
	if p != nil {
		p.refund()
	}
}

// antigravityPacer is a FIFO token bucket. Waiters are served in arrival order
// as tokens refill; a waiter that gives up (context cancelled) leaves the queue,
// so later waiters move forward instead of inheriting a slot that will never be
// used.
type antigravityPacer struct {
	clock pacerClock

	mu       sync.Mutex
	rpm      int
	interval time.Duration
	burst    float64
	tokens   float64
	last     time.Time
	queue    []*pacerWaiter
	timer    pacerTimer
	timerGen uint64
}

type pacerWaiter struct {
	ready   chan struct{}
	granted bool
}

func newAntigravityPacer(clock pacerClock, rpm int) *antigravityPacer {
	p := &antigravityPacer{clock: clock, last: clock.Now()}
	p.applyRPMLocked(rpm)
	p.tokens = p.burst
	return p
}

// applyRPMLocked derives the refill interval and burst from rpm. The burst is
// about ten seconds worth of requests (at least one) so brief bursts are
// tolerated while the sustained rate holds.
func (p *antigravityPacer) applyRPMLocked(rpm int) {
	p.rpm = rpm
	p.interval = time.Minute / time.Duration(rpm)
	if p.interval <= 0 {
		p.interval = time.Nanosecond
	}
	burst := rpm / 6
	if burst < 1 {
		burst = 1
	}
	p.burst = float64(burst)
}

// setRPM updates the rate in place when it differs from the current one.
// Queued waiters continue under the new rate.
func (p *antigravityPacer) setRPM(rpm int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rpm == rpm {
		return
	}
	p.refillLocked()
	p.applyRPMLocked(rpm)
	if p.tokens > p.burst {
		p.tokens = p.burst
	}
	p.stopTimerLocked()
	p.dispatchLocked()
}

func (p *antigravityPacer) refillLocked() {
	now := p.clock.Now()
	if elapsed := now.Sub(p.last); elapsed > 0 {
		p.tokens += float64(elapsed) / float64(p.interval)
		if p.tokens > p.burst {
			p.tokens = p.burst
		}
		p.last = now
	}
}

func (p *antigravityPacer) stopTimerLocked() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.timerGen++
}

// dispatchLocked grants tokens to queued waiters in order and arms a timer for
// the next token while waiters remain.
func (p *antigravityPacer) dispatchLocked() {
	p.refillLocked()
	for len(p.queue) > 0 && p.tokens >= 1 {
		w := p.queue[0]
		p.queue = p.queue[1:]
		p.tokens--
		w.granted = true
		close(w.ready)
	}
	if len(p.queue) == 0 {
		p.stopTimerLocked()
		return
	}
	if p.timer != nil {
		return
	}
	wait := time.Duration((1 - p.tokens) * float64(p.interval))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	gen := p.timerGen
	p.timer = p.clock.AfterFunc(wait, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.timerGen != gen {
			return
		}
		p.timer = nil
		p.dispatchLocked()
	})
}

// drain grants every queued waiter immediately and refills the bucket. It is used
// when pacing is disabled so no request stays queued at the former rate.
func (p *antigravityPacer) drain() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopTimerLocked()
	for _, w := range p.queue {
		w.granted = true
		close(w.ready)
	}
	p.queue = nil
	p.tokens = p.burst
	p.last = p.clock.Now()
}

// refund returns one unused token to the bucket (for example when a granted
// request is rejected locally before it is sent) and serves the next waiter.
func (p *antigravityPacer) refund() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokens++
	if p.tokens > p.burst {
		p.tokens = p.burst
	}
	p.dispatchLocked()
}

func (p *antigravityPacer) queueLen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queue)
}

// cancelWaiter removes a waiter that gave up. A token that was granted
// concurrently with the cancellation is returned to the bucket.
func (p *antigravityPacer) cancelWaiter(w *pacerWaiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.granted {
		p.tokens++
		if p.tokens > p.burst {
			p.tokens = p.burst
		}
	} else {
		for i, q := range p.queue {
			if q == w {
				p.queue = append(p.queue[:i], p.queue[i+1:]...)
				break
			}
		}
	}
	p.dispatchLocked()
}

// acquire blocks until one token is available or ctx ends.
func (p *antigravityPacer) acquire(ctx context.Context) error {
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}
	p.mu.Lock()
	p.refillLocked()
	if len(p.queue) == 0 && p.tokens >= 1 {
		p.tokens--
		p.mu.Unlock()
		return nil
	}
	w := &pacerWaiter{ready: make(chan struct{})}
	p.queue = append(p.queue, w)
	p.dispatchLocked()
	p.mu.Unlock()

	return p.waitGranted(ctx, w)
}

// waitGranted waits for w to be granted a token or for ctx to end. When both are
// ready at once, cancellation wins: the already-granted token is returned to the
// bucket instead of being spent on a request that will not be sent.
func (p *antigravityPacer) waitGranted(ctx context.Context, w *pacerWaiter) error {
	select {
	case <-w.ready:
		if errCtx := ctx.Err(); errCtx != nil {
			p.cancelWaiter(w)
			return errCtx
		}
		return nil
	case <-ctx.Done():
		p.cancelWaiter(w)
		return ctx.Err()
	}
}

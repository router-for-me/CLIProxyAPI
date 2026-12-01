package helps

import (
	"context"
	"errors"
	"net/http"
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

// antigravityPacers holds one pacer per credential ID. The configured rpm lives
// inside the pacer and is updated in place when it changes, so config reloads
// never accumulate one limiter per (credential, rpm). Entries are a few words
// each and bounded by the number of credentials that were ever paced, so they
// are not released on credential removal.
var antigravityPacers = newPacerRegistry(realPacerClock{})

type pacerRegistry struct {
	mu     sync.Mutex
	clock  pacerClock
	pacers map[string]*antigravityPacer
}

func newPacerRegistry(clock pacerClock) *pacerRegistry {
	return &pacerRegistry{clock: clock, pacers: make(map[string]*antigravityPacer)}
}

// get returns the pacer for authID configured for rpm, or nil when pacing is
// disabled (rpm <= 0 or empty authID).
func (r *pacerRegistry) get(authID string, rpm int) *antigravityPacer {
	if rpm <= 0 || authID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.pacers[authID]
	if !ok {
		p = newAntigravityPacer(r.clock, rpm)
		r.pacers[authID] = p
		return p
	}
	p.setRPM(rpm)
	return p
}

// applyAll applies a reloaded rpm to every existing pacer: a positive rpm updates
// each pacer in place, and rpm <= 0 drains them so no waiter stays queued at the
// former rate. Only the reload owner calls it, so a request still running on a
// replaced executor can never drain pacers created under the new configuration.
func (r *pacerRegistry) applyAll(rpm int) {
	r.mu.Lock()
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

// refund returns one token to the pacer of authID, if any.
func (r *pacerRegistry) refund(authID string) {
	if authID == "" {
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

// AcquireAntigravityPace blocks until the credential's request budget allows one
// more client-driven upstream send, honoring context cancellation. It is a no-op
// when pacing is disabled (rpm <= 0) or authID is empty. The only error it can
// return is ctx.Err(), which callers treat as request-scoped rather than a
// credential failure.
func AcquireAntigravityPace(ctx context.Context, authID string, rpm int) error {
	if rpm <= 0 {
		return nil
	}
	p := antigravityPacers.get(authID, rpm)
	if p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return p.acquire(ctx)
}

// RefundAntigravityPace returns one token to the credential's pacer. It is used
// when a request that already acquired a token is rejected locally before any
// upstream send, so it does not consume budget.
func RefundAntigravityPace(authID string) {
	antigravityPacers.refund(authID)
}

type antigravityPostPaceGuardKey struct{}

// WithAntigravityPostPaceGuard attaches a check that paced sends outside the
// executor's own choke point (for example grounding rewrite calls) run right
// after their permit is granted, to catch state that changed while queued: a
// non-nil error (such as a pool-wide TOS pause) cancels the send, and a non-empty
// token replaces a bearer token that may have expired during the wait.
func WithAntigravityPostPaceGuard(ctx context.Context, guard func() (string, error)) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, antigravityPostPaceGuardKey{}, guard)
}

func runAntigravityPostPaceGuard(ctx context.Context) (string, error) {
	if guard, ok := ctx.Value(antigravityPostPaceGuardKey{}).(func() (string, error)); ok && guard != nil {
		return guard()
	}
	return "", nil
}

// ApplyAntigravityPacingConfig propagates a (re)loaded rate to all existing
// per-credential pacers. It is called by the configuration owner when a new
// executor is built, never from the request path.
func ApplyAntigravityPacingConfig(rpm int) {
	antigravityPacers.applyAll(rpm)
}

// WithAntigravityPacedRedirects returns a copy of client whose redirect hook
// acquires one pacing permit per followed hop, because http.Client replays the
// request for same-origin 307/308 redirects and each hop is a physical send.
func WithAntigravityPacedRedirects(client *http.Client, authID string, rpm int) *http.Client {
	if client == nil || rpm <= 0 || authID == "" {
		return client
	}
	copied := *client
	previous := copied.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if errPace := AcquireAntigravityPace(req.Context(), authID, rpm); errPace != nil {
			return errPace
		}
		if previous != nil {
			return previous(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &copied
}

package helps

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// antigravityPacers holds one pacer per (credential, rpm). Keying on rpm as well
// as the credential ID means a config reload that changes the rate transparently
// starts using a fresh pacer; stale entries are simply unused.
var antigravityPacers sync.Map // map[string]*antigravityPacer

// antigravityPacer is a FIFO token bucket. Waiters are served in arrival order
// as tokens refill; a waiter that gives up (context cancelled) simply leaves the
// queue, so later waiters move forward immediately instead of inheriting a slot
// that will never be used.
type antigravityPacer struct {
	mu       sync.Mutex
	interval time.Duration
	burst    float64
	tokens   float64
	last     time.Time
	queue    []*pacerWaiter
	timerOn  bool
}

type pacerWaiter struct {
	ready   chan struct{}
	granted bool
}

// antigravityRateLimiter returns the shared pacer for a credential at the given
// requests-per-minute, or nil when pacing is disabled.
func antigravityRateLimiter(authID string, rpm int) *antigravityPacer {
	if rpm <= 0 || authID == "" {
		return nil
	}
	key := authID + "\x00" + strconv.Itoa(rpm)
	if v, ok := antigravityPacers.Load(key); ok {
		return v.(*antigravityPacer)
	}
	// Allow a small burst (~10s worth, at least 1) so brief bursts are tolerated
	// while the sustained rate holds.
	burst := rpm / 6
	if burst < 1 {
		burst = 1
	}
	p := &antigravityPacer{
		interval: time.Minute / time.Duration(rpm),
		burst:    float64(burst),
		tokens:   float64(burst),
		last:     time.Now(),
	}
	actual, _ := antigravityPacers.LoadOrStore(key, p)
	return actual.(*antigravityPacer)
}

// refillLocked adds the tokens accrued since the last update.
func (p *antigravityPacer) refillLocked(now time.Time) {
	if elapsed := now.Sub(p.last); elapsed > 0 {
		p.tokens += float64(elapsed) / float64(p.interval)
		if p.tokens > p.burst {
			p.tokens = p.burst
		}
		p.last = now
	}
}

// dispatchLocked grants tokens to queued waiters in order and arms a timer for
// the next token when waiters remain.
func (p *antigravityPacer) dispatchLocked() {
	p.refillLocked(time.Now())
	for len(p.queue) > 0 && p.tokens >= 1 {
		w := p.queue[0]
		p.queue = p.queue[1:]
		p.tokens--
		w.granted = true
		close(w.ready)
	}
	if len(p.queue) == 0 || p.timerOn {
		return
	}
	wait := time.Duration((1 - p.tokens) * float64(p.interval))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	p.timerOn = true
	time.AfterFunc(wait, func() {
		p.mu.Lock()
		p.timerOn = false
		p.dispatchLocked()
		p.mu.Unlock()
	})
}

// AcquireAntigravityPace blocks until the credential's rate budget allows one
// more request, honoring context cancellation. It is a no-op when pacing is
// disabled (rpm <= 0) or the credential id is empty.
//
// It truly waits when the next token falls after the caller's deadline instead
// of failing fast with a non-context error, so the only error it can return is
// ctx.Err() once the context actually ends; callers treat that as request-scoped
// rather than a credential failure. A cancelled waiter leaves the queue (or
// returns an already-granted token), so a request that never sends does not
// consume an interval.
func AcquireAntigravityPace(ctx context.Context, authID string, rpm int) error {
	p := antigravityRateLimiter(authID, rpm)
	if p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}
	p.mu.Lock()
	p.refillLocked(time.Now())
	if len(p.queue) == 0 && p.tokens >= 1 {
		p.tokens--
		p.mu.Unlock()
		return nil
	}
	w := &pacerWaiter{ready: make(chan struct{})}
	p.queue = append(p.queue, w)
	p.dispatchLocked()
	p.mu.Unlock()

	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		if w.granted {
			// Granted concurrently with cancellation: return the unused token.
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
		p.mu.Unlock()
		return ctx.Err()
	}
}

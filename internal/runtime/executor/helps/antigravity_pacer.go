package helps

import (
	"context"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// antigravityPacers holds one token-bucket limiter per (credential, rpm). Keying
// on rpm as well as the credential ID means a config reload that changes the rate
// transparently starts using a fresh limiter; stale entries are simply unused.
var antigravityPacers sync.Map // map[string]*rate.Limiter

// antigravityRateLimiter returns the shared limiter for a credential at the given
// requests-per-minute, or nil when pacing is disabled.
func antigravityRateLimiter(authID string, rpm int) *rate.Limiter {
	if rpm <= 0 || authID == "" {
		return nil
	}
	key := authID + "\x00" + strconv.Itoa(rpm)
	if v, ok := antigravityPacers.Load(key); ok {
		return v.(*rate.Limiter)
	}
	// Convert requests/minute to tokens/second. Allow a small burst (~10s worth,
	// at least 1) so brief bursts are tolerated while the sustained rate holds.
	burst := rpm / 6
	if burst < 1 {
		burst = 1
	}
	lim := rate.NewLimiter(rate.Limit(float64(rpm)/60.0), burst)
	actual, _ := antigravityPacers.LoadOrStore(key, lim)
	return actual.(*rate.Limiter)
}

// AcquireAntigravityPace blocks until the credential's rate budget allows one
// more request, honoring context cancellation. It is a no-op when pacing is
// disabled (rpm <= 0) or the credential id is empty.
//
// It deliberately does not use rate.Limiter.Wait: when the next token falls
// after the caller's deadline, Wait fails immediately with a plain "would
// exceed context deadline" error while ctx.Err() is still nil, which upstream
// retry logic would misread as a credential failure (and cool the credential)
// although no upstream attempt happened. Instead it reserves a token and truly
// waits; the only error it can return is ctx.Err() once the context actually
// ends, which callers already treat as request-scoped.
func AcquireAntigravityPace(ctx context.Context, authID string, rpm int) error {
	lim := antigravityRateLimiter(authID, rpm)
	if lim == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}
	reservation := lim.Reserve()
	if !reservation.OK() {
		// Burst is always >= 1, so a single-token reservation cannot fail;
		// stay permissive rather than blocking forever if it ever does.
		return nil
	}
	delay := reservation.Delay()
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		// Return the unused token so a cancelled request does not starve the
		// credential's next request.
		reservation.Cancel()
		return ctx.Err()
	}
}

// AntigravityRateLimiterForTest exposes the shared limiter for unit tests.
func AntigravityRateLimiterForTest(authID string, rpm int) *rate.Limiter {
	return antigravityRateLimiter(authID, rpm)
}

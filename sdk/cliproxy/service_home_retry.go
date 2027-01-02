package cliproxy

import (
	"context"
	"errors"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
)

const (
	homeSubscriberRetryInitial    = time.Second
	homeSubscriberFailoverInitial = 100 * time.Millisecond
	homeSubscriberRetryMaximum    = 30 * time.Second
	homeSubscriberStablePeriod    = 30 * time.Second
)

// homeSubscriberRetryBackoff belongs to the supervisor, not a replaceable client.
// Short-lived successful subscriptions and Home switches must not reset failures.
type homeSubscriberRetryBackoff struct {
	delay        time.Duration
	startupUntil time.Time
	cleanupUntil time.Time
}

func (b *homeSubscriberRetryBackoff) afterLifetime(client *home.Client, err error, mustDrain bool, publishedAt *time.Time, endedAt time.Time, random float64) time.Duration {
	var healthyFor time.Duration
	if publishedAt != nil {
		healthyFor = endedAt.Sub(*publishedAt)
		b.startupUntil = time.Time{}
		b.cleanupUntil = time.Time{}
	}
	if client.AmbiguousDispatch() {
		b.cleanupUntil = endedAt.Add(time.Minute)
	}
	initial, maximum := homeSubscriberRetryInitial, homeSubscriberRetryMaximum
	switch {
	case errors.Is(err, home.ErrRebalanceRequested):
		initial = 0
	case !mustDrain && client.FastFailover():
		initial = homeSubscriberFailoverInitial
	case endedAt.Before(b.cleanupUntil) && home.IsMembershipConflictError(err):
		// After a drain, poll for safe release at Home's cleanup cadence.
		// A persistent duplicate certificate still gets the ordinary backoff.
		maximum = min(maximum, max(initial, client.LimiterConfig().CleanupInterval))
	}
	// A target change only shortens the initial delay. Bound the accumulated
	// delay across mixed transient failures until first publication or expiry.
	if endedAt.Before(b.startupUntil) && home.IsTransientSubscriptionError(err) {
		maximum = min(maximum, 2*time.Second)
	}
	return b.next(healthyFor, initial, maximum, random)
}

func (b *homeSubscriberRetryBackoff) next(healthyFor, initial, maximum time.Duration, random float64) time.Duration {
	if healthyFor >= homeSubscriberStablePeriod {
		b.delay = 0
	}
	if initial == 0 {
		return 0
	}
	// A different target shortens only the initial wait. Alternating between
	// unreachable or flapping Homes must still grow the supervisor backoff.
	b.delay = min(max(initial, b.delay*2), maximum)
	// Equal jitter keeps a nonzero quiet period even when failures are immediate.
	return b.delay/2 + time.Duration(random*float64(b.delay/2))
}

// waitForHomeReconnect spends only the existing retry delay. A fast failure
// leaves room for one more PING after a brief outage. A silent peer never
// holds up the standby or causes two concurrent probes.
func waitForHomeReconnect(ctx context.Context, delay time.Duration, probe func(context.Context) *home.Client) *home.Client {
	if delay <= 0 {
		return nil
	}
	if probe == nil {
		waitForHomeSubscriberRetry(ctx, delay)
		return nil
	}
	retryAt := time.Now().Add(delay)
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan *home.Client, 1)
	go func() {
		if probeCtx.Err() != nil || !time.Now().Before(retryAt) {
			return
		}
		candidate := probe(probeCtx)
		if candidate == nil {
			secondAt := retryAt.Add(-delay / 3)
			if !waitForHomeSubscriberRetry(probeCtx, time.Until(secondAt)) || !time.Now().Before(retryAt) {
				return
			}
			candidate = probe(probeCtx)
		}
		if candidate != nil && time.Now().Before(retryAt) {
			result <- candidate
		}
	}()
	if !waitForHomeSubscriberRetry(ctx, time.Until(retryAt)) {
		return nil
	}
	select {
	case candidate := <-result:
		return candidate
	default:
		return nil
	}
}

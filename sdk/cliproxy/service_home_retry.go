package cliproxy

import (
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
	cleanupUntil time.Time
}

func (b *homeSubscriberRetryBackoff) afterLifetime(client *home.Client, err error, mustDrain bool, publishedAt *time.Time, endedAt time.Time, random float64) time.Duration {
	var healthyFor time.Duration
	if publishedAt != nil {
		healthyFor = endedAt.Sub(*publishedAt)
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

package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
)

type subscriptionRedisError string

func (e subscriptionRedisError) Error() string { return string(e) }
func (subscriptionRedisError) RedisError()     {}

func TestHomeStartupMixedTransientBackoff(t *testing.T) {
	start := time.Unix(1000, 0)
	client := home.New(config.HomeConfig{Host: "first"})
	defer client.Close()
	other := home.New(config.HomeConfig{Host: "other"})
	defer other.Close()
	conflict := errors.New("ERR CPA certificate is already owned by an active membership")
	lock := subscriptionRedisError("ERR ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)")
	failures := []struct {
		client  *home.Client
		seconds int
		err     error
	}{
		{client, 2, conflict},
		{client, 3, io.EOF},
		{other, 6, conflict},
		{other, 12, fmt.Errorf("register: %w", lock)},
		{other, 15, io.ErrUnexpectedEOF},
		{client, 23, errors.New("ERR membership_takeover_unavailable")},
	}
	for _, published := range []bool{false, true} {
		b := homeSubscriberRetryBackoff{startupUntil: start.Add(30 * time.Second)}
		for i, failure := range failures {
			end := start.Add(time.Duration(failure.seconds) * time.Second)
			got := b.afterLifetime(failure.client, failure.err, home.IsMembershipTakeoverUnavailableError(failure.err), nil, end, 0.5)
			want := min(time.Duration(i+1)*time.Second, 2*time.Second)
			if b.delay != want || got != want*3/4 {
				t.Fatalf("attempt %d: ceiling=%s wait=%s", i+1, b.delay, got)
			}
		}
		var publishedAt *time.Time
		end := b.startupUntil
		if published {
			publishedAt, end = &start, start.Add(24*time.Second)
		}
		for _, maximum := range []time.Duration{4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second} {
			if wait := b.afterLifetime(client, io.EOF, false, publishedAt, end, 0); wait != maximum/2 {
				t.Fatalf("startup limit persisted after publication or expiry: %v", wait)
			}
			publishedAt = nil
		}
	}
	for _, err := range []error{errors.New(lock.Error()), subscriptionRedisError("ERR controlled connection required"),
		subscriptionRedisError("ERR ERROR: canceling statement due to statement timeout (SQLSTATE 57014)"),
		errors.New("invalid certificate"), context.Canceled, home.ErrDispatchFenced} {
		b := homeSubscriberRetryBackoff{delay: 4 * time.Second, startupUntil: start.Add(30 * time.Second)}
		if got := b.afterLifetime(client, err, false, nil, start, 0); got != 4*time.Second {
			t.Fatalf("startup policy changed for %v: %s", err, got)
		}
	}
}

func TestHomeSubscriberRetryBackoffGrowthAndJitter(t *testing.T) {
	for _, random := range []float64{0, 0.5, 0.999999} {
		var backoff homeSubscriberRetryBackoff
		for index, ceiling := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
			delay := backoff.next(0, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, random)
			want := ceiling/2 + time.Duration(random*float64(ceiling/2))
			if delay != want || delay < ceiling/2 || delay > homeSubscriberRetryMaximum {
				t.Fatalf("attempt %d, random %v: delay = %s, want %s", index+1, random, delay, want)
			}
		}
	}
}

func TestHomeSubscriberRetryBackoffResetsOnlyAfterStability(t *testing.T) {
	var backoff homeSubscriberRetryBackoff
	backoff.next(0, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, 0)
	if delay := backoff.next(homeSubscriberStablePeriod-time.Nanosecond, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, 0); delay != time.Second {
		t.Fatalf("short-lived published subscription reset backoff: %s", delay)
	}
	if delay := backoff.next(0, 0, homeSubscriberRetryMaximum, 0); delay != 0 {
		t.Fatalf("planned rebalance was delayed: %s", delay)
	}
	if delay := backoff.next(0, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, 0); delay != 2*time.Second {
		t.Fatalf("planned rebalance discarded prior failures: %s", delay)
	}
	if delay := backoff.next(homeSubscriberStablePeriod, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, 0); delay != homeSubscriberRetryInitial/2 {
		t.Fatalf("stable subscription did not reset backoff: %s", delay)
	}
	backoff.next(0, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, 0)
	backoff.next(homeSubscriberStablePeriod, 0, homeSubscriberRetryMaximum, 0)
	if delay := backoff.next(0, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, 0); delay != homeSubscriberRetryInitial/2 {
		t.Fatalf("stable planned rebalance did not reset backoff: %s", delay)
	}
}

func TestHomeSubscriberRetryWaitIsCancellable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan bool, 1)
		go func() { done <- waitForHomeSubscriberRetry(ctx, homeSubscriberRetryMaximum) }()
		synctest.Wait()
		cancel()
		if <-done {
			t.Fatal("canceled wait requested another retry")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		if !waitForHomeSubscriberRetry(context.Background(), homeSubscriberRetryInitial) {
			t.Fatal("completed wait stopped retries")
		}
		if elapsed := time.Since(started); elapsed != homeSubscriberRetryInitial {
			t.Fatalf("wait = %s, want %s", elapsed, homeSubscriberRetryInitial)
		}
	})
}

func TestHomeReconnectProbesShareRetryDelay(t *testing.T) {
	const delay = 75 * time.Millisecond
	for _, tc := range []struct {
		name     string
		pongOn   int
		silent   bool
		attempts int
	}{
		{name: "immediate recovery", pongOn: 1, attempts: 1},
		{name: "brief outage", pongOn: 2, attempts: 2},
		{name: "refused", attempts: 2},
		{name: "silent", silent: true, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, source := time.Now(), home.New(config.HomeConfig{})
				var attempts int
				var stopped bool
				candidate := waitForHomeReconnect(t.Context(), delay, func(ctx context.Context) *home.Client {
					attempts++
					if elapsed := time.Since(start); elapsed != time.Duration(attempts-1)*delay*2/3 {
						t.Errorf("probe %d at %v", attempts, elapsed)
					}
					if tc.silent {
						<-ctx.Done()
						stopped = true
						return source // A late success cannot change the selected target.
					}
					if attempts == tc.pongOn {
						return source
					}
					return nil
				})
				synctest.Wait()
				if elapsed := time.Since(start); elapsed != delay || attempts != tc.attempts || stopped != tc.silent {
					t.Fatalf("elapsed=%v attempts=%d stopped=%t", elapsed, attempts, stopped)
				}
				if (candidate == source) != (tc.pongOn != 0) {
					t.Fatalf("unexpected source selection: %t", candidate == source)
				}
			})
		})
	}
}

func TestHomeReconnectCancelsProbeOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		done := make(chan *home.Client, 1)
		stopped := make(chan struct{})
		go func() {
			done <- waitForHomeReconnect(ctx, homeSubscriberFailoverInitial, func(probeCtx context.Context) *home.Client {
				<-probeCtx.Done()
				close(stopped)
				return nil
			})
		}()
		synctest.Wait()
		cancel()
		<-stopped
		if candidate := <-done; candidate != nil || time.Since(start) != 0 {
			t.Fatal("shutdown did not interrupt the retry window")
		}
	})
}

func TestHomeSubscriberFailoverStillBacksOff(t *testing.T) {
	var backoff homeSubscriberRetryBackoff
	for i, want := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
		if delay := backoff.next(0, homeSubscriberFailoverInitial, homeSubscriberRetryMaximum, 0); delay != want {
			t.Fatalf("failover attempt %d delay = %v, want %v", i+1, delay, want)
		}
	}
	if delay := backoff.next(0, homeSubscriberRetryInitial, homeSubscriberRetryMaximum, 0); delay != homeSubscriberRetryInitial/2 {
		t.Fatalf("exhausted targets did not restore ordinary backoff: %v", delay)
	}
	if delay := backoff.next(0, homeSubscriberFailoverInitial, homeSubscriberRetryMaximum, 0); delay != homeSubscriberRetryInitial {
		t.Fatalf("target switch reset ongoing backoff: %v", delay)
	}
	if delay := backoff.next(homeSubscriberStablePeriod, homeSubscriberFailoverInitial, homeSubscriberRetryMaximum, 0.5); delay != 75*time.Millisecond {
		t.Fatalf("stable connection did not restore fast failover jitter: %v", delay)
	}
}

func TestHomeSubscriberRetryWhileWaitingForMembershipCleanup(t *testing.T) {
	var backoff homeSubscriberRetryBackoff
	client := home.New(config.HomeConfig{})
	client.AbortAmbiguousDispatch()
	client.Close()
	start := time.Now()
	if delay := backoff.afterLifetime(client, home.ErrDispatchFenced, true, &start, start, 0); delay != homeSubscriberRetryInitial/2 {
		t.Fatalf("ambiguous dispatch did not use ordinary backoff: %s", delay)
	}
	next := client.NewLifetime()
	cleanup := next.LimiterConfig().CleanupInterval
	conflict := errors.New("ERR CPA certificate is already owned by an active membership")
	for _, ceiling := range []time.Duration{2 * time.Second, 4 * time.Second, cleanup, cleanup} {
		if delay := backoff.afterLifetime(next, conflict, false, nil, start.Add(time.Second), 0); delay != ceiling/2 {
			t.Fatalf("cleanup retry = %s, want %s", delay, ceiling/2)
		}
	}
	if delay := backoff.afterLifetime(next, conflict, false, nil, start.Add(time.Minute), 0); delay != cleanup {
		t.Fatalf("ordinary backoff did not resume: %s", delay)
	}
}

func TestHomeStartupMembershipConflictBackoffExpires(t *testing.T) {
	start := time.Now()
	client := home.New(config.HomeConfig{})
	conflict := errors.New("ERR CPA certificate is already owned by an active membership")
	for _, published := range []bool{false, true} {
		b := homeSubscriberRetryBackoff{startupUntil: start.Add(30 * time.Second)}
		for _, maxDelay := range []time.Duration{time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second} {
			if delay := b.afterLifetime(client, conflict, false, nil, start, 0); delay != maxDelay/2 {
				t.Fatalf("initial conflict delay = %s, want %s", delay, maxDelay/2)
			}
		}
		end := b.startupUntil
		var publishedAt *time.Time
		if published {
			publishedAt, end = &start, start.Add(time.Second)
		}
		if delay := b.afterLifetime(client, conflict, false, publishedAt, end, 0); delay != 2*time.Second {
			t.Fatalf("startup policy survived publication or expiry: delay=%s", delay)
		}
	}
}

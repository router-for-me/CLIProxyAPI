package auth

import (
	"context"
	"sync"
)

// RefreshSingleFlight deduplicates concurrent OAuth token refreshes by key while
// coordinating background, request-ready, and forced (skip-readiness) callers.
//
// When a background leader defers before sending any HTTP request due to platform
// standby readiness, forced and request-ready callers already waiting on that
// flight are atomically handed off to a single shared follow-up flight installed
// under the same key before the deferred flight releases. Forced follow-up skips
// readiness. Request-ready follow-up rechecks readiness with the waiter context
// so S0 display-off renewals can proceed without bypassing S3 or settle guards.
type RefreshSingleFlight[T any] struct {
	mu      sync.Mutex
	flights map[string]*refreshFlight[T]

	onJoin      func(key string, skipReadiness bool)
	onAfterWait func(key string, skipReadiness bool)
}

type refreshFlight[T any] struct {
	done chan struct{}
	val  T
	err  error

	finished       bool
	forcedWaiters  int
	requestWaiters int
	skipReadiness  bool
	promoted       *refreshFlight[T]
	owner          *refreshFlight[T]
	started        bool
	followUp       bool
	takeover       chan struct{}
}

func closeFlightTakeover[T any](f *refreshFlight[T]) {
	if f == nil || f.takeover == nil {
		return
	}
	select {
	case <-f.takeover:
	default:
		close(f.takeover)
	}
}

// Clear removes all tracked in-flight entries and test hooks.
func (g *RefreshSingleFlight[T]) Clear() {
	g.mu.Lock()
	g.flights = nil
	g.onJoin = nil
	g.onAfterWait = nil
	g.mu.Unlock()
}

// SetTestHooks installs optional synchronization hooks invoked outside the internal mutex for tests.
func (g *RefreshSingleFlight[T]) SetTestHooks(onJoin, onAfterWait func(key string, skipReadiness bool)) {
	g.mu.Lock()
	g.onJoin = onJoin
	g.onAfterWait = onAfterWait
	g.mu.Unlock()
}

// InFlightCount reports the current number of active keys (for tests).
func (g *RefreshSingleFlight[T]) InFlightCount() int {
	g.mu.Lock()
	n := len(g.flights)
	g.mu.Unlock()
	return n
}

// Do runs or joins a deduplicated refresh for key without aborting the wait on ctx.Done.
func (g *RefreshSingleFlight[T]) Do(
	ctx context.Context,
	key string,
	skipReadiness bool,
	checkReadiness func(context.Context) error,
	refresh func(context.Context) (T, error),
) (T, error) {
	return g.do(ctx, key, skipReadiness, false, checkReadiness, refresh)
}

// DoCancellable runs or joins a deduplicated refresh for key while allowing waiters to abort on ctx.Done.
func (g *RefreshSingleFlight[T]) DoCancellable(
	ctx context.Context,
	key string,
	skipReadiness bool,
	checkReadiness func(context.Context) error,
	refresh func(context.Context) (T, error),
) (T, error) {
	return g.do(ctx, key, skipReadiness, true, checkReadiness, refresh)
}

func (g *RefreshSingleFlight[T]) do(
	ctx context.Context,
	key string,
	skipReadiness bool,
	cancellableWait bool,
	checkReadiness func(context.Context) error,
	refresh func(context.Context) (T, error),
) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}

	requestReadiness := !skipReadiness && HasRequestRefreshReadiness(ctx)

	g.mu.Lock()
	if g.flights == nil {
		g.flights = make(map[string]*refreshFlight[T])
	}
	f, exists := g.flights[key]
	if !exists {
		f = &refreshFlight[T]{
			done:          make(chan struct{}),
			started:       true,
			skipReadiness: skipReadiness,
		}
		g.flights[key] = f
		g.mu.Unlock()
		return g.runFlight(ctx, key, f, skipReadiness, checkReadiness, refresh)
	}
	if !f.started && !f.finished {
		if skipReadiness {
			f.forcedWaiters++
		} else if requestReadiness {
			f.requestWaiters++
		}
		onJoin := g.onJoin
		g.mu.Unlock()
		if onJoin != nil {
			onJoin(key, skipReadiness)
		}
		return g.waitForFollowUp(ctx, key, f, f, skipReadiness, requestReadiness, cancellableWait, checkReadiness, refresh)
	}
	if skipReadiness {
		f.forcedWaiters++
	} else if requestReadiness {
		f.requestWaiters++
	}
	onJoin := g.onJoin
	onAfterWait := g.onAfterWait
	g.mu.Unlock()

	if onJoin != nil {
		onJoin(key, skipReadiness)
	}

	if cancellableWait {
		select {
		case <-ctx.Done():
			g.releaseCancelledFollowUpWaiter(key, f, skipReadiness, requestReadiness)
			return zero, ctx.Err()
		case <-f.done:
			if errCtx := ctx.Err(); errCtx != nil {
				g.releaseCancelledFollowUpWaiter(key, f, skipReadiness, requestReadiness)
				return zero, errCtx
			}
		}
	} else {
		<-f.done
	}

	if onAfterWait != nil {
		onAfterWait(key, skipReadiness)
	}

	if f.promoted == nil || (!skipReadiness && !requestReadiness) {
		g.releaseFollowUpWaiter(f, skipReadiness, requestReadiness)
		return f.val, f.err
	}

	next := f.promoted
	if cancellableWait {
		if errCtx := ctx.Err(); errCtx != nil {
			g.releaseCancelledFollowUpWaiter(key, f, skipReadiness, requestReadiness)
			return zero, errCtx
		}
	}
	return g.waitForFollowUp(ctx, key, f, next, skipReadiness, requestReadiness, cancellableWait, checkReadiness, refresh)
}

func (g *RefreshSingleFlight[T]) waitForFollowUp(
	ctx context.Context,
	key string,
	owner *refreshFlight[T],
	next *refreshFlight[T],
	skipReadiness, requestReadiness, cancellableWait bool,
	checkReadiness func(context.Context) error,
	refresh func(context.Context) (T, error),
) (T, error) {
	var zero T
	sawTakeover := false
	for {
		g.mu.Lock()
		if next.finished {
			promoted := next.promoted
			val, err := next.val, next.err
			g.mu.Unlock()
			if promoted != nil && (skipReadiness || requestReadiness) {
				next = promoted
				sawTakeover = false
				continue
			}
			g.mu.Lock()
			g.releaseFollowUpWaiterLocked(owner, skipReadiness, requestReadiness)
			g.mu.Unlock()
			return val, err
		}
		if !next.started && (skipReadiness || (requestReadiness && !next.skipReadiness)) {
			next.started = true
			if owner == next {
				g.releaseFollowUpWaiterLocked(next, skipReadiness, requestReadiness)
			} else {
				g.releaseFollowUpWaiterLocked(owner, skipReadiness, requestReadiness)
			}
			g.mu.Unlock()
			return g.runFlight(ctx, key, next, skipReadiness, checkReadiness, refresh)
		}
		var takeover <-chan struct{}
		if !sawTakeover {
			takeover = next.takeover
		}
		g.mu.Unlock()

		if cancellableWait {
			select {
			case <-ctx.Done():
				g.releaseCancelledFollowUpWaiter(key, owner, skipReadiness, requestReadiness)
				return zero, ctx.Err()
			case <-next.done:
				if errCtx := ctx.Err(); errCtx != nil {
					g.releaseCancelledFollowUpWaiter(key, owner, skipReadiness, requestReadiness)
					return zero, errCtx
				}
			case <-takeover:
				sawTakeover = true
			}
		} else {
			select {
			case <-next.done:
			case <-takeover:
				sawTakeover = true
			}
		}
	}
}

func followUpWaiterCounts[T any](owner, next *refreshFlight[T]) (int, int) {
	forced := 0
	request := 0
	if owner != nil {
		forced += owner.forcedWaiters
		request += owner.requestWaiters
	}
	if next != nil && next != owner {
		forced += next.forcedWaiters
		request += next.requestWaiters
	}
	for flight := next; flight != nil; flight = flight.owner {
		if flight == owner || flight == next {
			continue
		}
		forced += flight.forcedWaiters
		request += flight.requestWaiters
	}
	if owner != nil {
		for flight := owner.owner; flight != nil; flight = flight.owner {
			if flight == owner || flight == next {
				continue
			}
			forced += flight.forcedWaiters
			request += flight.requestWaiters
		}
	}
	return forced, request
}

func (g *RefreshSingleFlight[T]) releaseFollowUpWaiter(f *refreshFlight[T], skipReadiness, requestReadiness bool) {
	if f == nil || (!skipReadiness && !requestReadiness) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releaseFollowUpWaiterLocked(f, skipReadiness, requestReadiness)
}

func (g *RefreshSingleFlight[T]) releaseFollowUpWaiterLocked(f *refreshFlight[T], skipReadiness, requestReadiness bool) {
	if f == nil || (!skipReadiness && !requestReadiness) {
		return
	}
	if skipReadiness && f.forcedWaiters > 0 {
		f.forcedWaiters--
	}
	if requestReadiness && f.requestWaiters > 0 {
		f.requestWaiters--
	}
}

func (g *RefreshSingleFlight[T]) releaseCancelledFollowUpWaiter(key string, f *refreshFlight[T], skipReadiness, requestReadiness bool) {
	if !skipReadiness && !requestReadiness {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	if skipReadiness && f.forcedWaiters > 0 {
		f.forcedWaiters--
	}
	if requestReadiness && f.requestWaiters > 0 {
		f.requestWaiters--
	}
	next := f.promoted
	if next == nil && !f.started {
		next = f
	}
	for next != nil && next.promoted != nil {
		next = next.promoted
	}
	if current := g.flights[key]; current != nil && !current.started && !current.finished {
		next = current
	}
	if next == nil {
		return
	}
	if next.started || next.finished {
		return
	}
	forced, request := followUpWaiterCounts(f, next)
	if !next.started && !next.finished && forced == 0 && request == 0 {
		next.err = f.err
		if next.err == nil {
			next.err = ErrRefreshDeferred
		}
		next.finished = true
		if g.flights[key] == next {
			delete(g.flights, key)
		}
		close(next.done)
		return
	}
	if !next.started && !next.finished && forced == 0 && request > 0 {
		next.skipReadiness = false
		closeFlightTakeover(next)
	}
}

func (g *RefreshSingleFlight[T]) runFlight(
	ctx context.Context,
	key string,
	f *refreshFlight[T],
	skipReadiness bool,
	checkReadiness func(context.Context) error,
	refresh func(context.Context) (T, error),
) (T, error) {
	var zero T
	var val T
	var err error
	finished := false

	defer func() {
		if finished {
			return
		}
		g.mu.Lock()
		f.val = val
		f.err = err
		f.finished = true
		if g.flights[key] == f {
			delete(g.flights, key)
		}
		close(f.done)
		g.mu.Unlock()
	}()

	if !skipReadiness && checkReadiness != nil {
		if errReady := checkReadiness(ctx); errReady != nil {
			err = errReady
			g.mu.Lock()
			f.err = errReady
			f.finished = true
			if f.forcedWaiters > 0 || (!f.followUp && f.requestWaiters > 0) {
				next := &refreshFlight[T]{
					done:          make(chan struct{}),
					skipReadiness: f.forcedWaiters > 0,
					followUp:      true,
					owner:         f,
					takeover:      make(chan struct{}),
				}
				f.promoted = next
				if g.flights == nil {
					g.flights = make(map[string]*refreshFlight[T])
				}
				g.flights[key] = next
			} else if g.flights[key] == f {
				delete(g.flights, key)
			}
			close(f.done)
			finished = true
			g.mu.Unlock()
			return zero, errReady
		}
	}

	val, err = refresh(ctx)
	return val, err
}

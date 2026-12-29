package auth

import (
	"context"
	"sync"
)

// RefreshSingleFlight deduplicates concurrent OAuth token refreshes by key while
// coordinating normal (readiness-gated) and forced (skip-readiness) callers.
//
// When a normal leader defers before sending any HTTP request due to platform
// standby readiness, all forced callers already waiting on that flight are
// atomically handed off to a single shared follow-up flight installed under the
// same key before the deferred flight releases. Exactly one forced waiter
// executes that follow-up HTTP refresh and every other waiter shares its result
// without resubmitting a single-use refresh token.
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

	finished      bool
	forcedWaiters int
	promoted      *refreshFlight[T]
	started       bool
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

	g.mu.Lock()
	if g.flights == nil {
		g.flights = make(map[string]*refreshFlight[T])
	}
	f, exists := g.flights[key]
	if !exists {
		f = &refreshFlight[T]{
			done:    make(chan struct{}),
			started: true,
		}
		g.flights[key] = f
		g.mu.Unlock()
		return g.runFlight(ctx, key, f, skipReadiness, checkReadiness, refresh)
	}
	// If a promoted forced follow-up flight is installed under key and has not started yet,
	// any arriving forced caller immediately claims and runs it so no forced caller can be
	// stranded waiting on an unstarted promoted flight.
	if skipReadiness && !f.started && !f.finished {
		f.started = true
		g.mu.Unlock()
		return g.runFlight(ctx, key, f, true, checkReadiness, refresh)
	}
	if skipReadiness {
		f.forcedWaiters++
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
			g.releaseCancelledForcedWaiter(key, f, skipReadiness)
			return zero, ctx.Err()
		case <-f.done:
			if errCtx := ctx.Err(); errCtx != nil {
				g.releaseCancelledForcedWaiter(key, f, skipReadiness)
				return zero, errCtx
			}
		}
	} else {
		<-f.done
	}

	if onAfterWait != nil {
		onAfterWait(key, skipReadiness)
	}

	if !skipReadiness || f.promoted == nil {
		return f.val, f.err
	}

	next := f.promoted
	if cancellableWait {
		if errCtx := ctx.Err(); errCtx != nil {
			g.releaseCancelledForcedWaiter(key, f, true)
			return zero, errCtx
		}
	}

	g.mu.Lock()
	runNext := !next.started && !next.finished
	if runNext {
		next.started = true
	}
	g.mu.Unlock()

	if runNext {
		return g.runFlight(ctx, key, next, true, checkReadiness, refresh)
	}

	if cancellableWait {
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-next.done:
			if errCtx := ctx.Err(); errCtx != nil {
				return zero, errCtx
			}
			return next.val, next.err
		}
	}
	<-next.done
	return next.val, next.err
}

func (g *RefreshSingleFlight[T]) releaseCancelledForcedWaiter(key string, f *refreshFlight[T], skipReadiness bool) {
	if !skipReadiness {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	if f.forcedWaiters > 0 {
		f.forcedWaiters--
	}
	if !f.finished || f.promoted == nil {
		return
	}
	next := f.promoted
	if !next.started && !next.finished && f.forcedWaiters == 0 {
		next.err = f.err
		next.finished = true
		if g.flights[key] == next {
			delete(g.flights, key)
		}
		close(next.done)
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
			if f.forcedWaiters > 0 {
				next := &refreshFlight[T]{
					done: make(chan struct{}),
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

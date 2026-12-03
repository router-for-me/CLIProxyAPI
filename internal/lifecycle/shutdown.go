// Package lifecycle lets in-process triggers stop the proxy the same way
// SIGINT does. Desktop supervisors use it through the management API and the
// -parent-pid flag, because Windows offers no portable Ctrl+C to a child.
package lifecycle

import (
	"context"
	"crypto/subtle"
	"errors"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// ParentPollInterval bounds how long the proxy outlives a crashed parent on
// platforms that must poll for process exit.
const ParentPollInterval = 2 * time.Second

var (
	// ErrInvalidHandoff indicates no active unexpired handoff lease matches the token.
	ErrInvalidHandoff = errors.New("invalid or expired handoff token")
	// ErrParentUnavailable indicates the claimed parent PID could not be watched.
	ErrParentUnavailable = errors.New("parent process unavailable")
	// ErrShuttingDown indicates the proxy has already entered shutdown.
	ErrShuttingDown = errors.New("server is shutting down")
)

var (
	shutdownOnce   sync.Once
	shutdownCh     = make(chan struct{})
	defaultWatcher *ParentWatcher
)

func init() {
	defaultWatcher = NewParentWatcher(RequestShutdown)
}

// DefaultParentWatcher returns the process-wide parent watcher.
func DefaultParentWatcher() *ParentWatcher {
	return defaultWatcher
}

// RequestShutdown asks the running service to stop gracefully. It is safe to
// call more than once.
func RequestShutdown() {
	shutdownOnce.Do(func() {
		log.Info("graceful shutdown requested")
		defaultWatcher.Cancel()
		close(shutdownCh)
	})
}

// ShutdownRequested is closed once RequestShutdown has been called.
func ShutdownRequested() <-chan struct{} {
	return shutdownCh
}

// WithShutdown returns a context cancelled when parent ends or a shutdown is
// requested.
func WithShutdown(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		select {
		case <-shutdownCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

type handoffLease struct {
	token     string
	expiresAt time.Time // retains Go monotonic clock reading for expiry checks
	gen       uint64
}

type parentWaitFunc func(ctx context.Context) error

// ParentWatcher monitors the current supervisor PID and owns the single-lock
// state machine for transferring supervision under a bounded handoff lease.
type ParentWatcher struct {
	mu           sync.Mutex
	watchCancel  context.CancelFunc
	watchGen     uint64
	lease        *handoffLease
	leaseTimer   *time.Timer
	leaseGen     uint64
	shuttingDown bool
	onShutdown   func()
	prepareWatch func(pid int) (wait parentWaitFunc, cleanup func(), err error)
}

// NewParentWatcher creates a watcher that invokes onShutdown when the watched
// parent exits or an unclaimed handoff lease expires.
func NewParentWatcher(onShutdown func()) *ParentWatcher {
	if onShutdown == nil {
		onShutdown = RequestShutdown
	}
	return &ParentWatcher{
		onShutdown: onShutdown,
		prepareWatch: func(pid int) (parentWaitFunc, func(), error) {
			prepared, err := prepareParentWatch(pid)
			if err != nil {
				return nil, nil, err
			}
			return prepared.wait, prepared.close, nil
		},
	}
}

// Watch monitors pid and invokes onShutdown if it exits while armed.
// Calling Watch replaces any prior watch and clears any active handoff lease.
func (w *ParentWatcher) Watch(ctx context.Context, pid int) {
	if pid <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitFn, cleanup, err := w.prepareWatch(pid)
	if err != nil {
		// On startup -parent-pid, a parent that already exited should shut down immediately.
		log.Infof("parent process %d unavailable at watch start (%v); shutting down", pid, err)
		w.mu.Lock()
		w.stopWatchLocked()
		w.stopLeaseLocked()
		w.shuttingDown = true
		shutdown := w.onShutdown
		w.mu.Unlock()
		shutdown()
		return
	}

	w.mu.Lock()
	if w.shuttingDown {
		w.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		return
	}
	w.startWatchLocked(ctx, pid, waitFn)
	w.mu.Unlock()
}

// StartHandoff pauses parent-exit shutdown while the supervisor restarts and
// stores the single-use lease token and monotonic deadline under w.mu.
// If unclaimed before grace elapses, the proxy shuts down gracefully.
func (w *ParentWatcher) StartHandoff(grace time.Duration, token string) (time.Time, error) {
	w.mu.Lock()
	if w.shuttingDown {
		w.mu.Unlock()
		return time.Time{}, ErrShuttingDown
	}
	w.stopWatchLocked()
	w.stopLeaseLocked()
	w.leaseGen++
	gen := w.leaseGen
	expiresAt := time.Now().Add(grace)
	lease := &handoffLease{token: token, expiresAt: expiresAt, gen: gen}
	w.lease = lease
	shutdown := w.onShutdown
	w.leaseTimer = time.AfterFunc(grace, func() {
		w.mu.Lock()
		expired := w.lease == lease && w.leaseGen == gen && !w.shuttingDown
		if expired {
			w.lease = nil
			w.leaseTimer = nil
			w.shuttingDown = true
		}
		w.mu.Unlock()
		if !expired {
			return
		}
		log.Info("supervisor handoff lease expired; shutting down")
		shutdown()
	})
	w.mu.Unlock()
	return expiresAt, nil
}

// ClaimHandoff atomically verifies the active unexpired lease token (monotonic clock),
// validates newPID synchronously, consumes the lease, runs onClaim while holding the
// lease lock, and re-arms parent monitoring on newPID.
func (w *ParentWatcher) ClaimHandoff(ctx context.Context, token string, newPID int, onClaim func()) error {
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	lease := w.lease
	if w.shuttingDown || lease == nil || time.Now().After(lease.expiresAt) {
		w.mu.Unlock()
		return ErrInvalidHandoff
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(lease.token)) != 1 {
		w.mu.Unlock()
		return ErrInvalidHandoff
	}

	// Validate newPID synchronously before consuming the lease so an unwatchable PID
	// never leaves the proxy orphaned without a lease or watch.
	waitFn, cleanup, err := w.prepareWatch(newPID)
	if err != nil {
		w.mu.Unlock()
		return errors.Join(ErrParentUnavailable, err)
	}

	w.stopLeaseLocked()
	if onClaim != nil {
		onClaim()
	}
	w.startWatchLocked(ctx, newPID, waitFn)
	_ = cleanup // waitFn owns closing the handle once launched
	w.mu.Unlock()
	return nil
}

// ClearHandoff cancels any active handoff lease without starting a new watch.
func (w *ParentWatcher) ClearHandoff() {
	w.mu.Lock()
	w.stopLeaseLocked()
	w.mu.Unlock()
}

// Cancel stops any active parent watch or handoff timer without requesting shutdown.
func (w *ParentWatcher) Cancel() {
	w.mu.Lock()
	w.stopWatchLocked()
	w.stopLeaseLocked()
	w.shuttingDown = true
	w.mu.Unlock()
}

func (w *ParentWatcher) startWatchLocked(ctx context.Context, pid int, waitFn parentWaitFunc) {
	w.stopWatchLocked()
	w.stopLeaseLocked()
	w.watchGen++
	gen := w.watchGen
	watchCtx, cancel := context.WithCancel(ctx)
	w.watchCancel = cancel

	go func() {
		defer cancel()
		if errWait := waitFn(watchCtx); errWait != nil {
			log.Warnf("parent process watch for pid %d stopped: %v", pid, errWait)
			return
		}
		if watchCtx.Err() != nil {
			return
		}
		w.mu.Lock()
		active := w.watchGen == gen && w.lease == nil && !w.shuttingDown
		if active {
			w.shuttingDown = true
		}
		shutdown := w.onShutdown
		w.mu.Unlock()
		if !active {
			return
		}
		log.Infof("parent process %d exited; shutting down", pid)
		shutdown()
	}()
}

func (w *ParentWatcher) stopWatchLocked() {
	if w.watchCancel != nil {
		w.watchCancel()
		w.watchCancel = nil
	}
	w.watchGen++
}

func (w *ParentWatcher) stopLeaseLocked() {
	if w.leaseTimer != nil {
		w.leaseTimer.Stop()
		w.leaseTimer = nil
	}
	w.lease = nil
	w.leaseGen++
}

// WatchParentProcess requests shutdown once process pid exits. It returns
// immediately; watching happens in the background until ctx ends.
func WatchParentProcess(ctx context.Context, pid int) {
	defaultWatcher.Watch(ctx, pid)
}

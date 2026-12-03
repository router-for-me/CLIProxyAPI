package lifecycle

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// failAfter bounds waits on background goroutines; it is a failure deadline,
// not a timing assumption.
const failAfter = 30 * time.Second

func TestWatchParentProcessRequestsShutdownWhenParentExits(t *testing.T) {
	child := exec.Command(os.Args[0], "-test.run=^$")
	if errStart := child.Start(); errStart != nil {
		t.Fatal(errStart)
	}
	ctx, cancel := WithShutdown(context.Background())
	defer cancel()
	WatchParentProcess(ctx, child.Process.Pid)
	if errWait := child.Wait(); errWait != nil {
		t.Fatal(errWait)
	}
	select {
	case <-ShutdownRequested():
	case <-time.After(failAfter):
		t.Fatal("parent exit did not request shutdown")
	}
	select {
	case <-ctx.Done():
	case <-time.After(failAfter):
		t.Fatal("shutdown did not cancel the service context")
	}
	RequestShutdown() // A second request must not panic.
}

func TestWatchParentProcessIgnoresInvalidPID(t *testing.T) {
	WatchParentProcess(context.Background(), 0)
	WatchParentProcess(context.Background(), -1)
}

func TestParentWatcherHandoffSuspendsOldParentAndRearmsNewParent(t *testing.T) {
	shutdownCh := make(chan struct{}, 2)
	watcher := NewParentWatcher(func() { shutdownCh <- struct{}{} })

	exitOld := make(chan struct{})
	exitNew := make(chan struct{})
	watcher.prepareWatch = func(pid int) (parentWaitFunc, func(), error) {
		switch pid {
		case 1001:
			return func(ctx context.Context) error {
				select {
				case <-ctx.Done():
				case <-exitOld:
				}
				return nil
			}, nil, nil
		case 2002:
			return func(ctx context.Context) error {
				select {
				case <-ctx.Done():
				case <-exitNew:
				}
				return nil
			}, nil, nil
		default:
			return nil, nil, ErrParentUnavailable
		}
	}

	watcher.Watch(context.Background(), 1001)
	if _, err := watcher.StartHandoff(5*time.Second, "handoff-token-0123456789abcdef0123456789"); err != nil {
		t.Fatal(err)
	}

	// Old parent exits while handoff lease is active: proxy must stay alive.
	close(exitOld)
	select {
	case <-shutdownCh:
		t.Fatal("old parent exit triggered shutdown during handoff lease")
	case <-time.After(100 * time.Millisecond):
	}

	// Unwatchable PID must fail synchronously and keep the lease active.
	if err := watcher.ClaimHandoff(context.Background(), "handoff-token-0123456789abcdef0123456789", 9999, nil); err == nil {
		t.Fatal("expected error for unwatchable PID")
	}

	// Claim re-arms monitoring on the new parent and cancels lease expiry.
	claimed := false
	if err := watcher.ClaimHandoff(context.Background(), "handoff-token-0123456789abcdef0123456789", 2002, func() { claimed = true }); err != nil {
		t.Fatalf("claim failed: %v", err)
	}
	if !claimed {
		t.Fatal("onClaim callback did not run")
	}
	select {
	case <-shutdownCh:
		t.Fatal("claim should not trigger shutdown while new parent is alive")
	case <-time.After(100 * time.Millisecond):
	}

	// New parent exits: crash protection must now shut down.
	close(exitNew)
	select {
	case <-shutdownCh:
	case <-time.After(failAfter):
		t.Fatal("new parent exit did not trigger shutdown after claim")
	}
}

func TestParentWatcherUnclaimedHandoffExpiresIntoShutdown(t *testing.T) {
	shutdownCh := make(chan struct{}, 1)
	watcher := NewParentWatcher(func() { shutdownCh <- struct{}{} })
	watcher.prepareWatch = func(_ int) (parentWaitFunc, func(), error) {
		return func(ctx context.Context) error {
			<-ctx.Done()
			return nil
		}, nil, nil
	}

	watcher.Watch(context.Background(), 1001)
	if _, err := watcher.StartHandoff(80*time.Millisecond, "handoff-token-0123456789abcdef0123456789"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-shutdownCh:
	case <-time.After(failAfter):
		t.Fatal("unclaimed handoff lease did not trigger shutdown")
	}
	if err := watcher.ClaimHandoff(context.Background(), "handoff-token-0123456789abcdef0123456789", 2002, nil); err != ErrInvalidHandoff {
		t.Fatalf("claim after expiry err = %v, want ErrInvalidHandoff", err)
	}
}

func TestParentWatcherClaimAndExpiryAreMutuallyExclusive(t *testing.T) {
	// Run multiple tight races between lease expiry and claim: for every iteration,
	// either claim succeeds (and shutdown does NOT fire) OR claim fails (and shutdown fires).
	for range 30 {
		shutdownCount := make(chan struct{}, 2)
		watcher := NewParentWatcher(func() { shutdownCount <- struct{}{} })
		watcher.prepareWatch = func(_ int) (parentWaitFunc, func(), error) {
			return func(ctx context.Context) error {
				<-ctx.Done()
				return nil
			}, nil, nil
		}
		if _, err := watcher.StartHandoff(5*time.Millisecond, "race-token-0123456789abcdef0123456789"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		errClaim := watcher.ClaimHandoff(context.Background(), "race-token-0123456789abcdef0123456789", 2002, nil)
		time.Sleep(20 * time.Millisecond)
		watcher.Cancel()

		fired := len(shutdownCount) > 0
		if errClaim == nil && fired {
			t.Fatal("claim succeeded AND expiry triggered shutdown")
		}
		if errClaim != nil && !fired {
			t.Fatal("claim failed AND expiry did not trigger shutdown")
		}
	}
}

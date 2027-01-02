package auth

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type reconnectDispatcher struct {
	homeExecutionDispatcher
	fenced  atomic.Bool
	calls   atomic.Int32
	planned bool
}

func (d *reconnectDispatcher) DispatchReady() bool    { return !d.fenced.Load() }
func (d *reconnectDispatcher) RebalancePending() bool { return d.planned }

func (d *reconnectDispatcher) RPopAuth(ctx context.Context, model, session string, headers http.Header, count int) ([]byte, error) {
	d.calls.Add(1)
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return nil, errors.New("reconnect timer leaked into dispatch")
	}
	return d.homeExecutionDispatcher.RPopAuth(ctx, model, session, headers, count)
}

func newReconnectManager(t *testing.T) *Manager {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	t.Cleanup(manager.StopAutoRefresh)
	return manager
}

func TestHomeReconnectWakesAllNewRequestsAfterPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := newReconnectManager(t)
		chunks := make(chan executor.StreamChunk, 1)
		chunks <- executor.StreamChunk{Payload: []byte("response")}
		close(chunks)
		manager.RegisterExecutor(&homeExecutionStreamExecutor{chunks: chunks})
		ctx := t.Context()
		registry := executionregistry.New()
		old := &reconnectDispatcher{}
		bundle := manager.PublishManagedHomeDispatch(ctx, old, registry, 1)
		old.fenced.Store(true)
		const total = 32
		results := make(chan error, total)
		req := executor.Request{Model: "test"}
		providers := []string{"home-execution"}
		start := time.Now()
		for i := range total {
			if i == total/2 {
				synctest.Wait()
				if !manager.ClearHomeDispatchBundle(bundle) || manager.HomeExecutionRegistry() != nil {
					t.Fatal("failed to detach old bundle")
				}
			}
			go func() {
				var err error
				switch i {
				case 0:
					var stream *executor.StreamResult
					stream, err = manager.ExecuteStream(ctx, providers, req, executor.Options{Stream: true})
					if err == nil {
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
						}
					}
				case 1:
					_, err = manager.ExecuteCount(ctx, providers, req, executor.Options{})
				default:
					_, err = manager.Execute(ctx, providers, req, executor.Options{})
				}
				results <- err
			}()
		}
		synctest.Wait()
		if errPending := registry.WaitPending(ctx); errPending != nil || old.calls.Load() != 0 || len(results) != 0 {
			t.Fatalf("waiting requests affected old lifetime: pending=%v calls=%d returned=%d", errPending, old.calls.Load(), len(results))
		}
		<-time.After(275 * time.Millisecond)
		next := &reconnectDispatcher{}
		manager.PublishManagedHomeDispatch(ctx, next, registry, 1)
		for range total {
			if err := <-results; err != nil {
				t.Fatalf("request failed after reconnect: %v", err)
			}
		}
		if elapsed := time.Since(start); elapsed != 275*time.Millisecond || next.calls.Load() != total || old.calls.Load() != 0 {
			t.Fatalf("elapsed=%v dispatches old=%d new=%d", elapsed, old.calls.Load(), next.calls.Load())
		}
	})
}

func TestHomePlannedRebalanceWait(t *testing.T) {
	for _, tc := range []struct {
		name          string
		publishAfter  time.Duration
		abortAfter    time.Duration
		alreadyWaited time.Duration
		wantWait      time.Duration
		wantReady     bool
	}{
		{name: "takeover", publishAfter: 609 * time.Millisecond, wantWait: 609 * time.Millisecond, wantReady: true},
		{name: "slow plan", publishAfter: 1900 * time.Millisecond, wantWait: 1900 * time.Millisecond, wantReady: true},
		{name: "upper bound", wantWait: 2 * time.Second},
		{name: "shared HTTP budget", alreadyWaited: 1800 * time.Millisecond, wantWait: 200 * time.Millisecond},
		{name: "early rollback", abortAfter: 120 * time.Millisecond, wantWait: 300 * time.Millisecond},
		{name: "late rollback", abortAfter: 480 * time.Millisecond, wantWait: 480 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newReconnectManager(t)
				manager.RegisterExecutor(&homeExecutionStreamExecutor{})
				registry := executionregistry.New()
				ctx := t.Context()
				old, next := &reconnectDispatcher{planned: true}, &reconnectDispatcher{}
				bundle := manager.PublishManagedHomeDispatch(ctx, old, registry, 7)
				old.fenced.Store(true)
				start := time.Now()
				result := make(chan error, 2)
				request := func() {
					requestCtx := home.WithReconnectStart(ctx, start.Add(-tc.alreadyWaited))
					_, errExecute := manager.Execute(requestCtx, []string{"home-execution"}, executor.Request{Model: "test"}, executor.Options{})
					result <- errExecute
				}
				go request()
				synctest.Wait()
				if !manager.ClearHomeDispatchBundle(bundle) {
					t.Fatal("failed to detach source")
				}
				go request()
				synctest.Wait()
				if manager.homeRebalanceWaiters.Load() != 2 || len(result) != 0 || old.calls.Load() != 0 {
					t.Fatal("requests did not wait across detach")
				}
				manager.AbortHomeRebalance(ctx, 6) // A stale supervisor cannot shorten this handoff.
				if tc.abortAfter != 0 {
					time.AfterFunc(tc.abortAfter, func() { manager.AbortHomeRebalance(ctx, 7) })
				}
				if tc.publishAfter != 0 {
					time.AfterFunc(tc.publishAfter, func() { manager.PublishManagedHomeDispatch(ctx, next, registry, 7) })
				}
				for range 2 {
					errExecute := <-result
					if (errExecute == nil) != tc.wantReady || time.Since(start) != tc.wantWait {
						t.Fatalf("elapsed=%v error=%v", time.Since(start), errExecute)
					}
				}
				wantCalls := int32(0)
				if tc.wantReady {
					wantCalls = 2
				}
				if manager.homeRebalanceWaiters.Load() != 0 || next.calls.Load() != wantCalls || old.calls.Load() != 0 {
					t.Fatal("leaked a waiter or issued the wrong number of dispatches")
				}
				if tc.abortAfter > 0 {
					now := time.Now()
					if manager.WaitForHomeDispatch(ctx) || time.Since(now) != 300*time.Millisecond {
						t.Fatal("subsequent unplanned outage inherited the migration wait")
					}
				}
			})
		})
	}
}

func TestHomePlannedRebalanceWaiterLimitAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := newReconnectManager(t)
		d := &reconnectDispatcher{planned: true}
		manager.ClearHomeDispatchBundle(manager.PublishManagedHomeDispatch(t.Context(), d, executionregistry.New(), 1))
		manager.homeRebalanceWaiters.Store(homeRebalanceWaitLimit - 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan bool, 1)
		go func() { result <- manager.WaitForHomeDispatch(ctx) }()
		synctest.Wait()
		start := time.Now()
		if manager.WaitForHomeDispatch(ctx) || time.Since(start) != 0 || manager.homeRebalanceWaiters.Load() != homeRebalanceWaitLimit {
			t.Fatal("overflow request was queued")
		}
		cancel()
		if <-result || time.Since(start) != 0 || manager.homeRebalanceWaiters.Load() != homeRebalanceWaitLimit-1 {
			t.Fatal("request cancellation leaked a waiter")
		}
	})
}

type fencedProbeDispatcher struct {
	reconnectDispatcher
	err error
}

func (d *fencedProbeDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	d.calls.Add(1)
	d.fenced.Store(true)
	return nil, d.err
}

func TestHomeRebalanceRechecksOnlyUnsentDispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		wantSuccess bool
	}{
		{"fenced before send", home.ErrDispatchFenced, true},
		{"ambiguous send", home.NewAmbiguousDispatchError(home.ErrDispatchFenced), false},
		{"transport error", errors.New("connection closed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newReconnectManager(t)
				manager.RegisterExecutor(&homeExecutionStreamExecutor{})
				registry := executionregistry.New()
				source := &fencedProbeDispatcher{err: tc.err}
				source.planned = true
				next := &reconnectDispatcher{}
				manager.PublishManagedHomeDispatch(t.Context(), source, registry, 1)
				time.AfterFunc(609*time.Millisecond, func() {
					if errPending := registry.WaitPending(t.Context()); errPending != nil {
						t.Error(errPending)
					}
					manager.PublishManagedHomeDispatch(t.Context(), next, registry, 1)
				})
				_, errExecute := manager.Execute(t.Context(), []string{"home-execution"}, executor.Request{Model: "test"}, executor.Options{})
				if (errExecute == nil) != tc.wantSuccess || source.calls.Load() != 1 || (next.calls.Load() == 1) != tc.wantSuccess {
					t.Fatalf("error=%v source=%d next=%d", errExecute, source.calls.Load(), next.calls.Load())
				}
			})
		})
	}
}

func TestHomeReconnectWaitLimitAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    time.Duration
		wantErr error
	}{
		{name: "startup"},
		{name: "standalone"},
		{name: "outage", want: 300 * time.Millisecond},
		{name: "earlier HTTP wait", want: 45 * time.Millisecond},
		{name: "request canceled", want: 20 * time.Millisecond, wantErr: context.Canceled},
		{name: "caller deadline", want: 20 * time.Millisecond, wantErr: context.DeadlineExceeded},
		{name: "shutdown", want: 20 * time.Millisecond},
		{name: "new generation", want: 20 * time.Millisecond},
		{name: "another failed publication", want: 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newReconnectManager(t)
				supervisor, stop := context.WithCancel(t.Context())
				defer stop()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				registry := executionregistry.New()
				d := &reconnectDispatcher{}
				switch tc.name {
				case "startup":
				case "standalone":
					manager.ClearHomeDispatchBundle(manager.PublishHomeDispatch(d, registry, 1))
				default:
					manager.ClearHomeDispatchBundle(manager.PublishManagedHomeDispatch(supervisor, d, registry, 1))
				}
				switch tc.name {
				case "earlier HTTP wait":
					ctx = home.WithReconnectStart(ctx, time.Now().Add(-255*time.Millisecond))
				case "request canceled":
					time.AfterFunc(tc.want, cancel)
				case "caller deadline":
					var cancelDeadline context.CancelFunc
					ctx, cancelDeadline = context.WithTimeout(ctx, tc.want)
					defer cancelDeadline()
				case "shutdown":
					time.AfterFunc(tc.want, stop)
				case "new generation":
					time.AfterFunc(tc.want, func() { manager.PublishManagedHomeDispatch(supervisor, d, registry, 2) })
				case "another failed publication":
					time.AfterFunc(210*time.Millisecond, func() {
						d.fenced.Store(true)
						manager.PublishManagedHomeDispatch(supervisor, d, registry, 1)
					})
				}
				start := time.Now()
				_, err := manager.Execute(ctx, []string{"home-execution"}, executor.Request{Model: "test"}, executor.Options{})
				if elapsed := time.Since(start); elapsed != tc.want {
					t.Fatalf("elapsed=%v want %v (error %v)", elapsed, tc.want, err)
				}
				var authErr *Error
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("got %v, want %v", err, tc.wantErr)
					}
				} else if !errors.As(err, &authErr) || authErr.Code != "home_unavailable" || authErr.HTTPStatus != http.StatusServiceUnavailable {
					t.Fatalf("expected Home 503, got %v", err)
				}
				if d.calls.Load() != 0 {
					t.Fatal("unavailable request dispatched")
				}
			})
		})
	}
}

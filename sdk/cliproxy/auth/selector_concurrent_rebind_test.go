package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type pausedAffinityFallback struct {
	calls  atomic.Int32
	resume chan struct{}
}

func (f *pausedAffinityFallback) Pick(_ context.Context, _, _ string, _ cliproxyexecutor.Options, pool []*Auth) (*Auth, error) {
	n := f.calls.Add(1)
	if n == 2 {
		<-f.resume
	}
	return pool[int(n-1)%len(pool)], nil
}

func TestSessionAffinityConcurrentQuotaRebind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fallback := &pausedAffinityFallback{resume: make(chan struct{})}
		s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: fallback})
		defer s.Stop()
		pool := []*Auth{{ID: "a", Provider: "codex"}, {ID: "b", Provider: "codex"}, {ID: "c", Provider: "codex"}}
		pick := func() string {
			opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Affinity": {"same-session"}}}
			a, err := s.Pick(t.Context(), "codex", "test", opts, pool)
			if err != nil || a == nil {
				t.Errorf("pick: %v", err)
				return ""
			}
			return a.ID
		}
		if got := pick(); got != "a" {
			t.Fatalf("first = %q", got)
		}
		until := time.Now().Add(time.Hour)
		pool[0].ModelStates = map[string]*ModelState{"test": {Unavailable: true, NextRetryAfter: until, Quota: QuotaState{Exceeded: true, NextRecoverAt: until}}}
		// Both requests discover the same quota failure before the first rebind completes.
		results := make(chan string, 2)
		for range 2 {
			go func() { results <- pick() }()
			synctest.Wait()
		}
		close(fallback.resume)
		first, second := <-results, <-results
		if first == "a" || first != second || pick() != first {
			t.Fatalf("split replacement: %q and %q", first, second)
		}
		if n := fallback.calls.Load(); n != 2 {
			t.Fatalf("got %d fallback picks, want 2", n)
		}
	})
}

func TestSessionAffinityConcurrentPickCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fallback := &pausedAffinityFallback{resume: make(chan struct{})}
		s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: fallback})
		defer s.Stop()
		pool := []*Auth{{ID: "a", Provider: "codex"}}
		pick := func(ctx context.Context, session string) error {
			opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Affinity": {session}}}
			_, err := s.Pick(ctx, "codex", "test", opts, pool)
			return err
		}
		if err := pick(t.Context(), "first"); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 2)
		go func() { result <- pick(t.Context(), "busy") }()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		go func() { result <- pick(ctx, "busy") }()
		synctest.Wait()
		cancel()
		if err := <-result; err != context.Canceled {
			t.Errorf("waiter got %v, want cancellation", err)
		}
		if err := pick(t.Context(), "unrelated"); err != nil {
			t.Error(err)
		}
		close(fallback.resume)
		if err := <-result; err != nil {
			t.Error(err)
		}
	})
}

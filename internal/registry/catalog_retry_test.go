package registry

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestRemoteCatalogRetrySchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attempts := make(chan time.Time, 1)
		var n int
		u := catalogUpdater{
			fetch: func(context.Context, string) ([]byte, error) {
				n++
				attempts <- time.Now()
				if n == 6 {
					return []byte("catalog"), nil
				}
				return nil, errors.New("unavailable")
			},
			publish: func([]byte) ([]string, error) { return nil, nil },
		}
		previous := time.Now()
		u.configure(ctx, "") // Default mirrors are remote sources too.
		for i, want := range []time.Duration{0, time.Minute, 5 * time.Minute, 15 * time.Minute, ModelsRefreshInterval, time.Minute, ModelsRefreshInterval, time.Minute} {
			now := <-attempts
			if got := now.Sub(previous); got != want {
				t.Fatalf("attempt %d: delay = %v, want %v", i+1, got, want)
			}
			previous = now
		}
		synctest.Wait()
		u.configure(ctx, "disabled")
		time.Sleep(ModelsRefreshInterval)
		synctest.Wait()
		if n != 8 {
			t.Fatalf("superseded updater fetched again: %d attempts", n)
		}
	})
}

package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaLateTurnReconcilesBeforePublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		m := NewManager(nil, &EarliestResetSelector{}, nil)
		a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
		if err != nil {
			t.Fatal(err)
		}
		ctx := internallogging.WithResponseHeadersHolder(context.Background())
		internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 20, now.Add(30*time.Second)), now)
		time.Sleep(20 * time.Second)
		internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}})
		time.Sleep(20 * time.Second)
		m.applyRoutingQuota(a, http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(now.Add(time.Hour).Unix())}}, time.Now())
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
		current, _ := m.GetByID(a.ID)
		if routingQuotaExhausted(current, time.Now(), "model") {
			t.Fatal("late turn inherited next-period reset")
		}
	})
}

func TestRoutingQuotaHistoryPreservesPreResetCorrection(t *testing.T) {
	for _, relative := range []bool{false, true} {
		for _, corrected := range []bool{false, true} {
			t.Run(fmt.Sprintf("relative=%v/corrected=%v", relative, corrected), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					base := time.Now().Truncate(time.Second)
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					original := poolTestHeaders("X-Codex-", 100, base.Add(30*time.Second))
					internallogging.SetResponseHeadersAt(ctx, original, base)
					m.applyRoutingQuota(a, original, base)
					for i := 0; i < 100; i++ {
						if i < 2 {
							time.Sleep(20 * time.Second)
						} else {
							time.Sleep(time.Second)
						}
						if i == 0 && !corrected {
							continue
						}
						metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(time.Hour).Unix())}}
						if relative {
							metadata = http.Header{"X-Codex-Primary-Reset-After-Seconds": {fmt.Sprint(int64(base.Add(time.Hour).Sub(time.Now()).Seconds()))}}
						}
						internallogging.MergeResponseHeaders(ctx, metadata)
						m.applyRoutingQuota(a, metadata, time.Now())
					}
					full, _ := m.GetByID(a.ID)
					want := routingQuotaExhausted(full, time.Now(), "model")
					// Use a clean account to replay the holder's bounded original frames.
					b, err := m.Register(context.Background(), &Auth{ID: t.Name() + "/compacted", Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					m.MarkResult(ctx, Result{AuthID: b.ID, Provider: "codex", Model: "model", Success: true})
					compacted, _ := m.GetByID(b.ID)
					if got := routingQuotaExhausted(compacted, time.Now(), "model"); got != want || got != corrected {
						t.Fatalf("compacted=%v full=%v corrected=%v", got, want, corrected)
					}
					if n := len(internallogging.GetQuotaWindowObservations(ctx)); n > 4 {
						t.Fatalf("history grew to %d frames", n)
					}
				})
			})
		}
	}
}

func TestRoutingQuotaDenialBasisAcceptsActiveDeadlineCorrection(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			reset := now.Add(10 * time.Minute)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			original := poolTestHeaders("X-Codex-", 20, now.Add(30*time.Second))
			original.Set("X-Codex-Allowed", "false")
			metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
			if reverse {
				m.applyRoutingQuota(a, metadata, now)
				m.applyRoutingQuota(a, original, now.Add(-time.Second))
			} else {
				m.applyRoutingQuota(a, original, now.Add(-time.Second))
				m.applyRoutingQuota(a, metadata, now)
			}
			current, _ := m.GetByID(a.ID)
			if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
				t.Fatalf("retry=%v want=%v", got, reset)
			}
			if !routingQuotaExhausted(current, now.Add(time.Minute), "model") {
				t.Fatal("stale denial deadline released active refusal")
			}
		})
	}
}

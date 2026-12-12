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
			for _, contracted := range []bool{false, true} {
				for _, newUsage := range []bool{false, true} {
					if contracted && !corrected {
						continue
					}
					t.Run(fmt.Sprintf("relative=%v/corrected=%v/contracted=%v/usage=%v", relative, corrected, contracted, newUsage), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							base := time.Now().Truncate(time.Second)
							m := NewManager(nil, &EarliestResetSelector{}, nil)
							a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
							if err != nil {
								t.Fatal(err)
							}
							ctx := internallogging.WithResponseHeadersHolder(context.Background())
							original := poolTestHeaders("X-Codex-", 100, base.Add(30*time.Second))
							if newUsage {
								original = poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second))
							}
							internallogging.SetResponseHeadersAt(ctx, original, base)
							m.applyRoutingQuota(a, original, base)
							time.Sleep(10 * time.Second)
							unchanged := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
							internallogging.MergeResponseHeaders(ctx, unchanged)
							m.applyRoutingQuota(a, unchanged, time.Now())
							if newUsage {
								usage := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
								internallogging.MergeResponseHeaders(ctx, usage)
								m.applyRoutingQuota(a, usage, time.Now())
							}
							for i := 0; i < 100; i++ {
								if i == 0 {
									time.Sleep(10 * time.Second)
								} else if i == 1 {
									if contracted {
										time.Sleep(15 * time.Second)
									} else {
										time.Sleep(20 * time.Second)
									}
								} else {
									time.Sleep(time.Second)
								}
								if i == 0 && !corrected {
									continue
								}
								deadline := base.Add(time.Hour)
								if i > 0 {
									deadline = base.Add(2 * time.Hour)
								}
								metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(deadline.Unix())}}
								if relative {
									metadata = http.Header{"X-Codex-Primary-Reset-After-Seconds": {fmt.Sprint(int64(deadline.Sub(time.Now()).Seconds()))}}
								}
								internallogging.MergeResponseHeaders(ctx, metadata)
								m.applyRoutingQuota(a, metadata, time.Now())
								if i == 0 && contracted {
									time.Sleep(5 * time.Second)
									contraction := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
									internallogging.MergeResponseHeaders(ctx, contraction)
									m.applyRoutingQuota(a, contraction, time.Now())
								}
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
							if got := routingQuotaExhausted(compacted, time.Now(), "model"); got != want || got != (corrected && !contracted) {
								t.Fatalf("compacted=%v full=%v corrected=%v", got, want, corrected)
							}
							if n := len(internallogging.GetQuotaWindowObservations(ctx)); n > 5 {
								t.Fatalf("history grew to %d frames", n)
							}
						})
					})
				}
			}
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

func TestRoutingQuotaUnchangedResetConfirmationRefreshesMetadata(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			base := time.Now().Truncate(time.Second).Add(-46 * time.Minute)
			reset := base.Add(time.Hour)
			old := poolTestHeaders("X-Codex-", 20, reset)
			metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
			exhausted := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
			if provider == "claude" {
				old = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
				metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
				exhausted = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
			}
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			for _, frame := range []struct {
				headers http.Header
				at      time.Time
			}{{old, base}, {metadata, base.Add(44 * time.Minute)}, {exhausted, base.Add(46 * time.Minute)}} {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, frame.headers, frame.at)
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
			}
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, base.Add(46*time.Minute), "model") {
				t.Fatal("fresh exhaustion lost")
			}
			if got := routingQuotaRetryAt(context.Background(), current, base.Add(46*time.Minute), "model"); !got.Equal(reset) {
				t.Fatalf("retry=%v want=%v", got, reset)
			}
			if routingQuotaExhausted(current, reset, "model") {
				t.Fatal("unchanged reset confirmation did not release exhaustion")
			}
		})
	}
}

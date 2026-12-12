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

func TestRoutingQuotaLateMetadataOrdering(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, contract := range []bool{false, true} {
			for _, order := range [][3]int{{1, 2, 3}, {1, 3, 2}, {2, 1, 3}, {2, 3, 1}, {3, 1, 2}, {3, 2, 1}} {
				t.Run(fmt.Sprintf("%s/contract=%v/order=%v", provider, contract, order), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						base := time.Now().Truncate(time.Second).Add(-time.Minute)
						prefix := "X-Codex-Primary-"
						usedKey := prefix + "Used-Percent"
						resetKey := prefix + "Reset-At"
						healthy, exhausted := "20", "100"
						if provider == "claude" {
							prefix = "Anthropic-Ratelimit-Unified-5h-"
							usedKey = prefix + "Utilization"
							resetKey = prefix + "Reset"
							healthy, exhausted = "0.2", "1"
						}
						old := http.Header{usedKey: {healthy}, resetKey: {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
						full := http.Header{usedKey: {exhausted}, resetKey: {fmt.Sprint(base.Add(60 * time.Second).Unix())}}
						confirmation := http.Header{resetKey: {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
						extension := http.Header{resetKey: {fmt.Sprint(base.Add(120 * time.Second).Unix())}}
						type frame struct {
							h  http.Header
							at time.Time
						}
						frames := []frame{{old, base}, {confirmation, base.Add(10 * time.Second)}, {full, base.Add(20 * time.Second)}, {extension, base.Add(40 * time.Second)}}
						if contract {
							frames = []frame{{old, base}, {http.Header{resetKey: {fmt.Sprint(base.Add(60 * time.Second).Unix())}}, base.Add(10 * time.Second)}, {confirmation, base.Add(20 * time.Second)}, {http.Header{usedKey: {exhausted}}, base.Add(40 * time.Second)}}
						}
						frames = []frame{frames[0], frames[order[0]], frames[order[1]], frames[order[2]]}
						m := NewManager(nil, &EarliestResetSelector{}, nil)
						a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
						if err != nil {
							t.Fatal(err)
						}
						for _, f := range frames {
							ctx := internallogging.WithResponseHeadersHolder(context.Background())
							internallogging.SetResponseHeadersAt(ctx, f.h, f.at)
							m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
						}
						current, _ := m.GetByID(a.ID)
						if !routingQuotaExhausted(current, base.Add(60*time.Second), "model") {
							t.Fatal("late metadata released fresh exhaustion")
						}
						if got := routingQuotaExhausted(current, base.Add(120*time.Second), "model"); got != contract {
							t.Fatalf("exhaustion at corrected deadline=%v, want %v", got, contract)
						}
					})
				})
			}
		}
	}
}

func TestRoutingQuotaVerificationRetainsNewerMetadata(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now().Truncate(time.Second).Add(-time.Minute)
				reset := base.Add(time.Hour)
				old := poolTestHeaders("X-Codex-", 20, reset)
				metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
				sibling := secondaryTestHeaders("X-Codex-", 20, base.Add(2*time.Hour))
				sibling.Set("X-Codex-Secondary-Window-Minutes", "300")
				if provider == "claude" {
					old = http.Header{"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-7d-Reset": {fmt.Sprint(reset.Unix())}}
					metadata = http.Header{"Anthropic-Ratelimit-Unified-7d-Reset": {fmt.Sprint(reset.Unix())}}
					sibling = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(2 * time.Hour).Unix())}}
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				record := func(h http.Header, at time.Time) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, h, at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
				}
				record(old, base)
				m.mu.Lock()
				markNativeQuotaVerified(m.auths[a.ID], "model", base.Add(5*time.Second))
				m.mu.Unlock()
				record(metadata, base.Add(10*time.Second))
				record(sibling, base.Add(20*time.Second))
				current, _ := m.GetByID(a.ID)
				if got := routingResetForAuth(current, base.Add(20*time.Second), "model"); !got.at.Equal(reset) {
					t.Fatalf("reset=%v want=%v", got.at, reset)
				}
			})
		})
	}
}

func TestRoutingQuotaLateFullContraction(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, confirmationAt := range []int{50, 60, 70} {
			for _, late := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/confirmation=%d/late=%v", provider, confirmationAt, late), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						base := time.Now().Truncate(time.Second).Add(-2 * time.Minute)
						usedKey, resetKey := "X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-At"
						healthy, exhausted := "20", "100"
						if provider == "claude" {
							usedKey, resetKey = "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset"
							healthy, exhausted = "0.2", "1"
						}
						m := NewManager(nil, &EarliestResetSelector{}, nil)
						a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
						if err != nil {
							t.Fatal(err)
						}
						record := func(h http.Header, seconds int) {
							ctx := internallogging.WithResponseHeadersHolder(context.Background())
							internallogging.SetResponseHeadersAt(ctx, h, base.Add(time.Duration(seconds)*time.Second))
							m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
						}
						record(http.Header{usedKey: {healthy}, resetKey: {fmt.Sprint(base.Add(time.Hour).Unix())}}, 0)
						full := http.Header{usedKey: {exhausted}, resetKey: {fmt.Sprint(base.Add(time.Minute).Unix())}}
						confirmation := http.Header{resetKey: {fmt.Sprint(base.Add(time.Hour).Unix())}}
						if late {
							record(confirmation, confirmationAt)
							record(full, 40)
						} else {
							record(full, 40)
							record(confirmation, confirmationAt)
						}
						current, _ := m.GetByID(a.ID)
						if got, want := routingQuotaExhausted(current, base.Add(70*time.Second), "model"), confirmationAt < 60; got != want {
							t.Fatalf("exhaustion=%v, want %v", got, want)
						}
					})
				})
			}
		}
	}
}

func TestRoutingQuotaCompactedCorrectionCrossesLiveFullFrame(t *testing.T) {
	for _, contraction := range []bool{false, true} {
		t.Run(fmt.Sprint(contraction), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now().Truncate(time.Second)
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				record := func(h http.Header, at time.Time) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, h, at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
				}
				initial, fullAt, fullReset, metadataAt, checkAt := 30, 20, 60, 15, 60
				if contraction {
					initial, fullAt, fullReset, metadataAt, checkAt = 120, 10, 30, 20, 45
				}
				old := poolTestHeaders("X-Codex-", 20, base.Add(time.Duration(initial)*time.Second))
				record(old, base)
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, old, base)
				extension := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(120 * time.Second).Unix())}}
				type step struct {
					seconds  int
					metadata bool
				}
				steps := []step{{metadataAt, true}, {fullAt, false}, {40, true}}
				if contraction {
					steps[0], steps[1] = steps[1], steps[0]
				}
				for _, step := range steps {
					time.Sleep(base.Add(time.Duration(step.seconds) * time.Second).Sub(time.Now()))
					if step.metadata {
						internallogging.MergeResponseHeaders(ctx, extension)
					} else {
						record(poolTestHeaders("X-Codex-", 100, base.Add(time.Duration(fullReset)*time.Second)), time.Now())
					}
				}
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
				if !contraction {
					record(http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(30 * time.Second).Unix())}}, base.Add(10*time.Second))
				}
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, base.Add(time.Duration(checkAt)*time.Second), "model") {
					t.Fatal("compacted correction lost the intervening full-frame proof")
				}
				if routingQuotaExhausted(current, base.Add(120*time.Second), "model") {
					t.Fatal("compacted correction blocked beyond its confirmed deadline")
				}
			})
		})
	}
}

func TestRoutingQuotaProofAcrossUsageUpdates(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, full := range []bool{false, true} {
			for first := range 4 {
				for second := range 4 {
					for third := range 4 {
						if first == second || first == third || second == third {
							continue
						}
						order := []int{first, second, third, 6 - first - second - third}
						t.Run(fmt.Sprintf("%s/full=%v/order=%v", provider, full, order), func(t *testing.T) {
							synctest.Test(t, func(t *testing.T) {
								base := time.Now().Truncate(time.Second).Add(-time.Minute)
								usedKey, resetKey := "X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-At"
								healthy, exhausted := "20", "100"
								if provider == "claude" {
									usedKey, resetKey = "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset"
									healthy, exhausted = "0.2", "1"
								}
								reset := func(seconds int) string { return fmt.Sprint(base.Add(time.Duration(seconds) * time.Second).Unix()) }
								frames := []http.Header{{usedKey: {healthy}, resetKey: {reset(30)}}, {resetKey: {reset(60)}}, {usedKey: {exhausted}}, {resetKey: {reset(120)}}}
								deadline := 120
								if full {
									frames = []http.Header{{usedKey: {healthy}, resetKey: {reset(60)}}, {resetKey: {reset(30)}}, {usedKey: {exhausted}, resetKey: {reset(60)}}, {resetKey: {reset(60)}}}
									deadline = 60
								}
								m := NewManager(nil, &EarliestResetSelector{}, nil)
								a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
								if err != nil {
									t.Fatal(err)
								}
								for _, i := range order {
									ctx := internallogging.WithResponseHeadersHolder(context.Background())
									internallogging.SetResponseHeadersAt(ctx, frames[i], base.Add(time.Duration([]int{0, 10, 20, 40}[i])*time.Second))
									m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
								}
								current, _ := m.GetByID(a.ID)
								if !routingQuotaExhausted(current, base.Add(45*time.Second), "model") {
									t.Fatal("publication order lost fresh exhaustion")
								}
								if routingQuotaExhausted(current, base.Add(time.Duration(deadline)*time.Second), "model") {
									t.Fatal("exhaustion survived the confirmed deadline")
								}
							})
						})
					}
				}
			}
		}
	}
}

func TestRoutingQuotaVerificationRetiresEvidenceHistory(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now().Truncate(time.Second).Add(-time.Minute)
				usedKey, resetKey := "X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-At"
				healthy, exhausted := "20", "100"
				if provider == "claude" {
					usedKey, resetKey = "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset"
					healthy, exhausted = "0.2", "1"
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				record := func(h http.Header, at time.Time) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, h, at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
				}
				record(http.Header{usedKey: {healthy}, resetKey: {fmt.Sprint(base.Add(30 * time.Second).Unix())}}, base)
				m.mu.Lock()
				markNativeQuotaVerified(m.auths[a.ID], "model", base.Add(5*time.Second))
				m.mu.Unlock()
				record(http.Header{usedKey: {exhausted}}, base.Add(20*time.Second))
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, base.Add(45*time.Second), "model") {
					t.Fatal("retired reset history released fresh post-verification exhaustion")
				}
			})
		})
	}
}

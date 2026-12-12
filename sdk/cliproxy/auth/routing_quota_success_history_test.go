package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaLateSuccessRetiresOriginalDenial(t *testing.T) {
	for _, success := range []bool{false, true} {
		for _, deniedAt := range []int{0, 15} {
			for _, scope := range []string{"model", "other"} {
				for _, unknownSibling := range []bool{false, true} {
					for _, used := range []int{100, 150} {
						for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
							t.Run(fmt.Sprintf("success=%v/deny=%d/scope=%s/unknown=%v/used=%d/order=%v", success, deniedAt, scope, unknownSibling, used, order), func(t *testing.T) {
								synctest.Test(t, func(t *testing.T) {
									base := time.Now().Truncate(time.Second).Add(-90 * time.Second)
									frames := []http.Header{{"X-Codex-Allowed": {"false"}}, {"X-Codex-Primary-Used-Percent": {"20"}}, poolTestHeaders("X-Codex-", used, base.Add(time.Minute))}
									if unknownSibling {
										frames[0].Set("X-Codex-Secondary-Window-Minutes", "10080")
										frames[0].Set("X-Codex-Secondary-Reset-At", fmt.Sprint(base.Add(time.Hour).Unix()))
									}
									m := NewManager(nil, &EarliestResetSelector{}, nil)
									cfg := &internalconfig.Config{}
									cfg.Codex.ModelLevelCooling = true
									m.SetConfig(cfg)
									a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
									if err != nil {
										t.Fatal(err)
									}
									for _, i := range order {
										ctx := internallogging.WithResponseHeadersHolder(context.Background())
										internallogging.SetResponseHeadersAt(ctx, frames[i], base.Add(time.Duration([]int{deniedAt, 10, 20}[i])*time.Second))
										result := Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}}
										if i == 1 {
											result.Model = scope
											if success {
												result.Success = true
												result.Error = nil
											}
										}
										m.MarkResult(ctx, result)
									}
									current, _ := m.GetByID(a.ID)
									if !routingQuotaExhausted(current, base.Add(45*time.Second), "model") {
										t.Fatal("later explicit exhaustion stopped blocking before reset")
									}
									want := !success || deniedAt >= 10 || scope != "model" || unknownSibling
									if got := routingQuotaExhausted(current, base.Add(75*time.Second), "model"); got != want {
										t.Fatalf("blocked=%v want=%v", got, want)
									}
								})
							})
						}
					}
				}
			}
		}
	}
}

func TestRoutingQuotaSuccessHistoryHandlesLateSiblingMetadata(t *testing.T) {
	for _, unknownAt := range []int{5, 15} {
		var visit func([]int, []int)
		visit = func(order, remaining []int) {
			if len(remaining) > 0 {
				for i, n := range remaining {
					visit(append(append([]int(nil), order...), n), append(append([]int(nil), remaining[:i]...), remaining[i+1:]...))
				}
				return
			}
			t.Run(fmt.Sprintf("unknownAt=%d/order=%v", unknownAt, order), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					base := time.Now().Truncate(time.Second).Add(-90 * time.Second)
					frames := []http.Header{{"X-Codex-Allowed": {"false"}}, {"X-Codex-Primary-Used-Percent": {"20"}}, {"X-Codex-Secondary-Window-Minutes": {"10080"}, "X-Codex-Secondary-Reset-At": {fmt.Sprint(base.Add(time.Hour).Unix())}}, {"X-Codex-Primary-Used-Percent": {"30"}}, poolTestHeaders("X-Codex-", 100, base.Add(time.Minute))}
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					for _, i := range order {
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						internallogging.SetResponseHeadersAt(ctx, frames[i], base.Add(time.Duration([]int{0, 10, unknownAt, 18, 20}[i])*time.Second))
						result := Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}}
						if i == 1 || i == 3 {
							result.Success = true
							result.Error = nil
						}
						m.MarkResult(ctx, result)
					}
					current, _ := m.GetByID(a.ID)
					if !routingQuotaExhausted(current, base.Add(45*time.Second), "model") {
						t.Fatal("later exhaustion disappeared")
					}
					if got, want := routingQuotaExhausted(current, base.Add(75*time.Second), "model"), unknownAt < 10; got != want {
						t.Fatalf("blocked=%v want=%v", got, want)
					}
				})
			})
		}
		visit(nil, []int{0, 1, 2, 3, 4})
	}
}

func TestRoutingQuotaHistoryKeepsDurationReceipt(t *testing.T) {
	at := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	w := RoutingQuotaWindow{observedAt: at, PeriodSeconds: 18000, durationObservedAt: at.Add(20 * time.Second)}
	history := routingWindowHistory(w)
	if len(history) != 1 || !history[0].ObservedAt.Equal(w.durationObservedAt) {
		t.Fatalf("duration metadata acquired an earlier receipt: %+v", history)
	}
	w.RemainingFraction = validRoutingFraction(0.8)
	w.ResetAt, w.resetObservedAt = at.Add(time.Hour), at.Add(10*time.Second)
	history = routingWindowHistory(w)
	if len(history) != 3 || !history[0].ObservedAt.Equal(at) || !history[0].HasUsage || history[0].PeriodSeconds != 0 || !history[0].ResetAt.IsZero() || !history[1].ObservedAt.Equal(w.resetObservedAt) || !history[2].ObservedAt.Equal(w.durationObservedAt) {
		t.Fatalf("original usage/reset/duration receipts changed: %+v", history)
	}
}

func TestRoutingQuotaRecoveryRequiresCurrentSiblingPeriod(t *testing.T) {
	for _, oldCounter := range []bool{false, true} {
		for _, currentCounter := range []bool{false, true} {
			for _, resetSeconds := range []int{30, 120} {
				var visit func([]int, []int)
				visit = func(order, remaining []int) {
					if len(remaining) > 0 {
						for i, n := range remaining {
							visit(append(append([]int(nil), order...), n), append(append([]int(nil), remaining[:i]...), remaining[i+1:]...))
						}
						return
					}
					t.Run(fmt.Sprintf("old=%v/current=%v/reset=%d/order=%v", oldCounter, currentCounter, resetSeconds, order), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							base := time.Now().Truncate(time.Second).Add(-90 * time.Second)
							frames := []http.Header{{}, {"X-Codex-Allowed": {"false"}}, {"X-Codex-Secondary-Reset-At": {fmt.Sprint(base.Add(time.Hour).Unix())}}, {}, {"X-Codex-Primary-Used-Percent": {"20"}}}
							if oldCounter {
								frames[0] = secondaryTestHeaders("X-Codex-", 20, base.Add(time.Duration(resetSeconds)*time.Second))
							}
							if currentCounter {
								frames[3] = http.Header{"X-Codex-Secondary-Used-Percent": {"20"}}
							}
							m := NewManager(nil, &EarliestResetSelector{}, nil)
							a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
							if err != nil {
								t.Fatal(err)
							}
							for _, i := range order {
								ctx := internallogging.WithResponseHeadersHolder(context.Background())
								internallogging.SetResponseHeadersAt(ctx, frames[i], base.Add(time.Duration([]int{0, 35, 40, 45, 50}[i])*time.Second))
								result := Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}}
								if i == 4 {
									result.Success = true
									result.Error = nil
								}
								m.MarkResult(ctx, result)
							}
							current, _ := m.GetByID(a.ID)
							want := !currentCounter && (!oldCounter || resetSeconds <= 50)
							if got := routingQuotaExhausted(current, base.Add(75*time.Second), "model"); got != want {
								t.Fatalf("blocked=%v want=%v", got, want)
							}
						})
					})
				}
				visit(nil, []int{0, 1, 2, 3, 4})
			}
		}
	}
}

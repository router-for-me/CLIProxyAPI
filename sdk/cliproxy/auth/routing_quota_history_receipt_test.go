package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestRoutingQuotaRejectedResetKeepsReceipt(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for first := range 3 {
			for second := range 3 {
				if first == second {
					continue
				}
				order := []int{first, second, 3 - first - second}
				t.Run(fmt.Sprintf("%s/%v", provider, order), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						base := time.Now().Truncate(time.Second).Add(-time.Minute)
						usedKey, resetKey := "X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-At"
						exhausted := "100"
						sibling := secondaryTestHeaders("X-Codex-", 20, base.Add(time.Hour))
						if provider == "claude" {
							usedKey, resetKey = "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset"
							exhausted = "1"
							sibling = http.Header{"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-7d-Reset": {fmt.Sprint(base.Add(time.Hour).Unix())}}
						}
						frames := []http.Header{{resetKey: {fmt.Sprint(base.Add(60 * time.Second).Unix())}}, {usedKey: {exhausted}}, {resetKey: {fmt.Sprint(base.Add(10 * time.Second).Unix())}}}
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
						for _, i := range order {
							record(frames[i], base.Add(time.Duration([]int{0, 20, 40}[i])*time.Second))
						}
						record(sibling, base.Add(45*time.Second))
						current, _ := m.GetByID(a.ID)
						if !routingQuotaExhausted(current, base.Add(60*time.Second), "model") {
							t.Fatal("rejected reset lost its receipt and revived an obsolete deadline")
						}
					})
				})
			}
		}
	}
}

func TestRoutingQuotaDisplacedDenialUsageAcceptsLateCorrection(t *testing.T) {
	for _, corrected := range []bool{false, true} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("corrected=%v/late=%v", corrected, late), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					base := time.Now().Truncate(time.Second).Add(-time.Minute)
					reset := base.Add(time.Hour)
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					record := func(h http.Header, at time.Time) {
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						internallogging.SetResponseHeadersAt(ctx, h, at)
						m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}})
					}
					record(poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second)), base)
					record(http.Header{"X-Codex-Allowed": {"false"}}, base.Add(20*time.Second))
					correction := func() {
						if corrected {
							record(http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}, base.Add(25*time.Second))
						}
					}
					if !late {
						correction()
					}
					record(poolTestHeaders("X-Codex-", 20, reset), base.Add(40*time.Second))
					if late {
						correction()
					}
					current, _ := m.GetByID(a.ID)
					if got := routingQuotaExhausted(current, base.Add(45*time.Second), "model"); got != corrected {
						t.Fatalf("exhaustion=%v want=%v", got, corrected)
					}
				})
			})
		}
	}
}

func TestRoutingQuotaVerifiedDenialUsesFreshMetadataOnly(t *testing.T) {
	for _, metadataAt := range []int{0, 10, 25} {
		t.Run(fmt.Sprint(metadataAt), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now().Truncate(time.Second).Add(-time.Minute)
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				record := func(h http.Header, at time.Time) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, h, at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}})
				}
				reset := fmt.Sprint(base.Add(30 * time.Second).Unix())
				record(poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second)), base)
				m.mu.Lock()
				markNativeQuotaVerified(m.auths[a.ID], "model", base.Add(5*time.Second))
				m.mu.Unlock()
				if metadataAt == 10 {
					record(http.Header{"X-Codex-Primary-Reset-At": {reset}}, base.Add(10*time.Second))
				}
				record(http.Header{"X-Codex-Allowed": {"false"}}, base.Add(20*time.Second))
				if metadataAt == 25 {
					record(http.Header{"X-Codex-Primary-Reset-At": {reset}}, base.Add(25*time.Second))
				}
				current, _ := m.GetByID(a.ID)
				if got, want := routingQuotaExhausted(current, base.Add(45*time.Second), "model"), metadataAt == 0; got != want {
					t.Fatalf("exhaustion=%v want=%v", got, want)
				}
			})
		})
	}
}

func TestRoutingQuotaLateDenialRecoversOriginalWindow(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("unknown=%v/late=%v", unknown, late), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					base := time.Now().Truncate(time.Second).Add(-time.Minute)
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					record := func(h http.Header, at time.Time) {
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						internallogging.SetResponseHeadersAt(ctx, h, at)
						m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}})
					}
					initial := poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second))
					if unknown {
						initial.Del("X-Codex-Primary-Used-Percent")
					}
					record(initial, base)
					deny := func() { record(http.Header{"X-Codex-Allowed": {"false"}}, base.Add(20*time.Second)) }
					if !late {
						deny()
					}
					record(poolTestHeaders("X-Codex-", 20, base.Add(time.Hour)), base.Add(40*time.Second))
					if late {
						deny()
					}
					current, _ := m.GetByID(a.ID)
					if routingQuotaExhausted(current, base.Add(45*time.Second), "model") {
						t.Fatal("late denial lost its original recovery window")
					}
				})
			})
		}
	}
}

// A usage-only exhaustion must survive replacement so a delayed denial can
// distinguish the exhausted primary from an unknown secondary window.
func TestRoutingQuotaLateDenialPreservesActualUsage(t *testing.T) {
	var visit func([]int, []int)
	visit = func(order, remaining []int) {
		if len(remaining) > 0 {
			for i, n := range remaining {
				visit(append(append([]int(nil), order...), n), append(append([]int(nil), remaining[:i]...), remaining[i+1:]...))
			}
			return
		}
		for _, compact := range []bool{false, true} {
			if compact && fmt.Sprint(order) != "[0 1 2 3 4]" {
				continue
			}
			t.Run(fmt.Sprintf("%v/compact=%v", order, compact), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					base := time.Now().Truncate(time.Second).Add(-time.Minute)
					if compact {
						base = time.Now()
					}
					initial := poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second))
					initial.Set("X-Codex-Secondary-Reset-At", fmt.Sprint(base.Add(65*time.Second).Unix()))
					initial.Set("X-Codex-Secondary-Window-Minutes", "10080")
					frames := []http.Header{initial, {"X-Codex-Primary-Used-Percent": {"100"}}, {"X-Codex-Allowed": {"false"}}, {"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(60 * time.Second).Unix())}}, poolTestHeaders("X-Codex-", 20, base.Add(time.Hour))}
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					publish := func() {
						m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}})
					}
					for _, i := range order {
						if compact {
							at := base.Add(time.Duration([]int{0, 10, 20, 25, 40}[i]) * time.Second)
							time.Sleep(at.Sub(time.Now()))
							internallogging.MergeResponseHeaders(ctx, frames[i])
						} else {
							ctx = internallogging.WithResponseHeadersHolder(context.Background())
							internallogging.SetResponseHeadersAt(ctx, frames[i], base.Add(time.Duration([]int{0, 10, 20, 25, 40}[i])*time.Second))
							publish()
						}
					}
					if compact {
						publish()
					}
					current, _ := m.GetByID(a.ID)
					if !routingQuotaExhausted(current, base.Add(45*time.Second), "model") {
						t.Fatal("released before corrected primary reset")
					}
					if routingQuotaExhausted(current, base.Add(60*time.Second), "model") {
						t.Fatal("lost primary exhaustion and waited for unknown secondary")
					}
				})
			})
		}
	}
	visit(nil, []int{0, 1, 2, 3, 4})
}

func TestRoutingQuotaHistoryCloneAndEquality(t *testing.T) {
	at := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	q := QuotaState{ObservedAt: at, Signals: map[string]string{"X-Codex-Primary-Used-Percent": "20"}}
	q.recordRoutingWindowHistory("X-Codex-Primary-", []util.QuotaWindowEvidence{{ObservedAt: at, HasUsage: true, RemainingFraction: 0.8}})
	q.routingPools = map[string]QuotaState{"pool": q.Clone()}
	q.routingScopes = map[string]QuotaState{"scope": q.Clone()}
	copy := q.Clone()
	if !samePassiveQuotaObservation(q, copy) {
		t.Fatal("clone changed history")
	}
	for _, location := range []string{"root", "pool", "scope"} {
		changed := q.Clone()
		target := &changed
		if location == "pool" {
			p := changed.routingPools["pool"]
			target = &p
		}
		if location == "scope" {
			s := changed.routingScopes["scope"]
			target = &s
		}
		target.windowHistory["X-Codex-Primary-"][0].RemainingFraction = 0
		if location == "pool" {
			changed.routingPools["pool"] = *target
		}
		if location == "scope" {
			changed.routingScopes["scope"] = *target
		}
		if samePassiveQuotaObservation(q, changed) {
			t.Fatalf("%s history change ignored", location)
		}
	}
	if !samePassiveQuotaObservation(q, copy) || q.windowHistory["X-Codex-Primary-"][0].RemainingFraction != 0.8 {
		t.Fatal("history clone aliases source")
	}
}

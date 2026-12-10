package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestRoutingQuotaExpiredEvidenceDoesNotDisplaceFreshPartial(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, age := range []time.Duration{routingQuotaMaxAge, routingQuotaMaxAge + time.Minute} {
			for _, reverse := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/age=%v/reverse=%v", provider, age, reverse), func(t *testing.T) {
					now := time.Now().Truncate(time.Second)
					reset := now.Add(30 * time.Second)
					oldHeaders := poolTestHeaders("X-Codex-", 100, now.Add(time.Hour))
					partial := poolTestHeaders("X-Codex-", 0, reset)
					partial.Del("X-Codex-Primary-Used-Percent")
					partial.Set("X-Codex-Allowed", "false")
					merge := func(a, b QuotaState) (QuotaState, bool) {
						return mergeCodexPoolObservation(a, b, "X-Codex-", time.Time{})
					}
					if provider == "claude" {
						oldHeaders = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
						partial = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
						merge = func(a, b QuotaState) (QuotaState, bool) { return mergeClaudeRoutingObservation(a, b, time.Time{}) }
					}
					old, latest := QuotaState{}, QuotaState{}
					old.ObserveResponseHeadersForProvider(provider, oldHeaders, now.Add(-age))
					latest.ObserveResponseHeadersForProvider(provider, partial, now)
					old, _ = merge(QuotaState{}, old)
					latest, _ = merge(QuotaState{}, latest)
					if reverse {
						old, latest = latest, old
					}
					merged, _ := merge(old, latest)
					a := &Auth{Provider: provider, Status: StatusActive, Quota: merged}
					if got := routingResetForAuth(a, now, "model").at; !got.Equal(reset) {
						t.Fatalf("reset=%v want fresh partial reset %v", got, reset)
					}
					if provider == "codex" {
						if !routingQuotaExhausted(a, now, "model") {
							t.Fatal("fresh denial ignored")
						}
						if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(reset) {
							t.Fatalf("retry=%v want fresh partial reset", got)
						}
						if routingQuotaExhausted(a, reset, "model") {
							t.Fatal("fresh denial survived its reset")
						}
					}
				})
			}
		}
	}
}

type routingQuotaNormalizedTestExecutor struct {
	schedulerTestExecutor
	fetch func(context.Context, *Auth) (*RoutingQuotaSnapshot, error)
}

func (e *routingQuotaNormalizedTestExecutor) FetchRoutingQuotaSnapshot(ctx context.Context, a *Auth) (*RoutingQuotaSnapshot, error) {
	return e.fetch(ctx, a)
}

func TestRoutingQuotaNativeNoObservationFallsBackToPlugin(t *testing.T) {
	for _, mode := range []string{"empty headers", "empty normalized", "explicit empty", "unrelated headers", "plugin error", "native data", "native error", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			nativeCalls, pluginCalls := 0, 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "empty normalized" || mode == "explicit empty" {
				m.RegisterExecutor(&routingQuotaNormalizedTestExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, fetch: func(context.Context, *Auth) (*RoutingQuotaSnapshot, error) {
					nativeCalls++
					if mode == "explicit empty" {
						return &RoutingQuotaSnapshot{}, nil
					}
					return nil, nil
				}})
			} else {
				m.RegisterExecutor(&routingQuotaTestExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, fetch: func(context.Context, *Auth) (http.Header, error) {
					nativeCalls++
					if mode == "unrelated headers" {
						return http.Header{"Server": {"fixture"}}, nil
					}
					if mode == "native data" {
						return poolTestHeaders("X-Codex-", 20, time.Now().Add(time.Hour)), nil
					}
					if mode == "native error" {
						return nil, errors.New("probe failed")
					}
					if mode == "cancelled" {
						cancel()
					}
					return nil, nil
				}})
			}
			m.SetRoutingQuotaProvider(&genericQuotaTestSource{fetch: func(_ context.Context, candidate *Auth) (*RoutingQuotaSnapshot, error) {
				pluginCalls++
				if mode == "plugin error" {
					return nil, errors.New("plugin unavailable")
				}
				if candidate.ID != a.ID || candidate.Attributes["api_key"] != "fixture" {
					t.Error("plugin lost credential context")
				}
				zero := 0.0
				return &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero}}}, nil
			}})
			poller := newRoutingQuotaPoller()
			now := time.Now()
			m.refreshRoutingQuotas(ctx, poller, now)
			poller.workers.Wait()
			m.refreshRoutingQuotas(ctx, poller, now.Add(time.Minute))
			poller.workers.Wait()
			wantPlugin := 0
			if mode == "empty headers" || mode == "empty normalized" || mode == "unrelated headers" || mode == "plugin error" {
				wantPlugin = 1
			}
			if nativeCalls != 1 || pluginCalls != wantPlugin {
				t.Fatalf("calls native=%d plugin=%d want 1,%d", nativeCalls, pluginCalls, wantPlugin)
			}
			current, _ := m.GetByID(a.ID)
			if wantPlugin == 1 && mode != "plugin error" && !routingQuotaExhausted(current, time.Now(), "model") {
				t.Fatal("fallback plugin exhaustion not applied")
			}
		})
	}
}

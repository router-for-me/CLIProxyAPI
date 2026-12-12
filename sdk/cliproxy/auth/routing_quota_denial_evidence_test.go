package auth

import (
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestRoutingQuotaSourceMetadataDoesNotRecoverDenial(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				at, reset := now.Add(-time.Minute), now.Add(time.Hour)
				denied := &RoutingQuotaSnapshot{ObservedAt: at, Denied: true, Windows: []RoutingQuotaWindow{{Name: "5h", PeriodSeconds: 18000, ResetAt: reset}}}
				metadata := &RoutingQuotaSnapshot{ObservedAt: at.Add(10 * time.Second), Windows: []RoutingQuotaWindow{{Name: "5h", PeriodSeconds: 18000, ResetAt: reset}}}
				a, b := denied, metadata
				if reverse {
					a, b = b, a
				}
				merged := reconcileRoutingSources(a, b, "model")
				auth := &Auth{Provider: "custom", Quota: QuotaState{Routing: merged}}
				if !routingQuotaExhausted(auth, now, "model") {
					t.Fatal("reset-only metadata recovered source denial")
				}
				if routingQuotaExhausted(auth, reset, "model") {
					t.Fatal("denial survived its reset")
				}
				auth = &Auth{Provider: "claude", Quota: QuotaState{Routing: denied}}
				auth.Quota.ObserveResponseHeadersForProvider("claude", http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}, metadata.ObservedAt)
				if !routingQuotaExhausted(auth, now, "model") {
					t.Fatal("native reset-only metadata recovered normalized denial")
				}
			})
		})
	}
}

func BenchmarkRoutingQuotaDenialHistory(b *testing.B) {
	for _, count := range []int{1000, 4000, 16000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			at := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
			history := make([]util.QuotaWindowEvidence, count)
			for i := range history {
				history[i] = util.QuotaWindowEvidence{ObservedAt: at.Add(time.Duration(i) * time.Millisecond), ResetAt: at.Add(time.Hour), HasUsage: true, RemainingFraction: 0.8}
			}
			deniedAt := at.Add(time.Duration(count) * time.Millisecond)
			q := QuotaState{ObservedAt: deniedAt, Signals: map[string]string{"X-Codex-Primary-Used-Percent": "20", "X-Codex-Primary-Reset-At": fmt.Sprint(at.Add(time.Hour).Unix()), "X-Codex-Allowed": "false"}, poolObservedAt: map[string]time.Time{"X-Codex-Primary-": history[count-1].ObservedAt, "X-Codex-": deniedAt}}
			q.recordRoutingWindowHistory("X-Codex-Primary-", history)
			b.ResetTimer()
			for b.Loop() {
				q.retireCodexDenial("X-Codex-")
				q.retainCodexDenialBasis("X-Codex-", time.Time{})
			}
		})
	}
}

func TestRoutingQuotaSourceMetadataDenialLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		original, receipt, corrected, recovery time.Duration
		healthy                                bool
	}{
		{"confirmation", time.Hour, 10 * time.Second, time.Hour, time.Hour, false},
		{"extension", time.Hour, 10 * time.Second, 2 * time.Hour, 2 * time.Hour, false},
		{"contraction", time.Hour, 10 * time.Second, 30 * time.Second, 30 * time.Second, false},
		{"crossed-period", 30 * time.Second, 40 * time.Second, time.Hour, 30 * time.Second, false},
		{"allowed-status", time.Hour, 10 * time.Second, time.Hour, 10 * time.Second, true},
	} {
		for usageIndex, usage := range []*float64{nil, validRoutingFraction(0), validRoutingFraction(0.8)} {
			for _, reverse := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/reverse=%v/usage=%v", tc.name, reverse, usageIndex), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						at := time.Now()
						original := &RoutingQuotaSnapshot{ObservedAt: at, Denied: true, Windows: []RoutingQuotaWindow{{Name: "5h", PeriodSeconds: 18000, ResetAt: at.Add(tc.original), RemainingFraction: usage}}}
						update := &RoutingQuotaSnapshot{ObservedAt: at.Add(tc.receipt), Windows: []RoutingQuotaWindow{{Name: "5h", PeriodSeconds: 18000, ResetAt: at.Add(tc.corrected), healthyStatus: tc.healthy}}}
						a, b := original, update
						if reverse {
							a, b = b, a
						}
						merged := reconcileRoutingSources(a, b, "model")
						native := &Auth{Provider: "claude", Quota: QuotaState{Routing: original}}
						headers := http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(update.Windows[0].ResetAt.Unix())}}
						if tc.healthy {
							headers.Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
						}
						native.Quota.ObserveResponseHeadersForProvider("claude", headers, update.ObservedAt)
						for _, auth := range []*Auth{{Provider: "custom", Quota: QuotaState{Routing: merged}}, native} {
							// A real allowed observation can recover a denial; calendar metadata alone cannot.
							checkAt := at.Add(tc.receipt + time.Second)
							want := tc.recovery > tc.receipt+time.Second
							if got := routingQuotaExhausted(auth, checkAt, "model"); got != want {
								t.Fatalf("blocked=%v want=%v", got, want)
							}
							if got := routingResetForAuth(auth, checkAt, "model"); !got.at.Equal(at.Add(tc.corrected)) {
								t.Fatalf("ranking reset=%v want=%v", got.at, at.Add(tc.corrected))
							}
							// Calendar updates do not extend the refusal's evidence lifetime.
							if routingQuotaExhausted(auth, at.Add(routingQuotaMaxAge), "model") {
								t.Fatal("metadata extended denial freshness")
							}
							if routingQuotaExhausted(auth, at.Add(tc.recovery), "model") {
								t.Fatal("denial survived recovery boundary")
							}
						}
					})
				})
			}
		}
	}
}

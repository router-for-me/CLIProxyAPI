package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaHealthyUsageAcceptsResetMetadata(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			reset := now.Add(30 * time.Second)
			healthy := http.Header{"X-Codex-Primary-Used-Percent": {"20"}}
			metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
			exhausted := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
			if provider == "claude" {
				healthy = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}}
				metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
				exhausted = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
			}
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			for i, h := range []http.Header{healthy, metadata, exhausted} {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, h, now.Add(time.Duration(i-2)*time.Second))
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
			}
			current, _ := m.GetByID(a.ID)
			if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
				t.Fatalf("retry=%v want=%v", got, reset)
			}
			if routingQuotaExhausted(current, reset, "model") {
				t.Fatal("healthy->metadata->exhausted lost known reset")
			}
		})
	}
}

func TestRoutingQuotaSourcesShareResetPreservation(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, nativeFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/native-first=%v", provider, nativeFirst), func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				reset := now.Add(30 * time.Second)
				healthy := 0.5
				a := &Auth{Provider: provider, Status: StatusActive}
				a.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now.Add(-time.Second), Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: reset, RemainingFraction: &healthy}}}
				headers := http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}}
				if provider == "claude" {
					headers = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
				}
				a.Quota.ObserveResponseHeadersForProvider(provider, headers, now)
				native := passiveRoutingQuota(routingQuotaAuthForModel(a, "model"), "model")
				plugin := a.Quota.Routing
				if nativeFirst {
					plugin, native = native, plugin
				}
				merged := reconcileRoutingSources(plugin, native, "model")
				if !routingSnapshotExhausted(merged, now, "model") || routingSnapshotExhausted(merged, reset, "model") {
					t.Fatalf("source order lost exhausted deadline: %+v", merged)
				}
			})
		}
	}
}

func TestRoutingQuotaResetMetadataCannotReviveResetUsage(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
			expired := poolTestHeaders("X-Codex-", 100, now.Add(-5*time.Minute))
			metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(now.Add(time.Hour).Unix())}}
			merge := func(dst, src QuotaState) QuotaState {
				q, _ := mergeCodexPoolObservation(dst, src, "X-Codex-", time.Time{})
				return q
			}
			if provider == "claude" {
				expired = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(-5 * time.Minute).Unix())}}
				metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
				merge = func(dst, src QuotaState) QuotaState {
					q, _ := mergeClaudeRoutingObservation(dst, src, time.Time{})
					return q
				}
			}
			old, next := QuotaState{}, QuotaState{}
			old.ObserveResponseHeadersForProvider(provider, expired, now.Add(-10*time.Minute))
			next.ObserveResponseHeadersForProvider(provider, metadata, now)
			q := merge(merge(QuotaState{}, old), next)
			if routingQuotaExhausted(&Auth{Provider: provider, Status: StatusActive, Quota: q}, now, "model") {
				t.Fatal("reset-only metadata revived exhaustion from the previous window")
			}
		})
	}
}

func TestRoutingQuotaInheritedResetSurvivesSourceExpiry(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, nativeDeadline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/native-deadline=%v", provider, nativeDeadline), func(t *testing.T) {
				now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
				reset := now.Add(10 * time.Minute)
				healthy, exhausted := 0.5, 0.0
				pluginAt, nativeAt := now.Add(-40*time.Minute), now.Add(-time.Minute)
				plugin := RoutingQuotaWindow{PeriodSeconds: 18000, ResetAt: reset, RemainingFraction: &healthy}
				headers := http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}}
				if provider == "claude" {
					headers = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
				}
				if nativeDeadline {
					pluginAt, nativeAt = nativeAt, pluginAt
					plugin.ResetAt, plugin.RemainingFraction = time.Time{}, &exhausted
					headers = poolTestHeaders("X-Codex-", 50, reset)
					headers.Set("X-Codex-Primary-Window-Minutes", "300")
					if provider == "claude" {
						headers = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.5"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
					}
				}
				a := &Auth{Provider: provider, Status: StatusActive}
				a.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: pluginAt, Windows: []RoutingQuotaWindow{plugin}}
				a.Quota.ObserveResponseHeadersForProvider(provider, headers, nativeAt)
				retry := routingQuotaRetryAt(context.Background(), a, now, "model")
				if !retry.Equal(reset) {
					t.Fatalf("retry=%v want=%v", retry, reset)
				}
				if !routingQuotaExhausted(a, now.Add(6*time.Minute), "model") {
					t.Fatal("exhaustion lost with the older source")
				}
				if routingQuotaExhausted(a, retry, "model") {
					t.Fatal("advertised retry still blocked after metadata source expired")
				}
			})
		}
	}
}

func TestRoutingQuotaHistoricalWindowCannotResolveNewDenial(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	zero := 0.0
	a := &Auth{Provider: "plugin", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Denied: true, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(-time.Minute), RemainingFraction: &zero}}}}}
	if !routingQuotaExhausted(a, now, "model") {
		t.Fatal("historical reset incorrectly resolved a new denial")
	}
	if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(now.Add(routingQuotaMaxAge)) {
		t.Fatalf("retry=%v", got)
	}
	a.Quota.Routing.verifiedModels = map[string]time.Time{"other": now.Add(time.Second)}
	if !routingQuotaExhausted(a, now.Add(2*time.Second), "model") {
		t.Fatal("verification of another model resolved a windowless denial")
	}
	if routingQuotaExhausted(a, now.Add(2*time.Second), "other") {
		t.Fatal("verification did not resolve the proved model's denial")
	}
}

func TestRoutingQuotaFutureSourceCannotOverrideCurrentEvidence(t *testing.T) {
	for _, futureNative := range []bool{false, true} {
		t.Run(fmt.Sprint(futureNative), func(t *testing.T) {
			now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
			zero, healthy := 0.0, 0.5
			nativeAt, pluginAt := now, now.Add(time.Minute)
			plugin := RoutingQuotaWindow{PeriodSeconds: 18000, RemainingFraction: &healthy}
			headers := poolTestHeaders("X-Codex-", 100, now.Add(time.Hour))
			headers.Set("X-Codex-Primary-Window-Minutes", "300")
			if futureNative {
				nativeAt, pluginAt = pluginAt, nativeAt
				headers = poolTestHeaders("X-Codex-", 50, now.Add(time.Hour))
				headers.Set("X-Codex-Primary-Window-Minutes", "300")
				plugin.RemainingFraction = &zero
			}
			a := &Auth{Provider: "codex", Status: StatusActive}
			a.Quota.Routing = &RoutingQuotaSnapshot{ObservedAt: pluginAt, Windows: []RoutingQuotaWindow{plugin}}
			a.Quota.ObserveResponseHeadersForProvider("codex", headers, nativeAt)
			if !routingQuotaExhausted(a, now, "model") {
				t.Fatal("future recovery superseded current exhaustion")
			}
		})
	}
}

func TestRoutingQuotaHealthySourcesRetainKnownReset(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	reset := now.Add(10 * time.Minute)
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			oldUsage, newUsage := 0.5, 0.7
			old := RoutingQuotaWindow{PeriodSeconds: 18000, ResetAt: reset, RemainingFraction: &oldUsage, observedAt: now.Add(-40 * time.Minute)}
			latest := RoutingQuotaWindow{PeriodSeconds: 18000, RemainingFraction: &newUsage, observedAt: now.Add(-time.Minute)}
			a := &RoutingQuotaSnapshot{ObservedAt: old.observedAt, Windows: []RoutingQuotaWindow{old}}
			b := &RoutingQuotaSnapshot{ObservedAt: latest.observedAt, Windows: []RoutingQuotaWindow{latest}}
			if reverse {
				a, b = b, a
			}
			got := reconcileRoutingSources(a, b)
			if len(got.Windows) != 1 || !got.Windows[0].ResetAt.Equal(reset) || *got.Windows[0].RemainingFraction != newUsage || !got.Windows[0].observedAt.Equal(latest.observedAt) {
				t.Fatalf("healthy source lost independent reset metadata: %+v", got)
			}
		})
	}
}

func TestRoutingQuotaElapsedResetMetadataReleasesOldExhaustion(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, reverse := range []bool{false, true} {
			for _, resetAge := range []time.Duration{30 * time.Second, 2 * time.Minute} {
				t.Run(fmt.Sprintf("%s/reverse=%v/reset-age=%v", provider, reverse, resetAge), func(t *testing.T) {
					now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
					usage := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
					metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(now.Add(-resetAge).Unix())}}
					if provider == "claude" {
						usage = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
						metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(-resetAge).Unix())}}
					}
					old, next := QuotaState{}, QuotaState{}
					old.ObserveResponseHeadersForProvider(provider, usage, now.Add(-time.Minute))
					next.ObserveResponseHeadersForProvider(provider, metadata, now)
					merge := func(dst, src QuotaState) QuotaState {
						if provider == "codex" {
							q, _ := mergeCodexPoolObservation(dst, src, "X-Codex-", time.Time{})
							return q
						}
						q, _ := mergeClaudeRoutingObservation(dst, src, time.Time{})
						return q
					}
					old, next = merge(QuotaState{}, old), merge(QuotaState{}, next)
					if reverse {
						old, next = next, old
					}
					a := &Auth{Provider: provider, Status: StatusActive, Quota: merge(old, next)}
					if blocked := routingQuotaExhausted(a, now, "model"); blocked != (resetAge > time.Minute) {
						t.Fatalf("blocked=%v reset-age=%v", blocked, resetAge)
					}
				})
			}
		}
	}
}

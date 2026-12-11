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

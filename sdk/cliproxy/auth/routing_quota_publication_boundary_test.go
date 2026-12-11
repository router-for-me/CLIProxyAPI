package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaLatePublicationRespectsPriorBoundary(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, lateAge := range []time.Duration{20 * time.Second, 35 * time.Second} {
			t.Run(fmt.Sprintf("%s/receipt=%v", provider, lateAge), func(t *testing.T) {
				base := time.Now().Truncate(time.Second).Add(-time.Minute)
				now := base.Add(40 * time.Second)
				old := poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second))
				metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(time.Hour).Unix())}}
				exhausted := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
				if provider == "claude" {
					old = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
					metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(time.Hour).Unix())}}
					exhausted = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				record := func(headers http.Header, at time.Time) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, headers, at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
				}
				record(old, base)
				record(metadata, now)
				record(exhausted, base.Add(lateAge))
				current, _ := m.GetByID(a.ID)
				if got := routingQuotaExhausted(current, now, "model"); got != (lateAge >= 30*time.Second) {
					t.Fatalf("blocked=%v late-receipt=%v", got, lateAge)
				}
			})
		}
	}
}

func TestRoutingQuotaPluginAnchorRespectsNativeMetadataBoundary(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, lateAge := range []time.Duration{20 * time.Second, 35 * time.Second} {
			t.Run(fmt.Sprintf("%s/receipt=%v", provider, lateAge), func(t *testing.T) {
				base := time.Now().Truncate(time.Second).Add(-time.Minute)
				now := base.Add(40 * time.Second)
				metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(time.Hour).Unix())}, "X-Codex-Primary-Window-Minutes": {"300"}}
				exhausted := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
				if provider == "claude" {
					metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(time.Hour).Unix())}}
					exhausted = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				healthy := 0.8
				m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &healthy, ResetAt: base.Add(30 * time.Second)}}}, base)
				for _, frame := range []struct {
					headers http.Header
					at      time.Time
				}{{metadata, now}, {exhausted, base.Add(lateAge)}} {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, frame.headers, frame.at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
				}
				current, _ := m.GetByID(a.ID)
				if got := routingQuotaExhausted(current, now, "model"); got != (lateAge >= 30*time.Second) {
					t.Fatalf("blocked=%v late-receipt=%v", got, lateAge)
				}
				native := passiveRoutingQuota(routingQuotaAuthForModel(current, "model"), "model")
				for _, pair := range [][2]*RoutingQuotaSnapshot{{current.Quota.Routing, native}, {native, current.Quota.Routing}} {
					merged := reconcileRoutingSources(pair[0], pair[1], "model")
					if got := routingSnapshotExhausted(merged, now, "model"); got != (lateAge >= 30*time.Second) {
						t.Fatalf("source order blocked=%v late-receipt=%v", got, lateAge)
					}
					if len(merged.Windows) != 1 || !merged.Windows[0].ResetAt.Equal(base.Add(time.Hour)) {
						t.Fatalf("lost next-period metadata: %+v", merged)
					}
				}
			})
		}
	}
}

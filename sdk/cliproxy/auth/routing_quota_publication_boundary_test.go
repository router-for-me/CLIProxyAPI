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
		for _, pluginAnchor := range []bool{false, true} {
			for _, metadataKind := range []string{"reset", "duration"} {
				if provider == "claude" && metadataKind == "duration" {
					continue
				}
				for _, explicitReset := range []bool{false, true} {
					for _, lateAge := range []time.Duration{20 * time.Second, 35 * time.Second} {
						for _, receiptOrder := range []bool{false, true} {
							t.Run(fmt.Sprintf("%s/plugin=%v/%s/explicit=%v/receipt=%v/ordered=%v", provider, pluginAnchor, metadataKind, explicitReset, lateAge, receiptOrder), func(t *testing.T) {
								base := time.Now().Truncate(time.Second).Add(-time.Minute)
								now, oldReset, nextReset := base.Add(40*time.Second), base.Add(30*time.Second), base.Add(time.Hour)
								old := poolTestHeaders("X-Codex-", 20, oldReset)
								metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(nextReset.Unix())}, "X-Codex-Primary-Window-Minutes": {"300"}}
								exhausted := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
								resetKey := "X-Codex-Primary-Reset-At"
								if metadataKind == "duration" {
									metadata.Del(resetKey)
								}
								if provider == "claude" {
									resetKey = "Anthropic-Ratelimit-Unified-5h-Reset"
									old = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, resetKey: {fmt.Sprint(oldReset.Unix())}}
									metadata = http.Header{resetKey: {fmt.Sprint(nextReset.Unix())}}
									exhausted = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
								}
								if explicitReset {
									exhausted.Set(resetKey, fmt.Sprint(nextReset.Unix()))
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
								if pluginAnchor {
									healthy := 0.8
									m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &healthy, ResetAt: oldReset}}}, base)
								} else {
									record(old, base)
								}
								if receiptOrder {
									record(exhausted, base.Add(lateAge))
									record(metadata, now)
								} else {
									record(metadata, now)
									record(exhausted, base.Add(lateAge))
								}
								current, _ := m.GetByID(a.ID)
								wantBlocked := lateAge >= 30*time.Second || explicitReset
								if got := routingQuotaExhausted(current, now, "model"); got != wantBlocked {
									t.Fatalf("blocked=%v, want %v", got, wantBlocked)
								}
								if pluginAnchor {
									native := passiveRoutingQuota(routingQuotaAuthForModel(current, "model"), "model")
									for _, pair := range [][2]*RoutingQuotaSnapshot{{current.Quota.Routing, native}, {native, current.Quota.Routing}} {
										merged := reconcileRoutingSources(pair[0], pair[1], "model")
										if got := routingSnapshotExhausted(merged, now, "model"); got != wantBlocked {
											t.Fatalf("source order blocked=%v, want %v", got, wantBlocked)
										}
										if metadataKind == "reset" && (len(merged.Windows) != 1 || !merged.Windows[0].ResetAt.Equal(nextReset)) {
											t.Fatalf("lost next-period metadata: %+v", merged)
										}
									}
								}
							})
						}
					}
				}
			}
		}
	}
}

package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaLaterResetMetadataPreservesUsage(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, reverse := range []bool{false, true} {
			for _, usage := range []string{"unknown", "healthy", "exhausted"} {
				for _, old := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/reverse=%v/%s/old=%v", provider, reverse, usage, old), func(t *testing.T) {
						now := time.Now().Truncate(time.Second)
						usedAt := now.Add(-time.Second)
						if old {
							usedAt = now.Add(-44 * time.Minute)
						}
						reset := now.Add(time.Hour)
						exhausted := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
						metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
						if usage != "unknown" {
							value := "100"
							if usage == "healthy" {
								value = "20"
							}
							metadata.Set("X-Codex-Primary-Used-Percent", value)
						}
						if provider == "claude" {
							exhausted = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
							metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
							if usage != "unknown" {
								value := "1"
								if usage == "healthy" {
									value = "0.2"
								}
								metadata.Set("Anthropic-Ratelimit-Unified-5h-Utilization", value)
							}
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
						if reverse {
							record(metadata, now)
							record(exhausted, usedAt)
						} else {
							record(exhausted, usedAt)
							record(metadata, now)
						}
						current, _ := m.GetByID(a.ID)
						if blocked := routingQuotaExhausted(current, now, "model"); blocked != (usage != "healthy") {
							t.Fatalf("blocked=%v usage=%s", blocked, usage)
						}
						if usage == "unknown" {
							want := usedAt.Add(routingQuotaMaxAge)
							if reset.Before(want) {
								want = reset
							}
							if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(want) {
								t.Fatalf("retry=%v want original usage expiry %v", got, want)
							}
							if routingQuotaExhausted(current, want, "model") {
								t.Fatal("reset-only metadata extended usage freshness")
							}
						}
					})
				}
			}
		}
	}
}

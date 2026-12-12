package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaFreshExhaustionSurvivesOldResetReceipt(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, reverse := range []bool{false, true} {
			for _, relative := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/reverse=%v/relative=%v", provider, reverse, relative), func(t *testing.T) {
					now := time.Now().Truncate(time.Second)
					old := now.Add(-44 * time.Minute)
					reset := now.Add(time.Hour)
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					full := poolTestHeaders("X-Codex-", 100, reset)
					partial := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
					healthy := poolTestHeaders("X-Codex-", 20, reset)
					if relative {
						full.Del("X-Codex-Primary-Reset-At")
						full.Set("X-Codex-Primary-Reset-After-Seconds", "6240")
					}
					if provider == "claude" {
						full = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
						partial = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
						healthy = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
					}
					record := func(headers http.Header, at time.Time) {
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						internallogging.SetResponseHeadersAt(ctx, headers, at)
						m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
					}
					if reverse {
						record(partial, now)
						record(full, old)
					} else {
						record(full, old)
						record(partial, now)
					}
					current, _ := m.GetByID(a.ID)
					if !routingQuotaExhausted(current, now.Add(2*time.Minute), "model") {
						t.Fatal("fresh exhaustion expired with 44-minute-old metadata")
					}
					if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(now.Add(routingQuotaMaxAge)) {
						t.Fatalf("retry=%v want fresh usage expiry %v", got, now.Add(routingQuotaMaxAge))
					}
					snapshot := routingSnapshotForAuth(current, now, "model")
					if len(snapshot.Windows) != 1 || !snapshot.Windows[0].ResetAt.Equal(reset) {
						t.Fatalf("known reset moved: %+v", snapshot.Windows)
					}
					record(healthy, now.Add(-10*time.Minute))
					current, _ = m.GetByID(a.ID)
					if !routingQuotaExhausted(current, now.Add(2*time.Minute), "model") {
						t.Fatal("older healthy completion erased fresh exhaustion")
					}
					if !newerRoutingQuotaBlocksVerify(context.Background(), current, "model", now.Add(-time.Minute), now.Add(time.Second)) {
						t.Fatal("fresh exhaustion did not veto older verification")
					}
					verified := current.Clone()
					if !supersedeVerifiedRoutingQuota(context.Background(), verified, "model", now.Add(time.Second), now.Add(2*time.Second)) || routingQuotaExhausted(verified, now.Add(2*time.Second), "model") {
						t.Fatal("newer verification did not retire fresh exhaustion")
					}
					healthy.Del("X-Codex-Primary-Reset-At")
					healthy.Del("Anthropic-Ratelimit-Unified-5h-Reset")
					record(healthy, now.Add(time.Second))
					current, _ = m.GetByID(a.ID)
					if routingQuotaExhausted(current, now.Add(2*time.Second), "model") {
						t.Fatal("newer complete recovery ignored")
					}
				})
			}
		}
	}
}

func TestRoutingQuotaFreshUsageOnlyFrameSurvivesOldHistoryReceipt(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-44 * time.Minute)
	reset := now.Add(time.Hour)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	headers := poolTestHeaders("X-Codex-", 100, reset)
	headers.Del("X-Codex-Primary-Reset-At")
	headers.Set("X-Codex-Primary-Reset-After-Seconds", "6240")
	internallogging.SetResponseHeadersAt(ctx, headers, old)
	internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}})
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
	current, _ := m.GetByID(a.ID)
	if !routingQuotaExhausted(current, now.Add(2*time.Minute), "model") {
		t.Fatal("fresh in-response exhaustion lost at old history expiry")
	}
	snapshot := routingSnapshotForAuth(current, now.Add(time.Second), "model")
	if len(snapshot.Windows) != 1 || !snapshot.Windows[0].ResetAt.Equal(reset) {
		t.Fatal("relative reset re-anchored to fresh exhaustion receipt")
	}
}

package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaHistoryReplaysExhaustionAfterSparseRecovery(t *testing.T) {
	for _, resetUpdate := range []bool{false, true} {
		for _, pastBase := range []bool{false, true} {
			t.Run(fmt.Sprintf("reset-update=%v/past-base=%v", resetUpdate, pastBase), func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				reset := now.Add(time.Hour)
				if pastBase {
					reset = now.Add(-30 * time.Second)
				}
				want := reset
				if pastBase {
					want = time.Time{}
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 20, reset), now.Add(-time.Minute))
				healthy := http.Header{"X-Codex-Primary-Used-Percent": {"30"}}
				if resetUpdate {
					want = now.Add(2 * time.Hour)
					healthy.Set("X-Codex-Primary-Reset-At", fmt.Sprint(want.Unix()))
				}
				internallogging.MergeResponseHeaders(ctx, healthy)
				internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}})
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, time.Now(), "model") {
					t.Fatal("newer exhaustion skipped after sparse healthy usage")
				}
				snapshot := routingSnapshotForAuth(current, time.Now(), "model")
				if snapshot == nil || len(snapshot.Windows) != 1 || !snapshot.Windows[0].ResetAt.Equal(want) {
					t.Fatalf("reset=%+v want=%v", snapshot, want)
				}
			})
		}
	}
}

func TestRoutingQuotaClaudeHealthyUpdatesRetainReset(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			reset := now.Add(30 * time.Second)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			record := func(h http.Header, at time.Time) {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, h, at)
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "claude", Model: "model", Success: true})
			}
			full := http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.8"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
			partial := http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.9"}}
			if reverse {
				record(partial, now.Add(-time.Second))
				record(full, now.Add(-2*time.Second))
			} else {
				record(full, now.Add(-2*time.Second))
				record(partial, now.Add(-time.Second))
			}
			current, _ := m.GetByID(a.ID)
			s := routingSnapshotForAuth(current, now, "model")
			if s == nil || len(s.Windows) != 1 || !s.Windows[0].ResetAt.Equal(reset) || s.Windows[0].RemainingFraction == nil || *s.Windows[0].RemainingFraction < 0.09 || *s.Windows[0].RemainingFraction > 0.11 {
				t.Fatalf("healthy partial dropped reset or usage: %+v", s)
			}
			record(http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}, now)
			current, _ = m.GetByID(a.ID)
			if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
				t.Fatalf("retry=%v want=%v", got, reset)
			}
			if routingQuotaExhausted(current, reset, "model") {
				t.Fatal("known reset did not release exhaustion")
			}
		})
	}
}

package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaFreshResetMetadataOutlivesOldUsage(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, healthyLast := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/healthy=%v", provider, healthyLast), func(t *testing.T) {
				now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
				reset := now.Add(10 * time.Minute)
				first := http.Header{"X-Codex-Primary-Used-Percent": {"20"}, "X-Codex-Primary-Window-Minutes": {"300"}}
				metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
				last := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
				if healthyLast {
					last.Set("X-Codex-Primary-Used-Percent", "30")
				}
				if provider == "claude" {
					first = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}}
					metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
					last = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}}
					if healthyLast {
						last.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.3")
					}
				}
				var q QuotaState
				observe := func(h http.Header, at time.Time) {
					incoming := QuotaState{}
					incoming.ObserveResponseHeadersForProvider(provider, h, at)
					if provider == "codex" {
						incoming.recordCodexPoolReceipts(nil)
						q, _ = mergeCodexPoolObservation(q, incoming, "X-Codex-", time.Time{})
					} else {
						q, _ = mergeClaudeRoutingObservation(q, incoming, time.Time{})
					}
				}
				for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
					q = QuotaState{}
					frames := []http.Header{first, metadata, last}
					times := []time.Time{now.Add(-44 * time.Minute), now, now.Add(2 * time.Minute)}
					for _, i := range order {
						observe(frames[i], times[i])
					}
					a := &Auth{Provider: provider, Status: StatusActive, Quota: q}
					snapshot := routingSnapshotForAuth(a, now.Add(2*time.Minute), "model")
					if snapshot == nil || len(snapshot.Windows) != 1 || !snapshot.Windows[0].ResetAt.Equal(reset) {
						t.Fatalf("order=%v: fresh reset lost: %+v", order, snapshot)
					}
					if routingQuotaExhausted(a, reset, "model") {
						t.Fatalf("order=%v: still blocked at reset", order)
					}
				}
				q = QuotaState{}
				observe(first, now.Add(-44*time.Minute))
				observe(metadata, now)
				a := &Auth{Provider: provider, Status: StatusActive, Quota: q}
				if snapshot := routingSnapshotForAuth(a, now.Add(time.Minute), "model"); snapshot != nil && len(snapshot.Windows) > 0 && snapshot.Windows[0].RemainingFraction != nil {
					t.Fatal("metadata refreshed old usage age")
				}

			})
		}
	}
}

func TestRoutingQuotaWebsocketResetOnlyFrame(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(30 * time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}}, now.Add(-time.Minute))
	internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}})
	retry := time.Second
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 429, Message: "terminal error"}, RetryAfter: &retry})
	current, _ := m.GetByID(a.ID)
	if got := routingQuotaRetryAt(context.Background(), current, now.Add(time.Second), "model"); !got.Equal(reset) {
		t.Fatalf("retry=%v want=%v", got, reset)
	}
	if routingQuotaExhausted(current, reset, "model") {
		t.Fatal("terminal reset-only frame was lost")
	}
}

package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaHealthyToExhaustedPreservesReset(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%v", provider, reverse), func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				reset := now.Add(30 * time.Second)
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				full := poolTestHeaders("X-Codex-", 90, reset)
				partial := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
				if provider == "claude" {
					full = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.9"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
					partial = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
				}
				record := func(headers http.Header, at time.Time) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, headers, at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
				}
				if reverse {
					record(partial, now)
					record(full, now.Add(-time.Second))
				} else {
					record(full, now.Add(-time.Second))
					record(partial, now)
				}
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, now, "model") {
					t.Fatal("exhaustion lost")
				}
				if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
					t.Fatalf("retry=%v want=%v", got, reset)
				}
				if routingQuotaExhausted(current, reset, "model") {
					t.Fatal("reset lost across separate responses")
				}
				recovered := full.Clone()
				if provider == "codex" {
					recovered.Set("X-Codex-Primary-Used-Percent", "20")
				} else {
					recovered.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.2")
				}
				record(recovered, now.Add(time.Second))
				record(partial, now)
				current, _ = m.GetByID(a.ID)
				if routingQuotaExhausted(current, now.Add(2*time.Second), "model") {
					t.Fatal("old exhaustion replaced newer recovery")
				}
			})
		}
	}
}

func TestRoutingQuotaHealthyHistoryThenExhaustionPreservesReset(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-44 * time.Minute)
	reset := now.Add(time.Hour)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	headers := poolTestHeaders("X-Codex-", 90, reset)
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

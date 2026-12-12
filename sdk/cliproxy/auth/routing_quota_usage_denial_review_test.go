package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaCodexUsageOnlyRecovery(t *testing.T) {
	for _, denied := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			for _, withReset := range []bool{false, true} {
				for _, history := range []bool{false, true} {
					t.Run(fmt.Sprintf("denied=%v/reverse=%v/reset=%v/history=%v", denied, reverse, withReset, history), func(t *testing.T) {
						now := time.Now().Truncate(time.Second)
						old := now.Add(-time.Minute)
						reset := now.Add(time.Hour)
						m := NewManager(nil, &EarliestResetSelector{}, nil)
						a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
						if err != nil {
							t.Fatal(err)
						}
						full := secondaryTestHeaders("X-Codex-", 100, reset)
						full.Del("X-Codex-Secondary-Reset-At")
						full.Set("X-Codex-Secondary-Reset-After-Seconds", "3660")
						if denied {
							full.Set("X-Codex-Allowed", "false")
						}
						partial := http.Header{"X-Codex-Secondary-Used-Percent": {"20"}}
						if withReset {
							partial.Set("X-Codex-Secondary-Reset-At", fmt.Sprint(reset.Add(time.Hour).Unix()))
						}
						record := func(h http.Header, at time.Time) {
							ctx := internallogging.WithResponseHeadersHolder(context.Background())
							internallogging.SetResponseHeadersAt(ctx, h, at)
							m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
						}
						if history {
							ctx := internallogging.WithResponseHeadersHolder(context.Background())
							internallogging.SetResponseHeadersAt(ctx, full, old)
							internallogging.MergeResponseHeaders(ctx, partial)
							if withReset {
								internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Secondary-Used-Percent": {"20"}})
							}
							m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
						} else if reverse {
							record(partial, now)
							record(full, old)
						} else {
							record(full, old)
							record(partial, now)
						}
						current, _ := m.GetByID(a.ID)
						if routingQuotaExhausted(current, time.Now(), "model") {
							t.Fatal("new healthy usage did not recover")
						}
						s := routingSnapshotForAuth(current, time.Now(), "model")
						if s == nil || len(s.Windows) != 1 || s.Windows[0].RemainingFraction == nil || *s.Windows[0].RemainingFraction != 0.8 {
							t.Fatalf("fresh usage missing: %+v", s)
						}
						if s.Windows[0].PeriodSeconds != 604800 {
							t.Fatalf("lost known weekly period: %+v", s.Windows)
						}
						want := reset
						if withReset {
							want = reset.Add(time.Hour)
						}
						if !s.Windows[0].ResetAt.Equal(want) {
							t.Fatalf("reset=%v want=%v", s.Windows[0].ResetAt, want)
						}
					})
				}
			}
		}
	}
}

func TestRoutingQuotaDenialRetryUsesOriginalWindows(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(30 * time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	record := func(h http.Header, at time.Time) { m.applyRoutingQuota(a, h, at) }
	record(secondaryTestHeaders("X-Codex-", 20, reset), now.Add(-2*time.Second))
	record(http.Header{"X-Codex-Allowed": {"false"}}, now.Add(-time.Second))
	record(poolTestHeaders("X-Codex-", 20, now.Add(10*time.Minute)), now)
	current, _ := m.GetByID(a.ID)
	if !routingQuotaExhausted(current, now, "model") {
		t.Fatal("denial lost")
	}
	if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
		t.Fatalf("retry=%v want=%v", got, reset)
	}
	if routingQuotaExhausted(current, reset, "model") {
		t.Fatal("not recovered at advertised retry")
	}
}

func TestRoutingQuotaCodexUsageWithoutKnownDuration(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	a := &Auth{Provider: "codex", Status: StatusActive}
	a.Quota.ObserveResponseHeadersForProvider("codex", http.Header{
		"X-Codex-Primary-Used-Percent": {"20"},
		"X-Codex-Primary-Reset-At":     {fmt.Sprint(now.Add(time.Hour).Unix())},
	}, now)
	snapshot := routingSnapshotForAuth(a, now, "model")
	if snapshot == nil || len(snapshot.Windows) != 1 || snapshot.Windows[0].RemainingFraction == nil || *snapshot.Windows[0].RemainingFraction != 0.8 || snapshot.Windows[0].PeriodSeconds != 0 {
		t.Fatalf("usage-only window lost or assigned an invented duration: %+v", snapshot)
	}
}

func TestRoutingQuotaUsageHistoryDoesNotRestorePreResetMetadata(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(ctx, secondaryTestHeaders("X-Codex-", 100, now.Add(time.Hour)), now.Add(-time.Minute))
	m.mu.Lock()
	invalidateResetQuotaObservation(&m.auths[a.ID].Quota, now.Add(-30*time.Second))
	m.mu.Unlock()
	internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Secondary-Used-Percent": {"20"}})
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
	current, _ := m.GetByID(a.ID)
	s := routingSnapshotForAuth(current, time.Now(), "model")
	if s == nil || len(s.Windows) != 1 || s.Windows[0].RemainingFraction == nil || *s.Windows[0].RemainingFraction != 0.8 {
		t.Fatalf("fresh usage lost: %+v", s)
	}
	if !s.Windows[0].ResetAt.IsZero() || s.Windows[0].PeriodSeconds != 0 {
		t.Fatalf("pre-reset metadata was republished: %+v", s.Windows)
	}
}

func TestRoutingQuotaLateExhaustionDoesNotReplaceOriginalDenial(t *testing.T) {
	for _, used := range []int{20, 100, -1} {
		t.Run(fmt.Sprint(used), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			originalReset := now.Add(10 * time.Minute)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			original := secondaryTestHeaders("X-Codex-", used, originalReset)
			if used < 0 {
				original.Del("X-Codex-Secondary-Used-Percent")
			}
			m.applyRoutingQuota(a, original, now.Add(-2*time.Second))
			m.applyRoutingQuota(a, http.Header{"X-Codex-Allowed": {"false"}}, now.Add(-time.Second))
			m.applyRoutingQuota(a, poolTestHeaders("X-Codex-", 100, now.Add(30*time.Second)), now)
			current, _ := m.GetByID(a.ID)
			if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(originalReset) {
				t.Fatalf("retry=%v want original denial %v", got, originalReset)
			}
			if !routingQuotaExhausted(current, now.Add(time.Minute), "model") {
				t.Fatal("later short exhaustion released independent original denial")
			}
			if routingQuotaExhausted(current, originalReset, "model") {
				t.Fatal("original denial did not recover")
			}
		})
	}
}

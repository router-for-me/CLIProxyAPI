package auth

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func BenchmarkRoutingQuotaSelectionHistory(b *testing.B) {
	for _, count := range []int{1000, 16000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			at := time.Now().Add(-time.Minute)
			reset := time.Now().Add(time.Hour).Truncate(time.Second)
			history := make([]util.QuotaWindowEvidence, count)
			for i := range history {
				history[i] = util.QuotaWindowEvidence{ObservedAt: at.Add(time.Duration(i) * time.Millisecond), ResetAt: reset, PeriodSeconds: 18000, HasUsage: true, RemainingFraction: 0.8}
			}
			q := QuotaState{}
			q.ObserveResponseHeadersForProvider("codex", poolTestHeaders("X-Codex-", 20, reset), history[count-1].ObservedAt)
			q.recordCodexPoolReceipts(nil)
			q.recordRoutingWindowHistory("X-Codex-Primary-", history)
			raw := q.Clone()
			raw.windowHistory = nil
			raw.routingPools = map[string]QuotaState{"X-Codex-\x00": q}
			auth := &Auth{ID: b.Name(), Provider: "codex", Status: StatusActive, Quota: raw}
			scheduler := newSchedulerForTest(&EarliestResetSelector{}, auth)
			pick := func() {
				if got, err := scheduler.pickSingle(context.Background(), "codex", "", cliproxyexecutor.Options{}, nil); err != nil || got == nil {
					b.Fatalf("pick failed: %v", err)
				}
			}
			pick()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				pick()
			}
		})
	}
}

func TestRoutingQuotaSelectionViewsKeepModelAndCredentialScope(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	auth := &Auth{ID: "same-id", Provider: "zcode", Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{
		{Name: "5h", PeriodSeconds: 18000, ResetAt: now.Add(time.Hour), Models: []string{"a"}},
		{Name: "5h", PeriodSeconds: 18000, ResetAt: now.Add(2 * time.Hour), Models: []string{"b"}},
	}}}}
	ctx := withRoutingQuotaSelectionViews(context.Background())
	if got := routingResetForSelection(ctx, auth, now, "a"); !got.at.Equal(now.Add(time.Hour)) {
		t.Fatal("wrong model-a reset")
	}
	if got := routingResetForSelection(ctx, auth, now, "b"); !got.at.Equal(now.Add(2 * time.Hour)) {
		t.Fatal("model-a view leaked into model-b")
	}
	other := auth.Clone()
	other.Quota.Routing.Windows[0].ResetAt = now.Add(3 * time.Hour)
	if got := routingResetForSelection(ctx, other, now, "a"); !got.at.Equal(now.Add(3 * time.Hour)) {
		t.Fatal("credential snapshots with equal IDs shared a view")
	}
	auth.Quota.Routing.Windows[0].ResetAt = now.Add(4 * time.Hour)
	if got := routingResetForSelection(ctx, auth, now, "a"); !got.at.Equal(now.Add(time.Hour)) {
		t.Fatal("selection rebuilt an already reconciled view")
	}
	if got := routingResetForSelection(withRoutingQuotaSelectionViews(ctx), auth, now, "a"); !got.at.Equal(now.Add(4 * time.Hour)) {
		t.Fatal("new selection retained an old observation")
	}
}

func TestRoutingQuotaSelectionViewsStillExpire(t *testing.T) {
	for _, expireAge := range []bool{false, true} {
		t.Run(fmt.Sprint(expireAge), func(t *testing.T) {
			now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
			observed, reset := now, now.Add(time.Second)
			if expireAge {
				observed = now.Add(-routingQuotaMaxAge + time.Second)
				reset = now.Add(time.Hour)
			}
			auth := &Auth{Provider: "zcode", Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: observed, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: validRoutingFraction(0), ResetAt: reset}}}}}
			ctx := withRoutingQuotaSelectionViews(context.Background())
			if !routingQuotaExhaustedForRequest(ctx, auth, now, "") {
				t.Fatal("fixture was not blocked")
			}
			if routingQuotaExhaustedForRequest(ctx, auth, now.Add(2*time.Second), "") {
				t.Fatal("reused view ignored expiry or reset")
			}
			if got := routingResetForSelection(ctx, auth, now.Add(2*time.Second), ""); !got.at.IsZero() {
				t.Fatal("ranking retained an expired view")
			}
		})
	}
}

func TestEarliestResetPickCreatesFreshSelectionScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		auth := func(id string, reset time.Time) *Auth {
			return &Auth{ID: id, Provider: "zcode", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: reset, RemainingFraction: validRoutingFraction(0.8)}}}}}
		}
		a, b := auth("a", now.Add(time.Hour)), auth("b", now.Add(2*time.Hour))
		ctx := withRoutingQuotaSelectionViews(context.Background())
		selector := &EarliestResetSelector{}
		if got, err := selector.Pick(ctx, "zcode", "", cliproxyexecutor.Options{}, []*Auth{a, b}); err != nil || got == nil || got.ID != a.ID {
			t.Fatalf("initial pick=%v error=%v", got, err)
		}
		routingSnapshotForSelection(ctx, a, now, "")
		a.Quota.Routing.Windows[0].ResetAt = now.Add(3 * time.Hour)
		if got, err := selector.Pick(ctx, "zcode", "", cliproxyexecutor.Options{}, []*Auth{a, b}); err != nil || got == nil || got.ID != b.ID {
			t.Fatalf("new pick reused caller's old view: %v error=%v", got, err)
		}
	})
}

func TestRoutingQuotaSelectionViewsKeepNativeModelScope(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	auth := &Auth{Provider: "codex", ModelStates: map[string]*ModelState{}}
	for i, model := range []string{"a", "b"} {
		q := QuotaState{}
		q.ObserveResponseHeadersForProvider("codex", poolTestHeaders("X-Codex-", 20, now.Add(time.Duration(i+1)*time.Hour)), now)
		q.observationModel = model
		q.recordCodexPoolReceipts(nil)
		auth.ModelStates[model] = &ModelState{Quota: q}
	}
	ctx := withRoutingQuotaSelectionViews(context.Background())
	for _, model := range []string{"a", "b", "a"} {
		expected := now.Add(time.Hour)
		if model == "b" {
			expected = now.Add(2 * time.Hour)
		}
		if got := routingResetForSelection(ctx, auth, now, model); !got.at.Equal(expected) {
			t.Fatalf("model=%s reset=%v want=%v", model, got.at, expected)
		}
	}
}

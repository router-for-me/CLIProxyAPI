package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func poolTestHeaders(prefix string, used int, reset time.Time) http.Header {
	h := make(http.Header)
	h.Set(prefix+"Primary-Window-Minutes", "300")
	h.Set(prefix+"Primary-Used-Percent", fmt.Sprint(used))
	h.Set(prefix+"Primary-Reset-At", fmt.Sprint(reset.Unix()))
	return h
}

func TestProbedIndependentPoolsSurvivePartialResponse(t *testing.T) {
	now := time.Now()
	for _, preserved := range []struct{ prefix, model, other string }{
		{"X-Codex-Bengalfox-", "gpt-5.3-codex-spark", "X-Codex-"},
		{"X-Codex-", "gpt-5.3-codex", "X-Codex-Bengalfox-"},
	} {
		t.Run(preserved.model, func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			base, err := m.Register(context.Background(), &Auth{ID: "pools", Provider: "codex"})
			if err != nil {
				t.Fatal(err)
			}
			probe := poolTestHeaders(preserved.prefix, 100, now.Add(time.Hour))
			m.applyRoutingQuota(base, probe, now)
			partial := poolTestHeaders(preserved.other, 1, now.Add(2*time.Hour))
			ctx := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeadersAt(ctx, partial, now.Add(time.Second))
			m.MarkResult(ctx, Result{AuthID: base.ID, Provider: "codex", Model: "gpt-5.3-codex", Success: true})
			snapshot, _ := m.GetByID(base.ID)
			selected := routingQuotaAuthForModel(snapshot, preserved.model)
			if selected == nil || selected.Quota.Signals[http.CanonicalHeaderKey(preserved.prefix+"Primary-Used-Percent")] != "100" {
				t.Fatalf("probe lost after partial response: %#v", selected)
			}
		})
	}
}

func TestRoutingPoolsReceiptOrderCloneMergeAndReset(t *testing.T) {
	now := time.Now()
	main := poolTestHeaders("X-Codex-", 100, now.Add(time.Hour))
	side := poolTestHeaders("X-Codex-Bengalfox-", 1, now.Add(time.Hour))
	q := QuotaState{}
	q.retainCodexRoutingPools(main, nil, now, "main", "alias")
	before := q.Clone()
	mixed := main.Clone()
	for k, v := range side {
		mixed[k] = v
	}
	receipts := map[string]time.Time{}
	for k := range main {
		receipts[k] = now.Add(-time.Second)
	}
	for k := range side {
		receipts[k] = now.Add(time.Second)
	}
	q.retainCodexRoutingPools(mixed, receipts, now.Add(time.Second), "main", "alias")
	if len(before.routingPools) != 1 || samePassiveQuotaObservation(before, q) {
		t.Fatal("clone isolation or scheduler change detection failed")
	}
	for _, pool := range q.routingPools {
		if pool.observationModel == "main" && !pool.ObservedAt.Equal(now) {
			t.Fatal("side-pool receipt refreshed old main data")
		}
	}
	q.ObserveResponseHeadersForProvider("codex", mixed, now.Add(time.Second))
	q.recordCodexPoolReceipts(receipts)
	q.observationModel = "main"
	selected := routingQuotaAuthForModel(&Auth{Provider: "codex", Quota: q}, "main")
	if selected == nil || !selected.Quota.ObservedAt.Equal(now) {
		t.Fatal("mixed-response root timestamp overrode per-pool receipt")
	}
	newer := QuotaState{ObservedAt: now.Add(time.Minute)}
	merged := mergeQuotaObservation(newer, q)
	if len(merged.routingPools) != 2 {
		t.Fatal("raw timestamp discarded independent pools")
	}
	invalidateResetQuotaObservation(&merged, now.Add(2*time.Minute))
	merged = mergeQuotaObservation(merged, q)
	if len(merged.routingPools) != 0 {
		t.Fatal("merge resurrected pre-reset pools")
	}
	if merged.retainCodexRoutingPools(main, nil, now, "main", "alias") {
		t.Fatal("pre-reset response resurrected pool")
	}
	if !merged.retainCodexRoutingPools(main, nil, now.Add(3*time.Minute), "main", "alias") {
		t.Fatal("post-reset observation rejected")
	}
}

func TestRoutingPoolsAliasesDoNotEvictIndependentPool(t *testing.T) {
	now := time.Now()
	q := QuotaState{}
	q.retainCodexRoutingPools(poolTestHeaders("X-Codex-Bengalfox-", 100, now.Add(time.Hour)), nil, now, "", "")
	for i := 0; i < 70; i++ {
		q.retainCodexRoutingPools(poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)), nil, now.Add(time.Duration(i+1)*time.Second), "main", fmt.Sprintf("alias-%d", i))
	}
	a := &Auth{Provider: "codex", Quota: q}
	if routingQuotaAuthForModel(a, "gpt-5.3-codex-spark") == nil {
		t.Fatal("aliases of the same upstream evicted independent Spark pool")
	}
	if len(q.routingPools) != 2 {
		t.Fatalf("pool count=%d want 2 independent scopes", len(q.routingPools))
	}
}

func TestCodexExplicitAllowOverridesFullUsageWindow(t *testing.T) {
	type observation struct {
		allowed      string
		limitReached string
	}
	for _, tc := range []struct {
		name         string
		observations []observation
		wantBlocked  bool
	}{
		{
			name:         "allowed with full window",
			observations: []observation{{allowed: "true", limitReached: "false"}},
		},
		{
			name: "recovered from denial",
			observations: []observation{
				{allowed: "false", limitReached: "true"},
				{allowed: "true", limitReached: "false"},
			},
		},
		{
			name:         "allowed limit flag",
			observations: []observation{{limitReached: "false"}},
		},
		{
			name:         "full window without policy status",
			observations: []observation{{}},
			wantBlocked:  true,
		},
		{
			name:         "allowed false",
			observations: []observation{{allowed: "false"}},
			wantBlocked:  true,
		},
		{
			name: "fresh denial after recovery",
			observations: []observation{
				{allowed: "true", limitReached: "false"},
				{allowed: "false", limitReached: "true"},
			},
			wantBlocked: true,
		},
		{
			name:         "conflicting policy status",
			observations: []observation{{allowed: "true", limitReached: "true"}},
			wantBlocked:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Add(-10 * time.Second).Truncate(time.Second)
			reset := now.Add(24 * time.Hour)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			for i, observation := range tc.observations {
				headers := poolTestHeaders("X-Codex-", 100, reset)
				if observation.allowed != "" {
					headers.Set("X-Codex-Allowed", observation.allowed)
				}
				if observation.limitReached != "" {
					headers.Set("X-Codex-Limit-Reached", observation.limitReached)
				}
				m.applyRoutingQuota(a, headers, now.Add(time.Duration(i)*time.Second))
			}
			current, _ := m.GetByID(a.ID)
			at := time.Now()
			if got := routingQuotaExhausted(current, at, "gpt-6.1-sol"); got != tc.wantBlocked {
				t.Fatalf("exhausted=%v want %v", got, tc.wantBlocked)
			}
			if got := routingQuotaRetryAt(context.Background(), current, at, "gpt-6.1-sol"); !got.IsZero() != tc.wantBlocked {
				t.Fatalf("retry=%v want blocked reset=%v", got, tc.wantBlocked)
			}
			selected, errSelect := (&EarliestResetSelector{}).Pick(context.Background(), "codex", "gpt-6.1-sol", cliproxyexecutor.Options{}, []*Auth{current})
			if tc.wantBlocked {
				if errSelect == nil {
					t.Fatalf("selection succeeded for blocked credential: %v", selected)
				}
			} else if errSelect != nil || selected == nil || selected.ID != current.ID {
				t.Fatalf("selection got %v, err=%v, want auth %s", selected, errSelect, current.ID)
			}
		})
	}
}

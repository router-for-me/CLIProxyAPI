package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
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

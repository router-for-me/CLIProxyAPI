package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaDenialDoesNotMigrateWhenBlockerExpires(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		name             string
		age, reset, want time.Duration
	}{
		{"reset before expiry", routingQuotaMaxAge - time.Minute, 5 * time.Second, 5 * time.Second},
		{"expiry before reset", routingQuotaMaxAge - 5*time.Second, time.Hour, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := poolTestHeaders("X-Codex-", 100, now.Add(tc.reset))
			receipts := make(map[string]time.Time)
			for key := range headers {
				receipts[key] = now.Add(-tc.age)
			}
			for key, vals := range secondaryTestHeaders("X-Codex-", 20, now.Add(24*time.Hour)) {
				headers[key] = vals
				receipts[key] = now
			}
			headers.Set("X-Codex-Allowed", "false")
			receipts["X-Codex-Allowed"] = now
			q := QuotaState{}
			q.ObserveResponseHeadersForProvider("codex", headers, now)
			q.recordCodexPoolReceipts(receipts)
			q.retainCodexRoutingPools(headers, receipts, now, "", "")
			a := &Auth{Provider: "codex", Status: StatusActive, Quota: q}
			if !routingQuotaExhausted(a, now, "gpt-5.3-codex") {
				t.Fatal("active primary window did not block")
			}
			if got := routingQuotaRetryAt(context.Background(), a, now, "gpt-5.3-codex"); !got.Equal(now.Add(tc.want)) {
				t.Fatalf("deadline=%v want %v", got, now.Add(tc.want))
			}
			for _, at := range []time.Time{now.Add(tc.want), now.Add(routingQuotaMaxAge - tc.age + time.Second), now.Add(2 * time.Minute)} {
				if routingQuotaExhausted(a, at, "gpt-5.3-codex") {
					t.Fatalf("denial migrated to healthy secondary at %v", at)
				}
			}
		})
	}
}

func TestRoutingQuotaClaudeExactRoutesRetainIndependentObservations(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(fmt.Sprint(affinity), func(t *testing.T) {
			var selector Selector = &EarliestResetSelector{}
			if affinity {
				wrapped := NewSessionAffinitySelector(selector)
				t.Cleanup(wrapped.Stop)
				selector = wrapped
			}
			m := NewManager(nil, selector, nil)
			cfg := &internalconfig.Config{}
			cfg.Claude.ModelLevelCooling = true
			cfg.ClaudeKey = []internalconfig.ClaudeKey{{APIKey: "a-key", Models: []internalconfig.ClaudeModel{{Name: "claude-opus-4-6", Alias: "public"}, {Name: "claude-sonnet-4-6", Alias: "public(low)"}}}}
			m.SetConfig(cfg)
			m.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			a := &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive, Attributes: map[string]string{"api_key": "a-key"}}
			registry.GetGlobalRegistry().RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: "public"}, {ID: "public(low)"}, {ID: "claude-opus-4-6"}, {ID: "claude-sonnet-4-6"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			if _, err := m.Register(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			record := func(route string, rejected bool) {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				status, used := "allowed", "0.2"
				if rejected {
					status, used = "rejected", "1"
				}
				internallogging.SetResponseHeaders(ctx, http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {status}, "Anthropic-Ratelimit-Unified-5h-Utilization": {used}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(time.Now().Add(time.Hour).Unix())}})
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "claude", Model: route, RouteModel: route, Success: true})
			}
			record("public(low)", true)
			record("public", false)
			current, _ := m.GetByID(a.ID)
			if m.IsAuthAvailableForModel(current, "public(low)", time.Now()) {
				t.Fatal("plain route erased exhausted exact-route quota")
			}
			if !m.IsAuthAvailableForModel(current, "public", time.Now()) {
				t.Fatal("exact-route quota blocked plain route")
			}
			if _, err := m.SelectAuth(context.Background(), "claude", "public(low)", cliproxyexecutor.Options{}); err == nil {
				t.Fatal("exhausted exact route selected")
			}
			record("public(low)", false)
			current, _ = m.GetByID(a.ID)
			if !m.IsAuthAvailableForModel(current, "public(low)", time.Now()) {
				t.Fatal("newer exact-route recovery ignored")
			}
		})
	}
}

func TestRoutingQuotaFreshDenialDoesNotUseAlreadyExpiredBlocker(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	headers := poolTestHeaders("X-Codex-", 100, now.Add(time.Hour))
	receipts := make(map[string]time.Time)
	for key := range headers {
		receipts[key] = now.Add(-routingQuotaMaxAge - time.Minute)
	}
	for key, vals := range secondaryTestHeaders("X-Codex-", 20, now.Add(24*time.Hour)) {
		headers[key] = vals
		receipts[key] = now
	}
	headers.Set("X-Codex-Allowed", "false")
	receipts["X-Codex-Allowed"] = now
	q := QuotaState{}
	q.ObserveResponseHeadersForProvider("codex", headers, now)
	q.recordCodexPoolReceipts(receipts)
	a := &Auth{Provider: "codex", Status: StatusActive, Quota: q}
	if !routingQuotaExhausted(a, now, "gpt-5.3-codex") {
		t.Fatal("expired historical window suppressed a new explicit denial")
	}
}

func TestRoutingQuotaScopesCloneMergeResetAndBounds(t *testing.T) {
	now := time.Now()
	headers := http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
	q := QuotaState{}
	if !q.retainRoutingScope("claude", headers, now, "sonnet", "public(low)") {
		t.Fatal("scope not retained")
	}
	cloned := q.Clone()
	cloned.routingScopes["sonnet"].Signals["Anthropic-Ratelimit-Unified-5h-Status"] = "allowed"
	if q.routingScopes["sonnet"].Signals["Anthropic-Ratelimit-Unified-5h-Status"] != "rejected" {
		t.Fatal("clone shared scope signals")
	}
	if samePassiveQuotaObservation(q, cloned) {
		t.Fatal("scheduler ignored changed upstream scope")
	}
	merged := mergeQuotaObservation(QuotaState{ObservedAt: now.Add(time.Minute), observationModel: "opus"}, q)
	if len(merged.routingScopes) != 1 {
		t.Fatal("newer root timestamp discarded independent scope")
	}
	invalidateResetQuotaObservation(&merged, now.Add(2*time.Minute))
	merged = mergeQuotaObservation(merged, q)
	if len(merged.routingScopes) != 0 || merged.retainRoutingScope("claude", headers, now, "sonnet", "public(low)") {
		t.Fatal("pre-reset scope resurrected")
	}
	for i := 0; i < 70; i++ {
		merged.retainRoutingScope("claude", headers, now.Add(3*time.Minute+time.Duration(i)*time.Second), fmt.Sprintf("scope-%d", i), "public")
	}
	if len(merged.routingScopes) != 64 {
		t.Fatalf("scope count=%d want bounded cache of 64", len(merged.routingScopes))
	}
}

package auth

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func secondaryTestHeaders(prefix string, used int, reset time.Time) http.Header {
	out := make(http.Header)
	for key, vals := range poolTestHeaders(prefix, used, reset) {
		out[strings.Replace(key, "Primary-", "Secondary-", 1)] = vals
	}
	out.Set(prefix+"Secondary-Window-Minutes", "10080")
	return out
}

func TestRoutingQuotaPartialWindowCannotReviveOldSibling(t *testing.T) {
	for _, tc := range []struct{ prefix, probePrefix string }{{"X-Codex-", "X-Codex-"}, {"X-Codex-Bengalfox-", "X-Codex-Bengalfox-"}, {"X-Codex-Additional-Gpt-5.3-Codex-Spark-", "X-Codex-Bengalfox-"}} {
		prefix, probePrefix := tc.prefix, tc.probePrefix
		t.Run(prefix, func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			model := "gpt-5.3-codex"
			if prefix != "X-Codex-" {
				model += "-spark"
			}
			now := time.Now()
			initial := poolTestHeaders(prefix, 20, now.Add(time.Hour))
			if strings.Contains(prefix, "Additional-") {
				initial.Set(prefix+"Limit-Name", model)
			}
			for key, vals := range secondaryTestHeaders(prefix, 20, now.Add(2*time.Hour)) {
				initial[key] = vals
			}
			turn := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeadersAt(turn, initial, now.Add(-3*time.Minute))
			result := Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true}
			m.MarkResult(turn, result)
			probe := poolTestHeaders(probePrefix, 20, now.Add(time.Hour))
			for key, vals := range secondaryTestHeaders(probePrefix, 100, now.Add(8*time.Hour)) {
				probe[key] = vals
			}
			m.applyRoutingQuota(a, probe, now.Add(-2*time.Minute))
			internallogging.MergeResponseHeaders(turn, poolTestHeaders(prefix, 20, now.Add(time.Hour)))
			m.MarkResult(turn, result)
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, time.Now(), model) {
				t.Fatal("primary-only event revived stale secondary quota")
			}
			if got := routingResetForAuth(current, time.Now(), model).at; got.Unix() != now.Add(8*time.Hour).Unix() {
				t.Fatalf("weekly reset=%v want probe's weekly reset", got)
			}
			internallogging.MergeResponseHeaders(turn, secondaryTestHeaders(prefix, 20, now.Add(8*time.Hour)))
			m.MarkResult(turn, result)
			current, _ = m.GetByID(a.ID)
			if routingQuotaExhausted(current, time.Now(), model) {
				t.Fatal("fresh weekly recovery was ignored")
			}
		})
	}
}

func TestRoutingQuotaRetryHonorsUnknownWindowsAndExpiry(t *testing.T) {
	now := time.Now()
	zero := 0.0
	for _, tc := range []struct {
		name    string
		age     time.Duration
		windows []RoutingQuotaWindow
		want    time.Duration
	}{
		{"unknown sibling", 0, []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero}, {PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(5 * time.Second)}}, routingQuotaMaxAge},
		{"nearly expired", routingQuotaMaxAge - time.Second, []RoutingQuotaWindow{{PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(24 * time.Hour)}}, time.Second},
		{"blanket denial", routingQuotaMaxAge - time.Second, nil, time.Second},
		{"independent expiry", 0, []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero, observedAt: now.Add(-routingQuotaMaxAge + time.Second)}, {PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(5 * time.Second), observedAt: now}}, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{Provider: "plugin", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now.Add(-tc.age), Denied: tc.name == "blanket denial", Windows: tc.windows}}}
			got := routingQuotaRetryAt(context.Background(), a, now, "model")
			if !got.Equal(now.Add(tc.want)) {
				t.Fatalf("retry=%v want %v", got, now.Add(tc.want))
			}
			if routingQuotaExhausted(a, got, "model") {
				t.Fatal("credential still snapshot-blocked at advertised deadline")
			}
		})
	}
}

func TestRoutingQuotaExpiryAllowsBoundedRequestRetry(t *testing.T) {
	now := time.Now()
	zero := 0.0
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	m.SetRetryConfig(2, 10*time.Second, 0)
	m.RegisterExecutor(schedulerTestExecutor{provider: "zcode"})
	a := &Auth{ID: t.Name(), Provider: "zcode", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now.Add(-routingQuotaMaxAge + 5*time.Second), Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(24 * time.Hour)}}}}}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "zcode", []*registry.ModelInfo{{ID: "model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	_, _, err := m.pickNext(context.Background(), "zcode", "model", cliproxyexecutor.Options{}, nil)
	if err == nil {
		t.Fatal("exhausted credential selected before observation expiry")
	}
	if wait, ok := m.shouldRetryAfterError(err, 0, []string{"zcode"}, "model", 10*time.Second); !ok || wait <= 0 || wait > 5*time.Second {
		t.Fatalf("expiry retry wait=%v allowed=%v", wait, ok)
	}
}

func TestRoutingQuotaPartialWindowDoesNotRefreshExpiredSibling(t *testing.T) {
	now := time.Now()
	old := now.Add(-routingQuotaMaxAge - time.Minute)
	headers := poolTestHeaders("X-Codex-", 20, now.Add(time.Hour))
	receipts := make(map[string]time.Time)
	for key := range headers {
		receipts[key] = now
	}
	for key, vals := range secondaryTestHeaders("X-Codex-", 100, now.Add(24*time.Hour)) {
		headers[key] = vals
		receipts[key] = old
	}
	headers.Set("X-Codex-Allowed", "false")
	receipts["X-Codex-Allowed"] = old
	q := QuotaState{}
	q.ObserveResponseHeadersForProvider("codex", headers, now)
	q.recordCodexPoolReceipts(receipts)
	a := &Auth{Provider: "codex", Quota: q}
	if routingQuotaExhausted(a, now, "gpt-5.3-codex") {
		t.Fatal("fresh primary kept expired secondary/status exhaustion alive")
	}
	if got := routingResetForAuth(a, now, "gpt-5.3-codex").at; !got.Equal(now.Add(time.Hour).Truncate(time.Second)) {
		t.Fatalf("expired weekly reset remained ranked: %v", got)
	}
}

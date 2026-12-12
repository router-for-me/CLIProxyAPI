package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestRoutingQuotaSeparateRejectionPreservesReset(t *testing.T) {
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
				full := poolTestHeaders("X-Codex-", 100, reset)
				partial := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
				if provider == "claude" {
					full = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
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
			})
		}
	}
}
func TestRoutingQuotaDevinVerifySupersedesNativeObservation(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	m.RegisterExecutor(&issue7737VerifyExecutor{id: "devin"})
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "devin", []*registry.ModelInfo{{ID: "model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	old := time.Now().Add(-time.Minute)
	m.mu.Lock()
	m.auths[a.ID].Quota.ObservedAt = old
	m.auths[a.ID].Quota.Signals = map[string]string{"daily_quota_remaining_percent": "0", "daily_quota_reset_at": time.Now().Add(time.Hour).Format(time.RFC3339)}
	m.mu.Unlock()
	updated, err := m.VerifyInference(context.Background(), a.ID, "model")
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsAuthAvailableForModel(updated, "model", time.Now()) {
		t.Fatal("successful Devin verification left old native exhaustion active")
	}
	if !routingQuotaExhausted(updated, time.Now(), "unverified-model") {
		t.Fatal("Devin verification released an unverified model")
	}
	if updated.Quota.ObservedAt != old || updated.Quota.Signals["daily_quota_remaining_percent"] != "0" {
		t.Fatal("verification fabricated a vendor observation")
	}
	m.mu.Lock()
	m.auths[a.ID].Quota.ObservedAt = time.Now()
	m.mu.Unlock()
	current, _ := m.GetByID(a.ID)
	if m.IsAuthAvailableForModel(current, "model", time.Now()) {
		t.Fatal("verification suppressed new native exhaustion")
	}
}

func TestRoutingQuotaDevinHeaderlessVerifyMasksLateOldObservation(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	m.RegisterExecutor(&issue7737VerifyExecutor{id: "devin"})
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "devin", []*registry.ModelInfo{{ID: "model"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	old := time.Now().Add(-time.Minute)
	if _, err = m.VerifyInference(context.Background(), a.ID, "model"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.auths[a.ID].Quota.ObservedAt = old
	m.auths[a.ID].Quota.Signals = map[string]string{"weekly_quota_remaining_percent": "0", "weekly_quota_reset_at": time.Now().Add(time.Hour).Format(time.RFC3339)}
	m.mu.Unlock()
	current, _ := m.GetByID(a.ID)
	if !m.IsAuthAvailableForModel(current, "model", time.Now()) {
		t.Fatal("late pre-verification Devin observation resurrected exhaustion")
	}
	if !routingQuotaExhausted(current, time.Now(), "unverified-model") {
		t.Fatal("late native snapshot erased an unverified model's exhaustion")
	}
}

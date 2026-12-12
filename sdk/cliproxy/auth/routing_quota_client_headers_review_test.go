package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaSDKNativeHeadersCannotBypassExhaustion(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		for _, healthySibling := range []bool{false, true} {
			t.Run(fmt.Sprintf("affinity=%v/sibling=%v", affinity, healthySibling), func(t *testing.T) {
				var selector Selector = &EarliestResetSelector{}
				if affinity {
					wrapped := NewSessionAffinitySelector(selector)
					defer wrapped.Stop()
					selector = wrapped
				}
				m := NewManager(nil, selector, nil)
				m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
				now := time.Now()
				zero := 0.0
				a := &Auth{ID: "bad/" + t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"use_siwc": true, "access_token": "outer-valid", "expired": now.Add(time.Hour).Format(time.RFC3339), "siwc": map[string]any{"access_token": "siwc-expired", "expires_at": now.Add(-time.Hour).Format(time.RFC3339)}}, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero, ResetAt: now.Add(30 * time.Second)}}}}}
				if _, err := m.Register(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "model"}})
				defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
				healthyID := "healthy/" + t.Name()
				if healthySibling {
					b := a.Clone()
					b.ID = healthyID
					b.Quota = QuotaState{}
					if _, err := m.Register(context.Background(), b); err != nil {
						t.Fatal(err)
					}
					registry.GetGlobalRegistry().RegisterClient(b.ID, "codex", []*registry.ModelInfo{{ID: "model"}})
					defer registry.GetGlobalRegistry().UnregisterClient(b.ID)
				}
				opts := cliproxyexecutor.Options{Headers: http.Header{"User-Agent": {"codex_cli_rs/1.0.0"}}}
				availability := m.inspectPoolAvailabilityForModelAt(context.Background(), []string{"codex"}, "model", opts, now, nil, false)
				if availability.hasUnblocked != healthySibling || !healthySibling && !availability.earliest.Equal(now.Add(30*time.Second)) {
					t.Fatalf("pool availability disagrees with quota: %+v", availability)
				}
				if !healthySibling {
					wait, found := m.closestCooldownWaitWithAttemptedForRequest(context.Background(), []string{"codex"}, "model", 0, authSelectionEligibility{}, "", 3, http.StatusTooManyRequests, nil, opts.Headers)
					if !found || wait <= 0 || wait > 31*time.Second {
						t.Fatalf("quota retry wait=%v found=%v", wait, found)
					}
				}
				got, err := m.SelectAuth(context.Background(), "codex", "model", opts)
				if healthySibling {
					if err != nil || got == nil || got.ID != healthyID {
						t.Fatalf("selection=%v %v want healthy", got, err)
					}
				} else {
					var cooldown *modelCooldownError
					if !errors.As(err, &cooldown) || cooldown.resetIn <= 0 || cooldown.resetIn > 31*time.Second {
						t.Fatalf("selection=%v %v want quota cooldown", got, err)
					}
				}
				got, err = m.SelectAuth(context.Background(), "codex", "model", cliproxyexecutor.Options{})
				if got != nil || err == nil {
					t.Fatalf("expired SIWC partition admitted: %v %v", got, err)
				}
			})
		}
	}
}

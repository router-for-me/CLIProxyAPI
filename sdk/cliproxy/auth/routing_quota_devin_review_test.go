package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaDevinVerificationUsesRequestCoolingPolicy(t *testing.T) {
	for _, cooling := range []bool{false, true} {
		for _, source := range []string{"native", "normalized-model", "normalized-sibling", "normalized-shared"} {
			t.Run(fmt.Sprintf("cooling=%v/%s", cooling, source), func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				cfg := &internalconfig.Config{}
				cfg.Devin.ModelLevelCooling = cooling
				m.SetConfig(cfg)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "devin", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(a.ID, "devin", []*registry.ModelInfo{{ID: "unmetered"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
				e := &issue7737VerifyExecutor{id: "devin"}
				e.onStream = func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					now := time.Now()
					m.mu.Lock()
					q := &m.auths[a.ID].Quota
					if source == "native" {
						q.ObservedAt = now
						q.Signals = map[string]string{"daily_quota_remaining_percent": "0%", "daily_quota_reset_at": now.Add(time.Hour).Format(time.RFC3339)}
					} else {
						model := "unmetered"
						if source == "normalized-sibling" {
							model = "metered"
						}
						zero := 0.0
						models := []string{model}
						if source == "normalized-shared" {
							models = nil
						}
						q.Routing = &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 86400, RemainingFraction: &zero, ResetAt: now.Add(time.Hour), Models: models}}}
					}
					m.mu.Unlock()
					return &cliproxyexecutor.StreamResult{Chunks: issue7737CompletedStream()}, nil
				}
				m.RegisterExecutor(e)
				updated, err := m.VerifyInference(context.Background(), a.ID, "unmetered")
				blocked := source == "normalized-model" || source == "normalized-shared" || source == "native" && !cooling
				if blocked {
					var authErr *Error
					if !errors.As(err, &authErr) || authErr.Code != "verification_not_applied" {
						t.Fatalf("verification=%v, want newer-evidence conflict", err)
					}
					if updated == nil || updated.InferenceVerified || m.IsAuthAvailableForModel(updated, "unmetered", time.Now()) {
						t.Fatal("new applicable exhaustion lost after verification")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !updated.InferenceVerified || !m.IsAuthAvailableForModel(updated, "unmetered", time.Now()) {
					t.Fatal("unrelated quota prevented verification or selection")
				}
			})
		}
	}
}

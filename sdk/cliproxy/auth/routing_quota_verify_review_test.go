package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func quotaVerifyFixture(t *testing.T, scoped, cooldown bool) (*Manager, *Auth, *issue7737VerifyExecutor, time.Time) {
	t.Helper()
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	executor := &issue7737VerifyExecutor{id: "zcode"}
	m.RegisterExecutor(executor)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "zcode", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, "zcode", []*registry.ModelInfo{{ID: "glm-a"}, {ID: "glm-b"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	zero := 0.0
	observed := time.Now().Add(-time.Minute)
	windows := []RoutingQuotaWindow{{Name: "5h", PeriodSeconds: 18000, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero}, {Name: "weekly", PeriodSeconds: 604800, ResetAt: time.Now().Add(24 * time.Hour), RemainingFraction: &zero}}
	if scoped {
		windows[0].Models = []string{"glm-a"}
		windows[1].Models = []string{"glm-b"}
	}
	m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: windows}, observed)
	if cooldown {
		retry := time.Hour
		m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "zcode", Model: "glm-a", Error: &Error{HTTPStatus: 429, Message: "limited"}, RetryAfter: &retry, CredentialScope: true, ExecutionSeq: m.nextExecutionSeq()})
	}
	return m, a, executor, observed
}

func TestVerifyInferenceSupersedesExhaustedPluginSnapshot(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		for _, cooldown := range []bool{false, true} {
			name := "shared"
			if scoped {
				name = "scoped"
			}
			if cooldown {
				name += "/cooldown"
			}
			t.Run(name, func(t *testing.T) {
				m, a, _, observed := quotaVerifyFixture(t, scoped, cooldown)
				updated, err := m.VerifyInference(context.Background(), a.ID, "glm-a")
				if err != nil || updated == nil || !updated.InferenceVerified {
					t.Fatalf("verify failed: %v", err)
				}
				if !m.IsAuthAvailableForModel(updated, "glm-a", time.Now()) {
					t.Fatal("verified pool remains snapshot-blocked")
				}
				if _, err := m.SelectAuth(context.Background(), "zcode", "glm-a", cliproxyexecutor.Options{}); err != nil {
					t.Fatalf("verified route not selectable: %v", err)
				}
				if scoped {
					if m.IsAuthAvailableForModel(updated, "glm-b", time.Now()) {
						t.Fatal("verify released independent sibling pool")
					}
					if routingQuotaExhausted(updated, observed.Add(routingQuotaMaxAge), "glm-b") {
						t.Fatal("verify refreshed sibling observation age")
					}
				} else if !m.IsAuthAvailableForModel(updated, "glm-b", time.Now()) {
					t.Fatal("shared verified pool still blocks sibling")
				}
				// An in-flight pre-verify probe cannot restore the old exhausted frame.
				zero := 0.0
				m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero}}}, observed)
				current, _ := m.GetByID(a.ID)
				if !m.IsAuthAvailableForModel(current, "glm-a", time.Now()) {
					t.Fatal("old probe restored verified exhaustion")
				}
				// Fresh vendor observations are still authoritative.
				m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero}}}, time.Now())
				current, _ = m.GetByID(a.ID)
				if m.IsAuthAvailableForModel(current, "glm-a", time.Now()) {
					t.Fatal("fresh exhaustion ignored after verify")
				}
			})
		}
	}
}

func TestVerifyInferencePreservesNewerPluginExhaustion(t *testing.T) {
	m, a, executor, _ := quotaVerifyFixture(t, false, true)
	executor.onStream = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		zero := 0.0
		m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero, ResetAt: time.Now().Add(time.Hour)}}}, time.Now())
		return &cliproxyexecutor.StreamResult{Chunks: issue7737CompletedStream()}, nil
	}
	updated, err := m.VerifyInference(context.Background(), a.ID, "glm-a")
	var authErr *Error
	if !errors.As(err, &authErr) || authErr.Code != "verification_not_applied" {
		t.Fatalf("verify=%v want newer-evidence conflict", err)
	}
	if updated == nil || !routingQuotaExhausted(updated, time.Now(), "glm-a") {
		t.Fatal("newer quota evidence was discarded")
	}
}

func TestOrdinarySuccessDoesNotSupersedePluginExhaustion(t *testing.T) {
	m, a, _, _ := quotaVerifyFixture(t, false, false)
	m.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "zcode", Model: "glm-a", Success: true, CompletedResponse: true})
	current, _ := m.GetByID(a.ID)
	if !routingQuotaExhausted(current, time.Now(), "glm-a") {
		t.Fatal("ordinary traffic bypassed plugin quota snapshot")
	}
}

func TestVerifyInferenceSupersedesBlanketPluginDenialWithFallback(t *testing.T) {
	m, a, executor, _ := quotaVerifyFixture(t, false, false)
	m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Denied: true}, time.Now())
	executor.onStream = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		return nil, &Error{Code: "not_implemented", HTTPStatus: 501}
	}
	executor.onExecute = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed"}`)}, nil
	}
	updated, err := m.VerifyInference(context.Background(), a.ID, "glm-a")
	if err != nil || updated == nil || !updated.InferenceVerified {
		t.Fatalf("fallback verify failed: %v", err)
	}
	if !m.IsAuthAvailableForModel(updated, "glm-a", time.Now()) {
		t.Fatal("fallback verify left blanket denial active")
	}
}

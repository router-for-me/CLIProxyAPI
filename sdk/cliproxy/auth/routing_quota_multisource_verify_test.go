package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaSourcesPreserveIndependentWindows(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprint(denied), func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			zero := 0.0
			m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Denied: denied, Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(24 * time.Hour)}}}, now.Add(-time.Minute))
			record := func(headers http.Header) {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeaders(ctx, headers)
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5.3-codex", Success: true})
			}
			record(poolTestHeaders("X-Codex-", 20, now.Add(time.Hour)))
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, time.Now(), "gpt-5.3-codex") {
				t.Fatal("healthy native primary erased plugin weekly exhaustion")
			}
			record(secondaryTestHeaders("X-Codex-", 20, now.Add(24*time.Hour)))
			current, _ = m.GetByID(a.ID)
			if routingQuotaExhausted(current, time.Now(), "gpt-5.3-codex") {
				t.Fatal("newer matching weekly recovery ignored")
			}
		})
	}
}

func TestRoutingQuotaFirstCompleteFrameSurvivesPartialError(t *testing.T) {
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-", "X-Codex-Additional-Gpt-5.3-Codex-Spark-"} {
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
			old := now.Add(-time.Minute)
			h := poolTestHeaders(prefix, 100, now.Add(time.Hour))
			h.Set(prefix+"Limit-Name", model)
			ctx := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeadersAt(ctx, h, old)
			partial := http.Header{}
			partial.Set(prefix+"Primary-Reset-At", fmt.Sprint(now.Add(2*time.Hour).Unix()))
			internallogging.MergeResponseHeaders(ctx, partial)
			m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: model, Error: &Error{HTTPStatus: 500, Message: "partial error"}})
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, now.Add(time.Minute), model) {
				t.Fatal("first complete observation lost before publication")
			}
			q := routingQuotaAuthForModel(current, model)
			if q == nil || !routingQuotaComponentAt(q.Quota, codexRoutingQuotaPrefix(q, model)+"Primary-").Equal(old) {
				t.Fatal("partial frame refreshed complete usage")
			}
		})
	}
}

func nativeVerifyFixture(t *testing.T, provider string, scoped bool) (*Manager, *Auth, *issue7737VerifyExecutor, string, string, func(string, time.Time)) {
	t.Helper()
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	cfg := &internalconfig.Config{}
	cfg.Codex.ModelLevelCooling = scoped
	cfg.Claude.ModelLevelCooling = scoped
	m.SetConfig(cfg)
	executor := &issue7737VerifyExecutor{id: provider}
	m.RegisterExecutor(executor)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	model, sibling := "gpt-5.3-codex", "gpt-5.3-codex-spark"
	if provider == "claude" {
		model, sibling = "claude-sonnet-4-6", "claude-opus-4-6"
	}
	registry.GetGlobalRegistry().RegisterClient(a.ID, provider, []*registry.ModelInfo{{ID: model}, {ID: sibling}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	record := func(requested string, at time.Time) {
		h := poolTestHeaders("X-Codex-", 100, time.Now().Add(time.Hour))
		if provider == "claude" {
			h = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(time.Now().Add(time.Hour).Unix())}}
		} else if requested == sibling {
			h = poolTestHeaders("X-Codex-Bengalfox-", 100, time.Now().Add(time.Hour))
		}
		ctx := internallogging.WithResponseHeadersHolder(context.Background())
		internallogging.SetResponseHeadersAt(ctx, h, at)
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: requested, Success: true})
	}
	return m, a, executor, model, sibling, record
}

func TestVerifyInferenceSupersedesNativeQuota(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, scoped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/scoped=%v", provider, scoped), func(t *testing.T) {
				m, a, _, model, sibling, record := nativeVerifyFixture(t, provider, scoped)
				old := time.Now().Add(-time.Minute)
				record(model, old)
				record(sibling, old)
				updated, err := m.VerifyInference(context.Background(), a.ID, model)
				if err != nil || updated == nil || !updated.InferenceVerified {
					t.Fatalf("verify failed: %v", err)
				}
				if !m.IsAuthAvailableForModel(updated, model, time.Now()) {
					t.Fatal("successful verify left native quota blocked")
				}
				siblingBlocked := provider == "codex" || scoped
				if got := m.IsAuthAvailableForModel(updated, sibling, time.Now()); got == siblingBlocked {
					t.Fatal("independent pool retirement changed")
				}
				record(model, old)
				zero := 0.0
				m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, RemainingFraction: &zero, Models: []string{model}, ResetAt: time.Now().Add(time.Hour)}}}, old)
				current, _ := m.GetByID(a.ID)
				if !m.IsAuthAvailableForModel(current, model, time.Now()) {
					t.Fatal("late pre-verify observation resurrected native exhaustion")
				}
				current, err = m.Update(context.Background(), &Auth{ID: a.ID, Provider: provider, Status: StatusActive, Attributes: map[string]string{"priority": "5"}})
				if err != nil || !m.IsAuthAvailableForModel(current, model, time.Now()) {
					t.Fatal("metadata update discarded native verification watermark")
				}
				record(model, time.Now())
				current, _ = m.GetByID(a.ID)
				if m.IsAuthAvailableForModel(current, model, time.Now()) {
					t.Fatal("fresh native exhaustion ignored after verify")
				}
			})
		}
	}
}

func TestVerifyInferencePreservesNewerNativeQuota(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			m, a, executor, model, _, record := nativeVerifyFixture(t, provider, true)
			record(model, time.Now().Add(-time.Minute))
			executor.onStream = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				record(model, time.Now())
				return &cliproxyexecutor.StreamResult{Chunks: issue7737CompletedStream()}, nil
			}
			_, err := m.VerifyInference(context.Background(), a.ID, model)
			var authErr *Error
			if !errors.As(err, &authErr) || authErr.Code != "verification_not_applied" {
				t.Fatalf("newer native quota verify=%v", err)
			}
		})
	}
}

func TestRoutingQuotaSourcesKeepIndependentBlanketDenial(t *testing.T) {
	now := time.Now()
	zero := 0.0
	weekly := &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, ResetAt: now.Add(5 * time.Second), RemainingFraction: &zero}}}
	denial := &RoutingQuotaSnapshot{ObservedAt: now, Denied: true}
	a := &Auth{Provider: "plugin", Status: StatusActive, Quota: QuotaState{Routing: reconcileRoutingSources(weekly, denial, "model")}}
	if !routingQuotaExhausted(a, now.Add(10*time.Second), "model") {
		t.Fatal("weekly reset cleared independent blanket denial")
	}
	if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(now.Add(routingQuotaMaxAge)) {
		t.Fatalf("retry=%v want independent denial expiry", got)
	}
	if routingQuotaExhausted(a, now.Add(routingQuotaMaxAge), "model") {
		t.Fatal("independent denial never expired")
	}
}

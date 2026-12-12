package openai

import (
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestResponsesWebsocketPinAvailabilityUsesRoutingQuota(t *testing.T) {
	now := time.Now()
	zero := 0.0
	for _, earliest := range []bool{false, true} {
		var selector coreauth.Selector = &coreauth.RoundRobinSelector{}
		if earliest {
			selector = &coreauth.EarliestResetSelector{}
		}
		manager := coreauth.NewManager(nil, selector, nil)
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(nil, manager))
		a := &coreauth.Auth{ID: "quota-pin", Provider: "codex", Status: coreauth.StatusActive, Quota: coreauth.QuotaState{Routing: &coreauth.RoutingQuotaSnapshot{ObservedAt: now, Windows: []coreauth.RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: now.Add(time.Hour), RemainingFraction: &zero}}}}}
		if got := h.responsesWebsocketAuthAvailableForModel(a, "gpt-6.1-sol", now); got == earliest {
			t.Fatalf("earliest=%v available=%v", earliest, got)
		}
		a.Quota.Routing.ObservedAt = now.Add(-time.Hour)
		if !h.responsesWebsocketAuthAvailableForModel(a, "gpt-6.1-sol", now) {
			t.Fatal("stale quota blocked pin")
		}
	}
}

func TestResponsesWebsocketPublishedAliasPinHonorsSourceCooldown(t *testing.T) {
	for _, provider := range []string{"copilot", "devin"} {
		for _, earliest := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/earliest=%v", provider, earliest), func(t *testing.T) {
				var selector coreauth.Selector = &coreauth.RoundRobinSelector{}
				if earliest {
					selector = &coreauth.EarliestResetSelector{}
				}
				m := coreauth.NewManager(nil, selector, nil)
				h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(nil, m))
				const alias = "public-ws-alias"
				source := provider + "/upstream-ws-source"
				a := &coreauth.Auth{ID: "ws-alias-" + t.Name(), Provider: provider, Status: coreauth.StatusActive, ModelStates: map[string]*coreauth.ModelState{source: {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour)}}}
				registry.GetGlobalRegistry().RegisterClient(a.ID, provider, []*registry.ModelInfo{{ID: alias, SourceModelID: source}, {ID: "healthy-ws-alias", SourceModelID: provider + "/healthy-source"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
				if got := m.ResolveExecutionModel(a, alias); got != source {
					t.Fatalf("execution source=%q want %q", got, source)
				}
				if h.responsesWebsocketAuthMatchesModel(a, map[string]struct{}{provider: {}}, alias, alias, time.Now()) {
					t.Fatal("kept alias-only pin despite source cooldown")
				}
				if !h.responsesWebsocketAuthMatchesModel(a, map[string]struct{}{provider: {}}, "healthy-ws-alias", "healthy-ws-alias", time.Now()) {
					t.Fatal("source cooldown blocked healthy sibling")
				}
				a.ModelStates[source].NextRetryAfter = time.Now().Add(-time.Minute)
				if !h.responsesWebsocketAuthMatchesModel(a, map[string]struct{}{provider: {}}, alias, alias, time.Now()) {
					t.Fatal("expired source cooldown blocked pin")
				}
			})
		}
	}
}

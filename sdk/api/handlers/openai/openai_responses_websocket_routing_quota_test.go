package openai

import (
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"testing"
	"time"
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

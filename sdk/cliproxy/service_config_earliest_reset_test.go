package cliproxy

import (
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestEarliestResetRoutingSelector(t *testing.T) {
	state := normalizedRoutingRuntimeState(&internalconfig.Config{Routing: internalconfig.RoutingConfig{Strategy: " earliest-reset "}})
	if state.strategy != "earliest-reset" {
		t.Fatalf("strategy = %s", state.strategy)
	}
	if _, ok := newRoutingSelector(state).(*coreauth.EarliestResetSelector); !ok {
		t.Fatalf("selector = %T", newRoutingSelector(state))
	}
	state.sessionAffinity = true
	selector := newRoutingSelector(state)
	if _, ok := selector.(*coreauth.SessionAffinitySelector); !ok {
		t.Fatalf("affinity selector = %T", selector)
	}
	selector.(coreauth.StoppableSelector).Stop()
}

package cliproxy

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestResetHotReload(t *testing.T) {
	s := &Service{coreManager: auth.NewManager(nil, nil, nil)}
	for _, strategy := range []string{"round-robin", "earliest-reset", "fill-first"} {
		cfg := &config.Config{}
		cfg.Routing.Strategy = strategy
		if !s.applyManagerConfig(t.Context(), configCommit{cfg: cfg}) {
			t.Fatal("reload rejected")
		}
		_, ok := s.coreManager.Selector().(*auth.EarliestResetSelector)
		if ok != (strategy == "earliest-reset") {
			t.Fatalf("strategy %q produced %T", strategy, s.coreManager.Selector())
		}
	}
}

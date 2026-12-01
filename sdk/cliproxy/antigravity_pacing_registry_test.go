package cliproxy

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestServiceAntigravityPacerRegistryIsServiceOwned(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.RateLimit.RPM = 30
	a := &Service{}
	first := a.antigravityPacerRegistry(cfg)
	if first == nil {
		t.Fatal("expected a registry")
	}
	reloaded := &config.Config{}
	if again := a.antigravityPacerRegistry(reloaded); again != first {
		t.Fatal("a reload must reuse the service's registry so per-credential buckets survive")
	}
	if b := (&Service{}).antigravityPacerRegistry(cfg); b == first {
		t.Fatal("two services must not share a pacing registry")
	}
}

func TestRegisterAntigravityExecutorWiresServicePacer(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.RateLimit.RPM = 1
	service := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
	service.registerExecutorForAuth(&coreauth.Auth{ID: "pacing-wired", Provider: "antigravity"}, true)
	owned, ok := service.ownedExecutor("antigravity")
	if !ok {
		t.Fatal("antigravity executor was not registered")
	}
	exec, ok := owned.(*executor.AntigravityExecutor)
	if !ok {
		t.Fatalf("registered executor has type %T", owned)
	}
	if exec.PacingRegistry() == nil || exec.PacingRegistry() != service.antigravityPacing {
		t.Fatal("the registered executor must use the service's pacing registry")
	}

	// A reload with pacing off disables it: acquisitions return immediately.
	service.cfg = &config.Config{}
	service.registerExecutorForAuth(&coreauth.Auth{ID: "pacing-wired", Provider: "antigravity"}, true)
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		errAcquire := service.antigravityPacing.Acquire(ctx, "pacing-wired")
		cancel()
		if errAcquire != nil {
			t.Fatalf("acquire %d after disabling pacing: %v", i, errAcquire)
		}
	}
}

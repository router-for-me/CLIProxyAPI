package cliproxy

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestBuilderPayloadProviderSurvivesConfigUpdates(t *testing.T) {
	dir := t.TempDir()
	manager := auth.NewManager(nil, nil, nil)
	var current atomic.Pointer[config.PayloadConfig]
	override := &config.PayloadConfig{}
	current.Store(override)
	service, err := NewBuilder().
		WithConfig(&config.Config{AuthDir: dir}).
		WithConfigPath(filepath.Join(dir, "config.yaml")).
		WithCoreAuthManager(manager).
		WithPayloadProvider(current.Load).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if errShutdown := service.Shutdown(context.Background()); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	snapshot := func() *config.PayloadConfig {
		var opts executor.Options
		manager.PinPayloadSnapshot(t.Context(), &opts)
		return opts.PayloadSnapshot
	}
	if snapshot() != override {
		t.Fatal("builder did not install the provider")
	}
	for _, source := range []string{"watcher", "home"} {
		cfg, errParse := config.ParseConfigBytes([]byte(`
requests:
  payload:
    override:
      - models: [{name: '*'}]
        params: {source: ` + source + `}
`))
		if errParse != nil {
			t.Fatal(errParse)
		}
		cfg.AuthDir = dir
		current.Store(override)
		if source == "watcher" {
			service.applyWatcherConfigUpdate(cfg)
		} else if errApply := service.applyHomeOverlayContext(t.Context(), cfg); errApply != nil {
			t.Fatal(errApply)
		}
		if snapshot() != override {
			t.Fatalf("%s update replaced the provider", source)
		}
		current.Store(nil)
		if got := snapshot(); got == nil || len(got.Override) != 1 || got.Override[0].Params["source"] != source {
			t.Fatalf("%s fallback = %+v", source, got)
		}
	}
}

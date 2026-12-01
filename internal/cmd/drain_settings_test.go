package cmd

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestDrainSettings(t *testing.T) {
	cfg := &config.Config{}
	cfg.ShutdownTimeoutSeconds = 30
	for _, tc := range []struct {
		name           string
		cfg            *config.Config
		delay, timeout string
		wantD, wantT   time.Duration
	}{
		{name: "defaults keep immediate stop", cfg: &config.Config{}},
		{name: "config timeout", cfg: cfg, wantT: 30 * time.Second},
		{name: "env overrides", cfg: cfg, delay: "5s", timeout: "10m", wantD: 5 * time.Second, wantT: 10 * time.Minute},
		{name: "invalid env ignored", cfg: cfg, delay: "soon", timeout: "-1s", wantT: 30 * time.Second},
		{name: "nil config", delay: "2s", timeout: "1m", wantD: 2 * time.Second, wantT: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLIPROXY_DRAIN_DELAY", tc.delay)
			t.Setenv("CLIPROXY_DRAIN_TIMEOUT", tc.timeout)
			delay, timeout := drainSettings(tc.cfg)
			if delay != tc.wantD || timeout != tc.wantT {
				t.Fatalf("drainSettings() = (%s, %s), want (%s, %s)", delay, timeout, tc.wantD, tc.wantT)
			}
		})
	}
}

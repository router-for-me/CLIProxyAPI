package config_test

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

func TestAntigravityOptInSettingsSurviveLoading(t *testing.T) {
	const input = `oauth:
  providers:
    antigravity:
      refresh-mode: lazy
      refresh-lead: 250s
      gzip-request-min-bytes: 0
      preserve-stream-usage-metadata: true
      user-agent-platform: linux/amd64
      client-profile: cli
      strict-hub-envelope: true
      connection-pool:
        share-with-probes: true
`
	cfg, err := config.ParseConfigBytes([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(cfg.CloneForRuntime().Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"refresh-mode: lazy", "refresh-lead: 250s", "gzip-request-min-bytes: 0", "preserve-stream-usage-metadata: true", "user-agent-platform: linux/amd64", "client-profile: cli", "strict-hub-envelope: true", "share-with-probes: true"} {
		if !strings.Contains(string(raw), setting) {
			t.Errorf("runtime configuration dropped %q", setting)
		}
	}
}

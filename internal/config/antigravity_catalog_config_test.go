package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAntigravityCatalogDurationConfiguration(t *testing.T) {
	prefix := "config-version: 8\noauth:\n  providers:\n    antigravity:\n"
	for _, values := range []struct{ key, block string }{
		{"tos-pause-window", "      tos-pause-window: 6hours\n"},
		{"tos-pause-window", "      tos-pause-window: -1h\n"},
		{"idle-conn-timeout", "      connection-pool:\n        idle-conn-timeout: typo\n"},
	} {
		t.Run(values.block, func(t *testing.T) {
			raw := []byte(prefix + values.block)
			if _, err := ParseConfigBytes(raw); err == nil || !strings.Contains(err.Error(), values.key) {
				t.Fatalf("invalid duration not rejected: %v", err)
			}
			f := filepath.Join(t.TempDir(), "config.yaml")
			if errWrite := os.WriteFile(f, raw, 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			if _, err := LoadConfigOptional(f, true); err == nil || !strings.Contains(err.Error(), values.key) {
				t.Fatalf("optional load swallowed invalid duration: %v", err)
			}
		})
	}
	raw := []byte(prefix + "      tos-pause-window: ' 6h '\n      connection-pool:\n        idle-conn-timeout: ' 30s '\n")
	got, err := ParseConfigBytes(raw)
	if err != nil || got.Antigravity.TOSPauseWindow != "6h" || got.Antigravity.ConnectionPool.IdleConnTimeout != "30s" {
		t.Fatalf("valid durations not normalized: %v", err)
	}
}

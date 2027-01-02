package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseConfigBytesRoutingCooldownBoundsAndFallback(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string
		wantMax      int
		wantFallback bool
	}{
		{
			name:         "absent defaults to 0 and false",
			yaml:         "routing:\n  cooldown:\n    disable-cooling: false\n",
			wantMax:      0,
			wantFallback: false,
		},
		{
			name:         "v8 nested fields",
			yaml:         "routing:\n  cooldown:\n    max-seconds: 45\n    fallback-earliest-recovery: true\n",
			wantMax:      45,
			wantFallback: true,
		},
		{
			name:         "legacy flat aliases",
			yaml:         "cooldown-max-seconds: 30\ncooldown-fallback-earliest-recovery: true\n",
			wantMax:      30,
			wantFallback: true,
		},
		{
			name:         "v8 canonical wins over legacy flat",
			yaml:         "cooldown-max-seconds: 30\ncooldown-fallback-earliest-recovery: true\nrouting:\n  cooldown:\n    max-seconds: 0\n    fallback-earliest-recovery: false\n",
			wantMax:      0,
			wantFallback: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errParse := ParseConfigBytes([]byte(tt.yaml))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			if cfg.CooldownMaxSeconds != tt.wantMax {
				t.Fatalf("CooldownMaxSeconds = %d, want %d", cfg.CooldownMaxSeconds, tt.wantMax)
			}
			if cfg.CooldownFallbackEarliestRecovery != tt.wantFallback {
				t.Fatalf("CooldownFallbackEarliestRecovery = %v, want %v", cfg.CooldownFallbackEarliestRecovery, tt.wantFallback)
			}
		})
	}
}

func TestRoutingCooldownBoundsAndFallbackRoundTrips(t *testing.T) {
	raw := []byte("routing:\n  cooldown:\n    max-seconds: 45\n    fallback-earliest-recovery: true\n")
	if errValidate := ValidateV8Config(raw); errValidate != nil {
		t.Fatalf("ValidateV8Config() error = %v", errValidate)
	}
	cfg, errParse := ParseConfigBytes(raw)
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, raw, 0600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}
	if errSave := SaveConfigPreserveComments(path, cfg); errSave != nil {
		t.Fatalf("SaveConfigPreserveComments() error = %v", errSave)
	}
	reloaded, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	if reloaded.CooldownMaxSeconds != 45 || !reloaded.CooldownFallbackEarliestRecovery {
		t.Fatalf("reloaded = (%d, %v), want (45, true)", reloaded.CooldownMaxSeconds, reloaded.CooldownFallbackEarliestRecovery)
	}
}

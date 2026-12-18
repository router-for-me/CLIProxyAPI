package config

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestSDKConfigEffectiveCooldownStatusCode(t *testing.T) {
	tests := []struct {
		name string
		cfg  *SDKConfig
		want int
	}{
		{name: "nil receiver defaults to 429", cfg: nil, want: http.StatusTooManyRequests},
		{name: "zero defaults to 429", cfg: &SDKConfig{CooldownStatusCode: 0}, want: http.StatusTooManyRequests},
		{name: "negative defaults to 429", cfg: &SDKConfig{CooldownStatusCode: -1}, want: http.StatusTooManyRequests},
		{name: "below 400 defaults to 429", cfg: &SDKConfig{CooldownStatusCode: 399}, want: http.StatusTooManyRequests},
		{name: "above 599 defaults to 429", cfg: &SDKConfig{CooldownStatusCode: 600}, want: http.StatusTooManyRequests},
		{name: "lower bound 400 honored", cfg: &SDKConfig{CooldownStatusCode: 400}, want: 400},
		{name: "explicit 429 honored", cfg: &SDKConfig{CooldownStatusCode: 429}, want: 429},
		{name: "503 honored", cfg: &SDKConfig{CooldownStatusCode: 503}, want: 503},
		{name: "529 honored", cfg: &SDKConfig{CooldownStatusCode: 529}, want: 529},
		{name: "upper bound 599 honored", cfg: &SDKConfig{CooldownStatusCode: 599}, want: 599},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.EffectiveCooldownStatusCode(); got != tt.want {
				t.Fatalf("EffectiveCooldownStatusCode() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestParseConfigBytesRoutingCooldownStatusCode(t *testing.T) {
	tests := []struct {
		name          string
		yaml          string
		wantRaw       int
		wantEffective int
	}{
		{
			name:          "absent defaults to 0 and effective 429",
			yaml:          "routing:\n  cooldown:\n    disable-cooling: false\n",
			wantRaw:       0,
			wantEffective: http.StatusTooManyRequests,
		},
		{
			name:          "v8 nested routing.cooldown.status-code",
			yaml:          "routing:\n  cooldown:\n    status-code: 529\n",
			wantRaw:       529,
			wantEffective: 529,
		},
		{
			name:          "legacy flat cooldown-status-code",
			yaml:          "cooldown-status-code: 503\n",
			wantRaw:       503,
			wantEffective: 503,
		},
		{
			name:          "v8 canonical wins over legacy flat",
			yaml:          "cooldown-status-code: 503\nrouting:\n  cooldown:\n    status-code: 529\n",
			wantRaw:       529,
			wantEffective: 529,
		},
		{
			name:          "v8 canonical explicit zero wins over legacy flat",
			yaml:          "cooldown-status-code: 529\nrouting:\n  cooldown:\n    status-code: 0\n",
			wantRaw:       0,
			wantEffective: http.StatusTooManyRequests,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errParse := ParseConfigBytes([]byte(tt.yaml))
			if errParse != nil {
				t.Fatalf("ParseConfigBytes() error = %v", errParse)
			}
			if cfg.CooldownStatusCode != tt.wantRaw {
				t.Fatalf("CooldownStatusCode = %d, want %d", cfg.CooldownStatusCode, tt.wantRaw)
			}
			if got := cfg.EffectiveCooldownStatusCode(); got != tt.wantEffective {
				t.Fatalf("EffectiveCooldownStatusCode() = %d, want %d", got, tt.wantEffective)
			}
		})
	}
}

func TestRoutingCooldownStatusCodeRoundTrips(t *testing.T) {
	raw := []byte("routing:\n  cooldown:\n    status-code: 529\n")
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
	if reloaded.CooldownStatusCode != 529 {
		t.Fatalf("reloaded CooldownStatusCode = %d, want 529", reloaded.CooldownStatusCode)
	}
}

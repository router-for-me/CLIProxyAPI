package config

import (
	"testing"

	"github.com/MoeForge/moego/json"
)

func TestMaxInFlightRequestBodyBytesConfigV8(t *testing.T) {
	raw := "config-version: 8\nserver:\n  max-in-flight-request-body-bytes: 16777216\n"
	if errValidate := ValidateV8Config([]byte(raw)); errValidate != nil {
		t.Fatalf("ValidateV8Config() error = %v, want nil", errValidate)
	}

	cfg, errParse := ParseConfigBytes([]byte(raw))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if cfg.MaxInFlightRequestBodyBytes != 16777216 {
		t.Fatalf("cfg.MaxInFlightRequestBodyBytes = %d, want 16777216", cfg.MaxInFlightRequestBodyBytes)
	}

	defaultCfg, errDefault := ParseConfigBytes([]byte("config-version: 8\nserver: {}\n"))
	if errDefault != nil {
		t.Fatalf("ParseConfigBytes(default) error = %v", errDefault)
	}
	if defaultCfg.MaxInFlightRequestBodyBytes != 0 {
		t.Fatalf("defaultCfg.MaxInFlightRequestBodyBytes = %d, want 0", defaultCfg.MaxInFlightRequestBodyBytes)
	}

	legacyCfg, errLegacy := ParseConfigBytes([]byte("max-in-flight-request-body-bytes: 8388608\n"))
	if errLegacy != nil {
		t.Fatalf("ParseConfigBytes(legacy) error = %v", errLegacy)
	}
	if legacyCfg.MaxInFlightRequestBodyBytes != 8388608 {
		t.Fatalf("legacyCfg.MaxInFlightRequestBodyBytes = %d, want 8388608", legacyCfg.MaxInFlightRequestBodyBytes)
	}

	precedenceCfg, errPrec := ParseConfigBytes([]byte("max-in-flight-request-body-bytes: 8388608\nserver:\n  max-in-flight-request-body-bytes: 0\n"))
	if errPrec != nil {
		t.Fatalf("ParseConfigBytes(precedence) error = %v", errPrec)
	}
	if precedenceCfg.MaxInFlightRequestBodyBytes != 0 {
		t.Fatalf("precedenceCfg.MaxInFlightRequestBodyBytes = %d, want 0", precedenceCfg.MaxInFlightRequestBodyBytes)
	}

	encoded, errMarshal := json.Marshal(cfg)
	if errMarshal != nil {
		t.Fatalf("json.Marshal() error = %v", errMarshal)
	}
	var roundTrip Config
	if errUnmarshal := json.Unmarshal(encoded, &roundTrip); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
	}
	if roundTrip.MaxInFlightRequestBodyBytes != 16777216 {
		t.Fatalf("roundTrip.MaxInFlightRequestBodyBytes = %d, want 16777216", roundTrip.MaxInFlightRequestBodyBytes)
	}
}

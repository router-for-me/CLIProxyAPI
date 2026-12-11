package config

import "testing"

func TestAntigravityClientProfileValidation(t *testing.T) {
	for _, profile := range []string{"", "hub", "cli", " CLI "} {
		raw := "config-version: 8\noauth:\n  providers:\n    antigravity:\n      client-profile: " + profile + "\n"
		if profile == "" {
			raw = "config-version: 8\noauth:\n  providers:\n    antigravity: {}\n"
		}
		if err := ValidateV8Config([]byte(raw)); err != nil {
			t.Fatalf("ValidateV8Config(profile=%q) error = %v", profile, err)
		}
		if _, err := ParseConfigBytes([]byte(raw)); err != nil {
			t.Fatalf("ParseConfigBytes(profile=%q) error = %v", profile, err)
		}
	}
	raw := "config-version: 8\noauth:\n  providers:\n    antigravity:\n      client-profile: desktop\n"
	if err := ValidateV8Config([]byte(raw)); err == nil {
		t.Fatal("ValidateV8Config accepted an invalid client-profile")
	}
}

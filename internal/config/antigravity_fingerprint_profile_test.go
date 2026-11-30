package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAntigravityFingerprintProfileConfigWritesValidate(t *testing.T) {
	// A valid value is accepted in both layouts and reaches the runtime config.
	for _, raw := range []string{
		"config-version: 8\noauth:\n  providers:\n    antigravity:\n      fingerprint-profile: per-account\n",
		"antigravity:\n  fingerprint-profile: per-account\n",
	} {
		cfg, errParse := ParseConfigBytes([]byte(raw))
		if errParse != nil {
			t.Fatalf("ParseConfigBytes(valid) error = %v", errParse)
		}
		if cfg.Antigravity.FingerprintProfile != AntigravityFingerprintProfilePerAccount {
			t.Fatalf("fingerprint-profile = %q, want %q", cfg.Antigravity.FingerprintProfile, AntigravityFingerprintProfilePerAccount)
		}
	}
	if errVal := ValidateV8Config([]byte("config-version: 8\noauth:\n  providers:\n    antigravity:\n      fingerprint-profile: per-account\n")); errVal != nil {
		t.Fatalf("ValidateV8Config(valid) error = %v", errVal)
	}

	// A misspelled opt-in must be rejected by every write path instead of being
	// persisted and silently reset to the default at runtime.
	for _, invalidCase := range []struct {
		name     string
		raw      string
		validate bool
	}{
		{"v8_typo", "config-version: 8\noauth:\n  providers:\n    antigravity:\n      fingerprint-profile: per-acount\n", true},
		{"legacy_typo", "antigravity:\n  fingerprint-profile: per-acount\n", false},
	} {
		t.Run(invalidCase.name, func(t *testing.T) {
			if invalidCase.validate {
				if errVal := ValidateV8Config([]byte(invalidCase.raw)); errVal == nil {
					t.Fatalf("ValidateV8Config accepted invalid fingerprint-profile")
				}
			}
			if _, errParse := ParseConfigBytes([]byte(invalidCase.raw)); errParse == nil {
				t.Fatalf("ParseConfigBytes accepted invalid fingerprint-profile")
			}
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			if errWrite := os.WriteFile(cfgPath, []byte(invalidCase.raw), 0o600); errWrite != nil {
				t.Fatalf("write temp config: %v", errWrite)
			}
			if _, errOpt := LoadConfigOptional(cfgPath, true); errOpt == nil {
				t.Fatalf("LoadConfigOptional(optional=true) swallowed invalid fingerprint-profile")
			}
			if _, errPrep := PrepareConfigBytesForUploadWithOptional([]byte(invalidCase.raw), true); errPrep == nil {
				t.Fatalf("PrepareConfigBytesForUploadWithOptional swallowed invalid fingerprint-profile")
			}
		})
	}
}

func TestResolveAntigravityCredentialFingerprintPlatformFallsBackOnInvalidOverride(t *testing.T) {
	global := ResolveAntigravityCredentialFingerprintPlatform("", AntigravityFingerprintProfileWinX64, "seed")
	if got := ResolveAntigravityCredentialFingerprintPlatform("per-acount", AntigravityFingerprintProfileWinX64, "seed"); got != global {
		t.Fatalf("typo override must fall back to global %q, got %q", global, got)
	}
	if got := ResolveAntigravityCredentialFingerprintPlatform(AntigravityFingerprintProfileLinuxX64, AntigravityFingerprintProfileWinX64, "seed"); got != "os_type=linux; arch=x64" {
		t.Fatalf("valid override must win, got %q", got)
	}
}

func TestNormalizeAntigravityFingerprintProfile(t *testing.T) {
	cases := map[string]struct {
		want string
		ok   bool
	}{
		"":              {AntigravityFingerprintProfileDefault, true},
		"per-account":   {AntigravityFingerprintProfilePerAccount, true},
		" Per-Account ": {AntigravityFingerprintProfilePerAccount, true},
		"macos-arm64":   {AntigravityFingerprintProfileMacARM64, true},
		"macos-x64":     {AntigravityFingerprintProfileMacX64, true},
		"windows-x64":   {AntigravityFingerprintProfileWinX64, true},
		"linux-x64":     {AntigravityFingerprintProfileLinuxX64, true},
		"nonsense":      {AntigravityFingerprintProfileDefault, false},
	}
	for raw, want := range cases {
		got, ok := NormalizeAntigravityFingerprintProfile(raw)
		if got != want.want || ok != want.ok {
			t.Errorf("Normalize(%q) = (%q,%v), want (%q,%v)", raw, got, ok, want.want, want.ok)
		}
	}
}

func TestResolveAntigravityFingerprintPlatform_Fixed(t *testing.T) {
	cases := map[string]string{
		AntigravityFingerprintProfileDefault:  "",
		AntigravityFingerprintProfileMacARM64: "os_type=darwin; arch=arm64",
		AntigravityFingerprintProfileMacX64:   "os_type=darwin; arch=x64",
		AntigravityFingerprintProfileWinX64:   "os_type=win32; arch=x64",
		AntigravityFingerprintProfileLinuxX64: "os_type=linux; arch=x64",
	}
	for profile, want := range cases {
		if got := ResolveAntigravityFingerprintPlatform(profile, "seed-1"); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", profile, got, want)
		}
	}
}

func TestResolveAntigravityFingerprintPlatform_PerAccountIsStableAndDistinct(t *testing.T) {
	// Same seed must be stable across calls.
	a1 := ResolveAntigravityFingerprintPlatform(AntigravityFingerprintProfilePerAccount, "account-A")
	a2 := ResolveAntigravityFingerprintPlatform(AntigravityFingerprintProfilePerAccount, "account-A")
	if a1 != a2 {
		t.Fatalf("per-account not stable: %q vs %q", a1, a2)
	}
	if a1 == "" {
		t.Fatalf("per-account returned empty platform for non-empty seed")
	}
	// A non-empty result must be one of the real pool platforms.
	valid := map[string]bool{
		"os_type=darwin; arch=arm64": true,
		"os_type=darwin; arch=x64":   true,
		"os_type=win32; arch=x64":    true,
		"os_type=linux; arch=x64":    true,
	}
	if !valid[a1] {
		t.Fatalf("per-account produced non-pool platform %q", a1)
	}
	// Across many seeds we must observe more than one distinct platform
	// (otherwise accounts would still share a single fingerprint).
	seen := map[string]bool{}
	for _, seed := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		seen[ResolveAntigravityFingerprintPlatform(AntigravityFingerprintProfilePerAccount, seed)] = true
	}
	if len(seen) < 2 {
		t.Fatalf("per-account did not spread across platforms: %v", seen)
	}
	// Empty seed falls back to default (no fingerprint).
	if got := ResolveAntigravityFingerprintPlatform(AntigravityFingerprintProfilePerAccount, ""); got != "" {
		t.Fatalf("empty seed should fall back to default, got %q", got)
	}
}

func TestAntigravityPerAccountIndexIsAlwaysInRange(t *testing.T) {
	for _, sum := range []uint32{0, 1, 1<<31 - 1, 1 << 31, 1<<31 + 1, ^uint32(0)} {
		if idx := antigravityPerAccountIndex(sum); idx < 0 || idx >= len(antigravityPerAccountPool) {
			t.Fatalf("index %d out of range for hash %d", idx, sum)
		}
	}
}

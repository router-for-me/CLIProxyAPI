package config

import "testing"

func TestNormalizeAntigravityFingerprintProfile(t *testing.T) {
	cases := map[string]struct {
		want string
		ok   bool
	}{
		"":            {AntigravityFingerprintProfileDefault, true},
		"per-account": {AntigravityFingerprintProfilePerAccount, true},
		"PER_ACCOUNT": {AntigravityFingerprintProfilePerAccount, true},
		"macos-arm64": {AntigravityFingerprintProfileMacARM64, true},
		"darwin-x64":  {AntigravityFingerprintProfileMacX64, true},
		"win32-x64":   {AntigravityFingerprintProfileWinX64, true},
		"linux":       {AntigravityFingerprintProfileLinuxX64, true},
		"nonsense":    {AntigravityFingerprintProfileDefault, false},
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

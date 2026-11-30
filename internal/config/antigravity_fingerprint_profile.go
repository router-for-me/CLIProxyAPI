package config

import (
	"fmt"
	"hash/fnv"
	"strings"
)

// Antigravity fingerprint profile values. The Antigravity request body carries no
// hardware/installation identifier, so the only per-account device signal the
// proxy controls is the User-Agent platform fragment ("os_type=...; arch=..."),
// which is otherwise identical for every credential and therefore trivially
// correlatable as "one machine running N accounts". A fingerprint profile selects
// a per-credential platform fragment while keeping the release version and its
// changelist (which are release-level, shared across platforms) intact.
//
// This file is the single source of truth: the runtime and the config
// sanitizer/validator resolve a raw value through NormalizeAntigravityFingerprintProfile
// so an operator cannot end up with a value that one layer accepts and another
// silently ignores.
const (
	// AntigravityFingerprintProfileDefault keeps the built-in darwin/arm64 platform
	// fragment (current behavior) for every credential.
	AntigravityFingerprintProfileDefault = ""
	// AntigravityFingerprintProfilePerAccount derives a stable-per-credential
	// platform fragment from the credential identity so different accounts present
	// different (but individually fixed) platforms.
	AntigravityFingerprintProfilePerAccount = "per-account"
	// Fixed platform profiles pin a specific real Antigravity platform.
	AntigravityFingerprintProfileMacARM64 = "macos-arm64"
	AntigravityFingerprintProfileMacX64   = "macos-x64"
	AntigravityFingerprintProfileWinX64   = "windows-x64"
	AntigravityFingerprintProfileLinuxX64 = "linux-x64"
)

// antigravityFixedPlatforms maps a fixed profile to its User-Agent platform
// fragment. Values use Node's process.platform / process.arch spellings
// (darwin/win32/linux, arm64/x64) exactly as the Electron-based Antigravity
// client reports them.
var antigravityFixedPlatforms = map[string]string{
	AntigravityFingerprintProfileMacARM64: "os_type=darwin; arch=arm64",
	AntigravityFingerprintProfileMacX64:   "os_type=darwin; arch=x64",
	AntigravityFingerprintProfileWinX64:   "os_type=win32; arch=x64",
	AntigravityFingerprintProfileLinuxX64: "os_type=linux; arch=x64",
}

// antigravityPerAccountPool is the ordered set of real platforms the per-account
// profile draws from. Order is stable so the hash-based pick is reproducible.
var antigravityPerAccountPool = []string{
	AntigravityFingerprintProfileMacARM64,
	AntigravityFingerprintProfileMacX64,
	AntigravityFingerprintProfileWinX64,
	AntigravityFingerprintProfileLinuxX64,
}

// NormalizeAntigravityFingerprintProfile maps a raw configured value to its
// canonical form. The second result reports whether the value is recognized; an
// unrecognized value normalizes to the default profile.
func NormalizeAntigravityFingerprintProfile(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AntigravityFingerprintProfileDefault:
		return AntigravityFingerprintProfileDefault, true
	case AntigravityFingerprintProfilePerAccount:
		return AntigravityFingerprintProfilePerAccount, true
	case AntigravityFingerprintProfileMacARM64:
		return AntigravityFingerprintProfileMacARM64, true
	case AntigravityFingerprintProfileMacX64:
		return AntigravityFingerprintProfileMacX64, true
	case AntigravityFingerprintProfileWinX64:
		return AntigravityFingerprintProfileWinX64, true
	case AntigravityFingerprintProfileLinuxX64:
		return AntigravityFingerprintProfileLinuxX64, true
	default:
		return AntigravityFingerprintProfileDefault, false
	}
}

// ValidateAntigravityFingerprintProfile reports an error for values that would be
// silently ignored at request time. Config load/write paths use it to reject a
// typo instead of letting it reach the request path.
func ValidateAntigravityFingerprintProfile(raw string) error {
	if _, ok := NormalizeAntigravityFingerprintProfile(raw); !ok {
		return fmt.Errorf("unsupported antigravity fingerprint-profile %q (supported: %q, %q, %q, %q, %q, or empty)",
			strings.TrimSpace(raw),
			AntigravityFingerprintProfilePerAccount,
			AntigravityFingerprintProfileMacARM64,
			AntigravityFingerprintProfileMacX64,
			AntigravityFingerprintProfileWinX64,
			AntigravityFingerprintProfileLinuxX64,
		)
	}
	return nil
}

// ResolveAntigravityCredentialFingerprintPlatform resolves the effective platform
// fragment for a single credential. perAccountRaw is the credential's own
// (possibly misspelled) override; globalDefault is the provider-wide profile;
// seed is a stable per-credential identifier. A non-empty but unrecognized
// per-account override does NOT win: it falls back to the global default so a
// typo cannot silently disable a configured global "per-account" profile.
func ResolveAntigravityCredentialFingerprintPlatform(perAccountRaw, globalDefault, seed string) string {
	if raw := strings.TrimSpace(perAccountRaw); raw != "" {
		if normalized, ok := NormalizeAntigravityFingerprintProfile(raw); ok {
			return ResolveAntigravityFingerprintPlatform(normalized, seed)
		}
		// Unrecognized override: ignore it and fall through to the global default.
	}
	return ResolveAntigravityFingerprintPlatform(globalDefault, seed)
}

// ResolveAntigravityFingerprintPlatform returns the User-Agent platform fragment
// for a resolved profile and credential seed. An empty return means "use the
// built-in default platform" (caller keeps current behavior). The seed must be a
// stable per-credential identifier (e.g. auth.ID) so the per-account pick is
// deterministic and never drifts across restarts.
func ResolveAntigravityFingerprintPlatform(profile, seed string) string {
	normalized, _ := NormalizeAntigravityFingerprintProfile(profile)
	switch normalized {
	case AntigravityFingerprintProfileDefault:
		return ""
	case AntigravityFingerprintProfilePerAccount:
		seed = strings.TrimSpace(seed)
		if seed == "" {
			return ""
		}
		h := fnv.New32a()
		_, _ = h.Write([]byte("antigravity:fingerprint:" + seed))
		pick := antigravityPerAccountPool[antigravityPerAccountIndex(h.Sum32())]
		return antigravityFixedPlatforms[pick]
	default:
		return antigravityFixedPlatforms[normalized]
	}
}

// antigravityPerAccountIndex maps a hash to a pool index. The remainder is taken in
// uint32 and only the bounded result is converted to int, so the index is never
// negative on 32-bit targets where int(uint32) can wrap.
func antigravityPerAccountIndex(sum uint32) int {
	return int(sum % uint32(len(antigravityPerAccountPool)))
}

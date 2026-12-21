package config

import (
	"fmt"
	"strings"
)

// Claude cloak entrypoint values for ClaudeCloakDefaults.Entrypoint,
// CloakConfig.Entrypoint, and the matching auth-file / auth-attribute field.
const (
	// ClaudeCloakEntrypointCLI disguises cloaked requests as the interactive Claude Code CLI.
	ClaudeCloakEntrypointCLI = "cli"
	// ClaudeCloakEntrypointSDKCLI disguises cloaked requests as non-interactive Claude Code (claude -p / Agent SDK CLI).
	ClaudeCloakEntrypointSDKCLI = "sdk-cli"

	// ClaudeCloakCacheTTL5m keeps cloaked default cache_control markers on the 5-minute pool (omitting ttl and extended-cache-ttl beta).
	ClaudeCloakCacheTTL5m = "5m"
	// ClaudeCloakCacheTTL1h upgrades cloaked default cache_control markers to the 1-hour pool (pairing with extended-cache-ttl beta).
	ClaudeCloakCacheTTL1h = "1h"
)

// NormalizeClaudeCloakEntrypoint maps a raw configured cloak entrypoint to its
// canonical form. An empty value returns ("", true) to indicate unset/default.
// An unrecognized value returns ("", false).
func NormalizeClaudeCloakEntrypoint(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case ClaudeCloakEntrypointCLI:
		return ClaudeCloakEntrypointCLI, true
	case ClaudeCloakEntrypointSDKCLI:
		return ClaudeCloakEntrypointSDKCLI, true
	default:
		return "", false
	}
}

// ValidateClaudeCloakEntrypoint reports an error for unsupported cloak entrypoint values.
func ValidateClaudeCloakEntrypoint(raw string) error {
	if _, ok := NormalizeClaudeCloakEntrypoint(raw); !ok {
		return fmt.Errorf(
			"unsupported cloak entrypoint %q (supported: %q, %q, or empty)",
			strings.TrimSpace(raw),
			ClaudeCloakEntrypointCLI,
			ClaudeCloakEntrypointSDKCLI,
		)
	}
	return nil
}

// NormalizeClaudeCloakCacheTTL maps a raw configured cloak cache TTL to its
// canonical form. An empty value returns ("", true) to indicate unset/default.
// An unrecognized value returns ("", false).
func NormalizeClaudeCloakCacheTTL(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case ClaudeCloakCacheTTL5m:
		return ClaudeCloakCacheTTL5m, true
	case ClaudeCloakCacheTTL1h:
		return ClaudeCloakCacheTTL1h, true
	default:
		return "", false
	}
}

// ValidateClaudeCloakCacheTTL reports an error for unsupported cloak cache TTL values.
func ValidateClaudeCloakCacheTTL(raw string) error {
	if _, ok := NormalizeClaudeCloakCacheTTL(raw); !ok {
		return fmt.Errorf(
			"unsupported cloak cache-ttl %q (supported: %q, %q, or empty)",
			strings.TrimSpace(raw),
			ClaudeCloakCacheTTL5m,
			ClaudeCloakCacheTTL1h,
		)
	}
	return nil
}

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

package helps

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// AntigravityConfiguredUserAgent returns the credential's explicit "user_agent"
// override, or "" when none is set.
func AntigravityConfiguredUserAgent(auth *cliproxyauth.Auth) string {
	return cliproxyauth.AntigravityConfiguredUserAgent(auth)
}

// AntigravityFingerprintPlatform resolves the credential's fingerprint-profile
// platform fragment; empty means the built-in default platform.
func AntigravityFingerprintPlatform(cfg *config.Config, auth *cliproxyauth.Auth) string {
	return cliproxyauth.AntigravityFingerprintPlatform(cfg, auth)
}

// AntigravityEffectiveUserAgent returns the raw User-Agent override for a
// credential (explicit user_agent, then fingerprint profile, else ""). It
// delegates to the shared resolver in sdk/cliproxy/auth so executor requests and
// catalog route fingerprints agree.
func AntigravityEffectiveUserAgent(cfg *config.Config, auth *cliproxyauth.Auth) string {
	return cliproxyauth.AntigravityEffectiveUserAgent(cfg, auth)
}

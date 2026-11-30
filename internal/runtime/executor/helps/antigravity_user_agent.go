package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// AntigravityConfiguredUserAgent returns the credential's explicit "user_agent"
// override (attribute first, then metadata), or "" when none is set.
func AntigravityConfiguredUserAgent(auth *cliproxyauth.Auth) string {
	return antigravityCredentialString(auth, "user_agent")
}

// AntigravityFingerprintPlatform resolves the User-Agent platform fragment for a
// credential from its fingerprint profile: the credential's own
// "fingerprint_profile" override (an unrecognized value falls back) or the
// provider-wide antigravity.fingerprint-profile, seeded by the stable credential
// ID. Empty means "use the built-in default platform".
func AntigravityFingerprintPlatform(cfg *config.Config, auth *cliproxyauth.Auth) string {
	global := ""
	if cfg != nil {
		global = cfg.Antigravity.FingerprintProfile
	}
	seed := ""
	if auth != nil {
		seed = auth.ID
	}
	return config.ResolveAntigravityCredentialFingerprintPlatform(antigravityCredentialString(auth, "fingerprint_profile"), global, seed)
}

// AntigravityEffectiveUserAgent returns the raw User-Agent override for a
// credential: an explicit per-credential user_agent always wins, otherwise the
// fingerprint-profile UA, otherwise "" (callers then use the built-in default).
// Every outbound Antigravity path must resolve its UA through this so a
// credential never presents two different platforms.
func AntigravityEffectiveUserAgent(cfg *config.Config, auth *cliproxyauth.Auth) string {
	if configured := AntigravityConfiguredUserAgent(auth); configured != "" {
		return configured
	}
	if platform := AntigravityFingerprintPlatform(cfg, auth); platform != "" {
		return misc.AntigravityUserAgentForPlatform(platform)
	}
	return ""
}

func antigravityCredentialString(auth *cliproxyauth.Auth, key string) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes[key]); v != "" {
			return v
		}
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata[key].(string); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

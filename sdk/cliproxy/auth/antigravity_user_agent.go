package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

// AntigravityConfiguredUserAgent returns the credential's explicit "user_agent"
// override (attribute first, then metadata), or "" when none is set.
func AntigravityConfiguredUserAgent(auth *Auth) string {
	return antigravityAuthStringField(auth, "user_agent")
}

// AntigravityFingerprintPlatform resolves the User-Agent platform fragment for a
// credential from its fingerprint profile: the credential's own
// "fingerprint_profile" override (an unrecognized value falls back) or the
// provider-wide antigravity.fingerprint-profile, seeded by the stable credential
// ID. Empty means "use the built-in default platform".
func AntigravityFingerprintPlatform(cfg *config.Config, auth *Auth) string {
	global := ""
	if cfg != nil {
		global = cfg.Antigravity.FingerprintProfile
	}
	seed := ""
	if auth != nil {
		seed = auth.ID
	}
	return config.ResolveAntigravityCredentialFingerprintPlatform(antigravityAuthStringField(auth, "fingerprint_profile"), global, seed)
}

// AntigravityEffectiveUserAgent returns the raw User-Agent override for a
// credential: an explicit per-credential user_agent always wins, otherwise the
// fingerprint-profile UA, otherwise "" (callers then use the built-in default).
// Every outbound Antigravity path and every route fingerprint derived from the
// UA must resolve it through this so a credential never presents two platforms.
func AntigravityEffectiveUserAgent(cfg *config.Config, auth *Auth) string {
	if configured := AntigravityConfiguredUserAgent(auth); configured != "" {
		return configured
	}
	if platform := AntigravityFingerprintPlatform(cfg, auth); platform != "" {
		return misc.AntigravityUserAgentForPlatform(platform)
	}
	return ""
}

func antigravityAuthStringField(auth *Auth, key string) string {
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

package helps

import (
	"os"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// AntigravityDailyBaseURL is the default v1internal (CCPA) base URL.
const AntigravityDailyBaseURL = "https://daily-cloudcode-pa.googleapis.com"

// CustomAntigravityBaseURL returns the credential's trusted non-AICode custom
// base URL that v1internal requests use, or "" when none is configured. It
// delegates to the same resolver the model catalog uses so the executor and the
// egress diagnostics follow one definition.
func CustomAntigravityBaseURL(auth *cliproxyauth.Auth) string {
	return cliproxyauth.AntigravityAdminModelBaseURL(auth)
}

// AntigravityAICodeEndpointMode returns the effective upstream protocol mode:
// the USE_AICODE environment variable overrides antigravity.aicode-endpoint-mode,
// and an absent or unrecognized setting means v1internal.
func AntigravityAICodeEndpointMode(cfg *config.Config) string {
	if envVal := strings.TrimSpace(os.Getenv("USE_AICODE")); envVal != "" {
		if b, errParse := strconv.ParseBool(envVal); errParse == nil {
			if b {
				return config.AntigravityAICodeEndpointModeV1Alpha
			}
			return config.AntigravityAICodeEndpointModeV1Internal
		}
	}
	if cfg != nil {
		if norm, ok := config.NormalizeAntigravityAICodeEndpointMode(cfg.Antigravity.AICodeEndpointMode); ok && norm != "" {
			return norm
		}
	}
	return config.AntigravityAICodeEndpointModeV1Internal
}

// AntigravityEgressTargets returns the upstream URLs a credential's runtime
// traffic can reach, resolved with the executor's own routing helpers: the
// v1internal (CCPA) target always, the production and preprod AICode targets only
// when the effective endpoint mode can route to AICode (so a forced v1internal
// mode never reports hosts that cannot receive traffic), and the OAuth token
// endpoint for credentials that refresh their access token at runtime. Egress
// diagnostics evaluate the environment proxy against each of them.
func AntigravityEgressTargets(cfg *config.Config, auth *cliproxyauth.Auth) []string {
	envURL := os.Getenv("AICODE_ENDPOINT_URL")
	aicodeBase, _ := ResolveAntigravityAICodeBaseURLForAuth(envURL, auth)
	targets := make([]string, 0, 3)
	if ccpa := ResolveAntigravityCCPAFallbackBaseURL("", CustomAntigravityBaseURL(auth), aicodeBase, AntigravityDailyBaseURL); ccpa != "" {
		targets = append(targets, ccpa)
	}
	// Periodic model discovery sends a credential-bearing request to the first
	// model-probe endpoint (a configured base_urls list takes precedence).
	if probes := cliproxyauth.AntigravityModelProbeBaseURLs(auth); len(probes) > 0 {
		targets = appendAntigravityEgressTarget(targets, probes[0])
	}
	if antigravityCredentialRefreshes(auth) {
		targets = appendAntigravityEgressTarget(targets, antigravity.TokenEndpoint)
	}
	if AntigravityAICodeEndpointMode(cfg) == config.AntigravityAICodeEndpointModeV1Internal {
		return targets
	}
	for _, usePreprod := range []bool{false, true} {
		aicode, _ := ResolveAntigravityAICodeBaseURLWithPreprodForAuth(envURL, auth, usePreprod)
		targets = appendAntigravityEgressTarget(targets, aicode)
	}
	return targets
}

// antigravityCredentialRefreshes reports whether the credential carries a refresh
// token, i.e. the runtime will POST to the OAuth token endpoint for it.
func antigravityCredentialRefreshes(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	refresh, _ := auth.Metadata["refresh_token"].(string)
	return strings.TrimSpace(refresh) != ""
}

// appendAntigravityEgressTarget appends target unless it is empty or already
// present (ignoring a trailing slash).
func appendAntigravityEgressTarget(targets []string, target string) []string {
	normalized := strings.TrimRight(strings.TrimSpace(target), "/")
	if normalized == "" {
		return targets
	}
	for _, existing := range targets {
		if strings.TrimRight(existing, "/") == normalized {
			return targets
		}
	}
	return append(targets, target)
}

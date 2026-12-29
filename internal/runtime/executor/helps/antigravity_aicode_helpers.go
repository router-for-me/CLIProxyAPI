package helps

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/antigravityhttp"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func extractAntigravityLowerHostname(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	parsed, errParse := url.Parse(candidate)
	if errParse != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return strings.TrimSuffix(host, ".")
}

// IsAntigravityAICodeHost reports whether rawURL targets a Google AICode
// endpoint (personal, business, or sandbox) rather than a CCPA v1internal host.
func IsAntigravityAICodeHost(rawURL string) bool {
	host := extractAntigravityLowerHostname(rawURL)
	if host == "" {
		return false
	}
	switch host {
	case "aicode.googleapis.com",
		"businessaicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com")
}

const (
	// AntigravityAICodeFlagDarkLaunchQuotaStatus is the Mendel experiment flag
	// enabling dark-launch GET /v1alpha:fetchQuotaStatus refreshes in auto mode.
	AntigravityAICodeFlagDarkLaunchQuotaStatus = cliproxyauth.AntigravityAICodeFlagDarkLaunchQuotaStatus
	// AntigravityAuthModeBusinessAgentPlatformPaygo is the Hub 2.36.0 PayGo auth_mode
	// that always omits X-Goog-User-Project on all outbound hosts.
	AntigravityAuthModeBusinessAgentPlatformPaygo = "business_agent_platform_paygo"
	// AntigravityAuthModeBusinessLicensedEnterprise is the Hub 2.36.0 enterprise auth_mode
	// that keeps X-Goog-User-Project on businessaicode hosts and omits it on cloudcode-pa.
	AntigravityAuthModeBusinessLicensedEnterprise = antigravity.AuthModeBusinessLicensedEnterprise
)

// ShouldOmitAntigravityUserProjectHeader reports whether X-Goog-User-Project
// must be omitted for auth and targetURL per Hub 2.36.0 rules (always omitted
// for business_agent_platform_paygo and non-AICode Google hosts).
func ShouldOmitAntigravityUserProjectHeader(auth *cliproxyauth.Auth, targetURL string) bool {
	return antigravity.ShouldOmitAntigravityUserProjectHeader(AntigravityAuthMode(auth), targetURL)
}

// IsAntigravityBusinessAICodeHost reports whether rawURL targets a Business
// AICode host where request metadata labels move into X-Aicode-* headers and
// sessionId is omitted from the request proto.
func IsAntigravityBusinessAICodeHost(rawURL string) bool {
	return antigravity.IsBusinessAICodeBaseURL(rawURL)
}

// IsAntigravityPreprodAICodeHost reports whether rawURL targets a preprod
// Google AICode host.
func IsAntigravityPreprodAICodeHost(rawURL string) bool {
	host := extractAntigravityLowerHostname(rawURL)
	if host == "" {
		return false
	}
	return strings.HasPrefix(host, "preprod-") && IsAntigravityAICodeHost(rawURL)
}

// FormatAntigravityBusinessParent formats a GCP project ID as a Business AICode
// resource parent ("projects/<project-id>"). Returns "" if empty or invalid.
func FormatAntigravityBusinessParent(projectID string) string {
	bare := antigravity.NormalizeQuotaProjectID(projectID)
	if bare == "" {
		return ""
	}
	for _, r := range bare {
		if r == '/' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
	}
	return "projects/" + bare
}

// ResolveAntigravityAICodeBaseURL resolves the target v1alpha AICode endpoint
// and whether Business AICode framing applies. Credential-supplied customBaseURL
// is only accepted when it validates as an HTTPS-only trusted Google AICode URL.
func ResolveAntigravityAICodeBaseURL(envURL, customBaseURL string) (string, bool) {
	if trimmedEnv := cliproxyauth.NormalizeAntigravityAdminEndpoint(envURL); trimmedEnv != "" {
		return trimmedEnv, IsAntigravityBusinessAICodeHost(trimmedEnv)
	}
	if validated, ok := antigravity.ValidateAntigravityCustomAICodeBaseURL(customBaseURL); ok {
		return validated, IsAntigravityBusinessAICodeHost(validated)
	}
	return antigravity.AICodeAPIEndpoint, false
}

// ResolveAntigravityAICodeBaseURLForAuth resolves the target v1alpha AICode
// endpoint and whether Business AICode framing applies by scanning all raw
// credential base_url/base_urls candidates in priority order.
func ResolveAntigravityAICodeBaseURLForAuth(envURL string, auth *cliproxyauth.Auth) (string, bool) {
	if trimmedEnv := cliproxyauth.NormalizeAntigravityAdminEndpoint(envURL); trimmedEnv != "" {
		return trimmedEnv, IsAntigravityBusinessAICodeHost(trimmedEnv)
	}
	if validated, ok := cliproxyauth.ResolveAntigravityCustomAICodeBaseURL(auth); ok {
		return validated, IsAntigravityBusinessAICodeHost(validated)
	}
	return antigravity.AICodeAPIEndpoint, false
}

// ResolveAntigravityAICodeBaseURLWithPreprod resolves the target v1alpha AICode
// endpoint honoring envURL > validated HTTPS customBaseURL > Mendel preprod >
// default production endpoint, returning (baseURL, isPreprod).
func ResolveAntigravityAICodeBaseURLWithPreprod(envURL, customBaseURL string, usePreprod bool) (string, bool) {
	if trimmedEnv := cliproxyauth.NormalizeAntigravityAdminEndpoint(envURL); trimmedEnv != "" {
		return trimmedEnv, IsAntigravityPreprodAICodeHost(trimmedEnv)
	}
	if validated, ok := antigravity.ValidateAntigravityCustomAICodeBaseURL(customBaseURL); ok {
		return validated, IsAntigravityPreprodAICodeHost(validated)
	}
	if usePreprod {
		return antigravity.AICodePreprodAPIEndpoint, true
	}
	return antigravity.AICodeAPIEndpoint, false
}

// ResolveAntigravityAICodeBaseURLWithPreprodForAuth resolves the target v1alpha
// AICode endpoint honoring envURL > first valid HTTPS credential base_url/base_urls
// candidate > Mendel preprod > default production endpoint.
func ResolveAntigravityAICodeBaseURLWithPreprodForAuth(envURL string, auth *cliproxyauth.Auth, usePreprod bool) (string, bool) {
	if trimmedEnv := cliproxyauth.NormalizeAntigravityAdminEndpoint(envURL); trimmedEnv != "" {
		return trimmedEnv, IsAntigravityPreprodAICodeHost(trimmedEnv)
	}
	if validated, ok := cliproxyauth.ResolveAntigravityCustomAICodeBaseURL(auth); ok {
		return validated, IsAntigravityPreprodAICodeHost(validated)
	}
	if usePreprod {
		return antigravity.AICodePreprodAPIEndpoint, true
	}
	return antigravity.AICodeAPIEndpoint, false
}

// ApplyAntigravityAccountTrack allows the configured Cloud Code proxy on the initial
// upstream request only. Generic HTTP requests and redirects use Google's hosts only.
func ApplyAntigravityAccountTrack(req *http.Request, auth *cliproxyauth.Auth) {
	if auth == nil {
		return
	}
	track := antigravity.AccountTrackForMetadata(auth.Metadata)
	if track == "" {
		return
	}
	antigravityhttp.ApplyAccountTrackForEndpoint(req, track, cliproxyauth.AntigravityAdminModelBaseURL(auth))
}

// ResolveAntigravityCCPAFallbackBaseURL resolves the v1internal CCPA base URL
// and guarantees that an AICode host (including trailing DNS root dots or a
// custom AICODE_ENDPOINT_URL target) is never targeted with v1internal paths or
// the broad standard OAuth access token.
func ResolveAntigravityCCPAFallbackBaseURL(explicitBaseURL, customBaseURL, aicodeTargetURL, defaultCCPAURL string) string {
	base := strings.TrimRight(strings.TrimSpace(explicitBaseURL), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(customBaseURL), "/")
	}
	if base == "" || IsAntigravityAICodeHost(base) {
		return strings.TrimRight(strings.TrimSpace(defaultCCPAURL), "/")
	}
	baseHost := extractAntigravityLowerHostname(base)
	aicodeHost := extractAntigravityLowerHostname(aicodeTargetURL)
	if baseHost != "" && aicodeHost != "" && baseHost == aicodeHost {
		return strings.TrimRight(strings.TrimSpace(defaultCCPAURL), "/")
	}
	return base
}

// FormatAntigravityRequestURL formats an Antigravity upstream request URL for
// streaming or unary calls with optional $alt / alt=sse query parameters.
func FormatAntigravityRequestURL(base, path string, stream bool, alt string) string {
	var requestURL strings.Builder
	requestURL.WriteString(strings.TrimSuffix(strings.TrimSpace(base), "/"))
	requestURL.WriteString(path)
	if stream {
		if alt != "" {
			requestURL.WriteString("?$alt=")
			requestURL.WriteString(url.QueryEscape(alt))
		} else {
			requestURL.WriteString("?alt=sse")
		}
	} else if alt != "" {
		requestURL.WriteString("?$alt=")
		requestURL.WriteString(url.QueryEscape(alt))
	}
	return requestURL.String()
}

// AntigravityAICodeQuotaProject selects the credential-bound X-Goog-User-Project
// value for v1alpha AICode requests from credential attributes, metadata (aligned
// with ResolveAntigravityAICodeQuotaProject), or the resolved projectID fallback
// in strict priority order, normalizing each raw candidate strictly and skipping
// invalid or empty entries. Inbound client request headers are deliberately
// excluded to prevent cross-account project injection.
func AntigravityAICodeQuotaProject(auth *cliproxyauth.Auth, projectID string) string {
	if qp := cliproxyauth.ResolveAntigravityAICodeQuotaProject(auth); qp != "" {
		return qp
	}
	if auth != nil {
		if trimmedParam := strings.TrimSpace(projectID); trimmedParam != "" {
			if auth.Attributes != nil {
				if raw := auth.Attributes["quota_project"]; strings.TrimSpace(raw) == trimmedParam {
					return ""
				}
			}
			if auth.Metadata != nil {
				for _, key := range []string{"quota_project", "project_id", "quotaProject", "projectId", "project"} {
					if raw, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(raw) == trimmedParam {
						return ""
					}
				}
			}
		}
	}
	return antigravity.NormalizeQuotaProjectID(projectID)
}

// AntigravityAuthMode returns the optional auth_mode / authMode attribute or
// metadata value (e.g. business_agent_platform_paygo, business_licensed_enterprise).
func AntigravityAuthMode(auth *cliproxyauth.Auth) string {
	return cliproxyauth.AntigravityAuthMode(auth)
}

func isVerifiedAntigravityPaidTier(tier string) bool {
	t := strings.TrimSpace(tier)
	return t != "" && !strings.EqualFold(t, "free-tier")
}

// AntigravityAICodeUserTier selects a verified paid entitlement.userTier value
// strictly from aicode_user_tier or paid_tier credential attributes/metadata.
// Per Hub 2.36.0's paidTier.id hard gate, neither generic user_tier nor
// current_tier (free-tier) is accepted.
func AntigravityAICodeUserTier(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	for _, key := range []string{"aicode_user_tier", "paid_tier"} {
		if v := antigravityAuthAttrString(auth, key); isVerifiedAntigravityPaidTier(v) {
			return v
		}
	}
	for _, key := range []string{"aicode_user_tier", "paid_tier"} {
		if v := antigravityAuthMetaString(auth, key); isVerifiedAntigravityPaidTier(v) {
			return v
		}
	}
	return ""
}

// AntigravityAICodeUserTierWithSelection resolves verified paid
// entitlement.userTier with priority: explicit aicode_user_tier/paid_tier auth
// attributes > aicode_user_tier metadata > live verified FetchLicenses
// selection.AICodeUserTier > paid_tier metadata. Neither generic user_tier nor
// current_tier is accepted.
func AntigravityAICodeUserTierWithSelection(auth *cliproxyauth.Auth, selection cliproxyauth.AntigravityModelSelection) string {
	if auth != nil {
		for _, key := range []string{"aicode_user_tier", "paid_tier"} {
			if v := antigravityAuthAttrString(auth, key); isVerifiedAntigravityPaidTier(v) {
				return v
			}
		}
		if v := antigravityAuthMetaString(auth, "aicode_user_tier"); isVerifiedAntigravityPaidTier(v) {
			return v
		}
	}
	if tier := strings.TrimSpace(selection.AICodeUserTier); isVerifiedAntigravityPaidTier(tier) {
		return tier
	}
	return AntigravityAICodeUserTier(auth)
}

// AntigravityAICodeDefaultExperience resolves the SurfaceConfig default
// experience for requestType (used as credit-fallback experience on unmapped models).
func AntigravityAICodeDefaultExperience(selection cliproxyauth.AntigravityModelSelection, requestType string) string {
	if selection.AICodeSurfaceConfig == nil {
		return ""
	}
	return strings.TrimSpace(selection.AICodeSurfaceConfig.DefaultExperienceForRequestType(requestType))
}

// AntigravityAICodeExperienceWithSelection resolves an optional per-model AICode
// experience ID with priority: explicit auth attribute/metadata overrides >
// dynamic catalog selection.AICodeExperience. Unmapped models return "" so
// requests without GOOGLE_ONE_AI credits preserve their requested model name.
func AntigravityAICodeExperienceWithSelection(auth *cliproxyauth.Auth, selection cliproxyauth.AntigravityModelSelection) string {
	if exp := AntigravityAICodeExperience(auth, selection.ID); exp != "" {
		return exp
	}
	return strings.TrimSpace(selection.AICodeExperience)
}

// AntigravityAICodeExperience resolves an optional AICode experience ID from
// credential attributes, metadata, or a per-model experience mapping.
func AntigravityAICodeExperience(auth *cliproxyauth.Auth, modelID string) string {
	if auth == nil {
		return ""
	}
	if exp := antigravityAuthAttrString(auth, "aicode_experience"); exp != "" {
		return exp
	}
	if auth.Metadata != nil {
		if exp := antigravityAuthMetaString(auth, "aicode_experience"); exp != "" {
			return exp
		}
		normModel := strings.ToLower(strings.TrimSpace(modelID))
		if normModel != "" {
			switch mapping := auth.Metadata["aicode_model_experiences"].(type) {
			case map[string]string:
				if exp := strings.TrimSpace(mapping[normModel]); exp != "" {
					return exp
				}
			case map[string]any:
				if raw, ok := mapping[normModel].(string); ok {
					if exp := strings.TrimSpace(raw); exp != "" {
						return exp
					}
				}
			}
		}
	}
	return ""
}

// AntigravityCredentialScopeDigest hashes credential material into a short
// non-reversible prefix+hex scope identifier suitable for cache keys.
func AntigravityCredentialScopeDigest(prefix, secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return prefix + hex.EncodeToString(digest[:8])
}

// AntigravityAICodeCacheKey derives a credential-isolated cache key incorporating
// auth identity, a mandatory verified credential binding (refresh_token digest,
// signature grant scope, or full access-token SHA-256 including nested
// token.access_token), and RegistrationEpoch. Credentials without any binding
// secret or digest return "" (uncacheable) rather than falling back to bare
// auth identity.
func AntigravityAICodeCacheKey(auth *cliproxyauth.Auth, sigGrantIdentity string) string {
	if auth == nil {
		return ""
	}
	bindingScope := ""
	refresh := cliproxyauth.AntigravityRefreshGrant(auth)
	if refresh != "" {
		bindingScope = AntigravityCredentialScopeDigest("refresh:", refresh)
	} else if sigGrant := strings.TrimSpace(sigGrantIdentity); sigGrant != "" {
		bindingScope = "grant:" + sigGrant
	} else if accessSHA256 := strings.TrimSpace(cliproxyauth.AccessTokenSHA256(auth)); accessSHA256 != "" {
		bindingScope = "access_sha256:" + accessSHA256
	}
	if bindingScope == "" {
		return ""
	}
	identity := ""
	if id := strings.TrimSpace(auth.ID); id != "" {
		identity = "id:" + id
	} else if idx := strings.TrimSpace(auth.Index); idx != "" {
		identity = "index:" + idx
	} else if path := antigravityAuthAttrString(auth, cliproxyauth.AttributePath); path != "" {
		identity = "path:" + path
	} else if source := antigravityAuthAttrString(auth, cliproxyauth.AttributeSource); source != "" {
		identity = "source:" + source
	}
	if identity == "" {
		identity = "anon"
	}
	key := fmt.Sprintf("%s|%s|epoch:%d", identity, bindingScope, auth.RegistrationEpoch)
	// Tokens, scope cooldowns and exchange guards recorded for one token scope
	// must not gate another: a credential switched to Business AICode needs
	// cloud-platform, and a denial of the AICode scope says nothing about it.
	if _, business := ResolveAntigravityAICodeBaseURLForAuth(os.Getenv("AICODE_ENDPOINT_URL"), auth); business {
		key = antigravity.AICodeTokenFlightKey(key, antigravity.AICodeTokenScope(true))
	}
	return key
}

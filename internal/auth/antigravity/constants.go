// Package antigravity provides OAuth2 authentication functionality for the Antigravity provider.
package antigravity

import "time"

// OAuth client credentials and configuration
const (
	ClientID     = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	ClientSecret = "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"
	CallbackPort = 51121
)

// AICodeScope is the OAuth scope required for downscoped aicode.googleapis.com tokens.
const AICodeScope = "https://www.googleapis.com/auth/aicode"

// AICodeScopeMissingCooldown is the exact 1-hour (3600s) cooldown applied when
// an OAuth /token exchange rejects auth/aicode or returns a non-exact scope,
// matching Antigravity Hub 2.36.0 (CL 1031268331).
const AICodeScopeMissingCooldown = 1 * time.Hour

// Scopes defines the OAuth scopes required for Antigravity authentication
var Scopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	AICodeScope,
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}

// OAuth2 endpoints for Google authentication
const (
	TokenEndpoint    = "https://oauth2.googleapis.com/token"
	AuthEndpoint     = "https://accounts.google.com/o/oauth2/v2/auth"
	UserInfoEndpoint = "https://www.googleapis.com/oauth2/v2/userinfo?alt=json"
)

// Antigravity API configuration
const (
	APIEndpoint                     = "https://cloudcode-pa.googleapis.com"
	DailyAPIEndpoint                = "https://daily-cloudcode-pa.googleapis.com"
	DailySandboxAPIEndpoint         = "https://daily-cloudcode-pa.sandbox.googleapis.com"
	APIVersion                      = "v1internal"
	AICodeAPIEndpoint               = "https://aicode.googleapis.com"
	AICodePreprodAPIEndpoint        = "https://preprod-aicode.sandbox.googleapis.com"
	AICodeAPIVersion                = "v1alpha"
	AICodeClaimBankedQuotaResetPath = "/v1alpha:claimBankedQuotaReset"
	BusinessAICodeAPIEndpoint       = "https://businessaicode.googleapis.com"
)

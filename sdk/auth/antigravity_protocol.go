package auth

import (
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

// AntigravityQuotaSummaryURLs returns the default Cloud Code quota endpoints
// in probe order. Each caller owns its list.
func AntigravityQuotaSummaryURLs() []string {
	return []string{
		antigravity.DailyAPIEndpoint + AntigravityQuotaSummaryPath,
		antigravity.DailySandboxAPIEndpoint + AntigravityQuotaSummaryPath,
		antigravity.APIEndpoint + AntigravityQuotaSummaryPath,
	}
}

// AntigravityRPCError retains structured upstream reasons and the original
// status string for the exact PERMISSION_DENIED fallback.
type AntigravityRPCError = antigravity.GoogleInBandRPCError

// ParseAntigravityRPCError recognizes direct, nested and array RPC envelopes.
func ParseAntigravityRPCError(body []byte) (AntigravityRPCError, bool) {
	return antigravity.ParseGoogleInBandRPCError(body)
}

// AntigravityRPCStatusCode maps HTTP and Google RPC statuses to HTTP codes.
func AntigravityRPCStatusCode(code int, status string, scopeInsufficient bool) int {
	return antigravity.MapGoogleRPCErrorToHTTPCode(code, status, scopeInsufficient)
}

// IsAntigravityAICodeScopeError distinguishes missing OAuth scope from a terminal denial.
func IsAntigravityAICodeScopeError(status int, body []byte) bool {
	rpc, found := ParseAntigravityRPCError(body)
	return ClassifyAntigravityAICodeProbe(status, rpc, found, body) == AntigravityProbeStatusScopeInsufficient
}

// IsStrictAICodeDenialReason identifies denials that must not trigger fallback.
func IsStrictAICodeDenialReason(reason string) bool {
	return antigravity.IsStrictAICodeDenialReason(reason)
}

// IsAntigravityHardBillingReason identifies a terminal credit or spending limit.
func IsAntigravityHardBillingReason(reason string) bool {
	return antigravity.IsAntigravityHardBillingReason(reason)
}

// IsAntigravityTransientNotFoundError identifies Google Cloud Code / ESF's
// generic transient 404 NOT_FOUND ("Requested entity was not found.") without
// typed ErrorInfo or denial details.
func IsAntigravityTransientNotFoundError(status int, body []byte) bool {
	return antigravity.IsAntigravityTransientNotFoundError(status, body)
}

// ShouldOmitAntigravityUserProjectHeader applies the account and host rules.
func ShouldOmitAntigravityUserProjectHeader(mode, endpoint string) bool {
	return antigravity.ShouldOmitAntigravityUserProjectHeader(mode, endpoint)
}

// ParseAntigravityInt64 accepts exact JSON numbers and numeric strings.
func ParseAntigravityInt64(value ojson.Result) (int64, bool) {
	return antigravity.ParseExactJSONInt64(value)
}

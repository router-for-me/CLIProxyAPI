package antigravity

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
)

const googleRPCErrorInfoType = "type.googleapis.com/google.rpc.ErrorInfo"

// GoogleRPCErrorInfo represents a typed upstream detail or a legacy denial.
type GoogleRPCErrorInfo struct {
	Reason   string
	Domain   string
	Metadata ojson.Result
	Untyped  bool // Denial only; no trusted domain or metadata.
}

func (info GoogleRPCErrorInfo) IsAICodeDomain() bool {
	return info.Domain == "aicode.googleapis.com"
}

// DenialPriority orders representative denial reasons without changing which
// details are terminal. Safety denials outrank ordinary credential failures,
// and a refreshable expiry never hides a different terminal detail.
func (info GoogleRPCErrorInfo) DenialPriority() int {
	var priority int
	if IsTOSViolationReason(info.Reason) {
		priority = 30
	} else {
		switch info.Reason {
		case "AI_POLICY_REQUIRED", "AI_POLICY_SOFT_BLOCK_BANNER", "AI_POLICY_SOFT_BLOCK_CLI", "VALIDATION_REQUIRED", "SECURITY_POLICY_VIOLATED",
			"ACCOUNT_SUSPENDED", "SERVICE_SUSPENDED", "USER_SUSPENDED", "USER_DISABLED", "ACCOUNT_DISABLED":
			priority = 20
		case "PROJECT_DISABLED":
			priority = 15
		case "CONSUMER_INVALID", "AUTH_FAILED", "UNAUTHENTICATED":
			priority = 5
		case "ACCESS_TOKEN_EXPIRED":
			priority = 0
		default:
			priority = 10
		}
	}
	if info.IsAICodeDomain() {
		priority++
	}
	return priority
}

// VisitGoogleRPCErrorInfo visits typed details and allowlisted legacy denial
// reasons from upstream error envelopes, never messages or unrelated detail types.
func VisitGoogleRPCErrorInfo(body []byte, visit func(GoogleRPCErrorInfo)) {
	if !ojson.ValidBytes(body) {
		return
	}
	root := ojson.ParseBytes(body)
	visitObject := func(obj ojson.Result) {
		if !obj.IsObject() {
			return
		}
		for _, path := range []string{"error.details", "response.error.details", "details"} {
			details := obj.Get(path)
			if !details.IsArray() {
				continue
			}
			for _, detail := range details.Array() {
				reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").Str))
				typ := detail.Get("@type")
				if !typ.Exists() {
					if IsStrictAICodeDenialReason(reason) {
						visit(GoogleRPCErrorInfo{Reason: reason, Untyped: true})
					}
					continue
				}
				if typ.Type != ojson.String || typ.Str != googleRPCErrorInfoType {
					continue
				}
				info := GoogleRPCErrorInfo{
					Reason:   reason,
					Domain:   detail.Get("domain").Str,
					Metadata: detail.Get("metadata"),
				}
				visit(info)
				if info.Reason != "SERVICE_SUSPENDED" && strings.TrimSpace(info.Metadata.Get("service_suspended_enforcement_id").Str) != "" {
					info.Reason = "SERVICE_SUSPENDED"
					visit(info)
				}
			}
		}
	}
	if root.IsArray() {
		for _, obj := range root.Array() {
			visitObject(obj)
		}
		return
	}
	visitObject(root)
}

// IsAntigravityHardBillingReason identifies non-retryable billing, credit,
// spend-cap or tier-quota reasons, not project or access policy denials.
func IsAntigravityHardBillingReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MONETIZATION_DENIED",
		"USER_SPEND_CAP_EXCEEDED",
		"USER_SPEND_CAP_EXHAUSTED",
		"PREPAID_BALANCE_EXCEEDED",
		"PREPAID_BALANCE_EXHAUSTED",
		"PROJECT_SPEND_CAP_EXCEEDED",
		"PROJECT_SPEND_CAP_EXHAUSTED",
		"INSUFFICIENT_CREDITS",
		"INSUFFICIENT_G1_CREDITS_BALANCE",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		"CREDITS_EXHAUSTED",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED":
		return true
	default:
		return false
	}
}

// GoogleRPCErrorInfoSummary retains every strict reason while selecting the
// canonical AICode detail for scope and location metadata when one is present.
type GoogleRPCErrorInfoSummary struct {
	HasUntypedDenial    bool
	PolicyApprovalID    string
	HasErrorInfo        bool
	Reasons             []string
	StrictDenialReason  string
	ScopeInsufficient   bool
	LocationNotEligible bool
	DetectedLocation    string
}

func SummarizeGoogleRPCErrorInfo(body []byte) GoogleRPCErrorInfoSummary {
	var out GoogleRPCErrorInfoSummary
	hasAICodeDomain := false
	bestDenialPriority := -1
	VisitGoogleRPCErrorInfo(body, func(info GoogleRPCErrorInfo) {
		if IsStrictAICodeDenialReason(info.Reason) && info.DenialPriority() > bestDenialPriority {
			out.StrictDenialReason = strings.Clone(info.Reason)
			bestDenialPriority = info.DenialPriority()
		}
		if info.Untyped {
			out.HasUntypedDenial = true
			return
		}
		out.HasErrorInfo = true
		if info.Reason == "AI_POLICY_REQUIRED" && out.PolicyApprovalID == "" {
			out.PolicyApprovalID = strings.TrimSpace(info.Metadata.Get("pa_id").Str)
			if out.PolicyApprovalID == "" {
				out.PolicyApprovalID = strings.TrimSpace(info.Metadata.Get("paId").Str)
			}
		}
		if info.Reason != "" {
			out.Reasons = append(out.Reasons, strings.Clone(info.Reason))
		}
		if info.IsAICodeDomain() && !hasAICodeDomain {
			hasAICodeDomain = true
			out.ScopeInsufficient, out.LocationNotEligible, out.DetectedLocation = false, false, ""
		}
		if hasAICodeDomain && !info.IsAICodeDomain() {
			return
		}
		switch info.Reason {
		case "ACCESS_TOKEN_SCOPE_INSUFFICIENT", "INVALID_SCOPE":
			out.ScopeInsufficient = true
		case "LOCATION_NOT_ELIGIBLE":
			out.LocationNotEligible = true
			if out.DetectedLocation == "" {
				out.DetectedLocation = strings.Clone(strings.TrimSpace(info.Metadata.Get("detected_location").Str))
				if out.DetectedLocation == "" {
					out.DetectedLocation = strings.Clone(strings.TrimSpace(info.Metadata.Get("detectedLocation").Str))
				}
			}
		}
	})
	if out.StrictDenialReason != "" {
		out.ScopeInsufficient, out.LocationNotEligible, out.DetectedLocation = false, false, ""
	}
	return out
}

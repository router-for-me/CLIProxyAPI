package antigravity

import (
	"bytes"
	"net/http"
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

func isAntigravityTransientNotFoundMessage(msg string) bool {
	trimmed := strings.TrimSpace(msg)
	trimmed = strings.TrimSuffix(trimmed, ".")
	return strings.EqualFold(trimmed, "Requested entity was not found")
}

func hasDisqualifyingNotFoundDetails(details ojson.Result) bool {
	if !details.IsArray() {
		return false
	}
	for _, detail := range details.Array() {
		if !detail.IsObject() {
			continue
		}
		if reasonNode := detail.Get("reason"); reasonNode.Type == ojson.String && strings.TrimSpace(reasonNode.Str) != "" {
			return true
		}
	}
	return false
}

func hasDisqualifyingNotFoundSubErrors(errorsNode ojson.Result) bool {
	if !errorsNode.IsArray() {
		return false
	}
	for _, entry := range errorsNode.Array() {
		if !entry.IsObject() {
			continue
		}
		if reasonNode := entry.Get("reason"); reasonNode.Type == ojson.String {
			reason := strings.TrimSpace(reasonNode.Str)
			if reason != "" && !strings.EqualFold(reason, "notFound") {
				return true
			}
		}
		if msgNode := entry.Get("message"); msgNode.Type == ojson.String {
			msg := strings.TrimSpace(msgNode.Str)
			if msg != "" && !isAntigravityTransientNotFoundMessage(msg) {
				return true
			}
		}
	}
	return false
}

func hasNonEmptyJSONField(node ojson.Result) bool {
	if !node.Exists() || node.Type == ojson.Null {
		return false
	}
	if node.Type == ojson.String {
		return strings.TrimSpace(node.Str) != ""
	}
	return true
}

func inspectAntigravityNotFoundRPCEnvelope(body []byte) (hasValidNotFoundCode bool, rejected bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return false, true
	}
	var (
		foundErrorObj bool
		validCode     bool
	)
	checkErrorNode := func(errNode ojson.Result) bool {
		if !errNode.Exists() || !errNode.IsObject() || !HasNonEmptyGoogleRPCErrorFields(errNode) {
			return false
		}
		if hasDisqualifyingNotFoundDetails(errNode.Get("details")) {
			return true
		}
		if hasDisqualifyingNotFoundSubErrors(errNode.Get("errors")) {
			return true
		}
		if hasNonEmptyJSONField(errNode.Get("type")) {
			return true
		}
		if msgNode := errNode.Get("message"); msgNode.Type == ojson.String {
			msg := strings.TrimSpace(msgNode.Str)
			if msg != "" && !isAntigravityTransientNotFoundMessage(msg) {
				return true
			}
		}
		if statusNode := errNode.Get("status"); statusNode.Exists() && statusNode.Type != ojson.Null {
			switch statusNode.Type {
			case ojson.String:
				st := strings.TrimSpace(statusNode.Str)
				if st != "" && !strings.EqualFold(st, "NOT_FOUND") {
					return true
				}
			default:
				return true
			}
		}
		foundErrorObj = true
		codeNode := errNode.Get("code")
		if !codeNode.Exists() || codeNode.Type == ojson.Null {
			return false
		}
		if n, okNum := ParseExactJSONInt64(codeNode); okNum {
			if n == 5 || n == http.StatusNotFound {
				validCode = true
				return false
			}
			return true
		}
		if codeNode.Type == ojson.String {
			cs := strings.ToUpper(strings.TrimSpace(codeNode.Str))
			if cs == "" {
				return false
			}
			if cs == "NOT_FOUND" {
				validCode = true
				return false
			}
			return true
		}
		return true
	}
	checkObj := func(obj ojson.Result) bool {
		if !obj.IsObject() {
			return false
		}
		if hasNonEmptyJSONField(obj.Get("type")) {
			return true
		}
		if hasDisqualifyingNotFoundDetails(obj.Get("details")) {
			return true
		}
		if checkErrorNode(obj.Get("error")) {
			return true
		}
		if respNode := obj.Get("response"); respNode.Exists() && respNode.IsObject() {
			if hasNonEmptyJSONField(respNode.Get("type")) {
				return true
			}
			if hasDisqualifyingNotFoundDetails(respNode.Get("details")) {
				return true
			}
			if checkErrorNode(respNode.Get("error")) {
				return true
			}
		}
		return false
	}
	root := ojson.ParseBytes(trimmed)
	if root.IsArray() {
		for _, item := range root.Array() {
			if checkObj(item) {
				return false, true
			}
		}
		return validCode, !foundErrorObj
	}
	if checkObj(root) {
		return false, true
	}
	return validCode, !foundErrorObj
}

// IsAntigravityTransientNotFoundError reports whether an upstream error
// represents Google Cloud Code / ESF's generic transient 404 NOT_FOUND
// ("Requested entity was not found.") without typed ErrorInfo, explicit
// error.type metadata, or denial details. Explicit model-not-found messages,
// policy/denial details, and non-404 status codes return false.
func IsAntigravityTransientNotFoundError(statusCode int, body []byte) bool {
	if statusCode != 0 && statusCode != http.StatusNotFound {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	rpc, okRPC := ParseGoogleInBandRPCError(trimmed)
	if !okRPC {
		return false
	}
	if rpc.HasErrorInfo || rpc.HasStrictDenial || rpc.HasUntypedDenial {
		return false
	}
	if !isAntigravityTransientNotFoundMessage(rpc.Message) {
		return false
	}
	if rpc.Code != 0 && rpc.Code != 5 && rpc.Code != http.StatusNotFound {
		return false
	}
	if rpc.Status != "" && !strings.EqualFold(rpc.Status, "NOT_FOUND") {
		return false
	}
	validCode, rejected := inspectAntigravityNotFoundRPCEnvelope(trimmed)
	if rejected {
		return false
	}
	if statusCode == 0 {
		return validCode || rpc.Code == 5 || rpc.Code == http.StatusNotFound || strings.EqualFold(rpc.Status, "NOT_FOUND")
	}
	return true
}

package helps

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	log "github.com/sirupsen/logrus"
)

const (
	// AntigravityMaxTPURetries caps same-auth pre-first-byte micro-retries for
	// transient TPU/Uniserve serving glitches.
	AntigravityMaxTPURetries = 3
	// AntigravityInitialTPURetryBackoff is the initial exponential backoff delay
	// (100ms, 200ms, 400ms) for same-auth TPU micro-retries.
	AntigravityInitialTPURetryBackoff = 100 * time.Millisecond
	// AntigravityRetryDelayCeiling is the maximum server-supplied retry delay
	// (240s / 4 minutes) allowed for same-auth retries, matching Hub 2.36.0
	// transports.applyRetryDelay.
	AntigravityRetryDelayCeiling = 240 * time.Second
)

// All 15 Hub 2.36.0 (CL 1031268331) transient TPU/Uniserve serving error
// markers stored in lowercase for case-insensitive matching.
var antigravityTPURetryableMarkers = [...]string{
	"prefill_queue_overloaded",
	"overloaded prefill queue",
	"prefill_queue_preempted",
	"overloaded local recovery queue",
	"overloaded_too_many_retries_per_request",
	"overloaded_too_many_retries_per_stub",
	"thread is cancelled before we get prefill results",
	"pony address resolution failed",
	"decode_preempted",
	"preempted out of decode queue",
	"tpu device returned error",
	"tpu_execute_error",
	"throttled_task_limit",
	"incomplete envelope: unexpected eof",
	"model unreachable due to incomplete envelope: unexpected eof",
}

// All 6 Hub 2.36.0 transports.IsPlainText502Error substrings (lowercase).
var antigravityPlainText502Markers = [...]string{
	"502 bad gateway",
	"502: bad gateway",
	"http 502",
	"status 502",
	"code 502)",
	"code: 502",
}

// Combined 4 Hub 2.36.0 IsHardQuotaExhaustedMessage substrings (with "daily"
// matched via standalone-word checks so hostnames like
// daily-cloudcode-pa.googleapis.com never false-positive) and 12
// isGeminiAPIQuotaError billing/quota markers (lowercase; "individual quota
// reached" appears in both sets).
var antigravityHardQuotaMessageMarkers = [...]string{
	"per day",
	"billing account",
	"individual quota reached",
	"generate_content_tokens_per_model_per_user",
	"https://one.google.com/ai",
	"https://aistudio.google.com/docs/billing#project-spend-caps",
	"https://aistudio.google.com/docs/billing#tier-spend-caps",
	"https://aistudio.google.com/docs/billing#prepay",
	"https://ai.google.dev/gemini-api/docs/billing#project-spend-caps",
	"https://ai.google.dev/gemini-api/docs/billing#tier-spend-caps",
	"https://ai.google.dev/gemini-api/docs/billing#prepay",
	"https://ai.studio/spend",
	"https://ai.studio/billing",
	"https://ai.studio/projects",
}

// UnwrapGoogleRPCErrorObjectBytes unwraps single-element JSON array wrappers
// (e.g. [{"error": {...}}]) frequently returned by Google streaming RPC
// endpoints so callers can query "error.*" fields uniformly. If body is not a
// JSON array whose first element is a valid JSON object, body is returned
// unchanged.
func UnwrapGoogleRPCErrorObjectBytes(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return body
	}
	first := ojson.GetBytesNoCopy(trimmed, "0")
	if !first.Exists() || !first.IsObject() || first.Raw == "" {
		return body
	}
	raw := []byte(first.Raw)
	if !ojson.ValidBytes(raw) {
		return body
	}
	return raw
}

// AntigravityTPURetryBackoff computes the exponential backoff delay
// (100ms, 200ms, 400ms) for a 0-indexed same-auth TPU micro-retry attempt,
// honoring a smaller non-negative upstream retryAfter hint when provided.
func AntigravityTPURetryBackoff(attempt int, retryAfter *time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	backoff := AntigravityInitialTPURetryBackoff << attempt
	if retryAfter != nil && *retryAfter >= 0 && *retryAfter < backoff {
		return *retryAfter
	}
	return backoff
}

// CloneAntigravityAttemptRequest builds a fresh HTTP request carrying a new
// bytes.Reader over payload and cloned headers from baseReq so same-auth
// retries never reuse an exhausted body reader or re-run payload finalization.
func CloneAntigravityAttemptRequest(ctx context.Context, baseReq *http.Request, payload []byte) (*http.Request, error) {
	cloned, errReq := http.NewRequestWithContext(ctx, baseReq.Method, baseReq.URL.String(), bytes.NewReader(payload))
	if errReq != nil {
		return nil, errReq
	}
	cloned.Header = baseReq.Header.Clone()
	cloned.Host = baseReq.Host
	return cloned, nil
}

// MapGoogleRPCStatusToHTTP maps an in-band Google RPC error code/status pair
// to an HTTP status code. Valid HTTP 4xx/5xx codes are returned as-is; canonical
// google.rpc.Code integers (1..16) and status strings (e.g. UNAVAILABLE,
// RESOURCE_EXHAUSTED, PERMISSION_DENIED) map to their standard HTTP equivalents;
// unrecognized values fall back to 502 Bad Gateway.
func MapGoogleRPCStatusToHTTP(code int, status string) int {
	if code >= http.StatusBadRequest && code <= 599 {
		return code
	}
	switch code {
	case 1: // CANCELLED
		return 499
	case 2: // UNKNOWN
		return http.StatusInternalServerError
	case 3: // INVALID_ARGUMENT
		return http.StatusBadRequest
	case 4: // DEADLINE_EXCEEDED
		return http.StatusGatewayTimeout
	case 5: // NOT_FOUND
		return http.StatusNotFound
	case 6: // ALREADY_EXISTS
		return http.StatusConflict
	case 7: // PERMISSION_DENIED
		return http.StatusForbidden
	case 8: // RESOURCE_EXHAUSTED
		return http.StatusTooManyRequests
	case 9: // FAILED_PRECONDITION
		return http.StatusBadRequest
	case 10: // ABORTED
		return http.StatusConflict
	case 11: // OUT_OF_RANGE
		return http.StatusBadRequest
	case 12: // UNIMPLEMENTED
		return http.StatusNotImplemented
	case 13: // INTERNAL
		return http.StatusInternalServerError
	case 14: // UNAVAILABLE
		return http.StatusServiceUnavailable
	case 15: // DATA_LOSS
		return http.StatusInternalServerError
	case 16: // UNAUTHENTICATED
		return http.StatusUnauthorized
	}
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "CANCELLED":
		return 499
	case "INVALID_ARGUMENT", "FAILED_PRECONDITION", "OUT_OF_RANGE":
		return http.StatusBadRequest
	case "UNAUTHENTICATED":
		return http.StatusUnauthorized
	case "PERMISSION_DENIED":
		return http.StatusForbidden
	case "NOT_FOUND":
		return http.StatusNotFound
	case "ALREADY_EXISTS", "ABORTED":
		return http.StatusConflict
	case "RESOURCE_EXHAUSTED":
		return http.StatusTooManyRequests
	case "UNKNOWN", "INTERNAL", "DATA_LOSS":
		return http.StatusInternalServerError
	case "UNIMPLEMENTED":
		return http.StatusNotImplemented
	case "UNAVAILABLE":
		return http.StatusServiceUnavailable
	case "DEADLINE_EXCEEDED":
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// IsAntigravityTPURetryableError reports whether body or err matches any of
// the 15 Hub 2.36.0 transient TPU/Uniserve serving errors (case-insensitive)
// that native Hub retries on the same bound credential before failing over.
func IsAntigravityTPURetryableError(body []byte, err error) bool {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		lowerErr := strings.ToLower(err.Error())
		for _, marker := range antigravityTPURetryableMarkers {
			if strings.Contains(lowerErr, marker) {
				return true
			}
		}
	}
	if len(body) > 0 {
		lowerBody := strings.ToLower(string(body))
		for _, marker := range antigravityTPURetryableMarkers {
			if strings.Contains(lowerBody, marker) {
				return true
			}
		}
	}
	return false
}

// IsAntigravityPlainText502Error reports whether body matches any of the 6
// Hub 2.36.0 plain-text HTTP 502 error substrings (case-insensitive).
func IsAntigravityPlainText502Error(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	for _, marker := range antigravityPlainText502Markers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isIncompleteEnvelopeAllowedRPCCode(codeRes ojson.Result) bool {
	if !codeRes.Exists() || codeRes.Type == ojson.Null {
		return true
	}
	switch codeRes.Type {
	case ojson.Number:
		f := codeRes.Float()
		code := int(f)
		if float64(code) != f {
			return false
		}
		return code == 2 || code == 3 || code == http.StatusBadRequest
	case ojson.String:
		cs := strings.ToUpper(strings.TrimSpace(codeRes.String()))
		return cs == "2" || cs == "3" || cs == "400" || cs == "UNKNOWN" || cs == "INVALID_ARGUMENT"
	default:
		return false
	}
}

func isIncompleteEnvelopeAllowedRPCStatus(statusRes ojson.Result) bool {
	if !statusRes.Exists() || statusRes.Type == ojson.Null {
		return true
	}
	if statusRes.Type != ojson.String {
		return false
	}
	st := strings.ToUpper(strings.TrimSpace(statusRes.String()))
	return st == "" || st == "UNKNOWN" || st == "INVALID_ARGUMENT"
}

// IsAntigravityIncompleteEnvelopeUnexpectedEOF reports whether an upstream
// error with statusCode 0 or HTTP 400 represents Google's truncated-envelope
// failure surfaced as UNKNOWN (2) or INVALID_ARGUMENT (3) (or without a JSON
// gRPC code), matching Hub 2.36.0 transports.IsIncompleteEnvelopeUnexpectedEOF.
// For valid JSON bodies it inspects only the error message field and rejects
// explicit gRPC code 0 (OK) or unrelated detail fields.
func IsAntigravityIncompleteEnvelopeUnexpectedEOF(statusCode int, body []byte) bool {
	if statusCode != 0 && statusCode != http.StatusBadRequest {
		return false
	}
	if len(body) == 0 {
		return false
	}
	unwrapped := bytes.TrimSpace(UnwrapGoogleRPCErrorObjectBytes(body))
	if len(unwrapped) == 0 {
		return false
	}
	if ojson.ValidBytes(unwrapped) {
		if unwrapped[0] != '{' {
			return false
		}
		errObj := ojson.GetBytesNoCopy(unwrapped, "error")
		if !errObj.Exists() || !errObj.IsObject() {
			errObj = ojson.GetBytesNoCopy(unwrapped, "response.error")
		}
		var msgRes, codeRes, statusRes ojson.Result
		if errObj.Exists() && errObj.IsObject() {
			msgRes = errObj.Get("message")
			codeRes = errObj.Get("code")
			statusRes = errObj.Get("status")
		} else {
			msgRes = ojson.GetBytesNoCopy(unwrapped, "message")
			codeRes = ojson.GetBytesNoCopy(unwrapped, "code")
			statusRes = ojson.GetBytesNoCopy(unwrapped, "status")
		}
		if msgRes.Type != ojson.String || !strings.Contains(strings.ToLower(msgRes.String()), "incomplete envelope: unexpected eof") {
			return false
		}
		return isIncompleteEnvelopeAllowedRPCCode(codeRes) && isIncompleteEnvelopeAllowedRPCStatus(statusRes)
	}
	return strings.Contains(strings.ToLower(string(unwrapped)), "incomplete envelope: unexpected eof")
}

// IsAntigravityHardBillingReason reports whether reason matches any of the 7
// Hub 2.36.0 non-retryable hard-billing / spend-cap ErrorInfo reasons
// (supporting both canonical *_EXCEEDED spellings and *_EXHAUSTED aliases).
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
		"CREDITS_EXHAUSTED",
		"INSUFFICIENT_G1_CREDITS_BALANCE",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
		"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED":
		return true
	default:
		return false
	}
}

// HasAntigravityHardBillingReason reports whether an object- or array-wrapped
// Google RPC error body carries a google.rpc.ErrorInfo detail whose reason is
// one of the 7 hard-billing / spend-cap codes.
func HasAntigravityHardBillingReason(body []byte) bool {
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 || !ojson.ValidBytes(unwrapped) {
		return false
	}
	for _, detailsPath := range []string{"error.details", "response.error.details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			if IsAntigravityHardBillingReason(detail.Get("reason").String()) {
				return true
			}
		}
	}
	return false
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isASCIIAlpha(b byte) bool {
	return b >= 'a' && b <= 'z'
}

// containsStandaloneDailyWord matches "daily" as a standalone word in
// lowercased text while excluding hostname/URL tokens such as
// "daily-cloudcode-pa.googleapis.com", "daily-cloudcode-pa", and
// "daily.googleapis.com".
func containsStandaloneDailyWord(lower string) bool {
	const needle = "daily"
	offset := 0
	for {
		idx := strings.Index(lower[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		validBefore := true
		if start > 0 {
			prev := lower[start-1]
			if isASCIIAlphaNum(prev) || prev == '_' || prev == '-' || prev == '.' || prev == '/' {
				validBefore = false
			}
		}
		validAfter := true
		if end < len(lower) {
			next := lower[end]
			if isASCIIAlphaNum(next) || next == '_' || next == '-' {
				validAfter = false
			} else if next == '.' && end+1 < len(lower) && isASCIIAlpha(lower[end+1]) {
				validAfter = false
			}
		}
		if validBefore && validAfter {
			return true
		}
		offset = end
	}
}

var (
	reAntigravityDailyGoogleHost = regexp.MustCompile(`(?i)[a-z0-9.-]*daily[a-z0-9.-]*\.googleapis\.com|\bdaily-cloudcode-pa\b`)
	reAntigravityDailyCamelCase  = regexp.MustCompile(`(?:^|[^A-Za-z0-9])Daily[A-Z]|[A-Za-z0-9]Daily(?:[A-Z]|$|[^a-z0-9])`)
	reAntigravityDailySnakeCase  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])daily_|_daily(?:$|[^a-z0-9])`)
)

func stripAntigravityDailyGoogleHosts(text string) string {
	if text == "" || !strings.Contains(strings.ToLower(text), "daily") {
		return text
	}
	return reAntigravityDailyGoogleHost.ReplaceAllString(text, " ")
}

// containsDailyQuotaToken matches "daily" as a standalone word, CamelCase
// segment, acronym/digit + TitleCase segment, or delimited token ("daily",
// "DailyRequestsPerUser", "APIDailyRequestsPerUser", "V1DailyRequestsPerUser",
// "perDailyLimit", "daily_limit", "daily-limit", "FreeTier-Daily",
// "DAILY_QUOTA_EXCEEDED") while rejecting substrings embedded inside unrelated
// words (such as "projects/dailymotion", "DAILYMOTION", "projects/daily123",
// or "projects/123daily") and dot-joined hostnames.
func containsDailyQuotaToken(text string) bool {
	const n = len("daily")
	for i := 0; i+n <= len(text); i++ {
		if !strings.EqualFold(text[i:i+n], "daily") {
			continue
		}
		tok := text[i : i+n]
		validBefore := true
		if i > 0 {
			prev := text[i-1]
			isPrevLower := prev >= 'a' && prev <= 'z'
			isPrevUpper := prev >= 'A' && prev <= 'Z'
			isPrevDigit := prev >= '0' && prev <= '9'
			if isPrevLower || isPrevUpper || isPrevDigit {
				isStartUpper := tok[0] >= 'A' && tok[0] <= 'Z'
				isSecondLower := tok[1] >= 'a' && tok[1] <= 'z'
				validBefore = (isPrevLower && isStartUpper) || ((isPrevUpper || isPrevDigit) && isStartUpper && isSecondLower)
			} else if prev == '.' {
				validBefore = false
			}
		}
		validAfter := true
		end := i + n
		if end < len(text) {
			next := text[end]
			isNextLower := next >= 'a' && next <= 'z'
			isNextUpper := next >= 'A' && next <= 'Z'
			isNextDigit := next >= '0' && next <= '9'
			if isNextLower || isNextUpper || isNextDigit {
				validAfter = tok[n-1] >= 'a' && tok[n-1] <= 'z' && isNextUpper
			} else if next == '.' && end+1 < len(text) {
				afterDot := text[end+1]
				if (afterDot >= 'a' && afterDot <= 'z') || (afterDot >= 'A' && afterDot <= 'Z') {
					validAfter = false
				}
			}
		}
		if validBefore && validAfter {
			return true
		}
	}
	return false
}

func matchesAntigravityStructuredQuotaMarker(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripAntigravityDailyGoogleHosts(text)
	if containsDailyQuotaToken(cleaned) {
		return true
	}
	lower := strings.ToLower(cleaned)
	for _, marker := range antigravityHardQuotaMessageMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func matchesAntigravityHardQuotaMarker(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripAntigravityDailyGoogleHosts(text)
	lower := strings.ToLower(cleaned)
	if containsStandaloneDailyWord(lower) ||
		reAntigravityDailyCamelCase.MatchString(cleaned) ||
		reAntigravityDailySnakeCase.MatchString(cleaned) {
		return true
	}
	for _, marker := range antigravityHardQuotaMessageMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// IsAntigravityHardQuotaExhaustedMessage reports whether an upstream error
// message or quota/help detail carries any of the 4 Hub 2.36.0 hard-quota
// substrings or 12 Gemini billing/quota markers. For JSON RPC bodies it
// inspects only error message, ErrorInfo reason/quota metadata, QuotaFailure,
// Help links, and LocalizedMessage fields so unrelated fields such as
// ErrorInfo.domain ("daily-cloudcode-pa.googleapis.com") cannot false-positive.
func IsAntigravityHardQuotaExhaustedMessage(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	trimmed := bytes.TrimSpace(unwrapped)
	if len(trimmed) == 0 {
		return false
	}
	if ojson.ValidBytes(trimmed) && trimmed[0] == '{' {
		for _, msgPath := range []string{"error.message", "response.error.message", "message"} {
			if msg := ojson.GetBytesNoCopy(trimmed, msgPath); msg.Type == ojson.String {
				if matchesAntigravityHardQuotaMarker(msg.String()) {
					return true
				}
			}
		}
		for _, detailsPath := range []string{"error.details", "response.error.details"} {
			details := ojson.GetBytesNoCopy(trimmed, detailsPath)
			if !details.Exists() || !details.IsArray() {
				continue
			}
			for _, detail := range details.Array() {
				detailType := strings.TrimSpace(detail.Get("@type").String())
				switch detailType {
				case "type.googleapis.com/google.rpc.ErrorInfo":
					for _, field := range []string{"reason", "metadata.quota_metric", "metadata.quota_limit"} {
						if v := detail.Get(field); v.Type == ojson.String && matchesAntigravityStructuredQuotaMarker(v.String()) {
							return true
						}
					}
					if v := detail.Get("metadata.description"); v.Type == ojson.String && matchesAntigravityHardQuotaMarker(v.String()) {
						return true
					}
				case "type.googleapis.com/google.rpc.QuotaFailure":
					if violations := detail.Get("violations"); violations.Exists() && violations.IsArray() {
						for _, v := range violations.Array() {
							for _, field := range []string{"quotaId", "quota_id", "quotaMetric", "quota_metric", "subject"} {
								if s := v.Get(field); s.Type == ojson.String && matchesAntigravityStructuredQuotaMarker(s.String()) {
									return true
								}
							}
							if s := v.Get("description"); s.Type == ojson.String && matchesAntigravityHardQuotaMarker(s.String()) {
								return true
							}
						}
					}
				case "type.googleapis.com/google.rpc.Help":
					if links := detail.Get("links"); links.Exists() && links.IsArray() {
						for _, link := range links.Array() {
							for _, field := range []string{"url", "description"} {
								if s := link.Get(field); s.Type == ojson.String && matchesAntigravityHardQuotaMarker(s.String()) {
									return true
								}
							}
						}
					}
				case "type.googleapis.com/google.rpc.LocalizedMessage":
					if s := detail.Get("message"); s.Type == ojson.String && matchesAntigravityHardQuotaMarker(s.String()) {
						return true
					}
				}
			}
		}
		return false
	}
	return matchesAntigravityHardQuotaMarker(string(trimmed))
}

// ExtractAntigravityAIPolicyRequiredID extracts trimmed metadata["pa_id"] from
// an object- or array-wrapped Google RPC error carrying a google.rpc.ErrorInfo
// detail with reason == "AI_POLICY_REQUIRED".
func ExtractAntigravityAIPolicyRequiredID(body []byte) string {
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 || !ojson.ValidBytes(unwrapped) {
		return ""
	}
	for _, detailsPath := range []string{"error.details", "response.error.details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(detail.Get("reason").String()), "AI_POLICY_REQUIRED") {
				continue
			}
			pa := detail.Get("metadata.pa_id")
			if !pa.Exists() || pa.Type == ojson.Null {
				continue
			}
			if paID := strings.TrimSpace(pa.String()); paID != "" {
				return strings.Clone(paID)
			}
		}
	}
	return ""
}

func classifyAntigravityPolicyReason(raw string) (reason string, credentialTerminal bool, requestTerminal bool) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	switch upper {
	case "ACCOUNT_SUSPENDED",
		"USER_DISABLED",
		"MONETIZATION_DENIED",
		"GEMINI_ENTERPRISE_LICENSE_NOT_VALID",
		"GEMINI_ENTERPRISE_LICENSE_REQUIRED",
		"INELIGIBLE_ACCOUNT",
		"INELIGIBLE_BYOM_DOWNGRADE",
		"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
		"BILLING_DISABLED",
		"CONSUMER_INVALID",
		"SERVICE_DISABLED",
		"API_KEY_INVALID",
		"ACCESS_TOKEN_EXPIRED",
		"PREPAID_BALANCE_EXCEEDED",
		"PREPAID_BALANCE_EXHAUSTED",
		"INSUFFICIENT_CREDITS",
		"CREDITS_EXHAUSTED",
		"FREE_TIER_LIMIT_EXCEEDED",
		"FREE_TIER_LIMIT_EXHAUSTED",
		"USER_SPEND_CAP_EXCEEDED",
		"USER_SPEND_CAP_EXHAUSTED",
		"PROJECT_SPEND_CAP_EXCEEDED",
		"PROJECT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
		"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
		"SECURITY_POLICY_VIOLATED",
		"ACCOUNT_STATE_INVALID",
		"USER_PROJECT_DENIED":
		return strings.Clone(upper), true, false
	case "UNSUPPORTED_CLIENT",
		"AI_POLICY_REQUIRED",
		"AI_POLICY_SOFT_BLOCK_BANNER",
		"AI_POLICY_SOFT_BLOCK_CLI":
		return strings.Clone(upper), false, true
	case "TOS_VIOLATION":
		return "TOS_VIOLATION", true, true
	default:
		return "", false, false
	}
}

// ParseAntigravityPolicyError classifies Antigravity billing, license,
// eligibility, client-support, and AI-policy ErrorInfo reasons into:
//   - credentialTerminal: cool/disable this credential immediately without
//     spinning same-auth retries
//   - requestTerminal: terminate the request immediately without fanning out
//     across healthy sibling credentials in the conductor
//
// TOS_VIOLATION is classified as both credentialTerminal and requestTerminal.
func ParseAntigravityPolicyError(body []byte) (reason string, credentialTerminal bool, requestTerminal bool) {
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 || !ojson.ValidBytes(unwrapped) {
		return "", false, false
	}
	for _, detailsPath := range []string{"error.details", "response.error.details", "details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			detailType := strings.TrimSpace(detail.Get("@type").String())
			if detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			if matchedReason, credTerm, reqTerm := classifyAntigravityPolicyReason(detail.Get("reason").String()); matchedReason != "" {
				if matchedReason == "TOS_VIOLATION" {
					return matchedReason, credTerm, reqTerm
				}
				if reason == "" || (reqTerm && !requestTerminal) {
					reason = matchedReason
				}
				credentialTerminal = credentialTerminal || credTerm
				requestTerminal = requestTerminal || reqTerm
			}
		}
	}
	return reason, credentialTerminal, requestTerminal
}

func safetySignalHasViolativeVerdict(node ojson.Result) bool {
	if !node.Exists() || node.Type == ojson.Null {
		return false
	}
	if node.Type == ojson.String {
		return strings.EqualFold(strings.TrimSpace(node.String()), "VIOLATIVE")
	}
	if node.Type == ojson.Number {
		return node.Num == 2
	}
	if node.IsObject() {
		if safetySignalHasViolativeVerdict(node.Get("verdict")) {
			return true
		}
		for _, key := range []string{"results", "verdicts"} {
			if child := node.Get(key); child.Exists() && safetySignalHasViolativeVerdict(child) {
				return true
			}
		}
		return false
	}
	if node.IsArray() {
		matched := false
		node.ForEach(func(_, item ojson.Result) bool {
			if safetySignalHasViolativeVerdict(item) {
				matched = true
				return false
			}
			return true
		})
		return matched
	}
	return false
}

// HasAntigravityStrictDenialErrorInfo inspects all structured ErrorInfo details
// (across object-wrapped, array-wrapped, response-wrapped, and flat details
// envelopes) and reports whether any detail carries a strict denial reason
// (TOS_VIOLATION, AI_POLICY_REQUIRED, VALIDATION_REQUIRED, or terminal
// account/billing/policy denials) that must stop immediately and never fall
// back to v1internal or trigger scope cooldown.
func HasAntigravityStrictDenialErrorInfo(body []byte) (string, bool) {
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 || !ojson.ValidBytes(unwrapped) {
		return "", false
	}
	matched := ""
	for _, detailsPath := range []string{"error.details", "response.error.details", "details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			detailType := strings.TrimSpace(detail.Get("@type").String())
			if detailType != "" && detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
			if reason == "" || !antigravity.IsStrictAICodeDenialReason(reason) {
				continue
			}
			if reason == "TOS_VIOLATION" {
				return "TOS_VIOLATION", true
			}
			if matched == "" {
				matched = strings.Clone(reason)
			}
		}
	}
	return matched, matched != ""
}

// IsAICodeInsufficientScopeError reports whether an HTTP status and response
// body indicate missing https://www.googleapis.com/auth/aicode authorization
// (either an OAuth /token invalid_scope error or an upstream 400/403
// ACCESS_TOKEN_SCOPE_INSUFFICIENT Google RPC error, including array-wrapped
// streaming RPC error payloads). Structured strict denials (such as
// TOS_VIOLATION, AI_POLICY_REQUIRED, or VALIDATION_REQUIRED) always take
// precedence and return false even if error.message mentions scope text.
func IsAICodeInsufficientScopeError(statusCode int, body []byte) bool {
	if statusCode != 0 && statusCode != http.StatusBadRequest && statusCode != http.StatusForbidden {
		return false
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 {
		return false
	}
	allowOAuthInvalidScope := statusCode == 0 || statusCode == http.StatusBadRequest
	allowUnstructuredScopeText := statusCode == 0 || statusCode == http.StatusForbidden
	if ojson.ValidBytes(unwrapped) {
		if _, hasStrict := HasAntigravityStrictDenialErrorInfo(unwrapped); hasStrict {
			return false
		}
		if allowOAuthInvalidScope {
			if errField := ojson.GetBytesNoCopy(unwrapped, "error"); errField.Type == ojson.String {
				if strings.EqualFold(strings.TrimSpace(errField.String()), "invalid_scope") {
					return true
				}
			}
		}
		errObj := ojson.GetBytesNoCopy(unwrapped, "error")
		if !errObj.Exists() || !errObj.IsObject() {
			errObj = ojson.GetBytesNoCopy(unwrapped, "response.error")
		}
		isStructuredRPCError := errObj.Exists() && errObj.IsObject()
		if !isStructuredRPCError {
			if topDetails := ojson.GetBytesNoCopy(unwrapped, "details"); topDetails.Exists() && topDetails.IsArray() {
				isStructuredRPCError = true
			}
		}
		hasErrorInfo := false
		for _, detailsPath := range []string{"error.details", "response.error.details", "details"} {
			details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
			if !details.Exists() || !details.IsArray() {
				continue
			}
			for _, detail := range details.Array() {
				detailType := strings.TrimSpace(detail.Get("@type").String())
				if detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
					continue
				}
				hasErrorInfo = true
				reason := strings.TrimSpace(detail.Get("reason").String())
				if strings.EqualFold(reason, "ACCESS_TOKEN_SCOPE_INSUFFICIENT") || strings.EqualFold(reason, "INVALID_SCOPE") {
					return true
				}
			}
		}
		if hasErrorInfo {
			return false
		}
		if isStructuredRPCError {
			if !allowUnstructuredScopeText {
				return false
			}
			for _, fieldPath := range []string{"error.message", "response.error.message", "message", "error.status", "response.error.status", "status"} {
				if field := ojson.GetBytesNoCopy(unwrapped, fieldPath); field.Type == ojson.String {
					if strings.Contains(strings.ToUpper(field.String()), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") {
						return true
					}
				}
			}
			return false
		}
		if !allowUnstructuredScopeText {
			return false
		}
	}
	if !allowUnstructuredScopeText {
		return false
	}
	return strings.Contains(strings.ToUpper(string(unwrapped)), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")
}

// ParseAntigravityLocationNotEligible detects an HTTP 403 (or HTTP 200 in-band
// gRPC 7/403/PERMISSION_DENIED) LOCATION_NOT_ELIGIBLE Google RPC error
// (object-wrapped, array-wrapped, response-wrapped, or flat details) and
// extracts metadata.detected_location when present. Strict structured denials
// always take precedence and return false.
func ParseAntigravityLocationNotEligible(statusCode int, body []byte) (string, bool) {
	if statusCode != 0 && statusCode != http.StatusForbidden {
		return "", false
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 || !ojson.ValidBytes(unwrapped) {
		return "", false
	}
	if _, hasStrict := HasAntigravityStrictDenialErrorInfo(unwrapped); hasStrict {
		return "", false
	}
	if statusCode == 0 {
		errObj := ojson.GetBytesNoCopy(unwrapped, "error")
		if !errObj.Exists() || !errObj.IsObject() {
			errObj = ojson.GetBytesNoCopy(unwrapped, "response.error")
		}
		if !errObj.Exists() || !errObj.IsObject() {
			return "", false
		}
		rpcCode, hasCode := antigravity.ParseExactJSONInt64(errObj.Get("code"))
		rpcStatus := strings.TrimSpace(errObj.Get("status").String())
		if !(hasCode && (rpcCode == http.StatusForbidden || rpcCode == 7)) && !strings.EqualFold(rpcStatus, "PERMISSION_DENIED") {
			return "", false
		}
	}
	for _, detailsPath := range []string{"error.details", "response.error.details", "details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			detailType := strings.TrimSpace(detail.Get("@type").String())
			if detailType != "" && detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(detail.Get("reason").String()), "LOCATION_NOT_ELIGIBLE") {
				return strings.Clone(strings.TrimSpace(detail.Get("metadata.detected_location").String())), true
			}
		}
	}
	return "", false
}

// IsAntigravityBackendPermissionDenied strictly enforces Hub 2.36.0's 06 §19.3
// backend 403 PERMISSION_DENIED classification for seamless v1internal fallback:
//   - Actual wire HTTP status MUST equal 403 Forbidden (never HTTP 200 in-band)
//   - The unwrapped JSON error object MUST explicitly declare status == "PERMISSION_DENIED"
//     with exact raw string equality (no whitespace trimming or case folding)
//   - Zero type.googleapis.com/google.rpc.ErrorInfo details may be present
//   - The error must not be an ACCESS_TOKEN_SCOPE_INSUFFICIENT scope error
//     (ignoring non-ErrorInfo detail payloads such as DebugInfo.detail)
func IsAntigravityBackendPermissionDenied(statusCode int, body []byte) bool {
	if statusCode != http.StatusForbidden {
		return false
	}
	if IsAICodeInsufficientScopeError(statusCode, body) {
		return false
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 || !ojson.ValidBytes(unwrapped) {
		return false
	}
	if _, hasStrict := HasAntigravityStrictDenialErrorInfo(unwrapped); hasStrict {
		return false
	}
	errObj := ojson.GetBytesNoCopy(unwrapped, "error")
	if !errObj.Exists() || !errObj.IsObject() {
		errObj = ojson.GetBytesNoCopy(unwrapped, "response.error")
	}
	if !errObj.Exists() || !errObj.IsObject() {
		return false
	}
	statusNode := errObj.Get("status")
	if !statusNode.Exists() || statusNode.Type != ojson.String || statusNode.Str != "PERMISSION_DENIED" {
		return false
	}
	details := errObj.Get("details")
	if details.Exists() && details.IsArray() {
		for _, detail := range details.Array() {
			if strings.TrimSpace(detail.Get("@type").String()) == "type.googleapis.com/google.rpc.ErrorInfo" {
				return false
			}
		}
	}
	return true
}

// ObserveAntigravitySafetySignals performs a read-only check on response
// metadata.safetySignals / safety_signals (both top-level and response-wrapped)
// and logs a Warn entry at most once per category whenever sybillVerdicts,
// introspectionVerdicts, or embeddingVerdicts reports VIOLATIVE.
// The payload slice is never mutated.
func ObserveAntigravitySafetySignals(authID string, payload []byte) {
	if len(payload) == 0 || (!bytes.Contains(payload, []byte("safetySignals")) && !bytes.Contains(payload, []byte("safety_signals"))) {
		return
	}
	loggedSybill := false
	loggedIntrospection := false
	loggedEmbedding := false
	id := strings.TrimSpace(authID)
	for _, basePath := range []string{
		"metadata.safetySignals",
		"response.metadata.safetySignals",
		"metadata.safety_signals",
		"response.metadata.safety_signals",
	} {
		signals := ojson.GetBytesNoCopy(payload, basePath)
		if !signals.Exists() || !signals.IsObject() {
			continue
		}
		if !loggedSybill && (safetySignalHasViolativeVerdict(signals.Get("sybillVerdicts")) || safetySignalHasViolativeVerdict(signals.Get("sybill_verdicts"))) {
			log.WithFields(log.Fields{
				"signal":  "sybillVerdicts",
				"verdict": "VIOLATIVE",
				"auth_id": id,
			}).Warnf("antigravity executor: safetySignals sybillVerdicts=VIOLATIVE auth=%s", id)
			loggedSybill = true
		}
		if !loggedIntrospection && (safetySignalHasViolativeVerdict(signals.Get("introspectionVerdicts")) || safetySignalHasViolativeVerdict(signals.Get("introspection_verdicts"))) {
			log.WithFields(log.Fields{
				"signal":  "introspectionVerdicts",
				"verdict": "VIOLATIVE",
				"auth_id": id,
			}).Warnf("antigravity executor: safetySignals introspectionVerdicts=VIOLATIVE auth=%s", id)
			loggedIntrospection = true
		}
		if !loggedEmbedding && (safetySignalHasViolativeVerdict(signals.Get("embeddingVerdicts")) || safetySignalHasViolativeVerdict(signals.Get("embedding_verdicts"))) {
			log.WithFields(log.Fields{
				"signal":  "embeddingVerdicts",
				"verdict": "VIOLATIVE",
				"auth_id": id,
			}).Warnf("antigravity executor: safetySignals embeddingVerdicts=VIOLATIVE auth=%s", id)
			loggedEmbedding = true
		}
	}
}

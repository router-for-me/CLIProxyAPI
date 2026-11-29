package helps

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

const (
	// AntigravityMaxTPURetries caps same-auth pre-first-byte micro-retries for
	// transient TPU/Uniserve serving glitches.
	AntigravityMaxTPURetries = 3
	// AntigravityInitialTPURetryBackoff is the initial exponential backoff delay
	// (100ms, 200ms, 400ms) for same-auth TPU micro-retries.
	AntigravityInitialTPURetryBackoff = 100 * time.Millisecond
)

var antigravityTPURetryableMarkers = [...]string{
	"PREFILL_QUEUE_OVERLOADED",
	"Overloaded prefill queue",
	"PREFILL_QUEUE_PREEMPTED",
	"Overloaded local recovery queue",
	"OVERLOADED_TOO_MANY_RETRIES_PER_REQUEST",
	"OVERLOADED_TOO_MANY_RETRIES_PER_STUB",
	"Thread is cancelled before we get prefill results",
	"Pony address resolution failed",
	"DECODE_PREEMPTED",
	"Preempted out of decode queue",
	"TPU device returned error",
	"TPU_EXECUTE_ERROR",
	"THROTTLED_TASK_LIMIT",
	"incomplete envelope: unexpected EOF",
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
// the 14 verbatim transient TPU/Uniserve serving errors that native Hub
// retries on the same bound credential before failing over.
func IsAntigravityTPURetryableError(body []byte, err error) bool {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		errMsg := err.Error()
		for _, marker := range antigravityTPURetryableMarkers {
			if strings.Contains(errMsg, marker) {
				return true
			}
		}
	}
	if len(body) > 0 {
		bodyStr := string(body)
		for _, marker := range antigravityTPURetryableMarkers {
			if strings.Contains(bodyStr, marker) {
				return true
			}
		}
	}
	return false
}

func classifyAntigravityPolicyReason(raw string) (reason string, credentialTerminal bool, requestTerminal bool) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	switch upper {
	case "MONETIZATION_DENIED",
		"GEMINI_ENTERPRISE_LICENSE_NOT_VALID",
		"GEMINI_ENTERPRISE_LICENSE_REQUIRED",
		"INELIGIBLE_ACCOUNT",
		"INELIGIBLE_BYOM_DOWNGRADE":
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
	for _, detailsPath := range []string{"error.details", "response.error.details"} {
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
				if reason == "" {
					reason, credentialTerminal, requestTerminal = matchedReason, credTerm, reqTerm
				}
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
	if node.IsObject() {
		if strings.EqualFold(strings.TrimSpace(node.Get("verdict").String()), "VIOLATIVE") {
			return true
		}
		if verdicts := node.Get("verdicts"); verdicts.Exists() {
			return safetySignalHasViolativeVerdict(verdicts)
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

// IsAICodeInsufficientScopeError reports whether an HTTP status and response
// body indicate missing https://www.googleapis.com/auth/aicode authorization
// (either an OAuth /token invalid_scope error or an upstream 400/403
// ACCESS_TOKEN_SCOPE_INSUFFICIENT Google RPC error, including array-wrapped
// streaming RPC error payloads).
func IsAICodeInsufficientScopeError(statusCode int, body []byte) bool {
	if statusCode != 0 && statusCode != http.StatusBadRequest && statusCode != http.StatusForbidden {
		return false
	}
	unwrapped := UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 {
		return false
	}
	if ojson.ValidBytes(unwrapped) {
		if errField := ojson.GetBytesNoCopy(unwrapped, "error"); errField.Type == ojson.String {
			if strings.EqualFold(strings.TrimSpace(errField.String()), "invalid_scope") {
				return true
			}
		}
		for _, detailsPath := range []string{"error.details", "response.error.details"} {
			details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
			if !details.Exists() || !details.IsArray() {
				continue
			}
			for _, detail := range details.Array() {
				if strings.EqualFold(strings.TrimSpace(detail.Get("reason").String()), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") {
					return true
				}
			}
		}
		for _, msgPath := range []string{"error.message", "response.error.message"} {
			if msg := ojson.GetBytesNoCopy(unwrapped, msgPath); msg.Type == ojson.String {
				if strings.Contains(strings.ToUpper(msg.String()), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") {
					return true
				}
			}
		}
	}
	return strings.Contains(strings.ToUpper(string(unwrapped)), "ACCESS_TOKEN_SCOPE_INSUFFICIENT")
}

// ObserveAntigravitySafetySignals performs a read-only check on response
// metadata.safetySignals (both top-level and response-wrapped) and logs a Warn
// entry whenever sybillVerdicts or introspectionVerdicts reports VIOLATIVE.
// The payload slice is never mutated.
func ObserveAntigravitySafetySignals(authID string, payload []byte) {
	if len(payload) == 0 || !bytes.Contains(payload, []byte("safetySignals")) {
		return
	}
	loggedSybill := false
	loggedIntrospection := false
	id := strings.TrimSpace(authID)
	for _, basePath := range []string{"metadata.safetySignals", "response.metadata.safetySignals"} {
		signals := ojson.GetBytesNoCopy(payload, basePath)
		if !signals.Exists() || !signals.IsObject() {
			continue
		}
		if !loggedSybill && safetySignalHasViolativeVerdict(signals.Get("sybillVerdicts")) {
			log.Warnf("antigravity executor: safetySignals sybillVerdicts=VIOLATIVE auth=%s", id)
			loggedSybill = true
		}
		if !loggedIntrospection && safetySignalHasViolativeVerdict(signals.Get("introspectionVerdicts")) {
			log.Warnf("antigravity executor: safetySignals introspectionVerdicts=VIOLATIVE auth=%s", id)
			loggedIntrospection = true
		}
	}
}

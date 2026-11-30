package executor

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MoeForge/moego/ojson"
)

// AntigravityRiskClass categorizes an upstream Antigravity response by the kind
// of risk-control signal it carries. The classes mirror the enforcement surface
// recovered from the Antigravity client: account suspension, terms-of-service
// violation, per-user/quota throttling, and Gemini content filtering. The
// distinction matters because the appropriate reaction differs sharply:
// suspension/TOS are account-state problems (rotate away / deactivate), quota is
// transient (cool down), and a content filter is a property of the *request
// content*, not the account — it must never cool or disable the credential.
type AntigravityRiskClass int

const (
	// AntigravityRiskNone means no recognized risk-control signal.
	AntigravityRiskNone AntigravityRiskClass = iota
	// AntigravityRiskTOSViolation is a terminal 403 TOS_VIOLATION.
	AntigravityRiskTOSViolation
	// AntigravityRiskSuspension is an account/service suspension enforcement.
	AntigravityRiskSuspension
	// AntigravityRiskQuota is a 429 / RESOURCE_EXHAUSTED throttle.
	AntigravityRiskQuota
	// AntigravityRiskContentFilter is a Gemini content filter on the response
	// (prohibited content, blocklist, recitation, safety). Account-neutral.
	AntigravityRiskContentFilter
)

func (c AntigravityRiskClass) String() string {
	switch c {
	case AntigravityRiskTOSViolation:
		return "tos_violation"
	case AntigravityRiskSuspension:
		return "suspension"
	case AntigravityRiskQuota:
		return "quota"
	case AntigravityRiskContentFilter:
		return "content_filter"
	default:
		return "none"
	}
}

// AccountNeutral reports whether a class describes a request/content problem
// rather than an account-state problem, and therefore must not penalize the
// credential (no cooldown, no deactivation).
func (c AntigravityRiskClass) AccountNeutral() bool {
	return c == AntigravityRiskContentFilter
}

// antigravityContentFilterFinishReasons is the set of Gemini finishReason values
// that indicate the response was filtered rather than completed normally. Values
// are compared case-insensitively against the upstream finishReason.
var antigravityContentFilterFinishReasons = map[string]struct{}{
	"PROHIBITED_CONTENT":       {},
	"BLOCKLIST":                {},
	"RECITATION":               {},
	"SAFETY":                   {},
	"SPII":                     {},
	"IMAGE_PROHIBITED_CONTENT": {},
	"IMAGE_RECITATION":         {},
	"IMAGE_SAFETY":             {},
}

// IsAntigravityContentFilterFinishReason reports whether a finishReason marks a
// content-filtered response.
func IsAntigravityContentFilterFinishReason(finishReason string) bool {
	if finishReason == "" {
		return false
	}
	_, ok := antigravityContentFilterFinishReasons[strings.ToUpper(strings.TrimSpace(finishReason))]
	return ok
}

// antigravitySuspension captures a parsed account/service suspension enforcement
// from a 403 PERMISSION_DENIED body.
type antigravitySuspension struct {
	EnforcementID string
	Reason        string
}

// antigravitySuspensionReasons are the ErrorInfo reasons that denote an account
// or service suspension (as opposed to a TOS_VIOLATION, which has its own path).
var antigravitySuspensionReasons = map[string]struct{}{
	"SERVICE_SUSPENDED": {},
	"ACCOUNT_SUSPENDED": {},
	"USER_SUSPENDED":    {},
	"ACCOUNT_DISABLED":  {},
}

// parseAntigravitySuspension extracts an account/service suspension signature
// from a Google RPC error body. It returns nil for any other shape (including
// TOS_VIOLATION, which is handled separately, and transient 429s). Detection is
// deliberately narrow: either an ErrorInfo reason in antigravitySuspensionReasons
// or the presence of the service_suspended_enforcement_id metadata key, so it
// does not misfire on ordinary permission errors.
func parseAntigravitySuspension(body []byte) *antigravitySuspension {
	if len(body) == 0 {
		return nil
	}
	code := int(ojson.GetBytesNoCopy(body, "error.code").Int())
	status := strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.status").String())
	isHTTPForbidden := code == http.StatusForbidden && strings.EqualFold(status, "PERMISSION_DENIED")
	isGRPCPermissionDenied := code == 7 && (status == "" || strings.EqualFold(status, "PERMISSION_DENIED"))
	if !isHTTPForbidden && !isGRPCPermissionDenied {
		return nil
	}
	details := ojson.GetBytesNoCopy(body, "error.details")
	if !details.Exists() || !details.IsArray() {
		return nil
	}
	for _, detail := range details.Array() {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
		meta := detail.Get("metadata")
		enforcementID := strings.TrimSpace(meta.Get("service_suspended_enforcement_id").String())
		_, reasonMatch := antigravitySuspensionReasons[reason]
		if !reasonMatch && enforcementID == "" {
			continue
		}
		return &antigravitySuspension{
			EnforcementID: strings.Clone(enforcementID),
			Reason:        strings.Clone(reason),
		}
	}
	return nil
}

// classifyAntigravityRiskSignal maps an upstream response to a risk class. body
// is the (possibly empty) error/response body; finishReason is the Gemini
// candidate finishReason when known (empty otherwise). Precedence: a 403
// enforcement body (TOS/suspension) first, then 429 quota, then a content-filter
// finishReason.
func classifyAntigravityRiskSignal(statusCode int, body []byte, finishReason string) AntigravityRiskClass {
	if statusCode == http.StatusForbidden || int(ojson.GetBytesNoCopy(body, "error.code").Int()) == http.StatusForbidden {
		if parseAntigravityTOSViolation(body) != nil {
			return AntigravityRiskTOSViolation
		}
		if parseAntigravitySuspension(body) != nil {
			return AntigravityRiskSuspension
		}
	}
	if statusCode == http.StatusTooManyRequests {
		return AntigravityRiskQuota
	}
	if IsAntigravityContentFilterFinishReason(finishReason) {
		return AntigravityRiskContentFilter
	}
	return AntigravityRiskNone
}

// antigravityRiskCounters accumulates per-credential risk-signal counts for
// observability. It is intentionally lightweight (atomic counters behind a
// sync.Map) so recording never blocks the request path.
var antigravityRiskCounters sync.Map // map[antigravityRiskCounterKey]*int64

type antigravityRiskCounterKey struct {
	authID string
	class  AntigravityRiskClass
}

// recordAntigravityRiskSignal increments the per-credential counter for class.
// It is a no-op for AntigravityRiskNone.
func recordAntigravityRiskSignal(authID string, class AntigravityRiskClass) {
	if class == AntigravityRiskNone {
		return
	}
	key := antigravityRiskCounterKey{authID: authID, class: class}
	v, _ := antigravityRiskCounters.LoadOrStore(key, new(int64))
	atomic.AddInt64(v.(*int64), 1)
}

// antigravityRiskSignalCount returns the recorded count for a credential/class.
func antigravityRiskSignalCount(authID string, class AntigravityRiskClass) int64 {
	if v, ok := antigravityRiskCounters.Load(antigravityRiskCounterKey{authID: authID, class: class}); ok {
		return atomic.LoadInt64(v.(*int64))
	}
	return 0
}

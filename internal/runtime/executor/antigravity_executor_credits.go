package executor

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

type antigravity429Category string

type antigravityCreditsCacheScope struct {
	authID string
	scope  string
}

type antigravityTransientNotFoundBackoffKey struct {
	authID string
	scope  string
	model  string
}

type antigravityTransientNotFoundBackoffEntry struct {
	windowUntil time.Time
	nextLevel   int
}

type antigravityCreditsScopeState struct {
	mu                sync.Mutex
	registrationEpoch uint64
	createdAt         time.Time
	updatedAt         time.Time
	scope             string
}

type antigravityCreditsFailureState struct {
	PermanentlyDisabled      bool
	ExplicitBalanceExhausted bool
}

type antigravity429DecisionKind string

const (
	antigravityTransientNotFoundBackoffIdleReset = 30 * time.Minute
	antigravityLoadCodeAssistMaxResponseBytes    = 1 << 20
	// antigravityRetryDelayCeiling mirrors Hub 2.36.0's 240s (4-minute) retry delay ceiling.
	antigravityRetryDelayCeiling = 240 * time.Second

	antigravity429Unknown                         antigravity429Category     = "unknown"
	antigravity429RateLimited                     antigravity429Category     = "rate_limited"
	antigravity429QuotaExhausted                  antigravity429Category     = "quota_exhausted"
	antigravity429SoftRateLimit                   antigravity429Category     = "soft_rate_limit"
	antigravity429DecisionSoftRetry               antigravity429DecisionKind = "soft_retry"
	antigravity429DecisionInstantRetrySameAuth    antigravity429DecisionKind = "instant_retry_same_auth"
	antigravity429DecisionShortCooldownSwitchAuth antigravity429DecisionKind = "short_cooldown_switch_auth"
	antigravity429DecisionFullQuotaExhausted      antigravity429DecisionKind = "full_quota_exhausted"
	antigravity429DecisionPolicyDenied            antigravity429DecisionKind = "policy_denied"
)

type antigravity429Decision struct {
	kind       antigravity429DecisionKind
	retryAfter *time.Duration
	reason     string
}

var (
	randSource                          = rand.New(rand.NewSource(time.Now().UnixNano()))
	randSourceMutex                     sync.Mutex
	antigravityCreditsFailureByAuth     sync.Map
	antigravityShortCooldownByAuth      sync.Map
	antigravityCreditsBalanceByAuth     sync.Map // credential-scoped auth key → antigravityCreditsBalance
	antigravityCreditsCurrentScope      sync.Map
	antigravityCreditsHintRefreshByID   sync.Map // credential-scoped refresh key → *antigravityCreditsHintRefreshState
	antigravityCreditsRefreshRegistries sync.Map // auth.ID → *antigravityCreditsRefreshRegistry
	antigravityRefreshGroup             singleflight.Group
	antigravityQuotaExhaustedKeywords   = []string{
		"quota_exhausted",
		"quota exhausted",
		"quota_endpoint_exhausted",
		"quota_product_exhausted",
		"quota_recipe_exhausted",
		"gemini_enterprise_user_quota_exhausted",
		"per day",
		"daily",
		"billing account",
		"individual quota reached",
	}
	antigravityClearedCreditsBalancePayload   = []byte("null")
	antigravityCreditsBalanceWriteSeq         atomic.Uint64
	antigravityCreditsBalanceWritePrefix      = newAntigravityCreditsBalanceWritePrefix()
	antigravityTPURetrySleep                  = defaultAntigravityTPURetrySleep
	antigravityTransientNotFoundBackoffByAuth sync.Map
	antigravityTransientNotFoundLastPruneUnix atomic.Int64
	antigravityTransientNotFoundNow           = time.Now
	antigravityTransientNotFoundBackoffSteps  = [...]time.Duration{
		30 * time.Second,
		1 * time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		15 * time.Minute,
		1 * time.Hour,
		12 * time.Hour,
	}
)

func defaultAntigravityTPURetrySleep(ctx context.Context, d time.Duration) error {
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return errCtx
		}
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	if ctx == nil {
		<-timer.C
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (e *AntigravityExecutor) matchRequestScopedErrorAction(ctx context.Context, auth *cliproxyauth.Auth, statusCode int, body []byte) (string, bool) {
	if statusCode <= 0 {
		return "", false
	}
	cfg := cliproxyauth.RequestScopedErrorConfigFromContext(ctx)
	if cfg == nil && e != nil {
		cfg = e.cfg
	}
	ruleAuth := auth
	if ruleAuth != nil && strings.TrimSpace(ruleAuth.Provider) == "" {
		shallow := *ruleAuth
		shallow.Provider = "antigravity"
		ruleAuth = &shallow
	}
	return cliproxyauth.MatchRequestScopedErrorAction(ruleAuth, statusErr{code: statusCode, msg: string(body)}, cfg)
}

func (e *AntigravityExecutor) matchesRequestScopedStopRule(ctx context.Context, auth *cliproxyauth.Auth, statusCode int, body []byte) bool {
	action, okAction := e.matchRequestScopedErrorAction(ctx, auth, statusCode, body)
	if !okAction {
		return false
	}
	return action == cliproxyauth.RequestScopedActionStop || action == cliproxyauth.RequestScopedActionStopAndCooldown
}

func (e *AntigravityExecutor) matchesAnyRequestScopedErrorRule(ctx context.Context, auth *cliproxyauth.Auth, statusCode int, body []byte) bool {
	_, okAction := e.matchRequestScopedErrorAction(ctx, auth, statusCode, body)
	return okAction
}

// A mismatched HTTP status must not erase a structured denial. Status-sensitive
// deactivation and appeal handling occur separately, while refreshable
// ACCESS_TOKEN_EXPIRED on HTTP 401 is excluded as non-terminal.
func parseAntigravityPolicyErrorForStatus(statusCode int, body []byte) (string, bool, bool) {
	return helps.ParseAntigravityPolicyErrorForStatus(statusCode, body)
}

func antigravityReadErrorRetryBlocked(statusCode int, headers http.Header, partialBody []byte) bool {
	if statusCode == http.StatusPaymentRequired || statusCode == http.StatusForbidden {
		return true
	}
	isNon2xx := statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices
	if isNon2xx && helps.ExceedsAntigravityRetryDelayCeiling(headers, partialBody, time.Now()) {
		return true
	}
	if isNon2xx {
		if _, credentialTerminal, requestTerminal := parseAntigravityPolicyErrorForStatus(statusCode, partialBody); credentialTerminal || requestTerminal {
			return true
		}
	}
	if statusCode == http.StatusTooManyRequests && helps.IsAntigravityHardQuotaExhaustedMessage(partialBody) {
		return true
	}
	return false
}

func hasAntigravityModelCapacityExhausted(body []byte) bool {
	unwrapped := helps.UnwrapGoogleRPCErrorObjectBytes(body)
	for _, detailsPath := range []string{"error.details", "response.error.details", "details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			detailType := strings.TrimSpace(detail.Get("@type").String())
			if detailType != "" && detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(detail.Get("reason").String()), "MODEL_CAPACITY_EXHAUSTED") {
				return true
			}
		}
	}
	return false
}

// antigravityRetryable429ErrorInfoReasons enumerates exact decoded uppercase
// google.rpc.ErrorInfo.reason values that remain retryable on HTTP 429 during
// continuation legs (MODEL_CAPACITY_EXHAUSTED plus the canonical Hub 2.36.0
// transient TPU/Uniserve serving markers). Any other non-empty ErrorInfo.reason
// is treated as a decisive non-capacity block (quota/rate-limit/billing/policy).
var antigravityRetryable429ErrorInfoReasons = map[string]struct{}{
	"MODEL_CAPACITY_EXHAUSTED":                                     {},
	"PREFILL_QUEUE_OVERLOADED":                                     {},
	"OVERLOADED PREFILL QUEUE":                                     {},
	"PREFILL_QUEUE_PREEMPTED":                                      {},
	"OVERLOADED LOCAL RECOVERY QUEUE":                              {},
	"OVERLOADED_TOO_MANY_RETRIES_PER_REQUEST":                      {},
	"OVERLOADED_TOO_MANY_RETRIES_PER_STUB":                         {},
	"THREAD IS CANCELLED BEFORE WE GET PREFILL RESULTS":            {},
	"PONY ADDRESS RESOLUTION FAILED":                               {},
	"DECODE_PREEMPTED":                                             {},
	"PREEMPTED OUT OF DECODE QUEUE":                                {},
	"TPU DEVICE RETURNED ERROR":                                    {},
	"TPU_EXECUTE_ERROR":                                            {},
	"THROTTLED_TASK_LIMIT":                                         {},
	"INCOMPLETE ENVELOPE: UNEXPECTED EOF":                          {},
	"MODEL UNREACHABLE DUE TO INCOMPLETE ENVELOPE: UNEXPECTED EOF": {},
}

func classifyAntigravity429ErrorInfoReason(reason string) (retryable bool, nonCapacityBlocked bool) {
	normalized := strings.ToUpper(strings.TrimSpace(reason))
	if normalized == "" {
		return false, false
	}
	if _, ok := antigravityRetryable429ErrorInfoReasons[normalized]; ok {
		return true, false
	}
	return false, true
}

func scanAntigravityErrorInfoDetails(payload []byte) (hasRetryable bool, hasNonCapacity bool) {
	for _, detailsPath := range []string{"error.details", "response.error.details", "details"} {
		details := ojson.GetBytesNoCopy(payload, detailsPath)
		if !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			detailType := strings.TrimSpace(detail.Get("@type").String())
			if detailType != "" && detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			reasonRes := detail.Get("reason")
			if reasonRes.Type != ojson.String {
				continue
			}
			retryable, blocked := classifyAntigravity429ErrorInfoReason(reasonRes.String())
			if blocked {
				return false, true
			}
			if retryable {
				hasRetryable = true
			}
		}
	}
	return hasRetryable, false
}

func skipPartialJSONWS(src []byte, pos int) int {
	for pos < len(src) {
		switch src[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func scanPartialJSONString(src []byte, pos int) (string, int, bool) {
	if pos >= len(src) || src[pos] != '"' {
		return "", pos, false
	}
	i := pos + 1
	for i < len(src) {
		switch src[i] {
		case '\\':
			i += 2
		case '"':
			end := i + 1
			res := ojson.ParseBytes(src[pos:end])
			if res.Type != ojson.String {
				return "", end, false
			}
			return res.String(), end, true
		default:
			i++
		}
	}
	return "", len(src), false
}

func skipPartialJSONValue(src []byte, pos int) int {
	pos = skipPartialJSONWS(src, pos)
	if pos >= len(src) {
		return pos
	}
	switch src[pos] {
	case '"':
		_, next, _ := scanPartialJSONString(src, pos)
		return next
	case '{', '[':
		depth := 0
		for pos < len(src) {
			switch src[pos] {
			case '"':
				_, next, ok := scanPartialJSONString(src, pos)
				pos = next
				if !ok {
					return len(src)
				}
			case '{', '[':
				depth++
				pos++
			case '}', ']':
				depth--
				pos++
				if depth == 0 {
					return pos
				}
			default:
				pos++
			}
		}
		return len(src)
	default:
		for pos < len(src) {
			switch src[pos] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return pos
			default:
				pos++
			}
		}
		return len(src)
	}
}

func findPartialJSONObjectField(src []byte, objStart int, targetKey string) (int, bool) {
	if objStart >= len(src) || src[objStart] != '{' {
		return 0, false
	}
	pos := objStart + 1
	for pos < len(src) {
		pos = skipPartialJSONWS(src, pos)
		if pos >= len(src) || src[pos] == '}' {
			return 0, false
		}
		if src[pos] == ',' {
			pos++
			continue
		}
		if src[pos] != '"' {
			return 0, false
		}
		key, afterKey, okKey := scanPartialJSONString(src, pos)
		if !okKey {
			return 0, false
		}
		pos = skipPartialJSONWS(src, afterKey)
		if pos >= len(src) || src[pos] != ':' {
			return 0, false
		}
		pos = skipPartialJSONWS(src, pos+1)
		if pos >= len(src) {
			return 0, false
		}
		if key == targetKey {
			return pos, true
		}
		nextPos := skipPartialJSONValue(src, pos)
		if nextPos <= pos {
			return 0, false
		}
		pos = nextPos
	}
	return 0, false
}

// classifyPartialErrorInfoObject inspects only direct-level "@type" and
// "reason" string fields of a single JSON object inside details[] (skipping
// nested values such as metadata.{...} so metadata.reason is never misread as
// ErrorInfo.reason), decoding JSON escape sequences via ojson.ParseBytes.
// When a direct "reason" string starts and is truncated before its closing
// quote (or fails string decoding), it conservatively reports hasNonCap = true
// so callers do not fall back to raw TPU substring matching.
func classifyPartialErrorInfoObject(src []byte, objStart int) (hasRetryable bool, hasNonCap bool, nextPos int) {
	if objStart >= len(src) || src[objStart] != '{' {
		return false, false, objStart
	}
	pos := objStart + 1
	var (
		hasDetailType      bool
		detailType         string
		reasons            []string
		hasTruncatedReason bool
	)
	for pos < len(src) {
		pos = skipPartialJSONWS(src, pos)
		if pos >= len(src) {
			break
		}
		if src[pos] == '}' {
			pos++
			break
		}
		if src[pos] == ',' {
			pos++
			continue
		}
		if src[pos] != '"' {
			pos = len(src)
			break
		}
		key, afterKey, okKey := scanPartialJSONString(src, pos)
		pos = afterKey
		if !okKey {
			break
		}
		pos = skipPartialJSONWS(src, pos)
		if pos >= len(src) || src[pos] != ':' {
			pos = len(src)
			break
		}
		pos = skipPartialJSONWS(src, pos+1)
		if pos >= len(src) {
			break
		}
		if (key == "@type" || key == "reason") && src[pos] == '"' {
			val, afterVal, okVal := scanPartialJSONString(src, pos)
			pos = afterVal
			if !okVal {
				if key == "reason" {
					hasTruncatedReason = true
				}
				break
			}
			if key == "@type" {
				if !hasDetailType {
					hasDetailType = true
					detailType = strings.TrimSpace(val)
				}
			} else {
				reasons = append(reasons, val)
			}
			continue
		}
		next := skipPartialJSONValue(src, pos)
		if next <= pos {
			pos = len(src)
			break
		}
		pos = next
	}
	if detailType != "" && detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
		return false, false, pos
	}
	if hasTruncatedReason {
		return false, true, pos
	}
	for _, reason := range reasons {
		retryable, blocked := classifyAntigravity429ErrorInfoReason(reason)
		if blocked {
			return false, true, pos
		}
		if retryable {
			hasRetryable = true
		}
	}
	return hasRetryable, false, pos
}

func classifyPartialAntigravity429ErrorInfo(payload []byte) (hasRetryable bool, hasNonCap bool) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return false, false
	}
	if trimmed[0] == '[' {
		trimmed = bytes.TrimSpace(trimmed[1:])
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false, false
	}
	var detailStarts []int
	if errPos, ok := findPartialJSONObjectField(trimmed, 0, "error"); ok && errPos < len(trimmed) && trimmed[errPos] == '{' {
		if detailsPos, okDetails := findPartialJSONObjectField(trimmed, errPos, "details"); okDetails && detailsPos < len(trimmed) && trimmed[detailsPos] == '[' {
			detailStarts = append(detailStarts, detailsPos)
		}
	}
	if respPos, ok := findPartialJSONObjectField(trimmed, 0, "response"); ok && respPos < len(trimmed) && trimmed[respPos] == '{' {
		if errPos, okErr := findPartialJSONObjectField(trimmed, respPos, "error"); okErr && errPos < len(trimmed) && trimmed[errPos] == '{' {
			if detailsPos, okDetails := findPartialJSONObjectField(trimmed, errPos, "details"); okDetails && detailsPos < len(trimmed) && trimmed[detailsPos] == '[' {
				detailStarts = append(detailStarts, detailsPos)
			}
		}
	}
	if detailsPos, okDetails := findPartialJSONObjectField(trimmed, 0, "details"); okDetails && detailsPos < len(trimmed) && trimmed[detailsPos] == '[' {
		detailStarts = append(detailStarts, detailsPos)
	}
	for _, detailsPos := range detailStarts {
		pos := detailsPos + 1
		for pos < len(trimmed) {
			pos = skipPartialJSONWS(trimmed, pos)
			if pos >= len(trimmed) || trimmed[pos] == ']' {
				break
			}
			if trimmed[pos] == ',' {
				pos++
				continue
			}
			if trimmed[pos] == '{' {
				retryable, blocked, nextPos := classifyPartialErrorInfoObject(trimmed, pos)
				if blocked {
					return false, true
				}
				if retryable {
					hasRetryable = true
				}
				if nextPos <= pos {
					break
				}
				pos = nextPos
				continue
			}
			nextPos := skipPartialJSONValue(trimmed, pos)
			if nextPos <= pos {
				break
			}
			pos = nextPos
		}
	}
	return hasRetryable, false
}

// classifyAntigravity429ErrorInfo classifies direct google.rpc.ErrorInfo.reason
// values in an unwrapped (or truncated partial) Google RPC error body.
// hasNonCapacity is true when any ErrorInfo carries a decisive non-capacity
// reason (anything other than MODEL_CAPACITY_EXHAUSTED or an exact canonical
// TPU reason); hasRetryable is true when an exact retryable reason was decoded
// and no non-capacity reason was present.
func classifyAntigravity429ErrorInfo(unwrapped []byte) (hasRetryable bool, hasNonCapacity bool) {
	if len(unwrapped) == 0 {
		return false, false
	}
	if ojson.ValidBytes(unwrapped) {
		return scanAntigravityErrorInfoDetails(unwrapped)
	}
	return classifyPartialAntigravity429ErrorInfo(unwrapped)
}

func antigravityContinuationReadErrorRetryBlocked(statusCode int, headers http.Header, partialBody []byte) bool {
	if statusCode == http.StatusPaymentRequired {
		return true
	}
	isNon2xx := statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices
	if isNon2xx && helps.ExceedsAntigravityRetryDelayLimit(headers, partialBody, time.Now(), helps.AntigravityContinuationMaxErrorResumeDelay) {
		return true
	}
	if isNon2xx {
		if _, credentialTerminal, requestTerminal := parseAntigravityPolicyErrorForStatus(statusCode, partialBody); credentialTerminal || requestTerminal {
			return true
		}
	}
	if statusCode == http.StatusTooManyRequests {
		if helps.IsAntigravityHardQuotaExhaustedMessage(partialBody) {
			return true
		}
		unwrapped := helps.UnwrapGoogleRPCErrorObjectBytes(partialBody)
		hasRetryableReason, hasNonCapReason := classifyAntigravity429ErrorInfo(unwrapped)
		if hasNonCapReason {
			return true
		}
		if !hasRetryableReason && !hasAntigravityModelCapacityExhausted(unwrapped) && !helps.IsAntigravityTPURetryableError(partialBody, nil) {
			return true
		}
	}
	return false
}

func antigravityReadErrFallbackBody(partialBody []byte, errRead error) []byte {
	if len(partialBody) > 0 {
		return partialBody
	}
	if errRead != nil {
		return []byte(errRead.Error())
	}
	return nil
}

func (e *AntigravityExecutor) shouldAntigravitySameAuthMicroRetry(ctx context.Context, auth *cliproxyauth.Auth, statusCode int, headers http.Header, body []byte) (bool, *time.Duration) {
	if statusCode == http.StatusPaymentRequired {
		return false, nil
	}
	if e.matchesRequestScopedStopRule(ctx, auth, statusCode, body) {
		return false, nil
	}
	if _, credentialTerminal, requestTerminal := parseAntigravityPolicyErrorForStatus(statusCode, body); credentialTerminal || requestTerminal {
		return false, nil
	}
	if helps.HasAntigravityHardBillingReason(body) {
		return false, nil
	}
	if statusCode == http.StatusTooManyRequests && helps.IsAntigravityHardQuotaExhaustedMessage(body) {
		return false, nil
	}
	if helps.ExceedsAntigravityRetryDelayCeiling(headers, body, time.Now()) {
		return false, nil
	}
	switch statusCode {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable:
		if helps.IsAntigravityTPURetryableError(body, nil) {
			return true, nil
		}
		if statusCode != http.StatusTooManyRequests && helps.IsAntigravityPlainText502Error(body) {
			return true, nil
		}
	case http.StatusBadRequest:
		if helps.IsAntigravityIncompleteEnvelopeUnexpectedEOF(statusCode, body) {
			return true, nil
		}
	case http.StatusNotFound:
		if !e.matchesAnyRequestScopedErrorRule(ctx, auth, statusCode, body) && helps.IsAntigravityTransientNotFoundError(statusCode, body) {
			if maxDelay := helps.MaxAntigravityNotFoundRetryDelayWithHeaders(headers, body, time.Now()); maxDelay != nil && *maxDelay > 0 {
				return false, nil
			}
			return true, nil
		}
	}
	if statusCode == http.StatusTooManyRequests {
		decision := decideAntigravity429WithHeaders(body, headers)
		if decision.kind == antigravity429DecisionInstantRetrySameAuth {
			return true, decision.retryAfter
		}
	}
	return false, nil
}

// shouldAntigravityContinuationLegRetry reports whether a transient error on a
// continuation leg (leg >= 2) should be retried on the same bound credential
// with the same continuationToken. Because continuationToken is bound to the
// serving tenant/session, mid-continuation 503/MODEL_CAPACITY_EXHAUSTED and
// TPU glitches must retry same-auth rather than fail over.
func (e *AntigravityExecutor) shouldAntigravityContinuationLegRetry(ctx context.Context, auth *cliproxyauth.Auth, statusCode int, headers http.Header, body []byte) (bool, *time.Duration) {
	return e.shouldAntigravityContinuationLegRetryWithErr(ctx, auth, statusCode, headers, body, nil)
}

func (e *AntigravityExecutor) shouldAntigravityContinuationLegRetryWithErr(ctx context.Context, auth *cliproxyauth.Auth, statusCode int, headers http.Header, body []byte, readErr error) (bool, *time.Duration) {
	if statusCode == http.StatusPaymentRequired {
		return false, nil
	}
	if helps.IsAntigravityContinuationBudgetExhaustedError(statusCode, body) {
		return false, nil
	}
	if e.matchesRequestScopedStopRule(ctx, auth, statusCode, body) {
		return false, nil
	}
	if _, credentialTerminal, requestTerminal := parseAntigravityPolicyErrorForStatus(statusCode, body); credentialTerminal || requestTerminal {
		return false, nil
	}
	if helps.HasAntigravityHardBillingReason(body) {
		return false, nil
	}
	if statusCode == http.StatusTooManyRequests && helps.IsAntigravityHardQuotaExhaustedMessage(body) {
		return false, nil
	}
	// Hub 2.36.0 canResumeOnError (0x14255bca0) enforces a 60s mid-continuation error-resume cap.
	if helps.ExceedsAntigravityRetryDelayLimit(headers, body, time.Now(), helps.AntigravityContinuationMaxErrorResumeDelay) {
		return false, nil
	}
	unwrapped := helps.UnwrapGoogleRPCErrorObjectBytes(body)
	// Hub 2.36.0 applies the LAST RetryInfo entry as a delay floor for non-429 retries only.
	retryAfter, _ := helps.ParseLastRetryInfoDelayWithHeaders(headers, unwrapped, time.Now())

	switch statusCode {
	case http.StatusServiceUnavailable:
		return true, retryAfter
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout:
		if helps.IsAntigravityTPURetryableError(body, readErr) || helps.IsAntigravityPlainText502Error(body) {
			return true, retryAfter
		}
	case http.StatusBadRequest:
		if helps.IsAntigravityIncompleteEnvelopeUnexpectedEOF(statusCode, body) {
			return true, retryAfter
		}
	case http.StatusNotFound:
		if !e.matchesAnyRequestScopedErrorRule(ctx, auth, statusCode, body) && helps.IsAntigravityTransientNotFoundError(statusCode, body) {
			if maxDelay := helps.MaxAntigravityNotFoundRetryDelayWithHeaders(headers, body, time.Now()); maxDelay != nil && *maxDelay > helps.AntigravityContinuationMaxErrorResumeDelay {
				return false, nil
			}
			return true, retryAfter
		}
	case http.StatusTooManyRequests:
		// Check explicit structured ErrorInfo reasons before TPU text markers:
		// any decisive non-capacity 429 reason (QUOTA_EXHAUSTED,
		// RATE_LIMIT_EXCEEDED, hard-billing, or unknown non-exact reason) must
		// never resume continuation even if error.message mentions a TPU marker.
		hasRetryableReason, hasNonCapReason := classifyAntigravity429ErrorInfo(unwrapped)
		if hasNonCapReason {
			return false, nil
		}
		// Never resume continuation on ordinary 429 quota/rate-limit exhaustion
		// (including truncated read errors on ordinary 429); allow only explicit
		// MODEL_CAPACITY_EXHAUSTED, exact decoded transient TPU ErrorInfo reasons,
		// or body-reported TPU glitches, without applying the non-429 RetryInfo
		// floor so capacity retries stay within the 5s cap.
		if hasRetryableReason || hasAntigravityModelCapacityExhausted(unwrapped) || helps.IsAntigravityTPURetryableError(body, nil) {
			return true, nil
		}
	}
	return false, nil
}

type antigravityKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error)
	KVSetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
	KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error)
	KVDel(ctx context.Context, keys ...string) (int64, error)
}

var currentAntigravityKVClient = func() (antigravityKVClient, bool, error) {
	return homekv.CurrentKVClient()
}

type antigravityCreditsBalance struct {
	CreditAmount         float64
	MinCreditAmount      float64
	CreditAmountInt64    int64 `json:"credit_amount_int64,omitempty"`
	MinCreditAmountInt64 int64 `json:"min_credit_amount_int64,omitempty"`
	ExactInt64           bool  `json:"exact_int64,omitempty"`
	PaidTierID           string
	Known                bool
}

type antigravityCreditsBalanceHomeRecord struct {
	CreditAmount         float64
	MinCreditAmount      float64
	CreditAmountInt64    int64 `json:"credit_amount_int64,omitempty"`
	MinCreditAmountInt64 int64 `json:"min_credit_amount_int64,omitempty"`
	ExactInt64           bool  `json:"exact_int64,omitempty"`
	PaidTierID           string
	Known                bool
	WriteVersion         string `json:"write_version,omitempty"`
}

func newAntigravityCreditsBalanceWritePrefix() string {
	var buf [8]byte
	if _, errRand := cryptorand.Read(buf[:]); errRand == nil {
		return hex.EncodeToString(buf[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 16)
}

func nextAntigravityCreditsBalanceWriteVersion() string {
	return antigravityCreditsBalanceWritePrefix + "-" + strconv.FormatUint(antigravityCreditsBalanceWriteSeq.Add(1), 10)
}

type antigravityCreditsRefreshRegistry struct {
	mu               sync.Mutex
	currentEpoch     uint64
	currentCreatedAt time.Time
	currentUpdatedAt time.Time
	currentScope     string
	states           map[string]*antigravityCreditsHintRefreshState
}

type antigravityCreditsHintRefreshState struct {
	mu                sync.Mutex
	registrationEpoch uint64
	createdAt         time.Time
	updatedAt         time.Time
	scope             string
	superseded        bool
	lastAttempt       time.Time
	task              *antigravityCreditsRefreshTask
	shadowInFlight    bool
	shadowCancel      context.CancelFunc
	shadowDone        chan struct{}
}

func antigravityCreditsScopeIsOlder(epoch uint64, createdAt, updatedAt time.Time, refEpoch uint64, refCreatedAt, refUpdatedAt time.Time) bool {
	return epoch < refEpoch ||
		(epoch == refEpoch && createdAt.Before(refCreatedAt)) ||
		(epoch == refEpoch && createdAt.Equal(refCreatedAt) && updatedAt.Before(refUpdatedAt))
}

type antigravityCreditsRefreshTask struct {
	state           *antigravityCreditsHintRefreshState
	ctx             context.Context
	taskCtx         context.Context
	lifecycle       context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	v1AlphaInFlight atomic.Bool
}

func (t *antigravityCreditsRefreshTask) isActive() bool {
	if t == nil {
		return false
	}
	if t.v1AlphaInFlight.Load() && t.taskCtx != nil && t.taskCtx.Err() == nil {
		return true
	}
	return t.ctx != nil && t.ctx.Err() == nil
}

type antigravityTokenRefreshData = sdkauth.AntigravityGrant

func antigravityAuthHasCredits(auth *cliproxyauth.Auth) bool {
	ok, err := antigravityAuthHasCreditsRequired(context.Background(), auth)
	if err != nil {
		log.Errorf("antigravity executor: home kv credits check error: %v", err)
		return false
	}
	return ok
}

func antigravityAuthHasCreditsRequired(ctx context.Context, auth *cliproxyauth.Auth) (bool, error) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return false, nil
	}
	authID := strings.TrimSpace(auth.ID)
	if hint, ok, errHint := cliproxyauth.GetAntigravityCreditsHintForAuthRequired(ctx, auth); errHint != nil {
		return false, errHint
	} else if ok && hint.Known {
		return hint.Available, nil
	}

	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return false, errClient
		}
		raw, found, errBalance := client.KVGet(ctx, antigravityCreditsBalanceKey(authID, cliproxyauth.AntigravityCreditsScope(auth)))
		if errBalance != nil {
			return false, errBalance
		}
		if !found || isClearedAntigravityCreditsBalancePayload(raw) {
			return true, nil
		}
		var homeBalance antigravityCreditsBalance
		if errUnmarshal := json.Unmarshal(raw, &homeBalance); errUnmarshal != nil {
			return false, errUnmarshal
		}
		return antigravityCreditsBalanceAvailable(auth, homeBalance), nil
	}

	key, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return true, nil
	}
	defer unlock()
	val, ok := antigravityCreditsBalanceByAuth.Load(key)
	if !ok {
		return true, nil // optimistic: assume credits available when balance unknown
	}
	bal, valid := val.(antigravityCreditsBalance)
	if !valid {
		antigravityCreditsBalanceByAuth.Delete(key)
		return false, nil
	}
	return antigravityCreditsBalanceAvailable(auth, bal), nil
}

func antigravityCreditsAmountsAvailable(creditAmount, minAmount float64) bool {
	if math.IsNaN(creditAmount) || math.IsInf(creditAmount, 0) || math.IsNaN(minAmount) || math.IsInf(minAmount, 0) || minAmount < 0 {
		return false
	}
	return creditAmount > 0 && creditAmount >= minAmount
}

func antigravityCreditsInt64AmountsAvailable(creditAmount, minAmount int64) bool {
	if minAmount < 0 {
		return false
	}
	return creditAmount > 0 && creditAmount >= minAmount
}

func antigravityCreditsBalanceAvailable(auth *cliproxyauth.Auth, bal antigravityCreditsBalance) bool {
	if auth == nil || !bal.Known {
		return false
	}
	var available bool
	if bal.ExactInt64 {
		available = antigravityCreditsInt64AmountsAvailable(bal.CreditAmountInt64, bal.MinCreditAmountInt64)
	} else {
		available = antigravityCreditsAmountsAvailable(bal.CreditAmount, bal.MinCreditAmount)
	}
	cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{
		Known:           true,
		Available:       available,
		CreditAmount:    bal.CreditAmount,
		MinCreditAmount: bal.MinCreditAmount,
		PaidTierID:      bal.PaidTierID,
		UpdatedAt:       time.Now(),
	})
	return available
}

// parseMetaFloat extracts a float64 from auth.Metadata (handles string and numeric types).
func parseMetaFloat(metadata map[string]any, key string) (float64, bool) {
	v, ok := metadata[key]
	if !ok {
		return 0, false
	}
	switch typed := v.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case json.Number:
		if f, err := typed.Float64(); err == nil {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(typed), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}
func injectEnabledCreditTypes(payload []byte) []byte {
	if len(payload) == 0 {
		return nil
	}
	if !ojson.ValidBytes(payload) {
		return nil
	}
	doc := ojson.NewDoc(payload)
	if !injectEnabledCreditTypesDoc(doc) {
		return nil
	}
	return doc.Bytes()
}

func injectEnabledCreditTypesDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	return helps.InjectAntigravityPaidCreditDoc(doc)
}

func classifyAntigravity429(body []byte) antigravity429Category {
	switch decideAntigravity429(body).kind {
	case antigravity429DecisionInstantRetrySameAuth, antigravity429DecisionShortCooldownSwitchAuth:
		return antigravity429RateLimited
	case antigravity429DecisionFullQuotaExhausted:
		return antigravity429QuotaExhausted
	case antigravity429DecisionSoftRetry:
		return antigravity429SoftRateLimit
	default:
		return antigravity429Unknown
	}
}

func decideAntigravity429(body []byte) antigravity429Decision {
	return decideAntigravity429WithHeaders(body, nil)
}

func antigravityCeilingRetryAfter(headers http.Header, body []byte, now time.Time) *time.Duration {
	if !helps.ExceedsAntigravityRetryDelayLimit(headers, body, now, antigravityRetryDelayCeiling) {
		return nil
	}
	if maxDelay := helps.MaxRetryDelayWithHeaders(headers, body, now); maxDelay != nil && *maxDelay > antigravityRetryDelayCeiling {
		return maxDelay
	}
	conservative := antigravityRetryDelayCeiling + time.Second
	return &conservative
}

func decideAntigravity429WithHeaders(body []byte, headers http.Header) antigravity429Decision {
	decision := antigravity429Decision{kind: antigravity429DecisionSoftRetry}
	now := time.Now()
	unwrapped := helps.UnwrapGoogleRPCErrorObjectBytes(body)
	if ceilingDelay := antigravityCeilingRetryAfter(headers, unwrapped, now); ceilingDelay != nil {
		decision.retryAfter = ceilingDelay
	}
	if decision.retryAfter == nil {
		if retryAfter, parseErr := helps.ParseRetryDelayWithHeaders(headers, unwrapped, now); parseErr == nil && retryAfter != nil {
			decision.retryAfter = retryAfter
		}
	}
	if len(unwrapped) == 0 {
		return decision
	}

	status := strings.TrimSpace(ojson.GetBytesNoCopy(unwrapped, "error.status").String())
	if status == "" {
		status = strings.TrimSpace(ojson.GetBytesNoCopy(unwrapped, "response.error.status").String())
	}
	isResourceExhausted := strings.EqualFold(status, "RESOURCE_EXHAUSTED")
	isUnavailable := strings.EqualFold(status, "UNAVAILABLE")
	if !isResourceExhausted && !isUnavailable && status == "" {
		// Honor numeric gRPC codes when error.status is omitted (8 = RESOURCE_EXHAUSTED, 14 = UNAVAILABLE).
		for _, codePath := range []string{"error.code", "response.error.code"} {
			if codeVal := ojson.GetBytesNoCopy(unwrapped, codePath); codeVal.Exists() {
				if grpcCode, okCode := antigravity.ParseExactJSONInt64(codeVal); okCode {
					switch grpcCode {
					case 8:
						isResourceExhausted = true
					case 14:
						isUnavailable = true
					}
					break
				}
			}
		}
	}
	allowResourceExhaustedSemantics := isResourceExhausted || (status == "" && !isUnavailable)

	// A structured denial takes precedence over capacity, generic quota
	// details and free-form markers, regardless of ErrorInfo order.
	if reason, _, _ := helps.ParseAntigravityPolicyError(body); reason != "" {
		decision.reason = reason
		decision.kind = antigravity429DecisionPolicyDenied
		if helps.IsAntigravityHardBillingReason(reason) {
			decision.kind = antigravity429DecisionFullQuotaExhausted
		}
		return decision
	}

	if helps.IsAntigravityHardQuotaExhaustedMessage(unwrapped) {
		decision.kind = antigravity429DecisionFullQuotaExhausted
		decision.reason = "quota_exhausted"
		return decision
	}

	if !allowResourceExhaustedSemantics && !isUnavailable {
		return decision
	}

	withinRetryCeiling := !helps.ExceedsAntigravityRetryDelayLimit(headers, unwrapped, now, antigravityRetryDelayCeiling)
	for _, detailsPath := range []string{"error.details", "response.error.details"} {
		details := ojson.GetBytesNoCopy(unwrapped, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		for _, detail := range details.Array() {
			if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			reason := strings.Clone(strings.TrimSpace(detail.Get("reason").String()))
			decision.reason = reason
			switch strings.ToUpper(reason) {
			case "MODEL_CAPACITY_EXHAUSTED":
				if withinRetryCeiling && decision.retryAfter != nil && *decision.retryAfter < antigravityInstantRetryThreshold {
					decision.kind = antigravity429DecisionInstantRetrySameAuth
				} else {
					decision.kind = antigravity429DecisionShortCooldownSwitchAuth
				}
				return decision
			case "QUOTA_EXHAUSTED",
				"QUOTA_ENDPOINT_EXHAUSTED",
				"QUOTA_PRODUCT_EXHAUSTED",
				"QUOTA_RECIPE_EXHAUSTED":
				if allowResourceExhaustedSemantics {
					decision.kind = antigravity429DecisionFullQuotaExhausted
					return decision
				}
			case "RATE_LIMIT_EXCEEDED":
				if !allowResourceExhaustedSemantics {
					continue
				}
				if decision.retryAfter == nil {
					decision.kind = antigravity429DecisionSoftRetry
					return decision
				}
				switch {
				case withinRetryCeiling && *decision.retryAfter < antigravityInstantRetryThreshold:
					decision.kind = antigravity429DecisionInstantRetrySameAuth
				case *decision.retryAfter < antigravityShortQuotaCooldownThreshold:
					decision.kind = antigravity429DecisionShortCooldownSwitchAuth
				default:
					decision.kind = antigravity429DecisionFullQuotaExhausted
				}
				return decision
			}
		}
	}

	if !allowResourceExhaustedSemantics {
		return decision
	}

	lowerBody := strings.ToLower(string(unwrapped))
	for _, keyword := range antigravityQuotaExhaustedKeywords {
		if keyword == "daily" {
			// Already evaluated above via helps.IsAntigravityHardQuotaExhaustedMessage
			// with hostname stripping and word-boundary matching so domains such as
			// daily-cloudcode-pa.googleapis.com cannot false-positive here.
			continue
		}
		if strings.Contains(lowerBody, keyword) {
			decision.kind = antigravity429DecisionFullQuotaExhausted
			decision.reason = "quota_exhausted"
			return decision
		}
	}

	decision.kind = antigravity429DecisionSoftRetry
	return decision
}

func antigravityCreditsRetryEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.QuotaExceeded.AntigravityCredits
}

func isAntigravityAuthDisabled(auth *cliproxyauth.Auth) bool {
	return auth == nil || auth.Disabled || auth.Status == cliproxyauth.StatusDisabled
}

func clearAntigravityCreditsFailureKeyIfCurrent(auth *cliproxyauth.Auth, clearLocalBalance bool) {
	key, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return
	}
	defer unlock()
	antigravityCreditsFailureByAuth.Delete(key)
	if clearLocalBalance {
		antigravityCreditsBalanceByAuth.Delete(key)
	}
}

func clearAntigravityCreditsFailureIfHomeHintNotUnavailable(ctx context.Context, client antigravityKVClient, auth *cliproxyauth.Auth, hintKey string) {
	rawLatest, foundLatest, errLatest := client.KVGet(ctx, hintKey)
	if errLatest != nil {
		// Transient read error: retain local failure state so a later call can retry.
		log.Errorf("antigravity executor: home kv best-effort credits hint recheck failed prefix=cpa:antigravity:*: %v", errLatest)
		return
	}
	if !foundLatest {
		clearAntigravityCreditsFailureKeyIfCurrent(auth, false)
		return
	}
	var latestHint cliproxyauth.AntigravityCreditsHint
	if errUnmarshal := json.Unmarshal(rawLatest, &latestHint); errUnmarshal != nil {
		log.Errorf("antigravity executor: home kv best-effort credits hint recheck unmarshal failed prefix=cpa:antigravity:*: %v", errUnmarshal)
		return
	}
	if !latestHint.Known || latestHint.Available {
		clearAntigravityCreditsFailureKeyIfCurrent(auth, false)
	}
}

func clearAntigravityCreditsFailureStateHomeKV(auth *cliproxyauth.Auth, client antigravityKVClient, errClient error) {
	if errClient != nil || client == nil {
		log.Errorf("antigravity executor: home kv best-effort credits failure clear failed prefix=cpa:antigravity:*: %v", errClient)
		return
	}
	key, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return
	}
	_, hadFailure := antigravityCreditsFailureByAuth.Load(key)
	unlock()

	ctx := context.Background()
	hintKey := cliproxyauth.AntigravityCreditsHintKVKey(auth)
	if hintKey == "" {
		return
	}
	// Read balanceKey before hintKey (reverse of publish's hint-then-balance order)
	// so we can never pair an older unavailable hint with a newer positive balance.
	balanceKey := antigravityCreditsBalanceKey(strings.TrimSpace(auth.ID), cliproxyauth.AntigravityCreditsScope(auth))
	rawBalance, foundBalance, errGetBalance := client.KVGet(ctx, balanceKey)
	if errGetBalance != nil {
		log.Errorf("antigravity executor: home kv best-effort credits balance get failed prefix=cpa:antigravity:*: %v", errGetBalance)
		return
	}
	rawHint, foundHint, errGetHint := client.KVGet(ctx, hintKey)
	if errGetHint != nil {
		log.Errorf("antigravity executor: home kv best-effort credits hint get failed prefix=cpa:antigravity:*: %v", errGetHint)
		return
	}
	if !foundHint {
		clearAntigravityCreditsFailureKeyIfCurrent(auth, false)
		return
	}
	var hint cliproxyauth.AntigravityCreditsHint
	if errUnmarshal := json.Unmarshal(rawHint, &hint); errUnmarshal != nil {
		log.Errorf("antigravity executor: home kv best-effort credits hint unmarshal failed prefix=cpa:antigravity:*: %v", errUnmarshal)
		return
	}
	now := time.Now()
	if !hint.Known || hint.Available {
		clearAntigravityCreditsFailureKeyIfCurrent(auth, false)
		return
	}
	if !hadFailure && cliproxyauth.IsAntigravityCreditsHintFresh(hint, now) {
		clearAntigravityCreditsFailureKeyIfCurrent(auth, false)
		return
	}

	emptyHint := cliproxyauth.AntigravityCreditsHint{UpdatedAt: now}
	rawEmptyHint, errMarshalEmpty := json.Marshal(emptyHint)
	if errMarshalEmpty != nil {
		log.Errorf("antigravity executor: home kv best-effort credits hint marshal failed prefix=cpa:antigravity:*: %v", errMarshalEmpty)
		return
	}

	balancePresent := foundBalance && !isClearedAntigravityCreditsBalancePayload(rawBalance)
	if !balancePresent {
		swapped, errCAS := client.KVCompareAndSwap(ctx, hintKey, rawHint, true, rawEmptyHint, 30*time.Minute)
		if errCAS != nil {
			if errors.Is(errCAS, kvstore.ErrCompareAndSwapUnsupported) {
				log.Debugf("antigravity executor: home kv credits failure clear skipped because CAS is unsupported: %v", errCAS)
				return
			}
			log.Errorf("antigravity executor: home kv best-effort credits hint cas failed prefix=cpa:antigravity:*: %v", errCAS)
			return
		}
		if swapped {
			clearAntigravityCreditsFailureKeyIfCurrent(auth, true)
		} else {
			clearAntigravityCreditsFailureIfHomeHintNotUnavailable(ctx, client, auth, hintKey)
		}
		return
	}

	var balanceRecord antigravityCreditsBalanceHomeRecord
	if errUnmarshalBal := json.Unmarshal(rawBalance, &balanceRecord); errUnmarshalBal != nil {
		log.Errorf("antigravity executor: home kv best-effort credits balance unmarshal failed prefix=cpa:antigravity:*: %v", errUnmarshalBal)
		return
	}
	if strings.TrimSpace(balanceRecord.WriteVersion) == "" {
		// Unversioned Home KV balance records from pre-upgrade writers cannot be
		// distinguished from concurrent identical-value writes via single-key CAS.
		// Keep the unavailable hint intact so stale balances cannot resurrect and
		// concurrent legacy refreshes are never cleared.
		log.Debugf("antigravity executor: home kv credits failure clear skipped for unversioned balance record")
		return
	}

	// Transition the observed unavailable hint to a distinct unavailable guard
	// version before invalidating the exact observed balance via CAS. If a
	// concurrent refresh updates either key at any point, CAS rejects our write
	// without deleting the fresh balance or overwriting the fresh hint. If CAS
	// fails or is unsupported, the unavailable hint and failure state remain
	// intact so stale positive balances cannot resurrect.
	guardHint := hint
	if guardHint.UpdatedAt.IsZero() {
		guardHint.UpdatedAt = now.Add(-cliproxyauth.AntigravityCreditsHintRefreshInterval - time.Second)
	} else {
		guardHint.UpdatedAt = guardHint.UpdatedAt.Add(-time.Nanosecond)
	}
	rawGuardHint, errMarshalGuard := json.Marshal(guardHint)
	if errMarshalGuard != nil {
		log.Errorf("antigravity executor: home kv best-effort credits hint marshal failed prefix=cpa:antigravity:*: %v", errMarshalGuard)
		return
	}

	swappedGuard, errGuard := client.KVCompareAndSwap(ctx, hintKey, rawHint, true, rawGuardHint, 30*time.Minute)
	if errGuard != nil {
		if errors.Is(errGuard, kvstore.ErrCompareAndSwapUnsupported) {
			log.Debugf("antigravity executor: home kv credits failure clear skipped because CAS is unsupported: %v", errGuard)
			return
		}
		log.Errorf("antigravity executor: home kv best-effort credits hint cas failed prefix=cpa:antigravity:*: %v", errGuard)
		return
	}
	if !swappedGuard {
		clearAntigravityCreditsFailureIfHomeHintNotUnavailable(ctx, client, auth, hintKey)
		return
	}

	swappedBalance, errBalanceCAS := client.KVCompareAndSwap(ctx, balanceKey, rawBalance, true, antigravityClearedCreditsBalancePayload, 30*time.Minute)
	if errBalanceCAS != nil {
		if errors.Is(errBalanceCAS, kvstore.ErrCompareAndSwapUnsupported) {
			log.Debugf("antigravity executor: home kv credits balance invalidation skipped because CAS is unsupported: %v", errBalanceCAS)
			return
		}
		log.Errorf("antigravity executor: home kv best-effort credits balance cas failed prefix=cpa:antigravity:*: %v", errBalanceCAS)
		return
	}
	if !swappedBalance {
		clearAntigravityCreditsFailureIfHomeHintNotUnavailable(ctx, client, auth, hintKey)
		return
	}

	swappedReset, errReset := client.KVCompareAndSwap(ctx, hintKey, rawGuardHint, true, rawEmptyHint, 30*time.Minute)
	if errReset != nil {
		log.Errorf("antigravity executor: home kv best-effort credits hint reset cas failed prefix=cpa:antigravity:*: %v", errReset)
		return
	}
	if swappedReset {
		clearAntigravityCreditsFailureKeyIfCurrent(auth, true)
	} else {
		clearAntigravityCreditsFailureIfHomeHintNotUnavailable(ctx, client, auth, hintKey)
	}
}

func clearAntigravityCreditsFailureState(auth *cliproxyauth.Auth) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		clearAntigravityCreditsFailureStateHomeKV(auth, client, errClient)
		return
	}
	key, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return
	}
	defer unlock()
	_, hadFailure := antigravityCreditsFailureByAuth.LoadAndDelete(key)
	if cliproxyauth.ClearAntigravityCreditsUnavailableHintForAuthChecked(auth, hadFailure) {
		antigravityCreditsBalanceByAuth.Delete(key)
	}
}
func markAntigravityCreditsPermanentlyDisabled(auth *cliproxyauth.Auth) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" || antigravityCoolingDisabled(auth, nil) {
		return
	}
	key, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return
	}
	state := antigravityCreditsFailureState{
		PermanentlyDisabled:      true,
		ExplicitBalanceExhausted: true,
	}
	antigravityCreditsFailureByAuth.Store(key, state)
	unlock()
	bal := antigravityCreditsBalance{
		CreditAmount:    0,
		MinCreditAmount: 1,
		Known:           true,
	}
	storeAntigravityCreditsBalanceBestEffort(auth, bal)
	cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{
		Known:           true,
		Available:       false,
		CreditAmount:    0,
		MinCreditAmount: 1,
		UpdatedAt:       time.Now(),
	})
}

func clearAntigravityCreditsPermanentlyDisabled(auth *cliproxyauth.Auth) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	key, unlock, current := lockAntigravityCreditsScope(auth)
	if current {
		defer unlock()
		antigravityCreditsFailureByAuth.Delete(key)
	}
}

func antigravityHasExplicitCreditsBalanceExhaustedReason(body []byte) bool {
	unwrapped := helps.UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 {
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
			reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
			switch reason {
			case "INSUFFICIENT_G1_CREDITS_BALANCE",
				"PREPAID_BALANCE_EXHAUSTED",
				"PREPAID_BALANCE_EXCEEDED",
				"INSUFFICIENT_CREDITS",
				"CREDITS_EXHAUSTED":
				return true
			}
		}
	}
	return false
}

// antigravityTOSViolation captures the parsed state of a 403 PERMISSION_DENIED
// carrying an ErrorInfo reason=TOS_VIOLATION (issue #7515). This is a
// terminal, service-scoped credential suspension — the OAuth token and model
// catalog keep working while inference is refused — so the credential must be
// deactivated rather than cooled, and sibling credentials in the same pool
// should not be hammered during an automated sweep.
type antigravityTOSViolation struct {
	Reason        string
	AppealURL     string
	AppealURLText string
}

func mergeAntigravityTOSViolation(dst *antigravityTOSViolation, candidate antigravityTOSViolation) *antigravityTOSViolation {
	if dst == nil {
		copied := candidate
		return &copied
	}
	if dst.AppealURL == "" && candidate.AppealURL != "" {
		dst.AppealURL = candidate.AppealURL
		if candidate.AppealURLText != "" {
			dst.AppealURLText = candidate.AppealURLText
		}
		if candidate.Reason != "" {
			dst.Reason = candidate.Reason
		}
	} else if dst.AppealURLText == "" && candidate.AppealURLText != "" {
		dst.AppealURLText = candidate.AppealURLText
	}
	return dst
}

// parseAntigravityTOSViolation extracts the TOS_VIOLATION signature from a
// Google RPC error body. It returns nil for any other shape, including
// transient 429 quota errors and non-TOS 403s.
func parseAntigravityTOSViolation(body []byte) *antigravityTOSViolation {
	unwrapped := helps.UnwrapGoogleRPCErrorObjectBytes(body)
	if len(unwrapped) == 0 {
		return nil
	}
	code := int(ojson.GetBytesNoCopy(unwrapped, "error.code").Int())
	status := strings.TrimSpace(ojson.GetBytesNoCopy(unwrapped, "error.status").String())
	isHTTPForbidden := code == http.StatusForbidden && strings.EqualFold(status, "PERMISSION_DENIED")
	isGRPCPermissionDenied := code == 7 && (status == "" || strings.EqualFold(status, "PERMISSION_DENIED"))
	if !isHTTPForbidden && !isGRPCPermissionDenied {
		return nil
	}
	details := ojson.GetBytesNoCopy(unwrapped, "error.details")
	if !details.Exists() || !details.IsArray() {
		return nil
	}
	var violation *antigravityTOSViolation
	for _, detail := range details.Array() {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		reason := strings.TrimSpace(detail.Get("reason").String())
		if !antigravity.IsTOSViolationReason(reason) {
			continue
		}
		meta := detail.Get("metadata")
		violation = mergeAntigravityTOSViolation(violation, antigravityTOSViolation{
			Reason:        strings.Clone(strings.ToUpper(reason)),
			AppealURL:     strings.Clone(strings.TrimSpace(meta.Get("appeal_url").String())),
			AppealURLText: strings.Clone(strings.TrimSpace(meta.Get("appeal_url_link_text").String())),
		})
	}
	return violation
}

// parseAntigravityTOSViolationForStatus extracts TOS_VIOLATION appeal metadata
// for an HTTP 403 response, accepting both full Google RPC 403/PERMISSION_DENIED
// envelopes and 403 responses with a typed google.rpc.ErrorInfo TOS_VIOLATION
// detail in error.details, response.error.details, or top-level details.
// Untyped legacy details are ignored so they only stop retries and never alter
// credential or pool state.
func parseAntigravityTOSViolationForStatus(statusCode int, body []byte) *antigravityTOSViolation {
	if statusCode != http.StatusForbidden {
		return nil
	}
	violation := parseAntigravityTOSViolation(body)
	if violation != nil && violation.AppealURL != "" && violation.AppealURLText != "" {
		return violation
	}
	antigravity.VisitGoogleRPCErrorInfo(body, func(info antigravity.GoogleRPCErrorInfo) {
		if info.Untyped || !antigravity.IsTOSViolationReason(info.Reason) {
			return
		}
		violation = mergeAntigravityTOSViolation(violation, antigravityTOSViolation{
			Reason:        strings.Clone(info.Reason),
			AppealURL:     strings.Clone(strings.TrimSpace(info.Metadata.Get("appeal_url").Str)),
			AppealURLText: strings.Clone(strings.TrimSpace(info.Metadata.Get("appeal_url_link_text").Str)),
		})
	})
	return violation
}

func newAntigravityStatusErr(statusCode int, body []byte) statusErr {
	return newAntigravityStatusErrWithHeaders(statusCode, nil, body)
}

func newAntigravityStatusErrWithHeaders(statusCode int, headers http.Header, body []byte) statusErr {
	err := statusErr{code: statusCode, msg: logging.RedactCredentialSecrets(string(body))}
	antigravity.VisitGoogleRPCErrorInfo(body, func(info antigravity.GoogleRPCErrorInfo) {
		if info.Untyped {
			// Legacy denial evidence stops retries, not the credential itself.
			err.requestStop = true
		}
	})
	now := time.Now()
	if statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable {
		if ceilingDelay := antigravityCeilingRetryAfter(headers, body, now); ceilingDelay != nil {
			err.retryAfter = ceilingDelay
		}
		if err.retryAfter == nil {
			if retryAfter, parseErr := helps.ParseRetryDelayWithHeaders(headers, body, now); parseErr == nil && retryAfter != nil {
				err.retryAfter = retryAfter
			}
		}
	} else if statusCode == http.StatusInternalServerError || statusCode == http.StatusBadGateway {
		if ceilingDelay := antigravityCeilingRetryAfter(headers, body, now); ceilingDelay != nil {
			err.retryAfter = ceilingDelay
		}
	} else if statusCode == http.StatusNotFound {
		if maxDelay := helps.MaxAntigravityNotFoundRetryDelayWithHeaders(headers, body, now); maxDelay != nil && *maxDelay > 0 {
			err.retryAfter = maxDelay
		}
	} else if statusCode == http.StatusUnauthorized {
		err.credentialScoped = true
		if reason, policyCredTerm, policyReqTerm := parseAntigravityPolicyErrorForStatus(http.StatusUnauthorized, body); policyCredTerm && !policyReqTerm && reason != "ACCESS_TOKEN_EXPIRED" {
			// Non-refreshable account-level 401 denials (e.g. API_KEY_INVALID,
			// BILLING_DISABLED) must never condemn the OAuth token or trigger
			// synchronous, verification, or background OAuth refreshes.
			err.terminalUnauthorized = true
		}
	} else if statusCode == http.StatusPaymentRequired {
		err.credentialScoped = true
	} else if statusCode == http.StatusForbidden {
		if violation := parseAntigravityTOSViolationForStatus(statusCode, body); violation != nil {
			err.tosViolation = true
			err.credentialScoped = true
			err.requestStop = true
			err.tosAppealURL = violation.AppealURL
			err.tosAppealURLText = violation.AppealURLText
			return err
		} else if cliproxyauth.IsAntigravityValidationRequiredError(err) && !antigravityBodyHasNonValidationStrictDenial(body) {
			err.validationRequired = true
			err.credentialScoped = true
		}
		if helps.IsAntigravityBackendPermissionDenied(statusCode, body) {
			err.requestStop = true
		}
	}
	if reason, credentialTerminal, requestTerminal := parseAntigravityPolicyErrorForStatus(statusCode, body); reason != "" {
		if antigravity.IsTOSViolationReason(reason) && statusCode == http.StatusForbidden {
			if violation := parseAntigravityTOSViolationForStatus(statusCode, body); violation != nil {
				err.tosViolation = true
				err.tosAppealURL = violation.AppealURL
				err.tosAppealURLText = violation.AppealURLText
			}
		}
		if credentialTerminal {
			err.credentialScoped = true
			if reason != "ACCESS_TOKEN_EXPIRED" {
				err.requestStop = true
			}
		}
		if requestTerminal {
			err.requestStop = true
			if !credentialTerminal {
				err.requestScoped = true
				err.credentialScoped = false
			}
		}
	}
	return err
}

// applyAntigravity429State performs the executor-side bookkeeping for an
// Antigravity 429 response (either HTTP status 429 or a mid-stream SSE 429
// error frame): closing idle transports, recording short model cooldowns, and
// permanently disabling credits on explicit balance exhaustion.
func (e *AntigravityExecutor) applyAntigravity429State(ctx context.Context, auth *cliproxyauth.Auth, baseModel string, useCredits bool, headers http.Header, bodyBytes []byte) error {
	return e.applyAntigravity429StateWithEvictAll(ctx, auth, baseModel, useCredits, headers, bodyBytes, false)
}

func (e *AntigravityExecutor) applyAntigravity429StateWithEvictAll(ctx context.Context, auth *cliproxyauth.Auth, baseModel string, useCredits bool, headers http.Header, bodyBytes []byte, evictAll bool) error {
	var cfg *config.Config
	if e != nil {
		cfg = e.cfg
	}
	decision := decideAntigravity429WithHeaders(bodyBytes, headers)
	switch decision.kind {
	case antigravity429DecisionShortCooldownSwitchAuth:
		closeAntigravityAuthIdleTransports(auth)
		if decision.retryAfter != nil && *decision.retryAfter > 0 && !antigravityCoolingDisabled(auth, cfg) {
			if errMarkCooldown := markAntigravityShortCooldownRequired(ctx, auth, baseModel, time.Now(), *decision.retryAfter); errMarkCooldown != nil {
				return homeKVUnavailableStatusErr(errMarkCooldown)
			}
			log.Debugf("antigravity executor: short quota cooldown (%s) for model %s recorded", *decision.retryAfter, baseModel)
		}
	case antigravity429DecisionFullQuotaExhausted:
		closeAntigravityAuthIdleTransports(auth)
		if useCredits && antigravityHasExplicitCreditsBalanceExhaustedReason(bodyBytes) && !antigravityCoolingDisabled(auth, cfg) {
			markAntigravityCreditsPermanentlyDisabled(auth)
		}
	default:
		if evictAll {
			closeAntigravityAuthIdleTransports(auth)
		}
	}
	return nil
}

// applyAntigravityTOSState performs the executor-side bookkeeping for a terminal
// TOS_VIOLATION: it arms the optional pool-wide protective pause and logs the
// appeal URL for the operator. The durable credential deactivation and the
// appeal metadata on the auth record are carried by the returned statusErr
// (tos_violation code + Error.Metadata) through the conductor, since the
// executor only sees a cloned auth. It is a no-op for non-TOS errors.
func (e *AntigravityExecutor) applyAntigravityTOSState(cfg *config.Config, auth *cliproxyauth.Auth, body []byte) {
	violation := parseAntigravityTOSViolationForStatus(http.StatusForbidden, body)
	if violation == nil || auth == nil {
		return
	}
	markAntigravityTOSPause(cfg, auth)
	reason := violation.Reason
	if reason == "" {
		reason = "TOS_VIOLATION"
	}
	if violation.AppealURL != "" {
		log.Warnf("antigravity executor: credential %s suspended for %s; submit appeal: %s (%s)", auth.ID, reason, redactTOSAppealURL(violation.AppealURL), violation.AppealURLText)
	} else {
		log.Warnf("antigravity executor: credential %s suspended for %s", auth.ID, reason)
	}
}

// applyAntigravityForbiddenState performs executor-side bookkeeping for an
// Antigravity 403 response: it evicts idle pooled transports so flagged
// keep-alive sockets are not reused, and arms the optional pool-wide pause on
// terminal TOS_VIOLATION.
func (e *AntigravityExecutor) applyAntigravityForbiddenState(cfg *config.Config, auth *cliproxyauth.Auth, body []byte) {
	closeAntigravityAuthIdleTransports(auth)
	if parseAntigravityTOSViolationForStatus(http.StatusForbidden, body) != nil {
		e.applyAntigravityTOSState(cfg, auth, body)
	}
}

func extractAntigravityInBandError(unwrappedPayload []byte) (ojson.Result, bool) {
	if errorResult := ojson.GetBytesNoCopy(unwrappedPayload, "error"); errorResult.Exists() && errorResult.Type != ojson.Null {
		return errorResult, true
	}
	if errorResult := ojson.GetBytesNoCopy(unwrappedPayload, "response.error"); errorResult.Exists() && errorResult.IsObject() {
		return errorResult, true
	}
	return ojson.Result{}, false
}

func antigravityInBandErrorStatusCode(errorResult ojson.Result) int {
	codeNode := errorResult.Get("code")
	status := strings.TrimSpace(errorResult.Get("status").String())
	code := int(codeNode.Int())
	if code == 0 && status == "" && codeNode.Type == ojson.String {
		status = strings.TrimSpace(codeNode.Str)
	}
	return helps.MapGoogleRPCStatusToHTTP(code, status)
}

func antigravityHeaderValue(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if v := strings.TrimSpace(headers.Get(name)); v != "" {
		return v
	}
	for k, vals := range headers {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			if v := strings.TrimSpace(vals[0]); v != "" {
				return v
			}
		}
	}
	return ""
}

// antigravityInBandSSEHeaders retains only diagnostic headers from an HTTP 200
// SSE response so mid-stream in-band error frames log Sherlog/Trace IDs without
// inheriting any initial HTTP 200 Retry-After header.
func antigravityInBandSSEHeaders(headers http.Header) http.Header {
	sherlogLink := antigravityHeaderValue(headers, "X-Goog-Sherlog-Link")
	traceID := antigravityHeaderValue(headers, "X-Cloudaicompanion-Trace-Id")
	if sherlogLink == "" && traceID == "" {
		return nil
	}
	filtered := make(http.Header, 2)
	if sherlogLink != "" {
		filtered.Set("X-Goog-Sherlog-Link", sherlogLink)
	}
	if traceID != "" {
		filtered.Set("X-Cloudaicompanion-Trace-Id", traceID)
	}
	return filtered
}

func logAntigravityUpstreamDiagnostics(auth *cliproxyauth.Auth, statusCode int, headers http.Header, body []byte) {
	sherlogLink := antigravityHeaderValue(headers, "X-Goog-Sherlog-Link")
	traceID := antigravityHeaderValue(headers, "X-Cloudaicompanion-Trace-Id")
	paID := helps.ExtractAntigravityAIPolicyRequiredID(body)
	validation := helps.ExtractAntigravityValidationRequired(body)
	if sherlogLink == "" && traceID == "" && paID == "" && len(validation) == 0 {
		return
	}
	fields := log.Fields{
		"status": statusCode,
	}
	if auth != nil {
		if authID := strings.TrimSpace(auth.ID); authID != "" {
			fields["auth_id"] = authID
		}
	}
	if sherlogLink != "" {
		fields["sherlog_link"] = logging.RedactCredentialSecrets(sherlogLink)
	}
	if traceID != "" {
		fields["trace_id"] = traceID
	}
	if paID != "" {
		fields["pa_id"] = paID
	}
	if len(validation) > 0 {
		fields["validation_required"] = validation
	}
	log.WithFields(fields).Warn("antigravity executor: upstream error diagnostics")
}

// applyAntigravityUpstreamError performs shared executor-side bookkeeping for
// an Antigravity upstream error (either an HTTP non-2xx response or an HTTP 2xx
// in-band JSON error frame): diagnostic header/pa_id logging, 429 cooldown and
// credits handling, invalid-signature replay invalidation, 403 TOS/pool
// eviction, and 401/402 idle transport eviction.
func antigravityFailedAICodeToken(usingAICode bool, req *http.Request) string {
	if !usingAICode {
		return ""
	}
	return antigravityBearerTokenFromRequest(req)
}

func (e *AntigravityExecutor) applyAntigravityUpstreamError(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	upstreamModel string,
	useCredits bool,
	replayScope antigravityReasoningReplayScope,
	statusCode int,
	headers http.Header,
	body []byte,
	failedAICodeToken ...string,
) error {
	logAntigravityUpstreamDiagnostics(auth, statusCode, headers, body)
	if statusCode == http.StatusTooManyRequests {
		if _, _, requestTerminal := helps.ParseAntigravityPolicyError(body); !requestTerminal {
			if err429 := e.applyAntigravity429State(ctx, auth, upstreamModel, useCredits, headers, body); err429 != nil {
				return err429
			}
		}
	}
	if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, replayScope, statusCode, body); errClear != nil {
		// Report the upstream failure rather than the cleanup failure.
		logAntigravityReasoningReplayDegraded(ctx, replayScope, "invalidate", errClear)
	}
	var cfg *config.Config
	if e != nil {
		cfg = e.cfg
	}
	_, policyCredTerm, policyReqTerm := parseAntigravityPolicyErrorForStatus(statusCode, body)
	requestOnlyPolicy := policyReqTerm && !policyCredTerm
	if !policyReqTerm && !antigravityCoolingDisabled(auth, cfg) &&
		(statusCode == http.StatusPaymentRequired || (useCredits && antigravityHasExplicitCreditsBalanceExhaustedReason(body))) {
		markAntigravityCreditsPermanentlyDisabled(auth)
	}
	switch statusCode {
	case http.StatusForbidden:
		if !requestOnlyPolicy {
			e.applyAntigravityForbiddenState(cfg, auth, body)
		}
	case http.StatusUnauthorized:
		if !requestOnlyPolicy {
			if e != nil && len(failedAICodeToken) > 0 {
				if rejectedToken := strings.TrimSpace(failedAICodeToken[0]); rejectedToken != "" {
					e.invalidateAICodeAccessToken(auth, rejectedToken)
				}
			}
			closeAntigravityAuthIdleTransports(auth)
		}
	case http.StatusPaymentRequired:
		if !requestOnlyPolicy {
			closeAntigravityAuthIdleTransports(auth)
		}
	default:
		if policyCredTerm {
			closeAntigravityAuthIdleTransports(auth)
		}
	}
	errStatus := newAntigravityStatusErrWithHeaders(statusCode, headers, body)
	if statusCode == http.StatusNotFound &&
		errStatus.retryAfter == nil &&
		!errStatus.requestStop &&
		!policyCredTerm && !policyReqTerm &&
		!antigravityCoolingDisabled(auth, cfg) &&
		!e.matchesAnyRequestScopedErrorRule(ctx, auth, statusCode, body) &&
		helps.IsAntigravityTransientNotFoundError(statusCode, body) {
		if delay, okDelay := recordAntigravityTransientNotFoundBackoff(auth, upstreamModel, antigravityTransientNotFoundNow()); okDelay && delay > 0 {
			d := delay
			errStatus.retryAfter = &d
		}
	}
	return errStatus
}

func (e *AntigravityExecutor) applyAntigravityUpstreamStopError(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	upstreamModel string,
	useCredits bool,
	replayScope antigravityReasoningReplayScope,
	statusCode int,
	headers http.Header,
	body []byte,
	failedAICodeToken ...string,
) error {
	errUpstream := e.applyAntigravityUpstreamError(ctx, auth, upstreamModel, useCredits, replayScope, statusCode, headers, body, failedAICodeToken...)
	if sErr, ok := errUpstream.(statusErr); ok {
		sErr.requestStop = true
		return sErr
	}
	return errUpstream
}

func (e *AntigravityExecutor) maybeRefreshAntigravityCreditsHint(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) {
	if e == nil || isAntigravityAuthDisabled(auth) || !antigravityCreditsRetryEnabled(e.cfg) || antigravityCoolingDisabled(auth, e.cfg) {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return
	}
	if _, current := advanceAntigravityCreditsRefreshRegistry(auth, false); !current {
		return
	}
	if hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(auth); ok && cliproxyauth.IsAntigravityCreditsHintFresh(hint, time.Now()) {
		return
	}
	if strings.TrimSpace(accessToken) == "" {
		accessToken = metaStringValue(auth.Metadata, "access_token")
	}
	if strings.TrimSpace(accessToken) == "" {
		return
	}

	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("antigravity executor: home kv best-effort refresh lock failed prefix=cpa:antigravity:*: %v", errClient)
			return
		}
		written, errSetNX := client.KVSetNX(context.Background(), antigravityCreditsRefreshLockKey(authID, cliproxyauth.AntigravityCreditsScope(auth)), []byte("1"), antigravityCreditsHintRefreshInterval)
		if errSetNX != nil {
			log.Errorf("antigravity executor: home kv best-effort refresh lock failed prefix=cpa:antigravity:*: %v", errSetNX)
			return
		}
		if !written {
			return
		}
		e.queueAntigravityCreditsRefresh(ctx, auth, accessToken, antigravityCreditsHintRefreshTimeout)
		return
	}

	e.queueAntigravityCreditsRefresh(ctx, auth, accessToken, antigravityCreditsHintRefreshTimeout)
}

func advanceAntigravityCreditsRefreshRegistry(auth *cliproxyauth.Auth, ensureState bool) (*antigravityCreditsHintRefreshState, bool) {
	if auth == nil {
		return nil, false
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return nil, false
	}
	refreshScope := cliproxyauth.AntigravityCreditsScope(auth)
	refreshKey := antigravityCreditsRefreshKeyForScope(authID, refreshScope)
	registryValue, _ := antigravityCreditsRefreshRegistries.LoadOrStore(authID, &antigravityCreditsRefreshRegistry{})
	registry, okRegistry := registryValue.(*antigravityCreditsRefreshRegistry)
	if !okRegistry || registry == nil {
		antigravityCreditsRefreshRegistries.Delete(authID)
		return nil, false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if auth.RegistrationEpoch < registry.currentEpoch ||
		(registry.currentScope != "" && registry.currentScope != refreshScope &&
			antigravityCreditsScopeIsOlder(auth.RegistrationEpoch, auth.CreatedAt, auth.UpdatedAt, registry.currentEpoch, registry.currentCreatedAt, registry.currentUpdatedAt)) {
		return nil, false
	}
	if registry.currentScope != refreshScope {
		registry.currentEpoch = auth.RegistrationEpoch
		registry.currentCreatedAt = auth.CreatedAt
		registry.currentUpdatedAt = auth.UpdatedAt
		registry.currentScope = refreshScope
	} else {
		if auth.RegistrationEpoch > registry.currentEpoch {
			registry.currentEpoch = auth.RegistrationEpoch
		}
		if auth.CreatedAt.After(registry.currentCreatedAt) {
			registry.currentCreatedAt = auth.CreatedAt
		}
		if auth.UpdatedAt.After(registry.currentUpdatedAt) {
			registry.currentUpdatedAt = auth.UpdatedAt
		}
	}
	for key, oldState := range registry.states {
		if key == refreshKey {
			continue
		}
		if oldState == nil {
			delete(registry.states, key)
			continue
		}
		oldState.mu.Lock()
		if !antigravityCreditsScopeIsOlder(auth.RegistrationEpoch, auth.CreatedAt, auth.UpdatedAt, oldState.registrationEpoch, oldState.createdAt, oldState.updatedAt) {
			oldState.superseded = true
			if oldState.task != nil {
				oldState.task.cancel()
			}
			if oldState.shadowCancel != nil {
				oldState.shadowCancel()
			}
			antigravityCreditsHintRefreshByID.CompareAndDelete(key, oldState)
			delete(registry.states, key)
			oldState.registrationEpoch = auth.RegistrationEpoch
		}
		oldState.mu.Unlock()
	}
	if !ensureState {
		return nil, true
	}
	state := &antigravityCreditsHintRefreshState{
		registrationEpoch: auth.RegistrationEpoch,
		createdAt:         auth.CreatedAt,
		updatedAt:         auth.UpdatedAt,
		scope:             refreshScope,
	}
	if existing, loaded := antigravityCreditsHintRefreshByID.LoadOrStore(refreshKey, state); loaded {
		if cast, ok := existing.(*antigravityCreditsHintRefreshState); ok && cast != nil {
			state = cast
		} else {
			antigravityCreditsHintRefreshByID.Delete(refreshKey)
			antigravityCreditsHintRefreshByID.Store(refreshKey, state)
		}
	}
	if registry.states == nil {
		registry.states = make(map[string]*antigravityCreditsHintRefreshState)
	}
	registry.states[refreshKey] = state
	return state, true
}

func (e *AntigravityExecutor) queueAntigravityCreditsRefresh(ctx context.Context, auth *cliproxyauth.Auth, accessToken string, timeout time.Duration) {
	if e == nil || isAntigravityAuthDisabled(auth) || !antigravityCreditsRetryEnabled(e.cfg) || (ctx != nil && ctx.Err() != nil) {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" || strings.TrimSpace(accessToken) == "" {
		return
	}
	state, current := advanceAntigravityCreditsRefreshRegistry(auth, true)
	if !current || state == nil {
		return
	}

	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	state.mu.Lock()
	scope := cliproxyauth.AntigravityCreditsScope(auth)
	if state.superseded || ctx.Err() != nil {
		state.mu.Unlock()
		return
	}
	oldTask := state.task
	if state.scope == "" {
		state.registrationEpoch = auth.RegistrationEpoch
		state.createdAt = auth.CreatedAt
		state.updatedAt = auth.UpdatedAt
		state.scope = scope
	} else if state.scope != scope {
		state.mu.Unlock()
		return
	} else {
		if auth.CreatedAt.After(state.createdAt) {
			state.createdAt = auth.CreatedAt
		}
		if auth.UpdatedAt.After(state.updatedAt) {
			state.updatedAt = auth.UpdatedAt
		}
		if oldTask != nil {
			if oldTask.isActive() {
				state.mu.Unlock()
				return
			}
			if oldTask.lifecycle.Err() != nil {
				state.lastAttempt = time.Time{}
			}
			state.task = nil
		}
	}
	if !state.lastAttempt.IsZero() && now.Sub(state.lastAttempt) < antigravityCreditsHintRefreshInterval {
		state.mu.Unlock()
		if oldTask != nil {
			oldTask.cancel()
		}
		return
	}

	lifecycle := cliproxyexecutor.WithUpstreamAttemptTracker(cliproxyauth.DetachExecutionAuthRefresh(ctx))
	var (
		taskCtx       context.Context
		cancelTask    context.CancelFunc
		refreshCtx    context.Context
		cancelRefresh context.CancelFunc
	)
	if timeout > 0 {
		// Keep the existing independent warm-hint budget and transport selection
		// while preserving non-cancellation context values and excluding
		// execution-scoped request proxy overrides.
		// taskCtx carries no timeout deadline so post-connection v1alpha quota
		// probes are cancelled only on task superseding or shutdown.
		lifecycle = detachedAntigravityCredentialContext(lifecycle)
		taskCtx, cancelTask = context.WithCancel(lifecycle)
		refreshCtx, cancelRefresh = context.WithTimeout(taskCtx, timeout)
	} else {
		// Optional post-refresh work still follows the caller's lifecycle; keep
		// taskCtx cancel-only (no deadline) for v1alpha probes and refreshCtx
		// bounded for legacy v1internal loadCodeAssist warm-hint probes.
		baseCtx := cliproxyexecutor.WithoutRequestProxyURL(lifecycle)
		taskCtx, cancelTask = context.WithCancel(baseCtx)
		refreshCtx, cancelRefresh = context.WithTimeout(taskCtx, antigravityCreditsHintRefreshTimeout)
	}
	cancelAll := func() {
		cancelRefresh()
		cancelTask()
	}
	task := &antigravityCreditsRefreshTask{
		state:     state,
		ctx:       refreshCtx,
		taskCtx:   taskCtx,
		lifecycle: lifecycle,
		cancel:    cancelAll,
		done:      make(chan struct{}),
	}
	state.task = task
	state.lastAttempt = now
	state.mu.Unlock()
	if oldTask != nil {
		oldTask.cancel()
	}
	authCopy := auth.Clone()

	go func() {
		defer close(task.done)
		defer task.cancel()
		var shadowLaunch func()
		defer func() {
			state.mu.Lock()
			if state.task == task {
				state.task = nil
				if task.lifecycle.Err() != nil {
					state.lastAttempt = time.Time{}
				}
			}
			state.mu.Unlock()
			if shadowLaunch != nil {
				shadowLaunch()
			}
		}()
		shadowLaunch = e.updateAntigravityCreditsBalanceForTaskWithShadow(task.ctx, authCopy, accessToken, task)
	}()
}

func (e *AntigravityExecutor) updateAntigravityCreditsBalance(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) {
	e.updateAntigravityCreditsBalanceForTask(ctx, auth, accessToken, nil)
}

// newAntigravityAICodeCreditsProbeHTTPClient builds a dedicated isolated
// proxy-aware HTTP/1.1 no-ALPN client for v1alpha:fetchQuotaStatus probes so
// background credits checks never share connections with inference streams and
// never follow HTTP redirects.
func newAntigravityAICodeCreditsProbeHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) (clientOut *http.Client, cleanup func()) {
	client, cleanup := newAntigravityOAuthHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, 0)
	if client == nil {
		client = &http.Client{}
	}
	probeClient := *client
	probeClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return httptransport.Decorate(ctx, &probeClient), cleanup
}

type antigravityAICodeQuotaShadowResult struct {
	ran          bool
	available    bool
	hasCredit    bool
	creditAmount int64
	minAmount    int64
	err          error
}

func (e *AntigravityExecutor) fetchAntigravityAICodeQuotaStatus(
	probeCtx context.Context,
	auth *cliproxyauth.Auth,
	selection cliproxyauth.AntigravityModelSelection,
	usePreprod bool,
) (*sdkAuth.AICodeQuotaStatusResponse, string, string, sdkAuth.AntigravityProbeStatus, error) {
	if errDenied := cachedAntigravityAICodeBareDenial(auth); errDenied != nil {
		return nil, "", "", sdkAuth.AntigravityProbeStatusBackendPermissionDenied, errDenied
	}
	if now := antigravityNow(); e.isInAICodeScopeCooldown(auth, now) {
		e.warnSignOutMissingAICodeScopeIfEnabled(probeCtx, auth, antigravityAICodeCacheKey(auth), selection.AICodeExperimentFlags, now)
		return nil, "", "", sdkAuth.AntigravityProbeStatusScopeInsufficient, errAICodeScopeMissing
	}
	if e.isAICodeLocationBlocked(auth) {
		return nil, "", "", sdkAuth.AntigravityProbeStatusLocationNotEligible, errAICodeLocationNotEligible
	}
	// Bound only credential acquisition; keep probeCtx free of any post-connection timeout deadline.
	tokenCtx, cancelToken := context.WithTimeout(probeCtx, antigravityCreditsHintRefreshTimeout)
	defer cancelToken()
	aicodeToken, errMint := e.ensureAICodeAccessTokenWithFlags(tokenCtx, auth, selection.AICodeExperimentFlags)
	if errMint != nil {
		if errors.Is(errMint, errAICodeScopeMissing) || isAntigravityAICodeScopeMissingError(errMint) {
			return nil, "", "", sdkAuth.AntigravityProbeStatusScopeInsufficient, errAICodeScopeMissing
		}
		if _, terminal := errors.AsType[antigravity.TerminalOAuthGrantError](errMint); terminal {
			return nil, "", "", sdkAuth.AntigravityProbeStatusAuthError, errMint
		}
		log.Debugf("antigravity executor: aicode token mint for fetchQuotaStatus failed: %v", errMint)
		return nil, "", "", sdkAuth.AntigravityProbeStatusTransientError, errMint
	}
	if strings.TrimSpace(aicodeToken) == "" {
		return nil, "", "", sdkAuth.AntigravityProbeStatusTransientError, errors.New("empty aicode access token")
	}

	aicodeBaseURL, _ := resolveAntigravityAICodeBaseURLWithPreprod(auth, usePreprod)
	projectID := antigravityProjectIDFromAuth(auth)
	quotaProject := helps.AntigravityAICodeQuotaProject(auth, projectID)
	userTier := resolveAntigravityUserTierWithSelection(auth, selection)

	quotaClient, cleanupQuotaClient := newAntigravityAICodeCreditsProbeHTTPClient(probeCtx, e.cfg, auth)
	defer cleanupQuotaClient()
	tracedClient := helps.WithAntigravityHTTPClientTrace(quotaClient, auth, "credits_query")

	quotaResp, status, errFetch := sdkAuth.FetchAICodeQuotaStatus(probeCtx, sdkAuth.AICodeProbeRequest{
		BaseURL:      aicodeBaseURL,
		AccessToken:  aicodeToken,
		QuotaProject: quotaProject,
		UserAgent:    resolveLoadCodeAssistUserAgent(auth, e.cfg),
		AuthMode:     helps.AntigravityAuthMode(auth),
		HTTPClient:   tracedClient,
	})
	return quotaResp, userTier, aicodeToken, status, errFetch
}

func extractAICodeGoogleOneCredit(quotaResp *sdkAuth.AICodeQuotaStatusResponse) (creditAmount, minAmount int64, hasCredit, available bool) {
	if quotaResp == nil {
		return 0, 0, false, false
	}
	for _, credit := range quotaResp.AvailableCredits {
		if !strings.EqualFold(credit.CreditType, "GOOGLE_ONE_AI") && credit.CreditType != "1" {
			continue
		}
		if credit.MinimumUsableCreditAmt < 0 {
			continue
		}
		return credit.CreditAmount, credit.MinimumUsableCreditAmt, true,
			antigravityCreditsInt64AmountsAvailable(credit.CreditAmount, credit.MinimumUsableCreditAmt)
	}
	if quotaResp.OverageInfo != nil {
		return 0, 0, false, quotaResp.OverageInfo.Enabled
	}
	return 0, 0, false, false
}

func (e *AntigravityExecutor) shadowProbeAntigravityCreditsViaAICode(
	probeCtx context.Context,
	auth *cliproxyauth.Auth,
	selection cliproxyauth.AntigravityModelSelection,
	usePreprod bool,
	runIfCurrentShadow func(func()),
) antigravityAICodeQuotaShadowResult {
	result := antigravityAICodeQuotaShadowResult{ran: true}
	aicodeLocGen := e.aicodeLocationBlockedGeneration(auth)
	quotaResp, _, _, status, errFetch := e.fetchAntigravityAICodeQuotaStatus(probeCtx, auth, selection, usePreprod)
	if errFetch != nil {
		if status == sdkAuth.AntigravityProbeStatusForbidden {
			var httpErr *antigravity.HTTPStatusError
			if errors.As(errFetch, &httpErr) {
				if violation := parseAntigravityTOSViolationForStatus(httpErr.StatusCode(), httpErr.Body); violation != nil {
					log.WithFields(log.Fields{
						"auth_id": antigravityAuthID(auth),
						"probe":   helps.AntigravityAICodeFlagDarkLaunchQuotaStatus,
						"reason":  violation.Reason,
					}).Warn("antigravity executor: dark-launch fetchQuotaStatus shadow probe observed 403 TOS_VIOLATION; leaving production TOS pause state to authoritative probes")
				}
			}
		} else if status == sdkAuth.AntigravityProbeStatusScopeInsufficient && !errors.Is(errFetch, errAICodeScopeMissing) {
			runIfCurrentShadow(func() {
				e.markAICodeScopeMissingWithContext(probeCtx, auth, antigravityAICodeCacheKey(auth), selection.AICodeExperimentFlags, antigravityNow())
			})
		} else if status == sdkAuth.AntigravityProbeStatusLocationNotEligible && !errors.Is(errFetch, errAICodeLocationNotEligible) {
			detectedLoc := ""
			var httpErr *antigravity.HTTPStatusError
			if errors.As(errFetch, &httpErr) {
				detectedLoc, _ = helps.ParseAntigravityLocationNotEligible(httpErr.StatusCode(), httpErr.Body)
			}
			runIfCurrentShadow(func() {
				e.markAICodeLocationBlocked(auth, detectedLoc)
			})
		}
		result.err = errFetch
		log.Debugf("antigravity executor: dark-launch fetchQuotaStatus shadow probe error (status=%d): %v", status, errFetch)
		return result
	}
	if quotaResp == nil {
		result.err = errors.New("empty fetchQuotaStatus response")
		return result
	}
	e.clearAICodeLocationBlockedIfGeneration(auth, aicodeLocGen)
	result.creditAmount, result.minAmount, result.hasCredit, result.available = extractAICodeGoogleOneCredit(quotaResp)
	return result
}

// launchAntigravityAICodeShadowProbe starts an asynchronous, read-only dark-launch
// fetchQuotaStatus probe decoupled from state.task, using its own per-auth
// shadowInFlight deduplication slot and cancelable context so a hung shadow probe
// can never block subsequent authoritative credits refreshes.
func (e *AntigravityExecutor) launchAntigravityAICodeShadowProbe(
	lifecycleCtx context.Context,
	state *antigravityCreditsHintRefreshState,
	auth *cliproxyauth.Auth,
	selection cliproxyauth.AntigravityModelSelection,
	usePreprod bool,
	authAvailable bool,
	authCredit float64,
	authMin float64,
) {
	if e == nil || isAntigravityAuthDisabled(auth) || !antigravityCreditsRetryEnabled(e.cfg) {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return
	}
	if lifecycleCtx == nil {
		lifecycleCtx = context.Background()
	}
	if lifecycleCtx.Err() != nil {
		return
	}
	if state == nil {
		var current bool
		state, current = advanceAntigravityCreditsRefreshRegistry(auth, true)
		if !current || state == nil {
			return
		}
	}
	scope := cliproxyauth.AntigravityCreditsScope(auth)
	refreshKey := antigravityCreditsRefreshKeyForScope(authID, scope)

	state.mu.Lock()
	current, _ := antigravityCreditsHintRefreshByID.Load(refreshKey)
	if state.superseded || current != state || state.registrationEpoch != auth.RegistrationEpoch || state.scope != scope || state.shadowInFlight || lifecycleCtx.Err() != nil {
		state.mu.Unlock()
		return
	}
	baseShadowCtx := util.WithSessionID(cliproxyexecutor.WithoutRequestProxyURL(lifecycleCtx), "")
	shadowCtx, shadowCancel := context.WithCancel(baseShadowCtx)
	shadowDone := make(chan struct{})
	state.shadowInFlight = true
	state.shadowCancel = shadowCancel
	state.shadowDone = shadowDone
	state.mu.Unlock()

	authCopy := auth.Clone()
	runIfCurrentShadow := func(fn func()) {
		state.mu.Lock()
		defer state.mu.Unlock()
		cur, _ := antigravityCreditsHintRefreshByID.Load(refreshKey)
		if state.superseded || cur != state || state.registrationEpoch != authCopy.RegistrationEpoch || state.scope != scope || shadowCtx.Err() != nil {
			return
		}
		fn()
	}

	go func() {
		defer close(shadowDone)
		defer shadowCancel()
		defer func() {
			state.mu.Lock()
			if state.shadowDone == shadowDone {
				state.shadowInFlight = false
				state.shadowCancel = nil
				state.shadowDone = nil
			}
			state.mu.Unlock()
		}()
		shadowResult := e.shadowProbeAntigravityCreditsViaAICode(shadowCtx, authCopy, selection, usePreprod, runIfCurrentShadow)
		if shadowResult.err != nil || shadowResult.available != authAvailable {
			log.Debugf(
				"antigravity executor: dark-launch fetchQuotaStatus shadow diff for %s: shadow=(available=%v hasCredit=%v amount=%d min=%d err=%v) authoritative=(available=%v amount=%v min=%v)",
				authID, shadowResult.available, shadowResult.hasCredit, shadowResult.creditAmount, shadowResult.minAmount, shadowResult.err,
				authAvailable, authCredit, authMin,
			)
		}
	}()
}

func (e *AntigravityExecutor) updateAntigravityCreditsBalanceViaAICode(
	probeCtx context.Context,
	auth *cliproxyauth.Auth,
	selection cliproxyauth.AntigravityModelSelection,
	usePreprod bool,
	isCurrentTask func() bool,
	runIfCurrentTask func(func()),
	publish func(*antigravityCreditsBalance, cliproxyauth.AntigravityCreditsHint),
) bool {
	aicodeLocGen := e.aicodeLocationBlockedGeneration(auth)
	quotaResp, userTier, usedAICodeToken, status, errFetch := e.fetchAntigravityAICodeQuotaStatus(probeCtx, auth, selection, usePreprod)
	if errFetch != nil {
		if errors.Is(errFetch, antigravity.ErrInvalidAICodeToken) || cliproxyauth.IsRequestStopError(errFetch) {
			return true
		}
		switch status {
		case sdkAuth.AntigravityProbeStatusForbidden:
			var httpErr *antigravity.HTTPStatusError
			if errors.As(errFetch, &httpErr) && parseAntigravityTOSViolationForStatus(httpErr.StatusCode(), httpErr.Body) != nil {
				runIfCurrentTask(func() {
					e.applyAntigravityTOSState(e.cfg, auth, httpErr.Body)
				})
			}
			return true
		case sdkAuth.AntigravityProbeStatusBackendPermissionDenied:
			var httpErr *antigravity.HTTPStatusError
			if errors.As(errFetch, &httpErr) {
				runIfCurrentTask(func() {
					rememberAntigravityAICodeWireDenial(auth, true, httpErr.StatusCode(), httpErr.Body, false)
				})
			}
			return true
		case sdkAuth.AntigravityProbeStatusAuthError:
			if strings.TrimSpace(usedAICodeToken) != "" {
				runIfCurrentTask(func() {
					e.evictRejectedAICodeAccessToken(auth, usedAICodeToken)
				})
			}
			return true
		case sdkAuth.AntigravityProbeStatusScopeInsufficient:
			if !errors.Is(errFetch, errAICodeScopeMissing) {
				runIfCurrentTask(func() {
					e.markAICodeScopeMissingWithContext(probeCtx, auth, antigravityAICodeCacheKey(auth), selection.AICodeExperimentFlags, antigravityNow())
				})
			}
			return true
		case sdkAuth.AntigravityProbeStatusLocationNotEligible:
			if !errors.Is(errFetch, errAICodeLocationNotEligible) {
				detectedLoc := ""
				var httpErr *antigravity.HTTPStatusError
				if errors.As(errFetch, &httpErr) {
					detectedLoc, _ = helps.ParseAntigravityLocationNotEligible(httpErr.StatusCode(), httpErr.Body)
				}
				runIfCurrentTask(func() {
					e.markAICodeLocationBlocked(auth, detectedLoc)
				})
			}
			return true
		case sdkAuth.AntigravityProbeStatusRateLimited:
			return true
		}
		var httpErr *antigravity.HTTPStatusError
		if errors.As(errFetch, &httpErr) && httpErr.StatusCode() == http.StatusPaymentRequired {
			return true
		}
		log.Debugf("antigravity executor: fetchQuotaStatus failed (status=%d): %v", status, errFetch)
		return !isCurrentTask()
	}
	if quotaResp == nil {
		return !isCurrentTask()
	}
	e.clearAICodeLocationBlockedIfGeneration(auth, aicodeLocGen)

	creditAmt, minAmt, hasCredit, available := extractAICodeGoogleOneCredit(quotaResp)
	if hasCredit {
		creditFloat := float64(creditAmt)
		minFloat := float64(minAmt)
		bal := antigravityCreditsBalance{
			CreditAmount:         creditFloat,
			MinCreditAmount:      minFloat,
			CreditAmountInt64:    creditAmt,
			MinCreditAmountInt64: minAmt,
			ExactInt64:           true,
			PaidTierID:           userTier,
			Known:                true,
		}
		publish(&bal, cliproxyauth.AntigravityCreditsHint{
			Known:           true,
			Available:       available,
			CreditAmount:    creditFloat,
			MinCreditAmount: minFloat,
			PaidTierID:      userTier,
			UpdatedAt:       time.Now(),
		})
		return true
	}
	publish(nil, cliproxyauth.AntigravityCreditsHint{
		Known:      true,
		Available:  available,
		PaidTierID: userTier,
		UpdatedAt:  time.Now(),
	})
	return true
}

func (e *AntigravityExecutor) updateAntigravityCreditsBalanceForTask(ctx context.Context, auth *cliproxyauth.Auth, accessToken string, task *antigravityCreditsRefreshTask) {
	if shadowLaunch := e.updateAntigravityCreditsBalanceForTaskWithShadow(ctx, auth, accessToken, task); shadowLaunch != nil {
		shadowLaunch()
	}
}

func (e *AntigravityExecutor) updateAntigravityCreditsBalanceForTaskWithShadow(ctx context.Context, auth *cliproxyauth.Auth, accessToken string, task *antigravityCreditsRefreshTask) func() {
	if cachedAntigravityAICodeBareDenial(auth) != nil {
		return nil
	}
	if e == nil || isAntigravityAuthDisabled(auth) || !antigravityCreditsRetryEnabled(e.cfg) || strings.TrimSpace(auth.ID) == "" {
		return nil
	}

	reqCtx := ctx
	if reqCtx != nil {
		// Credits balance refreshes are credential-scoped background probes;
		// explicitly clearing the session ID prevents custom header expansion
		// from touching a caller's pooled *gin.Context or leaking session IDs,
		// and installing an independent attempt tracker ensures background OAuth
		// failures never taint a foreground request's UpstreamAttempted state.
		reqCtx = util.WithSessionID(reqCtx, "")
	} else {
		reqCtx = context.Background()
	}
	reqCtx = cliproxyexecutor.WithUpstreamAttemptTracker(reqCtx)

	// probeCtx has no timeout deadline for established v1alpha:fetchQuotaStatus
	// connections and cancels only on task superseding or shutdown.
	probeCtx := reqCtx
	if task != nil && task.taskCtx != nil {
		probeCtx = cliproxyexecutor.WithUpstreamAttemptTracker(util.WithSessionID(task.taskCtx, ""))
	}

	authID := strings.TrimSpace(auth.ID)
	isCurrentTaskForCtx := func(checkCtx context.Context) bool {
		if task != nil {
			state := task.state
			state.mu.Lock()
			refreshKey := antigravityCreditsRefreshKeyForScope(authID, state.scope)
			current, _ := antigravityCreditsHintRefreshByID.Load(refreshKey)
			valid := !state.superseded && current == state && state.task == task && state.registrationEpoch == auth.RegistrationEpoch && state.scope == cliproxyauth.AntigravityCreditsScope(auth)
			state.mu.Unlock()
			if !valid {
				return false
			}
		}
		return checkCtx.Err() == nil
	}
	runIfCurrentTaskForCtx := func(checkCtx context.Context, fn func()) {
		if task != nil {
			state := task.state
			state.mu.Lock()
			defer state.mu.Unlock()
			refreshKey := antigravityCreditsRefreshKeyForScope(authID, state.scope)
			current, _ := antigravityCreditsHintRefreshByID.Load(refreshKey)
			if state.superseded || current != state || state.task != task || state.registrationEpoch != auth.RegistrationEpoch || state.scope != cliproxyauth.AntigravityCreditsScope(auth) {
				return
			}
		}
		if checkCtx.Err() != nil {
			return
		}
		fn()
	}
	runIfCurrentTask := func(fn func()) {
		runIfCurrentTaskForCtx(reqCtx, fn)
	}
	isCurrentAICodeTask := func() bool {
		return isCurrentTaskForCtx(probeCtx)
	}
	runIfCurrentAICodeTask := func(fn func()) {
		runIfCurrentTaskForCtx(probeCtx, fn)
	}
	publishWithGuard := func(guard func(func()), balance *antigravityCreditsBalance, hint cliproxyauth.AntigravityCreditsHint) {
		guard(func() {
			if balance != nil {
				// Persist hint before balance so concurrent Home KV cleanup (which
				// reads balance before hint) can never pair an older unavailable hint
				// with a newer balance. Skip writing balance if persisting the hint fails.
				if cliproxyauth.SetAntigravityCreditsHintForAuthBestEffort(auth, hint) {
					storeAntigravityCreditsBalanceBestEffort(auth, *balance)
					if hint.Available {
						clearAntigravityCreditsPermanentlyDisabled(auth)
					}
				}
				return
			}
			deleteAntigravityCreditsBalanceBestEffort(auth)
			cliproxyauth.SetAntigravityCreditsHintForAuth(auth, hint)
			if hint.Available {
				clearAntigravityCreditsPermanentlyDisabled(auth)
			}
		})
	}
	publish := func(balance *antigravityCreditsBalance, hint cliproxyauth.AntigravityCreditsHint) {
		publishWithGuard(runIfCurrentTask, balance, hint)
	}
	publishAICode := func(balance *antigravityCreditsBalance, hint cliproxyauth.AntigravityCreditsHint) {
		publishWithGuard(runIfCurrentAICodeTask, balance, hint)
	}

	selection := e.resolveAntigravityAICodeSnapshotSelection(probeCtx, auth)
	mode, useAICode, usePreprod := resolveAntigravityAICodeTarget(e.cfg, auth, selection)
	runShadowComparison := !useAICode &&
		mode == config.AntigravityAICodeEndpointModeAuto &&
		selection.AICodeFlagsLoaded &&
		selection.AICodeExperimentFlags[helps.AntigravityAICodeFlagDarkLaunchQuotaStatus]
	usedAICodeFallback := false
	if useAICode {
		if task != nil {
			task.v1AlphaInFlight.Store(true)
			defer task.v1AlphaInFlight.Store(false)
		}
		if e.updateAntigravityCreditsBalanceViaAICode(probeCtx, auth, selection, usePreprod, isCurrentAICodeTask, runIfCurrentAICodeTask, publishAICode) {
			return nil
		}
		if !isCurrentAICodeTask() {
			return nil
		}
		usedAICodeFallback = true
	}

	loadCtx := reqCtx
	loadRunIfCurrent := runIfCurrentTask
	loadPublish := publish
	if usedAICodeFallback {
		// Do not reuse the potentially expired initial timeout reqCtx on
		// v1alpha -> v1internal fallback: run loadCodeAssist on the cancel-only
		// taskCtx (cancelled only on superseding or shutdown), and bound only
		// OAuth credential acquisition if an access token must be refreshed.
		loadCtx = probeCtx
		loadRunIfCurrent = runIfCurrentAICodeTask
		loadPublish = publishAICode
	}

	token := strings.TrimSpace(accessToken)
	if token == "" {
		token = metaStringValue(auth.Metadata, "access_token")
	}
	expiry, expiryKnown := auth.ExpirationTime()
	needsTokenRefresh := token == ""
	if !needsTokenRefresh && expiryKnown && !expiry.IsZero() && !expiry.After(antigravityNow().Add(cliproxyauth.RefreshPolicyForConfig(e.cfg).AntigravityRequestWindow())) {
		needsTokenRefresh = true
	}
	if needsTokenRefresh {
		tokenCtx, cancelToken := context.WithTimeout(loadCtx, antigravityCreditsHintRefreshTimeout)
		refreshedToken, _, _, errToken := e.ensureAccessTokenWithOptions(tokenCtx, auth, false)
		cancelToken()
		if errToken == nil && strings.TrimSpace(refreshedToken) != "" {
			token = strings.TrimSpace(refreshedToken)
		} else {
			tokenExpired := expiryKnown && !expiry.IsZero() && !antigravityNow().Before(expiry)
			if token == "" || tokenExpired {
				log.Debugf("antigravity executor: loadCodeAssist token acquisition failed (fallback=%v, expired=%v): %v", usedAICodeFallback, tokenExpired, errToken)
				return nil
			}
		}
	}
	if token == "" {
		return nil
	}

	userAgent := resolveLoadCodeAssistUserAgent(auth, e.cfg)
	loadReqDoc := ojson.NewDocString("{}")
	_ = loadReqDoc.Set("metadata.ideType", "ANTIGRAVITY")
	_ = loadReqDoc.Set("mode", antigravity.LoadCodeAssistModeFullEligibilityCheck)
	loadReqBody := loadReqDoc.Bytes()
	baseURL := antigravityLoadCodeAssistBaseURL(auth)
	endpointURL := strings.TrimSuffix(baseURL, "/") + "/v1internal:loadCodeAssist"
	httpReq, errReq := http.NewRequestWithContext(loadCtx, http.MethodPost, endpointURL, bytes.NewReader(loadReqBody))
	if errReq != nil {
		log.Debugf("antigravity executor: create loadCodeAssist request error: %v", errReq)
		return nil
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", userAgent)
	if host := resolveHost(baseURL); host != "" {
		httpReq.Host = host
	}
	util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes, http.Header{})
	helps.ApplyAntigravityAccountTrack(httpReq, auth)
	if antigravity.ShouldOmitAntigravityUserProjectHeader(helps.AntigravityAuthMode(auth), endpointURL) {
		httpReq.Header.Del("X-Goog-User-Project")
	}
	antigravity.StripLocalAntigravityProjectHeader(httpReq.Header)

	httpClient := withAntigravityUserProjectRedirectGuard(newAntigravityHTTPClient(loadCtx, e.cfg, auth, 0), auth)
	httpResp, errDo := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "credits_query").Do(httpReq)
	if errDo != nil {
		log.Debugf("antigravity executor: loadCodeAssist request error: %v", errDo)
		return nil
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close loadCodeAssist response body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, antigravityLoadCodeAssistMaxResponseBytes+1))
	if errRead != nil || httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		if errRead == nil && httpResp.StatusCode == http.StatusForbidden && len(bodyBytes) <= antigravityLoadCodeAssistMaxResponseBytes {
			loadRunIfCurrent(func() {
				e.applyAntigravityTOSState(e.cfg, auth, bodyBytes)
			})
		}
		log.Debugf("antigravity executor: loadCodeAssist returned status %d, err=%v", httpResp.StatusCode, errRead)
		return nil
	}
	if len(bodyBytes) > antigravityLoadCodeAssistMaxResponseBytes {
		log.Debugf("antigravity executor: loadCodeAssist response exceeded %d bytes", antigravityLoadCodeAssistMaxResponseBytes)
		return nil
	}
	if !ojson.ValidBytes(bodyBytes) {
		log.Debugf("antigravity executor: loadCodeAssist returned invalid JSON")
		return nil
	}
	if rpcErr, hasErr := antigravity.ParseGoogleInBandRPCError(bodyBytes); hasErr {
		httpCode := antigravity.MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
		if parseAntigravityTOSViolationForStatus(httpCode, bodyBytes) != nil {
			loadRunIfCurrent(func() {
				e.applyAntigravityTOSState(e.cfg, auth, bodyBytes)
			})
		}
		log.Debugf("antigravity executor: loadCodeAssist returned in-band RPC error (%s)", rpcErr.Summary())
		return nil
	}
	if !ojson.ParseBytes(bodyBytes).IsObject() {
		log.Debugf("antigravity executor: loadCodeAssist returned non-object JSON")
		return nil
	}
	paidTierID := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(bodyBytes, "paidTier.id").String()))

	makeShadowLaunch := func(authAvailable bool, authCredit float64, authMin float64) func() {
		if !runShadowComparison || !isCurrentAICodeTask() {
			return nil
		}
		// Standalone dark-launch-aicode-quota-status is a read-only shadow
		// comparison probe launched asynchronously AFTER authoritative
		// loadCodeAssist finishes and releases state.task so it can never starve
		// or block subsequent authoritative refreshes or mutate production balance.
		var state *antigravityCreditsHintRefreshState
		lifecycleCtx := ctx
		if task != nil {
			state = task.state
			lifecycleCtx = task.lifecycle
		}
		return func() {
			e.launchAntigravityAICodeShadowProbe(lifecycleCtx, state, auth, selection, usePreprod, authAvailable, authCredit, authMin)
		}
	}

	credits := ojson.GetBytesNoCopy(bodyBytes, "paidTier.availableCredits")
	if credits.IsArray() {
		for _, credit := range credits.Array() {
			if !strings.EqualFold(credit.Get("creditType").String(), "GOOGLE_ONE_AI") {
				continue
			}
			rawCredit := strings.TrimSpace(credit.Get("creditAmount").String())
			creditAmount, errCA := strconv.ParseFloat(rawCredit, 64)
			if errCA != nil || math.IsNaN(creditAmount) || math.IsInf(creditAmount, 0) {
				continue
			}
			minField := credit.Get("minimumCreditAmountForUsage")
			rawMin := strings.TrimSpace(minField.String())
			minAmount := 0.0
			if minField.Type != ojson.Null && rawMin != "" {
				parsedMin, errMA := strconv.ParseFloat(rawMin, 64)
				if errMA != nil || math.IsNaN(parsedMin) || math.IsInf(parsedMin, 0) || parsedMin < 0 {
					continue
				}
				minAmount = parsedMin
			}
			bal := antigravityCreditsBalance{
				CreditAmount:    creditAmount,
				MinCreditAmount: minAmount,
				PaidTierID:      paidTierID,
				Known:           true,
			}
			available := antigravityCreditsAmountsAvailable(creditAmount, minAmount)
			if creditInt, errCI := strconv.ParseInt(rawCredit, 10, 64); errCI == nil {
				minInt := int64(0)
				okMinInt := true
				if minField.Type != ojson.Null && rawMin != "" {
					parsedMinInt, errMI := strconv.ParseInt(rawMin, 10, 64)
					if errMI != nil || parsedMinInt < 0 {
						okMinInt = false
					} else {
						minInt = parsedMinInt
					}
				}
				if okMinInt {
					bal.CreditAmountInt64 = creditInt
					bal.MinCreditAmountInt64 = minInt
					bal.ExactInt64 = true
					available = antigravityCreditsInt64AmountsAvailable(creditInt, minInt)
				}
			}
			loadPublish(&bal, cliproxyauth.AntigravityCreditsHint{
				Known:           true,
				Available:       available,
				CreditAmount:    creditAmount,
				MinCreditAmount: minAmount,
				PaidTierID:      paidTierID,
				UpdatedAt:       time.Now(),
			})
			return makeShadowLaunch(available, creditAmount, minAmount)
		}
	}
	loadPublish(nil, cliproxyauth.AntigravityCreditsHint{
		Known:      true,
		Available:  false,
		PaidTierID: paidTierID,
		UpdatedAt:  time.Now(),
	})
	return makeShadowLaunch(false, 0, 0)
}
func antigravityShouldBypassShortCooldown(ctx context.Context, cfg *config.Config) bool {
	return cliproxyauth.AntigravityCreditsRequested(ctx) && antigravityCreditsRetryEnabled(cfg)
}

func antigravityShortCooldownKey(auth *cliproxyauth.Auth, modelName string) string {
	if auth == nil {
		return ""
	}
	authID := strings.TrimSpace(auth.ID)
	modelName = strings.TrimSpace(modelName)
	if authID == "" || modelName == "" {
		return ""
	}
	return authID + "|" + cliproxyauth.AntigravityCreditsScope(auth) + "|" + modelName + "|sc"
}

func antigravityCreditsRefreshKeyForScope(authID, scope string) string {
	refreshKey := strings.TrimSpace(authID)
	if scope != "" {
		refreshKey += "|" + scope
	}
	return refreshKey
}

func antigravityCreditsRefreshKey(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	return antigravityCreditsRefreshKeyForScope(auth.ID, cliproxyauth.AntigravityCreditsScope(auth))
}

func newAntigravityCreditsCacheKey(authID, scope string) any {
	authID = strings.TrimSpace(authID)
	if scope == "" {
		return authID
	}
	return antigravityCreditsCacheScope{authID: authID, scope: scope}
}

func lockAntigravityCreditsScope(auth *cliproxyauth.Auth) (any, func(), bool) {
	noop := func() {}
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return nil, noop, false
	}
	authID := strings.TrimSpace(auth.ID)
	value, _ := antigravityCreditsCurrentScope.LoadOrStore(authID, &antigravityCreditsScopeState{})
	state, okState := value.(*antigravityCreditsScopeState)
	if !okState || state == nil {
		antigravityCreditsCurrentScope.Delete(authID)
		return lockAntigravityCreditsScope(auth)
	}
	state.mu.Lock()
	scope := cliproxyauth.AntigravityCreditsScope(auth)
	if state.scope != "" && state.scope != scope {
		if state.registrationEpoch > auth.RegistrationEpoch || (state.registrationEpoch == auth.RegistrationEpoch && state.createdAt.After(auth.CreatedAt)) || (state.registrationEpoch == auth.RegistrationEpoch && state.createdAt.Equal(auth.CreatedAt) && state.updatedAt.After(auth.UpdatedAt)) {
			state.mu.Unlock()
			return nil, noop, false
		}
	}
	if state.scope != scope {
		state.registrationEpoch = auth.RegistrationEpoch
		state.createdAt = auth.CreatedAt
		state.updatedAt = auth.UpdatedAt
		if prevScope := state.scope; prevScope != "" {
			for _, cache := range []*sync.Map{&antigravityCreditsFailureByAuth, &antigravityCreditsBalanceByAuth} {
				cache.Range(func(key, _ any) bool {
					if scoped, ok := key.(antigravityCreditsCacheScope); ok && scoped.authID == authID && scoped.scope != scope {
						cache.Delete(key)
					}
					if legacy, ok := key.(string); ok && legacy == authID {
						cache.Delete(key)
					}
					return true
				})
			}
			antigravityShortCooldownByAuth.Range(func(key, _ any) bool {
				if text, ok := key.(string); ok && strings.HasPrefix(text, authID+"|") {
					antigravityShortCooldownByAuth.Delete(key)
				}
				return true
			})
			antigravityTransientNotFoundBackoffByAuth.Range(func(key, _ any) bool {
				if scoped, ok := key.(antigravityTransientNotFoundBackoffKey); ok && scoped.authID == authID && scoped.scope != scope {
					antigravityTransientNotFoundBackoffByAuth.Delete(key)
				}
				return true
			})
		}
		state.scope = scope
	}
	return newAntigravityCreditsCacheKey(authID, scope), state.mu.Unlock, true
}

func antigravityTransientNotFoundKey(auth *cliproxyauth.Auth, modelName string) (antigravityTransientNotFoundBackoffKey, bool) {
	if auth == nil {
		return antigravityTransientNotFoundBackoffKey{}, false
	}
	authID := strings.TrimSpace(auth.ID)
	model := strings.ToLower(strings.TrimSpace(modelName))
	if authID == "" || model == "" {
		return antigravityTransientNotFoundBackoffKey{}, false
	}
	return antigravityTransientNotFoundBackoffKey{
		authID: authID,
		scope:  cliproxyauth.AntigravityCreditsScope(auth),
		model:  model,
	}, true
}

func recordAntigravityTransientNotFoundBackoff(auth *cliproxyauth.Auth, modelName string, now time.Time) (time.Duration, bool) {
	key, okKey := antigravityTransientNotFoundKey(auth, modelName)
	if !okKey {
		return 0, false
	}
	_, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return 0, false
	}
	defer unlock()

	now = now.UTC().Round(0)
	pruneExpiredAntigravityTransientNotFoundBackoff(now, key)
	level := 0
	if raw, okLoad := antigravityTransientNotFoundBackoffByAuth.Load(key); okLoad {
		if entry, okEntry := raw.(antigravityTransientNotFoundBackoffEntry); okEntry {
			if entry.windowUntil.After(now) {
				return entry.windowUntil.Sub(now), true
			}
			if !entry.windowUntil.IsZero() && now.Sub(entry.windowUntil) < antigravityTransientNotFoundBackoffIdleReset {
				level = entry.nextLevel
			}
		}
	}
	if level < 0 {
		level = 0
	}
	if level >= len(antigravityTransientNotFoundBackoffSteps) {
		level = len(antigravityTransientNotFoundBackoffSteps) - 1
	}
	duration := antigravityTransientNotFoundBackoffSteps[level]
	nextLevel := level + 1
	if nextLevel >= len(antigravityTransientNotFoundBackoffSteps) {
		nextLevel = len(antigravityTransientNotFoundBackoffSteps) - 1
	}
	antigravityTransientNotFoundBackoffByAuth.Store(key, antigravityTransientNotFoundBackoffEntry{
		windowUntil: now.Add(duration).UTC().Round(0),
		nextLevel:   nextLevel,
	})
	return duration, true
}

func pruneExpiredAntigravityTransientNotFoundBackoff(now time.Time, keepKey antigravityTransientNotFoundBackoffKey) {
	nowUnix := now.Unix()
	lastUnix := antigravityTransientNotFoundLastPruneUnix.Load()
	intervalSec := int64(antigravityTransientNotFoundBackoffIdleReset / time.Second)
	if lastUnix != 0 && nowUnix >= lastUnix && nowUnix-lastUnix < intervalSec {
		return
	}
	if !antigravityTransientNotFoundLastPruneUnix.CompareAndSwap(lastUnix, nowUnix) {
		return
	}
	antigravityTransientNotFoundBackoffByAuth.Range(func(k, v any) bool {
		key, okKey := k.(antigravityTransientNotFoundBackoffKey)
		if !okKey || key == keepKey {
			return true
		}
		entry, okEntry := v.(antigravityTransientNotFoundBackoffEntry)
		if !okEntry || entry.windowUntil.IsZero() || now.Sub(entry.windowUntil) >= antigravityTransientNotFoundBackoffIdleReset {
			antigravityTransientNotFoundBackoffByAuth.CompareAndDelete(k, v)
		}
		return true
	})
}

func clearAntigravityTransientNotFoundBackoff(auth *cliproxyauth.Auth, modelName string) {
	key, okKey := antigravityTransientNotFoundKey(auth, modelName)
	if !okKey {
		return
	}
	if _, okLoad := antigravityTransientNotFoundBackoffByAuth.Load(key); !okLoad {
		return
	}
	_, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return
	}
	defer unlock()
	antigravityTransientNotFoundBackoffByAuth.Delete(key)
}

func antigravityCreditsBalanceKey(authID string, scope ...string) string {
	key := "cpa:antigravity:credits-balance:" + strings.TrimSpace(authID)
	if len(scope) == 0 || scope[0] == "" {
		return key
	}
	return key + ":" + strings.ReplaceAll(scope[0], ":", "-")
}

func antigravityCreditsRefreshLockKey(authID string, scope ...string) string {
	key := "cpa:antigravity:credits-refresh-lock:" + strings.TrimSpace(authID)
	if len(scope) == 0 || scope[0] == "" {
		return key
	}
	return key + ":" + strings.ReplaceAll(scope[0], ":", "-")
}

func antigravityShortCooldownKVKey(auth *cliproxyauth.Auth, modelName string) string {
	if auth == nil {
		return ""
	}
	authID := strings.TrimSpace(auth.ID)
	modelName = strings.TrimSpace(modelName)
	if authID == "" || modelName == "" {
		return ""
	}
	scope := cliproxyauth.AntigravityCreditsScope(auth)
	if scope != "" {
		authID += ":" + strings.ReplaceAll(scope, ":", "-")
	}
	return "cpa:antigravity:short-cooldown:" + authID + ":" + homekv.HashKeyPart(modelName)
}

func antigravityCoolingDisabled(auth *cliproxyauth.Auth, cfg *config.Config) bool {
	return cliproxyauth.QuotaCooldownDisabledForAuthWithConfig(auth, cfg)
}

func antigravityIsInShortCooldown(auth *cliproxyauth.Auth, modelName string, now time.Time) (bool, time.Duration) {
	inCooldown, remaining, errCooldown := antigravityIsInShortCooldownRequired(context.Background(), auth, modelName, now)
	if errCooldown != nil {
		log.Errorf("antigravity executor: home kv cooldown read error: %v", errCooldown)
		return false, 0
	}
	return inCooldown, remaining
}

func antigravityIsInShortCooldownRequired(ctx context.Context, auth *cliproxyauth.Auth, modelName string, now time.Time) (bool, time.Duration, error) {
	if antigravityCoolingDisabled(auth, nil) {
		return false, 0, nil
	}
	_, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return false, 0, nil
	}
	defer unlock()
	kvKey := antigravityShortCooldownKVKey(auth, modelName)
	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return false, 0, errClient
		}
		if kvKey == "" {
			return false, 0, nil
		}
		raw, found, errGet := client.KVGet(ctx, kvKey)
		if errGet != nil || !found {
			return false, 0, errGet
		}
		untilNano, errParse := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if errParse != nil {
			return false, 0, errParse
		}
		remaining := time.Unix(0, untilNano).Sub(now)
		if remaining <= 0 {
			if _, errDel := client.KVDel(ctx, kvKey); errDel != nil {
				return false, 0, errDel
			}
			return false, 0, nil
		}
		return true, remaining, nil
	}

	key := antigravityShortCooldownKey(auth, modelName)
	if key == "" {
		return false, 0, nil
	}
	value, ok := antigravityShortCooldownByAuth.Load(key)
	if !ok {
		return false, 0, nil
	}
	until, ok := value.(time.Time)
	if !ok || until.IsZero() {
		antigravityShortCooldownByAuth.Delete(key)
		return false, 0, nil
	}
	remaining := until.Sub(now)
	if remaining <= 0 {
		antigravityShortCooldownByAuth.Delete(key)
		return false, 0, nil
	}
	return true, remaining, nil
}

func markAntigravityShortCooldown(auth *cliproxyauth.Auth, modelName string, now time.Time, duration time.Duration) {
	if errMark := markAntigravityShortCooldownRequired(context.Background(), auth, modelName, now, duration); errMark != nil {
		log.Errorf("antigravity executor: home kv cooldown write error: %v", errMark)
	}
}

func markAntigravityShortCooldownRequired(ctx context.Context, auth *cliproxyauth.Auth, modelName string, now time.Time, duration time.Duration) error {
	if antigravityCoolingDisabled(auth, nil) {
		return nil
	}
	_, unlock, current := lockAntigravityCreditsScope(auth)
	if !current {
		return nil
	}
	defer unlock()
	kvKey := antigravityShortCooldownKVKey(auth, modelName)
	client, homeMode, errClient := currentAntigravityKVClient()
	if homeMode {
		if errClient != nil {
			return errClient
		}
		if kvKey == "" || duration <= 0 {
			return nil
		}
		until := now.Add(duration)
		written, errSet := client.KVSet(ctx, kvKey, []byte(strconv.FormatInt(until.UnixNano(), 10)), homekv.KVSetOptions{EX: duration + 5*time.Second})
		if errSet != nil {
			return errSet
		}
		if !written {
			return fmt.Errorf("home kv store unavailable")
		}
		return nil
	}

	key := antigravityShortCooldownKey(auth, modelName)
	if key == "" {
		return nil
	}
	antigravityShortCooldownByAuth.Store(key, now.Add(duration))
	return nil
}

func storeAntigravityCreditsBalanceBestEffort(auth *cliproxyauth.Auth, bal antigravityCreditsBalance) {
	if auth == nil {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return
	}
	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance set failed prefix=cpa:antigravity:*: %v", errClient)
			return
		}
		record := antigravityCreditsBalanceHomeRecord{
			CreditAmount:         bal.CreditAmount,
			MinCreditAmount:      bal.MinCreditAmount,
			CreditAmountInt64:    bal.CreditAmountInt64,
			MinCreditAmountInt64: bal.MinCreditAmountInt64,
			ExactInt64:           bal.ExactInt64,
			PaidTierID:           bal.PaidTierID,
			Known:                bal.Known,
			WriteVersion:         nextAntigravityCreditsBalanceWriteVersion(),
		}
		raw, errMarshal := json.Marshal(record)
		if errMarshal != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance set failed prefix=cpa:antigravity:*: %v", errMarshal)
			return
		}
		if _, errSet := client.KVSet(context.Background(), antigravityCreditsBalanceKey(authID, cliproxyauth.AntigravityCreditsScope(auth)), raw, homekv.KVSetOptions{EX: 30 * time.Minute}); errSet != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance set failed prefix=cpa:antigravity:*: %v", errSet)
		}
		return
	}
	key, unlock, current := lockAntigravityCreditsScope(auth)
	if current {
		defer unlock()
		antigravityCreditsBalanceByAuth.Store(key, bal)
	}
}

func isClearedAntigravityCreditsBalancePayload(raw []byte) bool {
	return bytes.Equal(bytes.TrimSpace(raw), antigravityClearedCreditsBalancePayload)
}

func deleteAntigravityCreditsBalanceHomeKVBestEffort(auth *cliproxyauth.Auth) {
	if auth == nil {
		return
	}
	authID := strings.TrimSpace(auth.ID)
	if authID == "" {
		return
	}
	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance delete failed prefix=cpa:antigravity:*: %v", errClient)
			return
		}
		if _, errDel := client.KVDel(context.Background(), antigravityCreditsBalanceKey(authID, cliproxyauth.AntigravityCreditsScope(auth))); errDel != nil {
			log.Errorf("antigravity executor: home kv best-effort credits balance delete failed prefix=cpa:antigravity:*: %v", errDel)
		}
	}
}

func deleteAntigravityCreditsBalanceBestEffort(auth *cliproxyauth.Auth) {
	if auth == nil || strings.TrimSpace(auth.ID) == "" {
		return
	}
	deleteAntigravityCreditsBalanceHomeKVBestEffort(auth)
	key, unlock, current := lockAntigravityCreditsScope(auth)
	if current {
		defer unlock()
		antigravityCreditsBalanceByAuth.Delete(key)
	}
}

func homeKVUnavailableStatusErr(cause error) statusErr {
	if cause == nil {
		return statusErr{code: http.StatusServiceUnavailable, msg: "home kv store unavailable"}
	}
	return statusErr{code: http.StatusServiceUnavailable, msg: logging.RedactCredentialSecrets(fmt.Sprintf("home kv store unavailable: %v", cause))}
}

// antigravityTOSPauseUntil stores the pool-wide protective pause deadline.
// It mirrors the credits/cooldown dual-track pattern: an in-process map for
// standalone mode and the home KV store (prefix cpa:antigravity:*) so the pause
// is shared when the control plane is active.
var antigravityTOSPauseUntil sync.Map

const antigravityTOSPauseKVKey = "cpa:antigravity:tos-pause:until"

// antigravityTOSPauseWindow resolves the configured protective pause window.
// Defaults to disabled (0) so a TOS_VIOLATION only deactivates the offending
// credential unless a positive Go duration (e.g. "6h") is explicitly configured.
func antigravityTOSPauseWindow(cfg *config.Config) (time.Duration, bool) {
	if cfg == nil {
		return 0, false
	}
	raw := strings.TrimSpace(cfg.Antigravity.TOSPauseWindow)
	if raw == "" {
		return 0, false
	}
	switch strings.ToLower(raw) {
	case "0", "off", "false", "none", "disabled":
		return 0, false
	}
	window, err := time.ParseDuration(raw)
	if err != nil || window <= 0 {
		return 0, false
	}
	return window, true
}

func antigravityTOSPauseKey(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	_ = auth
	return "pool"
}

// markAntigravityTOSPause records a pool-wide protective pause after the first
// TOS_VIOLATION. Only the TOS path calls this; transient 429 quota errors must
// never write or extend the pause.
func markAntigravityTOSPause(cfg *config.Config, auth *cliproxyauth.Auth) {
	window, enabled := antigravityTOSPauseWindow(cfg)
	if !enabled || window <= 0 {
		return
	}
	until := time.Now().Add(window)
	key := antigravityTOSPauseKey(auth)
	antigravityTOSPauseUntil.Store(key, until)
	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("antigravity executor: home kv tos pause write error: %v", errClient)
			return
		}
		payload := []byte(strconv.FormatInt(until.UnixNano(), 10))
		if _, errSet := client.KVSet(context.Background(), antigravityTOSPauseKVKey, payload, homekv.KVSetOptions{EX: window + 5*time.Second}); errSet != nil {
			log.Errorf("antigravity executor: home kv tos pause write error: %v", errSet)
		}
	}
	log.Warnf("antigravity executor: TOS_VIOLATION pause armed for %s (pool-wide until %s)", window, until.Format(time.RFC3339))
}

// newAntigravityTOSPauseStatusErr builds the 503 error returned while the
// Antigravity pool is under a protective TOS_VIOLATION pause. Marking it
// request-scoped ensures the conductor aborts immediately without failing,
// cooling, or rotating across healthy sibling credentials.
func newAntigravityTOSPauseStatusErr() statusErr {
	return statusErr{
		code:          http.StatusServiceUnavailable,
		msg:           "antigravity pool paused after TOS_VIOLATION",
		requestScoped: true,
		tosPoolPaused: true,
	}
}

// antigravityInTOSPause reports whether the Antigravity pool is currently under
// a protective TOS pause. The check is provider-scoped (any Antigravity
// credential) and ignores per-credential identity.
func antigravityInTOSPause(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	_, enabled := antigravityTOSPauseWindow(cfg)
	if !enabled {
		return false
	}
	key := antigravityTOSPauseKey(auth)
	if key == "" {
		return false
	}
	now := time.Now()
	if value, ok := antigravityTOSPauseUntil.Load(key); ok {
		if until, ok := value.(time.Time); ok && until.After(now) {
			return true
		}
		// Delete only if it is still the same expired value; a concurrent
		// markAntigravityTOSPause may have already installed a newer deadline.
		antigravityTOSPauseUntil.CompareAndDelete(key, value)
	}
	if client, homeMode, errClient := currentAntigravityKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("antigravity executor: home kv tos pause read error: %v", errClient)
			return false
		}
		raw, found, errGet := client.KVGet(context.Background(), antigravityTOSPauseKVKey)
		if errGet != nil || !found {
			return false
		}
		untilNano, errParse := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if errParse != nil {
			return false
		}
		remaining := time.Unix(0, untilNano).Sub(now)
		// An expired deadline is treated as absent; the KV EX ttl reclaims the
		// key, so no explicit delete is needed (which could race a concurrent
		// markAntigravityTOSPause writing a newer deadline).
		return remaining > 0
	}
	return false
}

// redactTOSAppealURL strips query parameters and fragments from an appeal URL
// before logging, so a signed or tracking URL cannot leak through log output.
// The full URL remains available on the auth record for operator use.
func redactTOSAppealURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return trimmed
}
